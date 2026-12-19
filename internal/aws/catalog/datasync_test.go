package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const dsFakeSchema = `CREATE TABLE IF NOT EXISTS dstest_buckets(name TEXT PRIMARY KEY);
CREATE TABLE IF NOT EXISTS dstest_objects(bucket TEXT NOT NULL, key TEXT NOT NULL, ct TEXT NOT NULL, class TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(bucket,key))`

var errDSStorageBroke = errors.New("storage broke")

type dsFakeRole struct {
	trusted bool
	deny    map[string]bool
}

type dsEnv struct {
	t        *testing.T
	h        *harness
	mu       sync.Mutex
	implicit map[string]bool
	roles    map[string]*dsFakeRole
}

const (
	dsSrcRole = "arn:aws:iam::000000000000:role/ds-src"
	dsDstRole = "arn:aws:iam::000000000000:role/ds-dst"
)

// dsFake keeps objects in the same SQLite database, so writes share the
// execution transaction exactly like the real bridge. A key ending in "/full"
// is refused as a quota, one longer than 1024 bytes as an invalid key, and one
// ending in "/broken" fails as a fault.
func (e *dsEnv) fake() *DataSyncObjects {
	return &DataSyncObjects{
		Role: func(_ context.Context, _ *sql.Tx, arn string) (func(string, string) bool, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			r := e.roles[arn]
			if r == nil || !r.trusted {
				return nil, ErrDataSyncRoleUnusable
			}
			return func(action, resource string) bool {
				e.mu.Lock()
				defer e.mu.Unlock()
				return !r.deny[action] && !r.deny[action+" "+resource]
			}, nil
		},
		Bucket: func(ctx context.Context, tx *sql.Tx, bucket string) error {
			if !e.hasBucket(ctx, tx, bucket) {
				return ErrDataSyncBucketMissing
			}
			return nil
		},
		List: func(ctx context.Context, tx *sql.Tx, bucket, prefix string, limit int) ([]DataSyncObject, error) {
			if !e.hasBucket(ctx, tx, bucket) {
				return nil, ErrDataSyncBucketMissing
			}
			rows, err := tx.QueryContext(ctx, "SELECT key,ct,data FROM dstest_objects WHERE bucket=? AND substr(CAST(key AS BLOB),1,?)=CAST(? AS BLOB) ORDER BY key LIMIT ?", bucket, len(prefix), prefix, limit+1)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var out []DataSyncObject
			for rows.Next() {
				var o DataSyncObject
				if err := rows.Scan(&o.Key, &o.ContentType, &o.Data); err != nil {
					return nil, err
				}
				out = append(out, o)
			}
			return out, rows.Err()
		},
		Read: func(ctx context.Context, tx *sql.Tx, bucket, key string) (DataSyncObject, bool, error) {
			o := DataSyncObject{Key: key}
			if !e.hasBucket(ctx, tx, bucket) {
				return o, false, ErrDataSyncBucketMissing
			}
			err := tx.QueryRowContext(ctx, "SELECT ct,data FROM dstest_objects WHERE bucket=? AND key=?", bucket, key).Scan(&o.ContentType, &o.Data)
			if errors.Is(err, sql.ErrNoRows) {
				return o, false, nil
			}
			return o, err == nil, err
		},
		Write: func(ctx context.Context, tx *sql.Tx, bucket, key, ct, class string, data []byte) error {
			switch {
			case !e.hasBucket(ctx, tx, bucket):
				return ErrDataSyncBucketMissing
			case len(key) > 1024:
				return ErrDataSyncKeyInvalid
			case strings.HasSuffix(key, "/full"):
				return ErrDataSyncStorageFull
			case strings.HasSuffix(key, "/broken"):
				return errDSStorageBroke
			}
			_, err := tx.ExecContext(ctx, "INSERT INTO dstest_objects VALUES(?,?,?,?,?) ON CONFLICT(bucket,key) DO UPDATE SET ct=excluded.ct,class=excluded.class,data=excluded.data", bucket, key, ct, class, data)
			return err
		},
	}
}

func (e *dsEnv) hasBucket(ctx context.Context, tx *sql.Tx, bucket string) bool {
	var n int
	_ = tx.QueryRowContext(ctx, "SELECT count(*) FROM dstest_buckets WHERE name=?", bucket).Scan(&n)
	return n == 1
}

func dsSnapshotOf(e *dsEnv) func(context.Context, string) (func(string, string) string, error) {
	return func(context.Context, string) (func(string, string) string, error) {
		return func(action, resource string) string {
			e.h.policy.mu.Lock()
			e.h.policy.calls = append(e.h.policy.calls, "snapshot "+action+" "+resource)
			denied := e.h.policy.deny[action] || e.h.policy.deny[action+" "+resource]
			e.h.policy.mu.Unlock()
			e.mu.Lock()
			defer e.mu.Unlock()
			switch {
			case denied:
				return "explicit-deny"
			case e.implicit[action] || e.implicit[action+" "+resource]:
				return "implicitDeny"
			}
			return "allowed"
		}, nil
	}
}

func newDS(t *testing.T) *dsEnv {
	t.Helper()
	return newDSOn(t, newHarness(t, dataSync))
}

// newDSOn wires the fake bridge and caller snapshot into a DataSync harness.
func newDSOn(t *testing.T, h *harness) *dsEnv {
	t.Helper()
	e := &dsEnv{t: t, h: h, implicit: map[string]bool{}, roles: map[string]*dsFakeRole{
		dsSrcRole: {trusted: true, deny: map[string]bool{}}, dsDstRole: {trusted: true, deny: map[string]bool{}}}}
	e.wire(h.engine)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	inject(t, h.db, dsFakeSchema, "INSERT INTO dstest_buckets VALUES('src'),('dst')")
	return e
}

func (e *dsEnv) wire(engine *Engine) {
	engine.cfg.DataSyncS3 = e.fake()
	base := engine.cfg.Authorize
	engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		decision, err := base(ctx, principal, action, resource)
		e.mu.Lock()
		defer e.mu.Unlock()
		if err == nil && decision == "allowed" && (e.implicit[action] || e.implicit[action+" "+resource]) {
			return "implicitDeny", nil
		}
		return decision, err
	}
	engine.cfg.AuthorizeSnapshot = dsSnapshotOf(e)
}

func (e *dsEnv) in(region, op string, input any) reply {
	e.t.Helper()
	b := e.h.binding(dsModel)
	req := httptest.NewRequest("POST", "/", bytes.NewReader([]byte(mustJSON(e.t, input))))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, b.signingName(), region)
	return e.h.do(req)
}

func (e *dsEnv) call(op string, input any) reply {
	e.t.Helper()
	return e.in("us-east-1", op, input)
}

func (e *dsEnv) ok(op string, input any) map[string]any {
	e.t.Helper()
	r := e.call(op, input)
	if r.status != 200 {
		e.t.Fatalf("%s: %d %s", op, r.status, r.raw)
	}
	return r.body
}

func (e *dsEnv) refused(r reply, status int, code string) {
	e.t.Helper()
	if r.status != status || r.code() != code {
		e.t.Fatalf("want %d %s, got %d %s", status, code, r.status, r.raw)
	}
}

func (e *dsEnv) object(bucket, key, ct, data string) {
	e.t.Helper()
	if _, err := e.h.db.Exec("INSERT OR REPLACE INTO dstest_objects VALUES(?,?,?,'STANDARD',?)", bucket, key, ct, []byte(data)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *dsEnv) objects(bucket string) map[string]string {
	e.t.Helper()
	rows, err := e.h.db.Query("SELECT key,ct,class,data FROM dstest_objects WHERE bucket=? ORDER BY key", bucket)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, ct, class string
		var data []byte
		if err := rows.Scan(&key, &ct, &class, &data); err != nil {
			e.t.Fatal(err)
		}
		out[key] = ct + "|" + class + "|" + string(data)
	}
	return out
}

func (e *dsEnv) location(bucket, subdirectory, role string) string {
	e.t.Helper()
	in := map[string]any{"S3BucketArn": "arn:aws:s3:::" + bucket, "S3Config": map[string]any{"BucketAccessRoleArn": role}}
	if subdirectory != "" {
		in["Subdirectory"] = subdirectory
	}
	return e.ok("CreateLocationS3", in)["LocationArn"].(string)
}

func (e *dsEnv) task(extra map[string]any) string {
	e.t.Helper()
	in := map[string]any{"SourceLocationArn": e.location("src", "/data", dsSrcRole), "DestinationLocationArn": e.location("dst", "copy", dsDstRole)}
	for k, v := range extra {
		in[k] = v
	}
	return e.ok("CreateTask", in)["TaskArn"].(string)
}

func (e *dsEnv) start(task string, extra map[string]any) string {
	e.t.Helper()
	in := map[string]any{"TaskArn": task}
	for k, v := range extra {
		in[k] = v
	}
	return e.ok("StartTaskExecution", in)["TaskExecutionArn"].(string)
}

func (e *dsEnv) execution(arn string) map[string]any {
	e.t.Helper()
	return e.ok("DescribeTaskExecution", map[string]any{"TaskExecutionArn": arn})
}

// runDue moves the engine clock past the launch delay and reads the execution.
func (e *dsEnv) runDue(arn string) map[string]any {
	e.t.Helper()
	e.h.now = e.h.now.Add(dsLaunchDelay)
	return e.execution(arn)
}

func (e *dsEnv) count(table string) int {
	e.t.Helper()
	var n int
	if err := e.h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func dsNum(t *testing.T, v any) int64 {
	t.Helper()
	n, ok := v.(json.Number)
	if !ok {
		t.Fatalf("want a JSON number, got %T %v", v, v)
	}
	i, err := n.Int64()
	if err != nil {
		f, _ := n.Float64()
		return int64(f * 1000)
	}
	return i
}

func TestDataSyncS3LocationLifecycleOverJSON(t *testing.T) {
	e := newDS(t)
	arn := e.ok("CreateLocationS3", map[string]any{"S3BucketArn": "arn:aws:s3:::src", "Subdirectory": "/photos",
		"S3StorageClass": "INTELLIGENT_TIERING", "S3Config": map[string]any{"BucketAccessRoleArn": dsSrcRole},
		"Tags": []any{map[string]any{"Key": "team", "Value": "a"}}})["LocationArn"].(string)
	if !strings.HasPrefix(arn, "arn:aws:datasync:us-east-1:000000000000:location/loc-") || len(arn) != len("arn:aws:datasync:us-east-1:000000000000:location/loc-")+17 {
		t.Fatalf("location ARN %s", arn)
	}
	got := e.ok("DescribeLocationS3", map[string]any{"LocationArn": arn})
	if got["LocationUri"] != "s3://src/photos/" || got["S3StorageClass"] != "INTELLIGENT_TIERING" || got["S3Config"].(map[string]any)["BucketAccessRoleArn"] != dsSrcRole {
		t.Fatalf("describe %v", got)
	}
	if created := dsNum(t, got["CreationTime"]); created != e.h.now.UnixMilli() {
		t.Fatalf("CreationTime %d, want epoch seconds with milliseconds of %v", created, e.h.now)
	}
	e.ok("UpdateLocationS3", map[string]any{"LocationArn": arn, "Subdirectory": "", "S3StorageClass": "STANDARD", "S3Config": map[string]any{"BucketAccessRoleArn": dsDstRole}})
	got = e.ok("DescribeLocationS3", map[string]any{"LocationArn": arn})
	if got["LocationUri"] != "s3://src/" || got["S3StorageClass"] != "STANDARD" || got["S3Config"].(map[string]any)["BucketAccessRoleArn"] != dsDstRole {
		t.Fatalf("after update %v", got)
	}
	list := e.ok("ListLocations", map[string]any{})["Locations"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["LocationUri"] != "s3://src/" {
		t.Fatalf("list %v", list)
	}
	e.ok("DeleteLocation", map[string]any{"LocationArn": arn})
	e.refused(e.call("DescribeLocationS3", map[string]any{"LocationArn": arn}), 400, "InvalidRequestException")
	e.refused(e.call("DeleteLocation", map[string]any{"LocationArn": arn}), 400, "InvalidRequestException")
	e.refused(e.call("UpdateLocationS3", map[string]any{"LocationArn": arn, "Subdirectory": "x"}), 400, "InvalidRequestException")
}

func TestDataSyncRefusesInputItWouldIgnoreWithoutStoring(t *testing.T) {
	e := newDS(t)
	s3 := func(extra map[string]any) map[string]any {
		in := map[string]any{"S3BucketArn": "arn:aws:s3:::src", "S3Config": map[string]any{"BucketAccessRoleArn": dsSrcRole}}
		for k, v := range extra {
			in[k] = v
		}
		return in
	}
	for name, in := range map[string]map[string]any{
		"access point":  s3(map[string]any{"S3BucketArn": "arn:aws:s3:us-east-1:000000000000:accesspoint/ap"}),
		"agent":         s3(map[string]any{"AgentArns": []any{"arn:aws:datasync:us-east-1:000000000000:agent/agent-0123456789abcdef0"}}),
		"glacier":       s3(map[string]any{"S3StorageClass": "GLACIER"}),
		"duplicate tag": s3(map[string]any{"Tags": []any{map[string]any{"Key": "a", "Value": "1"}, map[string]any{"Key": "a", "Value": "2"}}}),
	} {
		e.refused(e.call("CreateLocationS3", in), 400, "InvalidRequestException")
		if n := e.count("aws_datasync_locations"); n != 0 {
			t.Fatalf("%s stored %d locations", name, n)
		}
	}
	src, dst := e.location("src", "", dsSrcRole), e.location("dst", "a//b", dsDstRole)
	e.refused(e.call("UpdateLocationS3", map[string]any{"LocationArn": src, "S3StorageClass": "DEEP_ARCHIVE"}), 400, "InvalidRequestException")
	base := map[string]any{"SourceLocationArn": src, "DestinationLocationArn": src}
	with := func(extra map[string]any) map[string]any {
		in := map[string]any{}
		for k, v := range base {
			in[k] = v
		}
		for k, v := range extra {
			in[k] = v
		}
		return in
	}
	filter := func(v string) []any { return []any{map[string]any{"FilterType": "SIMPLE_PATTERN", "Value": v}} }
	for name, in := range map[string]map[string]any{
		"schedule":         with(map[string]any{"Schedule": map[string]any{"ScheduleExpression": "rate(12 hours)"}}),
		"log group":        with(map[string]any{"CloudWatchLogGroupArn": "arn:aws:logs:us-east-1:000000000000:log-group:/aws/datasync:*"}),
		"manifest":         with(map[string]any{"ManifestConfig": map[string]any{"Action": "TRANSFER"}}),
		"report":           with(map[string]any{"TaskReportConfig": map[string]any{"OutputType": "SUMMARY_ONLY"}}),
		"log level":        with(map[string]any{"Options": map[string]any{"LogLevel": "BASIC"}}),
		"remove":           with(map[string]any{"Options": map[string]any{"PreserveDeletedFiles": "REMOVE"}}),
		"throttle":         with(map[string]any{"Options": map[string]any{"BytesPerSecond": 1048576}}),
		"atime pairing":    with(map[string]any{"Options": map[string]any{"Atime": "NONE"}}),
		"mtime pairing":    with(map[string]any{"Options": map[string]any{"Mtime": "NONE"}}),
		"enhanced verify":  with(map[string]any{"TaskMode": "ENHANCED", "Options": map[string]any{"VerifyMode": "POINT_IN_TIME_CONSISTENT"}}),
		"enhanced mtime":   with(map[string]any{"TaskMode": "ENHANCED", "Options": map[string]any{"Mtime": "NONE", "Atime": "NONE"}}),
		"include wildcard": with(map[string]any{"Includes": filter("*.txt")}),
		"include middle":   with(map[string]any{"Includes": filter("/a*b")}),
		"empty pattern":    with(map[string]any{"Excludes": filter("/a||/b")}),
		"missing location": with(map[string]any{"SourceLocationArn": strings.Replace(src, "loc-", "loc-0", 1)[:len(src)]}),
	} {
		e.refused(e.call("CreateTask", in), 400, "InvalidRequestException")
		if n := e.count("aws_datasync_tasks"); n != 0 {
			t.Fatalf("%s stored %d tasks", name, n)
		}
	}
	// The same rules accept what they do not forbid.
	e.ok("CreateTask", with(map[string]any{"TaskMode": "ENHANCED", "DestinationLocationArn": dst, "Options": map[string]any{"BytesPerSecond": 1048576, "Atime": "NONE"}}))
	e.ok("CreateTask", with(map[string]any{"Options": map[string]any{"Atime": "NONE", "Mtime": "NONE", "BytesPerSecond": -1, "LogLevel": "OFF"},
		"ManifestConfig": map[string]any{}, "Includes": filter(`/a\*b*|/c`)}))
}

func TestDataSyncTaskDescribeUpdateAndDefaults(t *testing.T) {
	e := newDS(t)
	task := e.task(map[string]any{"Name": "nightly", "Excludes": []any{map[string]any{"FilterType": "SIMPLE_PATTERN", "Value": "*.tmp"}}})
	got := e.ok("DescribeTask", map[string]any{"TaskArn": task})
	options := got["Options"].(map[string]any)
	if got["Status"] != "AVAILABLE" || got["Name"] != "nightly" || got["TaskMode"] != "BASIC" || options["VerifyMode"] != "POINT_IN_TIME_CONSISTENT" ||
		options["TransferMode"] != "CHANGED" || options["ObjectTags"] != "PRESERVE" || options["LogLevel"] != nil || got["CurrentTaskExecutionArn"] != nil {
		t.Fatalf("describe %v", got)
	}
	if len(got["Excludes"].([]any)) != 1 || got["Includes"] != nil {
		t.Fatalf("filters %v", got)
	}
	e.ok("UpdateTask", map[string]any{"TaskArn": task, "Name": "renamed", "Options": map[string]any{"OverwriteMode": "NEVER"}, "Excludes": []any{},
		"Includes": []any{map[string]any{"FilterType": "SIMPLE_PATTERN", "Value": "/keep"}}, "TaskReportConfig": map[string]any{}})
	got = e.ok("DescribeTask", map[string]any{"TaskArn": task})
	options = got["Options"].(map[string]any)
	if got["Name"] != "renamed" || options["OverwriteMode"] != "NEVER" || options["TransferMode"] != "CHANGED" || got["Excludes"] != nil || len(got["Includes"].([]any)) != 1 {
		t.Fatalf("after update %v", got)
	}
	enhanced := e.ok("CreateTask", map[string]any{"SourceLocationArn": e.location("src", "", dsSrcRole), "DestinationLocationArn": e.location("dst", "", dsDstRole), "TaskMode": "ENHANCED"})["TaskArn"].(string)
	if v := e.ok("DescribeTask", map[string]any{"TaskArn": enhanced})["Options"].(map[string]any)["VerifyMode"]; v != "ONLY_FILES_TRANSFERRED" {
		t.Fatalf("enhanced default VerifyMode %v", v)
	}
	for name, in := range map[string]map[string]any{
		"schedule":  {"TaskArn": task, "Schedule": map[string]any{"ScheduleExpression": "rate(1 hour)"}},
		"include":   {"TaskArn": task, "Includes": []any{map[string]any{"FilterType": "SIMPLE_PATTERN", "Value": "*x"}}},
		"exclude":   {"TaskArn": task, "Excludes": []any{map[string]any{"FilterType": "SIMPLE_PATTERN", "Value": "|"}}},
		"remove":    {"TaskArn": task, "Options": map[string]any{"PreserveDeletedFiles": "REMOVE"}},
		"no task":   {"TaskArn": strings.Replace(task, task[len(task)-17:], "00000000000000000", 1)},
		"enhanced":  {"TaskArn": enhanced, "Options": map[string]any{"VerifyMode": "POINT_IN_TIME_CONSISTENT"}},
		"log group": {"TaskArn": task, "CloudWatchLogGroupArn": "arn:aws:logs:us-east-1:000000000000:log-group:x"},
	} {
		before := e.ok("DescribeTask", map[string]any{"TaskArn": task})
		e.refused(e.call("UpdateTask", in), 400, "InvalidRequestException")
		if after := e.ok("DescribeTask", map[string]any{"TaskArn": task}); mustJSON(t, after) != mustJSON(t, before) {
			t.Fatalf("%s changed the task", name)
		}
	}
	// A location used by a task cannot be deleted.
	src := got["SourceLocationArn"].(string)
	e.refused(e.call("DeleteLocation", map[string]any{"LocationArn": src}), 400, "InvalidRequestException")
	e.ok("DeleteTask", map[string]any{"TaskArn": task})
	e.ok("DeleteLocation", map[string]any{"LocationArn": src})
	e.refused(e.call("DescribeTask", map[string]any{"TaskArn": task}), 400, "InvalidRequestException")
	e.refused(e.call("DeleteTask", map[string]any{"TaskArn": task}), 400, "InvalidRequestException")
}

func TestDataSyncExecutionCopiesFilteredObjectsAfterLaunchDelay(t *testing.T) {
	e := newDS(t)
	e.object("src", "data/a.txt", "text/plain", "alpha")
	e.object("src", "data/keep/b.bin", "application/octet-stream", "bravo")
	e.object("src", "data/skip.tmp", "text/plain", "temp")
	e.object("src", "data/logs/c.txt", "text/plain", "charlie")
	e.object("src", "other/d.txt", "text/plain", "outside the prefix")
	task := e.task(map[string]any{"Excludes": []any{map[string]any{"FilterType": "SIMPLE_PATTERN", "Value": "*.tmp|/logs"}}})
	exec := e.start(task, nil)
	if !strings.HasPrefix(exec, task+"/execution/exec-") {
		t.Fatalf("execution ARN %s", exec)
	}
	got := e.execution(exec)
	if got["Status"] != "LAUNCHING" || got["EndTime"] != nil || got["Result"] != nil || len(e.objects("dst")) != 0 {
		t.Fatalf("before the launch delay %v %v", got, e.objects("dst"))
	}
	if task := e.ok("DescribeTask", map[string]any{"TaskArn": task}); task["Status"] != "RUNNING" || task["CurrentTaskExecutionArn"] != exec {
		t.Fatalf("running task %v", task)
	}
	e.h.now = e.h.now.Add(dsLaunchDelay - time.Millisecond)
	if got := e.execution(exec); got["Status"] != "LAUNCHING" {
		t.Fatalf("one millisecond early %v", got)
	}
	got = e.runDue(exec)
	result := got["Result"].(map[string]any)
	if got["Status"] != "SUCCESS" || result["PrepareStatus"] != "SUCCESS" || result["TransferStatus"] != "SUCCESS" || result["VerifyStatus"] != "SUCCESS" ||
		dsNum(t, got["FilesTransferred"]) != 2 || dsNum(t, got["BytesWritten"]) != 10 || dsNum(t, got["EstimatedFilesToTransfer"]) != 2 ||
		dsNum(t, got["FilesVerified"]) != 2 || dsNum(t, result["TotalDuration"]) != dsLaunchDelay.Milliseconds() || got["FilesListed"] != nil {
		t.Fatalf("after the run %v", got)
	}
	if dsNum(t, got["EndTime"])-dsNum(t, got["LaunchTime"]) != dsLaunchDelay.Milliseconds() {
		t.Fatalf("times %v", got)
	}
	want := map[string]string{"copy/a.txt": "text/plain|STANDARD|alpha", "copy/keep/b.bin": "application/octet-stream|STANDARD|bravo"}
	if objects := e.objects("dst"); mustJSON(t, objects) != mustJSON(t, want) {
		t.Fatalf("destination %v", objects)
	}
	// An unchanged second run transfers nothing; ALL copies again.
	again := e.runDue(e.start(task, nil))
	if again["Status"] != "SUCCESS" || dsNum(t, again["FilesTransferred"]) != 0 || dsNum(t, again["FilesVerified"]) != 2 {
		t.Fatalf("unchanged run %v", again)
	}
	all := e.runDue(e.start(task, map[string]any{"OverrideOptions": map[string]any{"TransferMode": "ALL", "VerifyMode": "NONE"},
		"Includes": []any{map[string]any{"FilterType": "SIMPLE_PATTERN", "Value": "/a*"}}}))
	if all["Status"] != "SUCCESS" || dsNum(t, all["FilesTransferred"]) != 1 || dsNum(t, all["FilesVerified"]) != 0 || all["Result"].(map[string]any)["VerifyStatus"] != "PENDING" ||
		all["Options"].(map[string]any)["TransferMode"] != "ALL" || len(all["Includes"].([]any)) != 1 {
		t.Fatalf("ALL run %v", all)
	}
	if task := e.ok("DescribeTask", map[string]any{"TaskArn": task}); task["Status"] != "AVAILABLE" {
		t.Fatalf("idle task %v", task)
	}
}

func TestDataSyncEnhancedExecutionReportsEnhancedCounters(t *testing.T) {
	e := newDS(t)
	e.object("src", "x", "text/plain", "one")
	task := e.ok("CreateTask", map[string]any{"SourceLocationArn": e.location("src", "", dsSrcRole), "DestinationLocationArn": e.location("dst", "out//", dsDstRole), "TaskMode": "ENHANCED"})["TaskArn"].(string)
	got := e.runDue(e.start(task, nil))
	if got["Status"] != "SUCCESS" || got["TaskMode"] != "ENHANCED" || dsNum(t, got["FilesPrepared"]) != 1 || dsNum(t, got["FilesListed"].(map[string]any)["AtSource"]) != 1 {
		t.Fatalf("enhanced %v", got)
	}
	if objects := e.objects("dst"); objects["out//x"] != "text/plain|STANDARD|one" {
		t.Fatalf("destination %v", objects)
	}
}

func TestDataSyncOverwriteNeverFailsPointInTimeVerificationAndLeavesDestination(t *testing.T) {
	e := newDS(t)
	e.object("src", "data/a", "text/plain", "new")
	e.object("src", "data/b", "text/plain", "fresh")
	e.object("dst", "copy/a", "text/plain", "old")
	task := e.task(map[string]any{"Options": map[string]any{"OverwriteMode": "NEVER"}})
	got := e.runDue(e.start(task, nil))
	result := got["Result"].(map[string]any)
	if got["Status"] != "ERROR" || result["VerifyStatus"] != "ERROR" || result["ErrorCode"] != "SimulatorVerificationFailed" ||
		dsNum(t, got["FilesSkipped"]) != 1 || dsNum(t, got["FilesTransferred"]) != 0 || dsNum(t, got["BytesWritten"]) != 0 {
		t.Fatalf("verification %v", got)
	}
	if objects := e.objects("dst"); len(objects) != 1 || objects["copy/a"] != "text/plain|STANDARD|old" {
		t.Fatalf("an ERROR execution changed the destination: %v", objects)
	}
	// Transferred-only verification accepts the same run.
	ok := e.runDue(e.start(task, map[string]any{"OverrideOptions": map[string]any{"VerifyMode": "ONLY_FILES_TRANSFERRED"}}))
	if ok["Status"] != "SUCCESS" || dsNum(t, ok["FilesSkipped"]) != 1 || dsNum(t, ok["FilesVerified"]) != 1 || e.objects("dst")["copy/b"] != "text/plain|STANDARD|fresh" {
		t.Fatalf("transferred-only %v %v", ok, e.objects("dst"))
	}
}

func TestDataSyncRefusesDestinationKeysTheS3APICannotHold(t *testing.T) {
	e := newDS(t)
	e.object("src", "data/a", "text/plain", "alpha")
	e.object("src", "data/"+strings.Repeat("b", 30), "text/plain", "bravo")
	e.object("dst", "keep", "text/plain", "previous")
	// A destination prefix of 1000 bytes: the first key fits in 1024 bytes and
	// is written, the second needs 1030 and fails the execution.
	destination := e.location("dst", "copy/"+strings.Repeat("d", 994), dsDstRole)
	task := e.ok("CreateTask", map[string]any{"SourceLocationArn": e.location("src", "/data", dsSrcRole), "DestinationLocationArn": destination})["TaskArn"].(string)
	before := e.objects("dst")
	got := e.runDue(e.start(task, nil))
	result := got["Result"].(map[string]any)
	if got["Status"] != "ERROR" || result["ErrorCode"] != "SimulatorInvalidKey" || result["PrepareStatus"] != "SUCCESS" || result["TransferStatus"] != "ERROR" ||
		result["VerifyStatus"] != "PENDING" || dsNum(t, got["BytesWritten"]) != 0 || !strings.Contains(fmt.Sprint(result["ErrorDetail"]), "key of 1030 bytes in bucket dst") {
		t.Fatalf("%v", got)
	}
	if after := e.objects("dst"); mustJSON(t, after) != mustJSON(t, before) {
		t.Fatalf("destination changed: %v -> %v", before, after)
	}
}

func TestDataSyncFailedExecutionsLeaveDestinationUnchanged(t *testing.T) {
	cases := []struct {
		name, phase, code string
		setup             func(e *dsEnv)
	}{
		{"store refuses the second write", "Transfer", "SimulatorStorageFull", func(e *dsEnv) { e.object("src", "data/z/full", "text/plain", "x") }},
		{"put denied midway", "Transfer", "SimulatorAccessDenied", func(e *dsEnv) {
			e.roles[dsDstRole].deny["s3:PutObject arn:aws:s3:::dst/copy/b"] = true
		}},
		{"get denied", "Prepare", "SrcLocHitAccess", func(e *dsEnv) { e.roles[dsSrcRole].deny["s3:GetObject"] = true }},
		{"list denied", "Prepare", "FsS3HeadBucketFailed", func(e *dsEnv) { e.roles[dsDstRole].deny["s3:ListBucket"] = true }},
		{"source role untrusted", "Prepare", "SrcLocHitAccess", func(e *dsEnv) { e.roles[dsSrcRole].trusted = false }},
		{"destination role missing", "Prepare", "SimulatorRoleUnusable", func(e *dsEnv) { delete(e.roles, dsDstRole) }},
		{"source bucket gone", "Prepare", "FsS3HeadBucketFailed", func(e *dsEnv) { inject(e.t, e.h.db, "DELETE FROM dstest_buckets WHERE name='src'") }},
		{"destination bucket gone", "Prepare", "FsS3HeadBucketFailed", func(e *dsEnv) {
			inject(e.t, e.h.db, "DELETE FROM dstest_buckets WHERE name='dst'")
		}},
		{"too many objects", "Prepare", "SimulatorLimitExceeded", func(e *dsEnv) {
			for i := 0; i <= dsMaxExecutionObjects; i++ {
				e.object("src", fmt.Sprintf("data/many/%04d", i), "text/plain", "")
			}
		}},
		{"too many bytes", "Prepare", "SimulatorLimitExceeded", func(e *dsEnv) {
			e.object("src", "data/big", "application/octet-stream", strings.Repeat("x", dsMaxExecutionBytes))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newDS(t)
			e.object("src", "data/a", "text/plain", "alpha")
			e.object("src", "data/b", "text/plain", "bravo")
			e.object("dst", "copy/a", "text/plain", "previous")
			task := e.task(nil)
			c.setup(e)
			before := e.objects("dst")
			got := e.runDue(e.start(task, nil))
			result := got["Result"].(map[string]any)
			if got["Status"] != "ERROR" || result["ErrorCode"] != c.code || result[c.phase+"Status"] != "ERROR" || dsNum(t, got["BytesWritten"]) != 0 || got["EndTime"] == nil {
				t.Fatalf("%v", got)
			}
			if c.phase == "Prepare" && result["TransferStatus"] != "PENDING" || c.phase == "Transfer" && (result["PrepareStatus"] != "SUCCESS" || result["VerifyStatus"] != "PENDING") {
				t.Fatalf("phases %v", result)
			}
			if after := e.objects("dst"); mustJSON(t, after) != mustJSON(t, before) {
				t.Fatalf("destination changed: %v -> %v", before, after)
			}
		})
	}
}

func TestDataSyncStorageFaultDuringRunIsReportedAndRollsBack(t *testing.T) {
	e := newDS(t)
	e.object("src", "data/a", "text/plain", "alpha")
	e.object("src", "data/z/broken", "text/plain", "x")
	task := e.task(nil)
	exec := e.start(task, nil)
	e.h.now = e.h.now.Add(dsLaunchDelay)
	if r := e.call("DescribeTaskExecution", map[string]any{"TaskExecutionArn": exec}); r.status != 500 {
		t.Fatalf("want 500, got %d %s", r.status, r.raw)
	}
	var status string
	if err := e.h.db.QueryRow("SELECT status FROM aws_datasync_executions WHERE arn=?", exec).Scan(&status); err != nil || status != "LAUNCHING" || len(e.objects("dst")) != 0 {
		t.Fatalf("a failed run changed state: %s %v %v", status, err, e.objects("dst"))
	}
	inject(t, e.h.db, "DELETE FROM dstest_objects WHERE key='data/z/broken'")
	if got := e.execution(exec); got["Status"] != "SUCCESS" {
		t.Fatalf("retry %v", got)
	}
}

func TestDataSyncQueueingAndCancellation(t *testing.T) {
	e := newDS(t)
	e.object("src", "data/a", "text/plain", "alpha")
	task := e.task(nil)
	first := e.start(task, nil)
	second := e.start(task, nil)
	if got := e.execution(second); got["Status"] != "QUEUED" || got["LaunchTime"] != nil {
		t.Fatalf("second %v", got)
	}
	e.refused(e.call("StartTaskExecution", map[string]any{"TaskArn": task, "OverrideOptions": map[string]any{"TaskQueueing": "DISABLED"}}), 400, "InvalidRequestException")
	e.refused(e.call("DeleteTask", map[string]any{"TaskArn": task}), 400, "InvalidRequestException")
	e.h.now = e.h.now.Add(time.Second)
	e.ok("CancelTaskExecution", map[string]any{"TaskExecutionArn": first})
	got := e.execution(first)
	result := got["Result"].(map[string]any)
	if got["Status"] != "ERROR" || result["ErrorCode"] != "SimulatorCancelled" || result["TransferStatus"] != "PENDING" || len(e.objects("dst")) != 0 ||
		dsNum(t, got["FilesTransferred"]) != 0 || dsNum(t, got["BytesWritten"]) != 0 {
		t.Fatalf("cancelled %v", got)
	}
	e.refused(e.call("CancelTaskExecution", map[string]any{"TaskExecutionArn": first}), 400, "InvalidRequestException")
	// The queued execution launches when the first is cancelled.
	launched := e.execution(second)
	if launched["Status"] != "LAUNCHING" || dsNum(t, launched["LaunchTime"]) != e.h.now.UnixMilli() {
		t.Fatalf("promoted %v", launched)
	}
	third := e.start(task, nil)
	e.ok("CancelTaskExecution", map[string]any{"TaskExecutionArn": third})
	if got := e.execution(third); got["Status"] != "ERROR" || got["LaunchTime"] != nil {
		t.Fatalf("cancelled queued %v", got)
	}
	fourth := e.start(task, nil)
	// Moving past two launch delays runs the second, then the fourth at the second's end.
	e.h.now = e.h.now.Add(2 * dsLaunchDelay)
	list := e.ok("ListTaskExecutions", map[string]any{"TaskArn": task})["TaskExecutions"].([]any)
	statuses := []string{}
	for _, item := range list {
		statuses = append(statuses, item.(map[string]any)["Status"].(string))
	}
	if strings.Join(statuses, ",") != "ERROR,SUCCESS,ERROR,SUCCESS" {
		t.Fatalf("statuses %v", statuses)
	}
	if e.execution(fourth)["Result"].(map[string]any)["ErrorCode"] != nil || e.objects("dst")["copy/a"] != "text/plain|STANDARD|alpha" {
		t.Fatal("the chained run did not copy")
	}
	e.ok("DeleteTask", map[string]any{"TaskArn": task})
	if n := e.count("aws_datasync_executions"); n != 0 {
		t.Fatalf("executions survive their task: %d", n)
	}
}

func TestDataSyncQueueQuotaAndConcurrentStarts(t *testing.T) {
	e := newDS(t)
	task := e.task(nil)
	var wg sync.WaitGroup
	statuses := make(chan int, dsQueuedPerTask+5)
	for i := 0; i < dsQueuedPerTask+5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses <- e.call("StartTaskExecution", map[string]any{"TaskArn": task}).status
		}()
	}
	wg.Wait()
	close(statuses)
	ok, refused := 0, 0
	for s := range statuses {
		switch s {
		case 200:
			ok++
		case 400:
			refused++
		default:
			t.Fatalf("concurrent start answered %d", s)
		}
	}
	var launching, queued int
	if err := e.h.db.QueryRow("SELECT count(*) FILTER (WHERE status='LAUNCHING'), count(*) FILTER (WHERE status='QUEUED') FROM aws_datasync_executions").Scan(&launching, &queued); err != nil {
		t.Fatal(err)
	}
	if ok != dsQueuedPerTask+1 || refused != 4 || launching != 1 || queued != dsQueuedPerTask {
		t.Fatalf("ok %d refused %d launching %d queued %d", ok, refused, launching, queued)
	}
}

func TestDataSyncTaskAndLocationQuotasCountInsideTheTransaction(t *testing.T) {
	e := newDS(t)
	src := e.location("src", "", dsSrcRole)
	for i := 0; i < dsTasksPerRegion; i++ {
		inject(t, e.h.db, fmt.Sprintf(`INSERT INTO aws_datasync_tasks(arn,region,name,source_arn,destination_arn,mode,options,includes,excludes,created_ms,tags)
 VALUES('arn:aws:datasync:us-east-1:000000000000:task/task-%017x','us-east-1',NULL,'%s','%s','BASIC','{}','[]','[]',0,'[]')`, i, src, src))
	}
	e.refused(e.call("CreateTask", map[string]any{"SourceLocationArn": src, "DestinationLocationArn": src}), 400, "InvalidRequestException")
	if r := e.in("ap-northeast-1", "CreateLocationS3", map[string]any{"S3BucketArn": "arn:aws:s3:::src", "S3Config": map[string]any{"BucketAccessRoleArn": dsSrcRole}}); r.status != 200 {
		t.Fatalf("other Region %s", r.raw)
	}
	for i := 1; i < dsLocationsPerRegion; i++ {
		inject(t, e.h.db, fmt.Sprintf(`INSERT INTO aws_datasync_locations(arn,region,bucket,subdirectory,storage_class,role_arn,created_ms,tags)
 VALUES('arn:aws:datasync:us-east-1:000000000000:location/loc-%017d','us-east-1','src','','STANDARD','%s',0,'[]')`, i, dsSrcRole))
	}
	e.refused(e.call("CreateLocationS3", map[string]any{"S3BucketArn": "arn:aws:s3:::src", "S3Config": map[string]any{"BucketAccessRoleArn": dsSrcRole}}), 400, "InvalidRequestException")
}

func TestDataSyncAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	for _, decision := range []string{"explicit", "implicit"} {
		t.Run(decision, func(t *testing.T) {
			e := newDS(t)
			e.object("src", "data/a", "text/plain", "alpha")
			task := e.task(map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})
			loc := e.ok("DescribeTask", map[string]any{"TaskArn": task})["SourceLocationArn"].(string)
			exec := e.start(task, nil)
			deny := func(action string) {
				if decision == "explicit" {
					e.h.policy.deny[action] = true
				} else {
					e.implicit[action] = true
				}
			}
			allow := func(action string) {
				delete(e.h.policy.deny, action)
				delete(e.implicit, action)
			}
			s3 := map[string]any{"S3BucketArn": "arn:aws:s3:::src", "S3Config": map[string]any{"BucketAccessRoleArn": dsSrcRole}}
			tagged := map[string]any{"S3BucketArn": "arn:aws:s3:::src", "S3Config": map[string]any{"BucketAccessRoleArn": dsSrcRole}, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}
			missing := strings.Replace(task, task[len(task)-17:], "00000000000000000", 1)
			cases := []struct {
				action string
				op     string
				input  map[string]any
			}{
				{"datasync:CreateLocationS3", "CreateLocationS3", s3},
				{"iam:PassRole", "CreateLocationS3", s3},
				{"datasync:TagResource", "CreateLocationS3", tagged},
				{"iam:PassRole", "UpdateLocationS3", map[string]any{"LocationArn": loc, "S3Config": map[string]any{"BucketAccessRoleArn": dsDstRole}}},
				{"datasync:UpdateLocationS3", "UpdateLocationS3", map[string]any{"LocationArn": loc, "Subdirectory": "x"}},
				{"datasync:DescribeLocationS3", "DescribeLocationS3", map[string]any{"LocationArn": loc}},
				{"datasync:ListLocations", "ListLocations", map[string]any{}},
				{"datasync:DeleteLocation", "DeleteLocation", map[string]any{"LocationArn": loc}},
				{"datasync:CreateTask", "CreateTask", map[string]any{"SourceLocationArn": loc, "DestinationLocationArn": loc}},
				{"datasync:TagResource", "CreateTask", map[string]any{"SourceLocationArn": loc, "DestinationLocationArn": loc, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}},
				{"datasync:DescribeTask", "DescribeTask", map[string]any{"TaskArn": missing}},
				{"datasync:ListTasks", "ListTasks", map[string]any{}},
				{"datasync:UpdateTask", "UpdateTask", map[string]any{"TaskArn": task, "Name": "x"}},
				{"datasync:DeleteTask", "DeleteTask", map[string]any{"TaskArn": task}},
				{"datasync:StartTaskExecution", "StartTaskExecution", map[string]any{"TaskArn": task}},
				{"datasync:TagResource", "StartTaskExecution", map[string]any{"TaskArn": task, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}},
				{"datasync:DescribeTaskExecution", "DescribeTaskExecution", map[string]any{"TaskExecutionArn": exec}},
				{"datasync:ListTaskExecutions", "ListTaskExecutions", map[string]any{}},
				{"datasync:CancelTaskExecution", "CancelTaskExecution", map[string]any{"TaskExecutionArn": exec}},
				{"datasync:TagResource", "TagResource", map[string]any{"ResourceArn": task, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}},
				{"datasync:UntagResource", "UntagResource", map[string]any{"ResourceArn": task, "Keys": []any{"k"}}},
				{"datasync:ListTagsForResource", "ListTagsForResource", map[string]any{"ResourceArn": missing}},
			}
			// Once the launch delay passes, a denied request must not run the execution either.
			e.h.now = e.h.now.Add(dsLaunchDelay)
			for _, c := range cases {
				before := e.snapshotState()
				deny(c.action)
				e.refused(e.call(c.op, c.input), 403, "AccessDeniedException")
				allow(c.action)
				if after := e.snapshotState(); after != before {
					t.Fatalf("%s denied %s changed state", c.op, c.action)
				}
			}
			if len(e.objects("dst")) != 0 {
				t.Fatal("a denied request ran the execution")
			}
			if got := e.execution(exec); got["Status"] != "SUCCESS" {
				t.Fatalf("allowed read %v", got)
			}
		})
	}
}

// snapshotState serializes every DataSync table and the fake destination.
func (e *dsEnv) snapshotState() string {
	e.t.Helper()
	var b strings.Builder
	for _, query := range []string{
		"SELECT " + dsLocationColumns + " FROM aws_datasync_locations ORDER BY seq",
		"SELECT " + dsTaskColumns + " FROM aws_datasync_tasks ORDER BY seq",
		"SELECT " + dsExecutionColumns + " FROM aws_datasync_executions ORDER BY seq",
		"SELECT bucket,key,data FROM dstest_objects ORDER BY bucket,key",
	} {
		rows, err := e.h.db.Query(query)
		if err != nil {
			e.t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(cols))
			pointers := make([]any, len(cols))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				e.t.Fatal(err)
			}
			fmt.Fprintf(&b, "%v\n", values)
		}
		rows.Close()
	}
	return b.String()
}

func TestDataSyncAuthorizesExactResources(t *testing.T) {
	e := newDS(t)
	src, dst := e.location("src", "", dsSrcRole), e.location("dst", "", dsDstRole)
	e.h.policy.calls = nil
	task := e.ok("CreateTask", map[string]any{"SourceLocationArn": src, "DestinationLocationArn": dst})["TaskArn"].(string)
	want := []string{"snapshot datasync:CreateTask " + src, "snapshot datasync:CreateTask " + dst}
	if mustJSON(t, e.h.policy.calls) != mustJSON(t, want) {
		t.Fatalf("CreateTask checked %v", e.h.policy.calls)
	}
	e.h.policy.calls = nil
	e.ok("CreateLocationS3", map[string]any{"S3BucketArn": "arn:aws:s3:::src", "S3Config": map[string]any{"BucketAccessRoleArn": dsSrcRole}})
	if mustJSON(t, e.h.policy.calls) != mustJSON(t, []string{"snapshot datasync:CreateLocationS3 *", "snapshot iam:PassRole " + dsSrcRole}) {
		t.Fatalf("CreateLocationS3 checked %v", e.h.policy.calls)
	}
	e.h.policy.calls = nil
	e.ok("UpdateLocationS3", map[string]any{"LocationArn": src, "Subdirectory": "x"})
	if mustJSON(t, e.h.policy.calls) != mustJSON(t, []string{"snapshot datasync:UpdateLocationS3 " + src}) {
		t.Fatalf("UpdateLocationS3 without S3Config checked %v", e.h.policy.calls)
	}
	e.h.policy.calls = nil
	exec := e.start(task, nil)
	if mustJSON(t, e.h.policy.calls) != mustJSON(t, []string{"snapshot datasync:StartTaskExecution " + task}) {
		t.Fatalf("StartTaskExecution checked %v", e.h.policy.calls)
	}
	e.h.policy.calls = nil
	e.ok("ListTaskExecutions", map[string]any{"TaskArn": task})
	e.ok("ListTagsForResource", map[string]any{"ResourceArn": exec})
	if mustJSON(t, e.h.policy.calls) != mustJSON(t, []string{"simulator-admin datasync:ListTaskExecutions *", "simulator-admin datasync:ListTagsForResource " + exec}) {
		t.Fatalf("list checks %v", e.h.policy.calls)
	}
}

func TestDataSyncPaginationAndFilters(t *testing.T) {
	e := newDS(t)
	var locations []string
	for i := 0; i < 3; i++ {
		locations = append(locations, e.location("src", fmt.Sprintf("p%d", i), dsSrcRole))
	}
	other := e.location("dst", "", dsDstRole)
	page := e.ok("ListLocations", map[string]any{"MaxResults": 2})
	if len(page["Locations"].([]any)) != 2 || page["NextToken"] == nil {
		t.Fatalf("first page %v", page)
	}
	next := e.ok("ListLocations", map[string]any{"MaxResults": 2, "NextToken": page["NextToken"]})
	if len(next["Locations"].([]any)) != 2 || next["NextToken"] != nil {
		t.Fatalf("second page %v", next)
	}
	uri := func(op string, values ...any) []any {
		return []any{map[string]any{"Name": "LocationUri", "Operator": op, "Values": values}}
	}
	for op, want := range map[string]int{"BeginsWith": 3, "Contains": 1, "NotContains": 3, "Equals": 1, "NotEquals": 3} {
		value := "s3://src/"
		switch op {
		case "Contains", "NotContains":
			value = "p1"
		case "Equals", "NotEquals":
			value = "s3://dst/"
		}
		got := e.ok("ListLocations", map[string]any{"Filters": uri(op, value)})["Locations"].([]any)
		if len(got) != want {
			t.Fatalf("%s %s: %v", op, value, got)
		}
	}
	if got := e.ok("ListLocations", map[string]any{"Filters": uri("In", "s3://dst/", "s3://src/p0/")})["Locations"].([]any); len(got) != 2 {
		t.Fatalf("In %v", got)
	}
	types := e.ok("ListLocations", map[string]any{"Filters": []any{map[string]any{"Name": "LocationType", "Operator": "NotEquals", "Values": []any{"S3"}}}})
	if len(types["Locations"].([]any)) != 0 {
		t.Fatalf("type filter %v", types)
	}
	filtered := e.ok("ListLocations", map[string]any{"MaxResults": 1, "Filters": uri("BeginsWith", "s3://src/")})
	e.refused(e.call("ListLocations", map[string]any{"NextToken": filtered["NextToken"]}), 400, "InvalidRequestException")
	for name, in := range map[string]map[string]any{
		"zero":          {"MaxResults": 0},
		"bad token":     {"NextToken": "abc"},
		"creation time": {"Filters": []any{map[string]any{"Name": "CreationTime", "Operator": "LessThan", "Values": []any{"1"}}}},
		"operator":      {"Filters": []any{map[string]any{"Name": "LocationType", "Operator": "Contains", "Values": []any{"S3"}}}},
		"two values":    {"Filters": uri("Equals", "a", "b")},
		"no values":     {"Filters": uri("In")},
	} {
		if r := e.call("ListLocations", in); r.status != 400 || r.code() != "InvalidRequestException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	a := e.ok("CreateTask", map[string]any{"SourceLocationArn": locations[0], "DestinationLocationArn": other})["TaskArn"].(string)
	b := e.ok("CreateTask", map[string]any{"SourceLocationArn": locations[1], "DestinationLocationArn": locations[2], "Name": "b"})["TaskArn"].(string)
	byLocation := func(op string, values ...any) []any {
		in := map[string]any{"Filters": []any{map[string]any{"Name": "LocationId", "Operator": op, "Values": values}}}
		return e.ok("ListTasks", in)["Tasks"].([]any)
	}
	if got := byLocation("Equals", other); len(got) != 1 || got[0].(map[string]any)["TaskArn"] != a {
		t.Fatalf("destination filter %v", got)
	}
	if got := byLocation("NotEquals", other); len(got) != 1 || got[0].(map[string]any)["TaskArn"] != b || got[0].(map[string]any)["Name"] != "b" {
		t.Fatalf("NotEquals %v", got)
	}
	if got := byLocation("In", locations[0], locations[2]); len(got) != 2 {
		t.Fatalf("In %v", got)
	}
	tasks := e.ok("ListTasks", map[string]any{"MaxResults": 1})
	if len(tasks["Tasks"].([]any)) != 1 || tasks["NextToken"] == nil {
		t.Fatalf("task page %v", tasks)
	}
	if rest := e.ok("ListTasks", map[string]any{"MaxResults": 1, "NextToken": tasks["NextToken"]}); len(rest["Tasks"].([]any)) != 1 || rest["NextToken"] != nil {
		t.Fatalf("task page 2 %v", rest)
	}
	first := e.start(a, nil)
	e.start(b, nil)
	e.start(a, nil)
	execs := e.ok("ListTaskExecutions", map[string]any{"MaxResults": 1, "TaskArn": a})
	if len(execs["TaskExecutions"].([]any)) != 1 || execs["TaskExecutions"].([]any)[0].(map[string]any)["TaskExecutionArn"] != first || execs["NextToken"] == nil {
		t.Fatalf("execution page %v", execs)
	}
	e.refused(e.call("ListTaskExecutions", map[string]any{"NextToken": execs["NextToken"]}), 400, "InvalidRequestException")
	if rest := e.ok("ListTaskExecutions", map[string]any{"TaskArn": a, "NextToken": execs["NextToken"]}); len(rest["TaskExecutions"].([]any)) != 1 || rest["NextToken"] != nil {
		t.Fatalf("execution page 2 %v", rest)
	}
	if all := e.ok("ListTaskExecutions", map[string]any{}); len(all["TaskExecutions"].([]any)) != 3 {
		t.Fatalf("all executions %v", all)
	}
	missing := strings.Replace(a, a[len(a)-17:], "00000000000000000", 1)
	e.refused(e.call("ListTaskExecutions", map[string]any{"TaskArn": missing}), 400, "InvalidRequestException")
	e.refused(e.call("ListTasks", map[string]any{"Filters": []any{map[string]any{"Name": "CreationTime", "Operator": "Equals", "Values": []any{"1"}}}}), 400, "InvalidRequestException")
}

func TestDataSyncTagsOnLocationsTasksAndExecutions(t *testing.T) {
	e := newDS(t)
	task := e.task(map[string]any{"Tags": []any{map[string]any{"Key": "a", "Value": "1"}}})
	exec := e.start(task, map[string]any{"Tags": []any{map[string]any{"Key": "run", "Value": "first"}}})
	loc := e.ok("DescribeTask", map[string]any{"TaskArn": task})["SourceLocationArn"].(string)
	e.ok("TagResource", map[string]any{"ResourceArn": task, "Tags": []any{map[string]any{"Key": "a", "Value": "2"}, map[string]any{"Key": "b", "Value": "z"}}})
	tags := e.ok("ListTagsForResource", map[string]any{"ResourceArn": task})["Tags"].([]any)
	if mustJSON(t, tags) != `[{"Key":"a","Value":"2"},{"Key":"b","Value":"z"}]` {
		t.Fatalf("task tags %v", tags)
	}
	if got := e.ok("ListTagsForResource", map[string]any{"ResourceArn": exec})["Tags"]; mustJSON(t, got) != `[{"Key":"run","Value":"first"}]` {
		t.Fatalf("execution tags %v", got)
	}
	e.ok("TagResource", map[string]any{"ResourceArn": loc, "Tags": []any{map[string]any{"Key": "x", "Value": "y"}}})
	e.ok("UntagResource", map[string]any{"ResourceArn": task, "Keys": []any{"a", "missing"}})
	page := e.ok("ListTagsForResource", map[string]any{"ResourceArn": task, "MaxResults": 1})
	if mustJSON(t, page["Tags"]) != `[{"Key":"b","Value":"z"}]` || page["NextToken"] != nil {
		t.Fatalf("after untag %v", page)
	}
	e.ok("TagResource", map[string]any{"ResourceArn": loc, "Tags": []any{map[string]any{"Key": "z", "Value": "1"}}})
	first := e.ok("ListTagsForResource", map[string]any{"ResourceArn": loc, "MaxResults": 1})
	second := e.ok("ListTagsForResource", map[string]any{"ResourceArn": loc, "MaxResults": 1, "NextToken": first["NextToken"]})
	if mustJSON(t, first["Tags"]) != `[{"Key":"x","Value":"y"}]` || mustJSON(t, second["Tags"]) != `[{"Key":"z","Value":"1"}]` || second["NextToken"] != nil {
		t.Fatalf("tag pages %v %v", first, second)
	}
	e.refused(e.call("ListTagsForResource", map[string]any{"ResourceArn": task, "NextToken": first["NextToken"]}), 400, "InvalidRequestException")
	// A token bound to this resource but positioned past the 50-tag maximum is refused, not read.
	e.refused(e.call("ListTagsForResource", map[string]any{"ResourceArn": loc, "NextToken": pageToken("ListTagsForResource", "us-east-1", loc, 51)}), 400, "InvalidRequestException")
	if r := e.call("ListTagsForResource", map[string]any{"ResourceArn": loc, "NextToken": pageToken("ListTagsForResource", "us-east-1", loc, 50)}); r.status != 200 || len(r.body["Tags"].([]any)) != 0 || r.body["NextToken"] != nil {
		t.Fatalf("a token at the tag maximum reads an empty last page: %d %s", r.status, r.raw)
	}
	many := []any{}
	for i := 0; i < 50; i++ {
		many = append(many, map[string]any{"Key": fmt.Sprintf("k%d", i), "Value": "v"})
	}
	e.refused(e.call("TagResource", map[string]any{"ResourceArn": loc, "Tags": many}), 400, "InvalidRequestException")
	e.refused(e.call("TagResource", map[string]any{"ResourceArn": loc, "Tags": []any{map[string]any{"Key": "d", "Value": "1"}, map[string]any{"Key": "d", "Value": "2"}}}), 400, "InvalidRequestException")
	for _, arn := range []string{
		"arn:aws:datasync:us-east-1:000000000000:agent/agent-0123456789abcdef0",
		"arn:aws:datasync:ap-northeast-1:000000000000:task/task-0123456789abcdef0",
		strings.Replace(task, task[len(task)-17:], "00000000000000000", 1),
	} {
		e.refused(e.call("ListTagsForResource", map[string]any{"ResourceArn": arn}), 400, "InvalidRequestException")
		e.refused(e.call("TagResource", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}), 400, "InvalidRequestException")
	}
}

func TestDataSyncRegionsAreIsolated(t *testing.T) {
	e := newDS(t)
	task := e.task(nil)
	exec := e.start(task, nil)
	loc := e.ok("DescribeTask", map[string]any{"TaskArn": task})["SourceLocationArn"].(string)
	tokyo := func(op string, in map[string]any) reply { return e.in("ap-northeast-1", op, in) }
	for op, in := range map[string]map[string]any{
		"DescribeLocationS3":    {"LocationArn": loc},
		"DescribeTask":          {"TaskArn": task},
		"DescribeTaskExecution": {"TaskExecutionArn": exec},
		"CancelTaskExecution":   {"TaskExecutionArn": exec},
		"DeleteTask":            {"TaskArn": task},
		"StartTaskExecution":    {"TaskArn": task},
		"CreateTask":            {"SourceLocationArn": loc, "DestinationLocationArn": loc},
	} {
		if r := tokyo(op, in); r.status != 400 || r.code() != "InvalidRequestException" {
			t.Fatalf("%s from another Region: %d %s", op, r.status, r.raw)
		}
	}
	for op, member := range map[string]string{"ListLocations": "Locations", "ListTasks": "Tasks", "ListTaskExecutions": "TaskExecutions"} {
		if r := tokyo(op, map[string]any{}); r.status != 200 || len(r.body[member].([]any)) != 0 {
			t.Fatalf("%s from another Region: %s", op, r.raw)
		}
	}
	// The other Region's clock reads do not run this Region's execution.
	e.h.now = e.h.now.Add(dsLaunchDelay)
	tokyo("ListTaskExecutions", map[string]any{})
	var status string
	if err := e.h.db.QueryRow("SELECT status FROM aws_datasync_executions").Scan(&status); err != nil || status != "LAUNCHING" {
		t.Fatalf("another Region ran the execution: %s %v", status, err)
	}
}

func TestDataSyncStateSurvivesRestartAndRunsOnTheNewEngine(t *testing.T) {
	e := newDS(t)
	e.object("src", "data/a", "text/plain", "alpha")
	task := e.task(map[string]any{"Name": "persisted"})
	exec := e.start(task, nil)
	engine, err := New(e.h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: e.h.policy.authorize, Now: func() time.Time { return e.h.now }}, []*Service{dataSync})
	if err != nil {
		t.Fatal(err)
	}
	e.wire(engine)
	e.h.engine = engine
	if got := e.ok("DescribeTask", map[string]any{"TaskArn": task}); got["Name"] != "persisted" || got["Status"] != "RUNNING" {
		t.Fatalf("after restart %v", got)
	}
	if got := e.runDue(exec); got["Status"] != "SUCCESS" || e.objects("dst")["copy/a"] != "text/plain|STANDARD|alpha" {
		t.Fatalf("run after restart %v", got)
	}
}

func TestDataSyncExecutionsExpireAfterThirtyDays(t *testing.T) {
	e := newDS(t)
	task := e.task(nil)
	exec := e.start(task, nil)
	e.runDue(exec)
	e.h.now = e.h.now.Add(dsExecutionRetention - time.Millisecond)
	if got := e.execution(exec); got["Status"] != "SUCCESS" {
		t.Fatalf("within retention %v", got)
	}
	e.h.now = e.h.now.Add(time.Millisecond)
	e.refused(e.call("DescribeTaskExecution", map[string]any{"TaskExecutionArn": exec}), 400, "InvalidRequestException")
	e.refused(e.call("ListTagsForResource", map[string]any{"ResourceArn": exec}), 400, "InvalidRequestException")
	if got := e.ok("DescribeTask", map[string]any{"TaskArn": task}); got["CurrentTaskExecutionArn"] != nil {
		t.Fatalf("expired execution still current %v", got)
	}
	if n := e.count("aws_datasync_executions"); n != 1 {
		t.Fatalf("expired row removed before the next start: %d", n)
	}
	e.start(task, nil)
	if n := e.count("aws_datasync_executions"); n != 1 {
		t.Fatalf("expired row kept after the next start: %d", n)
	}
}

func TestDataSyncUnboundOperationsAnswer501(t *testing.T) {
	e := newDS(t)
	for _, op := range []string{"CreateAgent", "CreateLocationNfs", "DescribeLocationEfs", "UpdateTaskExecution", "ListAgents"} {
		if r := e.call(op, map[string]any{}); r.status != 501 || r.code() != "UnknownOperationException" {
			t.Fatalf("%s: %d %s", op, r.status, r.raw)
		}
	}
	if r := e.call("StartDiscoveryJob", map[string]any{}); r.status != 400 || r.code() != "UnknownOperationException" {
		t.Fatalf("operation absent from the model: %d %s", r.status, r.raw)
	}
}

func TestDataSyncDamagedRowsAnswerInternalAndStayUnchanged(t *testing.T) {
	e := newDS(t)
	task := e.task(nil)
	exec := e.start(task, nil)
	loc := e.ok("DescribeTask", map[string]any{"TaskArn": task})["SourceLocationArn"].(string)
	inject(t, e.h.db, "UPDATE aws_datasync_locations SET tags='{' WHERE arn='"+loc+"'", "UPDATE aws_datasync_tasks SET options='[' WHERE arn='"+task+"'",
		"UPDATE aws_datasync_executions SET result='x' WHERE arn='"+exec+"'")
	before := e.snapshotState()
	for op, in := range map[string]map[string]any{
		"DescribeLocationS3":    {"LocationArn": loc},
		"ListLocations":         {},
		"DescribeTask":          {"TaskArn": task},
		"UpdateTask":            {"TaskArn": task, "Name": "x"},
		"DescribeTaskExecution": {"TaskExecutionArn": exec},
		"CancelTaskExecution":   {"TaskExecutionArn": exec},
		"TagResource":           {"ResourceArn": loc, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}},
	} {
		if r := e.call(op, in); r.status != 500 {
			t.Fatalf("%s on a damaged row: %d %s", op, r.status, r.raw)
		}
	}
	if after := e.snapshotState(); after != before {
		t.Fatal("a damaged row was rewritten")
	}
}

func TestDataSyncPatternsMatchTheDocumentedSyntax(t *testing.T) {
	parse := func(value string, include bool) []dsPattern {
		t.Helper()
		p, _, err := dsParseFilters([]any{map[string]any{"FilterType": "SIMPLE_PATTERN", "Value": value}}, include)
		if err != nil {
			t.Fatalf("%s: %v", value, err)
		}
		return p
	}
	for _, c := range []struct {
		pattern, path string
		want          bool
	}{
		{"/dir", "/dir/a", true}, {"/dir", "/dir", true}, {"/dir", "/dirx/a", false}, {"/dir/", "/dir/a", true},
		{"/movies_folder*", "/movies_folder1/x", true}, {"*.tmp", "/a/b.tmp", true}, {"*.tmp", "/a/b.tmpx", false},
		{"*/.temp", "/a/.temp/x", true}, {`/a\*b`, "/a*b", true}, {`/a\*b`, "/axb", false}, {`/a\|b`, "/a|b", true},
		{`/a\qb`, "/aqb", true}, {`/a\qb`, "/ab", false}, {"/a*b*c", "/a1b2c", true}, {"/a*b*c", "/a1c", false}, {"/Dir", "/dir", false},
	} {
		patterns := parse(c.pattern, false)
		if got := patterns[0].match(c.path); got != c.want {
			t.Fatalf("%q against %q = %v", c.pattern, c.path, got)
		}
	}
	if got := parse(`/a\qb`, false)[0]; len(got) != 1 || got[0] != "/aqb" {
		t.Fatalf("a backslash before another character is ignored: %v", got)
	}
	if p := parse("/a|/b*", true); len(p) != 2 || !dsSelected("/b1", p, nil) || dsSelected("/c", p, nil) {
		t.Fatal("includes")
	}
	if !dsSelected("/a", nil, nil) || dsSelected("/a", parse("/a", true), parse("/a", false)) {
		t.Fatal("an exclude wins over an include")
	}
	for _, bad := range []string{"*.txt", "/a*b", "/a**"} {
		if _, _, err := dsParseFilters([]any{map[string]any{"FilterType": "SIMPLE_PATTERN", "Value": bad}}, true); err == nil {
			t.Fatalf("include %q accepted", bad)
		}
	}
}

func TestDataSyncRequiresTheTrustedBridgeAndSnapshot(t *testing.T) {
	e := newDS(t)
	task := e.task(nil)
	exec := e.start(task, nil)
	e.h.engine.cfg.DataSyncS3 = nil
	e.h.now = e.h.now.Add(dsLaunchDelay)
	if r := e.call("DescribeTaskExecution", map[string]any{"TaskExecutionArn": exec}); r.status != 500 {
		t.Fatalf("without a bridge: %d %s", r.status, r.raw)
	}
	e.h.engine.cfg.AuthorizeSnapshot = nil
	if r := e.call("StartTaskExecution", map[string]any{"TaskArn": task}); r.status != 500 {
		t.Fatalf("without a snapshot: %d %s", r.status, r.raw)
	}
	e.h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) { return nil, nil }
	if r := e.call("StartTaskExecution", map[string]any{"TaskArn": task}); r.status != 500 {
		t.Fatalf("without an evaluator: %d %s", r.status, r.raw)
	}
	e.h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) { return nil, errors.New("down") }
	if r := e.call("StartTaskExecution", map[string]any{"TaskArn": task}); r.status != 500 {
		t.Fatalf("snapshot failure: %d %s", r.status, r.raw)
	}
}

func TestDataSyncStorageFaultsLeaveStateUnchangedAndRetrySucceeds(t *testing.T) {
	type step struct {
		prepare func(e *dsEnv) map[string]any
		op      string
	}
	named := func(e *dsEnv) (string, string) {
		e.object("src", "data/a", "text/plain", "alpha")
		task := e.task(map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})
		return task, e.ok("DescribeTask", map[string]any{"TaskArn": task})["SourceLocationArn"].(string)
	}
	steps := map[string]step{
		"CreateLocationS3": {func(e *dsEnv) map[string]any {
			return map[string]any{"S3BucketArn": "arn:aws:s3:::src", "S3Config": map[string]any{"BucketAccessRoleArn": dsSrcRole}}
		}, "CreateLocationS3"},
		"UpdateLocationS3": {func(e *dsEnv) map[string]any {
			_, loc := named(e)
			return map[string]any{"LocationArn": loc, "Subdirectory": "x"}
		}, "UpdateLocationS3"},
		"DeleteLocation": {func(e *dsEnv) map[string]any {
			return map[string]any{"LocationArn": e.location("src", "", dsSrcRole)}
		}, "DeleteLocation"},
		"CreateTask": {func(e *dsEnv) map[string]any {
			src := e.location("src", "", dsSrcRole)
			return map[string]any{"SourceLocationArn": src, "DestinationLocationArn": e.location("dst", "", dsDstRole)}
		}, "CreateTask"},
		"UpdateTask": {func(e *dsEnv) map[string]any {
			task, _ := named(e)
			return map[string]any{"TaskArn": task, "Name": "x", "Options": map[string]any{"TransferMode": "ALL"}}
		}, "UpdateTask"},
		"DeleteTask": {func(e *dsEnv) map[string]any {
			task, _ := named(e)
			e.runDue(e.start(task, nil))
			return map[string]any{"TaskArn": task}
		}, "DeleteTask"},
		"StartTaskExecution runs the due one": {func(e *dsEnv) map[string]any {
			task, _ := named(e)
			e.start(task, nil)
			e.h.now = e.h.now.Add(dsLaunchDelay)
			return map[string]any{"TaskArn": task, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}
		}, "StartTaskExecution"},
		"CancelTaskExecution promotes": {func(e *dsEnv) map[string]any {
			task, _ := named(e)
			first := e.start(task, nil)
			e.start(task, nil)
			return map[string]any{"TaskExecutionArn": first}
		}, "CancelTaskExecution"},
		"DescribeTaskExecution runs": {func(e *dsEnv) map[string]any {
			task, _ := named(e)
			exec := e.start(task, nil)
			e.h.now = e.h.now.Add(dsLaunchDelay)
			return map[string]any{"TaskExecutionArn": exec}
		}, "DescribeTaskExecution"},
		"ListTasks runs": {func(e *dsEnv) map[string]any {
			task, _ := named(e)
			e.start(task, nil)
			e.h.now = e.h.now.Add(dsLaunchDelay)
			return map[string]any{"Filters": []any{map[string]any{"Name": "LocationId", "Operator": "NotEquals", "Values": []any{"x"}}}}
		}, "ListTasks"},
		"ListTaskExecutions": {func(e *dsEnv) map[string]any {
			task, _ := named(e)
			e.runDue(e.start(task, nil))
			return map[string]any{"TaskArn": task}
		}, "ListTaskExecutions"},
		"DescribeTask": {func(e *dsEnv) map[string]any {
			task, _ := named(e)
			e.runDue(e.start(task, nil))
			return map[string]any{"TaskArn": task}
		}, "DescribeTask"},
		"ListLocations": {func(e *dsEnv) map[string]any {
			named(e)
			return map[string]any{}
		}, "ListLocations"},
		"DescribeLocationS3": {func(e *dsEnv) map[string]any {
			_, loc := named(e)
			return map[string]any{"LocationArn": loc}
		}, "DescribeLocationS3"},
		"TagResource": {func(e *dsEnv) map[string]any {
			task, _ := named(e)
			return map[string]any{"ResourceArn": task, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}
		}, "TagResource"},
		"UntagResource": {func(e *dsEnv) map[string]any {
			task, _ := named(e)
			return map[string]any{"ResourceArn": task, "Keys": []any{"k"}}
		}, "UntagResource"},
		"ListTagsForResource": {func(e *dsEnv) map[string]any {
			task, _ := named(e)
			exec := e.start(task, map[string]any{"Tags": []any{map[string]any{"Key": "a", "Value": "b"}}})
			return map[string]any{"ResourceArn": exec}
		}, "ListTagsForResource"},
	}
	for name, s := range steps {
		t.Run(name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}}
				engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
					Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{dataSync})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				e := newDSOn(t, h)
				input := s.prepare(e)
				return func(context.Context) error {
					if r := e.call(s.op, input); r.status != 200 {
						return fmt.Errorf("%d %s", r.status, r.raw)
					}
					return nil
				}
			}
			t.Run("atomic", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
			t.Run("retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
		})
	}
}

func TestDataSyncStartRefusesWhatItWouldIgnoreAndHonoursOverrides(t *testing.T) {
	e := newDS(t)
	e.object("src", "data/a.txt", "text/plain", "alpha")
	e.object("src", "data/b.log", "text/plain", "bravo")
	task := e.task(nil)
	filter := func(v string) []any { return []any{map[string]any{"FilterType": "SIMPLE_PATTERN", "Value": v}} }
	for name, in := range map[string]map[string]any{
		"manifest":        {"TaskArn": task, "ManifestConfig": map[string]any{"Action": "TRANSFER"}},
		"report":          {"TaskArn": task, "TaskReportConfig": map[string]any{"OutputType": "STANDARD"}},
		"include":         {"TaskArn": task, "Includes": filter("*.txt")},
		"exclude":         {"TaskArn": task, "Excludes": filter("/a||/b")},
		"no filter type":  {"TaskArn": task, "Excludes": []any{map[string]any{"Value": "/a"}}},
		"duplicate tags":  {"TaskArn": task, "Tags": []any{map[string]any{"Key": "a", "Value": "1"}, map[string]any{"Key": "a", "Value": "2"}}},
		"override remove": {"TaskArn": task, "OverrideOptions": map[string]any{"PreserveDeletedFiles": "REMOVE"}},
		"override log":    {"TaskArn": task, "OverrideOptions": map[string]any{"LogLevel": "TRANSFER"}},
	} {
		e.refused(e.call("StartTaskExecution", in), 400, "InvalidRequestException")
		if n := e.count("aws_datasync_executions"); n != 0 {
			t.Fatalf("%s stored %d executions", name, n)
		}
	}
	e.refused(e.call("CreateTask", map[string]any{"SourceLocationArn": e.location("src", "", dsSrcRole), "DestinationLocationArn": e.location("dst", "", dsDstRole),
		"Tags": []any{map[string]any{"Key": "a", "Value": "1"}, map[string]any{"Key": "a", "Value": "2"}}}), 400, "InvalidRequestException")
	exec := e.start(task, map[string]any{"Excludes": filter("*.log")})
	if listed := e.ok("ListTasks", map[string]any{})["Tasks"].([]any); listed[0].(map[string]any)["Status"] != "RUNNING" {
		t.Fatalf("ListTasks while launching %v", listed)
	}
	got := e.runDue(exec)
	if got["Status"] != "SUCCESS" || dsNum(t, got["FilesTransferred"]) != 1 || len(got["Excludes"].([]any)) != 1 {
		t.Fatalf("exclude override %v", got)
	}
	if objects := e.objects("dst"); len(objects) != 1 || objects["copy/a.txt"] == "" {
		t.Fatalf("destination %v", objects)
	}
	if listed := e.ok("ListTasks", map[string]any{})["Tasks"].([]any); listed[0].(map[string]any)["Status"] != "AVAILABLE" {
		t.Fatalf("ListTasks after the run %v", listed)
	}
}

func TestDataSyncLocationsRefuseAMissingBucketOrUnusableRoleWithoutStoring(t *testing.T) {
	e := newDS(t)
	e.roles["arn:aws:iam::000000000000:role/untrusted"] = &dsFakeRole{trusted: false, deny: map[string]bool{}}
	for name, in := range map[string]map[string]any{
		"missing bucket":  {"S3BucketArn": "arn:aws:s3:::nosuchbucket", "S3Config": map[string]any{"BucketAccessRoleArn": dsSrcRole}},
		"missing role":    {"S3BucketArn": "arn:aws:s3:::src", "S3Config": map[string]any{"BucketAccessRoleArn": "arn:aws:iam::000000000000:role/nosuchrole"}},
		"untrusted role":  {"S3BucketArn": "arn:aws:s3:::src", "S3Config": map[string]any{"BucketAccessRoleArn": "arn:aws:iam::000000000000:role/untrusted"}},
		"other account":   {"S3BucketArn": "arn:aws:s3:::src", "S3Config": map[string]any{"BucketAccessRoleArn": "arn:aws:iam::111111111111:role/ds-src"}},
		"bucket and role": {"S3BucketArn": "arn:aws:s3:::nosuchbucket", "S3Config": map[string]any{"BucketAccessRoleArn": "arn:aws:iam::000000000000:role/nosuchrole"}},
	} {
		r := e.call("CreateLocationS3", in)
		e.refused(r, 400, "InvalidRequestException")
		if message, _ := r.body["message"].(string); !strings.HasPrefix(message, "S3 location creation failed: ") {
			t.Fatalf("%s: message %s", name, r.raw)
		}
		if n := e.count("aws_datasync_locations"); n != 0 {
			t.Fatalf("%s stored %d locations", name, n)
		}
	}
	loc := e.location("src", "", dsSrcRole)
	before := e.snapshotState()
	// A refused update names the update, not a creation.
	r := e.call("UpdateLocationS3", map[string]any{"LocationArn": loc, "S3Config": map[string]any{"BucketAccessRoleArn": "arn:aws:iam::000000000000:role/untrusted"}})
	e.refused(r, 400, "InvalidRequestException")
	if r.body["message"] != "S3 location update failed: role arn:aws:iam::000000000000:role/untrusted does not exist or does not trust datasync.amazonaws.com." {
		t.Fatalf("role message %s", r.raw)
	}
	inject(t, e.h.db, "DELETE FROM dstest_buckets WHERE name='src'")
	r = e.call("UpdateLocationS3", map[string]any{"LocationArn": loc, "Subdirectory": "moved"})
	e.refused(r, 400, "InvalidRequestException")
	if r.body["message"] != "S3 location update failed: bucket src does not exist." {
		t.Fatalf("bucket message %s", r.raw)
	}
	if after := e.snapshotState(); after != before {
		t.Fatal("a refused update changed the location")
	}
}

func TestDataSyncExcludesTheDefaultPathsWithoutFilters(t *testing.T) {
	e := newDS(t)
	for key, body := range map[string]string{
		"data/a.txt": "kept", "data/snapshot.txt": "kept too", "data/sub/.aws-datasync/note": "not at the root",
		"data/c.snapshot": "x", "data/vol.snapshot/inner": "x", "data/.aws-datasync/meta": "x", "data/.awssync/x": "x", "data/.zfs/y": "x",
	} {
		e.object("src", key, "text/plain", body)
	}
	got := e.runDue(e.start(e.task(nil), nil))
	if got["Status"] != "SUCCESS" || dsNum(t, got["FilesTransferred"]) != 3 || dsNum(t, got["FilesVerified"]) != 3 {
		t.Fatalf("%v", got)
	}
	want := map[string]string{"copy/a.txt": "text/plain|STANDARD|kept", "copy/snapshot.txt": "text/plain|STANDARD|kept too",
		"copy/sub/.aws-datasync/note": "text/plain|STANDARD|not at the root"}
	if objects := e.objects("dst"); mustJSON(t, objects) != mustJSON(t, want) {
		t.Fatalf("default exclusions: %v", objects)
	}
}

// The default exclusions apply to every execution: an include filter that
// names an excluded path does not bring it back, in either task mode.
func TestDataSyncDefaultExclusionsApplyWithIncludesAndInEnhancedMode(t *testing.T) {
	includes := map[string]any{"Includes": []any{map[string]any{"FilterType": "SIMPLE_PATTERN", "Value": "/a.txt|/c.snapshot|/.aws-datasync|/.zfs"}}}
	for _, mode := range []string{"BASIC", "ENHANCED"} {
		for name, extra := range map[string]map[string]any{"no filter": nil, "includes": includes} {
			t.Run(mode+" "+name, func(t *testing.T) {
				e := newDS(t)
				for _, key := range []string{"data/a.txt", "data/c.snapshot", "data/.aws-datasync/meta", "data/.zfs/y"} {
					e.object("src", key, "text/plain", "x")
				}
				task := e.ok("CreateTask", map[string]any{"SourceLocationArn": e.location("src", "data", dsSrcRole), "DestinationLocationArn": e.location("dst", "copy", dsDstRole), "TaskMode": mode})["TaskArn"].(string)
				got := e.runDue(e.start(task, extra))
				objects := e.objects("dst")
				if got["Status"] != "SUCCESS" || dsNum(t, got["FilesTransferred"]) != 1 || len(objects) != 1 || objects["copy/a.txt"] != "text/plain|STANDARD|x" {
					t.Fatalf("%v %v", got, objects)
				}
			})
		}
	}
}

// The destination bucket is checked once per run, before any object, so a
// run that selects no object still fails when the bucket is gone.
func TestDataSyncRunWithoutSelectedObjectsStillNeedsTheDestinationBucket(t *testing.T) {
	for name, setup := range map[string]func(e *dsEnv){
		"empty source prefix":   func(*dsEnv) {},
		"every object excluded": func(e *dsEnv) { e.object("src", "data/c.snapshot", "text/plain", "x") },
	} {
		t.Run(name, func(t *testing.T) {
			e := newDS(t)
			setup(e)
			task := e.task(nil)
			if got := e.runDue(e.start(task, nil)); got["Status"] != "SUCCESS" || dsNum(t, got["FilesTransferred"]) != 0 {
				t.Fatalf("with both buckets %v", got)
			}
			inject(t, e.h.db, "DELETE FROM dstest_buckets WHERE name='dst'")
			got := e.runDue(e.start(task, nil))
			result := got["Result"].(map[string]any)
			if got["Status"] != "ERROR" || result["ErrorCode"] != "FsS3HeadBucketFailed" || result["PrepareStatus"] != "ERROR" || result["TransferStatus"] != "PENDING" ||
				result["ErrorDetail"] != "DataSync can't access the S3 bucket dst: it does not exist." {
				t.Fatalf("without the destination bucket %v", got)
			}
		})
	}
}

func TestDataSyncBasicTasksSkipKeysTheGuideSaysTheyCannotTransfer(t *testing.T) {
	for _, mode := range []string{"BASIC", "ENHANCED"} {
		t.Run(mode, func(t *testing.T) {
			e := newDS(t)
			e.object("src", "data/ok.txt", "text/plain", "ok")
			e.object("src", "data/d//e.txt", "text/plain", "double slash")
			e.object("src", "data/f/./g.txt", "text/plain", "dot segment")
			e.object("src", "data/h/../i.txt", "text/plain", "dot-dot segment")
			task := e.ok("CreateTask", map[string]any{"SourceLocationArn": e.location("src", "data", dsSrcRole), "DestinationLocationArn": e.location("dst", "copy", dsDstRole), "TaskMode": mode})["TaskArn"].(string)
			got := e.runDue(e.start(task, nil))
			objects := e.objects("dst")
			if mode == "BASIC" {
				if got["Status"] != "SUCCESS" || dsNum(t, got["FilesTransferred"]) != 1 || dsNum(t, got["FilesSkipped"]) != 3 || dsNum(t, got["FilesVerified"]) != 1 || len(objects) != 1 || objects["copy/ok.txt"] == "" {
					t.Fatalf("basic %v %v", got, objects)
				}
				return
			}
			if got["Status"] != "SUCCESS" || dsNum(t, got["FilesTransferred"]) != 4 || objects["copy/d//e.txt"] == "" {
				t.Fatalf("enhanced %v %v", got, objects)
			}
		})
	}
	// A destination prefix that makes every key unsupported skips every object in Basic mode.
	e := newDS(t)
	e.object("src", "data/a", "text/plain", "a")
	task := e.ok("CreateTask", map[string]any{"SourceLocationArn": e.location("src", "data", dsSrcRole), "DestinationLocationArn": e.location("dst", "out//", dsDstRole)})["TaskArn"].(string)
	if got := e.runDue(e.start(task, nil)); got["Status"] != "SUCCESS" || dsNum(t, got["FilesSkipped"]) != 1 || len(e.objects("dst")) != 0 {
		t.Fatalf("basic destination prefix %v %v", got, e.objects("dst"))
	}
	// A source prefix alone does the same, although the destination key is an ordinary one.
	for _, mode := range []string{"BASIC", "ENHANCED"} {
		e := newDS(t)
		e.object("src", "in//a", "text/plain", "a")
		task := e.ok("CreateTask", map[string]any{"SourceLocationArn": e.location("src", "in//", dsSrcRole), "DestinationLocationArn": e.location("dst", "copy", dsDstRole), "TaskMode": mode})["TaskArn"].(string)
		got, objects := e.runDue(e.start(task, nil)), e.objects("dst")
		if mode == "BASIC" && (got["Status"] != "SUCCESS" || dsNum(t, got["FilesSkipped"]) != 1 || dsNum(t, got["FilesTransferred"]) != 0 || len(objects) != 0) {
			t.Fatalf("basic source prefix %v %v", got, objects)
		}
		if mode == "ENHANCED" && (got["Status"] != "SUCCESS" || dsNum(t, got["FilesTransferred"]) != 1 || objects["copy/a"] != "text/plain|STANDARD|a") {
			t.Fatalf("enhanced source prefix %v %v", got, objects)
		}
	}
	if !dsBasicKey("/lead") || dsBasicKey("a/b.c") || dsBasicKey("a/..b") {
		t.Fatal("dsBasicKey")
	}
}

func TestDataSyncListTasksAcceptsTheDocumentedStringOperatorsOnLocationId(t *testing.T) {
	e := newDS(t)
	src, dst, other := e.location("src", "", dsSrcRole), e.location("dst", "", dsDstRole), e.location("dst", "x", dsDstRole)
	a := e.ok("CreateTask", map[string]any{"SourceLocationArn": src, "DestinationLocationArn": dst})["TaskArn"].(string)
	b := e.ok("CreateTask", map[string]any{"SourceLocationArn": src, "DestinationLocationArn": other})["TaskArn"].(string)
	list := func(op, value string) []string {
		got := e.ok("ListTasks", map[string]any{"Filters": []any{map[string]any{"Name": "LocationId", "Operator": op, "Values": []any{value}}}})["Tasks"].([]any)
		out := []string{}
		for _, item := range got {
			out = append(out, item.(map[string]any)["TaskArn"].(string))
		}
		return out
	}
	// The user guide's ListTasks example passes a whole location ARN with Contains.
	if got := list("Contains", dst); len(got) != 1 || got[0] != a {
		t.Fatalf("Contains %v", got)
	}
	if got := list("Contains", ":location/"); len(got) != 2 {
		t.Fatalf("Contains fragment %v", got)
	}
	if got := list("NotContains", other); len(got) != 1 || got[0] != a {
		t.Fatalf("NotContains %v", got)
	}
	if got := list("BeginsWith", other); len(got) != 1 || got[0] != b {
		t.Fatalf("BeginsWith %v", got)
	}
}
