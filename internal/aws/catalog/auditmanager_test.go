package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// amHarness serves Audit Manager with a local object store that lives in the
// same database, so a publication and its report record share one transaction.
type amHarness struct {
	*harness
	// decide overrides the allow decision of one authorization, when set.
	decide func(action, resource string) string
	// refuseAfterWrite makes the object store write a row and then refuse.
	refuseAfterWrite bool
}

const amObjectSchema = `CREATE TABLE IF NOT EXISTS am_test_buckets(name TEXT PRIMARY KEY, region TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS am_test_objects(bucket TEXT NOT NULL, key TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(bucket, key));`

func newAuditHarnessOn(t *testing.T, db *sql.DB) *amHarness {
	t.Helper()
	// A clock with milliseconds, so a comparison at second precision would show.
	h := &amHarness{harness: &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}}
	if _, err := db.Exec(amObjectSchema); err != nil {
		t.Fatal(err)
	}
	objects := B2BIObjects{
		Read: func(ctx context.Context, tx *sql.Tx, region, bucket, key string, max int) ([]byte, error) {
			var data []byte
			err := tx.QueryRowContext(ctx, "SELECT o.data FROM am_test_objects o JOIN am_test_buckets b ON b.name=o.bucket WHERE b.region=? AND o.bucket=? AND o.key=? AND length(o.data)<=?", region, bucket, key, max).Scan(&data)
			return data, err
		},
		Write: func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error {
			var home string
			if err := tx.QueryRowContext(ctx, "SELECT region FROM am_test_buckets WHERE name=?", bucket).Scan(&home); err != nil || home != region {
				return &ObjectRefusal{Message: "The bucket must exist in this Region."}
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO am_test_objects VALUES(?,?,?)", bucket, key, data); err != nil {
				return err
			}
			if h.refuseAfterWrite {
				return &ObjectRefusal{Message: "The store is full."}
			}
			return nil
		},
	}
	authorize := func(ctx context.Context, principal, action, resource string) (string, error) {
		if h.decide != nil {
			if decision := h.decide(action, resource); decision != "" {
				return decision, nil
			}
		}
		return h.policy.authorize(ctx, principal, action, resource)
	}
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: authorize,
		Now: func() time.Time { return h.now }, AuditManagerS3: objects}, []*Service{auditManager})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	return h
}

func newAuditHarness(t *testing.T) *amHarness {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := newAuditHarnessOn(t, store.Database())
	inject(t, h.db, "INSERT INTO am_test_buckets VALUES('reports','us-east-1'),('tokyo','ap-northeast-1')")
	return h
}

func (h *amHarness) in(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "auditmanager", region)
	return h.do(req)
}

func (h *amHarness) am(method, path string, input any) reply {
	h.t.Helper()
	return h.in("us-east-1", method, path, input)
}

// ok requires HTTP 200 and returns the body.
func (h *amHarness) ok(method, path string, input any) map[string]any {
	h.t.Helper()
	r := h.am(method, path, input)
	expect(h.t, r, 200, "")
	return r.body
}

func amPath(body map[string]any, path ...any) any {
	var value any = body
	for _, step := range path {
		switch key := step.(type) {
		case string:
			value = amMap(value)[key]
		case int:
			list := amList(value)
			if key >= len(list) {
				return nil
			}
			value = list[key]
		}
	}
	return value
}

// amEpoch is the rest-json wire form of a timestamp: epoch seconds with milliseconds.
func amEpoch(at time.Time) json.Number {
	return json.Number(fmt.Sprintf("%d.%03d", at.Unix(), at.Nanosecond()/1_000_000))
}

func (h *amHarness) control(name string) string {
	h.t.Helper()
	return str(amPath(h.ok("POST", "/controls", map[string]any{"name": name, "description": "about " + name, "testingInformation": "test " + name,
		"controlMappingSources": []any{map[string]any{"sourceName": "manual", "sourceSetUpOption": "Procedural_Controls_Mapping", "sourceType": "MANUAL"}}}), "control", "id"))
}

func (h *amHarness) framework(name string, sets map[string][]string) string {
	h.t.Helper()
	return str(amPath(h.ok("POST", "/assessmentFrameworks", map[string]any{"name": name, "controlSets": amSets(sets)}), "framework", "id"))
}

func amSets(sets map[string][]string) []any {
	out := []any{}
	for _, name := range []string{"Access", "Backup", "Change"} {
		controls, ok := sets[name]
		if !ok {
			continue
		}
		list := []any{}
		for _, id := range controls {
			list = append(list, map[string]any{"id": id})
		}
		out = append(out, map[string]any{"name": name, "controls": list})
	}
	return out
}

func amAssessmentInput(name, framework string) map[string]any {
	return map[string]any{"name": name, "frameworkId": framework, "roles": []any{map[string]any{"roleType": "PROCESS_OWNER", "roleArn": "arn:aws:iam::000000000000:role/auditor"}},
		"scope":                        map[string]any{"awsAccounts": []any{map[string]any{"id": "000000000000"}}},
		"assessmentReportsDestination": map[string]any{"destinationType": "S3", "destination": "s3://reports/audits/"}}
}

func (h *amHarness) assessment(name, framework string) string {
	h.t.Helper()
	return str(amPath(h.ok("POST", "/assessments", amAssessmentInput(name, framework)), "assessment", "metadata", "id"))
}

func (h *amHarness) importText(assessment, set, control string, texts ...string) reply {
	h.t.Helper()
	evidence := []any{}
	for _, text := range texts {
		evidence = append(evidence, map[string]any{"textResponse": text})
	}
	return h.am("POST", "/assessments/"+assessment+"/controlSets/"+set+"/controls/"+control+"/evidence", map[string]any{"manualEvidence": evidence})
}

func (h *amHarness) count(query string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow(query, args...).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestAuditManagerWorkflowFromControlToPublishedReport(t *testing.T) {
	h := newAuditHarness(t)
	control := h.control("MFA")
	framework := h.framework("Baseline", map[string][]string{"Access": {control}})
	assessment := h.assessment("Q4", framework)
	got := h.ok("GET", "/assessments/"+assessment, nil)
	if amPath(got, "assessment", "metadata", "status") != "ACTIVE" || amPath(got, "assessment", "framework", "controlSets", 0, "id") != "Access" ||
		amPath(got, "assessment", "framework", "controlSets", 0, "controls", 0, "status") != "UNDER_REVIEW" || amPath(got, "assessment", "framework", "controlSets", 0, "controls", 0, "name") != "MFA" {
		t.Fatalf("assessment %v", got)
	}
	expect(t, h.importText(assessment, "Access", control, "The root user has MFA.", "Checked on the console."), 200, "")
	folders := h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil)
	folder := str(amPath(folders, "evidenceFolders", 0, "id"))
	if amPath(folders, "evidenceFolders", 0, "name") != "2026-11-06" || amPath(folders, "evidenceFolders", 0, "totalEvidence") != json.Number("2") ||
		amPath(folders, "evidenceFolders", 0, "date") != amEpoch(h.now) {
		t.Fatalf("folders %v", folders)
	}
	h.ok("PUT", "/assessments/"+assessment+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": folder})
	report := h.ok("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "first", "description": "for the auditor"})
	if amPath(report, "assessmentReport", "status") != "COMPLETE" || amPath(report, "assessmentReport", "author") != "simulator-admin" {
		t.Fatalf("report %v", report)
	}
	var key string
	var data []byte
	if err := h.db.QueryRow("SELECT key, data FROM am_test_objects WHERE bucket='reports'").Scan(&key, &data); err != nil {
		t.Fatal(err)
	}
	if want := "audits/auditmanager/" + assessment + "/first-" + str(amPath(report, "assessmentReport", "id")) + ".json"; key != want {
		t.Fatalf("key %s, want %s", key, want)
	}
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	if document["format"] != amReportFormat || amPath(document, "controlSets", 0, "controls", 0, "evidenceFolders", 0, "evidence", 1, "textResponse") != "Checked on the console." ||
		amPath(document, "controlSets", 0, "controls", 0, "testingInformation") != "test MFA" || amPath(document, "report", "assessmentReportSelection") != float64(2) {
		t.Fatalf("document %s", data)
	}
}
