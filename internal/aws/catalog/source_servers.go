package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Source servers of AWS Elastic Disaster Recovery (drs) and AWS Transform MGN
// (mgn). Both services replicate the disks of a server into EBS snapshots and
// launch the server from them, so what they share lives here.
//
// No AWS Replication Agent can connect to the simulator. The team operator
// supplies the blocks of a server's disks instead (ReportSourceDisks), and
// every report becomes one point in time: a real EBS snapshot per disk. A
// launch job creates real EBS volumes from one point and compares their block
// checksums with those recorded at the report. It launches no instance, so the
// server's launch status is always FAILED and the job log says why.

const (
	sourceDiskLimit  = 4  // disks of one server
	reportBlockLimit = 16 // blocks of one report, 8 MiB
	launchLimit      = 20 // servers of one launch job
	launchJobLimit   = 100
	// serverPageLimit is the largest page and the default page size. It is the
	// model maximum of maxResults in MGN.
	serverPageLimit = 1000

	replicationStalled      = "STALLED"
	replicationStopped      = "STOPPED"
	replicationDisconnected = "DISCONNECTED"

	noReplicationAgent = "No AWS Replication Agent can connect to this simulator. The disk contents come only from the reports of the team operator."
	noInstanceLaunched = " No conversion ran and no EC2 instance was launched, because the simulator runs no instances."
)

var sourceDevice = regexp.MustCompile(`^[A-Za-z0-9/_.:\\-]{1,64}$`)

// replicationRules says, by model, how the services differ in replication.
var replicationRules = map[string]struct {
	points int    // points in time kept per server
	tag    string // key that marks what the service creates in Amazon EC2
	// register makes the document of a server that a report introduces. A
	// service without it takes reports only for the servers it has.
	register func(q *request) map[string]any
	// report refuses a server that cannot replicate now, or records in its
	// lifecycle that data arrived.
	report func(server row) error
}{
	drsModel: {points: 10, tag: "AWSElasticDisasterRecoveryManaged", register: drsRegister},
	mgnModel: {points: 1, tag: "AWSApplicationMigrationServiceManaged", report: mgnReported},
}

// recoveryPoint is one point in time of a server, stored in its document.
type recoveryPoint struct {
	Number int64        `json:"number"` // order of creation
	ID     string       `json:"snapshotID"`
	Time   string       `json:"timestamp"`
	Disks  []stagedDisk `json:"disks"`
}

type stagedDisk struct {
	Device   string `json:"deviceName"`
	Bytes    int64  `json:"bytes"`
	Snapshot string `json:"ebsSnapshotID"`
	Digest   string `json:"sha256"` // blockDigest of the supplied blocks
}

func recoveryPoints(server row) (points []recoveryPoint, err error) {
	raw, err := json.Marshal(server.Document["recoveryPoints"])
	if err == nil {
		err = json.Unmarshal(raw, &points)
	}
	return points, err
}

func serverConflict(format string, args ...any) *fault {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...)}
}

func serverTime(q *request) string { return q.now().Format("2006-01-02T15:04:05.000Z") }

// serverRow loads one row of kind by its identifier in the request's service
// and Region.
func serverRow(q *request, db querier, kind, id string) (row, error) {
	r, err := findARN(db, q.b.spec.Model, q.formatARN(q.b.spec.resource(kind), id, id, nil))
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != kind || r.Region != q.region) {
		return row{}, &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf("The %s %s does not exist.", kind, id)}
	}
	return r, err
}

// reservedTags refuses tag keys with the reserved aws: prefix in any letter
// case.
func reservedTags(tags any) error {
	values, _ := tags.(map[string]any)
	for key := range values {
		if reservedKey(key) {
			return invalid("Tag keys starting with aws: are reserved.")
		}
	}
	return nil
}

func reservedKey(key string) bool {
	return len(key) >= 4 && strings.EqualFold(key[:4], "aws:")
}

// serverPage reads maxResults and a nextToken bound to this operation, Region
// and scope.
func serverPage(q *request, scope string) (int, int64, error) {
	limit := serverPageLimit
	if n, ok := q.input["maxResults"].(int64); ok && n < serverPageLimit {
		limit = int(n)
	}
	after := int64(0)
	if token, ok := q.input["nextToken"].(string); ok && token != "" {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return 0, 0, invalid("The nextToken does not belong to this request.")
		}
	}
	return limit, after, nil
}

// documentPage answers one page of a list that a stored document holds.
// position grows along the list; a token continues after the last one served.
func documentPage(q *request, scope string, items []any, position func(int) int64) (map[string]any, error) {
	limit, after, err := serverPage(q, scope)
	if err != nil {
		return nil, err
	}
	page, next := []any{}, ""
	for i, item := range items {
		if position(i) <= after {
			continue
		}
		if len(page) == limit {
			next = pageToken(q.op.Name, q.region, scope, position(i-1))
			break
		}
		page = append(page, item)
	}
	out := map[string]any{"items": page}
	if next != "" {
		out["nextToken"] = next
	}
	return q.mqOutput(out)
}

// documentList serves an operation that lists the stored member list of the
// resource that the input member id names, authorized on its ARN.
func documentList(kind, id, list string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		name := dataText(q.input[id])
		if err := q.authorize(q.formatARN(q.b.spec.resource(kind), name, name, nil)); err != nil {
			return nil, err
		}
		r, err := serverRow(q, q.readStore(), kind, name)
		if err != nil {
			return nil, err
		}
		items, _ := r.Document[list].([]any)
		return documentPage(q, list+":"+name, items, func(i int) int64 { return int64(i) + 1 })
	}
}

// serverAction authorizes the server ARN built from sourceServerID before it is
// read, then runs change on the stored row in one transaction and answers what
// output makes of it.
func serverAction(change func(q *request, tx *sql.Tx, r *row) error, output func(q *request, r row) map[string]any) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		id := dataText(q.input["sourceServerID"])
		if err := q.authorize(q.formatARN(q.b.spec.resource("sourceServer"), id, id, nil)); err != nil {
			return nil, err
		}
		var out row
		err := q.commit(func(tx *sql.Tx) error {
			r, err := serverRow(q, tx, "sourceServer", id)
			if err != nil {
				return err
			}
			if err := change(q, tx, &r); err != nil {
				return err
			}
			out = r
			return nil
		})
		if err != nil {
			return nil, err
		}
		return q.mqOutput(output(q, out))
	}
}

func noOutput(*request, row) map[string]any { return map[string]any{} }

// serverSettings is a configuration that every source server stores beside its
// description, under key. A member never set is absent.
type serverSettings struct {
	key     string
	members []string
	// refused gives the reason for each member an update refuses.
	refused map[string]string
	// check validates, and may normalize, the merged configuration.
	check func(config, supplied map[string]any) error
}

func (s serverSettings) get(q *request) (map[string]any, error) {
	return serverAction(func(*request, *sql.Tx, *row) error { return nil }, s.output)(q)
}

func (s serverSettings) update(q *request) (map[string]any, error) {
	for member, reason := range s.refused {
		value, sent := q.input[member]
		if items, list := value.([]any); sent && (!list || len(items) > 0) {
			return nil, invalid("%s is not supported: %s", member, reason)
		}
	}
	if err := reservedTags(q.input["stagingAreaTags"]); err != nil {
		return nil, err
	}
	tag := replicationRules[q.b.spec.Model].tag
	staging, _ := q.input["stagingAreaTags"].(map[string]any)
	if _, taken := staging[tag]; taken {
		return nil, invalid("The service sets the tag %s itself.", tag)
	}
	return serverAction(func(q *request, tx *sql.Tx, r *row) error {
		if archived, _ := r.Document["isArchived"].(bool); archived {
			return serverConflict("The source server %s is archived.", r.ID)
		}
		config, _ := r.Document[s.key].(map[string]any)
		if config == nil {
			config = map[string]any{}
		}
		for _, member := range s.members {
			if value, ok := q.input[member]; ok {
				config[member] = value
			}
		}
		if s.check != nil {
			if err := s.check(config, q.input); err != nil {
				return err
			}
		}
		r.Document[s.key] = config
		return updateRow(tx, *r)
	}, s.output)(q)
}

func (s serverSettings) output(_ *request, r row) map[string]any {
	out := map[string]any{"sourceServerID": r.ID}
	config, _ := r.Document[s.key].(map[string]any)
	for member, value := range config {
		out[member] = value
	}
	return out
}

// SourceDiskReport is what the team operator supplies in place of an AWS
// Replication Agent: the blocks that changed on the disks of one server since
// its previous report. All of them belong to one point in time.
type SourceDiskReport struct {
	Service        string `json:"service"`
	Region         string `json:"region"`
	SourceServerID string `json:"sourceServerID"`
	// SourceProperties has the official shape. The first report of a server
	// needs it; a later one without it keeps the stored properties.
	SourceProperties json.RawMessage `json:"sourceProperties"`
	Disks            []SourceDisk    `json:"disks"`
	// Full says that the blocks are the whole content of the disks. The
	// earlier points in time are deleted.
	Full bool `json:"full"`
}

// SourceDisk is one disk with its changed blocks. A block never supplied reads
// as zeros.
type SourceDisk struct {
	DeviceName string        `json:"deviceName"`
	Bytes      int64         `json:"bytes"`
	Blocks     []SourceBlock `json:"blocks"`
}

// SourceBlock is one block of 512 KiB. Data that is shorter ends in zeros.
type SourceBlock struct {
	Index int64  `json:"index"`
	Data  []byte `json:"data"`
}

// SourceDiskReceipt names what a report created.
type SourceDiskReceipt struct {
	SourceServerID string   `json:"sourceServerID"`
	Timestamp      string   `json:"timestamp"`
	EBSSnapshotIDs []string `json:"ebsSnapshotIDs"`
}

// stage checks the disks of a report and pads and hashes their blocks, all
// before a transaction is open.
func (report SourceDiskReport) stage() ([][]ebsContent, error) {
	if len(report.Disks) == 0 || len(report.Disks) > sourceDiskLimit {
		return nil, controlRefusal(http.StatusBadRequest, "Report 1 to %d disks.", sourceDiskLimit)
	}
	total, devices := 0, map[string]bool{}
	for _, disk := range report.Disks {
		total += len(disk.Blocks)
		if !sourceDevice.MatchString(disk.DeviceName) || devices[disk.DeviceName] {
			return nil, controlRefusal(http.StatusBadRequest, "Every disk needs its own deviceName of letters, digits and / _ . : \\ -, at most 64.")
		}
		devices[disk.DeviceName] = true
		if largest := ebsVolumeRules[launchVolumeType].size[1]; disk.Bytes < 1<<30 || disk.Bytes%(1<<30) != 0 || disk.Bytes>>30 > largest {
			return nil, controlRefusal(http.StatusBadRequest, "The bytes of a disk are whole GiB, from 1 to %d GiB.", largest)
		}
	}
	if total > reportBlockLimit {
		return nil, controlRefusal(http.StatusBadRequest, "One report carries at most %d blocks.", reportBlockLimit)
	}
	staged := make([][]ebsContent, len(report.Disks))
	for i, disk := range report.Disks {
		seen := map[int64]bool{}
		for _, block := range disk.Blocks {
			if block.Index < 0 || block.Index >= disk.Bytes/EBSBlockBytes || seen[block.Index] || len(block.Data) > EBSBlockBytes {
				return nil, controlRefusal(http.StatusBadRequest, "Every block of %s needs its own index inside the disk and at most %d bytes of data.", disk.DeviceName, EBSBlockBytes)
			}
			seen[block.Index] = true
			data := make([]byte, EBSBlockBytes)
			copy(data, block.Data)
			staged[i] = append(staged[i], ebsContent{index: block.Index, sum: sha256.Sum256(data), data: data})
		}
	}
	return staged, nil
}

// properties decodes the source properties by their official shape.
func (report SourceDiskReport) properties(q *request) (map[string]any, error) {
	if len(report.SourceProperties) == 0 {
		return nil, nil
	}
	refusal := controlRefusal(http.StatusBadRequest, "sourceProperties has the official shape SourceProperties and at most 8 KiB, with identificationHints.hostname and without disks, lastUpdatedDateTime and recommendedInstanceType.")
	raw, err := decodeJSONObject(report.SourceProperties)
	if err != nil || len(report.SourceProperties) > 8<<10 {
		return nil, refusal
	}
	decoded, err := (&decoder{model: q.b.model}).decode("SourceProperties", raw, "sourceProperties", 0)
	if err != nil {
		return nil, operatorRefusal(err)
	}
	properties := decoded.(map[string]any)
	for _, derived := range []string{"disks", "lastUpdatedDateTime", "recommendedInstanceType"} {
		if _, sent := properties[derived]; sent {
			return nil, refusal
		}
	}
	if dataText(lookupPath(properties, "identificationHints.hostname")) == "" {
		return nil, refusal
	}
	return properties, nil
}

// ReportSourceDisks stores one report as a point in time of its server.
func (e *Engine) ReportSourceDisks(ctx context.Context, report SourceDiskReport) (SourceDiskReceipt, error) {
	receipt := SourceDiskReceipt{SourceServerID: report.SourceServerID}
	rule, served := replicationRules[report.Service]
	if !served {
		return receipt, controlRefusal(http.StatusBadRequest, "The service %q replicates no source server.", report.Service)
	}
	q, err := e.operatorRequest(ctx, report.Service, report.Region)
	if err != nil {
		return receipt, err
	}
	properties, err := report.properties(q)
	if err != nil {
		return receipt, err
	}
	staged, err := report.stage()
	if err != nil {
		return receipt, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		res := q.b.spec.resource("sourceServer")
		var server row
		switch {
		case report.SourceServerID != "":
			if server, err = serverRow(q, tx, "sourceServer", report.SourceServerID); err != nil {
				return err
			}
		case rule.register == nil:
			return controlRefusal(http.StatusBadRequest, "Name the sourceServerID of an existing source server.")
		default:
			id := newID(res.ID, "")
			server = row{Service: q.b.spec.Model, Region: q.region, Kind: res.Kind, ID: id, Name: id, ARN: q.formatARN(res, id, id, nil), Tags: map[string]string{}, Document: rule.register(q)}
			server.Document["sourceServerID"], server.Document["arn"] = id, server.ARN
		}
		if properties == nil {
			if properties, _ = server.Document["sourceProperties"].(map[string]any); properties == nil {
				return controlRefusal(http.StatusBadRequest, "The first report of a source server needs sourceProperties.")
			}
		}
		if state := dataText(lookupPath(server.Document, "dataReplicationInfo.dataReplicationState")); state == replicationStopped || state == replicationDisconnected {
			return controlRefusal(http.StatusConflict, "The replication of %s is %s.", server.ID, state)
		}
		if rule.report != nil {
			if err := rule.report(server); err != nil {
				return err
			}
		}
		point, err := q.stagePoint(tx, &server, report, staged, rule.points, rule.tag)
		if err != nil {
			return err
		}
		receipt.SourceServerID, receipt.Timestamp = server.ID, point.Time
		disks, replicated := []any{}, []any{}
		for _, disk := range point.Disks {
			receipt.EBSSnapshotIDs = append(receipt.EBSSnapshotIDs, disk.Snapshot)
			disks = append(disks, map[string]any{"deviceName": disk.Device, "bytes": disk.Bytes})
			replicated = append(replicated, map[string]any{"deviceName": disk.Device, "totalStorageBytes": disk.Bytes, "replicatedStorageBytes": disk.Bytes})
		}
		properties["disks"], properties["lastUpdatedDateTime"] = disks, point.Time
		server.Document["sourceProperties"] = properties
		setReplication(server, replicationStalled, replicated)
		life := server.Document["lifeCycle"].(map[string]any)
		if life["firstByteDateTime"] == nil {
			life["firstByteDateTime"] = point.Time
		}
		life["lastSeenByServiceDateTime"] = point.Time
		if server.Seq == 0 {
			return insertNewResource(tx, res, &server, nil)
		}
		return updateRow(tx, server)
	})
	var refused *EBSFailure
	if errors.As(err, &refused) {
		return receipt, controlRefusal(http.StatusConflict, "%s", refused.Message)
	}
	return receipt, operatorRefusal(err)
}

// stagePoint writes the blocks of a report into one EBS snapshot per disk and
// keeps the newest points of the server.
func (q *request) stagePoint(tx *sql.Tx, server *row, report SourceDiskReport, staged [][]ebsContent, keep int, tag string) (recoveryPoint, error) {
	id := newID("alnum:17:pit-", "")
	points, err := recoveryPoints(*server)
	if err != nil {
		return recoveryPoint{}, err
	}
	point := recoveryPoint{Number: 1, ID: id, Time: serverTime(q)}
	var before []stagedDisk
	if len(points) > 0 {
		last := points[len(points)-1]
		point.Number, before = last.Number+1, last.Disks
	}
	if report.Full {
		if err := deletePoints(tx, q.now(), q.region, points); err != nil {
			return point, err
		}
		points, before = nil, nil
	}
	if before != nil && !slices.EqualFunc(before, report.Disks, func(a stagedDisk, b SourceDisk) bool { return a.Device == b.DeviceName && a.Bytes == b.Bytes }) {
		return point, controlRefusal(http.StatusConflict, "The disks differ from those of the previous report. Send their whole content with full.")
	}
	staging, _ := lookupPath(server.Document, "replicationConfiguration.stagingAreaTags").(map[string]any)
	tags, err := stagedTags(tag, server.ID, staging)
	if err != nil {
		return point, err
	}
	for i, disk := range report.Disks {
		snapshot := EBSSnapshot{ID: NewEBSID("snapshot"), Region: q.region, SizeGiB: disk.Bytes >> 30, Tags: tags,
			Description: "Disk " + disk.DeviceName + " of source server " + server.ID + " at " + point.Time}
		blocks := map[int64][]byte{}
		if before != nil {
			snapshot.ParentID = before[i].Snapshot
			if blocks, err = blockChecksums(tx, snapshot.ParentID); err != nil {
				return point, err
			}
		}
		for _, block := range staged[i] {
			blocks[block.index] = block.sum[:]
		}
		if err := importEBSSnapshot(tx, q.now(), snapshot, staged[i]); err != nil {
			return point, err
		}
		point.Disks = append(point.Disks, stagedDisk{Device: disk.DeviceName, Bytes: disk.Bytes, Snapshot: snapshot.ID, Digest: blockDigest(blocks)})
	}
	points = append(points, point)
	if extra := len(points) - keep; extra > 0 {
		if err := deletePoints(tx, q.now(), q.region, points[:extra]); err != nil {
			return point, err
		}
		points = points[extra:]
	}
	server.Document["recoveryPoints"] = points
	return point, nil
}

// stagedTags are the tags of the EBS snapshots of a server. MGN stores staging
// tags that a snapshot cannot have, and its imports also the tag of the service,
// which is therefore written last. The refusal names what has to change.
func stagedTags(tag, server string, staging map[string]any) (map[string]string, error) {
	tags := make(map[string]string, len(staging)+1)
	for key, value := range staging {
		tags[key] = dataText(value)
	}
	tags[tag] = server
	var refused *EBSFailure
	err := CheckEBSTags(tags)
	if errors.As(err, &refused) {
		err = ebsRefuse(refused.Code, "The stagingAreaTags of the source server %s and the tag %s, which the service adds, cannot be the tags of an EBS snapshot. %s", server, tag, refused.Message)
	}
	return tags, err
}

// blockChecksums maps the written blocks of a volume or snapshot.
func blockChecksums(db querier, owner string) (map[int64][]byte, error) {
	held, err := ebsBlocks(db, owner)
	blocks := make(map[int64][]byte, len(held))
	for _, block := range held {
		blocks[block.index] = block.checksum
	}
	return blocks, err
}

// blockDigest is the SHA-256 of the indexes and checksums of a disk's written
// blocks in index order.
func blockDigest(blocks map[int64][]byte) string {
	indexes := make([]int64, 0, len(blocks))
	for index := range blocks {
		indexes = append(indexes, index)
	}
	slices.Sort(indexes)
	sum := sha256.New()
	for _, index := range indexes {
		sum.Write(binary.BigEndian.AppendUint64(nil, uint64(index))) // a hash never fails
		sum.Write(blocks[index])
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// deletePoints deletes the EBS snapshots of points. A snapshot that was already
// deleted through Amazon EC2, or that is locked there, is no reason to keep the
// others.
func deletePoints(tx *sql.Tx, now time.Time, region string, points []recoveryPoint) error {
	if len(points) == 0 {
		return nil
	}
	rules, err := rbinRulesOf(tx, region)
	if err != nil {
		return err
	}
	for _, point := range points {
		for _, disk := range point.Disks {
			var refused *EBSFailure
			if err := rules.delete(tx, now, "snapshot", region, disk.Snapshot); err != nil && !errors.As(err, &refused) {
				return err
			}
		}
	}
	return nil
}

// setReplication writes the replication state of a server. Nothing ever
// replicates on its own, so a server that is not stopped is stalled.
func setReplication(server row, state string, disks []any) {
	info := map[string]any{"dataReplicationState": state}
	if len(disks) > 0 {
		info["replicatedDisks"] = disks
	}
	if state == replicationStalled {
		info["dataReplicationError"] = map[string]any{"error": "AGENT_NOT_SEEN", "rawError": noReplicationAgent}
	}
	server.Document["dataReplicationInfo"] = info
}

// endReplication deletes the points in time of a server and what it reports
// about replicated data.
func endReplication(tx *sql.Tx, now time.Time, server *row, state string) error {
	points, err := recoveryPoints(*server)
	if err != nil {
		return err
	}
	if err := deletePoints(tx, now, server.Region, points); err != nil {
		return err
	}
	delete(server.Document, "recoveryPoints")
	disks, _ := lookupPath(server.Document, "dataReplicationInfo.replicatedDisks").([]any)
	for _, disk := range disks {
		disk := disk.(map[string]any)
		disk["replicatedStorageBytes"] = int64(0)
		if state == replicationDisconnected {
			disk["totalStorageBytes"] = int64(0)
		}
	}
	setReplication(*server, state, disks)
	return nil
}

// replicationLag derives lagDuration, the age of the newest point in time. A
// server without a point has none and is not launchable.
func replicationLag(document map[string]any, now time.Time) {
	points, err := recoveryPoints(row{Document: document})
	if err != nil || len(points) == 0 {
		return
	}
	info, _ := document["dataReplicationInfo"].(map[string]any)
	if newest, err := time.Parse(time.RFC3339, points[len(points)-1].Time); err == nil && info != nil {
		info["lagDuration"] = fmt.Sprintf("PT%dS", max(0, int64(now.Sub(newest).Seconds())))
	}
}

// filterPeriod reads two optional bounds of a filter structure. The result
// tells whether a stored timestamp lies inside them.
func filterPeriod(filters any, from, to string) (func(at string) bool, error) {
	members, _ := filters.(map[string]any)
	var first, last time.Time
	for member, bound := range map[string]*time.Time{from: &first, to: &last} {
		if text, sent := members[member].(string); sent {
			at, err := time.Parse(time.RFC3339, text)
			if err != nil {
				return nil, invalid("filters.%s is not a date and time.", member)
			}
			*bound = at
		}
	}
	return func(at string) bool {
		moment, err := time.Parse(time.RFC3339, at)
		return err == nil && !moment.Before(first) && (last.IsZero() || !moment.After(last))
	}, nil
}

func launchJobFilter(input map[string]any) error {
	_, err := filterPeriod(input["filters"], "fromDate", "toDate")
	return err
}

// launchJobListed evaluates the filters of DescribeJobs.
func launchJobListed(input, job map[string]any) bool {
	filters, _ := input["filters"].(map[string]any)
	within, err := filterPeriod(filters, "fromDate", "toDate")
	ids, _ := filters["jobIDs"].([]any)
	return err == nil && within(dataText(job["creationDateTime"])) && (len(ids) == 0 || slices.Contains(ids, job["jobID"]))
}

// launchVolumeType is the type of every volume a launch job creates.
const launchVolumeType = "gp3"

// launchOrder names one server of a launch and the point in time to use; ""
// is the newest.
type launchOrder struct{ server, point string }

// serverLaunch is what one operation adds to the shared launch job.
type serverLaunch struct {
	initiatedBy string
	orders      []launchOrder
	// admit refuses a server whose lifecycle does not allow this launch.
	admit func(server row) error
	// record notes the launch on the server.
	record func(server row, started map[string]any)
}

type launchTarget struct {
	server  row
	point   recoveryPoint
	volumes []string // ID per disk of the point
}

// start runs a launch job to its end inside the request. The new volumes are
// named first, because the caller must be allowed to create each of them: the
// AWS managed policies of both services grant ec2:CreateVolume and
// ec2:CreateTags to the caller, who acts through the service.
func (l serverLaunch) start(q *request) (map[string]any, error) {
	res, tag := q.b.spec.resource("job"), replicationRules[q.b.spec.Model].tag
	if len(l.orders) > launchLimit {
		return nil, invalid("One launch job of the simulator takes at most %d source servers.", launchLimit)
	}
	id := newID(res.ID, "")
	job := row{Service: q.b.spec.Model, Region: q.region, Kind: res.Kind, ID: id, Name: id, ARN: q.formatARN(res, id, id, nil), Tags: map[string]string{}}
	seen := map[string]bool{}
	for _, order := range l.orders {
		if seen[order.server] {
			return nil, invalid("The source server %s is named more than once.", order.server)
		}
		seen[order.server] = true
		if err := q.authorize(q.formatARN(q.b.spec.resource("sourceServer"), order.server, order.server, nil)); err != nil {
			return nil, err
		}
	}
	if err := reservedTags(q.input["tags"]); err != nil {
		return nil, err
	}
	tags, _ := q.input["tags"].(map[string]any)
	for key, value := range tags {
		job.Tags[key] = dataText(value)
	}
	if len(job.Tags) > maxTagsPerResource {
		return nil, invalid("At most %d tags are supported per resource.", maxTagsPerResource)
	}
	if len(job.Tags) > 0 {
		if err := q.authorizeAction(q.b.spec.IAMPrefix+":TagResource", job.ARN); err != nil {
			return nil, err
		}
	}
	targets := make([]launchTarget, len(l.orders))
	for i, order := range l.orders {
		target, err := l.target(q, order)
		if err != nil {
			return nil, err
		}
		targets[i] = target
	}
	err := q.commit(func(tx *sql.Tx) error {
		now := serverTime(q)
		log, servers := []any{}, []any{}
		add := func(event, server, detail string) {
			data := map[string]any{}
			if server != "" {
				data["sourceServerID"] = server
			}
			if detail != "" {
				data["rawError"] = detail
			}
			log = append(log, map[string]any{"event": event, "logDateTime": now, "eventData": data})
		}
		add("JOB_START", "", "")
		for _, target := range targets {
			created, detail, err := target.restore(q, tx, tag)
			if err != nil {
				return err
			}
			if created {
				add("USING_PREVIOUS_SNAPSHOT", target.server.ID, "")
			}
			add("LAUNCH_START", target.server.ID, "")
			add("LAUNCH_FAILED", target.server.ID, detail+noInstanceLaunched)
			servers = append(servers, map[string]any{"sourceServerID": target.server.ID, "launchStatus": "FAILED"})
			l.record(target.server, map[string]any{"apiCallDateTime": now, "jobID": id})
			// The row is the one the caller was authorized for: a server that
			// changed meanwhile fails the whole request.
			if err := updateRow(tx, target.server); err != nil {
				return err
			}
		}
		add("JOB_END", "", "")
		job.Document = map[string]any{"jobID": id, "arn": job.ARN, "type": "LAUNCH", "initiatedBy": l.initiatedBy, "status": "COMPLETED",
			"creationDateTime": now, "endDateTime": now, "participatingServers": servers, "log": log}
		return insertNewResource(tx, res, &job, nil)
	})
	if err != nil {
		return nil, err
	}
	return q.output(job, nil), nil
}

// target resolves one order and authorizes the volumes of its point in time.
func (l serverLaunch) target(q *request, order launchOrder) (launchTarget, error) {
	var target launchTarget
	var missing *fault
	server, err := serverRow(q, q.readStore(), "sourceServer", order.server)
	if errors.As(err, &missing) {
		// Neither launch operation models an error for a missing server.
		return target, serverConflict("%s", missing.message)
	}
	if err != nil {
		return target, err
	}
	if l.admit != nil {
		if err := l.admit(server); err != nil {
			return target, err
		}
	}
	points, err := recoveryPoints(server)
	if err != nil {
		return target, err
	}
	at := len(points) - 1
	if order.point != "" {
		at = slices.IndexFunc(points, func(p recoveryPoint) bool { return p.ID == order.point })
	}
	if at < 0 {
		return target, serverConflict("The source server %s has no such point in time to launch from.", server.ID)
	}
	target = launchTarget{server: server, point: points[at]}
	for _, disk := range target.point.Disks {
		id := NewEBSID("volume")
		volume := EBSARN("volume", q.region, id)
		for _, need := range [][2]string{{"ec2:CreateVolume", volume}, {"ec2:CreateVolume", EBSARN("snapshot", q.region, disk.Snapshot)}, {"ec2:CreateTags", volume}} {
			if err := q.authorizeAction(need[0], need[1]); err != nil {
				return target, err
			}
		}
		target.volumes = append(target.volumes, id)
	}
	return target, nil
}

// restore creates the volumes of a server and compares their block maps with the
// checksums recorded when the operator supplied them. A refusal of the volume
// store leaves no volume of this server, and detail says why.
func (t launchTarget) restore(q *request, tx *sql.Tx, tag string) (created bool, detail string, err error) {
	if _, err := tx.ExecContext(q.ctx, "SAVEPOINT launch_server"); err != nil {
		return false, "", err
	}
	made := []string{}
	for i, disk := range t.point.Disks {
		if err = t.volume(q, tx, tag, disk, t.volumes[i]); err != nil {
			break
		}
		made = append(made, fmt.Sprintf("volume %s for %s from snapshot %s with SHA-256 %s", t.volumes[i], disk.Device, disk.Snapshot, disk.Digest))
	}
	var refused *EBSFailure
	undo := ""
	switch {
	case errors.As(err, &refused):
		undo, detail = "ROLLBACK TO launch_server; ", "No volume was created: "+refused.Message
	case err != nil:
		return false, "", err
	default:
		created, detail = true, "Created from the point in time "+t.point.Time+": "+strings.Join(made, "; ")+". The block map of every volume matches the checksum recorded when the blocks were supplied."
	}
	_, err = tx.ExecContext(q.ctx, undo+"RELEASE launch_server")
	return created, detail, err
}

func (t launchTarget) volume(q *request, tx *sql.Tx, tag string, disk stagedDisk, id string) error {
	if _, err := CreateEBSVolume(tx, q.now(), EBSVolume{ID: id, Region: q.region, Zone: q.region + "a", Type: launchVolumeType,
		SizeGiB: disk.Bytes >> 30, SnapshotID: disk.Snapshot, Tags: map[string]string{tag: t.server.ID}}, ""); err != nil {
		return err
	}
	blocks, err := blockChecksums(tx, id)
	if err != nil {
		return err
	}
	if blockDigest(blocks) != disk.Digest {
		return ebsRefuse("IncorrectState", "The block map of the snapshot %s does not match the checksum recorded for %s.", disk.Snapshot, disk.Device)
	}
	return nil
}
