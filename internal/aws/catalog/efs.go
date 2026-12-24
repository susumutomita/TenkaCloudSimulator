package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Amazon Elastic File System: file systems, access points and mount targets.
//
// File systems and access points are rows of aws_catalog_resources (kind
// fileSystem and accessPoint), so the rows written by the previous, generic
// release keep loading. Mount targets have no ARN and live in their own
// table, which references the file system row. The simulator serves no NFS
// endpoint: a mount target records the subnet, Availability Zone, VPC and an
// address of the native EC2 subnet, and nothing listens on that address. File
// contents are reached only through the local path of efs_files.go.
const efsModel = "efs"

const efsSchema = `
CREATE TABLE IF NOT EXISTS aws_efs_mount_targets(
 id TEXT NOT NULL PRIMARY KEY, region TEXT NOT NULL,
 file_system TEXT NOT NULL REFERENCES aws_catalog_resources(arn),
 subnet TEXT NOT NULL, vpc TEXT NOT NULL, zone TEXT NOT NULL, ip TEXT NOT NULL,
 groups TEXT NOT NULL, seq INTEGER NOT NULL,
 UNIQUE(file_system, zone), UNIQUE(region, subnet, ip));
CREATE INDEX IF NOT EXISTS aws_efs_mount_targets_fs ON aws_efs_mount_targets(file_system, seq);
`

// Documented quotas (Amazon EFS quotas page and the EFS endpoints and quotas
// page of the AWS General Reference) and documented page sizes.
const (
	efsMaxFileSystems       = 1000  // file systems per account per Region
	efsMaxAccessPoints      = 10000 // access points per file system
	efsMaxSecurityGroups    = 5     // security groups per mount target
	efsMaxTags              = 50    // tags per file system
	efsFileSystemPage       = 100   // DescribeFileSystems: "automatically set to 100"
	efsAccessPointPage      = 100   // DescribeAccessPoints: default 100
	efsMountTargetPage      = 10    // DescribeMountTargets: "automatically set to 10"
	efsMountTargetMaxPage   = 100   // "paginated at 100 per page"
	efsTagPage              = 100   // ListTagsForResource: default 100
	efsThroughputWaitMillis = 24 * 3600 * 1000
)

// efsHighThroughputRegions allow 3,414 MiBps of provisioned throughput; every
// other Region allows 1,024 (EFS endpoints and quotas page).
var efsHighThroughputRegions = map[string]bool{"us-east-1": true, "us-east-2": true, "us-west-2": true, "eu-west-1": true}

var (
	efsFileSystemID  = regexp.MustCompile(`^fs-[0-9a-f]{8,40}$`)
	efsAccessPointID = regexp.MustCompile(`^fsap-[0-9a-f]{8,40}$`)
	// efsTagKeyChars is the character class of the official TagKey pattern
	// ^(?![aA]{1}[wW]{1}[sS]{1}:)([\p{L}\p{Z}\p{N}_.:/=+\-@]+)$, whose
	// lookahead RE2 cannot compile; the aws: prefix is checked separately.
	efsTagKeyChars = regexp.MustCompile(`^[\p{L}\p{Z}\p{N}_.:/=+\-@]+$`)
	// efsPathSegment is one segment of the official RootDirectory Path
	// pattern ^(\/|(\/(?!\.)+[^$#<>;`|&?{}^*/\n]+){1,4})$ without its
	// lookahead; the leading-period rule is checked separately.
	efsPathSegment = regexp.MustCompile("^[^$#<>;`|&?{}^*/\\n]+$")
)

// EFSNetworkRequest names the native EC2 resources one mount target write
// uses. SubnetID resolves the subnet; when it is empty, VPCID names the VPC
// the security groups must belong to.
type EFSNetworkRequest struct {
	Region, SubnetID, VPCID string
	SecurityGroupIDs        []string
}

// EFSSubnet is a native EC2 subnet as a mount target sees it.
type EFSSubnet struct {
	VPCID, AvailabilityZone, CIDR string
}

// EFSNetworkProblem is a refusal the native EC2 store reports with the EFS
// error code it maps to (SubnetNotFound or SecurityGroupNotFound).
type EFSNetworkProblem struct{ Code, Message string }

func (p *EFSNetworkProblem) Error() string { return p.Message }

// efsFS is the stored document of a file system. Members of the official
// description that are derived on read (lifecycle state, mount target count,
// size, name and tags) are not stored; rows of the previous release carry
// them and they are ignored.
type efsFS struct {
	FileSystemId                 string         `json:"FileSystemId"`
	FileSystemArn                string         `json:"FileSystemArn"`
	OwnerId                      string         `json:"OwnerId"`
	CreationToken                string         `json:"CreationToken,omitempty"`
	CreationTime                 string         `json:"CreationTime"`
	PerformanceMode              string         `json:"PerformanceMode"`
	ThroughputMode               string         `json:"ThroughputMode"`
	ProvisionedThroughputInMibps *float64       `json:"ProvisionedThroughputInMibps,omitempty"`
	Encrypted                    bool           `json:"Encrypted"`
	KmsKeyId                     string         `json:"KmsKeyId,omitempty"`
	AvailabilityZoneName         string         `json:"AvailabilityZoneName,omitempty"`
	FileSystemProtection         map[string]any `json:"FileSystemProtection,omitempty"`
	// ThroughputChangedMS is the engine time of the last throughput mode
	// change or provisioned throughput decrease (simulator state).
	ThroughputChangedMS int64 `json:"SimulatorThroughputChangedMS,omitempty"`
	// Policy is the file system policy as it was put; empty while the default
	// policy is in effect.
	Policy string `json:"SimulatorPolicy,omitempty"`
}

func efsNotFound(code, what, id string) error {
	return &fault{kind: "notfound", code: code, message: fmt.Sprintf("%s '%s' does not exist.", what, id)}
}

func efsBad(format string, args ...any) error {
	return &fault{kind: "validation", code: "BadRequest", message: fmt.Sprintf(format, args...)}
}

// efsText refuses control characters in a text member that is stored. The
// model patterns (.+) accept U+0000, which SQLite length() stops at.
func efsText(member, value string) error {
	for _, r := range value {
		if unicode.IsControl(r) {
			return efsBad("%s must not contain control characters.", member)
		}
	}
	return nil
}

func (q *request) efsARN(kind, id string) string {
	return "arn:aws:elasticfilesystem:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + id
}

// efsLocalID turns an identifier given as an ID or as an ARN of this Region
// and account into an ID. An ARN of another Region or account names no local
// resource: ok is false and the caller answers not found.
func (q *request) efsLocalID(kind, value string) (id string, ok bool) {
	if !strings.HasPrefix(value, "arn:") {
		return value, true
	}
	prefix := "arn:aws:elasticfilesystem:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/"
	id, ok = strings.CutPrefix(value, prefix)
	return id, ok
}

func (q *request) efsProject(shape string, value map[string]any) (map[string]any, error) {
	raw, _ := json.Marshal(value)
	var normalized map[string]any
	_ = json.Unmarshal(raw, &normalized)
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(shape, normalized, 0)
	if !ok {
		return nil, errors.New("invalid Amazon EFS output")
	}
	return out.(map[string]any), nil
}

func (q *request) efsRow(db querier, kind, id string) (row, bool, error) {
	r, err := scanRow(db.QueryRow("SELECT "+columns+" FROM aws_catalog_resources WHERE service='efs' AND region=? AND kind=? AND id=?", q.region, kind, id))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	return r, err == nil, err
}

var efsPerformanceModes = map[string]bool{"generalPurpose": true, "maxIO": true}
var efsThroughputModes = map[string]bool{"bursting": true, "provisioned": true, "elastic": true}

func efsDecodeFS(r row) (efsFS, error) {
	var fs efsFS
	if err := decodeDoc(r.Document, &fs); err != nil || fs.FileSystemId != r.ID || !efsPerformanceModes[fs.PerformanceMode] || !efsThroughputModes[fs.ThroughputMode] {
		return fs, errors.New("stored Amazon EFS file system is invalid")
	}
	if _, err := time.Parse(time.RFC3339Nano, fs.CreationTime); err != nil {
		return fs, errors.New("stored Amazon EFS file system is invalid")
	}
	return fs, nil
}

// efsTarget resolves the file system named by a member and authorizes the
// operation on its ARN before disclosing whether it exists.
func (q *request) efsTarget(member string) (row, efsFS, error) {
	given, _ := q.input[member].(string)
	id, local := q.efsLocalID("file-system", given)
	target := given
	if !strings.HasPrefix(given, "arn:") {
		target = q.efsARN("file-system", id)
	}
	// The row is read before authorization; the write transaction checks
	// that it is still the same row.
	r, found, err := q.efsRow(q.e.store.db, "fileSystem", id)
	if err != nil {
		return row{}, efsFS{}, err
	}
	if err := q.authorize(target); err != nil {
		return row{}, efsFS{}, err
	}
	if !local {
		return row{}, efsFS{}, efsNotFound("FileSystemNotFound", "File system", given)
	}
	if !found {
		return row{}, efsFS{}, efsNotFound("FileSystemNotFound", "File system", id)
	}
	fs, err := efsDecodeFS(r)
	return r, fs, err
}

// efsSame re-reads an authorized row inside the write transaction. A row that
// was deleted or replaced by another resource with the same ID since it was
// authorized is reported as not found.
func (q *request) efsSame(tx *sql.Tx, authorized row, code, what string) (row, error) {
	r, found, err := q.efsRow(tx, authorized.Kind, authorized.ID)
	if err != nil {
		return row{}, err
	}
	if !found || r.ARN != authorized.ARN || r.Seq != authorized.Seq {
		return row{}, efsNotFound(code, what, authorized.ID)
	}
	return r, nil
}

// efsTagList renders a tag map as the official list, sorted by key.
func efsTagList(tags map[string]string) []any {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{"Key": k, "Value": tags[k]})
	}
	return out
}

// efsCheckTagKey restores the parts of the official TagKey pattern that the
// decoder cannot evaluate: the character class and the aws: prefix rule.
func efsCheckTagKey(key string) error {
	if !efsTagKeyChars.MatchString(key) {
		return efsBad("Tag key %q contains characters that are not allowed.", key)
	}
	if strings.HasPrefix(strings.ToLower(key), "aws:") {
		return efsBad("Tag keys must not start with aws:.")
	}
	return nil
}

// efsTagsFrom reads a Tags list. Keys must be unique within the request.
func efsTagsFrom(value any) (map[string]string, error) {
	out := map[string]string{}
	list, _ := value.([]any)
	for _, item := range list {
		tag, _ := item.(map[string]any)
		key, _ := tag["Key"].(string)
		text, _ := tag["Value"].(string)
		if err := efsCheckTagKey(key); err != nil {
			return nil, err
		}
		if _, dup := out[key]; dup {
			return nil, efsBad("Tag key %q is given more than once.", key)
		}
		out[key] = text
	}
	if len(out) > efsMaxTags {
		return nil, efsBad("A resource can have at most %d tags.", efsMaxTags)
	}
	return out, nil
}

// efsLegacyTokens reads the creation tokens the previous release kept only in
// the shared idempotency table, for rows whose document has none.
func (q *request) efsLegacyToken(db querier, arn string) (string, error) {
	var token string
	err := db.QueryRow("SELECT token FROM aws_catalog_idempotency WHERE service='efs' AND operation='CreateFileSystem' AND arn=? ORDER BY created LIMIT 1", arn).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return token, err
}

func (q *request) efsMountTargetCount(db querier, arn string) (int64, error) {
	var n int64
	err := db.QueryRow("SELECT count(*) FROM aws_efs_mount_targets WHERE file_system=?", arn).Scan(&n)
	return n, err
}

// efsDescribe builds the official description of a file system. The mount
// target count, size, Name and tags are read from current state.
func (q *request) efsDescribe(db querier, r row, fs efsFS) (map[string]any, error) {
	count, err := q.efsMountTargetCount(db, r.ARN)
	if err != nil {
		return nil, err
	}
	token := fs.CreationToken
	if token == "" {
		if token, err = q.efsLegacyToken(db, r.ARN); err != nil {
			return nil, err
		}
	}
	size, err := efsMeteredSize(db, r.ARN)
	if err != nil {
		return nil, err
	}
	protection := fs.FileSystemProtection
	if protection == nil {
		protection = map[string]any{"ReplicationOverwriteProtection": "ENABLED"}
	}
	out := map[string]any{
		"OwnerId": fs.OwnerId, "FileSystemId": r.ID, "FileSystemArn": r.ARN, "CreationTime": fs.CreationTime,
		"LifeCycleState": "available", "NumberOfMountTargets": count,
		"SizeInBytes":     map[string]any{"Value": size, "ValueInStandard": size, "ValueInIA": 0, "ValueInArchive": 0},
		"PerformanceMode": fs.PerformanceMode, "ThroughputMode": fs.ThroughputMode, "Encrypted": fs.Encrypted,
		"Tags": efsTagList(r.Tags), "FileSystemProtection": protection,
	}
	if token != "" {
		out["CreationToken"] = token
	}
	if name, ok := r.Tags["Name"]; ok {
		out["Name"] = name
	}
	if fs.ProvisionedThroughputInMibps != nil {
		out["ProvisionedThroughputInMibps"] = *fs.ProvisionedThroughputInMibps
	}
	if fs.KmsKeyId != "" {
		out["KmsKeyId"] = fs.KmsKeyId
	}
	if fs.AvailabilityZoneName != "" {
		out["AvailabilityZoneName"] = fs.AvailabilityZoneName
	}
	return out, nil
}

// efsThroughputLimit is the documented upper bound of provisioned throughput.
func (q *request) efsThroughputLimit() float64 {
	if efsHighThroughputRegions[q.region] {
		return 3414
	}
	return 1024
}

func (q *request) efsCheckProvisioned(value float64) error {
	if limit := q.efsThroughputLimit(); value > limit {
		return &fault{kind: "limit", code: "ThroughputLimitExceeded", message: fmt.Sprintf("Provisioned throughput can be at most %.0f MiBps in %s.", limit, q.region)}
	}
	return nil
}

func efsCreateFileSystem(q *request) (map[string]any, error) {
	if backup, ok := q.input["Backup"].(bool); ok && backup {
		return nil, efsBad("Automatic backups are not supported by the simulator; omit Backup or set it to false.")
	}
	token, _ := q.input["CreationToken"].(string)
	if err := efsText("CreationToken", token); err != nil {
		return nil, err
	}
	fs := efsFS{OwnerId: q.e.cfg.Account, CreationToken: token, PerformanceMode: "generalPurpose", ThroughputMode: "bursting",
		FileSystemProtection: map[string]any{"ReplicationOverwriteProtection": "ENABLED"}}
	if v, ok := q.input["PerformanceMode"].(string); ok {
		fs.PerformanceMode = v
	}
	if v, ok := q.input["ThroughputMode"].(string); ok {
		fs.ThroughputMode = v
	}
	fs.Encrypted, _ = q.input["Encrypted"].(bool)
	fs.KmsKeyId, _ = q.input["KmsKeyId"].(string)
	if fs.KmsKeyId != "" && !fs.Encrypted {
		return nil, efsBad("Encrypted must be true when KmsKeyId is specified.")
	}
	if v, ok := q.input["ProvisionedThroughputInMibps"].(float64); ok {
		fs.ProvisionedThroughputInMibps = &v
	}
	if (fs.ThroughputMode == "provisioned") != (fs.ProvisionedThroughputInMibps != nil) {
		return nil, efsBad("ProvisionedThroughputInMibps is required with, and only with, the provisioned throughput mode.")
	}
	if fs.ProvisionedThroughputInMibps != nil {
		if err := q.efsCheckProvisioned(*fs.ProvisionedThroughputInMibps); err != nil {
			return nil, err
		}
	}
	if zone, ok := q.input["AvailabilityZoneName"].(string); ok {
		if zone != q.region+"a" && zone != q.region+"b" && zone != q.region+"c" {
			return nil, &fault{kind: "validation", code: "UnsupportedAvailabilityZone", message: fmt.Sprintf("The simulator serves the Availability Zones %sa, %sb and %sc.", q.region, q.region, q.region)}
		}
		if _, ok := q.input["Backup"]; !ok {
			return nil, efsBad("One Zone file systems enable automatic backups by default, which the simulator does not support; set Backup to false.")
		}
		fs.AvailabilityZoneName = zone
	}
	if fs.PerformanceMode == "maxIO" && (fs.ThroughputMode == "elastic" || fs.AvailabilityZoneName != "") {
		return nil, efsBad("The maxIO performance mode is not supported for One Zone file systems or file systems that use Elastic throughput.")
	}
	tags, err := efsTagsFrom(q.input["Tags"])
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	id, err := newID("hex:17:fs-", "")
	if err != nil {
		return nil, err
	}
	arn := q.efsARN("file-system", id)
	if res := q.b.spec.resource("fileSystem"); len(tags) > 0 && res.TagOnCreate != "" {
		if err := q.authorizeAction(q.b.spec.IAMPrefix+":"+res.TagOnCreate, arn); err != nil {
			return nil, err
		}
	}
	fs.FileSystemId, fs.FileSystemArn = id, arn
	fs.CreationTime = q.now().Format(time.RFC3339Nano)
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		var existing string
		err := tx.QueryRow(`SELECT id FROM aws_catalog_resources WHERE service='efs' AND region=? AND kind='fileSystem' AND (json_extract(document,'$.CreationToken')=?
			OR arn IN (SELECT arn FROM aws_catalog_idempotency WHERE service='efs' AND region=? AND operation='CreateFileSystem' AND token=?)) ORDER BY seq LIMIT 1`,
			q.region, token, q.region, token).Scan(&existing)
		if err == nil {
			return &fault{kind: "conflict", code: "FileSystemAlreadyExists", message: "A file system with this creation token already exists.", fields: map[string]any{"FileSystemId": existing}}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		n, err := countKind(tx, efsModel, q.region, "fileSystem", "")
		if err != nil {
			return err
		}
		if n >= efsMaxFileSystems {
			return &fault{kind: "limit", code: "FileSystemLimitExceeded", message: fmt.Sprintf("An account can have at most %d file systems per Region.", efsMaxFileSystems)}
		}
		// A document of strings, numbers and booleans always encodes.
		doc, _ := encodeDoc(fs)
		r := row{Service: efsModel, Region: q.region, Kind: "fileSystem", ID: id, Name: id, ARN: arn, Document: doc, Tags: tags}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, r); err != nil {
			return err
		}
		out, err = q.efsDescribe(tx, r, fs)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.efsProject(q.official.Output, out)
}

// efsPage reads a page size member and a token member. A size above max is
// served as max, the page size the reference documents.
func (q *request) efsPage(sizeMember, tokenMember string, def, max int, scope string) (int, int64, error) {
	limit := def
	if n, ok := q.input[sizeMember].(int64); ok {
		limit = int(min(n, int64(max)))
	}
	after := int64(0)
	if token, ok := q.input[tokenMember].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return 0, 0, efsBad("The %s does not belong to this request.", tokenMember)
		}
	}
	return limit, after, nil
}

func efsDescribeFileSystems(q *request) (map[string]any, error) {
	given, byID := q.input["FileSystemId"].(string)
	token, byToken := q.input["CreationToken"].(string)
	scope := given + "\x00" + token
	limit, after, err := q.efsPage("MaxItems", "Marker", efsFileSystemPage, efsFileSystemPage, scope)
	if err != nil {
		return nil, err
	}
	var rows []row
	if byID {
		r, fs, err := q.efsTarget("FileSystemId")
		if err != nil {
			return nil, err
		}
		match := true
		if byToken {
			if match, err = q.efsTokenMatches(r, fs, token); err != nil {
				return nil, err
			}
		}
		if match {
			rows = append(rows, r)
		}
		after = 0
	} else {
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		query := "SELECT " + columns + " FROM aws_catalog_resources WHERE service='efs' AND region=? AND kind='fileSystem' AND seq>?"
		args := []any{q.region, after}
		if byToken {
			query += ` AND (json_extract(document,'$.CreationToken')=? OR arn IN (SELECT arn FROM aws_catalog_idempotency WHERE service='efs' AND region=? AND operation='CreateFileSystem' AND token=?))`
			args = append(args, token, q.region, token)
		}
		query += " ORDER BY seq LIMIT ?"
		args = append(args, limit+1)
		if rows, err = efsScanRows(q.e.store.db, query, args...); err != nil {
			return nil, err
		}
	}
	out := map[string]any{}
	if marker, ok := q.input["Marker"]; ok {
		out["Marker"] = marker
	}
	if len(rows) > limit {
		rows = rows[:limit]
		out["NextMarker"] = pageToken(q.op.Name, q.region, scope, rows[len(rows)-1].Seq)
	}
	list := []any{}
	for _, r := range rows {
		fs, err := efsDecodeFS(r)
		if err != nil {
			return nil, err
		}
		item, err := q.efsDescribe(q.e.store.db, r, fs)
		if err != nil {
			return nil, err
		}
		list = append(list, item)
	}
	out["FileSystems"] = list
	return q.efsProject(q.official.Output, out)
}

func (q *request) efsTokenMatches(r row, fs efsFS, token string) (bool, error) {
	if fs.CreationToken != "" {
		return fs.CreationToken == token, nil
	}
	legacy, err := q.efsLegacyToken(q.e.store.db, r.ARN)
	return legacy == token, err
}

func efsScanRows(db querier, query string, args ...any) ([]row, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []row{}
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func efsUpdateFileSystem(q *request) (map[string]any, error) {
	authorized, _, err := q.efsTarget("FileSystemId")
	if err != nil {
		return nil, err
	}
	mode, modeGiven := q.input["ThroughputMode"].(string)
	value, valueGiven := q.input["ProvisionedThroughputInMibps"].(float64)
	if valueGiven {
		if err := q.efsCheckProvisioned(value); err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		r, err := q.efsSame(tx, authorized, "FileSystemNotFound", "File system")
		if err != nil {
			return err
		}
		fs, err := efsDecodeFS(r)
		if err != nil {
			return err
		}
		next := fs.ThroughputMode
		if modeGiven {
			next = mode
		}
		if next == "provisioned" && !valueGiven && fs.ThroughputMode != "provisioned" {
			return efsBad("ProvisionedThroughputInMibps is required when changing to the provisioned throughput mode.")
		}
		if next != "provisioned" && valueGiven {
			return efsBad("ProvisionedThroughputInMibps applies only to the provisioned throughput mode.")
		}
		if next == "elastic" && fs.PerformanceMode == "maxIO" {
			return efsBad("The maxIO performance mode is not supported for file systems that use Elastic throughput.")
		}
		changed := next != fs.ThroughputMode
		decreased := valueGiven && fs.ProvisionedThroughputInMibps != nil && next == fs.ThroughputMode && value < *fs.ProvisionedThroughputInMibps
		now := q.now().UnixMilli()
		if (changed || decreased) && fs.ThroughputChangedMS != 0 && now-fs.ThroughputChangedMS < efsThroughputWaitMillis {
			return &fault{kind: "limit", code: "TooManyRequests", message: "Wait at least 24 hours after the last throughput mode change or provisioned throughput decrease."}
		}
		if changed || decreased {
			fs.ThroughputChangedMS = now
		}
		fs.ThroughputMode = next
		switch {
		case next != "provisioned":
			fs.ProvisionedThroughputInMibps = nil
		case valueGiven:
			fs.ProvisionedThroughputInMibps = &value
		}
		r.Document, _ = encodeDoc(fs)
		if err := updateRow(tx, r); err != nil {
			return err
		}
		out, err = q.efsDescribe(tx, r, fs)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.efsProject(q.official.Output, out)
}

func efsUpdateFileSystemProtection(q *request) (map[string]any, error) {
	authorized, _, err := q.efsTarget("FileSystemId")
	if err != nil {
		return nil, err
	}
	value, given := q.input["ReplicationOverwriteProtection"].(string)
	if value == "REPLICATING" {
		return nil, efsBad("REPLICATING is set by EFS replication, which the simulator does not implement.")
	}
	var protection map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		r, err := q.efsSame(tx, authorized, "FileSystemNotFound", "File system")
		if err != nil {
			return err
		}
		fs, err := efsDecodeFS(r)
		if err != nil {
			return err
		}
		if fs.FileSystemProtection == nil {
			fs.FileSystemProtection = map[string]any{"ReplicationOverwriteProtection": "ENABLED"}
		}
		if given {
			fs.FileSystemProtection["ReplicationOverwriteProtection"] = value
		}
		protection = fs.FileSystemProtection
		r.Document, _ = encodeDoc(fs)
		return updateRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.efsProject(q.official.Output, protection)
}

func efsDeleteFileSystem(q *request) (map[string]any, error) {
	authorized, _, err := q.efsTarget("FileSystemId")
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		r, err := q.efsSame(tx, authorized, "FileSystemNotFound", "File system")
		if err != nil {
			return err
		}
		targets, err := q.efsMountTargetCount(tx, r.ARN)
		if err != nil {
			return err
		}
		if targets > 0 {
			return &fault{kind: "dependents", code: "FileSystemInUse", message: fmt.Sprintf("File system '%s' has %d mount targets; delete them first.", r.ID, targets)}
		}
		points, err := countKind(tx, efsModel, q.region, "accessPoint", r.ID)
		if err != nil {
			return err
		}
		if points > 0 {
			return &fault{kind: "dependents", code: "FileSystemInUse", message: fmt.Sprintf("File system '%s' has %d access points; delete them first.", r.ID, points)}
		}
		if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE service='efs' AND operation='CreateFileSystem' AND arn=?", r.ARN); err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
	return map[string]any{}, err
}

// efsNetwork calls the native EC2 bridge inside the write transaction.
func (q *request) efsNetwork(tx *sql.Tx, req EFSNetworkRequest) (EFSSubnet, error) {
	if q.e.cfg.EFSNetwork == nil {
		return EFSSubnet{}, efsBad("The native EC2 store that mount targets are placed in is not connected.")
	}
	subnet, err := q.e.cfg.EFSNetwork(q.ctx, tx, req)
	var problem *EFSNetworkProblem
	if errors.As(err, &problem) {
		return subnet, &fault{kind: "validation", code: problem.Code, message: problem.Message}
	}
	return subnet, err
}

// efsErrorMembers fills the members every modeled EFS error requires: the
// ErrorCode, and the identifier of an existing resource where modeled.
func efsErrorMembers(shape *Shape, code string, f *fault) map[string]any {
	out := map[string]any{}
	if _, ok := shape.Members["ErrorCode"]; ok {
		out["ErrorCode"] = code
	}
	for name, value := range f.fields {
		if _, ok := shape.Members[name]; ok {
			out[name] = value
		}
	}
	return out
}
