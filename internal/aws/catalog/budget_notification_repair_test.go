package catalog

import (
	"context"
	"reflect"
	"testing"
)

// Change one stored field at a time after creating actual rules, receipts and
// proposal history. Capture the damaged bytes, then verify that failed writes
// neither repair them implicitly nor publish any part of a new evaluation.
func TestBudgetNotificationRepairAllowsExplicitRetry(t *testing.T) {
	a := newBudgetAPI(t)
	a.bindGenerations()
	action := a.ok("CreateBudgetAction", budgetProposal())["ActionId"]
	key := map[string]any{"ActionId": action}
	first, second := budgetThreshold(1), budgetThreshold(20)
	for _, rule := range []map[string]any{first, second} {
		a.ok("CreateNotification", map[string]any{"Notification": rule, "Subscribers": []any{budgetEmail("owner")}})
	}
	history := a.ok("DescribeBudgetActionHistories", key)["ActionHistories"]
	notices := a.notices()
	if len(history.([]any)) != 1 || len(notices) != 1 || notices[0].Bytes != 3 {
		t.Fatalf("initial history %v and receipts %v", history, notices)
	}
	saved := a.rows()
	restore := func() {
		a.exec("UPDATE aws_catalog_resources SET document=? WHERE kind='budget'", saved[0])
		a.exec("UPDATE aws_budget_runtime SET document=?", saved[1])
	}
	change := map[string]any{"OldNotification": second, "NewNotification": budgetThreshold(2)}
	generations := func() [3]int64 {
		t.Helper()
		var ids [3]int64
		if err := a.db.QueryRow("SELECT c.seq,c.generation,s.budget_seq FROM aws_catalog_resources c JOIN aws_budget_runtime s ON c.arn=s.budget_arn WHERE c.name='visible'").Scan(&ids[0], &ids[1], &ids[2]); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	originalGeneration := generations()
	// Existing notification edits use the last saved observation, whereas an
	// explicit evaluation must sample these changed source bytes before publishing.
	a.exec("UPDATE objects SET data=? WHERE bucket='exercise' AND key='usage'", []byte("twelve bytes"))
	for _, bad := range []struct {
		name, statement, editCode string
		editStatus                int
	}{
		{"malformed runtime", "UPDATE aws_budget_runtime SET document='malformed runtime'", "InternalErrorException", 500},
		{"other runtime generation", "UPDATE aws_budget_runtime SET budget_seq=budget_seq+1", "InternalErrorException", 500},
		{"invalid limit", "UPDATE aws_catalog_resources SET document=json_set(document,'$.BudgetLimit.Amount','unreadable') WHERE kind='budget'", "InternalErrorException", 500},
		{"invalid stored rule", "UPDATE aws_budget_runtime SET document=json_set(document,'$.Notifications[0].Rule.Threshold','damaged')", "InvalidParameterException", 400},
	} {
		t.Run(bad.name, func(t *testing.T) {
			a.exec(bad.statement)
			before := a.rows()
			beforeGeneration := generations()
			a.refuse("UpdateNotification", change, bad.editStatus, bad.editCode)
			// An invalid server-side limit is also consulted by subscriber
			// edits. A full UpdateBudget with a valid new limit explicitly
			// replaces it; the final positive observation exercises that request.
			if bad.name == "invalid limit" {
				a.refuse("CreateSubscriber", map[string]any{"Notification": second, "Subscriber": budgetEmail("extra")}, 500, "InternalErrorException")
			} else {
				expect(t, budgetCall(a.harness, "UpdateBudget", map[string]any{"NewBudget": budgetTestDoc()}), bad.editStatus, bad.editCode)
			}
			if after := a.rows(); before != after || beforeGeneration != generations() {
				t.Fatalf("failed observation changed budget, owner, or history: %v", after)
			}
			if bad.name == "other runtime generation" {
				a.exec("UPDATE aws_budget_runtime SET budget_seq=budget_seq-1")
			}
			restore()
			if !reflect.DeepEqual(a.ok("DescribeBudgetActionHistories", key)["ActionHistories"], history) || !reflect.DeepEqual(a.notices(), notices) {
				t.Fatal("repair did not restore the original history and receipts")
			}
		})
	}
	if originalGeneration != generations() {
		t.Fatal("failed observations changed the resource generation")
	}
	a.ok("UpdateNotification", change)
	receipts := a.notices()
	if len(receipts) != 2 || receipts[1].Bytes != 3 || receipts[1].ActionID != "" {
		t.Fatalf("retried notification did not use the saved measurement: %+v", receipts)
	}
	expect(t, budgetCall(a.harness, "UpdateBudget", map[string]any{"NewBudget": budgetTestDoc()}), 200, "")
	amount := a.ok("DescribeBudget", nil)["Budget"].(map[string]any)["CalculatedSpend"].(map[string]any)["ActualSpend"].(map[string]any)
	events := a.notices()
	got := a.ok("DescribeBudgetActionHistories", key)["ActionHistories"].([]any)
	if amount["Amount"] != "12" || len(events) != 3 || events[2].ActionID != action || events[2].Bytes != 12 || len(got) != 2 || !reflect.DeepEqual(got[1], history.([]any)[0]) {
		t.Fatalf("explicit reevaluation: spend=%v history=%v receipts=%v", amount, got, events)
	}
}

func TestBudgetNotificationOwnerReadFailureDuringAuthorization(t *testing.T) {
	a := newBudgetAPI(t)
	args := map[string]any{"Notification": budgetThreshold(1), "Subscribers": []any{budgetEmail("owner")}}
	base := a.engine.cfg.Authorize
	arn := "arn:aws:budgets::000000000000:budget/visible"
	for _, beforeAdmission := range []bool{true, false} {
		// The first lookup binds the original owner. The second lookup participates
		// in the transaction. A bad owner at either point must discard the edit.
		tags := "{}"
		if beforeAdmission {
			tags = "damaged"
		}
		a.exec("UPDATE aws_catalog_resources SET tags=? WHERE arn=?", tags, arn)
		seen := false
		a.engine.cfg.Authorize = func(ctx context.Context, p, action, resource string) (string, error) {
			if action == "budgets:ModifyBudget" && resource == arn {
				seen = true
				interleaved := "damaged"
				if beforeAdmission {
					interleaved = "{}"
				}
				a.exec("UPDATE aws_catalog_resources SET tags=? WHERE arn=?", interleaved, arn)
			}
			return base(ctx, p, action, resource)
		}
		a.refuse("CreateNotification", args, 500, "InternalErrorException")
		if !seen {
			t.Fatal("authorization never exercised the selected owner")
		}
		a.engine.cfg.Authorize = base
		a.exec("UPDATE aws_catalog_resources SET tags='{}' WHERE arn=?", arn)
		if records := a.notices(); len(records) != 0 {
			t.Fatalf("failed edit left receipts: %+v", records)
		}
	}
	a.policy.deny["budgets:ModifyBudget "+arn] = true
	a.exec("UPDATE aws_catalog_resources SET tags='damaged' WHERE arn=?", arn)
	a.refuse("CreateNotification", args, 403, "AccessDeniedException")
	a.exec("UPDATE aws_catalog_resources SET tags='{}' WHERE arn=?", arn)
	delete(a.policy.deny, "budgets:ModifyBudget "+arn)
	a.ok("CreateNotification", args)
	if n := a.notices(); len(n) != 1 || n[0].Bytes != 3 {
		t.Fatalf("retry receipts: %+v", n)
	}
}

func TestBudgetNotificationRejectsInvalidStoredProposalAndRequest(t *testing.T) {
	a := newBudgetAPI(t)
	a.bindGenerations()
	id := a.ok("CreateBudgetAction", budgetProposal())["ActionId"]
	historyKey := map[string]any{"ActionId": id}
	history := a.ok("DescribeBudgetActionHistories", historyKey)["ActionHistories"]
	// FORECASTED is a valid AWS wire enumeration. The local observation has
	// only actual bytes, so both proposal operations must explicitly reject it.
	forecastProposal := budgetProposal()
	forecastProposal["NotificationType"] = "FORECASTED"
	a.refuse("CreateBudgetAction", forecastProposal, 400, "InvalidParameterException")
	a.refuse("UpdateBudgetAction", map[string]any{"ActionId": id, "NotificationType": "FORECASTED"}, 400, "InvalidParameterException")
	external := map[string]any{"SubscriptionType": "EMAIL", "Address": "receiver@example.com"}
	a.refuse("UpdateBudgetAction", map[string]any{"ActionId": id, "Subscribers": []any{external}}, 400, "InvalidParameterException")
	origin := a.rows()
	change := map[string]any{"Notification": budgetThreshold(1), "Subscribers": []any{budgetEmail("receiver")}}
	// Give the stored action an actual crossing. Its invalid threshold type
	// and invalid recipient collection must each reject the entire refresh,
	// without creating a proposal receipt or changing the sampled amount.
	a.exec("UPDATE objects SET data=zeroblob(12)")
	for _, modify := range []string{
		"UPDATE aws_budget_runtime SET document=json_set(document,'$.Actions[0].Detail.ActionThreshold.ActionThresholdType','invalid')",
		"UPDATE aws_budget_runtime SET document=json_set(document,'$.Actions[0].Detail.ActionThreshold.ActionThresholdValue',-1)",
		"UPDATE aws_budget_runtime SET document=json_set(document,'$.Actions[0].Detail.Subscribers',json('[]'))",
	} {
		a.exec(modify)
		before := a.rows()
		expect(t, budgetCall(a.harness, "UpdateBudget", map[string]any{"NewBudget": budgetTestDoc()}), 400, "InvalidParameterException")
		if a.rows() != before || len(a.notices()) != 0 || !reflect.DeepEqual(a.ok("DescribeBudgetActionHistories", historyKey)["ActionHistories"], history) {
			t.Fatal("rejected stored action changed original state")
		}
		a.exec("UPDATE aws_budget_runtime SET document=?", origin[1])
	}
	a.ok("CreateNotification", change)
	forecast := budgetThreshold(1)
	forecast["NotificationType"] = "FORECASTED"
	a.refuse("DescribeSubscribersForNotification", map[string]any{"Notification": forecast}, 400, "InvalidParameterException")
	a.refuse("CreateSubscriber", map[string]any{"Notification": budgetThreshold(1), "Subscriber": map[string]any{"SubscriptionType": "EMAIL", "Address": "receiver@example.com"}}, 400, "InvalidParameterException")
	expect(t, budgetCall(a.harness, "UpdateBudget", map[string]any{"NewBudget": budgetTestDoc()}), 200, "")
	if len(a.notices()) != 2 || len(a.ok("DescribeBudgetActionHistories", historyKey)["ActionHistories"].([]any)) != 2 {
		t.Fatal("repaired proposal did not commit on the explicit retry")
	}
}
