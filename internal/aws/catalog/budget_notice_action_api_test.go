package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// All budget operations enter through the modeled AWS JSON 1.1 handler. The
// underlying catalog rows and their versioned notification state use SQLite.
type budgetAPI struct {
	*harness
}

func newBudgetAPI(t *testing.T) budgetAPI {
	t.Helper()
	api := budgetAPI{budgetHarness(t)}
	api.exec("INSERT INTO buckets VALUES('exercise','us-east-1','2026-11-01')")
	api.exec("INSERT INTO objects VALUES('exercise','usage','text/plain','tag','2026-11-01',zeroblob(3))")
	expect(t, budgetCall(api.harness, "CreateBudget", map[string]any{"Budget": budgetTestDoc()}), 200, "")
	return api
}

func (a budgetAPI) exec(statement string, args ...any) {
	a.t.Helper()
	if _, err := a.db.Exec(statement, args...); err != nil {
		a.t.Fatal(err)
	}
}

func (a budgetAPI) call(op string, input map[string]any) reply {
	a.t.Helper()
	fields := map[string]any{"BudgetName": "visible"}
	maps.Copy(fields, input)
	return budgetCall(a.harness, op, fields)
}

func (a budgetAPI) ok(op string, input map[string]any) map[string]any {
	a.t.Helper()
	resp := a.call(op, input)
	expect(a.t, resp, 200, "")
	return resp.body
}

func (a budgetAPI) rows() [2]string {
	a.t.Helper()
	var state [2]string
	if err := a.db.QueryRow("SELECT c.document, s.document FROM aws_catalog_resources c JOIN aws_budget_runtime s ON c.arn = s.budget_arn WHERE c.name = 'visible'").Scan(&state[0], &state[1]); err != nil {
		a.t.Fatal(err)
	}
	return state
}

func (a budgetAPI) refuse(op string, input map[string]any, status int, code string) {
	a.t.Helper()
	before := a.rows()
	expect(a.t, a.call(op, input), status, code)
	if after := a.rows(); before != after {
		a.t.Fatalf("%s changed the stored budget or notification/action state after %s", op, code)
	}
}

func (a budgetAPI) notices() []BudgetNotice {
	a.t.Helper()
	events, err := a.engine.BudgetNotices(context.Background(), "simulator-admin", "visible")
	if err != nil {
		a.t.Fatal(err)
	}
	return events
}

func budgetThreshold(n int) map[string]any {
	return map[string]any{"NotificationType": "ACTUAL", "ComparisonOperator": "GREATER_THAN", "ThresholdType": "ABSOLUTE_VALUE", "Threshold": n}
}

func budgetEmail(name string) map[string]any {
	return map[string]any{"SubscriptionType": "EMAIL", "Address": name + "@exercise.test"}
}

func TestBudgetNotificationAndSubscriberNativeLifecycle(t *testing.T) {
	a := newBudgetAPI(t)
	first, second, third := budgetThreshold(4), budgetThreshold(8), budgetThreshold(9)
	alice, bob, claire := budgetEmail("alice"), budgetEmail("bob"), budgetEmail("claire")
	create := func(rule any, recipients ...any) map[string]any {
		return map[string]any{"Notification": rule, "Subscribers": recipients}
	}
	sub := func(rule, who any) map[string]any { return map[string]any{"Notification": rule, "Subscriber": who} }
	replace := func(rule, old, new any) map[string]any {
		return map[string]any{"Notification": rule, "OldSubscriber": old, "NewSubscriber": new}
	}
	a.ok("CreateNotification", create(first, alice))
	a.ok("CreateNotification", create(second, bob))
	a.refuse("CreateNotification", create(first, bob), 400, "DuplicateRecordException")
	a.refuse("CreateNotification", create(third, alice, budgetEmail("ALICE")), 400, "DuplicateRecordException")
	forecast := maps.Clone(third)
	forecast["NotificationType"] = "FORECASTED"
	a.refuse("CreateNotification", create(forecast, alice), 400, "InvalidParameterException")
	invalid := map[string]any{"SubscriptionType": "EMAIL", "Address": "reader@example.com"}
	a.refuse("CreateNotification", create(third, invalid), 400, "InvalidParameterException")
	a.refuse("UpdateNotification", map[string]any{"OldNotification": first, "NewNotification": second}, 400, "DuplicateRecordException")
	a.refuse("UpdateNotification", map[string]any{"OldNotification": first, "NewNotification": forecast}, 400, "InvalidParameterException")
	page := a.ok("DescribeNotificationsForBudget", map[string]any{"MaxResults": 1})
	token := page["NextToken"]
	rule := page["Notifications"].([]any)[0].(map[string]any)
	if token == nil || rule["NotificationState"] != "OK" {
		t.Fatalf("first threshold page = %v", page)
	}
	page = a.ok("DescribeNotificationsForBudget", map[string]any{"NextToken": token})
	if len(page["Notifications"].([]any)) != 1 || page["NextToken"] != nil {
		t.Fatalf("second threshold page = %v", page)
	}
	a.ok("CreateSubscriber", sub(rule, bob)) // Identifier from Describe includes the server-owned state.
	a.refuse("CreateSubscriber", sub(rule, budgetEmail("BOB")), 400, "DuplicateRecordException")
	a.refuse("UpdateSubscriber", replace(rule, alice, bob), 400, "DuplicateRecordException")
	a.refuse("UpdateSubscriber", replace(rule, alice, invalid), 400, "InvalidParameterException")
	a.refuse("DeleteSubscriber", sub(rule, claire), 400, "NotFoundException")
	a.ok("UpdateSubscriber", replace(rule, alice, claire))
	list := a.ok("DescribeSubscribersForNotification", map[string]any{"Notification": first})["Subscribers"].([]any)
	if !reflect.DeepEqual(list, []any{claire, bob}) {
		t.Fatalf("saved recipients = %v", list)
	}
	a.ok("DeleteSubscriber", sub(first, bob))
	a.refuse("DeleteSubscriber", sub(first, claire), 400, "InvalidParameterException")
	a.exec("UPDATE objects SET data=zeroblob(7)")
	update := func() {
		expect(t, budgetCall(a.harness, "UpdateBudget", map[string]any{"NewBudget": budgetTestDoc()}), 200, "")
	}
	update()
	if got := a.notices(); len(got) != 1 || got[0].Bytes != 7 || !slices.Equal(got[0].Recipients, []string{"claire@exercise.test"}) {
		t.Fatalf("actual threshold notice = %+v", got)
	}
	a.refuse("DescribeNotificationsForBudget", map[string]any{"NextToken": token}, 400, "InvalidNextTokenException")
	update()
	a.ok("UpdateNotification", map[string]any{"OldNotification": first, "NewNotification": third})
	a.refuse("DeleteNotification", map[string]any{"Notification": first}, 400, "NotFoundException")
	a.ok("DeleteNotification", map[string]any{"Notification": second})
	a.ok("DeleteNotification", map[string]any{"Notification": third})
	if got := a.ok("DescribeNotificationsForBudget", nil)["Notifications"].([]any); len(got) != 0 || len(a.notices()) != 1 {
		t.Fatalf("threshold cleanup or once-per-period receipt changed: %v", got)
	}
}

func TestBudgetSubscriberAndThresholdQuotas(t *testing.T) {
	a := newBudgetAPI(t)
	first := budgetThreshold(10)
	for i := 0; i < 5; i++ {
		a.ok("CreateNotification", map[string]any{"Notification": budgetThreshold(10 + i), "Subscribers": []any{budgetEmail("reader")}})
	}
	a.refuse("CreateNotification", map[string]any{"Notification": budgetThreshold(15), "Subscribers": []any{budgetEmail("reader")}}, 400, "CreationLimitExceededException")
	for i := 1; i < 10; i++ {
		a.ok("CreateSubscriber", map[string]any{"Notification": first, "Subscriber": budgetEmail(fmt.Sprintf("reader%d", i))})
	}
	a.refuse("CreateSubscriber", map[string]any{"Notification": first, "Subscriber": budgetEmail("overflow")}, 400, "CreationLimitExceededException")
	args := map[string]any{"Notification": first, "MaxResults": 4}
	total := 0
	for {
		page := a.ok("DescribeSubscribersForNotification", args)
		total += len(page["Subscribers"].([]any))
		if page["NextToken"] == nil {
			break
		}
		args["NextToken"] = page["NextToken"]
	}
	if total != 10 {
		t.Fatalf("got %d recipients", total)
	}
	a.ok("DeleteBudget", nil)
	a.refuseMissingBudget(t, "DescribeNotificationsForBudget")
}

func (a budgetAPI) refuseMissingBudget(t *testing.T, op string) {
	t.Helper()
	expect(t, a.call(op, nil), 400, "NotFoundException")
	var rows int
	if err := a.db.QueryRow("SELECT COUNT(*) FROM aws_budget_runtime").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("remaining budget runtime rows = %d, err = %v", rows, err)
	}
}

const planExecution = "arn:aws:iam::000000000000:role/exercise-budgets"
const planPolicy = "arn:aws:iam::000000000000:policy/exercise-reader"

func budgetProposal() map[string]any {
	return map[string]any{
		"ActionType": "APPLY_IAM_POLICY", "ApprovalModel": "MANUAL", "NotificationType": "ACTUAL",
		"ActionThreshold":  map[string]any{"ActionThresholdType": "ABSOLUTE_VALUE", "ActionThresholdValue": 9},
		"Definition":       map[string]any{"IamActionDefinition": map[string]any{"Roles": []string{"student"}, "PolicyArn": planPolicy}},
		"ExecutionRoleArn": planExecution, "Subscribers": []any{budgetEmail("reviewer")},
	}
}

// The catalog accepts an IAM resolver on the active transaction. A separate
// AWS package test covers real IAM object lookup. Here the resolver reads a
// mutable persisted generation so replacement cannot race the budget commit.
func (a budgetAPI) bindGenerations() {
	a.exec("CREATE TABLE fixture_budget_target(execution TEXT, role TEXT, policy TEXT, generation TEXT)")
	a.exec("INSERT INTO fixture_budget_target VALUES(?,?,?,'student-1')", planExecution, "student", planPolicy)
	a.engine.cfg.BudgetActionTargets = func(ctx context.Context, tx *sql.Tx, execution, role, policy string) (BudgetTargetIdentity, error) {
		identity := BudgetTargetIdentity{ExecutionRoleID: "execution-1", PolicyID: "policy-1"}
		err := tx.QueryRowContext(ctx, "SELECT generation FROM fixture_budget_target WHERE execution=? AND role=? AND policy=?", execution, role, policy).Scan(&identity.TargetRoleID)
		if err == sql.ErrNoRows {
			return BudgetTargetIdentity{}, Failure("InvalidParameterException", "Budget target does not exist in this exercise.")
		}
		return identity, err
	}
}

func (a budgetAPI) setPassRole(allow bool) {
	a.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		return func(action, arn string) string {
			if action == "iam:PassRole" && arn == planExecution && !allow {
				return "explicit-deny"
			}
			return "allowed"
		}, nil
	}
}

func TestBudgetManualActionPublishesHistoryWithUsage(t *testing.T) {
	a := newBudgetAPI(t)
	a.bindGenerations()
	a.setPassRole(false)
	a.refuse("CreateBudgetAction", budgetProposal(), 403, "AccessDeniedException")
	a.setPassRole(true)
	created := a.ok("CreateBudgetAction", budgetProposal())
	id := str(created["ActionId"])
	key := map[string]any{"ActionId": id}
	read := func() map[string]any { return a.ok("DescribeBudgetAction", key)["Action"].(map[string]any) }
	history := func() []any { return a.ok("DescribeBudgetActionHistories", key)["ActionHistories"].([]any) }
	if id == "" || read()["Status"] != "STANDBY" || len(history()) != 1 || history()[0].(map[string]any)["EventType"] != "CREATE_ACTION" {
		t.Fatalf("initial proposal = %v", created)
	}
	change := map[string]any{"ActionId": id, "Subscribers": []any{budgetEmail("new-reviewer")}}
	a.setPassRole(false)
	a.refuse("UpdateBudgetAction", change, 403, "AccessDeniedException")
	a.setPassRole(true)
	a.now = a.now.Add(time.Minute)
	updated := a.ok("UpdateBudgetAction", change)
	old := updated["OldAction"].(map[string]any)["Subscribers"]
	newSubscribers := updated["NewAction"].(map[string]any)["Subscribers"]
	if !reflect.DeepEqual(old, []any{budgetEmail("reviewer")}) || !reflect.DeepEqual(newSubscribers, []any{budgetEmail("new-reviewer")}) {
		t.Fatalf("old and new recipients = %v / %v", old, newSubscribers)
	}
	updateBudget := func() reply {
		return budgetCall(a.harness, "UpdateBudget", map[string]any{"NewBudget": budgetTestDoc()})
	}
	a.exec("UPDATE objects SET data=zeroblob(12)")
	a.exec("UPDATE fixture_budget_target SET generation='different-role'")
	before := a.rows()
	expect(t, updateBudget(), 400, "InvalidParameterException")
	a.refuse("UpdateBudgetAction", change, 400, "InvalidParameterException")
	if a.rows() != before || len(a.notices()) != 0 || read()["Status"] != "STANDBY" {
		t.Fatal("same-name replacement changed spend, proposal or notice")
	}
	a.exec("UPDATE fixture_budget_target SET generation='student-1'")
	a.exec("CREATE TRIGGER fail_budget_proposal BEFORE UPDATE ON aws_budget_runtime BEGIN SELECT RAISE(ABORT,'cannot publish proposal'); END")
	expect(t, updateBudget(), 500, "InternalErrorException")
	if a.rows() != before || len(history()) != 2 || len(a.notices()) != 0 {
		t.Fatal("failed publication left a partial financial or action record")
	}
	a.exec("DROP TRIGGER fail_budget_proposal")
	a.now = a.now.Add(time.Minute)
	expect(t, updateBudget(), 200, "")
	expect(t, updateBudget(), 200, "")
	events := a.notices()
	if read()["Status"] != "PENDING" || len(history()) != 3 || len(events) != 1 || events[0].ActionID != id ||
		events[0].Bytes != 12 || !slices.Equal(events[0].Recipients, []string{"new-reviewer@exercise.test"}) {
		t.Fatalf("pending proposal or once-per-period notice = %+v", events)
	}
	hist := history()
	for i, event := range []string{"SYSTEM", "UPDATE_ACTION", "CREATE_ACTION"} {
		if hist[i].(map[string]any)["EventType"] != event {
			t.Fatalf("history in reverse chronological order = %v", hist)
		}
	}
	historyArgs := map[string]any{"ActionId": id, "TimePeriod": map[string]any{"Start": a.now.Add(-time.Minute).Unix(), "End": a.now.Unix()}}
	filtered := a.ok("DescribeBudgetActionHistories", historyArgs)["ActionHistories"].([]any)
	if len(filtered) != 1 || filtered[0].(map[string]any)["EventType"] != "UPDATE_ACTION" {
		t.Fatalf("half-open action history = %v", filtered)
	}
	historyArgs["TimePeriod"] = map[string]any{"Start": a.now.Unix(), "End": a.now.Unix()}
	a.refuse("DescribeBudgetActionHistories", historyArgs, 400, "InvalidParameterException")
	a.exec("UPDATE objects SET data=zeroblob(2)")
	a.now = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	expect(t, updateBudget(), 200, "")
	if read()["Status"] != "STANDBY" || len(history()) != 4 || len(a.notices()) != 1 {
		t.Fatalf("new UTC period: %v", read())
	}
	a.exec("UPDATE objects SET data=zeroblob(10)")
	expect(t, updateBudget(), 200, "")
	if len(a.notices()) != 2 || a.notices()[1].Period != "2026-12" || len(history()) != 5 {
		t.Fatalf("second period should have one proposal receipt: %+v", a.notices())
	}
	out := a.ok("DeleteBudgetAction", key)
	if out["Action"].(map[string]any)["Status"] != "PENDING" || len(a.ok("DescribeBudgetActionsForBudget", nil)["Actions"].([]any)) != 0 {
		t.Fatal("deleted proposal remained reachable")
	}
	a.refuse("DescribeBudgetActionHistories", key, 400, "NotFoundException")
	a.ok("DeleteBudget", nil)
	a.refuseMissingBudget(t, "DescribeBudgetActionsForBudget")
}

func TestBudgetActionRefusesUnsupportedProposalsAndEnforcesQuota(t *testing.T) {
	a := newBudgetAPI(t)
	a.refuse("CreateBudgetAction", budgetProposal(), 400, "InvalidParameterException")
	a.bindGenerations()
	for _, tc := range []struct {
		field string
		value any
	}{
		{"ApprovalModel", "AUTOMATIC"},
		{"Definition", map[string]any{"IamActionDefinition": map[string]any{"Roles": []string{"student", "other"}, "PolicyArn": planPolicy}}},
		{"ActionThreshold", map[string]any{"ActionThresholdType": "ABSOLUTE_VALUE", "ActionThresholdValue": -1}},
		{"Subscribers", []any{map[string]any{"SubscriptionType": "EMAIL", "Address": "external@example.com"}}},
		{"ExecutionRoleArn", "arn:aws:iam::000000000000:role/absent"},
		{"ResourceTags", []any{map[string]any{"Key": "project", "Value": "exercise"}}},
	} {
		input := budgetProposal()
		input[tc.field] = tc.value
		a.refuse("CreateBudgetAction", input, 400, "InvalidParameterException")
	}
	for i := 0; i < 10; i++ {
		a.ok("CreateBudgetAction", budgetProposal())
	}
	a.refuse("CreateBudgetAction", budgetProposal(), 400, "CreationLimitExceededException")
	page := a.ok("DescribeBudgetActionsForBudget", map[string]any{"MaxResults": 9})
	if len(page["Actions"].([]any)) != 9 || page["NextToken"] == nil {
		t.Fatalf("first page of proposals = %v", page)
	}
	last := a.ok("DescribeBudgetActionsForBudget", map[string]any{"NextToken": page["NextToken"]})
	if len(last["Actions"].([]any)) != 1 || last["NextToken"] != nil {
		t.Fatalf("last page of proposals = %v", last)
	}
}

func TestBudgetCancelledOrReplacedProposalDoesNotReachNewOwner(t *testing.T) {
	for _, scenario := range []string{"canceled", "removed", "recreated"} {
		t.Run(scenario, func(t *testing.T) {
			a := newBudgetAPI(t)
			a.bindGenerations()
			base := a.engine.cfg.AuthorizeSnapshot
			entered, release := make(chan struct{}), make(chan struct{})
			var once atomic.Bool
			a.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, principal string) (func(string, string) string, error) {
				if once.CompareAndSwap(false, true) {
					close(entered)
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-release:
					}
				}
				return base(ctx, principal)
			}
			input := budgetProposal()
			input["AccountId"], input["BudgetName"] = "000000000000", "visible"
			raw, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, "POST", "/", bytes.NewReader(raw))
			req.Header.Set("X-Amz-Target", "AWSBudgetServiceGateway.CreateBudgetAction")
			req.Header.Set("Content-Type", "application/x-amz-json-1.1")
			sign(req, "budgets", "us-east-1")
			result := make(chan reply, 1)
			go func() { result <- a.do(req) }()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("proposal never reached admission")
			}
			switch scenario {
			case "canceled":
				before := a.rows()
				cancel()
				if resp := <-result; resp.status < 400 || a.rows() != before {
					t.Fatalf("canceled proposal: %d %s", resp.status, resp.raw)
				}
				close(release)
			case "removed", "recreated":
				a.ok("DeleteBudget", nil)
				if scenario == "recreated" {
					expect(t, budgetCall(a.harness, "CreateBudget", map[string]any{"Budget": budgetTestDoc()}), 200, "")
				}
				close(release)
				expect(t, <-result, 400, "NotFoundException")
				if scenario == "removed" {
					a.refuseMissingBudget(t, "DescribeBudgetActionsForBudget")
					return
				}
			}
			if list := a.ok("DescribeBudgetActionsForBudget", nil)["Actions"].([]any); len(list) != 0 || len(a.notices()) != 0 {
				t.Fatalf("old request published proposal or notice: %v", list)
			}
			if str(a.ok("CreateBudgetAction", budgetProposal())["ActionId"]) == "" {
				t.Fatal("fresh proposal did not succeed")
			}
		})
	}
}

func TestBudgetActionHistoryRetainsNewestHundredAndRejectsDeniedReads(t *testing.T) {
	a := newBudgetAPI(t)
	a.bindGenerations()
	id := str(a.ok("CreateBudgetAction", budgetProposal())["ActionId"])
	key := map[string]any{"ActionId": id}
	budgetARN := "arn:aws:budgets::000000000000:budget/visible"
	actionARN := budgetARN + "/action/" + id
	for _, operation := range []string{"DescribeBudgetAction", "DescribeBudgetActionHistories", "DeleteBudgetAction"} {
		rule := "budgets:" + operation + " " + actionARN
		a.policy.deny[rule] = true
		a.refuse(operation, key, 403, "AccessDeniedException")
		delete(a.policy.deny, rule)
	}
	update := map[string]any{"ActionId": id}
	for i := 1; i <= 101; i++ {
		a.now = a.now.Add(time.Second)
		update["Subscribers"] = []any{budgetEmail(fmt.Sprintf("reviewer%d", i))}
		a.ok("UpdateBudgetAction", update)
	}
	records := a.ok("DescribeBudgetActionHistories", key)["ActionHistories"].([]any)
	if len(records) != 100 {
		t.Fatalf("retained %d changes", len(records))
	}
	for i, payload := range records {
		event := payload.(map[string]any)
		action := event["ActionHistoryDetails"].(map[string]any)["Action"].(map[string]any)
		expected := []any{budgetEmail(fmt.Sprintf("reviewer%d", 101-i))}
		if event["EventType"] != "UPDATE_ACTION" || !reflect.DeepEqual(action["Subscribers"], expected) {
			t.Fatalf("retained snapshot %d = %v", i, event)
		}
	}
	// Approval could actually attach a policy. The local destination stops at
	// the proposal and its review history, including on an explicit execution.
	before := a.rows()
	response := a.call("ExecuteBudgetAction", map[string]any{"ActionId": id, "ExecutionType": "APPROVE_BUDGET_ACTION"})
	if response.code() != "UnknownOperationException" || response.status < 400 || a.rows() != before {
		t.Fatalf("unexpected execution effect: %d %s", response.status, response.raw)
	}
	a.ok("DeleteBudget", nil)
	a.refuseMissingBudget(t, "DescribeBudgetActionsForBudget")
}

func TestBudgetCurrentUsageIsRequiredForNotificationChanges(t *testing.T) {
	a := newBudgetAPI(t)
	a.ok("DeleteBudget", nil)
	doc := budgetTestDoc()
	doc["BudgetType"] = "COST"
	doc["BudgetLimit"] = map[string]any{"Amount": "20", "Unit": "USD"}
	expect(t, budgetCall(a.harness, "CreateBudget", map[string]any{"Budget": doc}), 200, "")
	expect(t, a.call("CreateNotification", map[string]any{"Notification": budgetThreshold(5), "Subscribers": []any{budgetEmail("reader")}}), 400, "InvalidParameterException")
	if events := a.ok("DescribeNotificationsForBudget", nil)["Notifications"].([]any); len(events) != 0 {
		t.Fatal(events)
	}
	a.ok("DeleteBudget", nil)
	a.refuseMissingBudget(t, "DescribeNotificationsForBudget")
}

func TestBudgetOmittedThresholdTypeUsesPublishedPercentage(t *testing.T) {
	a := newBudgetAPI(t)
	rule := map[string]any{"NotificationType": "ACTUAL", "ComparisonOperator": "GREATER_THAN", "Threshold": 50}
	explicit := maps.Clone(rule)
	explicit["ThresholdType"] = "PERCENTAGE"
	recipients := []any{budgetEmail("reviewer")}
	a.ok("CreateNotification", map[string]any{"Notification": rule, "Subscribers": recipients})
	a.refuse("CreateNotification", map[string]any{"Notification": explicit, "Subscribers": recipients}, 400, "DuplicateRecordException")
	for _, test := range []struct {
		bytes    int
		state    string
		receipts int
	}{{10, "OK", 0}, {11, "ALARM", 1}, {9, "OK", 1}, {15, "ALARM", 1}} {
		a.exec("UPDATE objects SET data=zeroblob(?)", test.bytes)
		expect(t, budgetCall(a.harness, "UpdateBudget", map[string]any{"NewBudget": budgetTestDoc()}), 200, "")
		published := a.ok("DescribeNotificationsForBudget", nil)["Notifications"].([]any)[0].(map[string]any)
		if published["ThresholdType"] != "PERCENTAGE" || published["NotificationState"] != test.state || len(a.notices()) != test.receipts {
			t.Fatalf("%d of 20 Bytes: %v, notices = %+v", test.bytes, published, a.notices())
		}
	}
	event := a.notices()[0]
	if event.Bytes != 11 || event.Notification["ThresholdType"] != "PERCENTAGE" {
		t.Fatalf("first strict crossing was not preserved: %+v", event)
	}
	a.ok("DeleteNotification", map[string]any{"Notification": explicit})
}

func TestBudgetLostTargetAndCorruptHistoryReturnNoPartialResult(t *testing.T) {
	a := newBudgetAPI(t)
	a.bindGenerations()
	id := str(a.ok("CreateBudgetAction", budgetProposal())["ActionId"])
	key := map[string]any{"ActionId": id}
	change := map[string]any{"ActionId": id, "Subscribers": []any{budgetEmail("next")}}
	a.exec("DELETE FROM fixture_budget_target")
	a.exec("UPDATE objects SET data=zeroblob(22)")
	before := a.rows()
	expect(t, budgetCall(a.harness, "UpdateBudget", map[string]any{"NewBudget": budgetTestDoc()}), 400, "InvalidParameterException")
	a.refuse("UpdateBudgetAction", change, 400, "InvalidParameterException")
	if a.rows() != before || len(a.notices()) != 0 || len(a.ok("DescribeBudgetActionHistories", key)["ActionHistories"].([]any)) != 1 {
		t.Fatal("missing target changed either the prior measurement or the saved proposal")
	}

	// Restore the same fixture identity to exercise a successful update, then
	// corrupt just the older timestamp. Reading must not expose a partial page.
	a.exec("INSERT INTO fixture_budget_target VALUES(?,?,?,'student-1')", planExecution, "student", planPolicy)
	a.ok("UpdateBudgetAction", change)
	complete := a.rows()
	want := a.ok("DescribeBudgetActionHistories", key)["ActionHistories"].([]any)
	if len(want) != 2 {
		t.Fatal(want)
	}
	a.exec("UPDATE aws_budget_runtime SET document=json_set(document,'$.Actions[0].History[0].Timestamp','damaged')")
	damaged := a.rows()
	result := a.call("DescribeBudgetActionHistories", key)
	expect(t, result, 500, "InternalErrorException")
	if result.body["ActionHistories"] != nil || a.rows() != damaged {
		t.Fatalf("partial history or implicit rewrite on error: %s", result.raw)
	}
	a.exec("UPDATE aws_budget_runtime SET document=?", complete[1])
	got := a.ok("DescribeBudgetActionHistories", key)["ActionHistories"]
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("recovered history differs: %v / %v", got, want)
	}
}
