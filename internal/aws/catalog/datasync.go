package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// AWS DataSync keeps S3 locations, tasks and task executions in three tables
// of its own. An execution copies objects between buckets of the local S3
// store through the trusted DataSyncS3 bridge, using the bucket access roles of
// the two locations. The official model's other location types, agents and
// UpdateTaskExecution stay unbound and answer HTTP 501.
const (
	dsModel = "datasync"

	// Documented quotas (DataSync user guide, "DataSync quotas").
	dsTasksPerRegion      = 100
	dsQueuedPerTask       = 50
	dsExecutionRetention  = 30 * 24 * time.Hour
	dsDefaultPage         = 100 // MaxResults has no documented default; simulator choice.
	dsLocationsPerRegion  = 1000
	dsMaxExecutionObjects = 1000
	dsMaxExecutionBytes   = 32 << 20
	// An execution waits this long on the engine clock before it runs; the
	// simulator's choice, so a start can be observed and cancelled.
	dsLaunchDelay = 3 * time.Second
)

const dataSyncSchema = `CREATE TABLE IF NOT EXISTS aws_datasync_locations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 arn TEXT NOT NULL UNIQUE, region TEXT NOT NULL,
 bucket TEXT NOT NULL CHECK(length(bucket) BETWEEN 1 AND 255), subdirectory TEXT NOT NULL,
 storage_class TEXT NOT NULL CHECK(storage_class IN ('STANDARD','INTELLIGENT_TIERING')),
 role_arn TEXT NOT NULL, created_ms INTEGER NOT NULL, tags TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_datasync_locations_region ON aws_datasync_locations(region,seq);
CREATE TABLE IF NOT EXISTS aws_datasync_tasks(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 arn TEXT NOT NULL UNIQUE, region TEXT NOT NULL, name TEXT,
 source_arn TEXT NOT NULL REFERENCES aws_datasync_locations(arn),
 destination_arn TEXT NOT NULL REFERENCES aws_datasync_locations(arn),
 mode TEXT NOT NULL CHECK(mode IN ('BASIC','ENHANCED')),
 options TEXT NOT NULL, includes TEXT NOT NULL, excludes TEXT NOT NULL,
 created_ms INTEGER NOT NULL, tags TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_datasync_tasks_region ON aws_datasync_tasks(region,seq);
CREATE TABLE IF NOT EXISTS aws_datasync_executions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 arn TEXT NOT NULL UNIQUE, region TEXT NOT NULL,
 task_arn TEXT NOT NULL REFERENCES aws_datasync_tasks(arn) ON DELETE CASCADE,
 status TEXT NOT NULL CHECK(status IN ('QUEUED','LAUNCHING','SUCCESS','ERROR')),
 options TEXT NOT NULL, includes TEXT NOT NULL, excludes TEXT NOT NULL,
 start_ms INTEGER NOT NULL, launch_ms INTEGER, end_ms INTEGER,
 result TEXT NOT NULL, tags TEXT NOT NULL,
 CHECK(status<>'QUEUED' OR launch_ms IS NULL),
 CHECK(status<>'LAUNCHING' OR launch_ms IS NOT NULL),
 CHECK((status IN ('SUCCESS','ERROR')) = (end_ms IS NOT NULL)));
CREATE INDEX IF NOT EXISTS aws_datasync_executions_task ON aws_datasync_executions(task_arn,seq);
CREATE INDEX IF NOT EXISTS aws_datasync_executions_region ON aws_datasync_executions(region,status,launch_ms)`

// DataSyncObject is one current object version read from the local S3 store.
type DataSyncObject struct {
	Key, ContentType string
	Data             []byte
}

// ErrDataSyncBucketMissing reports a bucket the local S3 store does not hold.
// ErrDataSyncStorageFull reports a write the store refused for size or quota.
// ErrDataSyncKeyInvalid reports a destination key the S3 API could not read or
// delete, so the store must not hold it.
// ErrDataSyncRoleUnusable reports a role that is missing or does not trust
// datasync.amazonaws.com. Any other error is an infrastructure fault.
var (
	ErrDataSyncBucketMissing = errors.New("the local S3 bucket does not exist")
	ErrDataSyncStorageFull   = errors.New("the local S3 store refused the object write")
	ErrDataSyncKeyInvalid    = errors.New("the destination key is not a valid S3 object key")
	ErrDataSyncRoleUnusable  = errors.New("the bucket access role cannot be assumed by DataSync")
)

// DataSyncObjects is the trusted local S3 and IAM bridge. Every function runs
// in the execution's SQLite transaction, so the objects an execution writes and
// the state that records it commit or roll back together.
type DataSyncObjects struct {
	// Role resolves an existing local IAM role that trusts
	// datasync.amazonaws.com and returns its identity policy evaluator.
	Role func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error)
	// Bucket reports ErrDataSyncBucketMissing for a bucket the store lacks.
	Bucket func(ctx context.Context, tx *sql.Tx, bucket string) error
	// List returns up to limit+1 current objects whose key starts with the
	// bytes of prefix, ordered by key.
	List func(ctx context.Context, tx *sql.Tx, bucket, prefix string, limit int) ([]DataSyncObject, error)
	// Read returns the current object, or found false.
	Read func(ctx context.Context, tx *sql.Tx, bucket, key string) (DataSyncObject, bool, error)
	// Write stores a new current version with the storage class, or reports
	// ErrDataSyncKeyInvalid, before writing, for a key the S3 API refuses.
	Write func(ctx context.Context, tx *sql.Tx, bucket, key, contentType, class string, data []byte) error
}

var dataSync = &Service{
	Model: dsModel, Title: "AWS DataSync", IAMPrefix: "datasync", Issues: []int{229},
	Ops: []Op{
		{Name: "CreateLocationS3", Kind: Native, Handle: dsCreateLocation},
		{Name: "DescribeLocationS3", Kind: Native, Handle: dsDescribeLocation},
		{Name: "UpdateLocationS3", Kind: Native, Handle: dsUpdateLocation},
		{Name: "ListLocations", Kind: Native, Handle: dsListLocations},
		{Name: "DeleteLocation", Kind: Native, Handle: dsDeleteLocation},
		{Name: "CreateTask", Kind: Native, Handle: dsCreateTask},
		{Name: "DescribeTask", Kind: Native, Handle: dsDescribeTask},
		{Name: "ListTasks", Kind: Native, Handle: dsListTasks},
		{Name: "UpdateTask", Kind: Native, Handle: dsUpdateTask},
		{Name: "DeleteTask", Kind: Native, Handle: dsDeleteTask},
		{Name: "StartTaskExecution", Kind: Native, Handle: dsStartExecution},
		{Name: "DescribeTaskExecution", Kind: Native, Handle: dsDescribeExecution},
		{Name: "ListTaskExecutions", Kind: Native, Handle: dsListExecutions},
		{Name: "CancelTaskExecution", Kind: Native, Handle: dsCancelExecution},
		{Name: "TagResource", Kind: Native, Handle: dsTags},
		{Name: "UntagResource", Kind: Native, Handle: dsTags},
		{Name: "ListTagsForResource", Kind: Native, Handle: dsTags},
	},
	Bounds: []string{
		"Only Amazon S3 locations are served, on buckets of the local S3 store: CreateLocationS3, DescribeLocationS3, UpdateLocationS3, ListLocations and DeleteLocation. CreateLocationS3 and UpdateLocationS3 refuse with InvalidRequestException, storing nothing, a bucket that does not exist and a role that does not exist or does not trust datasync.amazonaws.com (the troubleshooting guide documents creation failing for permission problems); the role's S3 policy is evaluated only when an execution runs. S3 access point and Outposts bucket ARNs, AgentArns, and storage classes other than STANDARD and INTELLIGENT_TIERING (the classes the local store keeps) are refused with InvalidRequestException. Agents, every other location type and UpdateTaskExecution return UnknownOperationException with HTTP 501. A location that a task uses cannot be deleted (InvalidRequestException, the simulator's choice). At most 1000 locations per Region (a simulator limit; no documented quota was found).",
		"Tasks copy between two S3 locations of the caller's Region (at most 100 tasks per Region, the documented quota). Schedule, CloudWatchLogGroupArn, a non-empty ManifestConfig or TaskReportConfig, LogLevel other than OFF, PreserveDeletedFiles REMOVE and, for Basic tasks, BytesPerSecond other than -1 are refused with InvalidRequestException, because the simulator has no scheduler, log delivery, manifest, report, deletion pass or bandwidth throttle. Enhanced tasks refuse VerifyMode POINT_IN_TIME_CONSISTENT and Mtime NONE, and Basic tasks enforce the documented Atime and Mtime pairing. The S3 location guide says Basic tasks can't transfer objects whose prefix begins with / or includes //, /./ or /../ without saying how AWS reports them; Basic tasks skip such source or destination keys and count them in FilesSkipped, Enhanced tasks copy them. Atime, Mtime, Uid, Gid, PosixPermissions, PreserveDevices, SecurityDescriptorCopyFlags and ObjectTags are stored and echoed and have no effect: objects of the local S3 store carry no POSIX metadata, tags or user metadata, so an execution copies the bytes and the Content-Type only.",
		"StartTaskExecution stores a LAUNCHING execution (QUEUED behind the task's active execution when TaskQueueing is ENABLED, at most 50 queued per task, the documented quota). AWS documents queueing for additional executions with different filters or manifests; the simulator also queues one with the same filters, and refuses with InvalidRequestException when TaskQueueing is DISABLED (both the simulator's choice). An execution runs on the first DataSync task or execution request made at least 3 seconds (the simulator's choice) after it launched, against the engine clock with no background worker; until then the destination is unchanged even when read through S3. The run lists, filters, copies and verifies in one transaction and ends SUCCESS or ERROR, so PREPARING, TRANSFERRING, VERIFYING and CANCELLING are never observed. An execution that ends in ERROR leaves the destination exactly as it was (the simulator rolls back its writes; AWS can leave partial data). CancelTaskExecution ends a LAUNCHING or QUEUED execution in ERROR with nothing written (the documentation does not state the final status of a cancelled execution) and refuses a finished one.",
		"Each location's BucketAccessRoleArn must name an existing local IAM role that trusts datasync.amazonaws.com; its identity policy is evaluated for s3:ListBucket on the source bucket, s3:GetObject on each source object, s3:ListBucket on the destination bucket and s3:PutObject on each written object when the execution runs. Bucket policies are not evaluated. Execution ErrorCode values use the troubleshooting guide's FsS3HeadBucketFailed (a missing bucket or a denied s3:ListBucket) and SrcLocHitAccess (an unusable source role or a denied s3:GetObject); the others (SimulatorRoleUnusable, SimulatorAccessDenied, SimulatorLimitExceeded, SimulatorStorageFull, SimulatorInvalidKey for a destination key over 1024 bytes, SimulatorVerificationFailed, SimulatorCancelled) are the simulator's own, not AWS codes. Per execution at most 1000 listed source objects and 32 MiB of written bytes (simulator limits; Basic mode's documented quota is 25 million objects between AWS storage services). Executions are kept 30 days after they end (the documented history retention) and are removed with their task; a task with a LAUNCHING or QUEUED execution cannot be deleted (InvalidRequestException, the simulator's choice).",
		"Every execution applies the documented default exclusions (any path ending with .snapshot, and the /.aws-datasync, /.awssync and /.zfs folders). Filters are SIMPLE_PATTERN strings with |-separated, case-sensitive patterns relative to the location prefix: * matches any characters including /, a pattern also matches every object below a matching folder, \\ escapes *, | and \\, includes allow * only as the last character, and an excluded object is never transferred even when an include matches (the documentation does not define the precedence). ListLocations filters LocationType and LocationUri, and ListTasks filters LocationId, with Equals, NotEquals, In, Contains, NotContains and BeginsWith (LocationType: Equals, NotEquals and In). CreationTime filters are refused: the guide documents yyyy-MM-dd:mm:ss but its example uses a different form. List operations return at most MaxResults items (1-100, default 100, the simulator's choice) with a NextToken bound to the operation and filters.",
	},
}

type dsLocation struct {
	seq                                            int64
	arn, region, bucket, subdirectory, class, role string
	created                                        int64
	tags                                           []dsTag
}

type dsTag struct{ Key, Value string }

const dsLocationColumns = "seq,arn,region,bucket,subdirectory,storage_class,role_arn,created_ms,tags"

func (l *dsLocation) scan(s scanner) error {
	var tags string
	if err := s.Scan(&l.seq, &l.arn, &l.region, &l.bucket, &l.subdirectory, &l.class, &l.role, &l.created, &tags); err != nil {
		return err
	}
	return dsDecode(tags, &l.tags)
}

// dsDecode reads a stored JSON column; a damaged column is an internal fault.
func dsDecode(text string, into any) error {
	if err := json.Unmarshal([]byte(text), into); err != nil {
		return errors.New("stored DataSync state is corrupt")
	}
	return nil
}

func dsEncode(value any) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func (q *request) dsARN(path string) string {
	return "arn:aws:datasync:" + q.region + ":" + q.e.cfg.Account + ":" + path
}

func dsNotFound(what, arn string) error {
	return &fault{kind: "notfound", message: fmt.Sprintf("The %s %s does not exist in this Region.", what, arn)}
}

// dsOutput projects a native result onto the official output shape, so every
// timestamp and number leaves in its JSON 1.1 wire type.
func (q *request) dsOutput(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("DataSync output does not match the official shape")
	}
	return out.(map[string]any), nil
}

func dsTime(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

// dsTagList reads an InputTagList member; the official shape already bounds it to 50.
func dsTagList(value any) []dsTag {
	items, _ := value.([]any)
	out := []dsTag{}
	for _, item := range items {
		m, _ := item.(map[string]any)
		key, _ := m["Key"].(string)
		val, _ := m["Value"].(string)
		out = append(out, dsTag{key, val})
	}
	return out
}

// dsMergeTags applies TagResource: a supplied key replaces its value in place.
func dsMergeTags(stored, add []dsTag) []dsTag {
	out := append([]dsTag{}, stored...)
	for _, t := range add {
		replaced := false
		for i := range out {
			if out[i].Key == t.Key {
				out[i].Value, replaced = t.Value, true
			}
		}
		if !replaced {
			out = append(out, t)
		}
	}
	return out
}

func dsTagOutput(tags []dsTag) []any {
	out := make([]any, 0, len(tags))
	for _, t := range tags {
		out = append(out, map[string]any{"Key": t.Key, "Value": t.Value})
	}
	return out
}

// dsDuplicateKeys refuses a tag list that names a key twice, which the stored
// list could not represent.
func dsDuplicateKeys(tags []dsTag) error {
	seen := map[string]bool{}
	for _, t := range tags {
		if seen[t.Key] {
			return invalid("Tag key %s is supplied more than once.", t.Key)
		}
		seen[t.Key] = true
	}
	return nil
}

// dsSnapshot returns the caller's policy evaluator, taken before any write
// transaction because the store has one connection.
func (q *request) dsSnapshot() (func(action, resource string) string, error) {
	if q.e.cfg.AuthorizeSnapshot == nil {
		return nil, errors.New("DataSync requires a caller policy snapshot")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	if err != nil {
		return nil, err
	}
	if decide == nil {
		return nil, errors.New("DataSync caller evaluator unavailable")
	}
	return decide, nil
}

// dsAuthorize checks the operation's own action on each resource and then the
// documented dependent actions, all from one snapshot.
func (q *request) dsAuthorize(resources []string, dependent ...[2]string) error {
	decide, err := q.dsSnapshot()
	if err != nil {
		return err
	}
	for _, resource := range resources {
		if err := q.checkDecision(decide("datasync:"+q.op.Name, resource)); err != nil {
			return err
		}
	}
	for _, d := range dependent {
		if err := q.checkDecision(decide(d[0], d[1])); err != nil {
			return err
		}
	}
	return nil
}

// ----- S3 locations -----

// dsBucket accepts only a bucket ARN of the local S3 store's partition.
func dsBucket(arn string) (string, error) {
	bucket, ok := strings.CutPrefix(arn, "arn:aws:s3:::")
	if !ok {
		return "", invalid("S3BucketArn must be an S3 bucket ARN of the aws partition; access points and Outposts buckets are not supported.")
	}
	return bucket, nil
}

func dsStorageClass(input map[string]any, fallback string) (string, error) {
	class, ok := input["S3StorageClass"].(string)
	if !ok {
		return fallback, nil
	}
	if class != "STANDARD" && class != "INTELLIGENT_TIERING" {
		return "", invalid("S3StorageClass %s is not supported: the local S3 store keeps STANDARD and INTELLIGENT_TIERING objects only.", class)
	}
	return class, nil
}

func dsRole(input map[string]any) string {
	config, _ := input["S3Config"].(map[string]any)
	role, _ := config["BucketAccessRoleArn"].(string)
	return role
}

// dsPrefix is the object key prefix of a location: one leading slash (as in
// the user guide's CLI example) is dropped and a non-empty prefix ends in "/".
func dsPrefix(subdirectory string) string {
	p := strings.TrimPrefix(subdirectory, "/")
	if p != "" && !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p
}

func dsLocationURI(l dsLocation) string { return "s3://" + l.bucket + "/" + dsPrefix(l.subdirectory) }

// dsCheckAccess refuses a location whose bucket does not exist or whose role
// does not exist or does not trust datasync.amazonaws.com. The troubleshooting
// guide documents that location creation fails with InvalidRequestException for
// permission problems; the role's S3 policy is evaluated when an execution runs.
func (q *request) dsCheckAccess(tx *sql.Tx, bucket, role string) error {
	bridge := q.e.cfg.DataSyncS3
	if bridge == nil {
		return errors.New("DataSync local S3 bridge is not configured")
	}
	failed := "creation"
	if q.op.Name == "UpdateLocationS3" {
		failed = "update"
	}
	if err := bridge.Bucket(q.ctx, tx, bucket); errors.Is(err, ErrDataSyncBucketMissing) {
		return invalid("S3 location %s failed: bucket %s does not exist.", failed, bucket)
	} else if err != nil {
		return err
	}
	if _, err := bridge.Role(q.ctx, tx, role); errors.Is(err, ErrDataSyncRoleUnusable) {
		return invalid("S3 location %s failed: role %s does not exist or does not trust datasync.amazonaws.com.", failed, role)
	} else if err != nil {
		return err
	}
	return nil
}

func dsCreateLocation(q *request) (map[string]any, error) {
	bucket, err := dsBucket(q.input["S3BucketArn"].(string))
	if err != nil {
		return nil, err
	}
	if _, ok := q.input["AgentArns"]; ok {
		return nil, invalid("AgentArns apply to S3 on Outposts, which the simulator does not serve.")
	}
	class, err := dsStorageClass(q.input, "STANDARD")
	if err != nil {
		return nil, err
	}
	tags := dsTagList(q.input["Tags"])
	if err := dsDuplicateKeys(tags); err != nil {
		return nil, err
	}
	id, err := newID("alnum:17:loc-", "")
	if err != nil {
		return nil, err
	}
	arn := q.dsARN("location/" + id)
	role := dsRole(q.input)
	dependent := [][2]string{{"iam:PassRole", role}}
	if len(tags) > 0 {
		dependent = append(dependent, [2]string{"datasync:TagResource", arn})
	}
	// The authorization reference names only the agent resource type, which
	// the simulator does not serve, so the create is authorized on "*".
	if err := q.dsAuthorize([]string{"*"}, dependent...); err != nil {
		return nil, err
	}
	subdirectory, _ := q.input["Subdirectory"].(string)
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.dsCheckAccess(tx, bucket, role); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_datasync_locations WHERE region=?", q.region).Scan(&count); err != nil {
			return err
		}
		if count >= dsLocationsPerRegion {
			return &fault{kind: "limit", message: fmt.Sprintf("The simulator keeps at most %d locations per Region.", dsLocationsPerRegion)}
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_datasync_locations(arn,region,bucket,subdirectory,storage_class,role_arn,created_ms,tags) VALUES(?,?,?,?,?,?,?,?)",
			arn, q.region, bucket, subdirectory, class, role, q.now().UnixMilli(), dsEncode(tags)))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"LocationArn": arn}, nil
}

func (q *request) dsLoadLocation(db dsReader, arn string) (dsLocation, error) {
	var l dsLocation
	err := l.scan(db.QueryRowContext(q.ctx, "SELECT "+dsLocationColumns+" FROM aws_datasync_locations WHERE arn=? AND region=?", arn, q.region))
	if errors.Is(err, sql.ErrNoRows) {
		return l, dsNotFound("location", arn)
	}
	return l, err
}

func dsDescribeLocation(q *request) (map[string]any, error) {
	arn := q.input["LocationArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	l, err := q.dsLoadLocation(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	return q.dsOutput(map[string]any{"LocationArn": l.arn, "LocationUri": dsLocationURI(l), "S3StorageClass": l.class,
		"S3Config": map[string]any{"BucketAccessRoleArn": l.role}, "CreationTime": dsTime(l.created)})
}

func dsUpdateLocation(q *request) (map[string]any, error) {
	arn := q.input["LocationArn"].(string)
	class, err := dsStorageClass(q.input, "")
	if err != nil {
		return nil, err
	}
	role := dsRole(q.input)
	var dependent [][2]string
	if role != "" {
		dependent = append(dependent, [2]string{"iam:PassRole", role})
	}
	if err := q.dsAuthorize([]string{arn}, dependent...); err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		l, err := q.dsLoadLocation(tx, arn)
		if err != nil {
			return err
		}
		if sub, ok := q.input["Subdirectory"].(string); ok {
			l.subdirectory = sub
		}
		if class != "" {
			l.class = class
		}
		if role != "" {
			l.role = role
		}
		if err := q.dsCheckAccess(tx, l.bucket, l.role); err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_datasync_locations SET subdirectory=?,storage_class=?,role_arn=? WHERE seq=?", l.subdirectory, l.class, l.role, l.seq))
	})
	return map[string]any{}, err
}

func dsDeleteLocation(q *request) (map[string]any, error) {
	arn := q.input["LocationArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		l, err := q.dsLoadLocation(tx, arn)
		if err != nil {
			return err
		}
		var task string
		err = tx.QueryRowContext(q.ctx, "SELECT arn FROM aws_datasync_tasks WHERE source_arn=? OR destination_arn=? ORDER BY seq LIMIT 1", arn, arn).Scan(&task)
		if err == nil {
			return invalid("The location is used by task %s; delete the task first.", task)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_datasync_locations WHERE seq=?", l.seq))
	})
	return map[string]any{}, err
}

// ----- lists -----

type dsFilter struct {
	name, operator string
	values         []string
}

// dsFilters reads the Filters member, refusing names and operators the
// simulator does not evaluate. allowed maps a filter name to its operators.
func dsFilters(input map[string]any, allowed map[string][]string) ([]dsFilter, error) {
	items, _ := input["Filters"].([]any)
	out := []dsFilter{}
	for _, item := range items {
		m := item.(map[string]any)
		f := dsFilter{name: m["Name"].(string), operator: m["Operator"].(string)}
		ops, known := allowed[f.name]
		if !known {
			return nil, invalid("Filter %s is not supported by the simulator.", f.name)
		}
		supported := false
		for _, op := range ops {
			supported = supported || op == f.operator
		}
		if !supported {
			return nil, invalid("Operator %s is not supported for filter %s.", f.operator, f.name)
		}
		values, _ := m["Values"].([]any)
		for _, v := range values {
			f.values = append(f.values, v.(string))
		}
		if len(f.values) == 0 || f.operator != "In" && len(f.values) != 1 {
			return nil, invalid("Filter %s with operator %s needs exactly one value (In needs at least one).", f.name, f.operator)
		}
		out = append(out, f)
	}
	return out, nil
}

// dsMatches evaluates one filter against the candidate values of a resource
// (a task offers its source and destination for LocationId).
func (f dsFilter) matches(candidates ...string) bool {
	for _, c := range candidates {
		hit := false
		for _, v := range f.values {
			switch f.operator {
			case "Equals", "In":
				hit = hit || c == v
			case "NotEquals":
				hit = c != v
			case "Contains":
				hit = strings.Contains(c, v)
			case "NotContains":
				hit = !strings.Contains(c, v)
			case "BeginsWith":
				hit = strings.HasPrefix(c, v)
			}
		}
		if hit {
			return true
		}
	}
	return false
}

// dsPage reads MaxResults (the model allows 0-100; the simulator requires at
// least 1, because an empty page cannot advance) and the NextToken position.
func (q *request) dsPage(scope string) (int, int64, error) {
	limit := dsDefaultPage
	if v, ok := q.input["MaxResults"]; ok {
		n, _ := Number(v)
		if n < 1 {
			return 0, 0, invalid("MaxResults must be between 1 and 100.")
		}
		limit = int(n)
	}
	var after int64
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return 0, 0, &fault{kind: "token", message: "The NextToken is not valid for this request."}
		}
	}
	return limit, after, nil
}

func dsListLocations(q *request) (map[string]any, error) {
	filters, err := dsFilters(q.input, map[string][]string{
		"LocationType": {"Equals", "NotEquals", "In"},
		"LocationUri":  {"Equals", "NotEquals", "In", "Contains", "NotContains", "BeginsWith"},
	})
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	scope := fingerprint(map[string]any{"f": q.input["Filters"]})
	limit, after, err := q.dsPage(scope)
	if err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+dsLocationColumns+" FROM aws_datasync_locations WHERE region=? AND seq>? ORDER BY seq", q.region, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	var last int64
	more := false
	for rows.Next() {
		var l dsLocation
		if err := l.scan(rows); err != nil {
			return nil, err
		}
		uri, keep := dsLocationURI(l), true
		for _, f := range filters {
			value := "S3"
			if f.name == "LocationUri" {
				value = uri
			}
			keep = keep && f.matches(value)
		}
		if !keep {
			continue
		}
		if len(items) == limit {
			more = true
			break
		}
		items, last = append(items, map[string]any{"LocationArn": l.arn, "LocationUri": uri}), l.seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"Locations": items}
	if more {
		out["NextToken"] = pageToken(q.op.Name, q.region, scope, last)
	}
	return q.dsOutput(out)
}

// ----- tags -----

// dsTagTable names the table holding the resource an ARN of this Region names.
func (q *request) dsTagTable(arn string) (string, string, bool) {
	prefix := q.dsARN("")
	rest, ok := strings.CutPrefix(arn, prefix)
	switch {
	case !ok:
		return "", "", false
	case strings.HasPrefix(rest, "location/"):
		return "aws_datasync_locations", "location", true
	case strings.HasPrefix(rest, "task/") && strings.Contains(rest, "/execution/"):
		return "aws_datasync_executions", "task execution", true
	case strings.HasPrefix(rest, "task/"):
		return "aws_datasync_tasks", "task", true
	}
	return "", "", false
}

func dsTags(q *request) (map[string]any, error) {
	arn := q.input["ResourceArn"].(string)
	var add []dsTag
	switch q.op.Name {
	case "TagResource":
		add = dsTagList(q.input["Tags"])
		if err := dsDuplicateKeys(add); err != nil {
			return nil, err
		}
	case "ListTagsForResource":
		_, after, err := q.dsPage(arn)
		if err != nil {
			return nil, err
		}
		// A resource holds at most 50 tags, so no issued token points further.
		if after > maxTagsPerResource {
			return nil, &fault{kind: "token", message: "The NextToken is not valid for this request."}
		}
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	table, label, ok := q.dsTagTable(arn)
	if !ok {
		// Agents, storage systems and discovery jobs are not served.
		return nil, dsNotFound("resource", arn)
	}
	read := func(db dxReader) ([]dsTag, error) {
		var raw string
		query := "SELECT tags FROM " + table + " WHERE arn=? AND region=?"
		if table == "aws_datasync_executions" {
			query += fmt.Sprintf(" AND (end_ms IS NULL OR end_ms>%d)", q.dsCutoff())
		}
		err := db.QueryRowContext(q.ctx, query, arn, q.region).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, dsNotFound(label, arn)
		}
		if err != nil {
			return nil, err
		}
		var tags []dsTag
		return tags, dsDecode(raw, &tags)
	}
	if q.op.Name == "ListTagsForResource" {
		tags, err := read(q.e.store.db)
		if err != nil {
			return nil, err
		}
		// Positions stay int64 as the token carries them; no conversion is needed.
		limit, after, _ := q.dsPage(arn)
		page, next := []dsTag{}, int64(-1)
		for i, tag := range tags {
			if position := int64(i); position < after {
				continue
			} else if len(page) == limit {
				next = position
				break
			}
			page = append(page, tag)
		}
		out := map[string]any{"Tags": dsTagOutput(page)}
		if next >= 0 {
			out["NextToken"] = pageToken(q.op.Name, q.region, arn, next)
		}
		return q.dsOutput(out)
	}
	err := q.commit(func(tx *sql.Tx) error {
		tags, err := read(tx)
		if err != nil {
			return err
		}
		if q.op.Name == "TagResource" {
			tags = dsMergeTags(tags, add)
		} else {
			keys := map[string]bool{}
			for _, k := range q.input["Keys"].([]any) {
				keys[k.(string)] = true
			}
			kept := []dsTag{}
			for _, t := range tags {
				if !keys[t.Key] {
					kept = append(kept, t)
				}
			}
			tags = kept
		}
		if len(tags) > maxTagsPerResource {
			return &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE "+table+" SET tags=? WHERE arn=?", dsEncode(tags), arn))
	})
	return map[string]any{}, err
}
