package catalog

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// The rates, the usage of every hour and the expected split are "Scenario 5:
// Multiple Savings Plans apply to the usage" of the Savings Plans user guide:
// the r5 plan covers $2.40 of its $3.00, and the Compute plan spends its $16.80
// on Fargate memory and vCPU, leaving m5 and Lambda at On-Demand rates.
func TestSavingsPlansUtilizationFollowsPlansAndSuppliedUsage(t *testing.T) {
	line := func(rate, unit, product, service, usage, props string) string {
		return fmt.Sprintf(`{%s,"unit":%q,"productType":%q,"serviceCode":%q,"usageType":%q,"operation":"","properties":[%s]}`, rate, unit, product, service, usage, props)
	}
	r5 := `{"name":"region","value":"us-east-1"},{"name":"instanceFamily","value":"r5"}`
	products := []struct{ od, compute, quantity, unit, product, service, usage, props string }{
		{"10.00", "8.20", "1", "Hrs", "EC2", "AmazonEC2", "BoxUsage:m5.24xlarge", ""},
		{"0.000015", "0.00001275", "1500000", "Lambda-GB-Second", "Lambda", "AWSLambda", "Lambda-GB-Second", ""},
		{"0.04", "0.03", "400", "Hrs", "Fargate", "AmazonECS", "Fargate-vCPU-Hours:perCPU", ""},
		{"0.004", "0.003", "1600", "Hrs", "Fargate", "AmazonECS", "Fargate-GB-Hours", ""},
		{"1.00", "0.70", "4", "Hrs", "EC2", "AmazonEC2", "BoxUsage:r5.4xlarge", r5},
	}
	var rates, usage []string
	for _, p := range products {
		rates = append(rates, line(fmt.Sprintf(`"rate":%q`, p.compute), p.unit, p.product, p.service, p.usage, ""))
		usage = append(usage, line(fmt.Sprintf(`"start":"2026-11-01T00:00:00Z","end":"2026-12-01T00:00:00Z","quantity":%q,"onDemandRate":%q`, p.quantity, p.od), p.unit, p.product, p.service, p.usage, p.props))
	}
	offering := `{"offeringId":%q,"productTypes":%s,"planType":%q,"description":"Synthetic","paymentOption":%q,"durationSeconds":31536000,"currency":"USD","serviceCode":"SavingsPlans","usageType":"SP","operation":"","properties":[%s],"rates":[%s]}`
	offerings := `{"offerings":[` + fmt.Sprintf(offering, spAllUpfront, `["EC2","Fargate","Lambda"]`, "Compute", "All Upfront", "", strings.Join(rates, ",")) + "," +
		fmt.Sprintf(offering, spEC2Instance, `["EC2"]`, "EC2Instance", "No Upfront", r5, line(`"rate":"0.60"`, "Hrs", "EC2", "AmazonEC2", "BoxUsage:r5.4xlarge", "")) + `]`
	file := offerings + `,"usage":{"start":"2026-11-01","end":"2026-12-01","hourly":[` + strings.Join(usage, ",") + `]}}`

	h := newHarness(t, costExplorer, savingsPlans)
	load := func(content string) {
		t.Helper()
		cfg := h.engine.cfg
		var err error
		if cfg.SavingsPlans, err = ParseSavingsPlansCatalog([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if h.engine, err = New(h.db, cfg, []*Service{costExplorer, savingsPlans}); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range [][2]string{{"BoxUsage:r5.4xlarge\",\"operation\":\"\",\"properties\":[{", "BoxUsage:none\",\"operation\":\"\",\"properties\":[{"}, {"T00:00:00Z", "T00:30:00Z"}, {`"quantity":"4"`, `"quantity":"0"`}} {
		if _, err := ParseSavingsPlansCatalog([]byte(strings.Replace(file, bad[0], bad[1], 1))); err == nil || !strings.Contains(err.Error(), "usage entry") {
			t.Fatalf("usage with %q: %v", bad[1], err)
		}
	}
	load(file)
	ask := func(op, start, end string, more map[string]any) reply {
		input := map[string]any{"TimePeriod": map[string]any{"Start": start, "End": end}}
		for k, v := range more {
			input[k] = v
		}
		return h.json1("ce", op, input)
	}
	// Bought at 12:00, so 12 hours of November 6 count.
	spBuy(t, h, spEC2Instance, "3", nil)
	compute := spBuy(t, h, spAllUpfront, "16.8", nil)
	expect(t, h.sp("ReturnSavingsPlan", map[string]any{"savingsPlanId": spBuy(t, h, spAllUpfront, "50", nil)}), 200, "")
	spBuy(t, h, spAllUpfront, "70", map[string]any{"purchaseTime": h.now.AddDate(0, 0, 14).Unix()})
	h.now = time.Date(2026, 11, 9, 8, 0, 0, 0, time.UTC)

	const total = `{"AmortizedCommitment":{"AmortizedRecurringCommitment":"108.0","AmortizedUpfrontCommitment":"604.8","TotalAmortizedCommitment":"712.8"},"Savings":{"NetSavings":"237.6","OnDemandCostEquivalent":"950.4"},"Utilization":{"TotalCommitment":"712.8","UnusedCommitment":"21.6","UsedCommitment":"691.2","UtilizationPercentage":"96.9697"}}`
	daily := ask("GetSavingsPlansUtilization", "2026-11-05", "2026-11-08", map[string]any{"Granularity": "DAILY"})
	expect(t, daily, 200, "")
	days, _ := daily.body["SavingsPlansUtilizationsByTime"].([]any)
	if got, _ := json.Marshal(daily.body["Total"]); string(got) != total || len(days) != 2 || !strings.HasPrefix(daily.header.Get(spProvenanceHeader), "synthetic") {
		t.Fatalf("daily %v: %s", daily.header, daily.raw)
	}
	if day := fmt.Sprint(days[0]); !strings.Contains(day, "TimePeriod:map[End:2026-11-07 Start:2026-11-06]") || !strings.Contains(day, "TotalCommitment:237.6 ") {
		t.Fatal(day)
	}
	monthly := ask("GetSavingsPlansUtilization", "2026-11-06", "2026-11-08", map[string]any{"Granularity": "MONTHLY"})
	if expect(t, monthly, 200, ""); !strings.Contains(fmt.Sprint(monthly.body["SavingsPlansUtilizationsByTime"]), "TimePeriod:map[End:2026-11-09 Start:2026-11-01]") {
		t.Fatal(monthly.raw)
	}

	page := map[string]any{"MaxResults": 1, "SortBy": map[string]any{"Key": "UtilizationPercentage", "SortOrder": "DESCENDING"}}
	first := ask("GetSavingsPlansUtilizationDetails", "2026-11-06", "2026-12-01", page)
	if expect(t, first, 200, ""); !strings.Contains(first.raw, compute) || !strings.Contains(first.raw, `"UtilizationPercentage":"100.0"`) || fmt.Sprint(first.body["TimePeriod"]) != "map[End:2026-11-09 Start:2026-11-06]" {
		t.Fatal(first.raw)
	}
	page["NextToken"] = first.body["NextToken"]
	second := ask("GetSavingsPlansUtilizationDetails", "2026-11-06", "2026-12-01", page)
	if expect(t, second, 200, ""); second.body["NextToken"] != nil || !strings.Contains(second.raw, `"UtilizationPercentage":"80.0"`) || !strings.Contains(second.raw, `"INSTANCE_TYPE_FAMILY":"r5"`) || !strings.Contains(second.raw, `"simulatorProvenance":"synthetic`) {
		t.Fatal(second.raw)
	}
	region := map[string]any{"Dimensions": map[string]any{"Key": "REGION", "Values": []any{"us-east-1"}}}
	other := ask("GetSavingsPlansUtilization", "2026-11-07", "2026-11-08", map[string]any{"Filter": map[string]any{"Not": region}})
	if expect(t, other, 200, ""); !strings.Contains(other.raw, `"TotalCommitment":"403.2"`) || other.body["SavingsPlansUtilizationsByTime"] != nil {
		t.Fatal(other.raw)
	}

	for _, tc := range []struct {
		end  string
		more map[string]any
	}{{"2026-11-09", nil}, {"2026-11-08", map[string]any{"Granularity": "HOURLY"}}, {"2026-11-08", map[string]any{"Filter": map[string]any{"And": []any{region, map[string]any{"Not": region}}}}}} {
		expect(t, ask("GetSavingsPlansUtilization", "2026-11-06", tc.end, tc.more), 400, "ValidationException")
	}
	expect(t, ask("GetSavingsPlansUtilization", "2026-11-01", "2026-11-06", nil), 400, "DataUnavailableException")
	// The queued plan started on November 20. The usage ends with November.
	h.now = time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	expect(t, ask("GetSavingsPlansUtilization", "2026-11-25", "2026-12-03", nil), 400, "DataUnavailableException")
	if r := ask("GetSavingsPlansUtilizationDetails", "2026-11-25", "2026-12-03", nil); !strings.Contains(r.raw, `"TotalCommitment":"10080.0"`) || fmt.Sprint(r.body["TimePeriod"]) != "map[End:2026-12-01 Start:2026-11-25]" {
		t.Fatal(r.raw)
	}
	h.policy.deny["ce:GetSavingsPlansUtilization *"] = true
	expect(t, ask("GetSavingsPlansUtilization", "2026-11-06", "2026-11-08", nil), 403, "AccessDeniedException")
	load(offerings + "}")
	expect(t, ask("GetSavingsPlansUtilizationDetails", "2026-11-06", "2026-11-08", nil), 400, "DataUnavailableException")
}
