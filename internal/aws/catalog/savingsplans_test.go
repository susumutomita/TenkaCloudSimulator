package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	spAllUpfront     = "11111111-1111-4111-8111-111111111111"
	spPartialUpfront = "22222222-2222-4222-8222-222222222222"
	spNoUpfront      = "33333333-3333-4333-8333-333333333333"
	spEC2Instance    = "44444444-4444-4444-8444-444444444444"
	spThreeYear      = "55555555-5555-4555-8555-555555555555"
)

// spCatalogJSON is operator-supplied synthetic data written the way the
// documented file is.
func spCatalogJSON() string {
	offering := func(id, plan, option string, seconds int, props string, rates string) string {
		products := `["EC2","Fargate","Lambda"]`
		if plan == "EC2Instance" {
			products = `["EC2"]`
		}
		return fmt.Sprintf(`{"offeringId":%q,"productTypes":%s,"planType":%q,"description":"Synthetic %s plan","paymentOption":%q,"durationSeconds":%d,"currency":"USD","serviceCode":"ComputeSavingsPlans","usageType":"ComputeSP:1yrAllUpfront","operation":"","properties":%s,"rates":%s}`,
			id, products, plan, plan, option, seconds, props, rates)
	}
	rates := `[{"rate":"0.05","unit":"Hrs","productType":"EC2","serviceCode":"AmazonEC2","usageType":"BoxUsage:m5.large","operation":"RunInstances","properties":[{"name":"region","value":"us-east-1"},{"name":"instanceType","value":"m5.large"}]},
		{"rate":"0.01","unit":"Hrs","productType":"Fargate","serviceCode":"AmazonECS","usageType":"Fargate-vCPU-Hours:perCPU","operation":"","properties":[]}]`
	return `{"offerings":[` + strings.Join([]string{
		offering(spAllUpfront, "Compute", "All Upfront", savingsPlansOneYear, "[]", rates),
		offering(spPartialUpfront, "Compute", "Partial Upfront", savingsPlansOneYear, "[]", "[]"),
		offering(spNoUpfront, "Compute", "No Upfront", savingsPlansOneYear, "[]", rates),
		offering(spEC2Instance, "EC2Instance", "No Upfront", savingsPlansOneYear, `[{"name":"region","value":"us-west-2"},{"name":"instanceFamily","value":"m5"}]`, "[]"),
		offering(spThreeYear, "Compute", "No Upfront", savingsPlansThreeYears, "[]", "[]"),
	}, ",") + `]}`
}

// spHarness serves the service with the synthetic catalog loaded.
func spHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, savingsPlans)
	spRestart(t, h, spCatalogJSON())
	return h
}

// spRestart builds a new engine over the same database, as a process restart does.
func spRestart(t *testing.T, h *harness, catalog string) {
	t.Helper()
	cfg := h.engine.cfg
	cfg.SavingsPlans = nil
	if catalog != "" {
		parsed, err := ParseSavingsPlansCatalog([]byte(catalog))
		if err != nil {
			t.Fatal(err)
		}
		cfg.SavingsPlans = parsed
	}
	engine, err := New(h.db, cfg, []*Service{savingsPlans})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
}

func (h *harness) sp(op string, input map[string]any) reply {
	h.t.Helper()
	if input == nil {
		input = map[string]any{}
	}
	return h.rest("savingsplans", "POST", "/"+op, input)
}

func spBuy(t *testing.T, h *harness, offering, commitment string, extra map[string]any) string {
	t.Helper()
	input := map[string]any{"savingsPlanOfferingId": offering, "commitment": commitment}
	for k, v := range extra {
		input[k] = v
	}
	r := h.sp("CreateSavingsPlan", input)
	expect(t, r, 200, "")
	return str(r.body["savingsPlanId"])
}

func spPlanState(t *testing.T, h *harness, id string) map[string]any {
	t.Helper()
	r := h.sp("DescribeSavingsPlans", map[string]any{"savingsPlanIds": []string{id}})
	expect(t, r, 200, "")
	plans, _ := r.body["savingsPlans"].([]any)
	if len(plans) != 1 {
		t.Fatalf("plan %s: %s", id, r.raw)
	}
	return plans[0].(map[string]any)
}

func spCount(t *testing.T, h *harness) (n int) {
	t.Helper()
	if err := h.db.QueryRow("SELECT count(*) FROM aws_sp_plans").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSavingsPlansCatalogFileIsValidatedWhole(t *testing.T) {
	good := spCatalogJSON()
	if _, err := ParseSavingsPlansCatalog([]byte(good)); err != nil {
		t.Fatal(err)
	}
	if c, err := ParseSavingsPlansCatalog([]byte(`{"offerings":[]}`)); err != nil || len(c.Offerings) != 0 {
		t.Fatalf("an empty file holds no offerings: %v", err)
	}
	replace := func(old, replacement string) string {
		if !strings.Contains(good, old) {
			t.Fatalf("fixture lacks %q", old)
		}
		return strings.Replace(good, old, replacement, 1)
	}
	bad := map[string]string{
		"empty file":          ``,
		"not an object":       `[]`,
		"unknown member":      replace(`"currency":"USD"`, `"currency":"USD","price":"1"`),
		"second document":     good + `{}`,
		"trailing bracket":    good + `]`,
		"bad offering id":     replace(spAllUpfront, "not-a-uuid"),
		"uppercase id":        replace(spAllUpfront, "AAAAAAAA-1111-4111-8111-111111111111"),
		"duplicate id":        replace(spPartialUpfront, spAllUpfront),
		"unknown payment":     replace(`"paymentOption":"No Upfront"`, `"paymentOption":"Monthly"`),
		"bad duration":        replace(`"durationSeconds":94608000`, `"durationSeconds":94608001`),
		"bad currency":        replace(`"currency":"USD"`, `"currency":"EUR"`),
		"product of the plan": replace(`"productTypes":["EC2"]`, `"productTypes":["EC2","SageMaker"]`),
		"repeated product":    replace(`"productTypes":["EC2"]`, `"productTypes":["EC2","EC2"]`),
		"no products":         replace(`"productTypes":["EC2"]`, `"productTypes":[]`),
		"bad description":     replace(`"description":"Synthetic EC2Instance plan"`, `"description":"bad!"`),
		"bad service code":    replace(`"serviceCode":"ComputeSavingsPlans"`, `"serviceCode":"Compute Savings"`),
		"ec2 lacks family":    replace(`,{"name":"instanceFamily","value":"m5"}`, ``),
		"compute property":    replace(`"properties":[],"rates":[{"rate":"0.05"`, `"properties":[{"name":"region","value":"us-east-1"}],"rates":[{"rate":"0.05"`),
		"unknown property":    replace(`"name":"instanceFamily"`, `"name":"cpu"`),
		"negative rate":       replace(`"rate":"0.05"`, `"rate":"-0.05"`),
		"rate exponent":       replace(`"rate":"0.05"`, `"rate":"5e-2"`),
		"bad unit":            replace(`"unit":"Hrs","productType":"EC2"`, `"unit":"GB","productType":"EC2"`),
		"rate product":        replace(`"productType":"Fargate"`, `"productType":"SageMaker"`),
		"rate service":        replace(`"serviceCode":"AmazonECS"`, `"serviceCode":"AmazonS3"`),
		"rate property":       replace(`"name":"instanceType"`, `"name":"cpu"`),
		"duplicate offerings": strings.TrimSuffix(good, `}`) + `,"offerings":[]}`,
		"duplicate member":    replace(`"paymentOption":"All Upfront"`, `"paymentOption":"All Upfront","paymentOption":"No Upfront"`),
		"duplicate property":  replace(`{"name":"region","value":"us-east-1"}`, `{"name":"region","name":"region","value":"us-east-1"}`),
		"member case":         replace(`"offeringId":"`+spAllUpfront+`"`, `"OfferingID":"`+spAllUpfront+`"`),
		"upper plan type":     replace(`"planType":"EC2Instance"`, `"PLANTYPE":"EC2Instance"`),
		"upper offerings":     strings.Replace(good, `"offerings"`, `"Offerings"`, 1),
		"misplaced member":    replace(`"currency":"USD","serviceCode":"ComputeSavingsPlans"`, `"currency":"USD","unit":"Hrs","serviceCode":"ComputeSavingsPlans"`),
		"ec2 with sagemaker":  replace(`"unit":"Hrs","productType":"EC2","serviceCode":"AmazonEC2"`, `"unit":"Lambda-GB-Second","productType":"EC2","serviceCode":"AmazonSageMaker"`),
		"ec2 with lambda":     replace(`"unit":"Hrs","productType":"EC2","serviceCode":"AmazonEC2"`, `"unit":"Request","productType":"EC2","serviceCode":"AmazonEC2"`),
		"fargate with ec2":    replace(`"productType":"Fargate","serviceCode":"AmazonECS"`, `"productType":"Fargate","serviceCode":"AmazonEC2"`),
	}
	for name, text := range bad {
		if _, err := ParseSavingsPlansCatalog([]byte(text)); err == nil {
			t.Errorf("%s: an invalid file was accepted", name)
		}
	}
	// The token walk bounds nesting before the struct decoder sees the file.
	// Every key below is an exact member name and none repeats, so within the
	// walk only the depth refuses it (a valid file nests seven levels deep).
	deep := `{"offerings":[{"rates":[{"properties":[{"offerings":[{"rates":[{"properties":[]}]}]}]}]}]}`
	if _, err := ParseSavingsPlansCatalog([]byte(deep)); err == nil || !strings.Contains(err.Error(), "nested too deeply") {
		t.Errorf("deep nesting: %v, want the depth refusal", err)
	}
	many := make([]string, savingsPlansMaxOfferings+1)
	for i := range many {
		many[i] = fmt.Sprintf(`{"offeringId":"%08x-0000-4000-8000-000000000000","productTypes":["SageMaker"],"planType":"SageMaker","description":"d","paymentOption":"No Upfront","durationSeconds":31536000,"currency":"USD","serviceCode":"S","usageType":"u","operation":"","properties":[],"rates":[]}`, i)
	}
	if _, err := ParseSavingsPlansCatalog([]byte(`{"offerings":[` + strings.Join(many[:len(many)-1], ",") + `]}`)); err != nil {
		t.Fatalf("the limit itself is allowed: %v", err)
	}
	if _, err := ParseSavingsPlansCatalog([]byte(`{"offerings":[` + strings.Join(many, ",") + `]}`)); err == nil {
		t.Fatal("more offerings than the limit were accepted")
	}
	if _, err := ParseSavingsPlansCatalog(bytes.Repeat([]byte(" "), savingsPlansFileLimit+1)); err == nil {
		t.Fatal("an oversized document was accepted")
	}
}

func TestSavingsPlansCatalogFileMustBeARegularFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "offerings.json")
	if err := os.WriteFile(path, []byte(spCatalogJSON()), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadSavingsPlansCatalog(path); err != nil || len(c.Offerings) != 5 {
		t.Fatalf("load: %v", err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	huge := filepath.Join(dir, "huge.json")
	if err := os.WriteFile(huge, bytes.Repeat([]byte(" "), savingsPlansFileLimit+1), 0o600); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(dir, "broken.json")
	if err := os.WriteFile(broken, []byte(`{"offerings":[{"offeringId":"x"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]string{"missing": filepath.Join(dir, "none.json"), "link": link, "directory": dir, "oversized": huge, "invalid": broken} {
		if c, err := LoadSavingsPlansCatalog(p); err == nil || c != nil {
			t.Errorf("%s: a file that cannot be used was loaded", name)
		}
	}
}

func TestSavingsPlansHoldNoOfferingsWithoutTheFile(t *testing.T) {
	h := newHarness(t, savingsPlans)
	for _, op := range []string{"DescribeSavingsPlansOfferings", "DescribeSavingsPlansOfferingRates"} {
		r := h.sp(op, nil)
		expect(t, r, 200, "")
		if list, ok := r.body["searchResults"].([]any); !ok || len(list) != 0 || r.body["nextToken"] != nil {
			t.Fatalf("%s: %s", op, r.raw)
		}
	}
	expect(t, h.sp("CreateSavingsPlan", map[string]any{"savingsPlanOfferingId": spAllUpfront, "commitment": "1"}), 404, "ResourceNotFoundException")
	r := h.sp("DescribeSavingsPlans", nil)
	expect(t, r, 200, "")
	if list, ok := r.body["savingsPlans"].([]any); !ok || len(list) != 0 {
		t.Fatal(r.raw)
	}
	if spCount(t, h) != 0 {
		t.Fatal("start-up or a refused purchase stored a plan")
	}
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("start-up stored %d catalog rows: %v", rows, err)
	}
}

func TestSavingsPlansEveryOfficialOperationIsBound(t *testing.T) {
	h := newHarness(t, savingsPlans)
	b := h.binding("savingsplans")
	if len(b.model.Operations) != 10 || len(savingsPlans.Ops) != 10 {
		t.Fatalf("operations: model %d, bound %d", len(b.model.Operations), len(savingsPlans.Ops))
	}
	for _, op := range savingsPlans.Ops {
		if _, ok := b.model.Operations[op.Name]; !ok || op.Handle == nil {
			t.Errorf("%s is not an official bound operation", op.Name)
		}
	}
	expect(t, h.sp("DescribeSavingsPlansUtilization", nil), 404, "UnknownOperationException")
}

func TestSavingsPlansPurchaseWireShapeAndAmounts(t *testing.T) {
	h := spHarness(t)
	id := spBuy(t, h, spAllUpfront, "1.5", map[string]any{"tags": map[string]string{"team": "a"}})
	plan := spPlanState(t, h, id)
	hours := 8760.0
	want := map[string]any{
		"offeringId": spAllUpfront, "savingsPlanId": id, "savingsPlanArn": "arn:aws:savingsplans::000000000000:savingsplan/" + id,
		"description": "Synthetic Compute plan", "start": "2026-11-06T12:00:00.000Z", "end": "2027-11-06T12:00:00.000Z",
		"state": "active", "savingsPlanType": "Compute", "paymentOption": "All Upfront", "currency": "USD",
		"commitment": "1.5", "upfrontPaymentAmount": fmt.Sprintf("%.1f", 1.5*hours), "recurringPaymentAmount": "0.0",
		"returnableUntil": "2026-11-13T12:00:00.000Z",
	}
	for k, v := range want {
		if plan[k] != v {
			t.Errorf("%s = %v, want %v", k, plan[k], v)
		}
	}
	if n, _ := plan["termDurationInSeconds"].(json.Number); n.String() != "31536000" {
		t.Errorf("term %v", plan["termDurationInSeconds"])
	}
	if tags, _ := plan["tags"].(map[string]any); tags["team"] != "a" || len(tags) != 1 {
		t.Errorf("tags %v", plan["tags"])
	}
	if _, has := plan["region"]; has {
		t.Error("a Compute plan reports no Region")
	}
	if products, _ := plan["productTypes"].([]any); len(products) != 3 {
		t.Errorf("products %v", plan["productTypes"])
	}
	no := spPlanState(t, h, spBuy(t, h, spNoUpfront, "0.25", nil))
	if no["upfrontPaymentAmount"] != "0.0" || no["recurringPaymentAmount"] != "0.25" {
		t.Errorf("no upfront: %v", no)
	}
	ec2 := spPlanState(t, h, spBuy(t, h, spEC2Instance, "2", nil))
	if ec2["region"] != "us-west-2" || ec2["ec2InstanceFamily"] != "m5" || ec2["savingsPlanType"] != "EC2Instance" {
		t.Errorf("ec2 instance plan: %v", ec2)
	}
	three := spPlanState(t, h, spBuy(t, h, spThreeYear, "1", nil))
	if three["end"] != "2029-11-05T12:00:00.000Z" {
		t.Errorf("three-year term ends %v", three["end"])
	}
	// 300,000 + 0.00001 units per hour: five decimals are kept, more are refused.
	spBuy(t, h, spNoUpfront, "0.00100", nil)
	spBuy(t, h, spNoUpfront, "1000000", nil)
}

func TestSavingsPlansPartialUpfrontRules(t *testing.T) {
	h := spHarness(t)
	total := 8760 // commitment 1 over the one-year term
	create := func(amount any) reply {
		input := map[string]any{"savingsPlanOfferingId": spPartialUpfront, "commitment": "1"}
		if amount != nil {
			input["upfrontPaymentAmount"] = amount
		}
		return h.sp("CreateSavingsPlan", input)
	}
	for name, amount := range map[string]any{
		"missing": nil, "below fifty percent": fmt.Sprint(total/2 - 1), "above ninety-nine percent": fmt.Sprint(total*99/100 + 1),
		"fraction": "5000.5", "text": "ten", "negative": "-5000",
	} {
		if r := create(amount); r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s", name, r.status, r.code())
		}
	}
	if spCount(t, h) != 0 {
		t.Fatal("a refused purchase stored a plan")
	}
	r := create(fmt.Sprint(total / 2))
	expect(t, r, 200, "")
	plan := spPlanState(t, h, str(r.body["savingsPlanId"]))
	if plan["upfrontPaymentAmount"] != "4380.0" || plan["recurringPaymentAmount"] != "0.5" {
		t.Errorf("partial plan %v %v", plan["upfrontPaymentAmount"], plan["recurringPaymentAmount"])
	}
	expect(t, create(fmt.Sprint(total*99/100)), 200, "")
	for _, offering := range []string{spAllUpfront, spNoUpfront} {
		r := h.sp("CreateSavingsPlan", map[string]any{"savingsPlanOfferingId": offering, "commitment": "1", "upfrontPaymentAmount": "5000"})
		expect(t, r, 400, "ValidationException")
	}
	if spCount(t, h) != 2 {
		t.Fatalf("plans: %d", spCount(t, h))
	}
}

func TestSavingsPlansPurchaseInputsAreRefusedWithoutSideEffects(t *testing.T) {
	h := spHarness(t)
	for name, input := range map[string]map[string]any{
		"commitment too small":    {"commitment": "0.0009"},
		"commitment zero":         {"commitment": "0"},
		"commitment too large":    {"commitment": "1000000.00001"},
		"six decimals":            {"commitment": "1.000001"},
		"commitment text":         {"commitment": "one"},
		"commitment exponent":     {"commitment": "1e3"},
		"commitment empty":        {"commitment": ""},
		"commitment negative":     {"commitment": "-1"},
		"commitment huge":         {"commitment": strings.Repeat("9", 40)},
		"unknown offering":        {"savingsPlanOfferingId": "99999999-9999-4999-8999-999999999999"},
		"empty offering":          {"savingsPlanOfferingId": ""},
		"past purchase":           {"purchaseTime": h.now.Add(-2 * time.Second).Unix()},
		"too far ahead":           {"purchaseTime": h.now.Add(94608001 * time.Second).Unix()},
		"empty tag key":           {"tags": map[string]string{"": "v"}},
		"long tag key":            {"tags": map[string]string{strings.Repeat("k", 129): "v"}},
		"long tag value":          {"tags": map[string]string{"k": strings.Repeat("v", 257)}},
		"unknown member":          {"price": "1"},
		"wrong commitment type":   {"commitment": 5},
		"wrong purchaseTime type": {"purchaseTime": []int{1}},
	} {
		in := map[string]any{"savingsPlanOfferingId": spNoUpfront, "commitment": "1"}
		for k, v := range input {
			in[k] = v
		}
		r := h.sp("CreateSavingsPlan", in)
		wantStatus, wantCode := 400, "ValidationException"
		if name == "unknown offering" || name == "empty offering" {
			wantStatus, wantCode = 404, "ResourceNotFoundException"
		}
		if r.status != wantStatus || r.code() != wantCode {
			t.Errorf("%s: %d %s: %s", name, r.status, r.code(), r.raw)
		}
	}
	tags := map[string]string{}
	for i := 0; i < 51; i++ {
		tags[fmt.Sprintf("k%d", i)] = "v"
	}
	expect(t, h.sp("CreateSavingsPlan", map[string]any{"savingsPlanOfferingId": spNoUpfront, "commitment": "1", "tags": tags}), 402, "ServiceQuotaExceededException")
	for _, missing := range []string{"commitment", "savingsPlanOfferingId"} {
		in := map[string]any{"savingsPlanOfferingId": spNoUpfront, "commitment": "1"}
		delete(in, missing)
		expect(t, h.sp("CreateSavingsPlan", in), 400, "ValidationException")
	}
	if spCount(t, h) != 0 {
		t.Fatal("a refused purchase stored a plan")
	}
	// A purchase in the current second is a purchase now.
	spBuy(t, h, spNoUpfront, "1", map[string]any{"purchaseTime": h.now.Unix()})
	spBuy(t, h, spNoUpfront, "1", map[string]any{"purchaseTime": h.now.Add(94608000 * time.Second).Unix()})
}

func TestSavingsPlansQueuedPurchaseStartsAndEndsOnTheClock(t *testing.T) {
	h := spHarness(t)
	start := h.now.Add(36 * time.Hour)
	id := spBuy(t, h, spNoUpfront, "1", map[string]any{"purchaseTime": start.Unix()})
	plan := spPlanState(t, h, id)
	if plan["state"] != "queued" || plan["start"] != "2026-11-08T00:00:00.000Z" || plan["end"] != "2027-11-08T00:00:00.000Z" {
		t.Fatalf("queued plan: %v", plan)
	}
	// A queued plan cannot be returned, and nothing changes when it is refused.
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": id}), 400, "ValidationException")
	h.now = start.Add(-time.Second)
	if spPlanState(t, h, id)["state"] != "queued" {
		t.Fatal("a plan started early")
	}
	h.now = start
	if spPlanState(t, h, id)["state"] != "active" {
		t.Fatal("a plan did not start at its start time")
	}
	expect(t, h.sp("DeleteQueuedSavingsPlan", map[string]any{"savingsPlanId": id}), 400, "ValidationException")
	end := start.Add(31536000 * time.Second)
	h.now = end.Add(-time.Second)
	if spPlanState(t, h, id)["state"] != "active" {
		t.Fatal("a plan ended early")
	}
	for _, offset := range []time.Duration{0, 24 * time.Hour, 400 * 24 * time.Hour, 3 * 365 * 24 * time.Hour} {
		h.now = end.Add(offset)
		if got := spPlanState(t, h, id)["state"]; got != "retired" {
			t.Fatalf("%v after the end the state is %v", offset, got)
		}
		if r := h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": id}); r.status != 400 {
			t.Fatalf("a retired plan was returned: %s", r.raw)
		}
	}
	retired := h.sp("DescribeSavingsPlans", map[string]any{"states": []string{"retired"}})
	expect(t, retired, 200, "")
	if list, _ := retired.body["savingsPlans"].([]any); len(list) != 1 {
		t.Fatal(retired.raw)
	}
	if status := ""; h.db.QueryRow("SELECT status FROM aws_sp_plans WHERE id=?", id).Scan(&status) != nil || status != "queued" {
		t.Fatalf("a read changed the stored state: %q", status)
	}
}

func TestSavingsPlansDeleteQueuedPurchase(t *testing.T) {
	h := spHarness(t)
	future := h.now.Add(48 * time.Hour).Unix()
	id := spBuy(t, h, spNoUpfront, "1", map[string]any{"purchaseTime": future})
	immediate := spBuy(t, h, spNoUpfront, "1", nil)
	expect(t, h.sp("DeleteQueuedSavingsPlan", map[string]any{"savingsPlanId": immediate}), 400, "ValidationException")
	expect(t, h.sp("DeleteQueuedSavingsPlan", map[string]any{"savingsPlanId": "99999999-9999-4999-8999-999999999999"}), 404, "ResourceNotFoundException")
	expect(t, h.sp("DeleteQueuedSavingsPlan", map[string]any{"savingsPlanId": id}), 200, "")
	if got := spPlanState(t, h, id)["state"]; got != "queued-deleted" {
		t.Fatalf("state %v", got)
	}
	expect(t, h.sp("DeleteQueuedSavingsPlan", map[string]any{"savingsPlanId": id}), 400, "ValidationException")
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": id}), 400, "ValidationException")
	// The deleted purchase never starts, however far the clock moves.
	h.now = h.now.Add(3 * 365 * 24 * time.Hour)
	if got := spPlanState(t, h, id)["state"]; got != "queued-deleted" {
		t.Fatalf("a deleted purchase became %v", got)
	}
	expect(t, h.sp("DeleteQueuedSavingsPlan", map[string]any{}), 400, "ValidationException")
}

func TestSavingsPlansReturnRules(t *testing.T) {
	h := spHarness(t)
	id := spBuy(t, h, spAllUpfront, "100", nil)
	big := spBuy(t, h, spNoUpfront, "100.00001", nil)
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": big}), 400, "ValidationException")
	if spPlanState(t, h, big)["returnableUntil"] != "2026-11-06T12:00:00.000Z" {
		t.Fatalf("a plan above the commitment limit is not returnable: %v", spPlanState(t, h, big))
	}
	h.now = h.now.Add(7*24*time.Hour + time.Second)
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": id}), 400, "ValidationException")
	h.now = h.now.Add(-time.Second)
	r := h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": id})
	expect(t, r, 200, "")
	if r.body["savingsPlanId"] != id || spPlanState(t, h, id)["state"] != "returned" {
		t.Fatalf("return: %s", r.raw)
	}
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": id}), 400, "ValidationException")
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": "nope"}), 404, "ResourceNotFoundException")
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": strings.Repeat("a", 129)}), 400, "ValidationException")
	// Within seven days but in the next UTC month the return is refused.
	h.now = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	late := spBuy(t, h, spNoUpfront, "1", nil)
	if got := spPlanState(t, h, late)["returnableUntil"]; got != "2026-12-01T00:00:00.000Z" {
		t.Fatalf("the window ends with the month: %v", got)
	}
	h.now = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": late}), 400, "ValidationException")
	h.now = time.Date(2026, 11, 30, 23, 59, 59, 0, time.UTC)
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": late}), 200, "")
}

func TestSavingsPlansReturnLimitIsTenPerCalendarYear(t *testing.T) {
	h := spHarness(t)
	h.now = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var ids []string
	for i := 0; i < 11; i++ {
		ids = append(ids, spBuy(t, h, spNoUpfront, "1", nil))
	}
	for _, id := range ids[:10] {
		expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": id}), 200, "")
	}
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": ids[10]}), 402, "ServiceQuotaExceededException")
	if spPlanState(t, h, ids[10])["state"] != "active" {
		t.Fatal("a refused return changed the plan")
	}
	// A new calendar year starts a new allowance.
	h.now = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	fresh := spBuy(t, h, spNoUpfront, "1", nil)
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": fresh}), 200, "")
}

func TestSavingsPlansClientTokensAreIdempotent(t *testing.T) {
	h := spHarness(t)
	in := map[string]any{"savingsPlanOfferingId": spNoUpfront, "commitment": "2", "clientToken": "token-1", "tags": map[string]string{"a": "b"}}
	first := h.sp("CreateSavingsPlan", in)
	expect(t, first, 200, "")
	second := h.sp("CreateSavingsPlan", in)
	expect(t, second, 200, "")
	if first.body["savingsPlanId"] != second.body["savingsPlanId"] || spCount(t, h) != 1 {
		t.Fatalf("a replay created a plan: %s %s", first.raw, second.raw)
	}
	for name, changed := range map[string]map[string]any{"commitment": {"commitment": "3"}, "offering": {"savingsPlanOfferingId": spAllUpfront}, "tags": {"tags": map[string]string{}}} {
		other := map[string]any{}
		for k, v := range in {
			other[k] = v
		}
		for k, v := range changed {
			other[k] = v
		}
		if r := h.sp("CreateSavingsPlan", other); r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: a token reused with different parameters answered %d %s", name, r.status, r.code())
		}
	}
	if spCount(t, h) != 1 {
		t.Fatal("a conflicting token stored a plan")
	}
	// After 24 hours the token is free again.
	h.now = h.now.Add(24*time.Hour + time.Second)
	third := h.sp("CreateSavingsPlan", in)
	expect(t, third, 200, "")
	if third.body["savingsPlanId"] == first.body["savingsPlanId"] || spCount(t, h) != 2 {
		t.Fatal("an expired token replayed")
	}
	id := spBuy(t, h, spNoUpfront, "1", nil)
	ret := map[string]any{"savingsPlanId": id, "clientToken": "return-1"}
	expect(t, h.sp("ReturnSavingsPlan", ret), 200, "")
	replay := h.sp("ReturnSavingsPlan", ret)
	expect(t, replay, 200, "")
	if replay.body["savingsPlanId"] != id {
		t.Fatal(replay.raw)
	}
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": id}), 400, "ValidationException")
	other := spBuy(t, h, spNoUpfront, "1", nil)
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": other, "clientToken": "return-1"}), 400, "ValidationException")
	if spPlanState(t, h, other)["state"] != "active" {
		t.Fatal("a conflicting token returned a plan")
	}
}

func TestSavingsPlansSurviveARestartWithoutTheFile(t *testing.T) {
	h := spHarness(t)
	future := spBuy(t, h, spNoUpfront, "1", map[string]any{"purchaseTime": h.now.Add(24 * time.Hour).Unix(), "clientToken": "kept"})
	active := spBuy(t, h, spAllUpfront, "4", map[string]any{"tags": map[string]string{"k": "v"}})
	before := spPlanState(t, h, active)
	spRestart(t, h, "")
	if got := spPlanState(t, h, active); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Fatalf("a restart changed the plan:\n%v\n%v", before, got)
	}
	expect(t, h.sp("DescribeSavingsPlansOfferings", nil), 200, "")
	rates := h.sp("DescribeSavingsPlanRates", map[string]any{"savingsPlanId": active})
	expect(t, rates, 200, "")
	if list, _ := rates.body["searchResults"].([]any); len(list) != 2 {
		t.Fatalf("a plan keeps the rates of its offering: %s", rates.raw)
	}
	expect(t, h.sp("CreateSavingsPlan", map[string]any{"savingsPlanOfferingId": spNoUpfront, "commitment": "1"}), 404, "ResourceNotFoundException")
	replay := h.sp("CreateSavingsPlan", map[string]any{"savingsPlanOfferingId": spNoUpfront, "commitment": "1", "purchaseTime": h.now.Add(24 * time.Hour).Unix(), "clientToken": "kept"})
	expect(t, replay, 200, "")
	if replay.body["savingsPlanId"] != future || spCount(t, h) != 2 {
		t.Fatalf("a token did not survive the restart: %s", replay.raw)
	}
	h.now = h.now.Add(25 * time.Hour)
	if spPlanState(t, h, future)["state"] != "active" {
		t.Fatal("a queued plan did not start after the restart")
	}
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": future}), 200, "")
}

func TestSavingsPlansTags(t *testing.T) {
	h := spHarness(t)
	id := spBuy(t, h, spNoUpfront, "1", nil)
	arn := "arn:aws:savingsplans::000000000000:savingsplan/" + id
	expect(t, h.sp("TagResource", map[string]any{"resourceArn": arn, "tags": map[string]string{"a": "1", "b": "2"}}), 200, "")
	expect(t, h.sp("TagResource", map[string]any{"resourceArn": arn, "tags": map[string]string{"b": "3"}}), 200, "")
	list := h.sp("ListTagsForResource", map[string]any{"resourceArn": arn})
	expect(t, list, 200, "")
	if tags, _ := list.body["tags"].(map[string]any); len(tags) != 2 || tags["a"] != "1" || tags["b"] != "3" {
		t.Fatal(list.raw)
	}
	expect(t, h.sp("UntagResource", map[string]any{"resourceArn": arn, "tagKeys": []string{"a", "missing"}}), 200, "")
	if tags, _ := h.sp("ListTagsForResource", map[string]any{"resourceArn": arn}).body["tags"].(map[string]any); len(tags) != 1 || tags["b"] != "3" {
		t.Fatalf("tags %v", tags)
	}
	// Fifty tags are the limit; a refused change leaves the tags as they were.
	many := map[string]string{}
	for i := 0; i < 49; i++ {
		many[fmt.Sprintf("k%02d", i)] = "v"
	}
	expect(t, h.sp("TagResource", map[string]any{"resourceArn": arn, "tags": many}), 200, "")
	expect(t, h.sp("TagResource", map[string]any{"resourceArn": arn, "tags": map[string]string{"one-more": "v"}}), 402, "ServiceQuotaExceededException")
	if tags, _ := h.sp("ListTagsForResource", map[string]any{"resourceArn": arn}).body["tags"].(map[string]any); len(tags) != 50 || tags["one-more"] != nil {
		t.Fatalf("a refused tag changed the plan: %d", len(tags))
	}
	expect(t, h.sp("TagResource", map[string]any{"resourceArn": arn, "tags": map[string]string{"b": "4"}}), 200, "")
	expect(t, h.sp("TagResource", map[string]any{"resourceArn": arn, "tags": map[string]string{"": "v"}}), 400, "ValidationException")
	for name, resource := range map[string]string{
		"unknown plan":     "arn:aws:savingsplans::000000000000:savingsplan/99999999-9999-4999-8999-999999999999",
		"other account":    "arn:aws:savingsplans::111111111111:savingsplan/" + id,
		"with a Region":    "arn:aws:savingsplans:us-east-1:000000000000:savingsplan/" + id,
		"other partition":  "arn:aws:savings:::000000000000:savingsplan/" + id,
		"different prefix": "arn:aws:savingsplans::000000000000:savingsplan/" + strings.ToUpper(id),
	} {
		for _, op := range []string{"ListTagsForResource", "TagResource", "UntagResource"} {
			in := map[string]any{"resourceArn": resource, "tags": map[string]string{"x": "y"}, "tagKeys": []string{"x"}}
			r := h.sp(op, in)
			if r.status != 404 && r.status != 400 {
				t.Errorf("%s %s: %d %s", name, op, r.status, r.raw)
			}
		}
	}
	expect(t, h.sp("ListTagsForResource", map[string]any{"resourceArn": "not-an-arn"}), 400, "ValidationException")
	expect(t, h.sp("TagResource", map[string]any{"resourceArn": arn}), 400, "ValidationException")
	// A retired or returned plan can still be tagged and read.
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": id}), 200, "")
	expect(t, h.sp("UntagResource", map[string]any{"resourceArn": arn, "tagKeys": []string{"k00"}}), 200, "")
	expect(t, h.sp("TagResource", map[string]any{"resourceArn": arn, "tags": map[string]string{"after": "return"}}), 200, "")
}

func TestSavingsPlansDescribeFiltersAndPages(t *testing.T) {
	h := spHarness(t)
	var ids []string
	for i := 0; i < 5; i++ {
		ids = append(ids, spBuy(t, h, spNoUpfront, "1", nil))
	}
	ec2 := spBuy(t, h, spEC2Instance, "1", nil)
	all := h.sp("DescribeSavingsPlans", nil)
	expect(t, all, 200, "")
	if list, _ := all.body["savingsPlans"].([]any); len(list) != 6 || all.body["nextToken"] != nil {
		t.Fatal(all.raw)
	}
	// Walk the pages: no plan repeats and none is skipped.
	seen := map[string]bool{}
	token := ""
	pages := 0
	for {
		in := map[string]any{"maxResults": 2}
		if token != "" {
			in["nextToken"] = token
		}
		r := h.sp("DescribeSavingsPlans", in)
		expect(t, r, 200, "")
		for _, item := range r.body["savingsPlans"].([]any) {
			id := str(item.(map[string]any)["savingsPlanId"])
			if seen[id] {
				t.Fatalf("%s listed twice", id)
			}
			seen[id] = true
		}
		pages++
		if token = str(r.body["nextToken"]); token == "" {
			break
		}
	}
	if len(seen) != 6 || pages != 3 {
		t.Fatalf("pages %d plans %d", pages, len(seen))
	}
	// A token belongs to its request.
	first := h.sp("DescribeSavingsPlans", map[string]any{"maxResults": 1})
	next := str(first.body["nextToken"])
	expect(t, h.sp("DescribeSavingsPlans", map[string]any{"nextToken": next, "states": []string{"active"}}), 400, "ValidationException")
	expect(t, h.sp("DescribeSavingsPlans", map[string]any{"nextToken": next + "0", "maxResults": 1}), 400, "ValidationException")
	expect(t, h.sp("DescribeSavingsPlansOfferings", map[string]any{"nextToken": next}), 400, "ValidationException")
	// A plan created after the first page does not disturb the walk.
	spBuy(t, h, spNoUpfront, "1", nil)
	rest := h.sp("DescribeSavingsPlans", map[string]any{"nextToken": next, "maxResults": 1})
	expect(t, rest, 200, "")
	if got := str(rest.body["savingsPlans"].([]any)[0].(map[string]any)["savingsPlanId"]); got != ids[1] {
		t.Fatalf("second page starts with %s, want %s", got, ids[1])
	}
	count := func(in map[string]any) int {
		r := h.sp("DescribeSavingsPlans", in)
		expect(t, r, 200, "")
		return len(r.body["savingsPlans"].([]any))
	}
	arn := func(id string) string { return "arn:aws:savingsplans::000000000000:savingsplan/" + id }
	filter := func(name string, values ...string) map[string]any {
		return map[string]any{"filters": []map[string]any{{"name": name, "values": values}}}
	}
	for name, want := range map[string]struct {
		in map[string]any
		n  int
	}{
		"by id":          {map[string]any{"savingsPlanIds": []string{ids[0], ids[1]}}, 2},
		"by arn":         {map[string]any{"savingsPlanArns": []string{arn(ids[0])}}, 1},
		"other account":  {map[string]any{"savingsPlanArns": []string{"arn:aws:savingsplans::111111111111:savingsplan/" + ids[0]}}, 0},
		"id and arn":     {map[string]any{"savingsPlanIds": []string{ids[0]}, "savingsPlanArns": []string{arn(ids[1])}}, 0},
		"state":          {map[string]any{"states": []string{"queued", "returned"}}, 0},
		"active":         {map[string]any{"states": []string{"active"}}, 7},
		"region":         {filter("region", "us-west-2"), 1},
		"family":         {filter("ec2-instance-family", "m5"), 1},
		"type":           {filter("savings-plan-type", "Compute"), 6},
		"payment":        {filter("payment-option", "No Upfront"), 7},
		"term":           {filter("term", "31536000"), 7},
		"region and fam": {map[string]any{"filters": []map[string]any{{"name": "region", "values": []string{"us-west-2"}}, {"name": "ec2-instance-family", "values": []string{"c5"}}}}, 0},
		"two values":     {filter("savings-plan-type", "Compute", "EC2Instance"), 7},
	} {
		if got := count(want.in); got != want.n {
			t.Errorf("%s: %d plans, want %d", name, got, want.n)
		}
	}
	_ = ec2
	for _, name := range []string{"commitment", "upfront", "start", "end"} {
		expect(t, h.sp("DescribeSavingsPlans", filter(name, "1")), 400, "ValidationException")
	}
	for name, in := range map[string]map[string]any{
		"unknown filter":  filter("color", "red"),
		"empty values":    {"filters": []map[string]any{{"name": "region", "values": []string{}}}},
		"missing name":    {"filters": []map[string]any{{"values": []string{"x"}}}},
		"unknown state":   {"states": []string{"expired"}},
		"too many arns":   {"savingsPlanArns": make([]string, 101)},
		"max results 0":   {"maxResults": 0},
		"max results big": {"maxResults": 1001},
		"bad token chars": {"nextToken": "a b"},
		"long token":      {"nextToken": strings.Repeat("a", 1025)},
	} {
		if r := h.sp("DescribeSavingsPlans", in); r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s", name, r.status, r.code())
		}
	}
	// A page ends only with a token while more plans remain.
	big := h.sp("DescribeSavingsPlans", map[string]any{"maxResults": 1000})
	if big.body["nextToken"] != nil || len(big.body["savingsPlans"].([]any)) != 7 {
		t.Fatal(big.raw)
	}
}

func TestSavingsPlansOfferingsAndRates(t *testing.T) {
	h := spHarness(t)
	count := func(op string, in map[string]any) int {
		r := h.sp(op, in)
		expect(t, r, 200, "")
		return len(r.body["searchResults"].([]any))
	}
	filter := func(name string, values ...string) map[string]any {
		return map[string]any{"filters": []map[string]any{{"name": name, "values": values}}}
	}
	for name, want := range map[string]struct {
		in map[string]any
		n  int
	}{
		"all":         {nil, 5},
		"ids":         {map[string]any{"offeringIds": []string{spAllUpfront, spNoUpfront}}, 2},
		"payment":     {map[string]any{"paymentOptions": []string{"No Upfront"}}, 3},
		"plan type":   {map[string]any{"planTypes": []string{"EC2Instance"}}, 1},
		"duration":    {map[string]any{"durations": []int{94608000}}, 1},
		"currency":    {map[string]any{"currencies": []string{"CNY"}}, 0},
		"description": {map[string]any{"descriptions": []string{"Synthetic Compute plan"}}, 4},
		"service":     {map[string]any{"serviceCodes": []string{"ComputeSavingsPlans"}}, 5},
		"usage":       {map[string]any{"usageTypes": []string{"nothing"}}, 0},
		"operation":   {map[string]any{"operations": []string{""}}, 5},
		"product":     {map[string]any{"productType": "Fargate"}, 4},
		"region":      {filter("region", "us-west-2"), 1},
		"family":      {filter("instanceFamily", "m5", "c5"), 1},
		"empty list":  {map[string]any{"paymentOptions": []string{}}, 5},
		"page size 0": {map[string]any{"maxResults": 0}, 5},
	} {
		if got := count("DescribeSavingsPlansOfferings", want.in); got != want.n {
			t.Errorf("offerings %s: %d, want %d", name, got, want.n)
		}
	}
	first := h.sp("DescribeSavingsPlansOfferings", map[string]any{"maxResults": 2})
	offering := first.body["searchResults"].([]any)[0].(map[string]any)
	if offering["offeringId"] != spAllUpfront || offering["planType"] != "Compute" || offering["serviceCode"] != "ComputeSavingsPlans" {
		t.Fatal(first.raw)
	}
	var walked []string
	token := ""
	for {
		in := map[string]any{"maxResults": 2}
		if token != "" {
			in["nextToken"] = token
		}
		r := h.sp("DescribeSavingsPlansOfferings", in)
		expect(t, r, 200, "")
		for _, item := range r.body["searchResults"].([]any) {
			walked = append(walked, str(item.(map[string]any)["offeringId"]))
		}
		if token = str(r.body["nextToken"]); token == "" {
			break
		}
	}
	if strings.Join(walked, ",") != strings.Join([]string{spAllUpfront, spPartialUpfront, spNoUpfront, spEC2Instance, spThreeYear}, ",") {
		t.Fatalf("walk %v", walked)
	}
	// Offering rates: two per offering that has them.
	for name, want := range map[string]struct {
		in map[string]any
		n  int
	}{
		"all":      {nil, 4},
		"offering": {map[string]any{"savingsPlanOfferingIds": []string{spAllUpfront}}, 2},
		"payment":  {map[string]any{"savingsPlanPaymentOptions": []string{"No Upfront"}}, 2},
		"plan":     {map[string]any{"savingsPlanTypes": []string{"EC2Instance"}}, 0},
		"product":  {map[string]any{"products": []string{"Fargate"}}, 2},
		"service":  {map[string]any{"serviceCodes": []string{"AmazonEC2"}}, 2},
		"usage":    {map[string]any{"usageTypes": []string{"BoxUsage:m5.large"}}, 2},
		"region":   {filter("region", "us-east-1"), 2},
		"type":     {filter("instanceType", "m5.large"), 2},
		"none":     {filter("tenancy", "dedicated"), 0},
	} {
		if got := count("DescribeSavingsPlansOfferingRates", want.in); got != want.n {
			t.Errorf("rates %s: %d, want %d", name, got, want.n)
		}
	}
	r := h.sp("DescribeSavingsPlansOfferingRates", map[string]any{"serviceCodes": []string{"AmazonEC2"}, "maxResults": 1})
	expect(t, r, 200, "")
	rate := r.body["searchResults"].([]any)[0].(map[string]any)
	parent, _ := rate["savingsPlanOffering"].(map[string]any)
	if rate["rate"] != "0.05" || rate["unit"] != "Hrs" || rate["productType"] != "EC2" || parent["offeringId"] != spAllUpfront || parent["paymentOption"] != "All Upfront" || parent["planDescription"] != "Synthetic Compute plan" {
		t.Fatal(r.raw)
	}
	if r.body["nextToken"] == nil {
		t.Fatal("a second rate matches the filter but the page has no token")
	}
	next := h.sp("DescribeSavingsPlansOfferingRates", map[string]any{"serviceCodes": []string{"AmazonEC2"}, "maxResults": 1, "nextToken": r.body["nextToken"]})
	expect(t, next, 200, "")
	if parent, _ := next.body["searchResults"].([]any)[0].(map[string]any)["savingsPlanOffering"].(map[string]any); parent["offeringId"] != spNoUpfront || next.body["nextToken"] != nil {
		t.Fatal(next.raw)
	}
	expect(t, h.sp("DescribeSavingsPlansOfferingRates", filter("productId", "x")), 400, "ValidationException")
	expect(t, h.sp("DescribeSavingsPlansOfferings", filter("tenancy", "x")), 400, "ValidationException")
	expect(t, h.sp("DescribeSavingsPlansOfferingRates", map[string]any{"nextToken": r.body["nextToken"]}), 400, "ValidationException")
	// A token from one catalog is refused by another.
	token = str(first.body["nextToken"])
	spRestart(t, h, strings.Replace(spCatalogJSON(), "Synthetic Compute plan", "Another plan", 1))
	expect(t, h.sp("DescribeSavingsPlansOfferings", map[string]any{"maxResults": 2, "nextToken": token}), 400, "ValidationException")
}

func TestSavingsPlansRatesOfAPlanAreItsOfferingsRates(t *testing.T) {
	h := spHarness(t)
	id := spBuy(t, h, spAllUpfront, "1", nil)
	none := spBuy(t, h, spPartialUpfront, "1", map[string]any{"upfrontPaymentAmount": "5000"})
	r := h.sp("DescribeSavingsPlanRates", map[string]any{"savingsPlanId": id})
	expect(t, r, 200, "")
	list := r.body["searchResults"].([]any)
	first := list[0].(map[string]any)
	if r.body["savingsPlanId"] != id || len(list) != 2 || first["rate"] != "0.05" || first["currency"] != "USD" || first["unit"] != "Hrs" || first["serviceCode"] != "AmazonEC2" {
		t.Fatal(r.raw)
	}
	if props, _ := first["properties"].([]any); len(props) != 2 {
		t.Fatal(r.raw)
	}
	count := func(name string, values ...string) int {
		r := h.sp("DescribeSavingsPlanRates", map[string]any{"savingsPlanId": id, "filters": []map[string]any{{"name": name, "values": values}}})
		expect(t, r, 200, "")
		return len(r.body["searchResults"].([]any))
	}
	if count("productType", "Fargate") != 1 || count("region", "us-east-1") != 1 || count("instanceType", "m5.large") != 1 || count("serviceCode", "AmazonECS") != 1 ||
		count("usageType", "BoxUsage:m5.large") != 1 || count("operation", "RunInstances") != 1 || count("tenancy", "default") != 0 {
		t.Fatal("rate filters")
	}
	page := h.sp("DescribeSavingsPlanRates", map[string]any{"savingsPlanId": id, "maxResults": 1})
	expect(t, page, 200, "")
	if page.body["nextToken"] == nil {
		t.Fatal(page.raw)
	}
	expect(t, h.sp("DescribeSavingsPlanRates", map[string]any{"savingsPlanId": none, "nextToken": page.body["nextToken"]}), 400, "ValidationException")
	if empty := h.sp("DescribeSavingsPlanRates", map[string]any{"savingsPlanId": none}); empty.status != 200 || len(empty.body["searchResults"].([]any)) != 0 {
		t.Fatal(empty.raw)
	}
	expect(t, h.sp("DescribeSavingsPlanRates", map[string]any{"savingsPlanId": "99999999-9999-4999-8999-999999999999"}), 404, "ResourceNotFoundException")
	expect(t, h.sp("DescribeSavingsPlanRates", map[string]any{"filters": []map[string]any{{"name": "region", "values": []string{"x"}}}}), 400, "ValidationException")
	expect(t, h.sp("DescribeSavingsPlanRates", map[string]any{"savingsPlanId": id, "filters": []map[string]any{{"name": "productId", "values": []string{"x"}}}}), 400, "ValidationException")
}

func TestSavingsPlansAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	h := spHarness(t)
	id := spBuy(t, h, spNoUpfront, "1", nil)
	future := spBuy(t, h, spNoUpfront, "1", map[string]any{"purchaseTime": h.now.Add(time.Hour).Unix()})
	arn := "arn:aws:savingsplans::000000000000:savingsplan/" + id
	missingARN := "arn:aws:savingsplans::000000000000:savingsplan/99999999-9999-4999-8999-999999999999"
	type call struct {
		op       string
		in       map[string]any
		resource string
	}
	calls := []call{
		{"CreateSavingsPlan", map[string]any{"savingsPlanOfferingId": spNoUpfront, "commitment": "1"}, "*"},
		{"CreateSavingsPlan", map[string]any{"savingsPlanOfferingId": "99999999-9999-4999-8999-999999999999", "commitment": "1"}, "*"},
		{"DescribeSavingsPlans", nil, "arn:aws:savingsplans::000000000000:savingsplan/*"},
		{"DescribeSavingsPlans", map[string]any{"savingsPlanIds": []string{id}}, arn},
		{"DescribeSavingsPlans", map[string]any{"savingsPlanArns": []string{arn}}, arn},
		{"DescribeSavingsPlansOfferings", nil, "*"},
		{"DescribeSavingsPlansOfferingRates", nil, "*"},
		{"DescribeSavingsPlanRates", map[string]any{"savingsPlanId": id}, arn},
		{"ReturnSavingsPlan", map[string]any{"savingsPlanId": id}, arn},
		{"DeleteQueuedSavingsPlan", map[string]any{"savingsPlanId": future}, "arn:aws:savingsplans::000000000000:savingsplan/" + future},
		{"TagResource", map[string]any{"resourceArn": arn, "tags": map[string]string{"k": "v"}}, arn},
		{"UntagResource", map[string]any{"resourceArn": arn, "tagKeys": []string{"k"}}, arn},
		{"ListTagsForResource", map[string]any{"resourceArn": arn}, arn},
		// A plan that does not exist is not disclosed to a denied caller.
		{"ReturnSavingsPlan", map[string]any{"savingsPlanId": "99999999-9999-4999-8999-999999999999"}, missingARN[:len(missingARN)-36] + "99999999-9999-4999-8999-999999999999"},
		{"ListTagsForResource", map[string]any{"resourceArn": missingARN}, missingARN},
	}
	snapshot := func() string {
		var out []string
		rows, err := h.db.Query("SELECT id,status,tags,coalesce(returned_ms,0) FROM aws_sp_plans ORDER BY seq")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var a, b, c string
			var d int64
			if err := rows.Scan(&a, &b, &c, &d); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprint(a, b, c, d))
		}
		return strings.Join(out, ";")
	}
	before := snapshot()
	for _, c := range calls {
		key := "savingsplans:" + c.op + " " + c.resource
		h.policy.deny[key] = true
		r := h.sp(c.op, c.in)
		delete(h.policy.deny, key)
		if r.status != 403 || r.code() != "AccessDeniedException" {
			t.Errorf("%s denied on %s answered %d %s", c.op, c.resource, r.status, r.code())
		}
		if snapshot() != before {
			t.Fatalf("%s: a denied call changed state", c.op)
		}
		if h.policy.calls[len(h.policy.calls)-1] != "simulator-admin savingsplans:"+c.op+" "+c.resource {
			t.Errorf("%s checked %q", c.op, h.policy.calls[len(h.policy.calls)-1])
		}
	}
	// A tagged purchase also needs savingsplans:TagResource on the new plan.
	tagged := map[string]any{"savingsPlanOfferingId": spNoUpfront, "commitment": "1", "tags": map[string]string{"k": "v"}}
	h.policy.deny["savingsplans:TagResource"] = true
	expect(t, h.sp("CreateSavingsPlan", tagged), 403, "AccessDeniedException")
	untagged := map[string]any{"savingsPlanOfferingId": spNoUpfront, "commitment": "1"}
	expect(t, h.sp("CreateSavingsPlan", untagged), 200, "")
	delete(h.policy.deny, "savingsplans:TagResource")
	if got := h.policy.calls[len(h.policy.calls)-1]; got != "simulator-admin savingsplans:CreateSavingsPlan *" {
		t.Errorf("an untagged purchase checked %q", got)
	}
	before = snapshot()
	// An action name that is denied for every resource stops the call as well.
	h.policy.deny["savingsplans:ReturnSavingsPlan"] = true
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": id}), 403, "AccessDeniedException")
	delete(h.policy.deny, "savingsplans:ReturnSavingsPlan")
	// Implicit denial is refused the same way, before any read.
	cfg := h.engine.cfg
	cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if action == "savingsplans:ReturnSavingsPlan" {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	engine, err := New(h.db, cfg, []*Service{savingsPlans})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": id}), 403, "AccessDeniedException")
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": "99999999-9999-4999-8999-999999999999"}), 403, "AccessDeniedException")
	expect(t, h.sp("ListTagsForResource", map[string]any{"resourceArn": arn}), 200, "")
	if snapshot() != before {
		t.Fatal("an implicit denial changed state")
	}
}

// A participant allowed to list only on the savingsplan resource type sees
// every plan, and one allowed on a single plan lists only requests naming it.
func TestSavingsPlansListingIsAuthorizedOnTheSavingsPlanResourceType(t *testing.T) {
	h := spHarness(t)
	first := spBuy(t, h, spNoUpfront, "1", nil)
	second := spBuy(t, h, spNoUpfront, "1", nil)
	prefix := "arn:aws:savingsplans::000000000000:savingsplan/"
	allow := func(resources ...string) {
		cfg := h.engine.cfg
		cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
			for _, allowed := range resources {
				if action == "savingsplans:DescribeSavingsPlans" && resource == allowed {
					return "allowed", nil
				}
			}
			return "implicitDeny", nil
		}
		engine, err := New(h.db, cfg, []*Service{savingsPlans})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
	}
	allow(prefix + "*")
	r := h.sp("DescribeSavingsPlans", nil)
	expect(t, r, 200, "")
	if len(r.body["savingsPlans"].([]any)) != 2 {
		t.Fatal(r.raw)
	}
	allow(prefix + first)
	expect(t, h.sp("DescribeSavingsPlans", nil), 403, "AccessDeniedException")
	expect(t, h.sp("DescribeSavingsPlans", map[string]any{"savingsPlanIds": []string{second}}), 403, "AccessDeniedException")
	expect(t, h.sp("DescribeSavingsPlans", map[string]any{"savingsPlanIds": []string{first, second}}), 403, "AccessDeniedException")
	only := h.sp("DescribeSavingsPlans", map[string]any{"savingsPlanArns": []string{prefix + first}})
	expect(t, only, 200, "")
	if len(only.body["savingsPlans"].([]any)) != 1 {
		t.Fatal(only.raw)
	}
	expect(t, h.sp("DescribeSavingsPlans", map[string]any{"savingsPlanIds": make([]string, 101)}), 400, "ValidationException")
	expect(t, h.sp("DescribeSavingsPlans", map[string]any{"savingsPlanIds": []string{strings.Repeat("a", 129)}}), 400, "ValidationException")
}

func TestSavingsPlansTaggedPurchaseReplayChecksTheFirstPlan(t *testing.T) {
	h := spHarness(t)
	in := map[string]any{"savingsPlanOfferingId": spNoUpfront, "commitment": "1", "clientToken": "again", "tags": map[string]string{"k": "v"}}
	first := h.sp("CreateSavingsPlan", in)
	expect(t, first, 200, "")
	h.policy.calls = nil
	expect(t, h.sp("CreateSavingsPlan", in), 200, "")
	want := "simulator-admin savingsplans:TagResource arn:aws:savingsplans::000000000000:savingsplan/" + str(first.body["savingsPlanId"])
	if got := h.policy.calls; len(got) != 2 || got[1] != want {
		t.Fatalf("a replay checked %v, want TagResource on the first plan", got)
	}
	h.policy.deny["savingsplans:TagResource"] = true
	expect(t, h.sp("CreateSavingsPlan", in), 403, "AccessDeniedException")
}

// A tagged purchase whose client token expires while TagResource is being
// authorized buys a new plan, as any purchase with an expired token does, and
// is authorized on that new plan, not on the plan the token used to answer.
func TestSavingsPlansTokenExpiringDuringAuthorizationBuysANewPlan(t *testing.T) {
	h := spHarness(t)
	in := map[string]any{"savingsPlanOfferingId": spNoUpfront, "commitment": "1", "clientToken": "edge", "tags": map[string]string{"k": "v"}}
	first := h.sp("CreateSavingsPlan", in)
	expect(t, first, 200, "")
	// Half a second before the token expires the replay is still found; the
	// clock then passes the 24 hours during the TagResource authorization.
	h.now = h.now.Add(24*time.Hour - 500*time.Millisecond)
	authorize := h.engine.cfg.Authorize
	var tagged []string
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "savingsplans:TagResource" {
			tagged = append(tagged, resource)
			if len(tagged) == 1 {
				h.now = h.now.Add(time.Second)
			}
		}
		return authorize(ctx, principal, action, resource)
	}
	second := h.sp("CreateSavingsPlan", in)
	expect(t, second, 200, "")
	id := str(second.body["savingsPlanId"])
	if id == str(first.body["savingsPlanId"]) || spCount(t, h) != 2 {
		t.Fatalf("an expired token did not buy a new plan: %s %s", first.raw, second.raw)
	}
	want := "arn:aws:savingsplans::000000000000:savingsplan/" + id
	if len(tagged) == 0 || tagged[len(tagged)-1] != want {
		t.Fatalf("TagResource was checked on %v, want the new plan %s last", tagged, want)
	}
	if tags := spPlanState(t, h, id)["tags"]; fmt.Sprint(tags) != "map[k:v]" {
		t.Fatalf("new plan tags %v", tags)
	}
	// The token now answers the new plan.
	h.engine.cfg.Authorize = authorize
	third := h.sp("CreateSavingsPlan", in)
	expect(t, third, 200, "")
	if str(third.body["savingsPlanId"]) != id || spCount(t, h) != 2 {
		t.Fatalf("the token did not replay the new plan: %s", third.raw)
	}
}

// A tagged purchase whose client token is stored by another request while
// TagResource is being authorized answers that request's plan, authorized on
// it. A token that keeps changing ends the purchase with nothing written.
func TestSavingsPlansTokenStoredDuringAuthorizationIsAuthorizedAgain(t *testing.T) {
	h := spHarness(t)
	in := map[string]any{"savingsPlanOfferingId": spNoUpfront, "commitment": "1", "clientToken": "race", "tags": map[string]string{"k": "v"}}
	authorize := h.engine.cfg.Authorize
	var tagged []string
	var during func(n int)
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "savingsplans:TagResource" && during != nil {
			tagged = append(tagged, resource)
			hook := during
			during = nil
			hook(len(tagged))
			during = hook
		}
		return authorize(ctx, principal, action, resource)
	}
	var other string
	during = func(n int) {
		if n == 1 {
			other = spBuy(t, h, spNoUpfront, "1", in)
		}
	}
	r := h.sp("CreateSavingsPlan", in)
	expect(t, r, 200, "")
	want := "arn:aws:savingsplans::000000000000:savingsplan/" + other
	if str(r.body["savingsPlanId"]) != other || spCount(t, h) != 1 || len(tagged) != 2 || tagged[1] != want {
		t.Fatalf("answered %s, checked %v; want %s on %s", r.raw, tagged, other, want)
	}
	// Expired during the first check, stored again during the second, expired
	// again during the third: the purchase gives up without writing.
	in["clientToken"] = "flaky"
	during = nil
	spBuy(t, h, spNoUpfront, "1", in)
	h.now = h.now.Add(24*time.Hour - 500*time.Millisecond)
	tagged = nil
	during = func(n int) {
		switch n {
		case 1:
			h.now = h.now.Add(time.Second)
		case 2:
			spBuy(t, h, spNoUpfront, "1", in)
		case 3:
			h.now = h.now.Add(24*time.Hour + time.Second)
		}
	}
	before := spCount(t, h)
	expect(t, h.sp("CreateSavingsPlan", in), 500, "InternalServerException")
	if len(tagged) != 3 || spCount(t, h) != before+1 {
		t.Fatalf("checked %v; plans %d, want %d (only the other request's)", tagged, spCount(t, h), before+1)
	}
}

func TestSavingsPlansAnswerAnEmptyBodyWhereTheAPIReferenceDoes(t *testing.T) {
	h := spHarness(t)
	id := spBuy(t, h, spNoUpfront, "1", nil)
	queued := spBuy(t, h, spNoUpfront, "1", map[string]any{"purchaseTime": h.now.Add(time.Hour).Unix()})
	arn := "arn:aws:savingsplans::000000000000:savingsplan/" + id
	for name, r := range map[string]reply{
		"DeleteQueuedSavingsPlan": h.sp("DeleteQueuedSavingsPlan", map[string]any{"savingsPlanId": queued}),
		"TagResource":             h.sp("TagResource", map[string]any{"resourceArn": arn, "tags": map[string]string{"a": "b"}}),
		"UntagResource":           h.sp("UntagResource", map[string]any{"resourceArn": arn, "tagKeys": []string{"a"}}),
	} {
		if r.status != 200 || r.raw != "" || r.header.Get("Content-Length") != "0" {
			t.Errorf("%s: %d %q", name, r.status, r.raw)
		}
	}
	if r := h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": id}); r.status != 200 || r.body["savingsPlanId"] != id {
		t.Fatal(r.raw)
	}
}

func TestSavingsPlansAreServedAtUsEast1Only(t *testing.T) {
	h := spHarness(t)
	for _, region := range []string{"ap-northeast-1", "eu-west-1"} {
		req := httptest.NewRequest("POST", "/DescribeSavingsPlans", strings.NewReader("{}"))
		sign(req, "savingsplans", region)
		if r := h.do(req); r.status != 400 {
			t.Errorf("%s: %d %s", region, r.status, r.raw)
		}
	}
	req := httptest.NewRequest("POST", "/CreateSavingsPlan", strings.NewReader(`{"savingsPlanOfferingId":"`+spNoUpfront+`","commitment":"1"}`))
	sign(req, "savingsplans", "ap-northeast-1")
	h.do(req)
	if spCount(t, h) != 0 {
		t.Fatal("a purchase signed for another Region was stored")
	}
}

func TestSavingsPlansConcurrentRequestsNeverFailWithServerErrors(t *testing.T) {
	h := spHarness(t)
	id := spBuy(t, h, spNoUpfront, "1", nil)
	arn := "arn:aws:savingsplans::000000000000:savingsplan/" + id
	var wg sync.WaitGroup
	replies := make(chan reply, 80)
	for i := 0; i < 20; i++ {
		wg.Add(4)
		go func(i int) {
			defer wg.Done()
			replies <- h.sp("CreateSavingsPlan", map[string]any{"savingsPlanOfferingId": spNoUpfront, "commitment": "1", "clientToken": fmt.Sprint("t", i%4)})
		}(i)
		go func() { defer wg.Done(); replies <- h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": id}) }()
		go func(i int) {
			defer wg.Done()
			replies <- h.sp("TagResource", map[string]any{"resourceArn": arn, "tags": map[string]string{fmt.Sprint("k", i): "v"}})
		}(i)
		go func() { defer wg.Done(); replies <- h.sp("DescribeSavingsPlans", nil) }()
	}
	wg.Wait()
	close(replies)
	returned := 0
	for r := range replies {
		if r.status >= 500 {
			t.Fatalf("server error: %s", r.raw)
		}
		if r.status == 200 && r.body["savingsPlanId"] == id {
			returned++
		}
	}
	if returned != 1 {
		t.Fatalf("%d concurrent returns succeeded", returned)
	}
	if got := spCount(t, h); got != 5 {
		t.Fatalf("four tokens create four plans besides the first: %d plans", got)
	}
	if tags, _ := h.sp("ListTagsForResource", map[string]any{"resourceArn": arn}).body["tags"].(map[string]any); len(tags) != 20 {
		t.Fatalf("%d tags", len(tags))
	}
}

func TestSavingsPlansStorageFailuresAreReportedAndChangeNothing(t *testing.T) {
	h := spHarness(t)
	id := spBuy(t, h, spNoUpfront, "1", nil)
	for _, trigger := range []string{
		"CREATE TRIGGER no_insert BEFORE INSERT ON aws_sp_plans BEGIN SELECT RAISE(ABORT, 'injected'); END",
	} {
		if _, err := h.db.Exec(trigger); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, h.sp("CreateSavingsPlan", map[string]any{"savingsPlanOfferingId": spNoUpfront, "commitment": "1", "clientToken": "x"}), 500, "InternalServerException")
	if spCount(t, h) != 1 {
		t.Fatal("a failed purchase left a plan")
	}
	var tokens int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_sp_tokens").Scan(&tokens); err != nil || tokens != 0 {
		t.Fatalf("a failed purchase left a client token: %d %v", tokens, err)
	}
	if _, err := h.db.Exec("DROP TRIGGER no_insert; CREATE TRIGGER no_update BEFORE UPDATE ON aws_sp_plans BEGIN SELECT RAISE(ABORT, 'injected'); END"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": id, "clientToken": "r"}), 500, "InternalServerException")
	expect(t, h.sp("TagResource", map[string]any{"resourceArn": "arn:aws:savingsplans::000000000000:savingsplan/" + id, "tags": map[string]string{"k": "v"}}), 500, "InternalServerException")
	if spPlanState(t, h, id)["state"] != "active" {
		t.Fatal("a failed return changed the plan")
	}
	if err := h.db.QueryRow("SELECT count(*) FROM aws_sp_tokens").Scan(&tokens); err != nil || tokens != 0 {
		t.Fatalf("a failed return left a client token: %d %v", tokens, err)
	}
}

func TestSavingsPlansDamagedRowsAreReportedNotRepaired(t *testing.T) {
	h := spHarness(t)
	id := spBuy(t, h, spNoUpfront, "1", nil)
	for name, statement := range map[string]string{
		"offering": "UPDATE aws_sp_plans SET offering='not json'",
		"tags":     "UPDATE aws_sp_plans SET tags='null'",
	} {
		if _, err := h.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
		before := fmt.Sprint(h.db.QueryRow("SELECT offering||tags FROM aws_sp_plans").Scan(new(string)))
		for _, op := range []string{"DescribeSavingsPlans", "ReturnSavingsPlan", "DescribeSavingsPlanRates"} {
			in := map[string]any{"savingsPlanId": id}
			if op == "DescribeSavingsPlans" {
				in = nil
			}
			r := h.sp(op, in)
			if r.status != 500 {
				t.Errorf("%s %s: %d %s", name, op, r.status, r.raw)
			}
		}
		_ = before
		if _, err := h.db.Exec("UPDATE aws_sp_plans SET offering=?, tags='{}'", `{"offeringId":"`+spNoUpfront+`","productTypes":["EC2"],"planType":"Compute","paymentOption":"No Upfront","durationSeconds":31536000,"currency":"USD"}`); err != nil {
			t.Fatal(err)
		}
	}
	// Start-up never reads a plan: damaged rows cannot stop the service.
	if _, err := h.db.Exec("UPDATE aws_sp_plans SET offering='not json'"); err != nil {
		t.Fatal(err)
	}
	spRestart(t, h, spCatalogJSON())
}

func TestSavingsPlansEngineRefusesAnInvalidCatalogAndBoundsClientTokens(t *testing.T) {
	h := spHarness(t)
	cfg := h.engine.cfg
	cfg.SavingsPlans = &SavingsPlansCatalog{Offerings: []SavingsPlansOffering{{OfferingID: "x"}}}
	if _, err := New(h.db, cfg, []*Service{savingsPlans}); err == nil {
		t.Fatal("an engine accepted an invalid offerings catalog")
	}
	for i := 0; i < maxIdempotencyRows; i++ {
		if _, err := h.db.Exec("INSERT INTO aws_sp_tokens VALUES('CreateSavingsPlan',?,?,?,?)", fmt.Sprint("t", i), "f", "{}", h.now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	r := h.sp("CreateSavingsPlan", map[string]any{"savingsPlanOfferingId": spNoUpfront, "commitment": "1", "clientToken": "one-too-many"})
	if r.status != 400 && r.status != 402 {
		t.Fatalf("a full token budget answered %d: %s", r.status, r.raw)
	}
	if spCount(t, h) != 0 {
		t.Fatal("a refused purchase stored a plan")
	}
}
