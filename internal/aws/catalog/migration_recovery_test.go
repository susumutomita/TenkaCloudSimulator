package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"testing"

	"github.com/ncruces/go-sqlite3"
	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
)

// Build the dependency graph through its real import, stream, task and reporting
// APIs so failures below can be checked against committed, independently owned rows.
type migrationRecovery struct {
	*harness
	receipt, server, application string
}

func newMigrationRecovery(t *testing.T) migrationRecovery {
	t.Helper()
	h := importHarness(t)
	out := importCSV(t, h, "ExternalId,HostName,Applications\nbase,origin.example,base-app\n", "existing")
	expect(t, out, 200, "")
	a := migrationRecovery{h, out.body["task"].(map[string]any)["importTaskId"].(string), inventoryIDs(t, h, "SERVER")["origin.example"], inventoryIDs(t, h, "APPLICATION")["base-app"]}
	expect(t, h.json1("mgh", "CreateProgressUpdateStream", map[string]any{"ProgressUpdateStreamName": "progress"}), 200, "")
	expect(t, a.task("ImportMigrationTask", nil), 200, "")
	expect(t, a.task("AssociateDiscoveredResource", map[string]any{"DiscoveredResource": map[string]any{"ConfigurationId": a.server, "Description": "original server"}}), 200, "")
	expect(t, a.report(100, 25), 200, "")
	expect(t, a.applicationReport("IN_PROGRESS", 100), 200, "")
	return a
}

func (a migrationRecovery) task(op string, fields map[string]any) reply {
	in := map[string]any{"MigrationTaskName": "job", "ProgressUpdateStream": "progress"}
	maps.Copy(in, fields)
	return a.json1("mgh", op, in)
}
func (a migrationRecovery) report(stamp, percent int64) reply {
	return a.task("NotifyMigrationTaskState", map[string]any{"Task": map[string]any{"Status": "IN_PROGRESS", "ProgressPercent": percent}, "UpdateDateTime": stamp, "NextUpdateSeconds": 10})
}
func (a migrationRecovery) applicationReport(state string, stamp int64) reply {
	return a.json1("mgh", "NotifyApplicationState", map[string]any{"ApplicationId": a.application, "Status": state, "UpdateDateTime": stamp})
}

func migrationNoPublication(t *testing.T, r reply, fields ...string) {
	t.Helper()
	if r.status < 500 || r.code() == "" {
		t.Fatalf("expected a modeled server failure, got %d %s", r.status, r.raw)
	}
	for _, field := range append(fields, "NextToken", "nextToken") {
		if _, published := r.body[field]; published {
			t.Fatalf("failure published %s: %s", field, r.raw)
		}
	}
}

func (a migrationRecovery) assertReports(t *testing.T, progress, entries int) {
	t.Helper()
	d := a.task("DescribeMigrationTask", nil)
	expect(t, d, 200, "")
	v := d.body["MigrationTask"].(map[string]any)["Task"].(map[string]any)["ProgressPercent"].(json.Number)
	n, err := v.Int64()
	if err != nil || int(n) != progress {
		t.Fatalf("task progress = %s, want %d", v, progress)
	}
	h := a.task("ListMigrationTaskUpdates", nil)
	expect(t, h, 200, "")
	if len(h.body["MigrationTaskUpdateList"].([]any)) != entries {
		t.Fatalf("history = %v", h.body)
	}
	links := a.task("ListDiscoveredResources", nil)
	expect(t, links, 200, "")
	e := links.body["DiscoveredResourceList"].([]any)
	if len(e) != 1 || e[0].(map[string]any)["ConfigurationId"] != a.server || e[0].(map[string]any)["Description"] != "original server" {
		t.Fatalf("lost original link: %v", e)
	}
	state := a.json1("mgh", "DescribeApplicationState", map[string]any{"ApplicationId": a.application})
	expect(t, state, 200, "")
	if state.body["ApplicationStatus"] != "IN_PROGRESS" || state.body["LastUpdatedTime"] != json.Number("100") {
		t.Fatalf("lost original app: %v", state.body)
	}
}

func TestMigrationRecoveryIncompleteImportOrDeleteRollsBack(t *testing.T) {
	a := newMigrationRecovery(t)
	newCSV := "ExternalId,HostName,Applications\nsecond,new.example,new-app\n"
	retryImport := func() reply { return importCSV(t, a.harness, newCSV, "second") }
	deleteBoth := func(ids ...string) reply {
		return a.json1("discovery", "BatchDeleteImportData", map[string]any{"importTaskIds": ids, "deleteHistory": true})
	}
	for _, setup := range []string{
		"CREATE TRIGGER fail_bounded_import BEFORE INSERT ON aws_ads_imports BEGIN SELECT RAISE(IGNORE); END",
		"CREATE TRIGGER fail_bounded_import BEFORE INSERT ON aws_ads_configurations WHEN NEW.kind='SERVER' BEGIN SELECT RAISE(ABORT,'server unavailable'); END",
	} {
		inject(t, a.db, setup)
		migrationNoPublication(t, retryImport(), "task")
		inject(t, a.db, "DROP TRIGGER fail_bounded_import")
		if ids := inventoryIDs(t, a.harness, "SERVER"); len(ids) != 1 || ids["origin.example"] != a.server {
			t.Fatalf("partial server: %v", ids)
		}
		if ids := inventoryIDs(t, a.harness, "APPLICATION"); len(ids) != 1 || ids["base-app"] != a.application {
			t.Fatalf("partial application: %v", ids)
		}
	}
	fresh := retryImport()
	expect(t, fresh, 200, "")
	second := fresh.body["task"].(map[string]any)["importTaskId"].(string)
	// A failure on the second receipt rolls back the first receipt, its
	// configurations, and the cascaded application state and association.
	for _, setup := range []string{
		"CREATE TRIGGER stop_cleanup BEFORE DELETE ON aws_ads_configurations WHEN OLD.name='new.example' BEGIN SELECT RAISE(ABORT,'busy server'); END",
		"CREATE TRIGGER stop_cleanup BEFORE DELETE ON aws_ads_imports WHEN OLD.token='second' BEGIN SELECT RAISE(IGNORE); END",
	} {
		inject(t, a.db, setup)
		migrationNoPublication(t, deleteBoth(a.receipt, second), "errors")
		inject(t, a.db, "DROP TRIGGER stop_cleanup")
		a.assertReports(t, 25, 1)
		if len(inventoryIDs(t, a.harness, "SERVER")) != 2 {
			t.Fatal("failed cleanup lost servers")
		}
	}
	// Integer affinity also accepts old nonnumeric text. Reject unreadable
	// stored counts without returning a valid first receipt or deleting it.
	if _, err := a.db.Exec("UPDATE aws_ads_imports SET servers='invalid-count' WHERE id=?", second); err != nil {
		t.Fatal(err)
	}
	migrationNoPublication(t, a.json1("discovery", "DescribeImportTasks", map[string]any{}), "tasks")
	migrationNoPublication(t, deleteBoth(a.receipt, second), "errors")
	a.assertReports(t, 25, 1)
	if _, err := a.db.Exec("UPDATE aws_ads_imports SET servers=1 WHERE id=?", second); err != nil {
		t.Fatal(err)
	}
	tooMany := make([]string, 33)
	for i := range tooMany {
		tooMany[i] = second
	}
	over := deleteBoth(tooMany...)
	if over.status != 400 || over.body["errors"] != nil {
		t.Fatalf("33 receipts must reject the whole request: %s", over.raw)
	}
	dup := deleteBoth(second, second)
	if dup.status != 400 || dup.body["errors"] != nil {
		t.Fatalf("duplicate must roll back the first deletion: %s", dup.raw)
	}
	r := deleteBoth(a.receipt, second)
	expect(t, r, 200, "")
	if len(r.body["errors"].([]any)) != 0 || len(inventoryIDs(t, a.harness, "SERVER")) != 0 {
		t.Fatal(r.body)
	}
	out := a.task("ListMigrationTaskUpdates", nil)
	expect(t, out, 200, "")
	if len(out.body["MigrationTaskUpdateList"].([]any)) != 1 {
		t.Fatal("deleting imported servers removed native task history")
	}
}

func TestMigrationRecoveryUnreadableTaskAndApplicationReports(t *testing.T) {
	a := newMigrationRecovery(t)
	expect(t, a.report(101, 50), 200, "")
	var originalDoc string
	if err := a.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE kind='migrationTask' AND name='job'").Scan(&originalDoc); err != nil {
		t.Fatal(err)
	}
	for _, corrupt := range []string{
		"UPDATE aws_catalog_resources SET document='invalid-json' WHERE kind='migrationTask'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.UpdateDateTime','not-a-date') WHERE kind='migrationTask'",
	} {
		inject(t, a.db, corrupt)
		migrationNoPublication(t, a.json1("mgh", "ListMigrationTasks", map[string]any{}), "MigrationTaskSummaryList")
		migrationNoPublication(t, a.report(102, 75), "Task")
		if _, err := a.db.Exec("UPDATE aws_catalog_resources SET document=? WHERE kind='migrationTask'", originalDoc); err != nil {
			t.Fatal(err)
		}
		a.assertReports(t, 50, 2)
	}
	// The response list cannot publish a more recent valid row if an older
	// persisted report has an unreadable timestamp or JSON state.
	for _, column := range []string{"updated", "state"} {
		var previous string
		if err := a.db.QueryRow("SELECT " + column + " FROM aws_mgh_updates WHERE seq=(SELECT min(seq) FROM aws_mgh_updates)").Scan(&previous); err != nil {
			t.Fatal(err)
		}
		inject(t, a.db, "UPDATE aws_mgh_updates SET "+column+"='damaged' WHERE seq=(SELECT min(seq) FROM aws_mgh_updates)")
		migrationNoPublication(t, a.task("ListMigrationTaskUpdates", map[string]any{"MaxResults": 1}), "MigrationTaskUpdateList")
		if _, err := a.db.Exec("UPDATE aws_mgh_updates SET "+column+"=? WHERE seq=(SELECT min(seq) FROM aws_mgh_updates)", previous); err != nil {
			t.Fatal(err)
		}
		a.assertReports(t, 50, 2)
	}
	inject(t, a.db, "CREATE TRIGGER refuse_task_update BEFORE UPDATE ON aws_catalog_resources WHEN OLD.kind='migrationTask' BEGIN SELECT RAISE(IGNORE); END")
	migrationNoPublication(t, a.report(102, 75), "Task")
	inject(t, a.db, "DROP TRIGGER refuse_task_update")
	a.assertReports(t, 50, 2)
	inject(t, a.db, "UPDATE aws_mgh_application_states SET updated='damaged'")
	migrationNoPublication(t, a.applicationReport("COMPLETED", 105), "ApplicationStatus")
	inject(t, a.db, "UPDATE aws_mgh_application_states SET updated='1970-01-01T00:01:40Z'")
	expect(t, a.report(102, 75), 200, "")
	a.assertReports(t, 75, 3)
}

func TestMigrationRecoveryUnavailableInventoryAndOwner(t *testing.T) {
	a := newMigrationRecovery(t)
	source := func() reply {
		return a.json1("discovery", "StartImportTask", map[string]any{"name": "inventory", "clientRequestToken": "existing", "importUrl": "s3://inventory/servers.csv"})
	}
	assoc := func() reply {
		return a.task("AssociateDiscoveredResource", map[string]any{"DiscoveredResource": map[string]any{"ConfigurationId": a.server, "Description": "original server"}})
	}
	cur := func(table string, run func()) {
		t.Helper()
		inject(t, a.db, "ALTER TABLE "+table+" RENAME TO unavailable_migration_table")
		run()
		inject(t, a.db, "ALTER TABLE unavailable_migration_table RENAME TO "+table)
		a.assertReports(t, 25, 1)
	}
	cur("aws_ads_imports", func() {
		migrationNoPublication(t, source(), "task")
		migrationNoPublication(t, a.json1("discovery", "DescribeImportTasks", map[string]any{}), "tasks")
	})
	cur("aws_ads_configurations", func() {
		migrationNoPublication(t, assoc(), "DiscoveredResource")
		migrationNoPublication(t, a.json1("mgh", "ListApplicationStates", map[string]any{}), "ApplicationStateList")
		migrationNoPublication(t, a.json1("mgh", "DescribeApplicationState", map[string]any{"ApplicationId": a.application}), "ApplicationStatus")
		migrationNoPublication(t, a.json1("mgh", "ListMigrationTasks", map[string]any{"ResourceName": a.server}), "MigrationTaskSummaryList")
		migrationNoPublication(t, a.json1("discovery", "BatchDeleteImportData", map[string]any{"importTaskIds": []string{a.receipt}}), "errors")
	})
	cur("aws_mgh_updates", func() { migrationNoPublication(t, a.task("ListMigrationTaskUpdates", nil), "MigrationTaskUpdateList") })
	cur("aws_mgh_associations", func() {
		migrationNoPublication(t, a.task("ListDiscoveredResources", nil), "DiscoveredResourceList")
		migrationNoPublication(t, assoc(), "DiscoveredResource")
		migrationNoPublication(t, a.task("DisassociateDiscoveredResource", map[string]any{"ConfigurationId": a.server}), "ConfigurationId")
	})
	tasks := a.json1("mgh", "ListMigrationTasks", map[string]any{})
	expect(t, tasks, 200, "")
	if len(tasks.body["MigrationTaskSummaryList"].([]any)) != 1 {
		t.Fatal(tasks.body)
	}
	got := source()
	expect(t, got, 200, "")
	if got.body["task"].(map[string]any)["importTaskId"] != a.receipt {
		t.Fatal("retry replaced the original receipt")
	}
}

func TestMigrationRecoveryNativeAdmissionAndPreciseOrdering(t *testing.T) {
	a := newMigrationRecovery(t)
	base := map[string]any{"name": "inventory", "importUrl": "s3://inventory/servers.csv", "clientRequestToken": "existing"}
	wire, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	binding := a.binding("discovery")
	req := httptest.NewRequest("POST", "/", bytes.NewReader(wire))
	req.Header.Set("X-Amz-Target", binding.model.Metadata.TargetPrefix+".StartImportTask")
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, binding.signingName(), "ap-northeast-1")
	expect(t, a.do(req), 400, "HomeRegionNotSetException")
	// Include a past and present subsecond update with the same epoch second.
	expect(t, a.task("NotifyMigrationTaskState", map[string]any{"Task": map[string]any{"Status": "IN_PROGRESS", "ProgressPercent": 55}, "UpdateDateTime": 100.1, "NextUpdateSeconds": 10}), 200, "")
	expect(t, a.task("NotifyMigrationTaskState", map[string]any{"Task": map[string]any{"Status": "IN_PROGRESS", "ProgressPercent": 60}, "UpdateDateTime": 100.01, "NextUpdateSeconds": 10}), 400, "InvalidInputException")
	expect(t, a.report(101, 75), 200, "")
	items := a.task("ListMigrationTaskUpdates", nil)
	expect(t, items, 200, "")
	got := items.body["MigrationTaskUpdateList"].([]any)
	want := []json.Number{"101", "100.1", "100"}
	for i, v := range want {
		if got[i].(map[string]any)["UpdateDateTime"] != v {
			t.Fatalf("wire ordering = %v", got)
		}
	}
	a.assertReports(t, 75, 3)
}

func TestMigrationRecoveryRejectedRangesAndInterruptedObservation(t *testing.T) {
	a := newMigrationRecovery(t)
	for _, ids := range [][]string{{}, make([]string, 101)} {
		for i := range ids {
			ids[i] = a.server
		}
		r := a.json1("discovery", "DescribeConfigurations", map[string]any{"configurationIds": ids})
		if r.status != 400 || r.body["configurations"] != nil {
			t.Fatalf("accepted %d configuration IDs: %s", len(ids), r.raw)
		}
	}
	// Cancellation after admission but before opening the observation
	// transaction must not publish any state or consume an import token.
	body, err := json.Marshal(map[string]any{"name": "interrupted", "importUrl": "s3://inventory/servers.csv", "clientRequestToken": "interrupted"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	binding := a.binding("discovery")
	req := httptest.NewRequest("POST", "/", bytes.NewReader(body)).WithContext(ctx)
	req.Header.Set("X-Amz-Target", binding.model.Metadata.TargetPrefix+".StartImportTask")
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, binding.signingName(), "us-east-1")
	base := a.engine.cfg.AuthorizeSnapshot
	a.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, principal string) (func(string, string) string, error) {
		check, err := base(ctx, principal)
		if err != nil {
			return nil, err
		}
		return func(action, resource string) string {
			decision := check(action, resource)
			if action == "s3:GetObject" {
				cancel()
			}
			return decision
		}, nil
	}
	migrationNoPublication(t, a.do(req), "task")
	a.engine.cfg.AuthorizeSnapshot = base
	a.assertReports(t, 25, 1)
	r := importCSV(t, a.harness, "ExternalId,HostName,Applications\nretry,restored.example,recovered\n", "interrupted")
	expect(t, r, 200, "")
	if len(inventoryIDs(t, a.harness, "SERVER")) != 2 {
		t.Fatal("retry omitted the restored server")
	}
}

func TestMigrationRecoveryRejectsIncompatibleStoredSchema(t *testing.T) {
	h := newHarness(t, migrationHub)
	// Preserve the original cursor key, which binds existing clients to this
	// team's persistent inventory, if an incompatible table blocks startup.
	inject(t, h.db, "ALTER TABLE aws_mgh_cursor_key RENAME TO saved_migration_key", "CREATE TABLE aws_mgh_cursor_key(other TEXT)")
	if engine, err := New(h.db, h.engine.cfg, []*Service{migrationHub, discoveryImport}); err == nil || engine != nil {
		t.Fatal("opened incompatible existing Migration Hub storage")
	}
	inject(t, h.db, "DROP TABLE aws_mgh_cursor_key", "ALTER TABLE saved_migration_key RENAME TO aws_mgh_cursor_key")
	engine, err := New(h.db, h.engine.cfg, []*Service{migrationHub, discoveryImport})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	expect(t, h.json1("mgh", "ListMigrationTasks", map[string]any{}), 200, "")
}

// Cancel the submitting request after the final physical write. Delay delivery
// to database/sql's child context until the HTTP handler has returned.
func TestMigrationCancellationAtPublication(t *testing.T) {
	for _, operation := range []string{"NotifyApplicationState", "CreateProgressUpdateStream"} {
		t.Run(operation, func(t *testing.T) {
			a := newMigrationRecovery(t)
			input := map[string]any{"ApplicationId": a.application, "Status": "COMPLETED", "UpdateDateTime": 101}
			trigger := "AFTER UPDATE OF status ON aws_mgh_application_states WHEN NEW.status='COMPLETED'"
			if operation == "CreateProgressUpdateStream" {
				input = map[string]any{"ProgressUpdateStreamName": "new-stream"}
				trigger = "AFTER INSERT ON aws_catalog_resources WHEN NEW.service='mgh' AND NEW.name='new-stream'"
			}

			caller, cancel := context.WithCancel(t.Context())
			defer cancel()
			gate := make(chan struct{})
			defer close(gate)
			ctx := mskDeferredDelivery{Context: context.Background(), request: caller, gate: gate}
			writes := 0
			conn, err := a.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			err = conn.Raw(func(raw any) error {
				return raw.(sqlitedriver.Conn).Raw().CreateFunction("cancel_migration", 0, 0, func(r sqlite3.Context, _ ...sqlite3.Value) {
					writes++
					cancel()
					r.ResultNull()
				})
			})
			if err == nil {
				_, err = conn.ExecContext(t.Context(), "CREATE TEMP TRIGGER interrupted_migration "+trigger+" BEGIN SELECT cancel_migration(); END")
			}
			if closeErr := conn.Close(); err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}

			wire, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(ctx, "POST", "/", bytes.NewReader(wire))
			binding := a.binding("mgh")
			req.Header.Set("Content-Type", "application/x-amz-json-1.1")
			req.Header.Set("X-Amz-Target", binding.model.Metadata.TargetPrefix+"."+operation)
			sign(req, binding.signingName(), "us-east-1")
			r := a.do(req)
			if writes != 1 || caller.Err() != context.Canceled || r.status < 400 {
				t.Fatalf("interrupted %s returned HTTP %d after %d writes, request error %v", operation, r.status, writes, caller.Err())
			}

			check := func(retried bool) {
				t.Helper()
				if operation == "CreateProgressUpdateStream" {
					r := a.json1("mgh", "ListProgressUpdateStreams", map[string]any{})
					expect(t, r, 200, "")
					count := 0
					for _, item := range r.body["ProgressUpdateStreamSummaryList"].([]any) {
						if item.(map[string]any)["ProgressUpdateStreamName"] == "new-stream" {
							count++
						}
					}
					if !retried && count != 0 || retried && count != 1 {
						t.Fatalf("stored %d new streams; retried %v", count, retried)
					}
					return
				}
				result := a.json1("mgh", "DescribeApplicationState", map[string]any{"ApplicationId": a.application})
				expect(t, result, 200, "")
				status, stamp := "IN_PROGRESS", json.Number("100")
				if retried {
					status, stamp = "COMPLETED", json.Number("101")
				}
				if result.body["ApplicationStatus"] != status || result.body["LastUpdatedTime"] != stamp {
					t.Fatal(result.body)
				}
			}
			check(false)
			if _, err := a.db.Exec("DROP TRIGGER interrupted_migration"); err != nil {
				t.Fatal(err)
			}
			expect(t, a.json1("mgh", operation, input), 200, "")
			check(true)
		})
	}
}
