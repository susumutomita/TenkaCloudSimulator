package catalog

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func budgetHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, budgets)
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		return func(string, string) string { return "allowed" }, nil
	}
	return h
}
func budgetTestDoc() map[string]any {
	return map[string]any{"BudgetName": "visible", "BudgetType": "USAGE", "TimeUnit": "MONTHLY", "BudgetLimit": map[string]any{"Amount": "20", "Unit": "Bytes"}}
}
func budgetCall(h *harness, op string, args map[string]any) reply {
	input := map[string]any{"AccountId": "000000000000"}
	for k, v := range args {
		input[k] = v
	}
	return h.json1("budgets", op, input)
}

func TestBudgetEvaluationUsesPeriodAndObserverTransaction(t *testing.T) {
	h := budgetHarness(t)
	sql := func(stmt string, args ...any) {
		t.Helper()
		if _, err := h.db.Exec(stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	sql("INSERT INTO buckets VALUES('review','us-east-1','2026-11-01')")
	sql("INSERT INTO objects VALUES('review','object','text/plain','tag','2026-11-01',zeroblob(10))")
	rule := map[string]any{"ComparisonOperator": "GREATER_THAN", "NotificationType": "ACTUAL", "ThresholdType": "PERCENTAGE", "Threshold": 50}
	subscriber := map[string]any{"SubscriptionType": "EMAIL", "Address": "local@example.test"}
	doc := budgetTestDoc()
	expect(t, budgetCall(h, "CreateBudget", map[string]any{"Budget": doc, "NotificationsWithSubscribers": []any{map[string]any{"Notification": rule, "Subscribers": []any{subscriber}}}}), 200, "")
	update := func() reply { return budgetCall(h, "UpdateBudget", map[string]any{"NewBudget": doc}) }
	facts := func(bytes int, state string, n int) {
		t.Helper()
		out := budgetCall(h, "DescribeBudget", map[string]any{"BudgetName": "visible"})
		expect(t, out, 200, "")
		actual := out.body["Budget"].(map[string]any)["CalculatedSpend"].(map[string]any)["ActualSpend"].(map[string]any)
		if actual["Amount"] != fmt.Sprint(bytes) || actual["Unit"] != "Bytes" {
			t.Fatalf("actual spend = %v", actual)
		}
		out = budgetCall(h, "DescribeNotificationsForBudget", map[string]any{"BudgetName": "visible"})
		expect(t, out, 200, "")
		r := out.body["Notifications"].([]any)[0].(map[string]any)
		if r["NotificationState"] != state {
			t.Fatalf("threshold = %v", r)
		}
		notices, err := h.engine.BudgetNotices(context.Background(), "simulator-admin", "visible")
		if err != nil || len(notices) != n {
			t.Fatalf("local records = %v %v", notices, err)
		}
	}
	facts(10, "OK", 0)
	sql("UPDATE objects SET data=zeroblob(11)")
	sql("CREATE TRIGGER fail_budget_publish BEFORE UPDATE ON aws_catalog_resources WHEN OLD.kind='budget' BEGIN SELECT RAISE(ABORT,'budget failure');END")
	expect(t, update(), 500, "InternalErrorException")
	facts(10, "OK", 0)
	sql("DROP TRIGGER fail_budget_publish")
	expect(t, update(), 200, "")
	facts(11, "ALARM", 1)
	sql("UPDATE objects SET data=zeroblob(9)")
	expect(t, update(), 200, "")
	facts(9, "OK", 1)
	sql("UPDATE objects SET data=zeroblob(12)")
	expect(t, update(), 200, "")
	facts(12, "ALARM", 1)
	h.now = time.Date(2026, 12, 1, 0, 0, 1, 0, time.UTC)
	facts(12, "ALARM", 1)
	expect(t, update(), 200, "")
	facts(12, "ALARM", 2)
	// An explicit failure of the receipt write rolls back the financial snapshot as well.
	sql("CREATE TRIGGER fail_receipt BEFORE UPDATE ON aws_budget_runtime BEGIN SELECT RAISE(ABORT,'receipt failure');END")
	sql("UPDATE objects SET data=zeroblob(5)")
	expect(t, update(), 500, "InternalErrorException")
	facts(12, "ALARM", 2)
}

func TestBudgetUpdateRejectsRecreatedOwnerDuringAdmission(t *testing.T) {
	h := budgetHarness(t)
	doc := budgetTestDoc()
	create := func() { t.Helper(); expect(t, budgetCall(h, "CreateBudget", map[string]any{"Budget": doc}), 200, "") }
	create()
	seen, release := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	base := h.engine.cfg.AuthorizeSnapshot
	h.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, p string) (func(string, string) string, error) {
		if once.CompareAndSwap(false, true) {
			close(seen)
			<-release
		}
		return base(ctx, p)
	}
	done := make(chan reply, 1)
	go func() { done <- budgetCall(h, "UpdateBudget", map[string]any{"NewBudget": budgetTestDoc()}) }()
	<-seen
	expect(t, budgetCall(h, "DeleteBudget", map[string]any{"BudgetName": "visible"}), 200, "")
	create()
	close(release)
	expect(t, <-done, 400, "NotFoundException")
}

func TestBudgetComparisonIsDecimalAndBoundsExponent(t *testing.T) {
	limit, ok := budgetNumber("12.5")
	if !ok {
		t.Fatal("decimal budget limit rejected")
	}
	rule := map[string]any{"Threshold": "8", "ThresholdType": "PERCENTAGE", "ComparisonOperator": "EQUAL_TO"}
	exact, err := matchesBudgetThreshold(1, limit, rule)
	if !exact || err != nil {
		t.Fatalf("8 percent of 12.5: %v %v", exact, err)
	}
	rule["ComparisonOperator"] = "LESS_THAN"
	below, err := matchesBudgetThreshold(0, limit, rule)
	if !below || err != nil {
		t.Fatal("zero bytes must be below one byte")
	}
	for _, v := range []string{"-1", "NaN", "2e-999999", "1/3"} {
		if _, valid := budgetNumber(v); valid {
			t.Fatalf("accepted %q", v)
		}
	}
}
