package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Storage Gateway keeps gateways, tapes, cached volumes and NFS file shares
// as rows of aws_catalog_resources, so the generic tag operations reach them
// by ARN. A gateway is the simulator's local appliance: it is activated with
// a single-use key that the appliance endpoint issues and reports one loopback
// network interface and two local disks. Only file shares serve a storage
// protocol, in storagegateway_files.go.
const sgwModel = "storagegateway"

const sgwSchema = `
CREATE TABLE IF NOT EXISTS aws_storagegateway_activation_keys(
 activation_key TEXT PRIMARY KEY,
 region TEXT NOT NULL,
 issued_ms INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS aws_storagegateway_barcodes(
 region TEXT NOT NULL,
 barcode TEXT NOT NULL,
 PRIMARY KEY(region, barcode));
CREATE TABLE IF NOT EXISTS aws_storagegateway_tokens(
 region TEXT NOT NULL,
 operation TEXT NOT NULL,
 token TEXT NOT NULL,
 fingerprint TEXT NOT NULL,
 result TEXT NOT NULL,
 created_ms INTEGER NOT NULL,
 PRIMARY KEY(region, operation, token));
`

const (
	gib = int64(1) << 30
	tib = int64(1) << 40
	// Documented in "Storage Gateway endpoints and quotas" (sg.html).
	sgwTapeMin          = 100 * gib
	sgwTapeMax          = 15 * tib
	sgwTapesPerGateway  = 1500
	sgwTapeBytesPerGW   = 1024 * tib
	sgwVolumeMax        = 32 * tib
	sgwVolumesPerGW     = 32
	sgwSharesPerGateway = 50
	// Documented in "Getting an activation key": keys expire in 30 minutes if unused.
	sgwKeyLifetime = 30 * time.Minute
	// Simulator choices, stated in the service Bounds.
	sgwPendingKeys     = 100
	sgwGatewaysPerReg  = 20
	sgwBarcodesPerReg  = 10000
	sgwTokensPerReg    = 10000
	sgwTokenLifetime   = 24 * time.Hour
	sgwDefaultPage     = 100
	sgwDiskBytes       = 150 * gib
	sgwApplianceIPv4   = "127.0.0.1"
	sgwISCSIPort       = 3260
	sgwTargetIQNPrefix = "iqn.1997-05.com.amazon:"
)

var (
	sgwTimezone   = regexp.MustCompile(`^GMT(?:[+-](?:[0-9]|1[0-4]):[0-5][0-9])?$`)
	sgwShareName  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	sgwBucketARN  = regexp.MustCompile(`^arn:aws:s3:::([a-z0-9][a-z0-9.-]{1,61}[a-z0-9])(/(?:[^/]+/)*)?$`)
	sgwKeyAlpha   = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	sgwGatewayIDs = []string{"STORED", "CACHED", "VTL", "FILE_S3"}
)

// sgwDiskLayout is the simulator appliance's fixed set of local disks.
var sgwDiskLayout = []map[string]any{
	{"DiskId": "pci-0000:03:00.0-scsi-0:0:1:0", "DiskPath": "/dev/sdb", "DiskNode": "SCSI (0:1)"},
	{"DiskId": "pci-0000:03:00.0-scsi-0:0:2:0", "DiskPath": "/dev/sdc", "DiskNode": "SCSI (0:2)"},
}

func (e *Engine) storageGatewayInit() error {
	_, err := e.store.db.Exec(sgwSchema + sgwFilesSchema)
	return err
}

// sgwFault is InvalidGatewayRequestException with an ErrorCode value of the
// model. Which ErrorCode AWS sends for each case is not documented.
func sgwFault(code, format string, args ...any) error {
	f := &fault{kind: "validation", code: "InvalidGatewayRequestException", message: fmt.Sprintf(format, args...)}
	if code != "" {
		f.fields = map[string]any{"error": map[string]any{"errorCode": code}}
	}
	return f
}

func sgwRandom(alphabet string, n int) (string, error) {
	out := make([]byte, n)
	for i := range out {
		k, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", err
		}
		out[i] = alphabet[k.Int64()]
	}
	return string(out), nil
}

func sgwHexID(prefix string) (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + strings.ToUpper(hex.EncodeToString(b[:])), nil
}

// sgwInt reads a stored integer; stored documents decode numbers as json.Number.
func sgwInt(value any) int64 {
	n, _ := value.(json.Number)
	i, _ := n.Int64()
	return i
}

func sgwTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z07:00") }

// IssueStorageGatewayActivationKey is the simulator appliance's activation
// endpoint: it returns a single-use key for one Region that expires in 30
// minutes if unused, as the user guide documents for a gateway VM.
func (e *Engine) IssueStorageGatewayActivationKey(ctx context.Context, region string) (string, error) {
	served := false
	for _, b := range e.bindings {
		served = served || b.spec.Model == sgwModel
	}
	if !served {
		return "", errors.New("storage gateway is not served")
	}
	if !slices.Contains(e.cfg.Regions, region) {
		return "", core.Fail("InvalidGatewayRequestException", "activationRegion is not a Region of this simulator.")
	}
	key, err := sgwActivationKey()
	if err != nil {
		return "", err
	}
	now := e.cfg.Now().UTC()
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM aws_storagegateway_activation_keys WHERE issued_ms<=?", now.Add(-sgwKeyLifetime).UnixMilli()); err != nil {
		return "", err
	}
	var pending int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM aws_storagegateway_activation_keys WHERE region=?", region).Scan(&pending); err != nil {
		return "", err
	}
	if pending >= sgwPendingKeys {
		return "", core.Fail("InvalidGatewayRequestException", "The appliance holds the simulator's maximum of 100 unused activation keys for this Region.")
	}
	if err := exactlyOne(tx.ExecContext(ctx, "INSERT INTO aws_storagegateway_activation_keys(activation_key,region,issued_ms) VALUES(?,?,?)", key, region, now.UnixMilli())); err != nil {
		return "", err
	}
	return key, tx.Commit()
}

func sgwActivationKey() (string, error) {
	groups := make([]string, 5)
	for i := range groups {
		group, err := sgwRandom(sgwKeyAlpha, 5)
		if err != nil {
			return "", err
		}
		groups[i] = group
	}
	return strings.Join(groups, "-"), nil
}

// sgwText refuses control characters anywhere in the input: the model leaves
// several free-text members without a pattern.
func sgwText(value any) error {
	switch v := value.(type) {
	case string:
		for _, r := range v {
			if unicode.IsControl(r) {
				return sgwFault("InvalidParameters", "Control characters are not accepted.")
			}
		}
	case []any:
		for _, item := range v {
			if err := sgwText(item); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, item := range v {
			if err := sgwText(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// sgwCheck runs before authorization and sees only the input.
func sgwCheck(input map[string]any) error {
	if err := sgwText(input); err != nil {
		return err
	}
	tags, _ := input["Tags"].([]any)
	if len(tags) > maxTagsPerResource {
		return sgwFault("InvalidParameters", "At most 50 tags can be assigned.")
	}
	seen := map[string]bool{}
	for _, item := range tags {
		key := dataText(item.(map[string]any)["Key"])
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return sgwFault("InvalidParameters", "Tag keys can't start with aws:.")
		}
		if seen[key] {
			return sgwFault("InvalidParameters", "Tag key %s is repeated.", key)
		}
		seen[key] = true
	}
	return nil
}

func (q *request) sgwTags() map[string]string {
	if _, ok := q.input["Tags"]; !ok {
		return map[string]string{}
	}
	return q.tagsFrom("Tags", q.input["Tags"])
}

func (q *request) sgwARN(kind, id string) string {
	return "arn:aws:storagegateway:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + id
}

// sgwFind reads one row of a kind by its exact ARN in the request's Region.
func (q *request) sgwFind(db querier, kind, arn string) (row, bool, error) {
	r, err := findARN(db, sgwModel, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	if err != nil {
		return row{}, false, err
	}
	return r, r.Kind == kind && r.Region == q.region, nil
}

func sgwGatewayMissing(arn string) error {
	return sgwFault("GatewayNotFound", "The gateway %s was not found.", arn)
}

// sgwGateway authorizes the operation on the gateway ARN as given, then
// reads it. Only StartGateway, DescribeGatewayInformation and ListGateways
// work on a gateway that is shut down, as ShutdownGateway documents.
func (q *request) sgwGateway(arn string) (row, error) {
	if err := q.authorize(arn); err != nil {
		return row{}, err
	}
	return q.sgwGatewayRead(q.readStore(), arn)
}

func (q *request) sgwGatewayRead(db querier, arn string) (row, error) {
	gw, ok, err := q.sgwFind(db, "gateway", arn)
	if err != nil {
		return row{}, err
	}
	if !ok {
		return row{}, sgwGatewayMissing(arn)
	}
	if gw.Document["GatewayState"] == "SHUTDOWN" && q.op.Name != "StartGateway" && q.op.Name != "DescribeGatewayInformation" {
		return row{}, sgwFault("GatewayNotConnected", "The gateway %s is shut down; start it with StartGateway first.", arn)
	}
	return gw, nil
}

// sgwFresh rereads the gateway inside a write transaction: it must still be
// the same gateway (same sequence number) and pass the same state checks.
func (q *request) sgwFresh(tx *sql.Tx, gw row) (row, error) {
	fresh, err := q.sgwGatewayRead(tx, gw.ARN)
	if err != nil {
		return row{}, err
	}
	if fresh.Seq != gw.Seq {
		return row{}, sgwGatewayMissing(gw.ARN)
	}
	return fresh, nil
}

func sgwType(gw row) string { return dataText(gw.Document["GatewayType"]) }

func sgwRequireType(gw row, types ...string) error {
	if !slices.Contains(types, sgwType(gw)) {
		return sgwFault("NotSupported", "This operation is not supported by a %s gateway.", sgwType(gw))
	}
	return nil
}

func sgwDisks(gw row) []map[string]any {
	items, _ := gw.Document["Disks"].([]any)
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if disk, ok := item.(map[string]any); ok {
			out = append(out, disk)
		}
	}
	return out
}

func sgwHasCache(gw row) bool {
	for _, disk := range sgwDisks(gw) {
		if disk["DiskAllocationType"] == "CACHE_STORAGE" {
			return true
		}
	}
	return false
}

func sgwRequireCache(gw row) error {
	if !sgwHasCache(gw) {
		return sgwFault("NoDisksAvailable", "Cache storage must be allocated to the gateway with AddCache first.")
	}
	return nil
}

func (q *request) sgwProject(out map[string]any) map[string]any {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, _ := enc.project(q.official.Output, out, 0)
	return projected.(map[string]any)
}

func (q *request) sgwRenderTags(r row) []any {
	return q.renderTags("Tags", r.Tags).([]any)
}

// ---- Gateways ----

func sgwActivate(q *request) (map[string]any, error) {
	if q.input["GatewayRegion"] != q.region {
		return nil, sgwFault("RegionInvalid", "GatewayRegion must be the Region the request is sent to (%s).", q.region)
	}
	if !sgwTimezone.MatchString(dataText(q.input["GatewayTimezone"])) {
		return nil, sgwFault("InvalidParameters", "GatewayTimezone must be GMT, GMT-hr:mm or GMT+hr:mm.")
	}
	gatewayType := "CACHED"
	if value, ok := q.input["GatewayType"].(string); ok {
		gatewayType = value
	}
	if gatewayType == "FILE_FSX_SMB" {
		return nil, sgwFault("NotSupported", "Amazon FSx File Gateway is no longer available to new customers.")
	}
	if !slices.Contains(sgwGatewayIDs, gatewayType) {
		return nil, sgwFault("InvalidParameters", "GatewayType must be STORED, CACHED, VTL or FILE_S3.")
	}
	if value, ok := q.input["TapeDriveType"]; ok && value != "IBM-ULT3580-TD5" {
		return nil, sgwFault("InvalidParameters", "TapeDriveType must be IBM-ULT3580-TD5.")
	}
	if value, ok := q.input["MediumChangerType"]; ok && !slices.Contains([]string{"STK-L700", "AWS-Gateway-VTL", "IBM-03584L32-0402"}, dataText(value)) {
		return nil, sgwFault("InvalidParameters", "MediumChangerType must be STK-L700, AWS-Gateway-VTL or IBM-03584L32-0402.")
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	id, err := sgwHexID("sgw-")
	if err != nil {
		return nil, err
	}
	arn := q.sgwARN("gateway", id)
	tags := q.sgwTags()
	if len(tags) > 0 {
		if err := q.authorizeAction("storagegateway:AddTagsToResource", arn); err != nil {
			return nil, err
		}
	}
	key := dataText(q.input["ActivationKey"])
	now := q.now()
	disks := make([]any, 0, len(sgwDiskLayout))
	for _, layout := range sgwDiskLayout {
		disk := map[string]any{"DiskStatus": "present", "DiskSizeInBytes": sgwDiskBytes, "DiskAttributeList": []any{}}
		for k, v := range layout {
			disk[k] = v
		}
		disks = append(disks, disk)
	}
	document := map[string]any{
		"GatewayARN": arn, "GatewayId": id, "GatewayName": q.input["GatewayName"], "GatewayTimezone": q.input["GatewayTimezone"],
		"GatewayType": gatewayType, "GatewayState": "RUNNING", "GatewayOperationalState": "ACTIVE",
		"HostEnvironment": "OTHER", "EndpointType": "STANDARD",
		"GatewayNetworkInterfaces": []any{map[string]any{"Ipv4Address": sgwApplianceIPv4}},
		"Disks":                    disks, "ActivatedDate": sgwTime(now),
	}
	for _, member := range []string{"TapeDriveType", "MediumChangerType"} {
		if value, ok := q.input[member]; ok {
			document[member] = value
		}
	}
	err = q.commit(func(tx *sql.Tx) error {
		var region string
		var issued int64
		err := tx.QueryRowContext(q.ctx, "SELECT region,issued_ms FROM aws_storagegateway_activation_keys WHERE activation_key=?", key).Scan(&region, &issued)
		if errors.Is(err, sql.ErrNoRows) {
			return sgwFault("ActivationKeyNotFound", "The activation key was not issued by the local appliance or was already used.")
		}
		if err != nil {
			return err
		}
		if !now.Before(time.UnixMilli(issued).Add(sgwKeyLifetime)) {
			return sgwFault("ActivationKeyExpired", "The activation key expired 30 minutes after it was issued.")
		}
		if region != q.region {
			return sgwFault("ActivationKeyInvalid", "The activation key was issued for another Region.")
		}
		count, err := countKind(tx, sgwModel, q.region, "gateway", "")
		if err != nil {
			return err
		}
		if count >= sgwGatewaysPerReg {
			return sgwFault("", "The simulator holds at most %d gateways per Region.", sgwGatewaysPerReg)
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_storagegateway_activation_keys WHERE activation_key=?", key)); err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		return insertRow(tx, row{Service: sgwModel, Region: q.region, Kind: "gateway", ID: id, Name: dataText(q.input["GatewayName"]), ARN: arn, Document: document, Tags: tags, Seq: seq})
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"GatewayARN": arn}, nil
}

func sgwDescribeGateway(q *request) (map[string]any, error) {
	gw, err := q.sgwGateway(dataText(q.input["GatewayARN"]))
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	for k, v := range gw.Document {
		out[k] = v
	}
	out["Tags"] = q.sgwRenderTags(gw)
	return q.sgwProject(out), nil
}

// sgwPage cuts a list sorted by key after a marker bound to the operation,
// Region and scope of the request that issued it.
func (q *request) sgwPage(items []row, key func(row) string, scope string) ([]row, string, error) {
	sort.SliceStable(items, func(i, j int) bool { return key(items[i]) < key(items[j]) })
	digest := pageDigest(q.op.Name, q.region, scope)
	after := ""
	if marker, ok := q.input["Marker"].(string); ok {
		raw, err := hex.DecodeString(strings.TrimPrefix(marker, digest))
		if !strings.HasPrefix(marker, digest) || err != nil || len(raw) == 0 {
			return nil, "", sgwFault("InvalidParameters", "The marker is not valid for this request.")
		}
		after = string(raw)
	}
	limit := sgwDefaultPage
	if n, ok := q.input["Limit"].(int64); ok && n < int64(limit) {
		limit = int(n)
	}
	page := []row{}
	for _, item := range items {
		if after != "" && key(item) <= after {
			continue
		}
		if len(page) == limit {
			return page, digest + hex.EncodeToString([]byte(key(page[len(page)-1]))), nil
		}
		page = append(page, item)
	}
	return page, "", nil
}

func (q *request) sgwRegionRows(kind string) ([]row, error) {
	rows, err := listKind(q.readStore(), sgwModel, kind)
	if err != nil {
		return nil, err
	}
	out := rows[:0]
	for _, r := range rows {
		if r.Region == q.region {
			out = append(out, r)
		}
	}
	return out, nil
}

func sgwByARN(r row) string { return r.ARN }

func sgwListGateways(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := q.sgwRegionRows("gateway")
	if err != nil {
		return nil, err
	}
	page, next, err := q.sgwPage(rows, sgwByARN, "")
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, gw := range page {
		items = append(items, gw.Document)
	}
	out := map[string]any{"Gateways": items}
	if next != "" {
		out["Marker"] = next
	}
	return q.sgwProject(out), nil
}

// sgwSetState runs ShutdownGateway and StartGateway.
func sgwSetState(q *request) (map[string]any, error) {
	arn := dataText(q.input["GatewayARN"])
	gw, err := q.sgwGateway(arn)
	if err != nil {
		return nil, err
	}
	state := "RUNNING"
	if q.op.Name == "ShutdownGateway" {
		state = "SHUTDOWN"
		if sgwType(gw) == "FILE_S3" {
			return nil, sgwFault("NotSupported", "ShutdownGateway cannot shut down an S3 File Gateway.")
		}
	}
	if gw.Document["GatewayState"] != state {
		gw.Document["GatewayState"] = state
		if err := q.commit(func(tx *sql.Tx) error { return updateRow(tx, gw) }); err != nil {
			return nil, err
		}
	}
	return map[string]any{"GatewayARN": gw.ARN}, nil
}

// sgwDeleteGateway removes the gateway with its tapes, volumes and file
// shares. Barcodes stay used.
func sgwDeleteGateway(q *request) (map[string]any, error) {
	gw, err := q.sgwGateway(dataText(q.input["GatewayARN"]))
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if err := deleteRow(tx, gw); err != nil {
			return err
		}
		return deleteChildren(tx, sgwModel, q.region, gw.ARN, []string{"tape", "volume", "fileShare"})
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"GatewayARN": gw.ARN}, nil
}

func sgwListLocalDisks(q *request) (map[string]any, error) {
	gw, err := q.sgwGateway(dataText(q.input["GatewayARN"]))
	if err != nil {
		return nil, err
	}
	disks := []any{}
	for _, disk := range sgwDisks(gw) {
		disks = append(disks, disk)
	}
	return q.sgwProject(map[string]any{"GatewayARN": gw.ARN, "Disks": disks}), nil
}

func sgwAddCache(q *request) (map[string]any, error) {
	gw, err := q.sgwGateway(dataText(q.input["GatewayARN"]))
	if err != nil {
		return nil, err
	}
	if err := sgwRequireType(gw, "CACHED", "VTL", "FILE_S3"); err != nil {
		return nil, err
	}
	ids, _ := q.input["DiskIds"].([]any)
	if len(ids) == 0 {
		return nil, sgwFault("InvalidParameters", "DiskIds must name at least one disk.")
	}
	disks := sgwDisks(gw)
	chosen := map[string]bool{}
	for _, item := range ids {
		id := dataText(item)
		if chosen[id] {
			return nil, sgwFault("InvalidParameters", "Disk %s is named twice.", id)
		}
		chosen[id] = true
		found := false
		for _, disk := range disks {
			if disk["DiskId"] == id {
				found = true
				if _, allocated := disk["DiskAllocationType"]; allocated {
					return nil, sgwFault("DiskAlreadyAllocated", "Disk %s is already allocated.", id)
				}
			}
		}
		if !found {
			return nil, sgwFault("DiskDoesNotExist", "Disk %s is not a local disk of the gateway.", id)
		}
	}
	list := make([]any, 0, len(disks))
	for _, disk := range disks {
		copied := map[string]any{}
		for k, v := range disk {
			copied[k] = v
		}
		if chosen[dataText(disk["DiskId"])] {
			copied["DiskAllocationType"] = "CACHE_STORAGE"
		}
		list = append(list, copied)
	}
	gw.Document["Disks"] = list
	if err := q.commit(func(tx *sql.Tx) error { return updateRow(tx, gw) }); err != nil {
		return nil, err
	}
	return map[string]any{"GatewayARN": gw.ARN}, nil
}

// ---- Client tokens ----

// sgwReplay returns the stored result of an earlier request with the same
// client token, or refuses a token reused with other parameters.
func (q *request) sgwReplay(db querier, fp string) (string, bool, error) {
	var stored, result string
	var created int64
	err := db.QueryRow("SELECT fingerprint,result,created_ms FROM aws_storagegateway_tokens WHERE region=? AND operation=? AND token=?",
		q.region, q.op.Name, dataText(q.input["ClientToken"])).Scan(&stored, &result, &created)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !q.now().Before(time.UnixMilli(created).Add(sgwTokenLifetime)) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if stored != fp {
		return "", false, sgwFault("InvalidParameters", "ClientToken was already used with other parameters.")
	}
	return result, true, nil
}

func (q *request) sgwRemember(tx *sql.Tx, fp, result string) error {
	now := q.now()
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_storagegateway_tokens WHERE region=? AND created_ms<=?", q.region, now.Add(-sgwTokenLifetime).UnixMilli()); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_storagegateway_tokens WHERE region=?", q.region).Scan(&n); err != nil {
		return err
	}
	if n >= sgwTokensPerReg {
		return sgwFault("", "The simulator remembers at most %d client tokens per Region for 24 hours.", sgwTokensPerReg)
	}
	_, err := tx.ExecContext(q.ctx, `INSERT INTO aws_storagegateway_tokens(region,operation,token,fingerprint,result,created_ms) VALUES(?,?,?,?,?,?)
		ON CONFLICT(region,operation,token) DO UPDATE SET fingerprint=excluded.fingerprint,result=excluded.result,created_ms=excluded.created_ms`,
		q.region, q.op.Name, dataText(q.input["ClientToken"]), fp, result, now.UnixMilli())
	return err
}

// sgwEncryption checks KMSEncrypted and KMSKey of a tape or volume: the key
// "can only be set when KMSEncrypted is true" and "must be set if
// KMSEncrypted is true". The key is stored without resolving it.
func (q *request) sgwEncryption() error {
	_, hasKey := q.input["KMSKey"]
	if encrypted, _ := q.input["KMSEncrypted"].(bool); encrypted != hasKey {
		return sgwFault("InvalidParameters", "KMSKey must be set exactly when KMSEncrypted is true.")
	}
	return nil
}

func (q *request) sgwNoSource(members ...string) error {
	for _, member := range members {
		if _, ok := q.input[member]; ok {
			return sgwFault("NotSupported", "%s is not supported: the simulator keeps no snapshots or recovery points.", member)
		}
	}
	return nil
}
