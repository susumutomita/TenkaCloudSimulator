package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"testing"
	"time"
)

func ceTestHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, costExplorer)
	h.engine.cfg.CostExplorerMicrosPerByteDay = 7
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		return func(action, resource string) string {
			if h.policy.deny[action+" "+resource] {
				return "explicit-deny"
			}
			return "allowed"
		}, nil
	}
	if err := h.engine.initCostExplorer(); err != nil {
		t.Fatal(err)
	}
	return h
}

func putCETestSample(t *testing.T, h *harness, at time.Time, rate int64, buckets []ceBucket) {
	t.Helper()
	doc, err := json.Marshal(buckets)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.db.Exec("INSERT INTO aws_ce_observations(observed,rate,buckets) VALUES(?,?,?)", at.Unix(), rate, string(doc)); err != nil {
		t.Fatal(err)
	}
}

func TestCostExplorerMeasuredQueries(t *testing.T) {
	h := ceTestHarness(t)
	date := ceDay(h.now)
	today := map[string]any{"Start": date.Format(time.DateOnly), "End": date.AddDate(0, 0, 1).Format(time.DateOnly)}
	input := map[string]any{"TimePeriod": today, "Granularity": "DAILY", "Metrics": []any{"UsageQuantity", "UnblendedCost"}}
	call := func(op string, v map[string]any) reply { return h.json1("ce", op, v) }
	expect(t, call("GetCostAndUsage", input), 400, "DataUnavailableException")
	tags := map[string]string{"team": "alpha"}
	for i := range 18 {
		tags[fmt.Sprintf("key%02d", i)] = "v"
	}
	bucket := ceBucket{"alpha", "us-east-1", 3, tags}
	putCETestSample(t, h, h.now.Add(-3*time.Second), 3, []ceBucket{bucket})
	next := bucket
	next.Bytes = 5
	putCETestSample(t, h, h.now, 7, []ceBucket{next, {"beta", "us-east-2", 2, map[string]string{}}})
	response := call("GetCostAndUsage", input)
	expect(t, response, 200, "")
	day := response.body["ResultsByTime"].([]any)[0].(map[string]any)
	totals := day["Total"].(map[string]any)
	if totals["UnblendedCost"].(map[string]any)["Amount"] != "0.000049" || totals["UsageQuantity"].(map[string]any)["Amount"] != "7" || day["Estimated"] != true {
		t.Fatal(day)
	}
	input["GroupBy"] = []any{map[string]any{"Type": "TAG", "Key": "team"}}
	response = call("GetCostAndUsage", input)
	expect(t, response, 200, "")
	groups := response.body["ResultsByTime"].([]any)[0].(map[string]any)["Groups"].([]any)
	if len(groups) != 2 || groups[0].(map[string]any)["Keys"].([]any)[0] != "team$" {
		t.Fatal(groups)
	}
	delete(input, "GroupBy")
	forecast := map[string]any{"TimePeriod": today, "Granularity": "DAILY", "Metric": "UNBLENDED_COST", "Filter": map[string]any{"Tags": map[string]any{"Key": "team", "Values": []any{"alpha"}}}}
	response = call("GetCostForecast", forecast)
	expect(t, response, 200, "")
	if response.body["Total"].(map[string]any)["Amount"] != "0.000022" {
		t.Fatal(response.body)
	}
	authKey := "s3:GetBucketTagging arn:aws:s3:::alpha"
	h.policy.deny[authKey] = true
	expect(t, call("GetCostForecast", forecast), 403, "AccessDeniedException")
	expect(t, call("GetCostAndUsage", input), 200, "")
	delete(h.policy.deny, authKey)
	getTags := map[string]any{"TimePeriod": today}
	response = call("GetTags", getTags)
	expect(t, response, 200, "")
	token := response.body["NextPageToken"].(string)
	if len(response.body["Tags"].([]any)) != 16 || response.body["TotalSize"] != json.Number("19") {
		t.Fatal(response.body)
	}
	getTags["NextPageToken"] = token
	response = call("GetTags", getTags)
	expect(t, response, 200, "")
	if len(response.body["Tags"].([]any)) != 3 || response.body["NextPageToken"] != nil {
		t.Fatal(response.body)
	}
	getTags["SearchString"] = "alpha"
	expect(t, call("GetTags", getTags), 400, "RequestChangedException")
	delete(getTags, "SearchString")
	getTags["NextPageToken"] = "invalid"
	expect(t, call("GetTags", getTags), 400, "InvalidNextTokenException")
	dims := map[string]any{"TimePeriod": today, "Dimension": "REGION", "SearchString": "east"}
	response = call("GetDimensionValues", dims)
	expect(t, response, 200, "")
	if len(response.body["DimensionValues"].([]any)) != 2 {
		t.Fatal(response.body)
	}
	input["BillingViewArn"] = "arn:aws:billing::111111111111:billingview/primary"
	expect(t, call("GetCostAndUsage", input), 400, "ResourceNotFoundException")
	delete(input, "BillingViewArn")
	primary := "arn:aws:billing::000000000000:billingview/primary"
	h.policy.deny["ce:GetCostAndUsage "+primary] = true
	expect(t, call("GetCostAndUsage", input), 403, "AccessDeniedException")
	delete(h.policy.deny, "ce:GetCostAndUsage "+primary)
	input["TimePeriod"] = map[string]any{"Start": date.AddDate(0, 0, -1).Format(time.DateOnly), "End": today["End"]}
	expect(t, call("GetCostAndUsage", input), 400, "DataUnavailableException")
	forecast["PredictionIntervalLevel"] = 80
	expect(t, call("GetCostForecast", forecast), 400, "ValidationException")
}

func TestCostExplorerRetainsObservedUTCDays(t *testing.T) {
	h := ceTestHarness(t)
	date := ceDay(h.now)
	for offset := -4; offset <= 0; offset++ {
		at := date.AddDate(0, 0, offset).Add(time.Hour)
		putCETestSample(t, h, at, 5, []ceBucket{{"bucket", "us-east-1", int64(offset + 5), map[string]string{}}})
	}
	args := map[string]any{"TimePeriod": map[string]any{"Start": date.AddDate(0, 0, -4).Format(time.DateOnly), "End": date.AddDate(0, 0, 1).Format(time.DateOnly)}, "Granularity": "DAILY", "Metrics": []any{"UsageQuantity"}}
	r := h.json1("ce", "GetCostAndUsage", args)
	expect(t, r, 200, "")
	days := r.body["ResultsByTime"].([]any)
	if len(days) != 4 || days[0].(map[string]any)["Estimated"] != false {
		t.Fatal(days)
	}
	args["NextPageToken"] = r.body["NextPageToken"]
	r = h.json1("ce", "GetCostAndUsage", args)
	expect(t, r, 200, "")
	last := r.body["ResultsByTime"].([]any)
	if len(last) != 1 || last[0].(map[string]any)["Estimated"] != true {
		t.Fatal(last)
	}
	putCETestSample(t, h, h.now, 5, []ceBucket{})
	expect(t, h.json1("ce", "GetCostAndUsage", args), 400, "RequestChangedException")
	delete(args, "NextPageToken")
	args["Filter"] = map[string]any{"Or": []any{map[string]any{}}}
	expect(t, h.json1("ce", "GetCostAndUsage", args), 400, "ValidationException")
}

func TestCostExplorerSupportedFiltersAndUnsupportedReportShapes(t *testing.T) {
	h := ceTestHarness(t)
	day := ceDay(h.now)
	period := map[string]any{"Start": day.Format(time.DateOnly), "End": day.AddDate(0, 0, 1).Format(time.DateOnly)}
	source := ceBucket{"assets", "us-east-1", 11, map[string]string{"team": "red"}}
	other := ceBucket{"media", "us-west-2", 8, map[string]string{"team": "blue"}}
	putCETestSample(t, h, h.now, 50_000, []ceBucket{source, other})
	dimension := func(key string, values ...string) map[string]any {
		return map[string]any{"Dimensions": map[string]any{"Key": key, "Values": values, "MatchOptions": []string{"EQUALS"}}}
	}
	tag := map[string]any{"Tags": map[string]any{"Key": "team", "Values": []string{"red"}}}
	filter := map[string]any{"And": []any{dimension("REGION", "us-east-1"), tag, dimension("LINKED_ACCOUNT", "000000000000")}}
	usage := map[string]any{"TimePeriod": period, "Granularity": "DAILY", "Metrics": []string{"UnblendedCost", "UsageQuantity"},
		"Filter": filter, "GroupBy": []any{map[string]string{"Type": "DIMENSION", "Key": "SERVICE"}, map[string]string{"Type": "DIMENSION", "Key": "USAGE_TYPE"}}}
	got := h.json1("ce", "GetCostAndUsage", usage)
	expect(t, got, 200, "")
	groups := got.body["ResultsByTime"].([]any)[0].(map[string]any)["Groups"].([]any)
	if len(groups) != 1 {
		t.Fatal(groups)
	}
	group := groups[0].(map[string]any)
	keys := group["Keys"].([]any)
	metrics := group["Metrics"].(map[string]any)
	if len(keys) != 2 || keys[0] != "Amazon Simple Storage Service" || keys[1] != "LocalS3CurrentBytes" ||
		metrics["UnblendedCost"].(map[string]any)["Amount"] != "0.55" || metrics["UsageQuantity"].(map[string]any)["Amount"] != "11" {
		t.Fatal(group)
	}
	for _, shape := range []map[string]any{
		{"Granularity": "MONTHLY"}, {"Metrics": []string{"AmortizedCost"}}, {"Metrics": []string{"UsageQuantity", "UsageQuantity"}},
		{"GroupBy": []any{map[string]string{"Type": "DIMENSION", "Key": "REGION"}}},
		{"GroupBy": []any{map[string]string{"Type": "TAG", "Key": "team"}, map[string]string{"Type": "TAG", "Key": "team"}}},
		{"Filter": dimension("OPERATION", "GetObject")}, {"Filter": dimension("REGION", "us-east-1", "us-east-1")},
		{"Filter": map[string]any{"Not": tag}}, {"Filter": map[string]any{"And": []any{tag}}},
		{"Filter": map[string]any{"Tags": map[string]any{"Key": "team", "Values": []string{"red"}, "MatchOptions": []string{"STARTS_WITH"}}}},
	} {
		input := maps.Clone(usage)
		maps.Copy(input, shape)
		expect(t, h.json1("ce", "GetCostAndUsage", input), 400, "ValidationException")
	}
	for _, tc := range []struct {
		op    string
		input map[string]any
	}{
		{"GetDimensionValues", map[string]any{"Dimension": "OPERATION"}},
		{"GetDimensionValues", map[string]any{"Dimension": "SERVICE", "Context": "RESERVATIONS"}},
		{"GetTags", map[string]any{"SortBy": []any{map[string]string{"Key": "UnblendedCost"}}}},
		{"GetTags", map[string]any{"MaxResults": 5}},
		{"GetCostForecast", map[string]any{"Metric": "AMORTIZED_COST", "Granularity": "DAILY"}},
	} {
		tc.input["TimePeriod"] = period
		expect(t, h.json1("ce", tc.op, tc.input), 400, "ValidationException")
	}
	query := map[string]any{"TimePeriod": period, "Dimension": "LINKED_ACCOUNT", "SearchString": "missing"}
	empty := h.json1("ce", "GetDimensionValues", query)
	expect(t, empty, 200, "")
	if len(empty.body["DimensionValues"].([]any)) != 0 || empty.body["TotalSize"] != json.Number("0") {
		t.Fatal(empty.body)
	}
}
