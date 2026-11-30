package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
)

func TestCURDefinitionSharesNativeDeliveryCheckpoint(t *testing.T) {
	h := newHarness(t, costUsageReports)
	h.engine.cfg.AuthorizeSnapshot = func(_ context.Context, principal string) (func(string, string) string, error) {
		return func(action, resource string) string {
			v, _ := h.policy.authorize(context.Background(), principal, action, resource)
			return v
		}, nil
	}
	reject := false
	h.engine.cfg.DeliverCURReport = func(ctx context.Context, tx *sql.Tx, d CURDelivery) error {
		if d.DefinitionSeq == 0 || d.Name != "daily" || !d.IncludeResources {
			return errors.New("incorrect native delivery")
		}
		if reject {
			_, err := tx.ExecContext(ctx, "DELETE FROM aws_catalog_resources WHERE service='cur' AND seq=?", d.DefinitionSeq)
			return err
		}
		return nil
	}
	report := map[string]any{"ReportName": "daily", "TimeUnit": "DAILY", "Format": "textORcsv", "Compression": "GZIP", "S3Bucket": "outputs", "S3Region": "us-east-1", "S3Prefix": "p", "AdditionalSchemaElements": []any{"RESOURCES"}, "ReportVersioning": "OVERWRITE_REPORT"}
	put := func() reply { return h.json1("cur", "PutReportDefinition", map[string]any{"ReportDefinition": report}) }
	modify := func() reply {
		return h.json1("cur", "ModifyReportDefinition", map[string]any{"ReportName": "daily", "ReportDefinition": report})
	}
	list := func() []any {
		return h.json1("cur", "DescribeReportDefinitions", map[string]any{}).body["ReportDefinitions"].([]any)
	}
	reject = true
	if put().status < 400 || len(list()) != 0 {
		t.Fatal("failed final check published a definition")
	}
	reject = false
	expect(t, put(), 200, "")
	report["TimeUnit"] = "MONTHLY"
	delete(report, "ReportVersioning")
	reject = true
	if modify().status < 400 || list()[0].(map[string]any)["TimeUnit"] != "DAILY" {
		t.Fatal("failed replacement discarded prior generation")
	}
	reject = false
	expect(t, modify(), 200, "")
	current := list()[0].(map[string]any)
	if _, present := current["ReportVersioning"]; present || current["TimeUnit"] != "MONTHLY" || current["ReportStatus"].(map[string]any)["lastStatus"] != "SUCCESS" {
		t.Fatal(current)
	}
	for _, invalid := range []map[string]any{{"Format": "Parquet", "Compression": "Parquet"}, {"S3Prefix": "../reports"}, {"RefreshClosedReports": true}, {"AdditionalSchemaElements": []any{"SPLIT_COST_ALLOCATION_DATA"}}, {"AdditionalArtifacts": []any{"REDSHIFT"}}} {
		payload := map[string]any{}
		for k, v := range report {
			payload[k] = v
		}
		for k, v := range invalid {
			payload[k] = v
		}
		if got := h.json1("cur", "ModifyReportDefinition", map[string]any{"ReportName": "daily", "ReportDefinition": payload}); got.status < 400 {
			t.Fatal(got)
		}
	}
	expect(t, h.json1("cur", "DeleteReportDefinition", map[string]any{"ReportName": "daily"}), 200, "")
}

func TestCURDefinitionReturnsModeledQuota(t *testing.T) {
	h := newHarness(t, costUsageReports)
	report := map[string]any{"TimeUnit": "DAILY", "Format": "textORcsv", "Compression": "GZIP", "S3Bucket": "outputs", "S3Region": "us-east-1", "S3Prefix": "p", "AdditionalSchemaElements": []any{}}
	for i := 0; i < 26; i++ {
		report["ReportName"] = fmt.Sprintf("report-%02d", i)
		got := h.json1("cur", "PutReportDefinition", map[string]any{"ReportDefinition": report})
		if i == 25 {
			expect(t, got, 400, "ReportLimitReachedException")
		} else {
			expect(t, got, 200, "")
		}
	}
}
