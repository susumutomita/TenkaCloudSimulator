package catalog

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCostExplorerRejectsInvalidRetainedMeasurements(t *testing.T) {
	h := ceTestHarness(t)
	day := ceDay(h.now)
	start := day.AddDate(0, 0, -1)
	args := map[string]any{"TimePeriod": map[string]string{"Start": start.Format(time.DateOnly), "End": day.AddDate(0, 0, 1).Format(time.DateOnly)}, "Granularity": "DAILY", "Metrics": []string{"UsageQuantity"}}
	good := ceBucket{Bucket: "alpha", Region: "us-east-1", Bytes: 7, Tags: map[string]string{"team": "billing"}}
	putCETestSample(t, h, start, 1, []ceBucket{good})
	putCETestSample(t, h, day, 1, []ceBucket{good})
	encode := func(buckets []ceBucket) string {
		t.Helper()
		data, err := json.Marshal(buckets)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	update := func(body string) {
		t.Helper()
		if _, err := h.db.Exec("UPDATE aws_ce_observations SET buckets=? WHERE observed=?", body, day.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	large := make([]ceBucket, 129)
	for i := range large {
		large[i] = ceBucket{Bucket: fmt.Sprintf("source-%03d", i), Region: good.Region, Tags: good.Tags}
	}
	cases := map[string]string{
		"truncated JSON": `[{`, "missing list": `null`, "too many sources": encode(large),
		"duplicate source":            encode([]ceBucket{good, good}),
		"combined bytes exceed limit": encode([]ceBucket{good, {Bucket: "beta", Region: good.Region, Bytes: 64 << 30, Tags: good.Tags}}),
		"missing tags":                encode([]ceBucket{{Bucket: good.Bucket, Region: good.Region, Bytes: good.Bytes}}),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			update(raw)
			r := h.json1("ce", "GetCostAndUsage", args)
			expect(t, r, 500, "InternalFailure")
			if _, leaked := r.body["ResultsByTime"]; leaked {
				t.Fatalf("returned partial measurements: %v", r.body)
			}
			var retained string
			if err := h.db.QueryRow("SELECT buckets FROM aws_ce_observations WHERE observed=?", day.Unix()).Scan(&retained); err != nil || retained != raw {
				t.Fatalf("read modified the sample: %q, %v", retained, err)
			}
		})
	}
	update(encode([]ceBucket{good}))
	r := h.json1("ce", "GetCostAndUsage", args)
	expect(t, r, 200, "")
	days := r.body["ResultsByTime"].([]any)
	if len(days) != 2 {
		t.Fatal(days)
	}
	for _, entry := range days {
		usage := entry.(map[string]any)["Total"].(map[string]any)["UsageQuantity"].(map[string]any)
		if usage["Amount"] != "7" || usage["Unit"] != "Bytes" {
			t.Fatal(usage)
		}
	}
}

func TestCostExplorerCurrentPermissionsAndPageIntegrity(t *testing.T) {
	h := ceTestHarness(t)
	day := ceDay(h.now)
	args := map[string]any{"TimePeriod": map[string]string{"Start": day.Format(time.DateOnly), "End": day.AddDate(0, 0, 1).Format(time.DateOnly)}, "TagKey": "team"}
	var buckets []ceBucket
	for i := range 17 {
		buckets = append(buckets, ceBucket{Bucket: fmt.Sprintf("source-%02d", i), Region: "us-east-1", Bytes: int64(i), Tags: map[string]string{"team": fmt.Sprintf("group-%02d", i)}})
	}
	putCETestSample(t, h, h.now, 1, buckets)
	call := func() reply { return h.json1("ce", "GetTags", args) }
	getFirst := call()
	expect(t, getFirst, 200, "")
	token := getFirst.body["NextPageToken"].(string)
	args["NextPageToken"] = token
	wire, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	wire[len(wire)-1] ^= 1
	args["NextPageToken"] = base64.RawURLEncoding.EncodeToString(wire)
	expect(t, call(), 400, "InvalidNextTokenException")
	args["NextPageToken"] = token
	snapshot := h.engine.cfg.AuthorizeSnapshot
	h.engine.cfg.AuthorizeSnapshot = nil
	expect(t, call(), 500, "InternalFailure")
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		return nil, errors.New("policy temporarily unavailable")
	}
	expect(t, call(), 500, "InternalFailure")
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) { return nil, nil }
	expect(t, call(), 500, "InternalFailure")
	h.engine.cfg.AuthorizeSnapshot = snapshot
	for _, action := range []string{"s3:ListAllMyBuckets *", "s3:ListBucket arn:aws:s3:::source-16", "s3:GetBucketTagging arn:aws:s3:::source-16"} {
		h.policy.deny[action] = true
		r := call()
		expect(t, r, 403, "AccessDeniedException")
		if _, leaked := r.body["Tags"]; leaked {
			t.Fatal(r.body)
		}
		delete(h.policy.deny, action)
	}
	next := call()
	expect(t, next, 200, "")
	if !slices.Equal(next.body["Tags"].([]any), []any{"group-16"}) || next.body["NextPageToken"] != nil {
		t.Fatal(next.body)
	}
	delete(args, "NextPageToken")
	h.engine.cfg.CostExplorerMicrosPerByteDay = 0
	expect(t, call(), 400, "DataUnavailableException")
}

func TestCostExplorerPeriodAndTagFilterBoundaries(t *testing.T) {
	h := ceTestHarness(t)
	day := ceDay(h.now)
	period := func(a, b int) map[string]string {
		return map[string]string{"Start": day.AddDate(0, 0, a).Format(time.DateOnly), "End": day.AddDate(0, 0, b).Format(time.DateOnly)}
	}
	putCETestSample(t, h, h.now, 1, []ceBucket{{Bucket: "alice", Region: "us-east-1", Bytes: 1, Tags: map[string]string{"team": "red"}}})
	for _, bounds := range [][2]int{{-31, 0}, {0, 2}, {0, 0}, {0, -1}} {
		expect(t, h.json1("ce", "GetTags", map[string]any{"TimePeriod": period(bounds[0], bounds[1])}), 400, "ValidationException")
	}
	for _, key := range []string{"", strings.Repeat("a", 129)} {
		expect(t, h.json1("ce", "GetTags", map[string]any{"TimePeriod": period(0, 1), "TagKey": key}), 400, "ValidationException")
	}
	for _, search := range []string{"al\x00ice", strings.Repeat("a", 257)} {
		expect(t, h.json1("ce", "GetTags", map[string]any{"TimePeriod": period(0, 1), "SearchString": search}), 400, "ValidationException")
	}
	clause := map[string]any{"Tags": map[string]any{"Key": "team", "Values": []string{"red"}}}
	var tooMany []string
	for i := range 17 {
		tooMany = append(tooMany, fmt.Sprintf("group-%02d", i))
	}
	for _, filter := range []map[string]any{
		{}, {"And": []any{clause, map[string]any{"And": []any{clause, clause}}}},
		{"Tags": map[string]any{"Key": "team", "Values": []string{}}},
		{"Tags": map[string]any{"Key": "team", "Values": tooMany}},
	} {
		expect(t, h.json1("ce", "GetTags", map[string]any{"TimePeriod": period(0, 1), "Filter": filter}), 400, "ValidationException")
	}
	r := h.json1("ce", "GetTags", map[string]any{"TimePeriod": period(0, 1), "TagKey": "team", "SearchString": "RE", "Filter": clause})
	expect(t, r, 200, "")
	if !slices.Equal(r.body["Tags"].([]any), []any{"red"}) {
		t.Fatal(r.body)
	}
}

func TestCostExplorerGroupedRatesAndTagSuggestionsShareOneObservation(t *testing.T) {
	h := ceTestHarness(t)
	day := ceDay(h.now)
	period := map[string]string{"Start": day.Format(time.DateOnly), "End": day.AddDate(0, 0, 1).Format(time.DateOnly)}
	putCETestSample(t, h, h.now, 1_000_000, []ceBucket{
		{Bucket: "second", Region: "us-east-1", Bytes: 2, Tags: map[string]string{"team": "alpha", "project": "zeta"}},
		{Bucket: "first", Region: "us-east-1", Bytes: 1, Tags: map[string]string{"team": "alpha", "project": "alpha"}},
		{Bucket: "excluded", Region: "us-east-1", Bytes: 4, Tags: map[string]string{"team": "beta", "project": "private"}},
	})
	filter := map[string]any{"Tags": map[string]any{"Key": "team", "Values": []string{"alpha"}}}
	groups := []map[string]string{{"Type": "TAG", "Key": "team"}, {"Type": "TAG", "Key": "project"}}
	args := map[string]any{"TimePeriod": period, "Granularity": "DAILY", "Metrics": []string{"UnblendedCost"}, "GroupBy": groups, "Filter": filter}
	usage := h.json1("ce", "GetCostAndUsage", args)
	expect(t, usage, 200, "")
	items := usage.body["ResultsByTime"].([]any)[0].(map[string]any)["Groups"].([]any)
	if len(items) != 2 {
		t.Fatal(items)
	}
	for i, want := range []struct{ project, amount string }{{"alpha", "1"}, {"zeta", "2"}} {
		g := items[i].(map[string]any)
		cost := g["Metrics"].(map[string]any)["UnblendedCost"].(map[string]any)
		if !slices.Equal(g["Keys"].([]any), []any{"team$alpha", "project$" + want.project}) || cost["Amount"] != want.amount || cost["Unit"] != "USD" {
			t.Fatal(g)
		}
	}
	suggestions := map[string]any{"TimePeriod": period, "TagKey": "project", "Filter": filter}
	r := h.json1("ce", "GetTags", suggestions)
	expect(t, r, 200, "")
	if !slices.Equal(r.body["Tags"].([]any), []any{"alpha", "zeta"}) {
		t.Fatal(r.body)
	}
	args["GroupBy"] = append(groups, map[string]string{"Type": "DIMENSION", "Key": "SERVICE"})
	expect(t, h.json1("ce", "GetCostAndUsage", args), 400, "ValidationException")
	suggestions["TimePeriod"] = map[string]string{"Start": "2026-02-30", "End": "2026-03-01"}
	expect(t, h.json1("ce", "GetTags", suggestions), 400, "ValidationException")
}

func TestCostExplorerReadAfterStorageFailure(t *testing.T) {
	h := ceTestHarness(t)
	day := ceDay(h.now)
	args := map[string]any{"TimePeriod": map[string]string{"Start": day.Format(time.DateOnly), "End": day.AddDate(0, 0, 1).Format(time.DateOnly)}}
	putCETestSample(t, h, h.now, 1, []ceBucket{{Bucket: "data", Region: "us-east-1", Tags: map[string]string{"owner": "teacher"}}})
	for _, step := range []struct {
		sql  string
		code int
	}{{"ALTER TABLE aws_ce_observations RENAME TO saved_observations", 500}, {"ALTER TABLE saved_observations RENAME TO aws_ce_observations", 200}} {
		if _, err := h.db.Exec(step.sql); err != nil {
			t.Fatal(err)
		}
		r := h.json1("ce", "GetTags", args)
		expect(t, r, step.code, "")
		if step.code == 200 && !slices.Equal(r.body["Tags"].([]any), []any{"owner"}) {
			t.Fatal(r.body)
		}
		if step.code == 500 && (r.code() != "InternalFailure" || r.body["Tags"] != nil) {
			t.Fatal(r.body)
		}
	}
	if err := h.db.Close(); err != nil {
		t.Fatal(err)
	}
	expect(t, h.json1("ce", "GetTags", args), 500, "InternalFailure")
}
