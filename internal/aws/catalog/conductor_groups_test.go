package catalog

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/organizations"
)

func TestConductorGroupUsesCurrentNativeOrganizationMembers(t *testing.T) {
	h := newHarness(t, billingConductor)
	wantLists := map[string]string{"billingGroup": "BillingGroups", "customLineItem": "CustomLineItems"}
	for _, service := range h.engine.Describe() {
		for _, res := range service.Resources {
			if member, ok := wantLists[res.Kind]; ok {
				list := res.Ops[string(List)]
				if list.Name != "List"+member || list.Items != member || list.ItemARN != "Arn" {
					t.Fatalf("Console %s list = %#v", res.Kind, list)
				}
				delete(wantLists, res.Kind)
			}
		}
	}
	if len(wantLists) != 0 {
		t.Fatal(wantLists)
	}

	authorize := func(ctx context.Context, principal string) (func(string, string) string, error) {
		return func(action, arn string) string {
			if h.policy.deny[action+" "+arn] {
				return "explicitDeny"
			}
			return "allowed"
		}, nil
	}
	h.engine.cfg.AuthorizeSnapshot = authorize
	payer := h.engine.cfg.Account
	org, err := organizations.New(h.db, payer, nil, authorize)
	if err != nil {
		t.Fatal(err)
	}
	orgCall := func(op string, input map[string]any) map[string]any {
		t.Helper()
		out, code, err := org.Invoke(t.Context(), "management", "us-east-1", op, input)
		if err != nil {
			t.Fatalf("%s returned %s %v", op, code, err)
		}
		return out
	}
	account := func(email string) string {
		t.Helper()
		job := orgCall("CreateAccount", map[string]any{"Email": email, "AccountName": "Training"})["CreateAccountStatus"].(map[string]any)["Id"]
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			status := orgCall("DescribeCreateAccountStatus", map[string]any{"CreateAccountRequestId": job})["CreateAccountStatus"].(map[string]any)
			if id, ok := status["AccountId"].(string); ok {
				return id
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("account request did not finish")
		return ""
	}
	bc := func(path string, in map[string]any) reply {
		t.Helper()
		if in == nil {
			in = map[string]any{}
		}
		return h.rest("billingconductor", "POST", path, in)
	}
	ok := func(path string, in map[string]any) map[string]any {
		t.Helper()
		r := bc(path, in)
		expect(t, r, 200, "")
		return r.body
	}
	plan := ok("/create-pricing-plan", map[string]any{"Name": "plan"})["Arn"].(string)
	create := func(name, primary string, ids ...string) reply {
		t.Helper()
		return bc("/create-billing-group", map[string]any{"Name": name, "ComputationPreference": map[string]any{"PricingPlanArn": plan}, "PrimaryAccountId": primary, "AccountGrouping": map[string]any{"LinkedAccountIds": ids}})
	}
	expect(t, create("absent", "111111111111", "111111111111"), 400, "ValidationException")
	orgCall("CreateOrganization", nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); org.Run(ctx) }()
	defer func() { cancel(); <-done }()
	first := account("first@example.test")
	second := account("second@example.test")
	runConductorLastWriteChecks(t, h, plan, second)
	t.Run("verify durable enrollment, charges, and pricing", func(t *testing.T) { checkConductorDurableWrites(t, h, plan, second) })
	expect(t, create("payer", payer, payer, first), 400, "ValidationException")
	expect(t, create("missing", first, first, "111111111111"), 400, "ValidationException")
	expect(t, create("duplicate", first, first, first), 400, "ValidationException")
	if got := ok("/list-billing-groups", nil)["BillingGroups"].([]any); len(got) != 0 {
		t.Fatal(got)
	}
	h.policy.deny["billingconductor:CreateBillingGroup "+plan] = true
	expect(t, create("pricing-denied", first, first), 403, "AccessDeniedException")
	delete(h.policy.deny, "billingconductor:CreateBillingGroup "+plan)
	// Fail after the group row has been written. The native store must also
	// discard that row and the resource before admitting the same group again.
	runSQL := func(statement string) {
		t.Helper()
		if _, err := h.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	runSQL("CREATE TRIGGER interrupt_enrollment BEFORE INSERT ON aws_conductor_accounts BEGIN SELECT RAISE(ABORT,'enrollment interrupted'); END")
	if denied := create("group", first, first, payer); denied.status != 500 {
		t.Fatalf("interrupted admission returned %d: %v", denied.status, denied.body)
	}
	if got := ok("/list-billing-groups", nil)["BillingGroups"].([]any); len(got) != 0 {
		t.Fatal(got)
	}
	runSQL("DROP TRIGGER interrupt_enrollment")
	r := create("group", first, first, payer)
	expect(t, r, 200, "")
	group := r.body["Arn"].(string)
	expect(t, create("overlapping", second, second, payer), 409, "ConflictException")
	expect(t, bc("/delete-pricing-plan", map[string]any{"Arn": plan}), 409, "ConflictException")
	read := func(wantStatus, wantCount string) {
		t.Helper()
		groups := ok("/list-billing-groups", nil)["BillingGroups"].([]any)
		if len(groups) != 1 {
			t.Fatal(groups)
		}
		entry := groups[0].(map[string]any)
		if entry["Arn"] != group || entry["Size"] != json.Number(wantCount) || entry["Status"] != wantStatus || entry["PrimaryAccountId"] != first {
			t.Fatal(entry)
		}
	}
	read("ACTIVE", "2")
	accts := ok("/list-account-associations", map[string]any{"Filters": map[string]any{"AccountId": first}})["LinkedAccounts"].([]any)
	if len(accts) != 1 || accts[0].(map[string]any)["AccountEmail"] != "first@example.test" || accts[0].(map[string]any)["BillingGroupArn"] != group {
		t.Fatal(accts)
	}
	h.now = time.Now().UTC()
	start, end := conductorMonthBounds(h.now)
	charge := func(name, kind, account string, value float64) reply {
		return bc("/create-custom-line-item", map[string]any{
			"Name": name, "Description": "local flat item", "AccountId": account, "BillingGroupArn": group,
			"ChargeDetails":      map[string]any{"Type": kind, "Flat": map[string]any{"ChargeValue": value}},
			"BillingPeriodRange": map[string]any{"InclusiveStartBillingPeriod": start.Format("2006-01"), "ExclusiveEndBillingPeriod": end.Format("2006-01")},
		})
	}
	expect(t, charge("foreign", "FEE", second, 2), 400, "ValidationException")
	expect(t, charge("submicro", "FEE", first, 0.0000001), 400, "ValidationException")
	h.policy.deny["billingconductor:CreateCustomLineItem "+group] = true
	expect(t, charge("operator", "FEE", first, 2), 403, "AccessDeniedException")
	delete(h.policy.deny, "billingconductor:CreateCustomLineItem "+group)
	runSQL("CREATE TRIGGER interrupt_charge BEFORE INSERT ON aws_conductor_charges BEGIN SELECT RAISE(ABORT,'charge interrupted'); END")
	if denied := charge("monthly", "FEE", first, 2.123456); denied.status != 500 {
		t.Fatalf("interrupted charge returned %d: %v", denied.status, denied.body)
	}
	if got := ok("/list-custom-line-items", nil)["CustomLineItems"].([]any); len(got) != 0 {
		t.Fatal(got)
	}
	if got := ok("/get-billing-group-cost-report", map[string]any{"Arn": group})["BillingGroupCostReportResults"].([]any); len(got) != 0 {
		t.Fatal(got)
	}
	runSQL("DROP TRIGGER interrupt_charge")
	fee := charge("monthly", "FEE", first, 2.123456)
	expect(t, fee, 200, "")
	credit := charge("rebate", "CREDIT", first, 0.01)
	expect(t, credit, 200, "")
	expect(t, bc("/delete-billing-group", map[string]any{"Arn": group}), 400, "ValidationException")
	owned := ok("/list-custom-line-items", map[string]any{"Filters": map[string]any{"AccountIds": []string{first}, "BillingGroups": []string{group}}})["CustomLineItems"].([]any)
	groupID := group[strings.LastIndex(group, "/")+1:]
	itemArn := fee.body["Arn"].(string)
	itemID := itemArn[strings.LastIndex(itemArn, "/")+1:]
	shortList := ok("/list-custom-line-items", map[string]any{"Filters": map[string]any{"Arns": []string{itemID}, "BillingGroups": []string{groupID}}})["CustomLineItems"].([]any)
	if len(shortList) != 1 || shortList[0].(map[string]any)["Arn"] != itemArn {
		t.Fatal(shortList)
	}
	if len(owned) != 2 {
		t.Fatal(owned)
	}
	for _, item := range owned {
		d := item.(map[string]any)
		if d["AccountId"] != first || d["CurrencyCode"] != "USD" || d["BillingGroupArn"] != group {
			t.Fatal(d)
		}
	}
	if got := ok("/list-custom-line-items", map[string]any{"Filters": map[string]any{"AccountIds": []string{second}}})["CustomLineItems"].([]any); len(got) != 0 {
		t.Fatal(got)
	}
	// Exercise reads against a known persisted observation before and after
	// this native organization join. The signed SDK fixture drives real CUR
	// publication separately through the public S3/CE interfaces.
	if err := h.engine.initCostExplorer(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec("INSERT INTO aws_ce_observations VALUES(?,?,?),(?,?,?)", h.now.Add(-time.Minute).Unix(), 1000, `[{"Bucket":"source","Region":"us-east-1","Bytes":63,"Tags":{}}]`, h.now.Add(time.Second).Unix(), 1000, `[{"Bucket":"source","Region":"us-east-1","Bytes":7,"Tags":{}}]`); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(2 * time.Second)
	readCost := func() map[string]any {
		t.Helper()
		rows := ok("/get-billing-group-cost-report", map[string]any{"Arn": group})["BillingGroupCostReportResults"].([]any)
		if len(rows) != 1 {
			t.Fatal(rows)
		}
		return rows[0].(map[string]any)
	}
	testConductorReportBoundaries(t, h, group, plan, first, second, payer)
	testConductorDependentStoreRecovery(t, h, group, plan, first)
	testConductorMemberOnly(t, h, plan, second, payer, func() { orgCall("RemoveAccountFromOrganization", map[string]any{"AccountId": second}) })
	totals := readCost()
	if totals["AWSCost"] != "0.007" || totals["ProformaCost"] != "2.120456" || totals["Margin"] != "2.113456" {
		t.Fatal(totals)
	}
	parts := ok("/get-billing-group-cost-report", map[string]any{"Arn": group, "GroupBy": []string{"PRODUCT_NAME", "BILLING_PERIOD"}})["BillingGroupCostReportResults"].([]any)
	if len(parts) != 2 || parts[0].(map[string]any)["ProformaCost"] != "0.007" || parts[1].(map[string]any)["ProformaCost"] != "2.113456" {
		t.Fatal(parts)
	}
	listed := ok("/list-billing-group-cost-reports", map[string]any{"Filters": map[string]any{"BillingGroupArns": []string{groupID}}})["BillingGroupCostReports"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["ProformaCost"] != totals["ProformaCost"] {
		t.Fatal(listed)
	}
	h.policy.deny["billingconductor:GetBillingGroupCostReport "+group] = true
	expect(t, bc("/get-billing-group-cost-report", map[string]any{"Arn": group}), 403, "AccessDeniedException")
	delete(h.policy.deny, "billingconductor:GetBillingGroupCostReport "+group)
	ok("/delete-custom-line-item", map[string]any{"Arn": fee.body["Arn"]})
	ok("/delete-custom-line-item", map[string]any{"Arn": credit.body["Arn"]})
	if got := readCost()["ProformaCost"]; got != "0.007" {
		t.Fatal(got)
	}
	orgCall("RemoveAccountFromOrganization", map[string]any{"AccountId": first})
	read("PRIMARY_ACCOUNT_MISSING", "1")
	ok("/delete-billing-group", map[string]any{"Arn": group})
	if len(ok("/list-billing-groups", nil)["BillingGroups"].([]any)) != 0 {
		t.Fatal("deleted group remains")
	}
	ok("/delete-pricing-plan", map[string]any{"Arn": plan})
}

func TestConductorDailyCostSurvivesCURPruning(t *testing.T) {
	h := newHarness(t, billingConductor)
	h.engine.cfg.CostExplorerMicrosPerByteDay = 100_000
	if err := h.engine.initCostExplorer(); err != nil {
		t.Fatal(err)
	}
	payer, primary := h.engine.cfg.Account, "111111111111"
	if _, err := organizations.New(h.db, payer, nil, func(context.Context, string) (func(string, string) string, error) {
		return func(string, string) string { return "allowed" }, nil
	}); err != nil {
		t.Fatal(err)
	}
	c := conductorCalls{t, h}
	c.exec("CREATE TABLE IF NOT EXISTS aws_s3_tags(bucket TEXT PRIMARY KEY,document TEXT)")
	c.exec("INSERT INTO buckets(name,region,created) VALUES('source','us-east-1','now')")
	c.exec("INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES('source','usage','text/plain','etag','now',zeroblob(1))")
	day := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	group := conductorGroup{org: "org-history", primary: primary, members: map[string]string{}}
	for _, account := range []string{payer, primary} {
		generation := account + "-generation"
		c.exec("INSERT INTO aws_org_accounts(id,generation,created) VALUES(?,?,?)", account, generation, day.UnixMilli())
		c.exec("INSERT INTO aws_org_events(org,root,management,account,parent,event,at) VALUES(?,'root',?,?,'root','JOIN',?)",
			group.org, payer, account, day.UnixMilli())
		group.members[account] = generation
	}
	// The primary leaves halfway through capture second 3. Only seconds 1
	// and 2 are wholly eligible for this group.
	c.exec("INSERT INTO aws_org_events(org,root,management,account,parent,event,at) VALUES(?,'root',?,?,'root','LEAVE',?)",
		group.org, payer, primary, day.Add(3500*time.Millisecond).UnixMilli())
	capture := func(n int) error {
		c.exec("UPDATE objects SET data=zeroblob(?)", n)
		req := request{ctx: t.Context(), e: h.engine, curDelivery: &CURDelivery{At: day.Add(time.Duration(n) * time.Second), Authorize: func(string, string) error { return nil }}}
		tx, err := h.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := req.recordCostObservation(tx); err != nil {
			return err
		}
		return tx.Commit()
	}
	for _, second := range []int{1, 2} {
		if err := capture(second); err != nil {
			t.Fatal(err)
		}
	}
	// A failed compact write must preserve the original raw observation.
	c.exec("CREATE TRIGGER ignore_cost BEFORE INSERT ON aws_conductor_observations BEGIN SELECT RAISE(IGNORE); END")
	if err := capture(3); err == nil {
		t.Fatal("capture discarded an unacknowledged cost")
	}
	var count int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_ce_observations WHERE observed IN (?,?)", day.Unix()+1, day.Unix()+2).Scan(&count); err != nil || count != 2 {
		t.Fatal(count, err)
	}
	c.exec("DROP TRIGGER ignore_cost")
	for n := 3; n <= 8; n++ {
		if err := capture(n); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := h.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	raw, err := ceSamples(t.Context(), tx, day.Unix(), day.Unix()+9)
	if err != nil || len(raw) != 2 || raw[0].At != day.Unix()+7 || raw[1].At != day.Unix()+8 {
		t.Fatal(raw, err)
	}
	if err := tx.QueryRow("SELECT count(*) FROM aws_conductor_observations").Scan(&count); err != nil || count != 3 {
		t.Fatal(count, err)
	}
	req := request{ctx: t.Context(), e: h.engine}
	cost, found, err := req.conductorObservedCost(tx, group, day, day.Add(time.Hour))
	if err != nil || !found || cost != 200_000 {
		t.Fatalf("eligible daily cost = %d, found=%v, err=%v", cost, found, err)
	}
}
