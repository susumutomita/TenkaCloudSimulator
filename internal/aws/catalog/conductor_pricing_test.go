package catalog

import (
	"context"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestConductorPricingMembershipNativeLifecycle(t *testing.T) {
	h := newHarness(t, billingConductor)
	var planList string
	for _, service := range h.engine.Describe() {
		for _, res := range service.Resources {
			if res.Kind == "pricingPlan" {
				planList = res.Ops[string(List)].Name
			}
		}
	}
	if planList != "ListPricingPlans" {
		t.Fatalf("Console pricing plans list = %q", planList)
	}
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		denied := maps.Clone(h.policy.deny)
		return func(action, arn string) string {
			if denied[action] || denied[action+" "+arn] {
				return "explicit-deny"
			}
			return "allowed"
		}, nil
	}
	call := func(method, path string, args map[string]any) reply {
		if args == nil {
			args = map[string]any{}
		}
		return h.rest("billingconductor", method, path, args)
	}
	ok := func(method, path string, args map[string]any) map[string]any {
		t.Helper()
		r := call(method, path, args)
		expect(t, r, 200, "")
		return r.body
	}
	rule := func(name string) string {
		return str(ok("POST", "/create-pricing-rule", map[string]any{"Name": name, "Scope": "GLOBAL", "Type": "MARKUP", "ModifierPercentage": 10})["Arn"])
	}
	a, b := rule("standard"), rule("optional")
	create := func(name, token string, rules []string) reply {
		data, _ := json.Marshal(map[string]any{"Name": name, "PricingRuleArns": rules})
		req := httptest.NewRequest("POST", "/create-pricing-plan", strings.NewReader(string(data)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Amzn-Client-Token", token)
		sign(req, "billingconductor", "us-east-1")
		return h.do(req)
	}
	key := "customer-pricing"
	h.policy.deny["billingconductor:CreatePricingPlan "+b] = true
	expect(t, create("exercise", key, []string{a, b}), 403, "AccessDeniedException")
	delete(h.policy.deny, "billingconductor:CreatePricingPlan "+b)
	created := create("exercise", key, []string{a})
	expect(t, created, 200, "")
	plan := str(created.body["Arn"])
	if !strings.HasPrefix(plan, "arn:aws:billingconductor::000000000000:pricingplan/") {
		t.Fatal(plan)
	}
	replay := create("exercise", key, []string{a})
	expect(t, replay, 200, "")
	if replay.body["Arn"] != plan {
		t.Fatal("replay created another plan")
	}
	changed := create("changed", key, []string{a})
	expect(t, changed, 409, "ConflictException")
	if changed.body["ResourceId"] != plan || changed.body["ResourceType"] != "pricingPlan" {
		t.Fatal(changed.body)
	}
	h.policy.deny["billingconductor:CreatePricingPlan "+plan] = true
	protected := create("different", key, []string{a})
	expect(t, protected, 403, "AccessDeniedException")
	if _, leaked := protected.body["ResourceId"]; leaked {
		t.Fatal(protected.body)
	}
	delete(h.policy.deny, "billingconductor:CreatePricingPlan "+plan)
	associated := func(fromPlan bool, arn string) []any {
		t.Helper()
		if fromPlan {
			return ok("POST", "/list-pricing-rules-associated-to-pricing-plan", map[string]any{"PricingPlanArn": arn})["PricingRuleArns"].([]any)
		}
		return ok("POST", "/list-pricing-plans-associated-with-pricing-rule", map[string]any{"PricingRuleArn": arn})["PricingPlanArns"].([]any)
	}
	counts := func(wa, wb string) {
		t.Helper()
		found := map[string]string{}
		for _, v := range ok("POST", "/list-pricing-rules", nil)["PricingRules"].([]any) {
			item := v.(map[string]any)
			found[str(item["Arn"])] = item["AssociatedPricingPlanCount"].(json.Number).String()
		}
		if found[a] != wa || found[b] != wb {
			t.Fatalf("rule counts %v", found)
		}
	}
	if !reflect.DeepEqual(associated(true, plan), []any{a}) || !reflect.DeepEqual(associated(false, a), []any{plan}) {
		t.Fatal("bidirectional creation failed")
	}
	counts("1", "0")
	testConductorRuleChanges(t, h, plan, a, b)
	expect(t, call("POST", "/delete-pricing-rule", map[string]any{"Arn": a}), 409, "ConflictException")
	associate := func(rules ...string) reply {
		return call("PUT", "/associate-pricing-rules", map[string]any{"Arn": plan, "PricingRuleArns": rules})
	}
	h.policy.deny["billingconductor:AssociatePricingRules "+b] = true
	expect(t, associate(b), 403, "AccessDeniedException")
	delete(h.policy.deny, "billingconductor:AssociatePricingRules "+b)
	absent := associate(b, "DoesNotX01")
	expect(t, absent, 404, "ResourceNotFoundException")
	if absent.body["ResourceType"] != "pricingRule" || absent.body["ResourceId"] != a[:strings.LastIndex(a, "/")+1]+"DoesNotX01" {
		t.Fatal(absent.body)
	}
	if _, err := h.db.Exec("CREATE TRIGGER fail_association BEFORE INSERT ON aws_conductor_plan_rules BEGIN SELECT RAISE(ABORT,'test write failure'); END"); err != nil {
		t.Fatal(err)
	}
	expect(t, associate(b), 500, "InternalServerException")
	if _, err := h.db.Exec("DROP TRIGGER fail_association"); err != nil {
		t.Fatal(err)
	}
	counts("1", "0")
	if len(associated(false, b)) != 0 {
		t.Fatal("failed membership persisted")
	}
	h.now = h.now.Add(time.Hour)
	expect(t, associate(b), 200, "")
	counts("1", "1")
	plans := ok("POST", "/list-pricing-plans", nil)
	detail := plans["PricingPlans"].([]any)[0].(map[string]any)
	if plans["BillingPeriod"] != "2026-11" || detail["Size"] != json.Number("2") || detail["LastModifiedTime"] == detail["CreationTime"] {
		t.Fatalf("plan summary: %v", plans)
	}
	page := ok("POST", "/list-pricing-rules-associated-to-pricing-plan", map[string]any{"PricingPlanArn": plan, "MaxResults": 1})
	if len(page["PricingRuleArns"].([]any)) != 1 || page["NextToken"] == nil {
		t.Fatalf("first page %v", page)
	}
	next := ok("POST", "/list-pricing-rules-associated-to-pricing-plan", map[string]any{"PricingPlanArn": plan, "MaxResults": 1, "NextToken": page["NextToken"]})
	if reflect.DeepEqual(next["PricingRuleArns"], page["PricingRuleArns"]) || next["NextToken"] != nil {
		t.Fatalf("second page %v", next)
	}
	expect(t, call("POST", "/list-pricing-plans", map[string]any{"BillingPeriod": "2025-01"}), 400, "ValidationException")
	h.policy.deny["billingconductor:ListPricingRulesAssociatedToPricingPlan "+plan] = true
	expect(t, call("POST", "/list-pricing-rules-associated-to-pricing-plan", map[string]any{"PricingPlanArn": plan}), 403, "AccessDeniedException")
	delete(h.policy.deny, "billingconductor:ListPricingRulesAssociatedToPricingPlan "+plan)
	up := ok("PUT", "/update-pricing-plan", map[string]any{"Arn": plan, "Description": "Current customer rules"})
	if up["Description"] != "Current customer rules" || up["Size"] != json.Number("2") {
		t.Fatal(up)
	}
	renamed := ok("PUT", "/update-pricing-plan", map[string]any{"Arn": plan, "Name": "renamed"})
	if renamed["Name"] != "renamed" {
		t.Fatal(renamed)
	}
	second := create("exercise", "fresh-plan-token", []string{})
	expect(t, second, 200, "")
	expect(t, call("PUT", "/update-pricing-plan", map[string]any{"Arn": plan, "Name": "exercise"}), 409, "ConflictException")
	ok("POST", "/delete-pricing-plan", map[string]any{"Arn": second.body["Arn"]})
	ok("PUT", "/disassociate-pricing-rules", map[string]any{"Arn": plan, "PricingRuleArns": []string{a}})
	counts("0", "1")
	expect(t, call("POST", "/list-pricing-rules-associated-to-pricing-plan", map[string]any{"PricingPlanArn": plan, "NextToken": page["NextToken"]}), 400, "ValidationException")
	ok("POST", "/delete-pricing-plan", map[string]any{"Arn": plan})
	counts("0", "0")
	if len(associated(false, b)) != 0 {
		t.Fatal("deleted plan still owns rule")
	}
	for _, arn := range []string{a, b} {
		ok("POST", "/delete-pricing-rule", map[string]any{"Arn": arn})
	}
}
