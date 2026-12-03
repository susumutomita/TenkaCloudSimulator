package errorreporting

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func storageSQL(t *testing.T, db *sql.DB, statement string, args ...any) {
	t.Helper()
	if _, err := db.Exec(statement, args...); err != nil {
		t.Fatal(err)
	}
}

// Keep every column that can change in an accepted report, update or clear.
// Stored JSON, including an original log's generated insert ID, is compared verbatim.
func reportingState(t *testing.T, db *sql.DB) []string {
	t.Helper()
	var result []string
	for _, query := range []string{
		"SELECT json_array(project,owner,revision) FROM gcp_error_projects ORDER BY project",
		"SELECT json_array(project,id,status,tracking) FROM gcp_error_groups ORDER BY project,id",
		"SELECT json_array(project,log_id,group_id) FROM gcp_error_occurrences ORDER BY project,log_id",
		"SELECT json_array(project,insert_id,stamp,document) FROM gcp_error_source_logs ORDER BY project,insert_id",
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(err)
			}
			result = append(result, row)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return result
}

func TestErrorReportingFailedStorageTransitionsRecover(t *testing.T) {
	for _, tc := range []struct{ name, operation, trigger string }{
		{"report-group", "report", "BEFORE INSERT ON gcp_error_groups"},
		{"report-source", "report", "BEFORE INSERT ON gcp_error_source_logs"},
		{"report-occurrence", "report", "BEFORE INSERT ON gcp_error_occurrences"},
		{"report-revision", "report", "BEFORE UPDATE OF revision ON gcp_error_projects"},
		{"report-commit", "report", "AFTER INSERT ON gcp_error_source_logs"},
		{"lost-revision", "report", "AFTER UPDATE OF revision ON gcp_error_projects WHEN NEW.revision=OLD.revision+1"},
		{"source-stamp", "report", "AFTER INSERT ON gcp_error_source_logs"},
		{"cleared-source", "clear", "AFTER DELETE ON gcp_error_occurrences"},
		{"cleared-tracking", "clear", "AFTER UPDATE OF status ON gcp_error_groups"},
		{"triage-state", "update", "BEFORE UPDATE OF tracking ON gcp_error_groups"},
		{"triage-revision", "update", "BEFORE UPDATE OF revision ON gcp_error_projects"},
		{"triage-readback", "update", "AFTER UPDATE OF tracking ON gcp_error_groups"},
		{"clear-occurrences", "clear", "BEFORE DELETE ON gcp_error_occurrences"},
		{"clear-resolved", "clear", "BEFORE UPDATE OF status ON gcp_error_groups"},
		{"clear-revision", "clear", "BEFORE UPDATE OF revision ON gcp_error_projects"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "reports.db")
			h := openTest(t, path, testProject)
			report(t, h, sample("Local worker stopped"))
			group := groupStats(t, h, "")[0].(map[string]any)["group"].(map[string]any)
			target := erPrefix + "groups/" + group["groupId"].(string)
			group["resolutionStatus"] = "RESOLVED"
			h.call(t, "owner", "PUT", target, group, 200)
			firstLog := logs(t, h)
			before := reportingState(t, h.storage.Database())
			method, route, body := "POST", erPrefix+"events:report", any(sample("Local worker stopped again"))
			if tc.operation == "update" {
				group["resolutionStatus"] = "ACKNOWLEDGED"
				group["trackingIssues"] = []any{map[string]any{"url": "https://example.org/issues/2"}}
				method, route, body = "PUT", target, group
			} else if tc.operation == "clear" {
				method, route, body = "DELETE", erPrefix+"events", nil
			}
			db := h.storage.Database()
			fault := "SELECT RAISE(ABORT,'injected storage failure');"
			switch tc.name {
			case "lost-revision":
				fault = "UPDATE gcp_error_projects SET revision=OLD.revision WHERE project=NEW.project;"
			case "source-stamp":
				fault = "UPDATE gcp_error_source_logs SET stamp='1970-01-01' WHERE project=NEW.project AND insert_id=NEW.insert_id;"
			case "cleared-source":
				fault = "DELETE FROM gcp_error_source_logs WHERE project=OLD.project AND insert_id=OLD.log_id;"
			case "cleared-tracking":
				fault = "UPDATE gcp_error_groups SET tracking='null' WHERE project=NEW.project AND id=NEW.id;"
			case "report-commit":
				storageSQL(t, db, "CREATE TABLE foreign_receipt(group_id TEXT REFERENCES missing_receipt(id) DEFERRABLE INITIALLY DEFERRED)")
				storageSQL(t, db, "CREATE TABLE missing_receipt(id TEXT PRIMARY KEY)")
				fault = "INSERT INTO foreign_receipt VALUES ('missing');"
			case "triage-readback":
				fault = "UPDATE gcp_error_groups SET tracking='invalid document' WHERE project=NEW.project AND id=NEW.id;"
			}
			storageSQL(t, db, "CREATE TRIGGER test_failure "+tc.trigger+" BEGIN "+fault+" END")
			reply := h.call(t, "owner", method, route, body, 500)
			if len(reply) != 1 || reply["error"] == nil || !reflect.DeepEqual(before, reportingState(t, db)) {
				t.Fatalf("failed %s exposed or stored a partial result: %v", tc.operation, reply)
			}
			storageSQL(t, db, "DROP TRIGGER test_failure")
			if err := h.storage.Close(); err != nil {
				t.Fatal(err)
			}
			h = openTest(t, path, testProject)
			if !reflect.DeepEqual(before, reportingState(t, h.storage.Database())) {
				t.Fatal("reopen changed the prior committed rows")
			}
			h.call(t, "owner", method, route, body, 200)
			actual := h.call(t, "owner", "GET", target, nil, 200)
			groupCount, events, records := counts(t, h)
			switch tc.operation {
			case "report":
				if groupCount != 1 || events != 2 || records != 2 || actual["resolutionStatus"] != "OPEN" {
					t.Fatal(groupCount, events, records, actual)
				}
			case "update":
				if events != 1 || actual["resolutionStatus"] != "ACKNOWLEDGED" || !reflect.DeepEqual(actual["trackingIssues"], group["trackingIssues"]) || !reflect.DeepEqual(firstLog, logs(t, h)) {
					t.Fatal(actual)
				}
			case "clear":
				if groupCount != 1 || events != 0 || actual["resolutionStatus"] != "OPEN" || !reflect.DeepEqual(firstLog, logs(t, h)) {
					t.Fatal(actual)
				}
			}
		})
	}
}

func TestErrorReportingRetentionFailurePreservesOriginalAndRetry(t *testing.T) {
	for _, tc := range []struct{ name, trigger string }{
		{"occurrence", "BEFORE DELETE ON gcp_error_occurrences BEGIN SELECT RAISE(ABORT,'pruning interrupted'); END"},
		{"source", "BEFORE DELETE ON gcp_error_source_logs BEGIN SELECT RAISE(ABORT,'pruning interrupted'); END"},
		{"revision", "BEFORE UPDATE OF revision ON gcp_error_projects BEGIN SELECT RAISE(ABORT,'pruning interrupted'); END"},
		{"source-remains", "BEFORE DELETE ON gcp_error_source_logs BEGIN SELECT RAISE(IGNORE); END"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := openTest(t, "", testProject)
			report(t, h, sample("Retention example"))
			db := h.storage.Database()
			before := reportingState(t, db)
			h.engine.cfg.Now = func() time.Time { return fixedTime.Add(retention + time.Second) }
			storageSQL(t, db, "CREATE TRIGGER failed_prune "+tc.trigger)
			got := h.call(t, "owner", "GET", erPrefix+"groupStats", nil, 500)
			if got["errorGroupStats"] != nil || !reflect.DeepEqual(before, reportingState(t, db)) {
				t.Fatal("failed retention pruned original data")
			}
			storageSQL(t, db, "DROP TRIGGER failed_prune")
			if len(groupStats(t, h, "")) != 0 || len(logs(t, h)) != 0 {
				t.Fatal("retry failed to expire old logs")
			}
			if groups, events, records := counts(t, h); groups != 1 || events != 0 || records != 0 {
				t.Fatal(groups, events, records)
			}
		})
	}
}

func TestErrorReportingInvalidNestedFieldsAndStaleTriage(t *testing.T) {
	h := openTest(t, "", testProject)
	report(t, h, sample("Known record"))
	g := groupStats(t, h, "")[0].(map[string]any)["group"].(map[string]any)
	before := reportingState(t, h.storage.Database())
	payload := sample("Invalid record")
	payload["serviceContext"] = map[string]any{"service": "worker", "unexpected": true}
	h.call(t, "owner", "POST", erPrefix+"events:report", payload, 400)
	g["trackingIssues"] = []any{map[string]any{"url": "https://example.org", "undocumented": true}}
	h.call(t, "owner", "PUT", erPrefix+"groups/"+g["groupId"].(string), g, 400)
	stale := strings.Repeat("A", 22)
	h.call(t, "owner", "PUT", erPrefix+"groups/"+stale, map[string]any{"name": "projects/" + testProject + "/groups/" + stale, "groupId": stale, "resolutionStatus": "MUTED"}, 404)
	if !reflect.DeepEqual(before, reportingState(t, h.storage.Database())) {
		t.Fatal("invalid fields or stale group changed prior state")
	}
}

// If a required persisted column is unavailable, no partial list, source log
// or group may be returned. Restoring the original schema must recover the
// identical native resources, including their generated IDs and original JSON.
func TestErrorReportingIncompleteSchemaDisallowsPartialReads(t *testing.T) {
	h := openTest(t, "", testProject)
	report(t, h, sample("Scanner batch error"))
	report(t, h, sample("Another application error"))
	db := h.storage.Database()
	first := reportingState(t, db)
	list := groupStats(t, h, "")
	id := list[0].(map[string]any)["group"].(map[string]any)["groupId"].(string)
	requests := []struct {
		table, column, method, path string
		body                        any
	}{
		{"gcp_error_source_logs", "document", "POST", logsPath, logBody(testProject)},
		{"gcp_error_source_logs", "document", "GET", erPrefix + "groupStats", nil},
		{"gcp_error_source_logs", "document", "GET", erPrefix + "events?groupId=" + id, nil},
		{"gcp_error_groups", "tracking", "GET", erPrefix + "groups/" + id, nil},
		{"gcp_error_groups", "tracking", "GET", erPrefix + "groupStats", nil},
		{"gcp_error_projects", "revision", "POST", erPrefix + "events:report", sample("Write while metadata missing")},
		{"gcp_error_groups", "status", "POST", erPrefix + "events:report", sample("Write while status missing")},
	}
	for _, tc := range requests {
		t.Run(tc.table+"-"+tc.path, func(t *testing.T) {
			exec := func(a, b string) { storageSQL(t, db, "ALTER TABLE "+tc.table+" RENAME COLUMN "+a+" TO "+b) }
			exec(tc.column, "saved_column")
			reply := h.call(t, "owner", tc.method, tc.path, tc.body, 500)
			if len(reply) != 1 || reply["error"] == nil {
				t.Fatalf("partial native result %v", reply)
			}
			exec("saved_column", tc.column)
			if !reflect.DeepEqual(first, reportingState(t, db)) || !reflect.DeepEqual(list, groupStats(t, h, "")) {
				t.Fatal("temporary incompatibility changed stored resource")
			}
		})
	}
}

func TestErrorReportingEnrollmentRowsAndDeferredCommit(t *testing.T) {
	h := openTest(t, "", testProject)
	report(t, h, sample("Existing project data"))
	db := h.storage.Database()
	cfg := h.engine.cfg
	cfg.Project = "other-project"
	before := reportingState(t, db)
	storageSQL(t, db, "CREATE TABLE enrollment_witness(id TEXT PRIMARY KEY)")
	storageSQL(t, db, "CREATE TABLE required_registration(id TEXT REFERENCES enrollment_witness(id) DEFERRABLE INITIALLY DEFERRED)")
	for _, tc := range []struct{ name, ddl string }{
		{"insert", "BEFORE INSERT ON gcp_error_projects BEGIN SELECT RAISE(ABORT,'enrollment unavailable'); END"},
		{"commit", "AFTER INSERT ON gcp_error_projects BEGIN INSERT INTO required_registration VALUES ('missing'); END"},
		{"unrecorded-owner", "BEFORE INSERT ON gcp_error_projects BEGIN SELECT RAISE(IGNORE); END"},
	} {
		storageSQL(t, db, "CREATE TRIGGER fail_enrollment "+tc.ddl)
		e, err := New(db, cfg)
		if err == nil || e != nil || !reflect.DeepEqual(before, reportingState(t, db)) {
			t.Fatalf("%s published enrollment prematurely: %v", tc.name, err)
		}
		storageSQL(t, db, "DROP TRIGGER fail_enrollment")
	}
	if _, err := New(db, cfg); err != nil {
		t.Fatal(err)
	}
	if got := len(logs(t, h)); got != 1 {
		t.Fatal("enrollment damaged first project", got)
	}
	if err := h.storage.Close(); err != nil {
		t.Fatal(err)
	}
	if e, err := New(db, cfg); err == nil || e != nil {
		t.Fatal("closed DB advertised an initialized service")
	}
}

func TestErrorReportingTimeWindowOrderingAndServiceVersions(t *testing.T) {
	h := openTest(t, "", testProject)
	older := sample("Past observation elapsed")
	older["eventTime"] = fixedTime.Add(-2 * time.Hour).Format(stampLayout)
	report(t, h, older)
	for _, message := range []string{"Alpha worker error", "Beta worker error"} {
		for _, version := range []string{"2", "1"} {
			ev := sample(message)
			ev["serviceContext"] = map[string]string{"service": "api", "version": version}
			report(t, h, ev)
		}
	}
	rows := groupStats(t, h, "?timeRange.period=PERIOD_1_HOUR&order=COUNT_DESC")
	if len(rows) != 2 {
		t.Fatalf("wrong time window: %v", rows)
	}
	last := ""
	for _, item := range rows {
		row := item.(map[string]any)
		id := row["group"].(map[string]any)["groupId"].(string)
		if row["count"] != "2" || id <= last {
			t.Fatalf("equal-sized groups changed stable ID ordering: %v", rows)
		}
		last = id
		want := []any{map[string]any{"service": "api", "version": "1"}, map[string]any{"service": "api", "version": "2"}}
		if !reflect.DeepEqual(row["affectedServices"], want) {
			t.Fatalf("unexpected versions: %v", row["affectedServices"])
		}
	}
}

func TestErrorReportingStartupDoesNotPartiallyMigrateAnIncompleteLogTable(t *testing.T) {
	h := openTest(t, "", testProject)
	db := h.storage.Database()
	report(t, h, sample("Retained error before migration"))
	before := reportingState(t, db)
	// A partially restored database has its original data, but is missing
	// both the lookup index and its required timestamp column.
	storageSQL(t, db, "DROP INDEX gcp_error_log_time")
	storageSQL(t, db, "ALTER TABLE gcp_error_source_logs RENAME COLUMN stamp TO saved_stamp")
	e, err := New(db, h.engine.cfg)
	if e != nil || err == nil {
		t.Fatal("incomplete retained log table was advertised as ready")
	}
	storageSQL(t, db, "ALTER TABLE gcp_error_source_logs RENAME COLUMN saved_stamp TO stamp")
	fixed, err := New(db, h.engine.cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.engine = fixed
	if !reflect.DeepEqual(before, reportingState(t, db)) || len(logs(t, h)) != 1 || len(groupStats(t, h, "")) != 1 {
		t.Fatal("startup repair changed the original event or log")
	}
}
