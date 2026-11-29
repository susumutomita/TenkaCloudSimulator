package aws

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	driver "github.com/ncruces/go-sqlite3/driver"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const curOutputBucket = "versions-test"
const curSourceBucket = "billing-workload"

type curPublication struct {
	t          *testing.T
	db         *sql.DB
	s3         *S3Store
	api        *catalog.Engine
	identities *core.Identities
	at         time.Time
	definition map[string]any
}

func newCURPublication(t *testing.T) *curPublication {
	t.Helper()
	db, s3 := s3TestState(t)
	return curPublicationWithStore(t, db, s3, 0)
}

func curPublicationWithStore(t *testing.T, db *core.Store, s3 *S3Store, rate int64) *curPublication {
	t.Helper()
	h := &curPublication{t: t, db: db.Database(), s3: s3, identities: core.NewIdentities(db),
		at: time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC),
		definition: map[string]any{
			"ReportName": "hourly", "TimeUnit": "HOURLY", "Format": "textORcsv", "Compression": "GZIP",
			"S3Bucket": curOutputBucket, "S3Region": "us-east-1", "S3Prefix": "local",
			"AdditionalSchemaElements": []string{"RESOURCES"}, "ReportVersioning": "OVERWRITE_REPORT",
		}}
	s3Enable(t, s3, "Enabled")
	if err := s3.Create(curSourceBucket, "us-east-1"); err != nil {
		t.Fatal(err)
	}
	h.put(curSourceBucket, "work", "four")
	config := catalog.Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: core.Administrator, CostExplorerMicrosPerByteDay: rate, Authorize: h.identities.DecisionContext, AuthorizeSnapshot: h.identities.DecisionSnapshot, DeliverCURReport: DeliverCURReport, Now: func() time.Time { return h.at }}
	var err error
	h.api, err = catalog.New(h.db, config, catalog.Services())
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *curPublication) put(bucket, key, data string) S3Version {
	h.t.Helper()
	v, err := h.s3.Put(bucket, key, "text/plain", []byte(data), "", "")
	if err != nil {
		h.t.Fatal(err)
	}
	return v
}
func (h *curPublication) get(key string) S3Version {
	h.t.Helper()
	v, err := h.s3.Get(curOutputBucket, key, "")
	if err != nil {
		h.t.Fatal(err)
	}
	return v
}
func (h *curPublication) call(operation, principal string, input map[string]any, want int) map[string]any {
	h.t.Helper()
	response := h.send(h.t.Context(), "AWSOrigamiServiceGatewayService."+operation, principal, input)
	if response.Code != want {
		h.t.Fatalf("%s: got %d, want %d: %s", operation, response.Code, want, response.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		h.t.Fatal(err)
	}
	return body
}

func (h *curPublication) send(ctx context.Context, target, principal string, input map[string]any) *httptest.ResponseRecorder {
	h.t.Helper()
	data, err := json.Marshal(input)
	if err != nil {
		h.t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, "POST", "/", bytes.NewReader(data))
	// The team HTTP perimeter passes the chosen identity to this native catalog handler.
	req.Header.Set("X-Simulator-Principal", principal)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", target)
	req.Header.Set("X-Simulator-Region", "us-east-1")
	response := httptest.NewRecorder()
	h.api.ServeHTTP(response, req)
	return response
}

func (h *curPublication) modify(principal string, want int) {
	h.t.Helper()
	h.call("ModifyReportDefinition", principal, map[string]any{"ReportName": "hourly", "ReportDefinition": h.definition}, want)
}

func (h *curPublication) records() map[string]any {
	h.t.Helper()
	all, err := h.s3.Versions(curOutputBucket)
	if err != nil {
		h.t.Fatal(err)
	}
	var receipts int
	if err = h.db.QueryRow("SELECT count(*) FROM aws_cur_artifacts").Scan(&receipts); err != nil {
		h.t.Fatal(err)
	}
	rows, err := h.db.Query("SELECT key,content_type,etag,data FROM objects WHERE bucket=? ORDER BY key", curOutputBucket)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	type currentObject struct {
		Key, ContentType, ETag string
		Data                   []byte
	}
	var current []currentObject
	for rows.Next() {
		var v currentObject
		if err = rows.Scan(&v.Key, &v.ContentType, &v.ETag, &v.Data); err != nil {
			h.t.Fatal(err)
		}
		current = append(current, v)
	}
	if err = rows.Err(); err != nil {
		h.t.Fatal(err)
	}
	return map[string]any{"definitions": h.call("DescribeReportDefinitions", core.Administrator, map[string]any{}, 200), "versions": all, "receipts": receipts, "currentObjects": current}
}

func (h *curPublication) assertUnchanged(before map[string]any) {
	h.t.Helper()
	if after := h.records(); !reflect.DeepEqual(before, after) {
		h.t.Fatalf("definition, native output generations or receipts changed after refusal\nbefore: %v\nafter: %v", before, after)
	}
}

func TestCURPublicationHourAndBillingMonthRollover(t *testing.T) {
	h := newCURPublication(t)
	h.call("PutReportDefinition", core.Administrator, map[string]any{"ReportDefinition": h.definition}, 200)
	type period struct{ start, end, key, hour, hourEnd, bytes, compression string }
	read := func(p period) S3Version {
		t.Helper()
		manifest := h.get("local/hourly/" + p.key + "/hourly-Manifest.json")
		var m struct {
			Account, Compression string
			BillingPeriod        map[string]string
			ReportKeys           []string
			Columns              []struct{ Category, Name string }
		}
		if err := json.Unmarshal(manifest.Data, &m); err != nil {
			t.Fatal(err)
		}
		if len(m.ReportKeys) != 1 || m.Compression != p.compression || m.Account != "000000000000" || m.BillingPeriod["start"] != p.start || m.BillingPeriod["end"] != p.end {
			t.Fatalf("unexpected manifest: %+v", m)
		}
		part := h.get(m.ReportKeys[0])
		var r io.ReadCloser
		var err error
		if p.compression == "GZIP" {
			if part.ContentType != "application/gzip" {
				t.Fatal(part.ContentType)
			}
			r, err = gzip.NewReader(bytes.NewReader(part.Data))
		} else {
			if part.ContentType != "application/zip" {
				t.Fatal(part.ContentType)
			}
			z, err := zip.NewReader(bytes.NewReader(part.Data), int64(len(part.Data)))
			if err != nil || len(z.File) != 1 || z.File[0].Name != "hourly-1.csv" {
				t.Fatalf("invalid ZIP member: %v", err)
			}
			r, err = z.File[0].Open()
			if err != nil {
				t.Fatal(err)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		rows, err := csv.NewReader(r).ReadAll()
		if err != nil || len(rows) != 2 || len(m.Columns) != len(rows[0]) {
			t.Fatalf("CSV/manifest mismatch: %v, %v", err, rows)
		}
		got := map[string]string{}
		for i, col := range m.Columns {
			if key := col.Category + "/" + col.Name; key != rows[0][i] {
				t.Fatalf("manifest column %s differs from CSV %s", key, rows[0][i])
			}
			got[rows[0][i]] = rows[1][i]
		}
		want := map[string]string{"bill/BillingPeriodStartDate": p.start, "bill/BillingPeriodEndDate": p.end, "lineItem/UsageStartDate": p.hour, "lineItem/UsageEndDate": p.hourEnd, "lineItem/UsageAmount": p.bytes, "lineItem/UsageAccountId": m.Account, "lineItem/ResourceId": "arn:aws:s3:::" + curSourceBucket, "pricing/unit": "Bytes"}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s=%q; want %q", k, got[k], v)
			}
		}
		return manifest
	}
	dec := period{"2026-12-01T00:00:00Z", "2027-01-01T00:00:00Z", "20261201-20270101", "2026-12-31T23:00:00Z", "2027-01-01T00:00:00Z", "4", "GZIP"}
	old := read(dec)
	h.put(curSourceBucket, "work", "twelve bytes")
	h.at = h.at.Add(time.Second)
	h.definition["Compression"] = "ZIP"
	h.modify(core.Administrator, 200)
	read(period{"2027-01-01T00:00:00Z", "2027-02-01T00:00:00Z", "20270101-20270201", "2027-01-01T00:00:00Z", "2027-01-01T01:00:00Z", "12", "ZIP"})
	if read(dec).Sequence != old.Sequence {
		t.Fatal("publishing January changed December's manifest")
	}
}

func TestCURPublicationRefusalsPreserveVersionsAndDefinition(t *testing.T) {
	h := newCURPublication(t)
	h.at = time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	h.call("PutReportDefinition", core.Administrator, map[string]any{"ReportDefinition": h.definition}, 200)
	h.put(curSourceBucket, "work", "changed after first publication")
	h.at = h.at.Add(time.Hour)
	h.definition["TimeUnit"] = "DAILY"
	before := h.records()
	manifest := "local/hourly/20261201-20270101/hourly-Manifest.json"

	for _, deny := range []core.Statement{
		{Effect: "Deny", Action: core.StringList{"s3:ListBucket"}, Resource: core.StringList{"arn:aws:s3:::" + curSourceBucket}},
		{Effect: "Deny", Action: core.StringList{"s3:PutObject"}, Resource: core.StringList{"arn:aws:s3:::" + curOutputBucket + "/" + manifest}},
	} {
		allow := core.Statement{Effect: "Allow", Action: core.StringList{"*"}, Resource: core.StringList{"*"}}
		if err := h.identities.Set("billing-operator", core.Policy{Version: "2012-10-17", Statement: core.Statements{allow, deny}}); err != nil {
			t.Fatal(err)
		}
		h.modify("billing-operator", 403)
		h.assertUnchanged(before)
	}

	// A deferred foreign key moves the final failure all the way to COMMIT.
	if _, err := h.db.Exec(`CREATE TABLE cur_test_commit_guard (
		version_seq INTEGER REFERENCES aws_s3_versions(seq) DEFERRABLE INITIALLY DEFERRED)`); err != nil {
		t.Fatal(err)
	}
	// The distinct failures occur after the CSV write and exercise rollback of
	// the definition, native S3 history, and ownership links in one transaction.
	for _, tc := range []struct{ name, trigger string }{
		{"deferred commit failure", "AFTER INSERT ON aws_cur_artifacts WHEN NEW.key LIKE '%-Manifest.json' BEGIN INSERT INTO cur_test_commit_guard VALUES (-1); END"},
		{"receipt insertion fails", "BEFORE INSERT ON aws_cur_artifacts WHEN NEW.key LIKE '%-Manifest.json' BEGIN SELECT RAISE(ABORT,'ownership write failed'); END"},
		{"receipt not acknowledged", "BEFORE INSERT ON aws_cur_artifacts WHEN NEW.key LIKE '%-Manifest.json' BEGIN SELECT RAISE(IGNORE); END"},
		{"projection changed after publication", "AFTER INSERT ON aws_cur_artifacts WHEN NEW.key LIKE '%-Manifest.json' BEGIN UPDATE objects SET data=x'00' WHERE bucket=NEW.bucket AND key=NEW.key; END"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := h.db.Exec("CREATE TRIGGER cur_publication_fault " + tc.trigger); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := h.db.Exec("DROP TRIGGER cur_publication_fault"); err != nil {
					t.Error(err)
				}
			})
			child := *h
			child.t = t
			child.modify(core.Administrator, 500)
			child.assertUnchanged(before)
		})
	}
	h.modify(core.Administrator, 200)
	current := h.get(manifest)
	foreign := h.put(curOutputBucket, manifest, "ordinary object at same key")
	before = h.records()
	h.modify(core.Administrator, 400)
	h.assertUnchanged(before)
	if v := h.get(manifest); v.ID != foreign.ID || string(v.Data) != "ordinary object at same key" {
		t.Fatal("foreign generation replaced")
	}
	if _, err := h.s3.Delete(curOutputBucket, manifest, foreign.ID); err != nil {
		t.Fatal(err)
	}
	marker, err := h.s3.Delete(curOutputBucket, manifest, "")
	if err != nil || !marker.Marker {
		t.Fatal(marker, err)
	}
	before = h.records()
	h.modify(core.Administrator, 400)
	h.assertUnchanged(before)
	if _, err = h.s3.Delete(curOutputBucket, manifest, marker.ID); err != nil {
		t.Fatal(err)
	}
	if h.get(manifest).Sequence != current.Sequence {
		t.Fatal("removing mask did not restore owned generation")
	}
	h.call("DeleteReportDefinition", core.Administrator, map[string]any{"ReportName": "hourly"}, 200)
	before = h.records()
	h.call("PutReportDefinition", core.Administrator, map[string]any{"ReportDefinition": h.definition}, 400)
	h.assertUnchanged(before)
}

// Keep the request's Done and Err observable immediately, while delaying the
// asynchronous notification database/sql uses for its derived transaction.
type billingCommitContext struct {
	context.Context
	request context.Context
	gate    <-chan struct{}
}

func (c billingCommitContext) Done() <-chan struct{} { return c.request.Done() }
func (c billingCommitContext) Err() error            { return c.request.Err() }
func (c billingCommitContext) AfterFunc(fn func()) func() bool {
	return context.AfterFunc(c.request, func() { <-c.gate; fn() })
}

// Return every retained operand, including destination version IDs, content,
// monthly notifications and the sampled rate and bytes, in stable order.
func billingCommitRows(t *testing.T, db *sql.DB) map[string][]string {
	t.Helper()
	state := map[string][]string{}
	for name, query := range map[string]string{
		"resources":    "SELECT json_array(service,arn,seq,generation,document,tags) FROM aws_catalog_resources ORDER BY service,arn",
		"budgets":      "SELECT json_array(budget_arn,budget_seq,document) FROM aws_budget_runtime ORDER BY budget_arn",
		"observations": "SELECT json_array(observed,rate,buckets) FROM aws_ce_observations ORDER BY observed",
		"outputs":      "SELECT json_array(key,version,seq,etag,hex(data)) FROM aws_s3_versions WHERE bucket='versions-test' ORDER BY key,seq",
		"receipts":     "SELECT json_array(bucket,key,definition_seq,version_seq) FROM aws_cur_artifacts ORDER BY bucket,key,version_seq",
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var value string
			if err := rows.Scan(&value); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			state[name] = append(state[name], value)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	return state
}

func TestBillingRequestCanceledAfterFinalSQLStatement(t *testing.T) {
	const cur = "AWSOrigamiServiceGatewayService."
	const budgets = "AWSBudgetServiceGateway."
	for _, op := range []string{"PutReportDefinition", "ModifyReportDefinition", "CreateBudget", "UpdateBudget"} {
		t.Run(op, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.sqlite")
			store, err := core.New(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			s3, err := NewS3Store(store.Database())
			if err != nil {
				t.Fatal(err)
			}
			if err = s3.Create(curOutputBucket, "us-east-1"); err != nil {
				t.Fatal(err)
			}
			h := curPublicationWithStore(t, store, s3, 1111)
			h.at = time.Date(2026, 3, 14, 12, 0, 0, 0, time.UTC)
			// A prior CUR delivery makes loss or replacement of earlier data observable.
			h.definition["ReportName"] = "previous"
			h.call("PutReportDefinition", core.Administrator, map[string]any{"ReportDefinition": h.definition}, 200)
			h.definition["ReportName"] = "hourly"
			h.at = h.at.AddDate(0, 0, 1)
			reportInput := map[string]any{"ReportDefinition": h.definition}
			budget := map[string]any{"BudgetName": "usage", "BudgetType": "USAGE", "TimeUnit": "MONTHLY", "BudgetLimit": map[string]string{"Amount": "20", "Unit": "Bytes"}}
			createBudget := map[string]any{"AccountId": "000000000000", "Budget": budget, "NotificationsWithSubscribers": []any{map[string]any{
				"Notification": map[string]any{"ComparisonOperator": "GREATER_THAN", "NotificationType": "ACTUAL", "Threshold": 50},
				"Subscribers":  []any{map[string]any{"SubscriptionType": "EMAIL", "Address": "usage@example.test"}},
			}}}
			isCUR := strings.HasSuffix(op, "ReportDefinition")
			target, input := cur+op, reportInput
			switch op {
			case "ModifyReportDefinition":
				h.call("PutReportDefinition", core.Administrator, reportInput, 200)
				reportInput["ReportName"] = "hourly"
			case "CreateBudget":
				target, input = budgets+op, createBudget
			case "UpdateBudget":
				created := h.send(t.Context(), budgets+"CreateBudget", core.Administrator, createBudget)
				if created.Code != 200 {
					t.Fatal(created.Body)
				}
				target, input = budgets+op, map[string]any{"AccountId": "000000000000", "NewBudget": budget}
			}
			h.at = h.at.Add(time.Second)
			h.put(curSourceBucket, "work", "twelve bytes")
			before := billingCommitRows(t, h.db)
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			defer release()
			ctx := billingCommitContext{Context: context.Background(), request: parent, gate: gate}
			fired := 0
			conn, err := h.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			err = conn.Raw(func(raw any) error {
				return raw.(driver.Conn).Raw().Trace(sqlite3.TRACE_PROFILE, func(_ sqlite3.TraceEvent, statement, _ any) error {
					sql := statement.(*sqlite3.Stmt).SQL()
					last := strings.HasPrefix(sql, "UPDATE aws_catalog_resources SET document=?, tags=?, generation=generation+1")
					if isCUR {
						last = strings.Contains(sql, "WHERE service='cur' AND arn=? AND seq=? AND generation=? AND document=? AND tags=?")
					}
					if fired == 0 && last {
						fired++
						cancel()
					}
					return nil
				})
			})
			closeErr := conn.Close()
			if err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			response := h.send(ctx, target, core.Administrator, input)
			release()
			if fired != 1 || ctx.Err() != context.Canceled || response.Code < 400 {
				t.Errorf("%s failed to refuse the interrupted publication: witness=%d err=%v HTTP=%d", op, fired, ctx.Err(), response.Code)
			}
			// Read the on-disk transaction from a fresh connection. The original
			// harness makes the identical request again using a live request context.
			reader, err := core.New(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			if !reflect.DeepEqual(before, billingCommitRows(t, reader.Database())) {
				t.Fatal("canceled publication changed retained billing or S3 state")
			}
			if retry := h.send(t.Context(), target, core.Administrator, input); retry.Code != 200 {
				t.Fatalf("retry HTTP %d: %s", retry.Code, retry.Body)
			}
			after := billingCommitRows(t, reader.Database())
			if isCUR {
				if len(after["observations"]) != len(before["observations"])+1 || len(after["outputs"]) != len(before["outputs"])+2 || len(after["receipts"]) != len(before["receipts"])+2 {
					t.Fatalf("retry observations %d -> %d, object versions %d -> %d, owned receipts %d -> %d", len(before["observations"]), len(after["observations"]), len(before["outputs"]), len(after["outputs"]), len(before["receipts"]), len(after["receipts"]))
				}
				return
			}
			notices, err := h.api.BudgetNotices(t.Context(), core.Administrator, "usage")
			if err != nil || len(notices) != 1 || notices[0].Bytes != 12 || !reflect.DeepEqual(notices[0].Recipients, []string{"usage@example.test"}) {
				t.Fatalf("retry monthly budget receipt: %+v, %v", notices, err)
			}
			if reflect.DeepEqual(before["budgets"], after["budgets"]) || !reflect.DeepEqual(before["outputs"], after["outputs"]) || !reflect.DeepEqual(before["observations"], after["observations"]) {
				t.Fatal("budget retry did not isolate its measurement and receipt")
			}
		})
	}
}
