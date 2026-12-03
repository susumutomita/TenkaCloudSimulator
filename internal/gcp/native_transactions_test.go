// Verify the publication boundary shared by native Google project workflows.
package gcp_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/errorreporting"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/licensemanager"
)

// The caller is already canceled while database/sql's asynchronously notified
// child still permits its transaction to reach Commit.
type requestContext struct {
	context.Context
	source  context.Context
	deliver <-chan struct{}
}

func (c requestContext) Done() <-chan struct{} { return c.source.Done() }
func (c requestContext) Err() error            { return c.source.Err() }
func (c requestContext) AfterFunc(f func()) func() bool {
	return context.AfterFunc(c.source, func() { <-c.deliver; f() })
}

type operation struct {
	handler                     http.Handler
	method, path, body, lastSQL string
}

func (op operation) call(ctx context.Context) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, op.method, op.path, strings.NewReader(op.body))
	if op.body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	op.handler.ServeHTTP(w, req)
	return w
}
func success(t *testing.T, op operation) map[string]any {
	t.Helper()
	w := op.call(t.Context())
	if w.Code != 200 {
		t.Fatalf("%s %s: %d %s", op.method, op.path, w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func nativeState(t *testing.T, db *sql.DB) string {
	t.Helper()
	var parts []any
	for _, table := range []string{"gcp_lm_configurations", "gcp_lm_operations", "gcp_lm_hidden_operations", "gcp_lm_requests",
		"gcp_error_projects", "gcp_error_groups", "gcp_error_source_logs", "gcp_error_occurrences"} {
		rows, err := db.Query("SELECT * FROM " + table + " ORDER BY rowid")
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, table)
		for rows.Next() {
			values := make([]any, len(columns))
			dest := make([]any, len(columns))
			for i := range values {
				dest[i] = &values[i]
			}
			if err := rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			parts = append(parts, values)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	b, err := json.Marshal(parts)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Cardinalities are read after a fresh, successful retry. They detect a lost
// action or a duplicate configuration, operation, event, or source log.
func verifyRetry(t *testing.T, db *sql.DB, name string, result map[string]any) {
	t.Helper()
	var configs, ops, receipts, hidden, groups, logs, occurrences, revision int
	err := db.QueryRow(`SELECT (SELECT count(*) FROM gcp_lm_configurations),
		(SELECT count(*) FROM gcp_lm_operations), (SELECT count(*) FROM gcp_lm_requests),
		(SELECT count(*) FROM gcp_lm_hidden_operations), (SELECT count(*) FROM gcp_error_groups),
		(SELECT count(*) FROM gcp_error_source_logs), (SELECT count(*) FROM gcp_error_occurrences),
		(SELECT revision FROM gcp_error_projects)`).Scan(&configs, &ops, &receipts, &hidden, &groups, &logs, &occurrences, &revision)
	if err != nil {
		t.Fatal(err)
	}
	// Both independent resources were seeded once before each operation.
	expected := [8]int{1, 1, 1, 0, 1, 1, 1, 1}
	switch name {
	case "CreateConfiguration":
		expected[0], expected[1], expected[2] = 2, 2, 2
	case "UpdateConfiguration":
		expected[1], expected[2] = 2, 2
	case "DeleteConfiguration":
		expected[0], expected[1], expected[2] = 0, 2, 2
	case "GetOperation":
		if result["done"] != true {
			t.Fatalf("uncompleted operation after retry: %v", result)
		}
	case "DeleteOperation":
		expected[3] = 1
	case "ReportEvent":
		expected[4], expected[5], expected[6], expected[7] = 2, 2, 2, 2
	case "UpdateGroup":
		expected[7] = 2
		if result["resolutionStatus"] != "RESOLVED" {
			t.Fatalf("wrong group readback: %v", result)
		}
	case "DeleteEvents":
		expected[6], expected[7] = 0, 2
	}
	actual := [8]int{configs, ops, receipts, hidden, groups, logs, occurrences, revision}
	if actual != expected {
		t.Fatalf("%s retry stored %v; expected %v", name, actual, expected)
	}
}
func TestNativeProjectRequestCanceledAfterLastSQLiteStatement(t *testing.T) {
	for _, name := range []string{"CreateConfiguration", "UpdateConfiguration", "DeleteConfiguration", "GetOperation", "DeleteOperation", "ReportEvent", "UpdateGroup", "DeleteEvents"} {
		t.Run(name, func(t *testing.T) {
			store, err := core.New(filepath.Join(t.TempDir(), "project.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			db := store.Database()
			db.SetMaxOpenConns(1)
			now := func() time.Time { return time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC) }
			owner := func(context.Context) (string, bool) { return "team-owner", true }
			lm, err := licensemanager.New(db, licensemanager.Config{Project: "project-one", Number: "123456789123", Owner: "team-owner", Enable: true, Products: []string{"product-two"}, Now: now, Subject: owner})
			if err != nil {
				t.Fatal(err)
			}
			lh := &licensemanager.Handler{Engine: lm}
			er, err := errorreporting.New(db, errorreporting.Config{Project: "project-one", Owner: "team-owner", Now: now, Subject: owner})
			if err != nil {
				t.Fatal(err)
			}
			const ls = "projects/project-one/locations/us-central1"
			const configs = licensemanager.Prefix + ls + "/configurations"
			const reportPath = "/clouderrorreporting/v1beta1/projects/project-one/"
			const configBody = `{"displayName":"Training","product":"` + ls + `/products/office-2021","licenseType":"LICENSE_TYPE_PER_MONTH_PER_USER","currentBillingInfo":{"userCountBilling":{"userCount":2}},"nextBillingInfo":{"userCountBilling":{"userCount":2}}}`
			const event = `{"message":"Observed batch failure","serviceContext":{"service":"training","version":"v1"},"context":{"reportLocation":{"functionName":"run","filePath":"sample.go","lineNumber":2}}}`
			// A process that acknowledged admission may have missed its follow-up
			// publication. Use a real aborted last write to leave that operation
			// pending so that GetOperation has a durable result to recover.
			if name == "GetOperation" {
				_, err = db.Exec("CREATE TEMP TRIGGER miss_publication BEFORE UPDATE OF ended ON gcp_lm_operations BEGIN SELECT RAISE(ABORT, 'interrupted publication'); END")
				if err != nil {
					t.Fatal(err)
				}
			}
			first := success(t, operation{lh, "POST", configs + "?configurationId=config-one&requestId=01105d4c-6507-4217-9876-1b574a7de104", configBody, ""})
			if name == "GetOperation" {
				if _, err := db.Exec("DROP TRIGGER miss_publication"); err != nil {
					t.Fatal(err)
				}
			}
			handle := licensemanager.Prefix + first["name"].(string)
			success(t, operation{er, "POST", reportPath + "events:report", event, ""})
			stats := success(t, operation{er, "GET", reportPath + "groupStats", "", ""})
			group := stats["errorGroupStats"].([]any)[0].(map[string]any)["group"].(map[string]any)
			group["resolutionStatus"] = "RESOLVED"
			groupBody, _ := json.Marshal(group)
			const rid = "requestId=8a34dea1-6705-445e-8b11-a911ffab6403"
			const receipt = "SELECT EXISTS(SELECT 1 FROM gcp_lm_requests WHERE scope=? AND request_id=? AND fingerprint=?"
			ops := map[string]operation{
				"CreateConfiguration": {lh, "POST", configs + "?configurationId=config-two&" + rid, strings.Replace(configBody, "office-2021", "product-two", 1), receipt},
				"UpdateConfiguration": {lh, "PATCH", configs + "/config-one?updateMask=nextBillingInfo&" + rid, `{"nextBillingInfo":{"userCountBilling":{"userCount":7}}}`, receipt},
				"DeleteConfiguration": {lh, "DELETE", configs + "/config-one?" + rid, "", receipt},
				"GetOperation":        {lh, "GET", handle, "", "SELECT EXISTS( SELECT 1 FROM gcp_lm_operations"},
				"DeleteOperation":     {lh, "DELETE", handle, "", "SELECT scope,request_id,fingerprint,retain_until FROM gcp_lm_requests"},
				"ReportEvent":         {er, "POST", reportPath + "events:report", strings.Replace(event, `"run"`, `"retry"`, 1), "SELECT l.document,"},
				"UpdateGroup":         {er, "PUT", reportPath + "groups/" + group["groupId"].(string), string(groupBody), "SELECT status,tracking FROM gcp_error_groups"},
				"DeleteEvents":        {er, "DELETE", reportPath + "events", "", "SELECT kind,id,payload FROM ("},
			}
			op := ops[name]
			before := nativeState(t, db)
			source, cancel := context.WithCancel(t.Context())
			defer cancel()
			gate := make(chan struct{})
			defer close(gate)
			ctx := requestContext{context.Background(), source, gate}
			witnessed, matched := 0, 0
			targetOrdinal := 1
			if name == "DeleteOperation" || name == "DeleteEvents" {
				targetOrdinal = 2
			}
			conn, err := db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			err = conn.Raw(func(raw any) error {
				return raw.(sqlitedriver.Conn).Raw().Trace(sqlite3.TRACE_PROFILE, func(_ sqlite3.TraceEvent, stmt, _ any) error {
					query := strings.Join(strings.Fields(stmt.(*sqlite3.Stmt).SQL()), " ")
					if strings.HasPrefix(query, op.lastSQL) {
						matched++
					}
					if matched == targetOrdinal && witnessed == 0 {
						t.Logf("canceled at final SQL %s after %d matching queries", query, matched)
						witnessed++
						cancel()
					}
					return nil
				})
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = conn.Close(); err != nil {
				t.Fatal(err)
			}
			w := op.call(ctx)
			if witnessed != 1 || source.Err() != context.Canceled {
				t.Fatalf("did not reach final SQLite statement %q: %d", op.lastSQL, witnessed)
			}
			var rejected map[string]any
			if w.Code != 500 || json.Unmarshal(w.Body.Bytes(), &rejected) != nil || len(rejected) != 1 || rejected["error"] == nil {
				t.Errorf("cancelled request published HTTP %d: %s", w.Code, w.Body.String())
			}
			after := nativeState(t, db)
			if before != after {
				t.Fatalf("cancellation changed the stored configuration, operation, group, event, log or revision")
			}
			verifyRetry(t, db, name, success(t, op))
			if nativeState(t, db) == before {
				t.Fatalf("%s retry produced no durable transition", name)
			}
		})
	}
}
