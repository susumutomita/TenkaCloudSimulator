package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func importHarness(t *testing.T) *harness {
	h := newHarness(t, migrationHub, discoveryImport)
	h.engine.cfg.DiscoveryImportObject = core.ReadObjectSnapshot
	h.engine.cfg.AuthorizeSnapshot = func(_ context.Context, principal string) (func(string, string) string, error) {
		h.policy.mu.Lock()
		defer h.policy.mu.Unlock()
		if h.policy.err != nil {
			return nil, h.policy.err
		}
		deny := maps.Clone(h.policy.deny)
		return func(action, resource string) string {
			h.policy.mu.Lock()
			defer h.policy.mu.Unlock()
			h.policy.calls = append(h.policy.calls, principal+" "+action+" "+resource)
			if deny[action] || deny[action+" "+resource] {
				return "explicit-deny"
			}
			return "allowed"
		}, nil
	}
	if _, err := h.db.Exec("INSERT INTO buckets(name,region,created) VALUES('inventory','us-east-1',?)", h.now.String()); err != nil {
		t.Fatal(err)
	}
	return h
}
func importCSV(t *testing.T, h *harness, body, token string) reply {
	t.Helper()
	if _, err := h.db.Exec(`INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES('inventory','servers.csv','text/csv','etag','now',?) ON CONFLICT(bucket,key) DO UPDATE SET data=excluded.data`, []byte(body)); err != nil {
		t.Fatal(err)
	}
	return h.json1("discovery", "StartImportTask", map[string]any{"name": "inventory", "clientRequestToken": token, "importUrl": "s3://inventory/servers.csv"})
}
func inventoryIDs(t *testing.T, h *harness, kind string) map[string]string {
	t.Helper()
	in := map[string]any{"configurationType": kind}
	out := map[string]string{}
	for {
		response := h.json1("discovery", "ListConfigurations", in)
		expect(t, response, 200, "")
		for _, v := range response.body["configurations"].([]any) {
			doc := v.(map[string]any)
			if kind == "SERVER" {
				out[doc["server.hostName"].(string)] = doc["server.configurationId"].(string)
			} else {
				out[doc["application.name"].(string)] = doc["application.configurationId"].(string)
			}
		}
		token, ok := response.body["nextToken"].(string)
		if !ok {
			break
		}
		if in["nextToken"] == token {
			t.Fatal("pagination failed to advance")
		}
		in["nextToken"] = token
	}
	return out
}
func TestMigrationInventoryOwnershipAndReports(t *testing.T) {
	h := importHarness(t)
	csv := "ExternalId,HostName,Applications\nasset1,web.example,\"Website,Payments\"\nasset2,db.example,Payments\n"
	started := importCSV(t, h, csv, "receipt-one")
	expect(t, started, 200, "")
	receipt := started.body["task"].(map[string]any)
	if _, ok := receipt["importRequestTime"].(json.Number); !ok {
		t.Fatalf("JSON 1.1 import timestamp is not numeric: %#v", receipt)
	}
	if receipt["status"] != "IMPORT_COMPLETE" || receipt["serverImportSuccess"].(json.Number) != "2" || receipt["applicationImportSuccess"].(json.Number) != "2" {
		t.Fatal(receipt)
	}
	replayed := importCSV(t, h, "broken", "receipt-one")
	expect(t, replayed, 200, "")
	if replayed.body["task"].(map[string]any)["importTaskId"] != receipt["importTaskId"] {
		t.Fatal("Idempotent import changed ID")
	}
	servers := inventoryIDs(t, h, "SERVER")
	apps := inventoryIDs(t, h, "APPLICATION")
	sid, aid := servers["web.example"], apps["Payments"]
	if !strings.HasPrefix(sid, "d-server-") || !strings.HasPrefix(aid, "d-application-") {
		t.Fatal(servers, apps)
	}
	describe := h.json1("discovery", "DescribeConfigurations", map[string]any{"configurationIds": []string{sid}})
	expect(t, describe, 200, "")
	if !strings.Contains(describe.body["configurations"].([]any)[0].(map[string]any)["server.applications"].(string), aid) {
		t.Fatal(describe.body)
	}
	filter := map[string]any{"name": "server.application.configurationId", "condition": "EQUALS", "values": []string{apps["Website"]}}
	only := h.json1("discovery", "ListConfigurations", map[string]any{"configurationType": "SERVER", "filters": []any{filter}})
	expect(t, only, 200, "")
	if rows := only.body["configurations"].([]any); len(rows) != 1 || rows[0].(map[string]any)["server.configurationId"] != sid {
		t.Fatal(only.body)
	}
	component := map[string]any{"ProgressUpdateStream": "agent", "MigrationTaskName": "step"}
	call := func(op string, extra map[string]any) reply {
		in := map[string]any{}
		for k, v := range component {
			in[k] = v
		}
		for k, v := range extra {
			in[k] = v
		}
		return h.json1("mgh", op, in)
	}
	expect(t, h.json1("mgh", "CreateProgressUpdateStream", map[string]any{"ProgressUpdateStreamName": "agent"}), 200, "")
	expect(t, call("ImportMigrationTask", nil), 200, "")
	assoc := map[string]any{"DiscoveredResource": map[string]any{"ConfigurationId": sid, "Description": "web host"}}
	expect(t, call("AssociateDiscoveredResource", assoc), 200, "")
	expect(t, call("AssociateDiscoveredResource", map[string]any{"DiscoveredResource": map[string]any{"ConfigurationId": aid}}), 400, "ResourceNotFoundException")
	expect(t, h.json1("mgh", "NotifyApplicationState", map[string]any{"ApplicationId": sid, "Status": "IN_PROGRESS"}), 400, "ResourceNotFoundException")
	notify := func(at int, pct int) reply {
		return call("NotifyMigrationTaskState", map[string]any{"Task": map[string]any{"Status": "IN_PROGRESS", "ProgressPercent": pct}, "NextUpdateSeconds": 10, "UpdateDateTime": at})
	}
	expect(t, notify(100, 10), 200, "")
	expect(t, notify(101, 25), 200, "")
	expect(t, notify(101, 25), 200, "")
	expect(t, notify(101, 26), 400, "InvalidInputException")
	expect(t, notify(99, 1), 400, "InvalidInputException")
	history := call("ListMigrationTaskUpdates", map[string]any{"MaxResults": 1})
	expect(t, history, 200, "")
	cursor := history.body["NextToken"]
	if history.body["MigrationTaskUpdateList"].([]any)[0].(map[string]any)["MigrationTaskState"].(map[string]any)["ProgressPercent"].(json.Number) != "25" {
		t.Fatal(history.body)
	}
	expect(t, call("ListMigrationTaskUpdates", map[string]any{"MaxResults": 1, "NextToken": cursor}), 200, "")
	expect(t, call("ListMigrationTaskUpdates", map[string]any{"MaxResults": 2, "NextToken": cursor}), 400, "InvalidInputException")
	for _, key := range []string{sid, "web.example"} {
		found := h.json1("mgh", "ListMigrationTasks", map[string]any{"ResourceName": key})
		expect(t, found, 200, "")
		rows := found.body["MigrationTaskSummaryList"].([]any)
		if len(rows) != 1 || rows[0].(map[string]any)["ProgressPercent"].(json.Number) != "25" {
			t.Fatal(found.body)
		}
	}
	initial := h.json1("mgh", "DescribeApplicationState", map[string]any{"ApplicationId": aid})
	expect(t, initial, 200, "")
	if initial.body["ApplicationStatus"] != "NOT_STARTED" || initial.body["LastUpdatedTime"] != nil {
		t.Fatal(initial.body)
	}
	expect(t, h.json1("mgh", "NotifyApplicationState", map[string]any{"ApplicationId": aid, "Status": "IN_PROGRESS", "UpdateDateTime": 100}), 200, "")
	expect(t, h.json1("mgh", "NotifyApplicationState", map[string]any{"ApplicationId": aid, "Status": "COMPLETED", "UpdateDateTime": 99}), 400, "InvalidInputException")
	expect(t, call("DisassociateDiscoveredResource", map[string]any{"ConfigurationId": sid}), 200, "")
	expect(t, call("AssociateDiscoveredResource", assoc), 200, "")
	arn := "arn:aws:mgh:us-east-1:000000000000:progressUpdateStream/agent/migrationTask/step"
	if !slices.Contains(h.policy.calls, core.Administrator+" mgh:AssociateDiscoveredResource "+arn) || !slices.Contains(h.policy.calls, core.Administrator+" mgh:NotifyApplicationState *") {
		t.Fatal(h.policy.calls)
	}
	h.now = h.now.Add(24 * time.Hour)
	expect(t, call("ListMigrationTaskUpdates", map[string]any{"MaxResults": 1, "NextToken": cursor}), 400, "InvalidInputException")
	expect(t, h.json1("discovery", "BatchDeleteImportData", map[string]any{"importTaskIds": []any{receipt["importTaskId"]}, "deleteHistory": true}), 200, "")
	expect(t, h.json1("mgh", "DescribeApplicationState", map[string]any{"ApplicationId": aid}), 400, "ResourceNotFoundException")
	if rows := call("ListDiscoveredResources", nil).body["DiscoveredResourceList"].([]any); len(rows) != 0 {
		t.Fatal(rows)
	}
	if rows := call("ListMigrationTaskUpdates", nil).body["MigrationTaskUpdateList"].([]any); len(rows) != 2 {
		t.Fatal(rows)
	}
	expect(t, h.json1("mgh", "DeleteProgressUpdateStream", map[string]any{"ProgressUpdateStreamName": "agent"}), 200, "")
	for _, table := range []string{"aws_ads_imports", "aws_ads_configurations", "aws_ads_members", "aws_mgh_application_states", "aws_mgh_associations", "aws_mgh_updates"} {
		var count int
		if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s count=%d err=%v", table, count, err)
		}
	}
}

func TestMigrationImportAndNotificationFailureFrames(t *testing.T) {
	h := importHarness(t)
	data := "HostName,ExternalId,Applications\nhost,source,app\n"
	var count int
	check := func() {
		t.Helper()
		if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_ads_imports)+(SELECT count(*) FROM aws_ads_configurations)+(SELECT count(*) FROM aws_ads_members)").Scan(&count); err != nil || count != 0 {
			t.Fatalf("partial import count=%d err=%v", count, err)
		}
	}
	h.policy.deny["s3:GetObject arn:aws:s3:::inventory/servers.csv"] = true
	r := importCSV(t, h, data, "denied")
	if r.status < 400 {
		t.Fatal(r.body)
	}
	check()
	delete(h.policy.deny, "s3:GetObject arn:aws:s3:::inventory/servers.csv")
	for _, bad := range []string{"garbage", data + "second,source,app\n", data + "other,y,\"a,a\"\n", strings.Repeat("X", 65537)} {
		r = importCSV(t, h, bad, "malformed")
		if r.status < 400 {
			t.Fatal(r.body)
		}
		check()
	}
	if _, err := h.db.Exec("CREATE TRIGGER ignore_members BEFORE INSERT ON aws_ads_members BEGIN SELECT RAISE(IGNORE); END;"); err != nil {
		t.Fatal(err)
	}
	r = importCSV(t, h, data, "fault")
	if r.status < 500 {
		t.Fatal(r.body)
	}
	check()
	if _, err := h.db.Exec("DROP TRIGGER ignore_members"); err != nil {
		t.Fatal(err)
	}
	expect(t, importCSV(t, h, data, "fault"), 200, "")
	h.engine.cfg.DiscoveryImportObject = func(ctx context.Context, tx *sql.Tx, region, bucket, key string, limit int) ([]byte, error) {
		return nil, context.Canceled
	}
	r = importCSV(t, h, data, "cancelled")
	if r.status < 400 {
		t.Fatal(r.body)
	}
	var receipts int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_ads_imports").Scan(&receipts); err != nil || receipts != 1 {
		t.Fatal(receipts, err)
	}
	expect(t, h.json1("mgh", "CreateProgressUpdateStream", map[string]any{"ProgressUpdateStreamName": "tool"}), 200, "")
	base := map[string]any{"ProgressUpdateStream": "tool", "MigrationTaskName": "work"}
	expect(t, h.json1("mgh", "ImportMigrationTask", base), 200, "")
	if _, err := h.db.Exec("CREATE TRIGGER ignore_update BEFORE INSERT ON aws_mgh_updates BEGIN SELECT RAISE(IGNORE); END;"); err != nil {
		t.Fatal(err)
	}
	r = h.json1("mgh", "NotifyMigrationTaskState", map[string]any{"ProgressUpdateStream": "tool", "MigrationTaskName": "work", "Task": map[string]any{"Status": "COMPLETED"}, "UpdateDateTime": 100, "NextUpdateSeconds": 5})
	if r.status < 500 {
		t.Fatal(r.body)
	}
	got := h.json1("mgh", "DescribeMigrationTask", base)
	expect(t, got, 200, "")
	if got.body["MigrationTask"].(map[string]any)["Task"] != nil {
		t.Fatal(got.body)
	}
}
