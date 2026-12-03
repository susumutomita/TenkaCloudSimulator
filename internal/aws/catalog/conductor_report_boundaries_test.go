package catalog

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Use the same signed native routes as callers, including the REST methods
// selected by the official model. Each request goes through the real store.
type conductorCalls struct {
	t *testing.T
	h *harness
}

func (c conductorCalls) call(path string, input map[string]any) reply {
	c.t.Helper()
	if input == nil {
		input = map[string]any{}
	}
	method := "POST"
	if strings.HasPrefix(path, "/associate-") || strings.HasPrefix(path, "/disassociate-") || strings.HasPrefix(path, "/update-") {
		method = "PUT"
	}
	return c.h.rest("billingconductor", method, path, input)
}

func (c conductorCalls) ok(path string, input map[string]any) map[string]any {
	c.t.Helper()
	r := c.call(path, input)
	expect(c.t, r, 200, "")
	return r.body
}

func (c conductorCalls) exec(query string, args ...any) {
	c.t.Helper()
	if _, err := c.h.db.Exec(query, args...); err != nil {
		c.t.Fatal(err)
	}
}

func testConductorReportBoundaries(t *testing.T, h *harness, group, plan, first, second, payer string) {
	t.Helper()
	c := conductorCalls{t, h}
	input := map[string]any{"Arn": group}
	report := func() map[string]any {
		t.Helper()
		rows := c.ok("/get-billing-group-cost-report", input)["BillingGroupCostReportResults"].([]any)
		if len(rows) != 1 {
			t.Fatal(rows)
		}
		return rows[0].(map[string]any)
	}
	original := report()
	price := func(name, kind string, pct float64) string {
		return c.ok("/create-pricing-rule", map[string]any{"Name": name, "Scope": "GLOBAL", "Type": kind, "ModifierPercentage": pct})["Arn"].(string)
	}
	discount := price("CustomerDiscount", "DISCOUNT", 12.5)
	markup := price("CustomerMarkup", "MARKUP", 25)
	association := func(path, rule string) { c.ok(path, map[string]any{"Arn": plan, "PricingRuleArns": []string{rule}}) }
	association("/associate-pricing-rules", discount)
	if item := report(); item["AWSCost"] != "0.007" || item["ProformaCost"] != "2.119581" || item["Margin"] != "2.112581" {
		t.Fatal(item)
	}
	association("/associate-pricing-rules", markup)
	for _, q := range []struct {
		path  string
		input map[string]any
		field string
	}{
		{"/get-billing-group-cost-report", input, "BillingGroupCostReportResults"},
		{"/list-billing-group-cost-reports", nil, "BillingGroupCostReports"},
	} {
		r := c.call(q.path, q.input)
		expect(t, r, 400, "ValidationException")
		if _, leaked := r.body[q.field]; leaked {
			t.Fatalf("partial amounts escaped from %s: %v", q.path, r.body)
		}
	}
	association("/disassociate-pricing-rules", discount)
	if item := report(); item["ProformaCost"] != "2.122206" || item["AWSCost"] != "0.007" {
		t.Fatal(item)
	}
	association("/disassociate-pricing-rules", markup)

	serviceRule := c.ok("/create-pricing-rule", map[string]any{"Name": "StorageOnly", "Scope": "SERVICE", "Service": "AmazonS3", "Type": "MARKUP", "ModifierPercentage": 10})["Arn"].(string)
	association("/associate-pricing-rules", serviceRule)
	refusal := c.call("/get-billing-group-cost-report", input)
	expect(t, refusal, 400, "ValidationException")
	if len(c.ok("/list-pricing-rules-associated-to-pricing-plan", map[string]any{"PricingPlanArn": plan})["PricingRuleArns"].([]any)) != 1 {
		t.Fatal("unsupported scoped price lost its configuration")
	}
	association("/disassociate-pricing-rules", serviceRule)
	c.ok("/delete-pricing-rule", map[string]any{"Arn": serviceRule})
	for _, arn := range []string{discount, markup} {
		c.ok("/delete-pricing-rule", map[string]any{"Arn": arn})
	}
	if !maps.Equal(original, report()) {
		t.Fatal("changing pricing rules changed an observation or a flat fee")
	}

	start, end := conductorMonthBounds(h.now)
	// A capture in the next month must have no effect today. Just after
	// midnight it supplies the only eligible amount and the old fees expire.
	next := end.Add(time.Minute)
	c.exec("INSERT INTO aws_ce_observations VALUES(?,?,?)", next.Unix(), 2000, `[{"Bucket":"other","Region":"us-east-1","Bytes":3,"Tags":{}}]`)
	if !maps.Equal(original, report()) {
		t.Fatal("future observation entered current period")
	}
	previous := h.now
	h.now = next
	if item := report(); item["AWSCost"] != "0.006" || item["ProformaCost"] != "0.006" || item["Margin"] != "0" {
		t.Fatal(item)
	}
	oldMonth := start.Format("2006-01")
	for _, path := range []string{"/list-billing-groups", "/list-account-associations", "/list-custom-line-items", "/list-billing-group-cost-reports"} {
		expect(t, c.call(path, map[string]any{"BillingPeriod": oldMonth}), 400, "ValidationException")
	}
	expect(t, c.call("/get-billing-group-cost-report", map[string]any{"Arn": group, "BillingPeriodRange": map[string]any{"InclusiveStartBillingPeriod": oldMonth, "ExclusiveEndBillingPeriod": end.Format("2006-01")}}), 400, "ValidationException")
	h.now = previous
	c.exec("DELETE FROM aws_ce_observations WHERE observed=?", next.Unix())
	if !maps.Equal(original, report()) {
		t.Fatal("period read changed previous observations")
	}

	// A damaged later stored sample cannot degrade silently into the valid
	// earlier result. Report reads leave that row available for repair.
	at := h.now.Unix()
	c.exec("INSERT INTO aws_ce_observations VALUES(?,?,?)", at, 1234, `[{"Bucket":"old","Region":"us-east-1","Bytes":-1,"Tags":{}}]`)
	for _, path := range []string{"/get-billing-group-cost-report", "/list-billing-group-cost-reports"} {
		var args map[string]any
		if path == "/get-billing-group-cost-report" {
			args = input
		}
		r := c.call(path, args)
		expect(t, r, 500, "InternalServerException")
		if r.body["BillingGroupCostReportResults"] != nil || r.body["BillingGroupCostReports"] != nil {
			t.Fatal(r.body)
		}
	}
	c.exec("DELETE FROM aws_ce_observations WHERE observed=?", at)
	if !maps.Equal(original, report()) {
		t.Fatal("repair did not restore the same reported charges")
	}

	// Explicitly distinguish nonmembers from enrolled payer and primary.
	sortAccounts := func(filter map[string]any) []string {
		rows := c.ok("/list-account-associations", map[string]any{"Filters": filter})["LinkedAccounts"].([]any)
		out := []string{}
		for _, row := range rows {
			out = append(out, row.(map[string]any)["AccountId"].(string))
		}
		slices.Sort(out)
		return out
	}
	members := []string{payer, first}
	slices.Sort(members)
	for _, which := range []string{"MONITORED", group} {
		if got := sortAccounts(map[string]any{"Association": which}); !slices.Equal(got, members) {
			t.Fatal(which, got)
		}
	}
	if got := sortAccounts(map[string]any{"Association": "UNMONITORED"}); !slices.Equal(got, []string{second}) {
		t.Fatal(got)
	}
	// Use the official custom-line-item page-size field. Account
	// association pages only accept a token and have no size argument.
	filter := map[string]any{"BillingGroups": []string{group}}
	page := func(token any, names map[string]any) map[string]any {
		args := map[string]any{"Filters": names, "MaxResults": 1}
		if token != nil {
			args["NextToken"] = token
		}
		return args
	}
	firstPage := c.ok("/list-custom-line-items", page(nil, filter))
	token := firstPage["NextToken"]
	if token == nil {
		t.Fatal(firstPage)
	}
	expect(t, c.call("/list-custom-line-items", page(token, map[string]any{"AccountIds": []string{second}})), 400, "ValidationException")
	nextPage := c.ok("/list-custom-line-items", page(token, filter))
	if reflect.DeepEqual(firstPage["CustomLineItems"], nextPage["CustomLineItems"]) || nextPage["NextToken"] != nil {
		t.Fatal(nextPage)
	}
	expect(t, c.call("/get-billing-group-cost-report", map[string]any{"Arn": group, "GroupBy": []string{"PRODUCT_NAME", "PRODUCT_NAME"}}), 400, "ValidationException")

	// Wildcard lists have a different authorization scope from Get. Restore
	// the policy after each refusal and require the same real rows to return.
	for _, op := range []struct{ action, path, field string }{
		{"ListBillingGroups", "/list-billing-groups", "BillingGroups"},
		{"ListAccountAssociations", "/list-account-associations", "LinkedAccounts"},
		{"ListCustomLineItems", "/list-custom-line-items", "CustomLineItems"},
		{"ListBillingGroupCostReports", "/list-billing-group-cost-reports", "BillingGroupCostReports"},
	} {
		saved := c.ok(op.path, nil)
		if len(saved[op.field].([]any)) == 0 {
			t.Fatal(saved)
		}
		key := "billingconductor:" + op.action + " *"
		h.policy.deny[key] = true
		r := c.call(op.path, nil)
		expect(t, r, 403, "AccessDeniedException")
		if _, leaked := r.body[op.field]; leaked {
			t.Fatal(r.body)
		}
		delete(h.policy.deny, key)
		if !reflect.DeepEqual(saved, c.ok(op.path, nil)) {
			t.Fatal(op.action)
		}
	}
}

func testConductorRuleChanges(t *testing.T, h *harness, plan, attached, free string) {
	t.Helper()
	c := conductorCalls{t, h}
	list := func() []any {
		return c.ok("/list-pricing-rules-associated-to-pricing-plan", map[string]any{"PricingPlanArn": plan})["PricingRuleArns"].([]any)
	}
	before := list()
	for _, tc := range []struct {
		path, code string
		rules      []string
		status     int
	}{
		{"/associate-pricing-rules", "ConflictException", []string{attached}, 409},
		{"/disassociate-pricing-rules", "ConflictException", []string{free}, 409},
		{"/associate-pricing-rules", "ValidationException", []string{free, free}, 400},
	} {
		expect(t, c.call(tc.path, map[string]any{"Arn": plan, "PricingRuleArns": tc.rules}), tc.status, tc.code)
		if !reflect.DeepEqual(before, list()) {
			t.Fatal("rejected update changed membership")
		}
	}
	expect(t, c.call("/list-pricing-plans-associated-with-pricing-rule", map[string]any{"PricingRuleArn": "Absent0001"}), 404, "ResourceNotFoundException")
	expect(t, c.call("/list-pricing-rules-associated-to-pricing-plan", map[string]any{"PricingPlanArn": plan, "BillingPeriod": "2000-01"}), 400, "ValidationException")
	auth := h.engine.cfg.AuthorizeSnapshot
	for _, missing := range []bool{false, true} {
		h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
			return nil, errors.New("policy store unavailable")
		}
		if missing {
			h.engine.cfg.AuthorizeSnapshot = nil
		}
		r := c.call("/associate-pricing-rules", map[string]any{"Arn": plan, "PricingRuleArns": []string{free}})
		expect(t, r, 500, "InternalServerException")
	}
	h.engine.cfg.AuthorizeSnapshot = auth
	if !reflect.DeepEqual(before, list()) {
		t.Fatal("policy failure changed plan")
	}
	h.policy.deny["billingconductor:AssociatePricingRules "+plan] = true
	expect(t, c.call("/associate-pricing-rules", map[string]any{"Arn": plan, "PricingRuleArns": []string{free}}), 403, "AccessDeniedException")
	delete(h.policy.deny, "billingconductor:AssociatePricingRules "+plan)
	if !reflect.DeepEqual(before, list()) {
		t.Fatal("plan denial changed membership")
	}
	c.exec("ALTER TABLE aws_conductor_plan_rules RENAME TO saved_associations")
	expect(t, c.call("/disassociate-pricing-rules", map[string]any{"Arn": plan, "PricingRuleArns": []string{attached}}), 500, "InternalServerException")
	expect(t, c.call("/delete-pricing-rule", map[string]any{"Arn": attached}), 500, "InternalServerException")
	c.exec("ALTER TABLE saved_associations RENAME TO aws_conductor_plan_rules")
	if !reflect.DeepEqual(before, list()) {
		t.Fatal("failed deletion modified association")
	}
	savedPlans := c.ok("/list-pricing-plans", nil)
	expect(t, c.call("/list-pricing-plans", map[string]any{"Filters": map[string]any{"Names": []string{"exercise"}}}), 400, "ValidationException")
	h.policy.deny["billingconductor:ListPricingPlans *"] = true
	expect(t, c.call("/list-pricing-plans", nil), 403, "AccessDeniedException")
	delete(h.policy.deny, "billingconductor:ListPricingPlans *")
	if !reflect.DeepEqual(savedPlans, c.ok("/list-pricing-plans", nil)) {
		t.Fatal("failed listing modified plans")
	}
	// Adding a 31st real customer rule cannot evict the oldest or
	// partially update either direction of the relationship.
	rules := []string{}
	for i := 0; i < 29; i++ {
		arn := c.ok("/create-pricing-rule", map[string]any{"Name": fmt.Sprintf("Bound%d", i), "Scope": "GLOBAL", "Type": "MARKUP", "ModifierPercentage": 1})["Arn"].(string)
		rules = append(rules, arn)
	}
	c.ok("/associate-pricing-rules", map[string]any{"Arn": plan, "PricingRuleArns": rules})
	full := list()
	if len(full) != 30 {
		t.Fatal(full)
	}
	overflow := c.call("/associate-pricing-rules", map[string]any{"Arn": plan, "PricingRuleArns": []string{free}})
	expect(t, overflow, 402, "ServiceLimitExceededException")
	if overflow.body["ServiceCode"] != "billingconductor" || overflow.body["LimitCode"] != "local-pricing-rules-per-plan" {
		t.Fatal(overflow.body)
	}
	opposite := c.ok("/list-pricing-plans-associated-with-pricing-rule", map[string]any{"PricingRuleArn": free})["PricingPlanArns"].([]any)
	if len(opposite) != 0 || !reflect.DeepEqual(full, list()) {
		t.Fatal("overflow changed plan", opposite)
	}
	c.ok("/disassociate-pricing-rules", map[string]any{"Arn": plan, "PricingRuleArns": rules})
	for _, rule := range rules {
		c.ok("/delete-pricing-rule", map[string]any{"Arn": rule})
	}
	if !reflect.DeepEqual(before, list()) {
		t.Fatal("original rule lost")
	}

}

// A restored database may contain native Billing resources before the
// corresponding Organizations and stored usage tables are available. Failed
// reads must preserve the recoverable records and suppress partial results.
func testConductorDependentStoreRecovery(t *testing.T, h *harness, group, plan, primary string) {
	t.Helper()
	c := conductorCalls{t, h}
	report := map[string]any{"Arn": group}
	expected := c.ok("/get-billing-group-cost-report", report)
	type route struct {
		path, field string
		input       map[string]any
	}
	detail := route{"/get-billing-group-cost-report", "BillingGroupCostReportResults", report}
	groups := route{"/list-billing-groups", "BillingGroups", nil}
	reports := route{"/list-billing-group-cost-reports", "BillingGroupCostReports", nil}
	fees := route{"/list-custom-line-items", "CustomLineItems", nil}
	participants := route{"/list-account-associations", "LinkedAccounts", nil}
	planRules := route{"/list-pricing-rules-associated-to-pricing-plan", "PricingRuleArns", map[string]any{"PricingPlanArn": plan}}
	for _, tc := range []struct {
		table  string
		routes []route
	}{
		{"aws_org_directory", []route{detail, groups, reports, fees, participants}},
		{"aws_conductor_groups", []route{detail, groups, reports, fees, participants}},
		{"aws_conductor_accounts", []route{detail, groups, participants}},
		{"aws_conductor_plan_rules", []route{detail, reports, planRules}},
		{"aws_conductor_charges", []route{detail, reports, fees}},
	} {
		t.Run("recover_"+tc.table, func(t *testing.T) {
			c := conductorCalls{t, h}
			old := make([]map[string]any, len(tc.routes))
			for i, r := range tc.routes {
				old[i] = c.ok(r.path, r.input)
			}
			c.exec("ALTER TABLE " + tc.table + " RENAME TO temporarily_unavailable")
			for _, r := range tc.routes {
				out := c.call(r.path, r.input)
				expect(t, out, 500, "InternalServerException")
				if _, partial := out.body[r.field]; partial {
					t.Fatalf("partial %s: %v", r.field, out.body)
				}
			}
			c.exec("ALTER TABLE temporarily_unavailable RENAME TO " + tc.table)
			for i, r := range tc.routes {
				if got := c.ok(r.path, r.input); !reflect.DeepEqual(got, old[i]) {
					t.Fatalf("%s changed on failed read: %v", r.path, got)
				}
			}
		})
	}
	// Old group data can retain its resource row but have incomplete
	// member generations. A repair restoring that same identity suffices.
	var generation string
	if err := h.db.QueryRow("SELECT generation FROM aws_conductor_accounts WHERE group_arn=? AND account=?", group, primary).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	c.exec("UPDATE aws_conductor_accounts SET generation='' WHERE group_arn=? AND account=?", group, primary)
	out := c.call(detail.path, detail.input)
	expect(t, out, 500, "InternalServerException")
	if _, partial := out.body[detail.field]; partial {
		t.Fatal(out.body)
	}
	c.exec("UPDATE aws_conductor_accounts SET generation=? WHERE group_arn=? AND account=?", generation, group, primary)
	if !reflect.DeepEqual(expected, c.ok(detail.path, detail.input)) {
		t.Fatal("membership repair changed account costs")
	}
}

// A group without the management account can receive an explicit flat charge
// for its member, but the payer's actual S3 observation cannot become its cost.
func testConductorMemberOnly(t *testing.T, h *harness, plan, member, payer string, leave func()) {
	t.Helper()
	c := conductorCalls{t, h}
	create := func(pref, primary string, links map[string]any) reply {
		return c.call("/create-billing-group", map[string]any{"Name": "MemberOnly", "ComputationPreference": map[string]any{"PricingPlanArn": pref}, "PrimaryAccountId": primary, "AccountGrouping": links})
	}
	expect(t, create(plan, member, map[string]any{"AutoAssociate": true, "LinkedAccountIds": []string{member}}), 400, "ValidationException")
	expect(t, create(plan, member, map[string]any{"LinkedAccountIds": []string{payer}}), 400, "ValidationException")
	missingPlan := plan[:strings.LastIndex(plan, "/")+1] + "Missing001"
	missingRef := create(missingPlan, member, map[string]any{"LinkedAccountIds": []string{member}})
	expect(t, missingRef, 400, "ValidationException")
	added := create(plan, member, map[string]any{"LinkedAccountIds": []string{member}})
	expect(t, added, 200, "")
	group := added.body["Arn"].(string)
	out := func() []any {
		return c.ok("/get-billing-group-cost-report", map[string]any{"Arn": group})["BillingGroupCostReportResults"].([]any)
	}
	if len(out()) != 0 {
		t.Fatal("unmeasured group reported payer usage")
	}
	start, end := conductorMonthBounds(h.now)
	req := map[string]any{"Name": "MemberFee", "Description": "Monthly fee", "AccountId": member, "BillingGroupArn": group, "ChargeDetails": map[string]any{"Type": "FEE", "Flat": map[string]any{"ChargeValue": 1.25}}, "BillingPeriodRange": map[string]any{"InclusiveStartBillingPeriod": start.Format("2006-01"), "ExclusiveEndBillingPeriod": end.Format("2006-01")}}
	invalid := maps.Clone(req)
	delete(invalid, "AccountId")
	expect(t, c.call("/create-custom-line-item", invalid), 400, "ValidationException")
	missing := maps.Clone(req)
	missing["BillingGroupArn"] = "Absent0001"
	expect(t, c.call("/create-custom-line-item", missing), 400, "ValidationException")
	fee := c.ok("/create-custom-line-item", req)["Arn"].(string)
	totals := out()
	if len(totals) != 1 || totals[0].(map[string]any)["AWSCost"] != "0" || totals[0].(map[string]any)["ProformaCost"] != "1.25" {
		t.Fatal(totals)
	}
	leave()
	refused := maps.Clone(req)
	refused["Name"] = "AfterDeparture"
	expect(t, c.call("/create-custom-line-item", refused), 400, "ValidationException")
	if !reflect.DeepEqual(totals, out()) {
		t.Fatal("departure changed a recorded flat charge")
	}
	c.ok("/delete-custom-line-item", map[string]any{"Arn": fee})
	c.ok("/delete-billing-group", map[string]any{"Arn": group})
	expect(t, c.call("/get-billing-group-cost-report", map[string]any{"Arn": group}), 404, "ResourceNotFoundException")
}
