package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
)

// Read every stored lens, answer, token and snapshot, including the generic
// workload row. A failed mutation must leave the previous bytes intact.
func wellArchitectedState(t *testing.T, db *sql.DB) string {
	t.Helper()
	var state bytes.Buffer
	for _, table := range []string{"aws_catalog_resources", "aws_catalog_idempotency", "aws_catalog_sequence", "aws_wa_lenses", "aws_wa_reviews", "aws_wa_detached_reviews", "aws_wa_milestones", "aws_wa_tokens"} {
		rows, err := db.Query("SELECT * FROM " + table + " ORDER BY rowid")
		if err != nil {
			t.Fatal(err)
		}
		cols, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		state.WriteString(table)
		for rows.Next() {
			values := make([]any, len(cols))
			dest := make([]any, len(cols))
			for i := range values {
				dest[i] = &values[i]
			}
			if err := rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			if err := json.NewEncoder(&state).Encode(values); err != nil {
				t.Fatal(err)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return state.String()
}

type wellArchitectedMutation struct {
	method, path string
	body         any
}

func prepareWellArchitectedMutation(t *testing.T, h *harness, name string) wellArchitectedMutation {
	t.Helper()
	call := func(method, path string, body any) map[string]any {
		t.Helper()
		r := h.rest("wellarchitected", method, path, body)
		expect(t, r, 200, "")
		return r.body
	}
	if name == "ImportLens" {
		return wellArchitectedMutation{"PUT", "/importLens", map[string]any{"JSONString": waFixture, "ClientRequestToken": "import"}}
	}
	lensARN := call("PUT", "/importLens", map[string]any{"JSONString": waFixture, "ClientRequestToken": "first-import"})["LensArn"].(string)
	lens := "/lenses/" + url.PathEscape(lensARN)
	version := map[string]any{"LensVersion": "v1", "ClientRequestToken": "publish"}
	if name == "CreateLensVersion" {
		return wellArchitectedMutation{"POST", lens + "/versions", version}
	}
	call("POST", lens+"/versions", version)
	workload := map[string]any{"WorkloadName": "site-operations", "Description": "Site inspections", "Environment": "PRODUCTION", "AwsRegions": []string{"us-east-1"}, "Lenses": []string{lensARN}, "ClientRequestToken": "workload"}
	if name == "CreateWorkload" {
		return wellArchitectedMutation{"POST", "/workloads", workload}
	}
	base := "/workloads/" + call("POST", "/workloads", workload)["WorkloadId"].(string)
	answer := base + "/lensReviews/" + url.PathEscape(lensARN) + "/answers/inspections"
	assign := map[string]any{"LensAliases": []string{lensARN}}
	call("PATCH", answer, map[string]any{"Notes": "previous", "SelectedChoices": []string{"checks_no"}})
	switch name {
	case "UpdateWorkload":
		return wellArchitectedMutation{"PATCH", base, map[string]any{"Notes": "new notes"}}
	case "UpdateAnswer":
		return wellArchitectedMutation{"PATCH", answer, map[string]any{"Notes": "changed", "SelectedChoices": []string{"schedule", "evidence"}}}
	case "CreateMilestone":
		return wellArchitectedMutation{"POST", base + "/milestones", map[string]any{"MilestoneName": "audit", "ClientRequestToken": "milestone"}}
	case "DisassociateLenses":
		return wellArchitectedMutation{"PATCH", base + "/disassociateLenses", assign}
	case "AssociateLenses", "DeleteLens":
		call("PATCH", base+"/disassociateLenses", assign)
		if name == "DeleteLens" {
			return wellArchitectedMutation{"DELETE", lens + "?ClientRequestToken=remove&LensStatus=ALL", nil}
		}
		return wellArchitectedMutation{"PATCH", base + "/associateLenses", assign}
	case "DeleteWorkload":
		call("POST", base+"/milestones", map[string]any{"MilestoneName": "baseline", "ClientRequestToken": "baseline"})
		return wellArchitectedMutation{"DELETE", base + "?ClientRequestToken=delete", nil}
	default:
		t.Fatalf("unknown mutation %q", name)
		return wellArchitectedMutation{}
	}
}

func TestWellArchitectedRequestCanceledAtPublication(t *testing.T) {
	for _, name := range []string{"ImportLens", "CreateLensVersion", "CreateWorkload", "UpdateWorkload", "UpdateAnswer", "CreateMilestone", "DisassociateLenses", "AssociateLenses", "DeleteLens", "DeleteWorkload"} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, wellArchitected)
			h.db.SetMaxOpenConns(1)
			apply := prepareWellArchitectedMutation(t, h, name)
			previous := wellArchitectedState(t, h.db)
			caller, cancel := context.WithCancel(t.Context())
			defer cancel()
			release := make(chan struct{})
			defer close(release)
			ctx := mskDeferredDelivery{Context: context.Background(), request: caller, gate: release}
			cn, err := h.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			observed := false
			err = cn.Raw(func(raw any) error {
				return raw.(driver.Conn).Raw().Trace(sqlite3.TRACE_PROFILE, func(_ sqlite3.TraceEvent, stmt, _ any) error {
					if !observed && strings.HasSuffix(stmt.(*sqlite3.Stmt).SQL(), " AS persisted") {
						observed = true
						cancel()
					}
					return nil
				})
			})
			closeErr := cn.Close()
			if err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			var body []byte
			if apply.body != nil {
				body, err = json.Marshal(apply.body)
				if err != nil {
					t.Fatal(err)
				}
			}
			req := httptest.NewRequestWithContext(ctx, apply.method, apply.path, bytes.NewReader(body))
			sign(req, "wellarchitected", "us-east-1")
			r := h.do(req)
			after := wellArchitectedState(t, h.db)
			if !observed || caller.Err() != context.Canceled || r.status != 500 || previous != after {
				t.Fatalf("late cancellation observed=%t HTTP=%d saved state equal=%t", observed, r.status, previous == after)
			}
			expect(t, h.rest("wellarchitected", apply.method, apply.path, apply.body), 200, "")
			if wellArchitectedState(t, h.db) == previous {
				t.Fatal("explicit retry did not change the stored state")
			}
		})
	}
}

func TestWellArchitectedVerifiesStoredMutationBeforeAcknowledging(t *testing.T) {
	const restoreWorkload = "UPDATE aws_catalog_resources SET document=OLD.document,tags=OLD.tags,generation=OLD.generation WHERE arn=NEW.arn;"
	cases := []struct{ name, operation, trigger string }{
		{"ignored answer", "UpdateAnswer", "BEFORE UPDATE ON aws_wa_reviews BEGIN SELECT RAISE(IGNORE); END"},
		{"restored answer", "UpdateAnswer", "AFTER UPDATE ON aws_wa_reviews BEGIN UPDATE aws_wa_reviews SET answers=OLD.answers,updated=OLD.updated WHERE workload=NEW.workload AND lens=NEW.lens; END"},
		{"restored risk summary", "UpdateAnswer", "AFTER UPDATE ON aws_catalog_resources BEGIN " + restoreWorkload + " END"},
		{"lost answer after refresh", "UpdateAnswer", "AFTER UPDATE ON aws_catalog_resources BEGIN UPDATE aws_wa_reviews SET answers='{}' WHERE workload=NEW.arn; END"},
		{"restored workload", "UpdateWorkload", "AFTER UPDATE ON aws_catalog_resources BEGIN " + restoreWorkload + " END"},
		{"altered snapshot", "CreateMilestone", "AFTER INSERT ON aws_wa_milestones BEGIN UPDATE aws_wa_milestones SET snapshot='{}' WHERE workload=NEW.workload AND number=NEW.number; END"},
		{"snapshot erased by receipt", "CreateMilestone", "AFTER INSERT ON aws_wa_tokens BEGIN DELETE FROM aws_wa_milestones WHERE number=json_extract(NEW.result,'$.MilestoneNumber'); END"},
		{"forgotten receipt", "CreateMilestone", "AFTER INSERT ON aws_wa_tokens BEGIN DELETE FROM aws_wa_tokens WHERE region=NEW.region AND operation=NEW.operation AND token=NEW.token; END"},
		{"lost draft", "ImportLens", "AFTER INSERT ON aws_wa_tokens BEGIN DELETE FROM aws_wa_lenses WHERE arn=json_extract(NEW.result,'$.LensArn'); END"},
		{"lost version", "CreateLensVersion", "AFTER UPDATE ON aws_wa_lenses BEGIN UPDATE aws_wa_lenses SET version=OLD.version,updated=OLD.updated WHERE arn=NEW.arn; END"},
		{"restored lens", "DeleteLens", "AFTER DELETE ON aws_wa_lenses BEGIN INSERT INTO aws_wa_lenses VALUES(OLD.arn,OLD.region,OLD.spec,OLD.version,OLD.tags,OLD.created,OLD.updated); END"},
		{"lost attachment", "AssociateLenses", "AFTER INSERT ON aws_wa_reviews BEGIN DELETE FROM aws_wa_reviews WHERE workload=NEW.workload AND lens=NEW.lens; END"},
		{"lost detached answer", "DisassociateLenses", "AFTER INSERT ON aws_wa_detached_reviews BEGIN DELETE FROM aws_wa_detached_reviews WHERE workload=NEW.workload AND lens=NEW.lens; END"},
		{"restored attachment", "DisassociateLenses", "AFTER DELETE ON aws_wa_reviews BEGIN INSERT INTO aws_wa_reviews VALUES(OLD.workload,OLD.lens,OLD.answers,OLD.updated); END"},
		{"missing new review", "CreateWorkload", "AFTER INSERT ON aws_catalog_idempotency BEGIN DELETE FROM aws_wa_reviews WHERE workload=NEW.arn; END"},
		{"missing workload receipt", "CreateWorkload", "AFTER INSERT ON aws_catalog_idempotency BEGIN DELETE FROM aws_catalog_idempotency WHERE arn=NEW.arn; END"},
		{"restored deleted workload", "DeleteWorkload", "AFTER DELETE ON aws_catalog_resources BEGIN INSERT INTO aws_catalog_resources VALUES(OLD.service,OLD.region,OLD.kind,OLD.parent,OLD.id,OLD.name,OLD.arn,OLD.document,OLD.tags,OLD.seq,OLD.generation); END"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, wellArchitected)
			request := prepareWellArchitectedMutation(t, h, tc.operation)
			before := wellArchitectedState(t, h.db)
			if _, err := h.db.Exec("CREATE TRIGGER wa_fault " + tc.trigger); err != nil {
				t.Fatal(err)
			}
			response := h.rest("wellarchitected", request.method, request.path, request.body)
			if response.status != 500 || wellArchitectedState(t, h.db) != before {
				t.Fatalf("%s returned %d or retained a partial write", tc.operation, response.status)
			}
			if _, err := h.db.Exec("DROP TRIGGER wa_fault"); err != nil {
				t.Fatal(err)
			}
			expect(t, h.rest("wellarchitected", request.method, request.path, request.body), 200, "")
			if wellArchitectedState(t, h.db) == before {
				t.Fatalf("%s retry did not commit", tc.operation)
			}
		})
	}
}
