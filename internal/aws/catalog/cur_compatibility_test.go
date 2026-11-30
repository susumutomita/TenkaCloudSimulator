package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

func curHourlyDefinition(name string) map[string]any {
	return map[string]any{
		"ReportName": name, "TimeUnit": "HOURLY", "Format": "textORcsv", "Compression": "ZIP",
		"S3Bucket": "local-billing", "S3Region": "us-east-1", "S3Prefix": "reports",
		"AdditionalSchemaElements": []any{},
	}
}

func TestCURHistoricalRegionReadAndRetirement(t *testing.T) {
	h := newHarness(t, costUsageReports)
	const region = "ap-northeast-1"
	regional := func(operation string, input map[string]any) reply {
		t.Helper()
		data, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		return h.do(newJSONRequest(h, "cur", operation, data, region))
	}
	name := "old-hourly"
	definition := curHourlyDefinition(name)
	definition["AdditionalArtifacts"] = []any{"REDSHIFT"}
	// This is the original metadata-only configuration, before S3 delivery is enabled.
	expect(t, regional("PutReportDefinition", map[string]any{"ReportDefinition": definition}), 200, "")
	h.engine.cfg.DeliverCURReport = func(context.Context, *sql.Tx, CURDelivery) error {
		t.Fatal("reading or retiring historical state invoked delivery")
		return nil
	}
	args := map[string]any{"ReportName": name}
	arn := "arn:aws:cur:" + region + ":000000000000:definition/" + name
	list := func() reply { return regional("DescribeReportDefinitions", map[string]any{}) }
	h.policy.deny["cur:DescribeReportDefinitions *"] = true
	expect(t, list(), 403, "AccessDeniedException")
	delete(h.policy.deny, "cur:DescribeReportDefinitions *")
	got := list()
	expect(t, got, 200, "")
	rows := got.body["ReportDefinitions"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["ReportName"] != name || rows[0].(map[string]any)["ReportStatus"] != nil {
		t.Fatalf("historical definition gained a delivery status: %v", rows)
	}
	expect(t, regional("ModifyReportDefinition", map[string]any{"ReportName": name, "ReportDefinition": definition}), 400, "ValidationException")
	h.policy.deny["cur:DeleteReportDefinition "+arn] = true
	expect(t, regional("DeleteReportDefinition", args), 403, "AccessDeniedException")
	delete(h.policy.deny, "cur:DeleteReportDefinition "+arn)
	expect(t, regional("DeleteReportDefinition", map[string]any{"ReportName": "unknown"}), 400, "ValidationException")
	expect(t, regional("DeleteReportDefinition", args), 200, "")
	expect(t, list(), 400, "ValidationException")
	expect(t, regional("PutReportDefinition", map[string]any{"ReportDefinition": definition}), 400, "ValidationException")
}

func TestCURRequiredPermissionsAndSnapshot(t *testing.T) {
	h := newHarness(t, costUsageReports)
	calls := 0
	h.engine.cfg.DeliverCURReport = func(context.Context, *sql.Tx, CURDelivery) error { calls++; return nil }
	arn := "arn:aws:cur:us-east-1:000000000000:definition/scoped"
	definition := curHourlyDefinition("scoped")
	put := func() reply {
		return h.json1("cur", "PutReportDefinition", map[string]any{"ReportDefinition": definition, "Tags": []any{map[string]any{"Key": "owner", "Value": "team"}}})
	}
	assertAbsent := func() {
		t.Helper()
		got := h.json1("cur", "DescribeReportDefinitions", map[string]any{})
		expect(t, got, 200, "")
		if rows := got.body["ReportDefinitions"].([]any); len(rows) != 0 || calls != 0 {
			t.Fatalf("refused operation reached delivery or stored a definition: %d, %v", calls, rows)
		}
	}
	for _, kind := range []string{"missing", "cancelled", "no evaluator"} {
		t.Run(kind, func(t *testing.T) {
			h.engine.cfg.AuthorizeSnapshot = nil
			switch kind {
			case "cancelled":
				h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) { return nil, context.Canceled }
			case "no evaluator":
				h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) { return nil, nil }
			}
			if got := put(); got.status < 500 {
				t.Fatalf("unavailable policy accepted: %s", got.raw)
			}
			assertAbsent()
		})
	}
	var deny string
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		return func(action, resource string) string {
			if action+" "+resource == deny {
				return "explicit-deny"
			}
			return "allowed"
		}, nil
	}
	for _, unmet := range []string{"cur:PutReportDefinition " + arn, "cur:TagResource " + arn, "s3:ListAllMyBuckets *", "s3:GetBucketLocation arn:aws:s3:::local-billing"} {
		deny = unmet
		expect(t, put(), 403, "AccessDeniedException")
		assertAbsent()
	}
	deny = ""
	for _, prefix := range []string{"/absolute", "a/../b", "a//b"} {
		definition["S3Prefix"] = prefix
		expect(t, put(), 400, "ValidationException")
		assertAbsent()
	}
	definition["S3Prefix"] = "reports/"
	expect(t, put(), 200, "")
	if calls != 1 {
		t.Fatalf("expected a single delivery, got %d", calls)
	}
}

func TestCURCapacityFreedOnlyBySuccessfulRetirement(t *testing.T) {
	h := newHarness(t, costUsageReports)
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		return func(string, string) string { return "allowed" }, nil
	}
	deny := false
	h.engine.cfg.DeliverCURReport = func(context.Context, *sql.Tx, CURDelivery) error {
		if deny {
			return errors.New("destination unavailable")
		}
		return nil
	}
	put := func(name string) reply {
		return h.json1("cur", "PutReportDefinition", map[string]any{"ReportDefinition": curHourlyDefinition(name)})
	}
	deny = true
	if r := put("failed"); r.status < 500 {
		t.Fatal(r)
	}
	deny = false
	for i := 0; i < 25; i++ {
		expect(t, put(fmt.Sprintf("report-%02d", i)), 200, "")
	}
	expect(t, put("replacement"), 400, "ReportLimitReachedException")
	edit := curHourlyDefinition("report-01")
	edit["TimeUnit"] = "DAILY"
	expect(t, h.json1("cur", "ModifyReportDefinition", map[string]any{"ReportName": "report-01", "ReportDefinition": edit}), 200, "")
	expect(t, h.json1("cur", "DeleteReportDefinition", map[string]any{"ReportName": "report-00"}), 200, "")
	expect(t, put("replacement"), 200, "")
	expect(t, put("still-full"), 400, "ReportLimitReachedException")
}
