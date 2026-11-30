package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// Drive the real CUR writer and native S3 state on an explicit clock. Wall
// clock SDK tests cannot reliably exercise three same-day samples and expiry.
func TestCostExplorerObservesOnlyCommittedNativeDelivery(t *testing.T) {
	state, s3 := s3TestState(t)
	const source = "versions-test"
	const destination = "ce-exports"
	if err := s3.Create(destination, "us-east-1"); err != nil {
		t.Fatal(err)
	}
	if err := s3.SetTags(source, []S3Tag{{Key: "owner", Value: "alpha"}}); err != nil {
		t.Fatal(err)
	}
	put := func(value string) {
		t.Helper()
		if _, err := s3.Put(source, "usage", "text/plain", []byte(value), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)
	requestContext := t.Context()
	var cancelDuringMeasurement context.CancelFunc
	denied := ""
	decide := func(action, arn string) string {
		if cancelDuringMeasurement != nil && action == "s3:GetBucketTagging" && arn == "arn:aws:s3:::"+source {
			cancelDuringMeasurement()
		}
		if action+" "+arn == denied {
			return "explicit-deny"
		}
		return "allowed"
	}
	var services []*catalog.Service
	for _, s := range catalog.Services() {
		if s.Model == "cur" || s.Model == "ce" {
			services = append(services, s)
		}
	}
	cfg := catalog.Config{
		Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "owner",
		Now: func() time.Time { return now }, CostExplorerMicrosPerByteDay: 1000,
		Authorize:         func(_ context.Context, _ string, action, arn string) (string, error) { return decide(action, arn), nil },
		AuthorizeSnapshot: func(context.Context, string) (func(string, string) string, error) { return decide, nil },
		DeliverCURReport:  DeliverCURReport,
	}
	engine, err := catalog.New(state.Database(), cfg, services)
	if err != nil {
		t.Fatal(err)
	}
	call := func(target string, input any, status int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequestWithContext(requestContext, "POST", "/", bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/x-amz-json-1.1")
		r.Header.Set("X-Amz-Target", target)
		r.Header.Set("X-Simulator-Region", "us-east-1")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: %d %s", target, w.Code, w.Body.String())
		}
		var result map[string]any
		if w.Body.Len() != 0 {
			if err = json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	definition := map[string]any{"ReportName": "observed", "TimeUnit": "DAILY", "Format": "textORcsv", "Compression": "GZIP",
		"S3Bucket": destination, "S3Region": "us-east-1", "S3Prefix": "test", "ReportVersioning": "OVERWRITE_REPORT", "AdditionalSchemaElements": []string{"RESOURCES"}}
	replace := func(status int) {
		t.Helper()
		call("AWSOrigamiServiceGatewayService.ModifyReportDefinition", map[string]any{"ReportName": "observed", "ReportDefinition": definition}, status)
	}
	count := func(want int) {
		t.Helper()
		var got int
		if err := state.Database().QueryRow("SELECT count(*) FROM aws_ce_observations").Scan(&got); err != nil || got != want {
			t.Fatalf("observations = %d, want %d: %v", got, want, err)
		}
	}
	forecast := func(status int) string {
		t.Helper()
		input := map[string]any{"Metric": "UNBLENDED_COST", "Granularity": "DAILY", "TimePeriod": map[string]string{"Start": now.Format(time.DateOnly), "End": now.AddDate(0, 0, 1).Format(time.DateOnly)}}
		result := call("AWSInsightsIndexService.GetCostForecast", input, status)
		if status == 200 {
			return result["Total"].(map[string]any)["Amount"].(string)
		}
		return result["__type"].(string)
	}
	put("a")
	call("AWSOrigamiServiceGatewayService.PutReportDefinition", map[string]any{"ReportDefinition": definition}, 200)
	count(1)
	put("bb")
	replace(200)
	count(1)
	if forecast(400) != "DataUnavailableException" {
		t.Fatal("replayed same-second report supplied forecast history")
	}
	manifest := "test/observed/20260301-20260401/observed-Manifest.json"
	before, err := s3.Get(destination, manifest, "")
	if err != nil {
		t.Fatal(err)
	}
	put("ccc")
	now = now.Add(time.Second)
	denied = "s3:GetBucketTagging arn:aws:s3:::" + source
	replace(403)
	after, err := s3.Get(destination, manifest, "")
	if err != nil || before.Sequence != after.Sequence || !bytes.Equal(before.Data, after.Data) {
		t.Fatal("failed sample replaced CUR output", err)
	}
	count(1)
	denied = ""
	// A stored tag invalid for native S3 must also abort the CUR transaction,
	// leaving the previous observations and object generation readable.
	const invalidTags = `[{"Key":"aws:reserved","Value":"demo"}]`
	if _, err := state.Database().Exec("UPDATE aws_s3_tags SET document=? WHERE bucket=?", invalidTags, source); err != nil {
		t.Fatal(err)
	}
	if tags, err := s3.Tags(source); err == nil || tags != nil {
		t.Fatalf("native S3 returned invalid tags %v, %v", tags, err)
	}
	replace(500)
	count(1)
	after, err = s3.Get(destination, manifest, "")
	if err != nil || after.Sequence != before.Sequence || !bytes.Equal(after.Data, before.Data) {
		t.Fatalf("invalid source tags changed the CUR manifest: %v", err)
	}
	var retainedTags string
	if err := state.Database().QueryRow("SELECT document FROM aws_s3_tags WHERE bucket=?", source).Scan(&retainedTags); err != nil || retainedTags != invalidTags {
		t.Fatalf("reading a corrupt tag set changed the stored document: %q, %v", retainedTags, err)
	}
	if err := s3.SetTags(source, []S3Tag{{Key: "owner", Value: "alpha"}}); err != nil {
		t.Fatal(err)
	}
	// Cancel a real native HTTP request after CUR writing has reached CE tag
	// admission. Neither the new exposure nor the overwritten manifest persists.
	requestContext, cancelDuringMeasurement = context.WithCancel(t.Context())
	replace(500)
	cancelDuringMeasurement()
	cancelDuringMeasurement = nil
	requestContext = t.Context()
	count(1)
	after, err = s3.Get(destination, manifest, "")
	if err != nil || after.Sequence != before.Sequence || !bytes.Equal(after.Data, before.Data) {
		t.Fatal("interrupted measurement replaced the last delivered manifest", err)
	}
	replace(200)
	count(2)
	if got := forecast(200); got != "0.0025" {
		t.Fatal(got)
	}
	now = now.Add(time.Second)
	put("123456789")
	replace(200)
	count(2)
	if got := forecast(200); got != "0.006" {
		t.Fatal(got)
	}
	now = now.Add(-2 * time.Second)
	replace(400)
	count(2)
	now = now.AddDate(0, 0, 32)
	replace(200)
	count(1)
	if forecast(400) != "DataUnavailableException" {
		t.Fatal("expired samples supplied forecast history")
	}
	tagArgs := map[string]any{"TimePeriod": map[string]string{"Start": now.Format(time.DateOnly), "End": now.AddDate(0, 0, 1).Format(time.DateOnly)}, "TagKey": "owner"}
	tags := call("AWSInsightsIndexService.GetTags", tagArgs, 200)
	if !slices.Equal(tags["Tags"].([]any), []any{"alpha"}) {
		t.Fatal(tags)
	}
	denied = "s3:ListBucket arn:aws:s3:::" + source
	call("AWSInsightsIndexService.GetTags", tagArgs, 403)
	count(1)

	// A report may have many genuine sources. An over-limit measurement must
	// leave both the last published amount and the S3 manifest in place.
	denied = ""
	// The destination may contain an ordinary customer object alongside the
	// report files. CUR omits its destination, but CE requires permission to
	// measure that object, and both publications share one transaction.
	periodStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	currentKey := "test/observed/" + periodStart.Format("20060102") + "-" + periodStart.AddDate(0, 1, 0).Format("20060102") + "/observed-Manifest.json"
	published, err := s3.Get(destination, currentKey, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Put(destination, "customer-note", "text/plain", []byte("notice"), "", ""); err != nil {
		t.Fatal(err)
	}
	put("changed")
	now = now.Add(time.Second)
	priorGeneration := func() {
		t.Helper()
		count(1)
		v, err := s3.Get(destination, currentKey, "")
		if err != nil || v.Sequence != published.Sequence || !bytes.Equal(v.Data, published.Data) {
			t.Fatal("failed measurement changed the prior report", err)
		}
	}
	denied = "s3:ListBucket arn:aws:s3:::" + destination
	replace(403)
	priorGeneration()
	denied = ""
	if _, err := state.Database().Exec(`CREATE TRIGGER refuse_cost_sample BEFORE INSERT ON aws_ce_observations BEGIN SELECT RAISE(ABORT,'sample not written'); END`); err != nil {
		t.Fatal(err)
	}
	replace(500)
	priorGeneration()
	if _, err := state.Database().Exec("DROP TRIGGER refuse_cost_sample"); err != nil {
		t.Fatal(err)
	}
	replace(200)
	count(2)
	if _, err := s3.Delete(destination, "customer-note", ""); err != nil {
		t.Fatal(err)
	}
	put("123456789")
	addSource := func(i int) string {
		t.Helper()
		bucket := fmt.Sprintf("meter-source-%03d", i)
		if err := s3.Create(bucket, "us-east-1"); err != nil {
			t.Fatal(err)
		}
		if _, err := s3.Put(bucket, "object", "text/plain", []byte("x"), "", ""); err != nil {
			t.Fatal(err)
		}
		return bucket
	}
	for i := range 127 {
		addSource(i)
	}
	now = now.Add(time.Second)
	replace(200)
	amount := func(want string) {
		t.Helper()
		result := call("AWSInsightsIndexService.GetCostAndUsage", map[string]any{"TimePeriod": tagArgs["TimePeriod"], "Granularity": "DAILY", "Metrics": []string{"UsageQuantity"}}, 200)
		day := result["ResultsByTime"].([]any)[0].(map[string]any)
		metric := day["Total"].(map[string]any)["UsageQuantity"].(map[string]any)
		if metric["Amount"] != want || metric["Unit"] != "Bytes" {
			t.Fatal(metric)
		}
	}
	amount("136")
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	key := "test/observed/" + start.Format("20060102") + "-" + start.AddDate(0, 1, 0).Format("20060102") + "/observed-Manifest.json"
	lastManifest, err := s3.Get(destination, key, "")
	if err != nil {
		t.Fatal(err)
	}
	checkRefusal := func(message string) {
		t.Helper()
		r := call("AWSOrigamiServiceGatewayService.ModifyReportDefinition", map[string]any{"ReportName": "observed", "ReportDefinition": definition}, 400)
		if r["__type"] != "ValidationException" || !strings.Contains(fmt.Sprint(r["Message"]), message) {
			t.Fatal(r)
		}
		current, err := s3.Get(destination, key, "")
		if err != nil || current.Sequence != lastManifest.Sequence || !bytes.Equal(current.Data, lastManifest.Data) {
			t.Fatal("rejected observation replaced the manifest", err)
		}
		count(2)
		amount("136")
	}
	now = now.Add(time.Second)
	extra := addSource(127)
	checkRefusal("128 measured buckets")
	if _, err := s3.Delete(extra, "object", ""); err != nil {
		t.Fatal(err)
	}
	// Individually valid tag sets can collectively exceed the total metadata bound.
	tagsForMeter := make([]S3Tag, 50)
	for i := range tagsForMeter {
		tagsForMeter[i] = S3Tag{Key: fmt.Sprintf("tag-%02d", i), Value: strings.Repeat("v", 256)}
	}
	for i := range 90 {
		if err := s3.SetTags(fmt.Sprintf("meter-source-%03d", i), tagsForMeter); err != nil {
			t.Fatal(err)
		}
	}
	put("0123456789")
	checkRefusal("retained metadata bound")
	for i := range 30 {
		if err := s3.SetTags(fmt.Sprintf("meter-source-%03d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	replace(200)
	amount("137")
}
