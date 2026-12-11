package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"
)

// kendraFaultSetup serves Kendra from db with one index holding two
// documents, and returns a request that fails unless it answers 200.
func kendraFaultSetup(op string, input map[string]any) func(t *testing.T, db *sql.DB) func(context.Context) error {
	return func(t *testing.T, db *sql.DB) func(context.Context) error {
		cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Now:       func() time.Time { return time.Date(2026, 12, 11, 9, 30, 0, 456_000_000, time.UTC) },
			Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
		e, err := New(db, cfg, []*Service{kendra})
		if err != nil {
			t.Fatal(err)
		}
		send := func(ctx context.Context, op string, input map[string]any) (int, map[string]any) {
			data, _ := json.Marshal(input)
			req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
			req.Header.Set("X-Amz-Target", "AWSKendraFrontendService."+op)
			req.Header.Set("Content-Type", "application/x-amz-json-1.1")
			sign(req, "kendra", "us-east-1")
			w := httptest.NewRecorder()
			e.ServeHTTP(w, req)
			var out map[string]any
			_ = json.Unmarshal(w.Body.Bytes(), &out)
			return w.Code, out
		}
		status, created := send(context.Background(), "CreateIndex", map[string]any{"Name": "faults", "RoleArn": "arn:aws:iam::000000000000:role/kendra"})
		if status != 200 {
			t.Fatalf("setup CreateIndex %d %v", status, created)
		}
		index := created["Id"].(string)
		if status, out := send(context.Background(), "BatchPutDocument", map[string]any{"IndexId": index, "Documents": []any{kendraDoc("a", "A", "alpha words"), kendraDoc("b", "", "bravo words")}}); status != 200 {
			t.Fatalf("setup put %d %v", status, out)
		}
		return func(ctx context.Context) error {
			body := map[string]any{}
			for k, v := range input {
				body[k] = v
			}
			if op == "DescribeIndex" {
				body["Id"] = index
			} else {
				body["IndexId"] = index
			}
			if status, out := send(ctx, op, body); status != 200 {
				return errors.New(op + " failed: " + jsonText(out))
			}
			return nil
		}
	}
}

func jsonText(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestKendraWritesAreAtomicUnderStorageFaults(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, db *sql.DB) func(context.Context) error{
		"put":    kendraFaultSetup("BatchPutDocument", map[string]any{"Documents": []any{kendraDoc("a", "A2", "alpha again"), kendraDoc("c", "", "charlie")}}),
		"delete": kendraFaultSetup("BatchDeleteDocument", map[string]any{"DocumentIdList": []any{"a", "b"}}),
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, setup)
			sweepFaultsMode(t, faultRecover, setup)
		})
	}
}

func TestKendraReadsReportStorageFaults(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, db *sql.DB) func(context.Context) error{
		"query":    kendraFaultSetup("Query", map[string]any{"QueryText": "words"}),
		"retrieve": kendraFaultSetup("Retrieve", map[string]any{"QueryText": "words"}),
		"status":   kendraFaultSetup("BatchGetDocumentStatus", map[string]any{"DocumentInfoList": []any{map[string]any{"DocumentId": "a"}, map[string]any{"DocumentId": "z"}}}),
		"describe": kendraFaultSetup("DescribeIndex", map[string]any{}),
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, setup)
			sweepFaultsMode(t, faultAtomic, setup)
		})
	}
}

func TestKendraIndexWithoutStoredStatisticsReportsDocuments(t *testing.T) {
	h := newKendra(t)
	index := h.index("bare")
	expect(t, h.put(index, kendraDoc("a", "", "alpha")), 200, "")
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_remove(document,'$.IndexStatistics') WHERE service='kendra' AND kind='index'`)
	r := h.call("DescribeIndex", map[string]any{"Id": index})
	expect(t, r, 200, "")
	stats := r.body["IndexStatistics"].(map[string]any)
	if stats["TextDocumentStatistics"].(map[string]any)["IndexedTextDocumentsCount"] != json.Number("1") ||
		stats["FaqStatistics"].(map[string]any)["IndexedQuestionAnswersCount"] != json.Number("0") {
		t.Fatalf("statistics %v", stats)
	}
}

func TestKendraDamagedDocumentRowIsAnErrorNotAnAnswer(t *testing.T) {
	h := newKendra(t)
	index := h.index("damaged")
	expect(t, h.put(index, kendraDoc("a", "", "alpha")), 200, "")
	inject(t, h.db, `UPDATE aws_kendra_documents SET seq='damaged'`)
	before := h.state()
	expect(t, h.call("Query", map[string]any{"IndexId": index, "QueryText": "alpha"}), 500, "")
	expect(t, h.call("Retrieve", map[string]any{"IndexId": index, "QueryText": "alpha"}), 500, "")
	if h.state() != before {
		t.Fatal("reading a damaged row changed it")
	}
}
