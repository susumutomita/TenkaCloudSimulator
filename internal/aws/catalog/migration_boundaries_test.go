package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestMigrationInventoryAdmissionAndQueries(t *testing.T) {
	h := importHarness(t)
	seed := func(n int) string {
		return fmt.Sprintf("ExternalId,HostName,Applications\nasset-%d,server-%d,app-%d\n", n, n, n)
	}
	ids := []string{}
	for i := range 2 {
		res := importCSV(t, h, seed(i), fmt.Sprintf("request-%d", i))
		expect(t, res, 200, "")
		ids = append(ids, res.body["task"].(map[string]any)["importTaskId"].(string))
	}
	dis := func(op string, in map[string]any) reply { return h.json1("discovery", op, in) }
	mgh := func(op string, in map[string]any) reply { return h.json1("mgh", op, in) }
	denied := func(r reply) {
		t.Helper()
		if r.status < 400 {
			t.Fatalf("wanted refusal, got %+v", r.body)
		}
	}
	list := func(kind string, extra map[string]any) reply {
		in := map[string]any{"configurationType": kind}
		for k, v := range extra {
			in[k] = v
		}
		return dis("ListConfigurations", in)
	}
	filter := func(key string, value string) []any {
		return []any{map[string]any{"name": key, "values": []string{value}, "condition": "EQUALS"}}
	}
	for _, bad := range []string{"https://example.com/servers.csv", "s3://user@inventory/servers.csv", "s3://inventory/a.csv?x=y", "s3://inventory/a.txt", "s3://inventory/a.csv#read"} {
		denied(dis("StartImportTask", map[string]any{"name": "x", "importUrl": bad}))
	}
	for _, bad := range [][]byte{{0xff}, []byte("ExternalId,HostName,wrong\nx,y,z\n"), []byte("ExternalId,HostName,Applications\ns,h,\"broken"), []byte("ExternalId,HostName,Applications\n")} {
		if _, err := parseDiscoveryCSV(bad); err == nil {
			t.Fatal("accepted malformed CSV", bad)
		}
	}
	denied(dis("StartImportTask", map[string]any{"name": "changed", "importUrl": "s3://inventory/servers.csv", "clientRequestToken": "request-0"}))
	denied(importCSV(t, h, seed(0), "overlap"))
	expect(t, importCSV(t, h, "ExternalId,HostName,Applications\nthird,third,\n", "fresh-no-app"), 200, "")
	server, app := inventoryIDs(t, h, "SERVER")["server-0"], inventoryIDs(t, h, "APPLICATION")["app-0"]
	for _, spec := range []struct{ kind, key, val string }{{"SERVER", "server.application.name", "app-0"}, {"SERVER", "server.hostName", "server-0"}, {"SERVER", "server.configurationId", server}, {"APPLICATION", "application.name", "app-0"}, {"APPLICATION", "application.configurationId", app}} {
		r := list(spec.kind, map[string]any{"filters": filter(spec.key, spec.val)})
		expect(t, r, 200, "")
		if len(r.body["configurations"].([]any)) != 1 {
			t.Fatal(spec, r.body)
		}
	}
	for _, in := range []map[string]any{{"filters": append(filter("server.hostName", "a"), filter("server.hostName", "b")...)}, {"filters": filter("server.unsupported", "a")}, {"filters": []any{map[string]any{"name": "server.hostName", "values": []string{"s"}, "condition": "CONTAINS"}}}, {"orderBy": []any{map[string]any{"fieldName": "server.hostName", "sortOrder": "ASC"}}}, {"maxResults": 101}} {
		denied(list("SERVER", in))
	}
	denied(list("PROCESS", nil))
	denied(dis("DescribeConfigurations", map[string]any{"configurationIds": []string{server, app}}))
	denied(dis("DescribeConfigurations", map[string]any{"configurationIds": []string{"missing"}}))
	page := list("SERVER", map[string]any{"maxResults": 1})
	expect(t, page, 200, "")
	cursor := page.body["nextToken"]
	denied(list("APPLICATION", map[string]any{"maxResults": 1, "nextToken": cursor}))
	denied(list("SERVER", map[string]any{"nextToken": "garbage"}))
	for _, in := range []map[string]any{{}, {"filters": []any{map[string]any{"name": "NAME", "values": []string{"inventory"}}}}, {"filters": []any{map[string]any{"name": "IMPORT_TASK_ID", "values": []string{ids[0]}}}}, {"filters": []any{map[string]any{"name": "STATUS", "values": []string{"IMPORT_COMPLETE"}}}}} {
		expect(t, dis("DescribeImportTasks", in), 200, "")
	}
	denied(dis("DescribeImportTasks", map[string]any{"filters": []any{map[string]any{}, map[string]any{}}}))
	denied(dis("DescribeImportTasks", map[string]any{"filters": []any{map[string]any{}}}))
	apps := mgh("ListApplicationStates", map[string]any{"ApplicationIds": []string{app}})
	expect(t, apps, 200, "")
	if len(apps.body["ApplicationStateList"].([]any)) != 1 {
		t.Fatal(apps.body)
	}
	denied(mgh("ListApplicationStates", map[string]any{"ApplicationIds": []string{app, app}}))
	expect(t, mgh("NotifyApplicationState", map[string]any{"ApplicationId": app, "Status": "COMPLETED"}), 200, "")
	state := mgh("DescribeApplicationState", map[string]any{"ApplicationId": app})
	expect(t, state, 200, "")
	if _, numeric := state.body["LastUpdatedTime"].(json.Number); !numeric {
		t.Fatal(state.body)
	}
	fresh := mgh("ListApplicationStates", map[string]any{"ApplicationIds": []string{app}})
	expect(t, fresh, 200, "")
	if fresh.body["ApplicationStateList"].([]any)[0].(map[string]any)["LastUpdatedTime"] == nil {
		t.Fatal(fresh.body)
	}
	for op, in := range map[string]map[string]any{"CreateProgressUpdateStream": {"ProgressUpdateStreamName": "never"}, "ImportMigrationTask": {"ProgressUpdateStream": "never", "MigrationTaskName": "task"}, "NotifyApplicationState": {"ApplicationId": app, "Status": "IN_PROGRESS"}} {
		in["DryRun"] = true
		expect(t, mgh(op, in), 400, "DryRunOperation")
		h.policy.deny["mgh:"+op] = true
		expect(t, mgh(op, in), 400, "UnauthorizedOperation")
		delete(h.policy.deny, "mgh:"+op)
	}
	h.policy.deny["discovery:DescribeImportTasks"] = true
	expect(t, dis("DescribeImportTasks", map[string]any{}), 400, "AuthorizationErrorException")
	h.policy.deny["mgh:ListMigrationTasks"] = true
	expect(t, mgh("ListMigrationTasks", map[string]any{}), 400, "AccessDeniedException")
	h.policy.err = errors.New("policy temporarily offline")
	if res := mgh("CreateProgressUpdateStream", map[string]any{"ProgressUpdateStreamName": "dry", "DryRun": true}); res.status < 500 {
		t.Fatal(res.body)
	}
	h.policy.err = nil
	denied(dis("BatchDeleteImportData", map[string]any{"importTaskIds": []string{ids[0], ids[0]}}))
	res := dis("BatchDeleteImportData", map[string]any{"importTaskIds": []string{"import-task-" + strings.Repeat("a", 32)}})
	expect(t, res, 200, "")
	if res.body["errors"].([]any)[0].(map[string]any)["errorCode"] != "NOT_FOUND" {
		t.Fatal(res.body)
	}
	expect(t, dis("BatchDeleteImportData", map[string]any{"importTaskIds": []string{ids[0]}}), 200, "")
	delete(h.policy.deny, "discovery:DescribeImportTasks")
	old := dis("DescribeImportTasks", map[string]any{"filters": []any{map[string]any{"name": "IMPORT_TASK_ID", "values": []string{ids[0]}}}})
	expect(t, old, 200, "")
	if old.body["tasks"].([]any)[0].(map[string]any)["status"] != "DELETE_COMPLETE" {
		t.Fatal(old.body)
	}
	expect(t, dis("BatchDeleteImportData", map[string]any{"importTaskIds": []string{ids[0]}, "deleteHistory": true}), 200, "")
}

func TestMigrationCapacitySnapshotAndFailedCleanup(t *testing.T) {
	h := importHarness(t)
	const csv = "ExternalId,HostName,Applications\na,x,ledger\n"
	res := importCSV(t, h, csv, "base")
	expect(t, res, 200, "")
	receipt := res.body["task"].(map[string]any)["importTaskId"].(string)
	if _, err := h.db.Exec("CREATE TRIGGER keep_server BEFORE DELETE ON aws_ads_configurations WHEN OLD.kind='SERVER' BEGIN SELECT RAISE(IGNORE); END;"); err != nil {
		t.Fatal(err)
	}
	res = h.json1("discovery", "BatchDeleteImportData", map[string]any{"importTaskIds": []string{receipt}})
	if res.status < 500 {
		t.Fatal(res.body)
	}
	if len(inventoryIDs(t, h, "SERVER")) != 1 || len(inventoryIDs(t, h, "APPLICATION")) != 1 {
		t.Fatal("partial import deletion")
	}
	if _, err := h.db.Exec("DROP TRIGGER keep_server"); err != nil {
		t.Fatal(err)
	}
	// Force the commit itself to fail after the rows were written.
	if _, err := h.db.Exec(`CREATE TABLE import_fault_parent(id INTEGER PRIMARY KEY); CREATE TABLE import_fault_child(id INTEGER REFERENCES import_fault_parent(id) DEFERRABLE INITIALLY DEFERRED);
	CREATE TRIGGER fail_import_commit AFTER DELETE ON aws_ads_members BEGIN INSERT INTO import_fault_child VALUES(99); END;`); err != nil {
		t.Fatal(err)
	}
	res = h.json1("discovery", "BatchDeleteImportData", map[string]any{"importTaskIds": []string{receipt}, "deleteHistory": true})
	if res.status < 500 {
		t.Fatal(res.body)
	}
	if len(inventoryIDs(t, h, "SERVER")) != 1 || len(inventoryIDs(t, h, "APPLICATION")) != 1 {
		t.Fatal("deferred commit lost inventory")
	}
	if _, err := h.db.Exec("DROP TRIGGER fail_import_commit"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`WITH RECURSIVE i(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM i WHERE n<31)
	INSERT INTO aws_ads_imports(id,region,name,uri,fingerprint,created,servers,apps)
	SELECT printf('import-task-%032x',n),'us-east-1','full','original','original','2026-01-01T00:00:00Z',0,0 FROM i`); err != nil {
		t.Fatal(err)
	}
	res = importCSV(t, h, "ExternalId,HostName,Applications\nextra,new,added\n", "overflow")
	if res.status < 400 {
		t.Fatal(res.body)
	}
	if len(inventoryIDs(t, h, "SERVER")) != 1 {
		t.Fatal("over quota import wrote records")
	}
	h.engine.cfg.DiscoveryImportObject = nil
	res = importCSV(t, h, csv, "missing-binding")
	if res.status < 400 {
		t.Fatal(res.body)
	}
	q := &request{e: h.engine, region: "us-west-2", principal: core.Administrator, ctx: context.Background(), w: httptest.NewRecorder()}
	for _, spec := range []struct{ model, op string }{{"mgh", "ListApplicationStates"}, {"discovery", "DescribeImportTasks"}} {
		q.b = h.binding(spec.model)
		q.op = q.b.ops[spec.op]
		q.input = map[string]any{}
		if _, err := q.execute(); err == nil {
			t.Fatal("foreign home Region")
		}
	}
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.ReadObjectSnapshot(q.ctx, tx, "us-west-2", "inventory", "servers.csv", 65536); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if _, err := core.ReadObjectSnapshot(q.ctx, tx, "us-east-1", "inventory", "servers.csv", 1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := core.ReadObjectSnapshot(q.ctx, tx, "us-east-1", "inventory", "servers.csv", 65536); !errors.Is(err, sql.ErrTxDone) {
		t.Fatal(err)
	}
}

func TestMigrationAssociationAndHistoryLimits(t *testing.T) {
	h := importHarness(t)
	var source strings.Builder
	source.WriteString("ExternalId,HostName,Applications\n")
	for i := range 100 {
		fmt.Fprintf(&source, "external-%03d,host-%03d,workers\n", i, i)
	}
	if records, err := parseDiscoveryCSV([]byte(source.String())); err != nil || len(records) != 100 {
		t.Fatal(len(records), err)
	}
	if _, err := parseDiscoveryCSV([]byte(source.String() + "over,extra,workers\n")); err == nil {
		t.Fatal("accepted a 101st server in one CSV")
	}
	expect(t, importCSV(t, h, source.String(), "hosts"), 200, "")
	expect(t, importCSV(t, h, "ExternalId,HostName,Applications\nover,extra,\n", "extra"), 200, "")
	servers := inventoryIDs(t, h, "SERVER")
	expect(t, h.json1("mgh", "CreateProgressUpdateStream", map[string]any{"ProgressUpdateStreamName": "cap"}), 200, "")
	base := map[string]any{"MigrationTaskName": "task", "ProgressUpdateStream": "cap"}
	expect(t, h.json1("mgh", "ImportMigrationTask", base), 200, "")
	call := func(op string, extra map[string]any) reply {
		in := map[string]any{"MigrationTaskName": "task", "ProgressUpdateStream": "cap"}
		for k, v := range extra {
			in[k] = v
		}
		return h.json1("mgh", op, in)
	}
	link := func(id, description string) reply {
		return call("AssociateDiscoveredResource", map[string]any{"DiscoveredResource": map[string]any{"ConfigurationId": id, "Description": description}})
	}
	for i := range 100 {
		r := link(servers[fmt.Sprintf("host-%03d", i)], "documented")
		expect(t, r, 200, "")
	}
	r := link(servers["extra"], "over")
	if r.status < 400 {
		t.Fatal(r.body)
	}
	expect(t, link(servers["host-000"], "documented"), 200, "")
	if r := link(servers["host-000"], "changed"); r.status < 400 {
		t.Fatal(r.body)
	}
	r = call("ListDiscoveredResources", map[string]any{"MaxResults": 10})
	expect(t, r, 200, "")
	if len(r.body["DiscoveredResourceList"].([]any)) != 10 || r.body["NextToken"] == nil {
		t.Fatal(r.body)
	}
	if r := call("DisassociateDiscoveredResource", map[string]any{"ConfigurationId": servers["extra"]}); r.status < 400 {
		t.Fatal(r.body)
	}
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_mgh_associations").Scan(&n); err != nil || n != 100 {
		t.Fatal(n, err)
	}
	arn := "arn:aws:mgh:us-east-1:000000000000:progressUpdateStream/cap/migrationTask/task"
	_, err := h.db.Exec(`WITH RECURSIVE i(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM i WHERE n<999)
	INSERT INTO aws_mgh_updates(task,updated,state) SELECT ?,strftime('%Y-%m-%dT%H:%M:%SZ',n,'unixepoch'),'{"Status":"IN_PROGRESS"}' FROM i`, arn)
	if err != nil {
		t.Fatal(err)
	}
	notify := func(stamp int, status string) reply {
		return call("NotifyMigrationTaskState", map[string]any{"Task": map[string]any{"Status": status}, "NextUpdateSeconds": 1, "UpdateDateTime": stamp})
	}
	expect(t, notify(1000, "IN_PROGRESS"), 200, "")
	if r := notify(1001, "COMPLETED"); r.status < 400 {
		t.Fatal(r.body)
	}
	got := call("DescribeMigrationTask", nil)
	expect(t, got, 200, "")
	if got.body["MigrationTask"].(map[string]any)["Task"].(map[string]any)["Status"] != "IN_PROGRESS" {
		t.Fatal(got.body)
	}
	if err := h.db.QueryRow("SELECT count(*) FROM aws_mgh_updates").Scan(&n); err != nil || n != 1000 {
		t.Fatal(n, err)
	}
	// Existing pre-history state cannot produce a fabricated historical row.
	if _, err := h.db.Exec("DELETE FROM aws_mgh_updates WHERE task=?", arn); err != nil {
		t.Fatal(err)
	}
	expect(t, notify(1000, "IN_PROGRESS"), 200, "")
	updates := call("ListMigrationTaskUpdates", nil)
	expect(t, updates, 200, "")
	if len(updates.body["MigrationTaskUpdateList"].([]any)) != 0 {
		t.Fatal(updates.body)
	}
}

func TestMigrationFailedReadsAndDryRunDoNotPublish(t *testing.T) {
	h := importHarness(t)
	r := importCSV(t, h, "ExternalId,HostName,Applications\na,published.example,app\n", "once")
	expect(t, r, 200, "")
	id := inventoryIDs(t, h, "APPLICATION")["app"]
	application := func(op string, extra map[string]any) reply {
		body := map[string]any{"ApplicationId": id}
		for k, v := range extra {
			body[k] = v
		}
		return h.json1("mgh", op, body)
	}
	expect(t, application("NotifyApplicationState", map[string]any{"Status": "COMPLETED", "DryRun": true}), 400, "DryRunOperation")
	state := application("DescribeApplicationState", nil)
	expect(t, state, 200, "")
	if state.body["ApplicationStatus"] != "NOT_STARTED" {
		t.Fatal(state.body)
	}
	errFrame := func(r reply) {
		t.Helper()
		if r.status < 500 || r.body["NextToken"] != nil || r.body["tasks"] != nil || r.body["configurations"] != nil {
			t.Fatal(r.status, r.body)
		}
	}
	if _, err := h.db.Exec("CREATE TRIGGER lost_report BEFORE INSERT ON aws_mgh_application_states BEGIN SELECT RAISE(IGNORE); END"); err != nil {
		t.Fatal(err)
	}
	errFrame(application("NotifyApplicationState", map[string]any{"Status": "COMPLETED"}))
	state = application("DescribeApplicationState", nil)
	expect(t, state, 200, "")
	if state.body["ApplicationStatus"] != "NOT_STARTED" {
		t.Fatal(state.body)
	}
	if _, err := h.db.Exec("DROP TABLE aws_mgh_cursor_key"); err != nil {
		t.Fatal(err)
	}
	errFrame(h.json1("mgh", "ListApplicationStates", map[string]any{}))
	errFrame(h.json1("discovery", "DescribeImportTasks", map[string]any{}))
	if _, err := h.db.Exec("DROP TABLE aws_ads_members"); err != nil {
		t.Fatal(err)
	}
	errFrame(h.json1("discovery", "ListConfigurations", map[string]any{"configurationType": "SERVER"}))
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	q := &request{ctx: context.Background(), region: "us-east-1"}
	if err := migrationQuota(q, tx, "SELECT count(*) FROM aws_ads_imports", nil, 32); !errors.Is(err, sql.ErrTxDone) {
		t.Fatal(err)
	}
	if _, err := insertDiscoveryConfig(q, tx, "x", "APPLICATION", "x", ""); !errors.Is(err, sql.ErrTxDone) {
		t.Fatal(err)
	}
}

func TestDiscoveryImportUsesOnePolicySnapshot(t *testing.T) {
	h := importHarness(t)
	input := "ExternalId,HostName,Applications\na,host,app\n"
	snapshots := 0
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		snapshots++
		// These are two different policy revisions. Neither permits both actions.
		current := snapshots
		return func(action, resource string) string {
			if current == 1 && action == "discovery:StartImportTask" && resource == "*" || current == 2 && action == "s3:GetObject" && resource == "arn:aws:s3:::inventory/servers.csv" {
				return "allowed"
			}
			return "explicit-deny"
		}, nil
	}
	expect(t, importCSV(t, h, input, "uncombined"), 400, "AuthorizationErrorException")
	if snapshots != 1 {
		t.Fatalf("read %d policies for one import", snapshots)
	}
	expect(t, importCSV(t, h, input, "uncombined"), 400, "AuthorizationErrorException")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_ads_imports").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	h.engine.cfg.AuthorizeSnapshot = nil
	if r := importCSV(t, h, input, "missing-snapshot"); r.status < 500 {
		t.Fatal(r.body)
	}
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) { return nil, nil }
	if r := importCSV(t, h, input, "empty-snapshot"); r.status < 500 {
		t.Fatal(r.body)
	}
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) { return nil, context.Canceled }
	if r := importCSV(t, h, input, "cancelled-snapshot"); r.status < 500 {
		t.Fatal(r.body)
	}
}
