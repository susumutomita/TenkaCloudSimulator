package aws

import (
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// The Amazon EBS volume and snapshot operations of the EC2 Query API. This
// file owns the wire format, the IAM resources and the selection of rows; the
// volumes, snapshots and blocks are kept by internal/aws/catalog/ebs_store.go,
// which the EBS direct APIs use too.
const (
	ec2CreateVolume      = "CreateVolume"
	ec2DescribeVolumes   = "DescribeVolumes"
	ec2ModifyVolume      = "ModifyVolume"
	ec2DeleteVolume      = "DeleteVolume"
	ec2CreateSnapshot    = "CreateSnapshot"
	ec2CopySnapshot      = "CopySnapshot"
	ec2DescribeSnapshots = "DescribeSnapshots"
	ec2DeleteSnapshot    = "DeleteSnapshot"

	ec2VolumeKind   = "volume" // also the IAM ARN resource types
	ec2SnapshotKind = "snapshot"

	// ec2BlockStorePage keeps a response below the console's 16 MiB limit, by
	// the same arithmetic as EC2InternetGatewayPageLimit.
	ec2BlockStorePage = 100
	ec2FilterLimit    = 10
)

// ec2BlockStoreParameters is the registration of these operations with the
// single-value parameters each accepts. Any other parameter is refused.
var ec2BlockStoreParameters = map[string][]string{
	ec2CreateVolume:      {"AvailabilityZone", "ClientToken", "Encrypted", "Iops", "MultiAttachEnabled", "Size", "SnapshotId", "Throughput", "VolumeType"},
	ec2DescribeVolumes:   {"MaxResults", "NextToken"},
	ec2ModifyVolume:      {"Iops", "Size", "Throughput", "VolumeId", "VolumeType"},
	ec2DeleteVolume:      {"VolumeId"},
	ec2CreateSnapshot:    {"Description", "VolumeId"},
	ec2CopySnapshot:      {"Description", "DestinationRegion", "Encrypted", "PresignedUrl", "SourceRegion", "SourceSnapshotId"},
	ec2DescribeSnapshots: {"MaxResults", "NextToken"},
	ec2DeleteSnapshot:    {"SnapshotId"},
}

var ec2BlockStoreOperations = slices.Sorted(maps.Keys(ec2BlockStoreParameters))

var (
	ec2VolumeID         = regexp.MustCompile(`^vol-(?:[0-9a-f]{8}|[0-9a-f]{17})$`)
	ec2SnapshotID       = regexp.MustCompile(`^snap-(?:[0-9a-f]{8}|[0-9a-f]{17})$`)
	ec2BlockStoreList   = regexp.MustCompile(`^(VolumeId|SnapshotId|Owner)\.([1-9][0-9]?)$`)
	ec2BlockStoreFilter = regexp.MustCompile(`^Filter\.([1-9][0-9]?)\.(?:(Name)|Value\.([1-9][0-9]?))$`)

	// ec2BlockStoreFilters are the documented filters each listing evaluates,
	// beside tag:<key> and tag-key.
	ec2BlockStoreFilters = map[string][]string{
		ec2DescribeVolumes:   {"availability-zone", "encrypted", "size", "snapshot-id", "status", "volume-id", "volume-type"},
		ec2DescribeSnapshots: {"description", "encrypted", "owner-id", "snapshot-id", "status", "storage-tier", "volume-id", "volume-size"},
	}
)

type ec2Filter struct {
	name   string
	values []*regexp.Regexp
	source []string
}

type ec2BlockStoreQuery struct {
	kind, id           string // the resource the operation creates or names
	parameters         map[string]string
	size, iops, rate   int64
	tags               map[string]string
	ids, owners        []string
	filters            []ec2Filter
	maxResults         int
	dryRun             bool
	authorizeCreatedID func(string) error
}

func (q ec2BlockStoreQuery) permissions(action, region string) [][2]string {
	switch action {
	case ec2DescribeVolumes, ec2DescribeSnapshots:
		return [][2]string{{"ec2:" + action, "*"}}
	case ec2ModifyVolume, ec2DeleteVolume, ec2DeleteSnapshot:
		return [][2]string{{"ec2:" + action, networkARN(region, q.kind, q.id)}}
	}
	out := q.createPermissions(action, region, "*")
	if volume := q.parameters["VolumeId"]; volume != "" {
		out = append(out, [2]string{"ec2:" + action, networkARN(region, ec2VolumeKind, volume)})
	}
	if snapshot := q.parameters["SnapshotId"]; snapshot != "" {
		out = append(out, [2]string{"ec2:" + action, networkARN(region, ec2SnapshotKind, snapshot)})
	}
	if source := q.parameters["SourceSnapshotId"]; source != "" {
		out = append(out, [2]string{"ec2:" + action, networkARN(q.parameters["SourceRegion"], ec2SnapshotKind, source)})
	}
	return out
}

// createPermissions are the checks on the resource an operation creates.
func (q ec2BlockStoreQuery) createPermissions(action, region, id string) [][2]string {
	resource := networkARN(region, q.kind, id)
	out := [][2]string{{"ec2:" + action, resource}}
	if len(q.tags) > 0 {
		out = append(out, [2]string{"ec2:CreateTags", resource})
	}
	return out
}

func parseEC2BlockStore(action string, fields map[string][]string) (ec2BlockStoreQuery, *ec2Failure) {
	q := ec2BlockStoreQuery{kind: ec2SnapshotKind, parameters: map[string]string{}}
	if strings.Contains(action, "Volume") {
		q.kind = ec2VolumeKind
	}
	lists, names, filters := map[string]map[int]string{}, map[int]string{}, map[int]map[int]string{}
	tags := map[int]map[string]any{}
	listing := action == ec2DescribeVolumes || action == ec2DescribeSnapshots
	creates := action == ec2CreateVolume || action == ec2CreateSnapshot || action == ec2CopySnapshot
	for key, values := range fields {
		if len(values) != 1 {
			return q, ec2Invalid("InvalidParameterValue", "Parameter "+key+" must be sent once.")
		}
		value := values[0]
		if !ec2SecurityGroupXMLText(value) {
			return q, ec2Invalid("InvalidParameterValue", "Parameter "+key+" must be valid XML text.")
		}
		list, filter, tag := ec2BlockStoreList.FindStringSubmatch(key), ec2BlockStoreFilter.FindStringSubmatch(key), ec2TagSpecMember.FindStringSubmatch(key)
		switch {
		case key == "Action" || key == "Version":
		case key == "DryRun":
			if value != "true" && value != "false" {
				return q, ec2Invalid("InvalidParameterValue", "DryRun must be true or false.")
			}
			q.dryRun = value == "true"
		case slices.Contains(ec2BlockStoreParameters[action], key):
			q.parameters[key] = value
		case creates && key == "TagSpecification.1.ResourceType":
			if value != q.kind {
				return q, ec2Invalid("InvalidParameterValue", "TagSpecification.1.ResourceType must be "+q.kind+".")
			}
			tags[0] = nil
		case creates && tag != nil && tag[1] == "1":
			n, _ := strconv.Atoi(tag[2])
			if tags[n] == nil {
				tags[n] = map[string]any{"Value": ""}
			}
			tags[n][tag[3]] = value
		case listing && list != nil && (list[1] == map[string]string{ec2VolumeKind: "VolumeId", ec2SnapshotKind: "SnapshotId"}[q.kind] || list[1] == "Owner" && q.kind == ec2SnapshotKind):
			n, _ := strconv.Atoi(list[2])
			if lists[list[1]] == nil {
				lists[list[1]] = map[int]string{}
			}
			lists[list[1]][n] = value
		case listing && filter != nil:
			n, _ := strconv.Atoi(filter[1])
			if filter[2] != "" {
				names[n] = value
				continue
			}
			i, _ := strconv.Atoi(filter[3])
			if filters[n] == nil {
				filters[n] = map[int]string{}
			}
			filters[n][i] = value
		default:
			return q, ec2Invalid("UnsupportedOperation", "Parameter "+key+" is not supported by local "+action+".")
		}
	}
	for name, target := range map[string]*int64{"Size": &q.size, "Iops": &q.iops, "Throughput": &q.rate} {
		if raw, sent := q.parameters[name]; sent {
			n, err := strconv.ParseInt(raw, 10, 32)
			if err != nil || n < 1 {
				return q, ec2Invalid("InvalidParameterValue", name+" must be a positive integer.")
			}
			*target = n
		}
	}
	for _, name := range []string{"Encrypted", "MultiAttachEnabled"} {
		if value, sent := q.parameters[name]; sent && value != "false" {
			return q, ec2Invalid("UnsupportedOperation", name+" is supported only as false: local blocks are stored unencrypted and no instance can attach a volume.")
		}
	}
	if failure := q.parseNames(action, lists); failure != nil {
		return q, failure
	}
	if failure := q.parseTags(tags); failure != nil {
		return q, failure
	}
	return q, q.parseFilters(action, names, filters)
}

// parseNames checks the identifiers and the required parameters.
func (q *ec2BlockStoreQuery) parseNames(action string, lists map[string]map[int]string) *ec2Failure {
	required := map[string][]string{ec2CreateVolume: {"AvailabilityZone"}, ec2ModifyVolume: {"VolumeId"}, ec2DeleteVolume: {"VolumeId"},
		ec2CreateSnapshot: {"VolumeId"}, ec2CopySnapshot: {"SourceRegion", "SourceSnapshotId"}, ec2DeleteSnapshot: {"SnapshotId"}}[action]
	for _, name := range required {
		if q.parameters[name] == "" {
			return ec2Invalid("MissingParameter", "The request must contain the parameter "+name+".")
		}
	}
	for _, name := range []string{"VolumeId", "SnapshotId", "SourceSnapshotId"} {
		if id := q.parameters[name]; id != "" {
			if failure := checkEC2BlockStoreID(id, name != "VolumeId"); failure != nil {
				return failure
			}
			if action == ec2ModifyVolume || action == ec2DeleteVolume || action == ec2DeleteSnapshot {
				q.id = id
			}
		}
	}
	if source := q.parameters["SourceRegion"]; source != "" && !slices.Contains(Regions, source) {
		return ec2Invalid("InvalidParameterValue", "SourceRegion is not a supported Region.")
	}
	if len(q.parameters["Description"]) > 255 || len(q.parameters["ClientToken"]) > 64 {
		return ec2Invalid("InvalidParameterValue", "Description has up to 255 bytes and ClientToken up to 64.")
	}
	if action == ec2ModifyVolume && q.size == 0 && q.iops == 0 && q.rate == 0 && q.parameters["VolumeType"] == "" {
		return ec2Invalid("MissingParameter", "Specify Size, VolumeType, Iops or Throughput.")
	}
	for name, items := range lists {
		for i := 1; i <= len(items); i++ {
			value, found := items[i]
			if !found {
				return ec2Invalid("InvalidParameterValue", name+" must be numbered from 1 without gaps.")
			}
			if name == "Owner" {
				q.owners = append(q.owners, value)
				continue
			}
			if failure := checkEC2BlockStoreID(value, name == "SnapshotId"); failure != nil {
				return failure
			}
			q.ids = append(q.ids, value)
		}
	}
	if raw, sent := q.parameters["MaxResults"]; sent {
		size, failure := parseEC2GatewayMaxResults(raw)
		if failure != nil {
			return failure
		}
		q.maxResults = size
	}
	if len(q.ids) > 0 && (q.maxResults != 0 || q.parameters["NextToken"] != "") {
		return ec2Invalid("InvalidParameterCombination", "Resource IDs cannot be combined with MaxResults or NextToken.")
	}
	return nil
}

func checkEC2BlockStoreID(id string, snapshot bool) *ec2Failure {
	if snapshot && !ec2SnapshotID.MatchString(id) {
		return ec2Invalid("InvalidSnapshotID.Malformed", "A snapshot ID must be a snap- ID.")
	}
	if !snapshot && !ec2VolumeID.MatchString(id) {
		return ec2Invalid("InvalidVolumeID.Malformed", "A volume ID must be a vol- ID.")
	}
	return nil
}

func (q *ec2BlockStoreQuery) parseTags(members map[int]map[string]any) *ec2Failure {
	_, typed := members[0]
	delete(members, 0)
	raw := make([]any, 0, len(members))
	for i := 1; i <= len(members); i++ {
		if members[i] == nil || !typed {
			return ec2Invalid("InvalidParameterValue", "Tags need a ResourceType and must be numbered from 1 without gaps.")
		}
		raw = append(raw, members[i])
	}
	tags, err := networkTags(raw)
	if err != nil {
		return ec2Invalid("InvalidParameterValue", "Tags allow up to 50 unique keys of 1-128 bytes, values up to 256 bytes, and no aws: prefix.")
	}
	q.tags = tags
	return nil
}

func (q *ec2BlockStoreQuery) parseFilters(action string, names map[int]string, values map[int]map[int]string) *ec2Failure {
	if len(names) > ec2FilterLimit || len(values) > ec2FilterLimit {
		return ec2Invalid("InvalidParameterValue", "At most 10 filters are supported.")
	}
	for i := 1; i <= max(len(names), len(values)); i++ {
		filter := ec2Filter{name: names[i]}
		if !slices.Contains(ec2BlockStoreFilters[action], filter.name) && filter.name != "tag-key" && !strings.HasPrefix(filter.name, "tag:") {
			return ec2Invalid("InvalidParameterValue", "Filters must be numbered from 1 without gaps and named "+strings.Join(ec2BlockStoreFilters[action], ", ")+", tag-key or tag:<key>.")
		}
		for n := 1; n <= len(values[i]); n++ {
			value, found := values[i][n]
			if !found || strings.Contains(value, `\`) {
				return ec2Invalid("InvalidParameterValue", "Filter values must be numbered from 1 without gaps; escaped wildcards are not supported.")
			}
			pattern := strings.NewReplacer(`\*`, `.*`, `\?`, `.`).Replace(regexp.QuoteMeta(value))
			filter.values = append(filter.values, regexp.MustCompile(`^(?s:`+pattern+`)$`))
			filter.source = append(filter.source, value)
		}
		if len(filter.values) == 0 {
			return ec2Invalid("InvalidParameterValue", "A filter needs a value.")
		}
		q.filters = append(q.filters, filter)
	}
	return nil
}

// ec2BlockStoreRow is a volume or snapshot as a listing sees it.
type ec2BlockStoreRow struct {
	seq   int64
	id    string
	facts map[string]string
	tags  map[string]string
}

func (r ec2BlockStoreRow) matches(filters []ec2Filter) bool {
	for _, filter := range filters {
		facts := []string{r.facts[filter.name]}
		if key, tagged := strings.CutPrefix(filter.name, "tag:"); tagged {
			value, set := r.tags[key]
			if !set {
				return false
			}
			facts[0] = value
		} else if filter.name == "tag-key" {
			facts = slices.Collect(maps.Keys(r.tags))
		}
		if !slices.ContainsFunc(filter.values, func(p *regexp.Regexp) bool { return slices.ContainsFunc(facts, p.MatchString) }) {
			return false
		}
	}
	return true
}

// selectRows returns the positions of the requested rows and the next token.
func (q ec2BlockStoreQuery) selectRows(action, region string, now time.Time, rows []ec2BlockStoreRow) ([]int, string, error) {
	for _, id := range q.ids {
		if !slices.ContainsFunc(rows, func(r ec2BlockStoreRow) bool { return r.id == id }) {
			return nil, "", ec2Invalid(map[string]string{ec2VolumeKind: "InvalidVolume.NotFound", ec2SnapshotKind: "InvalidSnapshot.NotFound"}[q.kind], "The "+q.kind+" '"+id+"' does not exist.")
		}
	}
	scope := append([]string{action, region}, q.owners...)
	for _, filter := range q.filters {
		scope = append(append(scope, "filter", filter.name), filter.source...)
	}
	after := int64(0)
	if token := q.parameters["NextToken"]; token != "" {
		var valid bool
		if after, valid = catalog.EBSTokenPosition(scope, token, now); !valid {
			return nil, "", ec2Invalid("InvalidNextToken", "The page token is expired or belongs to another request.")
		}
	}
	limit := ec2BlockStorePage
	if q.maxResults != 0 {
		limit = min(limit, q.maxResults)
	}
	out := []int{}
	for i, row := range rows {
		if row.seq <= after || len(q.ids) > 0 && !slices.Contains(q.ids, row.id) || !row.matches(q.filters) {
			continue
		}
		if len(out) == limit {
			return out, catalog.EBSToken(scope, rows[out[limit-1]].seq, now.Add(time.Hour)), nil
		}
		out = append(out, i)
	}
	return out, "", nil
}

type ec2Volume struct {
	ID          string   `xml:"volumeId"`
	Size        int64    `xml:"size"`
	SnapshotID  string   `xml:"snapshotId"`
	SourceID    string   `xml:"sourceVolumeId,omitempty"`
	Zone        string   `xml:"availabilityZone"`
	Status      string   `xml:"status"`
	Created     string   `xml:"createTime"`
	Attachments struct{} `xml:"attachmentSet"`
	Tags        []ec2Tag `xml:"tagSet>item"`
	Type        string   `xml:"volumeType"`
	IOPS        int64    `xml:"iops,omitempty"`
	Throughput  int64    `xml:"throughput,omitempty"`
	Encrypted   bool     `xml:"encrypted"`
	MultiAttach bool     `xml:"multiAttachEnabled"`
}

type ec2Snapshot struct {
	ID            string   `xml:"snapshotId"`
	VolumeID      string   `xml:"volumeId"`
	Status        string   `xml:"status"`
	Message       string   `xml:"statusMessage,omitempty"`
	Started       string   `xml:"startTime"`
	Completed     string   `xml:"completionTime,omitempty"`
	Progress      string   `xml:"progress,omitempty"`
	OwnerID       string   `xml:"ownerId"`
	Size          int64    `xml:"volumeSize"`
	Description   string   `xml:"description"`
	Encrypted     bool     `xml:"encrypted"`
	StorageTier   string   `xml:"storageTier"`
	RestoreExpiry string   `xml:"restoreExpiryTime,omitempty"`
	FullSize      int64    `xml:"fullSnapshotSizeInBytes"`
	TransferType  string   `xml:"transferType,omitempty"`
	Tags          []ec2Tag `xml:"tagSet>item"`
}

type ec2VolumeModification struct {
	VolumeID           string `xml:"volumeId"`
	State              string `xml:"modificationState"`
	TargetSize         int64  `xml:"targetSize"`
	TargetIOPS         int64  `xml:"targetIops,omitempty"`
	TargetType         string `xml:"targetVolumeType"`
	TargetThroughput   int64  `xml:"targetThroughput,omitempty"`
	OriginalSize       int64  `xml:"originalSize"`
	OriginalIOPS       int64  `xml:"originalIops,omitempty"`
	OriginalType       string `xml:"originalVolumeType"`
	OriginalThroughput int64  `xml:"originalThroughput,omitempty"`
	Progress           int64  `xml:"progress"`
	Started            string `xml:"startTime"`
	Ended              string `xml:"endTime"`
}

type ec2VolumeSet struct {
	Items []ec2Volume `xml:"item"`
}
type ec2SnapshotSet struct {
	Items []ec2Snapshot `xml:"item"`
}

// ec2BlockStoreResponse holds the members of every response of this family.
// CreateVolume and CreateSnapshot answer with the resource itself.
type ec2BlockStoreResponse struct {
	XMLName      xml.Name
	XMLNS        string                 `xml:"xmlns,attr"`
	RequestID    string                 `xml:"requestId"`
	Volumes      *ec2VolumeSet          `xml:"volumeSet,omitempty"`
	Snapshots    *ec2SnapshotSet        `xml:"snapshotSet,omitempty"`
	Modification *ec2VolumeModification `xml:"volumeModification,omitempty"`
	CopyID       string                 `xml:"snapshotId,omitempty"`
	CopyTags     []ec2Tag               `xml:"tagSet>item,omitempty"`
	NextToken    string                 `xml:"nextToken,omitempty"`
	Return       *bool                  `xml:"return,omitempty"`
}
type ec2CreateVolumeResponse struct {
	XMLName   xml.Name `xml:"CreateVolumeResponse"`
	XMLNS     string   `xml:"xmlns,attr"`
	RequestID string   `xml:"requestId"`
	ec2Volume
}
type ec2CreateSnapshotResponse struct {
	XMLName   xml.Name `xml:"CreateSnapshotResponse"`
	XMLNS     string   `xml:"xmlns,attr"`
	RequestID string   `xml:"requestId"`
	ec2Snapshot
}

func ec2Time(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func ec2VolumeRecord(v catalog.EBSVolume) ec2Volume {
	return ec2Volume{ID: v.ID, Size: v.SizeGiB, SnapshotID: v.SnapshotID, SourceID: v.SourceVolumeID, Zone: v.Zone, Status: "available", Created: ec2Time(v.Created),
		Tags: ec2ReadTags(v.Tags), Type: v.Type, IOPS: v.PerformanceIOPS(), Throughput: v.Throughput}
}

func ec2SnapshotRecord(s catalog.EBSSnapshot) ec2Snapshot {
	out := ec2Snapshot{ID: s.ID, VolumeID: s.VolumeID, Status: s.State, Started: ec2Time(s.Started), OwnerID: "000000000000", Size: s.SizeGiB,
		Description: s.Description, StorageTier: s.StorageTier, FullSize: s.Blocks * catalog.EBSBlockBytes, Tags: ec2ReadTags(s.Tags)}
	switch s.State {
	case catalog.EBSCompleted:
		out.Completed, out.Progress = ec2Time(s.Completed), "100%"
	case catalog.EBSError:
		out.Message = "No block was written and the snapshot was not completed within the Timeout of StartSnapshot."
	}
	if !s.RestoreExpiry.IsZero() {
		out.RestoreExpiry = ec2Time(s.RestoreExpiry)
	}
	if s.Copied {
		out.TransferType = "standard"
	}
	return out
}

func (s *StackStore) executeEC2BlockStore(ctx context.Context, action, region string, q ec2BlockStoreQuery) (any, error) {
	id := q.id
	if id == "" {
		id = catalog.NewEBSID(q.kind)
		if q.authorizeCreatedID != nil {
			if err := q.authorizeCreatedID(id); err != nil {
				return nil, err
			}
		}
	}
	if zone := q.parameters["AvailabilityZone"]; action == ec2CreateVolume && !nativeSubnetAZ(region, zone) {
		return nil, ec2Invalid("InvalidZone.NotFound", "The zone '"+zone+"' does not exist.")
	}
	if destination := q.parameters["DestinationRegion"]; destination != "" && destination != region {
		return nil, ec2Invalid("InvalidParameterValue", "DestinationRegion must be the Region the request is sent to.")
	}
	if q.dryRun {
		return nil, &ec2Failure{"DryRunOperation", "The local request is authorized; no operation was performed.", 412}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out, err := q.execute(tx, time.Now().UTC().Truncate(time.Millisecond), action, region, id)
	var refused *catalog.EBSFailure
	if errors.As(err, &refused) {
		return nil, ec2Invalid(refused.Code, refused.Message)
	}
	if err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

func (q ec2BlockStoreQuery) execute(tx *sql.Tx, now time.Time, action, region, id string) (any, error) {
	out := &ec2BlockStoreResponse{XMLName: xml.Name{Local: action + "Response"}}
	done := true
	switch action {
	case ec2CreateVolume:
		volume, err := catalog.CreateEBSVolume(tx, now, catalog.EBSVolume{ID: id, Region: region, Zone: q.parameters["AvailabilityZone"], Type: q.parameters["VolumeType"],
			SizeGiB: q.size, IOPS: q.iops, Throughput: q.rate, SnapshotID: q.parameters["SnapshotId"], Tags: q.tags}, q.parameters["ClientToken"])
		return &ec2CreateVolumeResponse{ec2Volume: ec2VolumeRecord(volume)}, err
	case ec2ModifyVolume:
		before, after, err := catalog.ModifyEBSVolume(tx, now, region, id, catalog.EBSVolumeChange{SizeGiB: q.size, IOPS: q.iops, Throughput: q.rate, Type: q.parameters["VolumeType"]})
		out.Modification = &ec2VolumeModification{VolumeID: id, State: "completed", Progress: 100, Started: ec2Time(now), Ended: ec2Time(now),
			TargetSize: after.SizeGiB, TargetIOPS: after.PerformanceIOPS(), TargetType: after.Type, TargetThroughput: after.Throughput,
			OriginalSize: before.SizeGiB, OriginalIOPS: before.PerformanceIOPS(), OriginalType: before.Type, OriginalThroughput: before.Throughput}
		return out, err
	case ec2DeleteVolume, ec2DeleteSnapshot:
		out.Return = &done
		return out, catalog.DeleteEBS(tx, now, q.kind, region, id)
	case ec2CreateSnapshot:
		snapshot, err := catalog.SnapshotEBSVolume(tx, now, catalog.EBSSnapshot{ID: id, Region: region, VolumeID: q.parameters["VolumeId"], Description: q.parameters["Description"], Tags: q.tags})
		return &ec2CreateSnapshotResponse{ec2Snapshot: ec2SnapshotRecord(snapshot)}, err
	case ec2CopySnapshot:
		snapshot, err := catalog.CopyEBSSnapshot(tx, now, catalog.EBSSnapshot{ID: id, Region: region, Description: q.parameters["Description"], Tags: q.tags}, q.parameters["SourceRegion"], q.parameters["SourceSnapshotId"])
		out.CopyID, out.CopyTags = snapshot.ID, ec2ReadTags(snapshot.Tags)
		return out, err
	case ec2DescribeVolumes:
		volumes, err := catalog.EBSVolumes(tx, region)
		if err != nil {
			return nil, err
		}
		rows := make([]ec2BlockStoreRow, len(volumes))
		for i, v := range volumes {
			rows[i] = ec2BlockStoreRow{v.Seq, v.ID, map[string]string{"availability-zone": v.Zone, "encrypted": "false", "size": fmt.Sprint(v.SizeGiB),
				"snapshot-id": v.SnapshotID, "status": "available", "volume-id": v.ID, "volume-type": v.Type}, v.Tags}
		}
		chosen, next, err := q.selectRows(action, region, now, rows)
		out.Volumes, out.NextToken = &ec2VolumeSet{}, next
		for _, i := range chosen {
			out.Volumes.Items = append(out.Volumes.Items, ec2VolumeRecord(volumes[i]))
		}
		return out, err
	case ec2DescribeSnapshots:
		snapshots, err := catalog.EBSSnapshots(tx, region, now)
		if err != nil {
			return nil, err
		}
		if len(q.owners) > 0 && !slices.Contains(q.owners, "self") && !slices.Contains(q.owners, "000000000000") {
			snapshots = nil // The simulator has no snapshot of another owner.
		}
		rows := make([]ec2BlockStoreRow, len(snapshots))
		for i, v := range snapshots {
			rows[i] = ec2BlockStoreRow{v.Seq, v.ID, map[string]string{"description": v.Description, "encrypted": "false", "owner-id": "000000000000",
				"snapshot-id": v.ID, "status": v.State, "storage-tier": v.StorageTier, "volume-id": v.VolumeID, "volume-size": fmt.Sprint(v.SizeGiB)}, v.Tags}
		}
		chosen, next, err := q.selectRows(action, region, now, rows)
		out.Snapshots, out.NextToken = &ec2SnapshotSet{}, next
		for _, i := range chosen {
			out.Snapshots.Items = append(out.Snapshots.Items, ec2SnapshotRecord(snapshots[i]))
		}
		return out, err
	}
	return nil, ec2Invalid("UnsupportedOperation", "Unsupported EBS operation.")
}

// mutateEC2BlockStoreTag changes one tag of a volume or snapshot.
func (s *StackStore) mutateEC2BlockStoreTag(ctx context.Context, action, region string, q ec2NativeTagQuery) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	err = catalog.ChangeEBSTags(tx, q.resourceType, region, q.id, time.Now(), func(tags map[string]string) {
		if action == ec2CreateVPCTag {
			tags[q.key] = q.value
		} else if !q.hasValue || tags[q.key] == q.value {
			delete(tags, q.key)
		}
	})
	var refused *catalog.EBSFailure
	if errors.As(err, &refused) {
		return ec2Invalid(refused.Code, refused.Message)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}
