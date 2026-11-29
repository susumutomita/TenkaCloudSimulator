package catalog

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Use the same SQLite file as the HTTP catalog and the native object storage API.
func budgetObservationStore(t *testing.T, h *harness) *core.Store {
	t.Helper()
	var path string
	if err := h.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	store, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func budgetObservationObject(t *testing.T, store *core.Store, bucket, key, content string) {
	t.Helper()
	got, err := store.Put(bucket, key, "text/plain", []byte(content), "", "")
	if err != nil || got.Size != len(content) {
		t.Fatalf("put %s/%s: size %d, error %v", bucket, key, got.Size, err)
	}
}

func budgetObservationRule(comparison string, threshold int, recipient string) map[string]any {
	return map[string]any{
		"Notification": map[string]any{"NotificationType": "ACTUAL", "ComparisonOperator": comparison, "Threshold": threshold, "ThresholdType": "ABSOLUTE_VALUE"},
		"Subscribers":  []any{map[string]any{"SubscriptionType": "EMAIL", "Address": recipient}},
	}
}

func budgetObservationRead(t *testing.T, h *harness, name string) map[string]any {
	t.Helper()
	out := budgetCall(h, "DescribeBudget", map[string]any{"BudgetName": name})
	expect(t, out, 200, "")
	return out.body["Budget"].(map[string]any)
}

func budgetObservationAssert(t *testing.T, h *harness, name string, bytes int, noticeCount int) []BudgetNotice {
	t.Helper()
	actual := budgetObservationRead(t, h, name)["CalculatedSpend"].(map[string]any)["ActualSpend"].(map[string]any)
	if actual["Amount"] != strconv.Itoa(bytes) || actual["Unit"] != "Bytes" {
		t.Fatalf("%s: actual spend = %v, want %d Bytes", name, actual, bytes)
	}
	notices, err := h.engine.BudgetNotices(context.Background(), "simulator-admin", name)
	if err != nil || notices == nil || len(notices) != noticeCount {
		t.Fatalf("%s: receipts = %v, error %v, want %d", name, notices, err, noticeCount)
	}
	return notices
}

func TestBudgetObservationBoundariesAndRestart(t *testing.T) {
	h := budgetHarness(t)
	store := budgetObservationStore(t, h)
	for bucket, region := range map[string]string{"meter-east": "us-east-1", "meter-west": "ap-northeast-1", "meter-empty": "us-east-1"} {
		if err := store.Create(bucket, region); err != nil {
			t.Fatal(err)
		}
	}
	budgetObservationObject(t, store, "meter-east", "report.txt", "data")
	budgetObservationObject(t, store, "meter-east", "other.txt", "六")
	budgetObservationObject(t, store, "meter-west", "extra.txt", "xyz")
	start := time.Date(2026, 11, 30, 23, 59, 59, 0, time.UTC)
	end := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	doc := budgetTestDoc()
	doc["TimePeriod"] = map[string]any{"Start": start.Unix(), "End": end.Unix()}
	doc["CostFilters"] = map[string]any{"Region": []string{"us-east-1"}, "UsageType": []string{"LocalS3CurrentBytes"}, "Service": []string{"Amazon Simple Storage Service"}}
	eastRule := budgetObservationRule("EQUAL_TO", 7, "equal@example.test")
	otherRule := budgetObservationRule("GREATER_THAN", 7, "all@example.test")
	create := func() reply {
		return budgetCall(h, "CreateBudget", map[string]any{"Budget": doc, "NotificationsWithSubscribers": []any{eastRule}})
	}
	update := func(doc map[string]any) reply { return budgetCall(h, "UpdateBudget", map[string]any{"NewBudget": doc}) }
	h.now = start.Add(-time.Nanosecond)
	expect(t, create(), 400, "InvalidParameterException")
	expect(t, budgetCall(h, "DescribeBudget", map[string]any{"BudgetName": "visible"}), 400, "NotFoundException")
	h.now = start
	expect(t, create(), 200, "")
	otherDoc := budgetTestDoc()
	otherDoc["BudgetName"] = "all-regions"
	expect(t, budgetCall(h, "CreateBudget", map[string]any{"Budget": otherDoc, "NotificationsWithSubscribers": []any{otherRule}}), 200, "")
	assertNotice := func(n BudgetNotice, id int64, measured int64, period, recipient string, when time.Time) {
		t.Helper()
		if n.ID != id || n.Bytes != measured || n.Period != period || n.At != when.Format(time.RFC3339Nano) || !slices.Equal(n.Recipients, []string{recipient}) || n.ActionID != "" {
			t.Fatalf("receipt %+v, want id %d, %d bytes, %s, %s, %v", n, id, measured, period, recipient, when)
		}
	}
	assertNotice(budgetObservationAssert(t, h, "visible", 7, 1)[0], 1, 7, "2026-11", "equal@example.test", start)
	assertNotice(budgetObservationAssert(t, h, "all-regions", 10, 1)[0], 1, 10, "2026-11", "all@example.test", start)
	// Both subscriptions clear and re-cross within November. Only their alarms change.
	budgetObservationObject(t, store, "meter-east", "report.txt", "")
	for _, d := range []map[string]any{doc, otherDoc} {
		expect(t, update(d), 200, "")
	}
	budgetObservationAssert(t, h, "visible", 3, 1)
	budgetObservationAssert(t, h, "all-regions", 6, 1)
	budgetObservationObject(t, store, "meter-east", "report.txt", "data")
	for _, d := range []map[string]any{doc, otherDoc} {
		expect(t, update(d), 200, "")
	}
	budgetObservationAssert(t, h, "visible", 7, 1)
	budgetObservationAssert(t, h, "all-regions", 10, 1)
	// Close the catalog connection, reopen the same file, and observe the next UTC month.
	cfg := h.engine.cfg
	if err := h.db.Close(); err != nil {
		t.Fatal(err)
	}
	h.db = store.Database()
	var err error
	h.engine, err = New(h.db, cfg, []*Service{budgets})
	if err != nil {
		t.Fatal(err)
	}
	h.now = start.Add(time.Second)
	budgetObservationAssert(t, h, "visible", 7, 1)
	for _, d := range []map[string]any{doc, otherDoc} {
		expect(t, update(d), 200, "")
	}
	assertNotice(budgetObservationAssert(t, h, "visible", 7, 2)[1], 2, 7, "2026-12", "equal@example.test", h.now)
	assertNotice(budgetObservationAssert(t, h, "all-regions", 10, 2)[1], 2, 10, "2026-12", "all@example.test", h.now)
	h.now = end
	budgetObservationObject(t, store, "meter-east", "report.txt", "exceed")
	expect(t, update(doc), 400, "InvalidParameterException")
	budgetObservationAssert(t, h, "visible", 7, 2)
	expect(t, budgetCall(h, "DeleteBudget", map[string]any{"BudgetName": "visible"}), 200, "")
	newDoc := budgetTestDoc()
	expect(t, budgetCall(h, "CreateBudget", map[string]any{"Budget": newDoc}), 200, "")
	budgetObservationAssert(t, h, "visible", 12, 0)
	budgetObservationAssert(t, h, "all-regions", 10, 2)
}

func TestBudgetObservationEligibilityAndFailedInlineRules(t *testing.T) {
	h := budgetHarness(t)
	rejected := func(doc map[string]any, children []any, code string) {
		t.Helper()
		expect(t, budgetCall(h, "CreateBudget", map[string]any{"Budget": doc, "NotificationsWithSubscribers": children}), 400, code)
		expect(t, budgetCall(h, "DescribeBudget", map[string]any{"BudgetName": "visible"}), 400, "NotFoundException")
	}
	rule := budgetObservationRule("EQUAL_TO", 0, "local@example.test")
	for _, tc := range []struct {
		name  string
		field string
		value any
	}{
		{"other usage type", "CostFilters", map[string]any{"UsageType": []string{"BytesHour"}}},
		{"other service", "CostFilters", map[string]any{"Service": []string{"Amazon EC2"}}},
		{"unmeasured dimension", "CostFilters", map[string]any{"LinkedAccount": []string{"000000000000"}}},
		{"empty selector", "CostFilters", map[string]any{"Region": []string{}}},
		{"cost type modifiers", "CostTypes", map[string]any{"IncludeTax": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := budgetTestDoc()
			doc[tc.field] = tc.value
			rejected(doc, []any{rule}, "InvalidParameterException")
			expect(t, budgetCall(h, "CreateBudget", map[string]any{"Budget": doc}), 200, "")
			if _, present := budgetObservationRead(t, h, "visible")["CalculatedSpend"]; present {
				t.Fatal("unmeasured configuration exposes spend")
			}
			expect(t, budgetCall(h, "DeleteBudget", map[string]any{"BudgetName": "visible"}), 200, "")
		})
	}
	for _, amount := range []string{"0", strings.Repeat("1", 33)} {
		doc := budgetTestDoc()
		doc["BudgetLimit"] = map[string]any{"Amount": amount, "Unit": "Bytes"}
		rejected(doc, []any{rule}, "InvalidParameterException")
	}
	rejected(budgetTestDoc(), []any{rule, rule}, "DuplicateRecordException")
	expect(t, budgetCall(h, "CreateBudget", map[string]any{"Budget": budgetTestDoc(), "NotificationsWithSubscribers": []any{rule}}), 200, "")
	budgetObservationAssert(t, h, "visible", 0, 1)
}

func TestBudgetObservationIAMAndStorageFailureAtomicity(t *testing.T) {
	h := budgetHarness(t)
	store := budgetObservationStore(t, h)
	for _, bucket := range []string{"meter-first", "meter-second"} {
		if err := store.Create(bucket, "us-east-1"); err != nil {
			t.Fatal(err)
		}
		budgetObservationObject(t, store, bucket, "a", "ij")
	}
	doc := budgetTestDoc()
	rule := budgetObservationRule("GREATER_THAN", 5, "local@example.test")
	expect(t, budgetCall(h, "CreateBudget", map[string]any{"Budget": doc, "NotificationsWithSubscribers": []any{rule}}), 200, "")
	budgetObservationObject(t, store, "meter-second", "a", "updated")
	update := func() reply { return budgetCall(h, "UpdateBudget", map[string]any{"NewBudget": doc}) }
	allowedSnapshot := h.engine.cfg.AuthorizeSnapshot
	for _, denied := range []string{"s3:ListAllMyBuckets *", "s3:ListBucket arn:aws:s3:::meter-second"} {
		var calls []string
		h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
			return func(action, resource string) string {
				key := action + " " + resource
				calls = append(calls, key)
				if key == denied {
					return "explicit-deny"
				}
				return "allowed"
			}, nil
		}
		res := update()
		if res.status != 403 || res.code() != "AccessDeniedException" || !slices.Contains(calls, denied) {
			t.Fatalf("denial %s returned %s; policy calls %v", denied, res.raw, calls)
		}
		budgetObservationAssert(t, h, "visible", 4, 0)
	}
	h.engine.cfg.AuthorizeSnapshot = nil
	expect(t, update(), 500, "InternalErrorException")
	h.engine.cfg.AuthorizeSnapshot = allowedSnapshot
	budgetObservationAssert(t, h, "visible", 4, 0)
	inject(t, h.db, "ALTER TABLE objects RENAME TO offline_objects")
	expect(t, update(), 500, "InternalErrorException")
	inject(t, h.db, "ALTER TABLE offline_objects RENAME TO objects")
	budgetObservationAssert(t, h, "visible", 4, 0)
	inject(t, h.db, "CREATE TABLE meter_commit_parent(id INTEGER PRIMARY KEY)", "CREATE TABLE meter_commit_guard(id INTEGER REFERENCES meter_commit_parent(id) DEFERRABLE INITIALLY DEFERRED)", "CREATE TRIGGER meter_commit_fault AFTER UPDATE ON aws_budget_runtime BEGIN INSERT INTO meter_commit_guard VALUES(7); END")
	expect(t, update(), 500, "InternalErrorException")
	budgetObservationAssert(t, h, "visible", 4, 0)
	inject(t, h.db, "DROP TRIGGER meter_commit_fault")
	expect(t, update(), 200, "")
	budgetObservationAssert(t, h, "visible", 9, 1)
}

func TestBudgetObservationReceiptsRejectUnauthorizedOrUnreadableState(t *testing.T) {
	h := budgetHarness(t)
	call := func(ctx context.Context, name string) ([]BudgetNotice, error) {
		return h.engine.BudgetNotices(ctx, "simulator-admin", name)
	}
	assertError := func(name, code string) {
		t.Helper()
		rows, err := call(context.Background(), name)
		var remote *core.Error
		if rows != nil || !errors.As(err, &remote) || remote.Code != code {
			t.Fatalf("read %q = %v, %v; want %s", name, rows, err, code)
		}
	}
	assertError("unknown", "NotFoundException")
	for _, name := range []string{"", strings.Repeat("a", 101), "owner:other", "budget/action/id"} {
		assertError(name, "InvalidParameterException")
	}
	h.policy.deny["budgets:ViewBudget arn:aws:budgets::000000000000:budget/unknown"] = true
	assertError("unknown", "AccessDeniedException")
	want := errors.New("policy snapshot unavailable")
	h.policy.err = want
	if rows, err := call(context.Background(), "visible"); rows != nil || !errors.Is(err, want) {
		t.Fatalf("authorization failure returned %v,%v", rows, err)
	}
	h.policy.err = nil
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if rows, err := call(canceled, "visible"); rows != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled receipt read returned %v,%v", rows, err)
	}
	doc := budgetTestDoc()
	expect(t, budgetCall(h, "CreateBudget", map[string]any{"Budget": doc}), 200, "")
	var original string
	var generation int
	if err := h.db.QueryRow("SELECT document,budget_seq FROM aws_budget_runtime").Scan(&original, &generation); err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"UPDATE aws_budget_runtime SET budget_seq=budget_seq+1", "UPDATE aws_budget_runtime SET document='broken-json'"} {
		inject(t, h.db, change)
		if rows, err := call(context.Background(), "visible"); rows != nil || err == nil {
			t.Fatalf("damaged receipt state returned %v,%v", rows, err)
		}
		expect(t, budgetCall(h, "UpdateBudget", map[string]any{"NewBudget": doc}), 500, "InternalErrorException")
		if _, err := h.db.Exec("UPDATE aws_budget_runtime SET document=?,budget_seq=?", original, generation); err != nil {
			t.Fatal(err)
		}
		budgetObservationAssert(t, h, "visible", 0, 0)
	}
	inject(t, h.db, "ALTER TABLE aws_budget_runtime RENAME TO unreadable_budget_runtime")
	if rows, err := call(context.Background(), "visible"); rows != nil || err == nil {
		t.Fatalf("unavailable receipt table returned %v,%v", rows, err)
	}
	expect(t, budgetCall(h, "UpdateBudget", map[string]any{"NewBudget": doc}), 500, "InternalErrorException")
	inject(t, h.db, "ALTER TABLE unreadable_budget_runtime RENAME TO aws_budget_runtime")
	budgetObservationAssert(t, h, "visible", 0, 0)
}

// On an upgraded or damaged database, a failed observation must preserve the
// old document, receipts and owner identity until an explicit repair and retry.
func TestBudgetObservationPreservesUnreadableDefinitions(t *testing.T) {
	h := budgetHarness(t)
	doc := budgetTestDoc()
	rule := budgetObservationRule("GREATER_THAN", 2, "local@example.test")
	expect(t, budgetCall(h, "CreateBudget", map[string]any{"Budget": doc, "NotificationsWithSubscribers": []any{rule}}), 200, "")
	readSaved := func() (document, runtime string) {
		t.Helper()
		if err := h.db.QueryRow("SELECT r.document,b.document FROM aws_catalog_resources r JOIN aws_budget_runtime b ON r.arn=b.budget_arn").Scan(&document, &runtime); err != nil {
			t.Fatal(err)
		}
		return document, runtime
	}
	original, initialRuntime := readSaved()
	repair := func() {
		t.Helper()
		if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=?", original); err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.Exec("UPDATE aws_budget_runtime SET document=?", initialRuntime); err != nil {
			t.Fatal(err)
		}
	}
	update := func() reply { return budgetCall(h, "UpdateBudget", map[string]any{"NewBudget": doc}) }
	for _, change := range []string{
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.TimePeriod.Start','invalid-date')",
		"UPDATE aws_budget_runtime SET document=json_set(document,'$.Notifications[0].Rule.Threshold','invalid-threshold')",
		"UPDATE aws_budget_runtime SET document=json_set(document,'$.Notifications[0].Rule.ComparisonOperator','unknown-comparison')",
	} {
		inject(t, h.db, change)
		beforeDoc, beforeState := readSaved()
		expect(t, update(), 400, "InvalidParameterException")
		afterDoc, afterState := readSaved()
		if beforeDoc != afterDoc || beforeState != afterState {
			t.Fatal("failed observation rewrote stored data")
		}
		repair()
	}
	// A repair between the initial owner lookup and the transaction does not
	// give an in-flight request authority over its previously unreadable owner.
	inject(t, h.db, "UPDATE aws_catalog_resources SET document='invalid-json'")
	if rows, err := h.engine.BudgetNotices(context.Background(), "simulator-admin", "visible"); rows != nil || err == nil {
		t.Fatalf("corrupt owner returned %v,%v", rows, err)
	}
	allowed := h.engine.cfg.AuthorizeSnapshot
	h.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, principal string) (func(string, string) string, error) {
		repair()
		return allowed(ctx, principal)
	}
	expect(t, update(), 500, "InternalErrorException")
	h.engine.cfg.AuthorizeSnapshot = allowed
	if d, r := readSaved(); d != original || r != initialRuntime {
		t.Fatal("initially unreadable owner accepted an in-flight observation")
	}
	expect(t, update(), 200, "")
	budgetObservationAssert(t, h, "visible", 0, 0)
}

func TestBudgetObservationReceiptWindow(t *testing.T) {
	h := budgetHarness(t)
	doc := budgetTestDoc()
	rules := []any{}
	for i := 1; i <= 5; i++ {
		rules = append(rules, budgetObservationRule("LESS_THAN", i, "threshold"+strconv.Itoa(i)+"@example.test"))
	}
	expect(t, budgetCall(h, "CreateBudget", map[string]any{"Budget": doc, "NotificationsWithSubscribers": rules}), 200, "")
	start := h.now
	for month := 1; month <= 20; month++ {
		h.now = start.AddDate(0, month, 0)
		expect(t, budgetCall(h, "UpdateBudget", map[string]any{"NewBudget": doc}), 200, "")
	}
	notices := budgetObservationAssert(t, h, "visible", 0, 100)
	for i, n := range notices {
		id := int64(i + 6)
		wantPeriod := start.AddDate(0, i/5+1, 0).Format("2006-01")
		if n.ID != id || n.Period != wantPeriod || len(n.Recipients) != 1 || n.Recipients[0] != "threshold"+strconv.Itoa(i%5+1)+"@example.test" {
			t.Fatalf("receipt %d: %+v", id, n)
		}
	}
}
