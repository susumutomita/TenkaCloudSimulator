package catalog

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// A start that passes every check ends as a FAILED operation with its reason,
// the application stays READY, and no job or snapshot is ever claimed.
func TestFlinkStartFailsWithItsReason(t *testing.T) {
	f := newFlinkTest(t)
	var jar bytes.Buffer
	archive := zip.NewWriter(&jar)
	if _, err := archive.Create("demo/Job.class"); err != nil || archive.Close() != nil {
		t.Fatal("cannot make the archive")
	}
	objects, reads, trusted := map[string]string{"job.jar": jar.String(), "notes.txt": "not an archive"}, 0, true
	f.engine.cfg.Flink = &FlinkAccess{
		Role: func(context.Context, *sql.Tx, string) error {
			if !trusted {
				return &ObjectRefusal{"The execution role is gone."}
			}
			return nil
		},
		Code: func(_ context.Context, _ *sql.Tx, from CodePackage) ([]byte, error) {
			reads++
			if body, ok := objects[from.Key]; ok && from.Bucket == "flink-code" && from.Role == flinkRole {
				return []byte(body), nil
			}
			return nil, &ObjectRefusal{"No object."}
		},
	}
	code := func(suffix, key string) map[string]any {
		return map[string]any{"ApplicationCodeConfiguration" + suffix: map[string]any{"CodeContentType" + suffix: "ZIPFILE", "CodeContent" + suffix: map[string]any{
			"S3ContentLocation" + suffix: map[string]any{"BucketARN" + suffix: "arn:aws:s3:::flink-code", "FileKey" + suffix: key}}}}
	}
	app := func(extra map[string]any) map[string]any {
		input := map[string]any{"ApplicationName": "orders"}
		for name, value := range extra {
			input[name] = value
		}
		return input
	}
	start := func(want string) {
		t.Helper()
		started := f.call("StartApplication", app(nil))
		expect(t, started, 200, "")
		got := f.call("DescribeApplicationOperation", app(map[string]any{"OperationId": started.body["OperationId"]}))
		expect(t, got, 200, "")
		if !strings.Contains(got.raw, `"OperationStatus":"FAILED"`) || !strings.Contains(got.raw, `"ErrorString":"`+want) || !strings.Contains(got.raw, "no Apache Flink engine") {
			t.Fatalf("want a failed start that says %q, got %s", want, got.raw)
		}
		if d := f.detail(f.call("DescribeApplication", app(nil))); d["ApplicationStatus"] != "READY" {
			t.Fatalf("a failed start leaves READY: %v", d)
		}
	}

	expect(t, f.create("orders", nil), 200, "")
	expect(t, f.call("StartApplication", app(nil)), 400, "InvalidApplicationConfigurationException")
	expect(t, f.create("absent", map[string]any{"ApplicationConfiguration": code("", "absent.jar")}), 400, "InvalidArgumentException")
	update := func(version int, configuration map[string]any) map[string]any {
		t.Helper()
		r := f.call("UpdateApplication", app(map[string]any{"CurrentApplicationVersionId": version, "ApplicationConfigurationUpdate": configuration}))
		expect(t, r, 200, "")
		content, _ := lookupPath(f.detail(r), "ApplicationConfigurationDescription.ApplicationCodeConfigurationDescription.CodeContentDescription").(map[string]any)
		return content
	}
	update(1, code("Update", "notes.txt"))
	start("The application code is not a ZIP or JAR archive")
	if content := update(2, code("Update", "job.jar")); fmt.Sprint(content["CodeSize"]) != fmt.Sprint(jar.Len()) {
		t.Fatalf("code of the update: %v", content)
	}
	start("This simulator has no Apache Flink engine")
	// The same object is not loaded again, as AWS documents, and the first
	// version keeps having no code.
	objects["job.jar"], reads = "replaced", 0
	update(3, code("Update", "job.jar"))
	if first := f.call("DescribeApplicationVersion", app(map[string]any{"ApplicationVersionId": 1})); reads != 0 || strings.Contains(first.raw, "CodeContent") {
		t.Fatalf("%d reads; version 1: %s", reads, first.raw)
	}
	trusted = false
	start("The execution role is gone. This simulator has no")

	before := f.dump()
	restore := map[string]any{"ApplicationRestoreType": "RESTORE_FROM_CUSTOM_SNAPSHOT"}
	expect(t, f.call("StartApplication", app(map[string]any{"RunConfiguration": map[string]any{"ApplicationRestoreConfiguration": restore}})), 400, "InvalidArgumentException")
	expect(t, f.call("StopApplication", app(nil)), 400, "ResourceInUseException")
	expect(t, f.call("RollbackApplication", app(map[string]any{"CurrentApplicationVersionId": 3})), 400, "ConcurrentModificationException")
	expect(t, f.call("ListApplicationSnapshots", map[string]any{"ApplicationName": "ghost"}), 400, "InvalidArgumentException")
	f.policy.deny["kinesisanalytics:StartApplication"] = true
	expect(t, f.call("StartApplication", app(nil)), 403, "AccessDeniedException")
	if f.dump() != before {
		t.Fatal("a refused operation changed state")
	}

	// The list is newest first, its tokens belong to its filter, and it goes
	// with the application.
	list := func(extra map[string]any) reply { return f.call("ListApplicationOperations", app(extra)) }
	first := list(map[string]any{"Limit": 2, "OperationStatus": "FAILED"})
	token := first.body["NextToken"]
	second := list(map[string]any{"Limit": 2, "OperationStatus": "FAILED", "NextToken": token})
	if a, b := first.body["ApplicationOperationInfoList"].([]any), second.body["ApplicationOperationInfoList"].([]any); len(a) != 2 || len(b) != 1 || second.body["NextToken"] != nil {
		t.Fatalf("pages %s %s", first.raw, second.raw)
	}
	expect(t, list(map[string]any{"OperationStatus": "SUCCESSFUL", "NextToken": token}), 400, "InvalidArgumentException")
	if none := list(map[string]any{"OperationStatus": "SUCCESSFUL"}); none.raw != `{"ApplicationOperationInfoList":[]}` {
		t.Fatalf("no operation succeeded: %s", none.raw)
	}
	stamp, _ := f.detail(f.call("DescribeApplication", app(nil)))["CreateTimestamp"].(json.Number).Float64()
	expect(t, f.call("DeleteApplication", app(map[string]any{"CreateTimestamp": stamp})), 200, "")
	if left := f.count("aws_flink_failed_starts"); left != 0 {
		t.Fatalf("%d starts outlive their application", left)
	}
}
