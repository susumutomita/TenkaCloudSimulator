package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	taStdARN  = "arn:aws:trustedadvisor::000000000000:recommendation/rec-std"
	taPriARN  = "arn:aws:trustedadvisor::000000000000:recommendation/rec-pri"
	taCostARN = "arn:aws:trustedadvisor::000000000000:recommendation/rec-cost"
	taResPfx  = "arn:aws:trustedadvisor::000000000000:recommendation-resource/"
)

// taDataJSON is operator-supplied synthetic data written the way the
// documented file is. Nothing in it is an AWS finding.
func taDataJSON() string {
	return `{
 "checks": [
  {"id": "sim-check-1", "name": "Synthetic bucket check", "description": "Synthetic description", "awsServices": ["s3"], "pillars": ["security"], "source": "manual", "metadata": {"0": "Region", "1": "Bucket"}},
  {"id": "sim-check-2", "name": "Synthetic cost check", "description": "Synthetic cost", "awsServices": ["ec2", "ebs"], "pillars": ["cost_optimizing"], "source": "ta_check", "metadata": {}}
 ],
 "recommendations": [
  {"id": "rec-std", "checkId": "sim-check-1", "name": "Standard", "description": "Synthetic standard", "type": "standard", "pillars": ["security"], "awsServices": ["s3"], "source": "manual",
   "lastUpdatedAt": "2026-11-01T00:00:00.250Z",
   "resources": [
    {"id": "res-ok", "awsResourceId": "bucket-a", "regionCode": "us-east-1", "status": "ok", "metadata": {"0": "us-east-1"}, "lastUpdatedAt": "2026-11-01T00:00:00Z"},
    {"id": "res-warn", "awsResourceId": "bucket-b", "regionCode": "us-west-2", "status": "warning", "metadata": {}, "lastUpdatedAt": "2026-11-01T00:00:00Z"},
    {"id": "res-err", "awsResourceId": "bucket-c", "regionCode": "us-east-1", "status": "error", "metadata": {}, "lastUpdatedAt": "2026-11-01T00:00:00Z"}]},
  {"id": "rec-pri", "name": "Priority", "description": "Synthetic priority", "type": "priority", "pillars": ["fault_tolerance"], "awsServices": ["rds"], "source": "manual",
   "lastUpdatedAt": "2026-11-02T00:00:00Z", "createdAt": "2026-10-30T00:00:00Z", "createdBy": "Synthetic account team", "lifecycleStage": "pending_response",
   "resources": [{"id": "res-pri", "awsResourceId": "db-a", "regionCode": "eu-west-1", "status": "warning", "metadata": {}, "lastUpdatedAt": "2026-11-02T00:00:00Z"}]},
  {"id": "rec-cost", "checkId": "sim-check-2", "name": "Cost", "description": "Synthetic cost", "type": "standard", "pillars": ["cost_optimizing"], "awsServices": ["ec2"], "source": "ta_check",
   "lastUpdatedAt": "2026-11-03T00:00:00Z", "costOptimizing": {"estimatedMonthlySavings": 12.5, "estimatedPercentMonthlySavings": 3}, "resources": []}
 ]
}`
}

func taHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, trustedAdvisor)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123e6, time.UTC)
	taRestart(t, h, taDataJSON())
	return h
}

// taRestart builds a new engine over the same database, as a process restart does.
func taRestart(t *testing.T, h *harness, data string) {
	t.Helper()
	cfg := h.engine.cfg
	cfg.TrustedAdvisor = nil
	if data != "" {
		parsed, err := ParseTrustedAdvisorData([]byte(data))
		if err != nil {
			t.Fatal(err)
		}
		cfg.TrustedAdvisor = parsed
	}
	engine, err := New(h.db, cfg, []*Service{trustedAdvisor})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
}

func (h *harness) ta(method, path string, input any) reply {
	h.t.Helper()
	return h.rest("trustedadvisor", method, path, input)
}

func (h *harness) taIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, strings.NewReader(string(body)))
	sign(req, "trustedadvisor", region)
	return h.do(req)
}

func taQuery(path string, params map[string]string) string {
	values := url.Values{}
	for k, v := range params {
		values.Set(k, v)
	}
	if len(values) == 0 {
		return path
	}
	return path + "?" + values.Encode()
}

func taGetRec(t *testing.T, h *harness, arn string) map[string]any {
	t.Helper()
	r := h.ta("GET", "/v1/recommendations/"+url.PathEscape(arn), nil)
	expect(t, r, 200, "")
	return r.body["recommendation"].(map[string]any)
}

func taIDs(t *testing.T, r reply, member string) []string {
	t.Helper()
	expect(t, r, 200, "")
	items, ok := r.body[member].([]any)
	if !ok {
		t.Fatalf("%s missing: %s", member, r.raw)
	}
	ids := []string{}
	for _, item := range items {
		ids = append(ids, str(item.(map[string]any)["id"]))
	}
	return ids
}

func taLifecycle(h *harness, arn string, input map[string]any) reply {
	return h.ta("PUT", "/v1/recommendations/"+url.PathEscape(arn)+"/lifecycle", input)
}

func taExclude(h *harness, entries ...any) reply {
	return h.ta("PUT", "/v1/batch-update-recommendation-resource-exclusion", map[string]any{"recommendationResourceExclusions": entries})
}

func taEntry(arn string, excluded bool) map[string]any {
	return map[string]any{"arn": arn, "isExcluded": excluded}
}

func taRows(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out []string
	for _, query := range []string{"SELECT ifnull(recommendation,'NULL')||':'||stage||':'||ifnull(reason,'')||':'||ifnull(reason_code,'')||':'||updated_ms||':'||ifnull(resolved_ms,'') FROM aws_ta_lifecycle ORDER BY 1",
		"SELECT recommendation||':'||resource||':'||excluded||':'||updated_ms FROM aws_ta_exclusions ORDER BY 1"} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			out = append(out, line)
		}
		rows.Close()
	}
	return strings.Join(out, "\n")
}

func TestTrustedAdvisorDataFileIsValidatedWhole(t *testing.T) {
	good := taDataJSON()
	parsed, err := ParseTrustedAdvisorData([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Language != "en" || len(parsed.Checks) != 2 || len(parsed.Recommendations) != 3 {
		t.Fatalf("parsed %+v", parsed)
	}
	if d, err := ParseTrustedAdvisorData([]byte(`{"language":"ja","checks":[],"recommendations":[]}`)); err != nil || d.Language != "ja" {
		t.Fatalf("an empty file in Japanese: %v", err)
	}
	replace := func(old, replacement string) string {
		if !strings.Contains(good, old) {
			t.Fatalf("fixture lacks %q", old)
		}
		return strings.Replace(good, old, replacement, 1)
	}
	many := func(n int, item string) string {
		items := make([]string, n)
		for i := range items {
			items[i] = fmt.Sprintf(item, i)
		}
		return strings.Join(items, ",")
	}
	check := `{"id":"c%d","name":"n","description":"d","awsServices":["s3"],"pillars":["security"],"source":"manual","metadata":{}}`
	rec := `{"id":"r%d","name":"n","description":"d","type":"standard","pillars":["security"],"awsServices":["s3"],"source":"manual","lastUpdatedAt":"2026-11-01T00:00:00Z","resources":[]}`
	res := `{"id":"x%d","awsResourceId":"a","regionCode":"us-east-1","status":"ok","metadata":{},"lastUpdatedAt":"2026-11-01T00:00:00Z"}`
	meta := `"k%d":"v"`
	for name, bad := range map[string]string{
		"unknown member":           replace(`"checks": [`, `"price": 1, "checks": [`),
		"member in another case":   replace(`"checks": [`, `"Checks": [`),
		"member twice":             replace(`"checks": [`, `"language": "en", "language": "ja", "checks": [`),
		"metadata key twice":       replace(`{"0": "Region", "1": "Bucket"}`, `{"0": "Region", "0": "Bucket"}`),
		"trailing document":        good + `{}`,
		"nested too deeply":        replace(`"metadata": {}}`, `"metadata": {"a": {"id": {"id": {"id": {}}}}}}`),
		"malformed":                replace(`"checks": [`, `"checks": [}`),
		"key not a string":         `{1: 2}`,
		"empty document":           ``,
		"null document":            `null`,
		"array document":           ` [] `,
		"wrong member type":        replace(`"name": "Synthetic bucket check"`, `"name": 5`),
		"recommendation name":      replace(`"name": "Standard"`, `"name": ""`),
		"unknown language":         replace(`"checks": [`, `"language": "xx", "checks": [`),
		"check id pattern":         replace(`"id": "sim-check-1"`, `"id": "sim check"`),
		"check id too long":        replace(`"id": "sim-check-1"`, `"id": "`+strings.Repeat("c", 33)+`"`),
		"check id twice":           replace(`"id": "sim-check-2"`, `"id": "sim-check-1"`),
		"check name empty":         replace(`"name": "Synthetic bucket check"`, `"name": ""`),
		"check name control":       replace(`"name": "Synthetic bucket check"`, `"name": "a\u0007b"`),
		"check description empty":  replace(`"description": "Synthetic description"`, `"description": ""`),
		"check description long":   replace(`"description": "Synthetic description"`, `"description": "`+strings.Repeat("d", 4097)+`"`),
		"no service":               replace(`"awsServices": ["s3"], "pillars": ["security"], "source": "manual", "metadata": {"0"`, `"awsServices": [], "pillars": ["security"], "source": "manual", "metadata": {"0"`),
		"service too short":        replace(`"awsServices": ["s3"]`, `"awsServices": ["s"]`),
		"service too long":         replace(`"awsServices": ["s3"]`, `"awsServices": ["`+strings.Repeat("s", 31)+`"]`),
		"service twice":            replace(`"awsServices": ["ec2", "ebs"]`, `"awsServices": ["ec2", "ec2"]`),
		"too many services":        replace(`"awsServices": ["ec2", "ebs"]`, `"awsServices": ["s1","s2","s3","s4","s5","s6","s7","s8","s9","s10","s11"]`),
		"no pillar":                replace(`"pillars": ["cost_optimizing"], "source": "ta_check", "metadata"`, `"pillars": [], "source": "ta_check", "metadata"`),
		"unknown pillar":           replace(`"pillars": ["security"]`, `"pillars": ["speed"]`),
		"pillar twice":             replace(`"pillars": ["security"]`, `"pillars": ["security", "security"]`),
		"unknown source":           replace(`"source": "manual"`, `"source": "oracle"`),
		"too many metadata":        replace(`{"0": "Region", "1": "Bucket"}`, `{`+many(33, meta)+`}`),
		"metadata value long":      replace(`"1": "Bucket"`, `"1": "`+strings.Repeat("b", 257)+`"`),
		"metadata empty key":       replace(`"1": "Bucket"`, `"": "Bucket"`),
		"too many checks":          replace(`"checks": [`, `"checks": [`+many(199, check)+`,`),
		"too many recommendations": replace(`"recommendations": [`, `"recommendations": [`+many(198, rec)+`,`),
		"recommendation id":        replace(`"id": "rec-std"`, `"id": "rec/std"`),
		"recommendation id long":   replace(`"id": "rec-std"`, `"id": "`+strings.Repeat("r", 65)+`"`),
		"recommendation id twice":  replace(`"id": "rec-cost"`, `"id": "rec-std"`),
		"unknown check":            replace(`"checkId": "sim-check-1"`, `"checkId": "sim-check-9"`),
		"unknown type":             replace(`"type": "standard"`, `"type": "manual"`),
		"time without zone":        replace(`"lastUpdatedAt": "2026-11-01T00:00:00.250Z"`, `"lastUpdatedAt": "2026-11-01T00:00:00+00:00"`),
		"time not a time":          replace(`"lastUpdatedAt": "2026-11-01T00:00:00.250Z"`, `"lastUpdatedAt": "yesterday"`),
		"priority without stage":   replace(`"lifecycleStage": "pending_response"`, `"lifecycleStage": ""`),
		"priority unknown stage":   replace(`"lifecycleStage": "pending_response"`, `"lifecycleStage": "closed"`),
		"priority bad createdAt":   replace(`"createdAt": "2026-10-30T00:00:00Z"`, `"createdAt": "2026-10-30"`),
		"priority createdBy long":  replace(`"createdBy": "Synthetic account team"`, `"createdBy": "`+strings.Repeat("a", 257)+`"`),
		"standard with stage":      replace(`"type": "standard", "pillars": ["security"]`, `"type": "standard", "lifecycleStage": "in_progress", "pillars": ["security"]`),
		"standard with createdBy":  replace(`"type": "standard", "pillars": ["security"]`, `"type": "standard", "createdBy": "x", "pillars": ["security"]`),
		"cost without pillar":      replace(`"pillars": ["security"], "awsServices": ["s3"], "source": "manual",`+"\n"+`   "lastUpdatedAt"`, `"pillars": ["security"], "awsServices": ["s3"], "source": "manual", "costOptimizing": {"estimatedMonthlySavings": 1, "estimatedPercentMonthlySavings": 1},`+"\n"+`   "lastUpdatedAt"`),
		"negative savings":         replace(`"estimatedMonthlySavings": 12.5`, `"estimatedMonthlySavings": -1`),
		"negative percent":         replace(`"estimatedPercentMonthlySavings": 3`, `"estimatedPercentMonthlySavings": -1`),
		"percent above 100":        replace(`"estimatedPercentMonthlySavings": 3`, `"estimatedPercentMonthlySavings": 100.5`),
		"too many resources":       replace(`"resources": []`, `"resources": [`+many(101, res)+`]`),
		"resource id":              replace(`"id": "res-ok"`, `"id": "res ok"`),
		"resource id twice":        replace(`"id": "res-warn"`, `"id": "res-ok"`),
		"resource id empty":        replace(`"awsResourceId": "bucket-a"`, `"awsResourceId": ""`),
		"resource id long":         replace(`"awsResourceId": "bucket-a"`, `"awsResourceId": "`+strings.Repeat("a", 257)+`"`),
		"region not a region":      replace(`"regionCode": "us-west-2"`, `"regionCode": "somewhere"`),
		"region too long":          replace(`"regionCode": "us-west-2"`, `"regionCode": "us-northwesternmost-2"`),
		"region too short":         replace(`"regionCode": "us-west-2"`, `"regionCode": "ab-cd-1"`),
		"resource status":          replace(`"status": "warning"`, `"status": "critical"`),
		"resource metadata":        replace(`"metadata": {"0": "us-east-1"}`, `"metadata": {"0": "a\tb"}`),
		"resource time":            replace(`"metadata": {"0": "us-east-1"}, "lastUpdatedAt": "2026-11-01T00:00:00Z"`, `"metadata": {"0": "us-east-1"}, "lastUpdatedAt": "2026-11-01"`),
	} {
		if _, err := ParseTrustedAdvisorData([]byte(bad)); err == nil || !strings.Contains(err.Error(), "Trusted Advisor data file") {
			t.Errorf("%s: accepted or wrong error: %v", name, err)
		}
	}
	if _, err := ParseTrustedAdvisorData(make([]byte, taFileLimit+1)); err == nil {
		t.Error("an oversized document was accepted")
	}
	// The bounds themselves are accepted.
	if _, err := ParseTrustedAdvisorData([]byte(replace(`"checks": [`, `"checks": [`+many(198, check)+`,`))); err != nil {
		t.Errorf("200 checks: %v", err)
	}
	if _, err := ParseTrustedAdvisorData([]byte(replace(`"resources": []`, `"resources": [`+many(100, res)+`]`))); err != nil {
		t.Errorf("100 resources: %v", err)
	}
	if _, err := ParseTrustedAdvisorData([]byte(replace(`"id": "sim-check-1"`, `"id": "`+strings.Repeat("c", 32)+`"`))); err == nil {
		t.Error("the fixture's recommendation still names sim-check-1, so renaming the check must fail")
	}
}

func TestTrustedAdvisorDataGivenDirectlyIsValidatedAtStartUp(t *testing.T) {
	h := newHarness(t, trustedAdvisor)
	cfg := h.engine.cfg
	cfg.TrustedAdvisor = &TrustedAdvisorData{Checks: []TrustedAdvisorCheck{{ID: "bad id"}}}
	if _, err := New(h.db, cfg, []*Service{trustedAdvisor}); err == nil || !strings.Contains(err.Error(), "Trusted Advisor data") {
		t.Fatalf("invalid data reached the engine: %v", err)
	}
}

// Storage faults on reads surface as errors, never as a partial answer.
func TestTrustedAdvisorReadFaultsAreReported(t *testing.T) {
	for _, op := range []string{"ListRecommendations", "GetRecommendation", "UpdateRecommendationLifecycle", "BatchUpdateRecommendationResourceExclusion"} {
		t.Run(op, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
				data, err := ParseTrustedAdvisorData([]byte(taDataJSON()))
				if err != nil {
					t.Fatal(err)
				}
				e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", TrustedAdvisor: data,
					Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil },
					Now:       func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 123e6, time.UTC) }}, []*Service{trustedAdvisor})
				if err != nil {
					t.Fatal(err)
				}
				// Rows in both tables, including stale ones, so every scan and delete runs.
				for _, statement := range []string{"INSERT INTO aws_ta_lifecycle VALUES('rec-pri','in_progress','Synthetic reason','low_priority',1,NULL)",
					"INSERT INTO aws_ta_lifecycle VALUES('gone','resolved',NULL,NULL,1,1)",
					"INSERT INTO aws_ta_exclusions VALUES('rec-std','res-ok',1,1)", "INSERT INTO aws_ta_exclusions VALUES('gone','gone',1,1)"} {
					if _, err := db.Exec(statement); err != nil {
						t.Fatal(err)
					}
				}
				b := e.bindings[0]
				input := map[string]any{}
				switch op {
				case "GetRecommendation":
					input["recommendationIdentifier"] = taStdARN
				case "UpdateRecommendationLifecycle":
					input["recommendationIdentifier"], input["lifecycleStage"] = taPriARN, "resolved"
				case "BatchUpdateRecommendationResourceExclusion":
					input["recommendationResourceExclusions"] = []any{map[string]any{"arn": taResPfx + "rec-std/res-err", "isExcluded": true}}
				}
				return func(context.Context) error {
					_, err := (&request{e: e, b: b, op: b.ops[op], official: b.model.Operations[op], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: "aws-global", input: input}).execute()
					return err
				}
			})
		})
	}
}

func TestTrustedAdvisorDataFileIsReadOnlyAsARegularFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data.json")
	if err := os.WriteFile(path, []byte(taDataJSON()), 0o600); err != nil {
		t.Fatal(err)
	}
	if d, err := LoadTrustedAdvisorData(path); err != nil || len(d.Recommendations) != 3 {
		t.Fatalf("load: %v", err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTrustedAdvisorData(link); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("a link was read: %v", err)
	}
	if _, err := LoadTrustedAdvisorData(filepath.Join(dir, "none.json")); err == nil {
		t.Fatal("a missing file was read")
	}
	large := filepath.Join(dir, "large.json")
	if err := os.WriteFile(large, make([]byte, taFileLimit+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTrustedAdvisorData(large); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Fatalf("an oversized file was read: %v", err)
	}
	unreadable := filepath.Join(dir, "unreadable.json")
	if err := os.WriteFile(unreadable, []byte("{}"), 0o000); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if _, err := LoadTrustedAdvisorData(unreadable); err == nil {
			t.Fatal("an unreadable file was read")
		}
	}
}

func TestTrustedAdvisorWithoutDataHasNothingToShow(t *testing.T) {
	h := newHarness(t, trustedAdvisor)
	if got := taIDs(t, h.ta("GET", "/v1/checks", nil), "checkSummaries"); len(got) != 0 {
		t.Fatalf("checks %v", got)
	}
	if got := taIDs(t, h.ta("GET", "/v1/recommendations", nil), "recommendationSummaries"); len(got) != 0 {
		t.Fatalf("recommendations %v", got)
	}
	expect(t, h.ta("GET", taQuery("/v1/checks", map[string]string{"language": "en"}), nil), 200, "")
	expect(t, h.ta("GET", taQuery("/v1/checks", map[string]string{"language": "ja"}), nil), 400, "ValidationException")
	expect(t, h.ta("GET", "/v1/recommendations/"+url.PathEscape(taStdARN), nil), 404, "ResourceNotFoundException")
	expect(t, h.ta("GET", "/v1/recommendations/"+url.PathEscape(taStdARN)+"/resources", nil), 404, "ResourceNotFoundException")
	expect(t, taLifecycle(h, taPriARN, map[string]any{"lifecycleStage": "in_progress"}), 404, "ResourceNotFoundException")
	r := taExclude(h, taEntry(taResPfx+"rec-std/res-ok", true))
	expect(t, r, 200, "")
	if errs := r.body["batchUpdateRecommendationResourceExclusionErrors"].([]any); len(errs) != 1 || errs[0].(map[string]any)["errorCode"] != "404" {
		t.Fatalf("errors %s", r.raw)
	}
	var n int
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_ta_lifecycle)+(SELECT count(*) FROM aws_ta_exclusions)").Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows %d %v", n, err)
	}
}

func TestTrustedAdvisorChecksAreListedWithTheirWireShape(t *testing.T) {
	h := taHarness(t)
	r := h.ta("GET", "/v1/checks", nil)
	if got := taIDs(t, r, "checkSummaries"); strings.Join(got, ",") != "sim-check-1,sim-check-2" {
		t.Fatalf("checks %v", got)
	}
	first := r.body["checkSummaries"].([]any)[0].(map[string]any)
	if first["arn"] != "arn:aws:trustedadvisor:::check/sim-check-1" || first["name"] != "Synthetic bucket check" || first["description"] != "Synthetic description" ||
		first["source"] != "manual" || fmt.Sprint(first["pillars"]) != "[security]" || fmt.Sprint(first["awsServices"]) != "[s3]" ||
		first["metadata"].(map[string]any)["1"] != "Bucket" {
		t.Fatalf("check %v", first)
	}
	if second := r.body["checkSummaries"].([]any)[1].(map[string]any); second["metadata"] == nil {
		t.Fatalf("an empty metadata map must still be present: %v", second)
	}
	for params, want := range map[string]string{
		"awsService=ebs":            "sim-check-2",
		"awsService=s3":             "sim-check-1",
		"pillar=security":           "sim-check-1",
		"pillar=cost_optimizing":    "sim-check-2",
		"source=ta_check":           "sim-check-2",
		"source=manual":             "sim-check-1",
		"pillar=performance":        "",
		"language=en&source=manual": "sim-check-1",
	} {
		if got := taIDs(t, h.ta("GET", "/v1/checks?"+params, nil), "checkSummaries"); strings.Join(got, ",") != want {
			t.Errorf("%s: %v, want %s", params, got, want)
		}
	}
	expect(t, h.ta("GET", "/v1/checks?language=ja", nil), 400, "ValidationException")
	expect(t, h.ta("GET", "/v1/checks?language=xx", nil), 400, "ValidationException")
	expect(t, h.ta("GET", "/v1/checks?maxResults=201", nil), 400, "ValidationException")
}

func TestTrustedAdvisorRecommendationsAreListedFilteredAndDescribed(t *testing.T) {
	h := taHarness(t)
	r := h.ta("GET", "/v1/recommendations", nil)
	if got := taIDs(t, r, "recommendationSummaries"); strings.Join(got, ",") != "rec-std,rec-pri,rec-cost" {
		t.Fatalf("recommendations %v", got)
	}
	items := r.body["recommendationSummaries"].([]any)
	std, pri, cost := items[0].(map[string]any), items[1].(map[string]any), items[2].(map[string]any)
	if std["arn"] != taStdARN || std["checkArn"] != "arn:aws:trustedadvisor:::check/sim-check-1" || std["status"] != "error" || std["type"] != "standard" {
		t.Fatalf("standard %v", std)
	}
	agg := std["resourcesAggregates"].(map[string]any)
	if fmt.Sprintf("%v %v %v", agg["okCount"], agg["warningCount"], agg["errorCount"]) != "1 1 1" {
		t.Fatalf("aggregates %v", agg)
	}
	if _, has := std["lifecycleStage"]; has {
		t.Fatalf("a standard recommendation has no lifecycle stage: %v", std)
	}
	if _, has := std["description"]; has {
		t.Fatalf("a summary carries no description: %v", std)
	}
	// Timestamps are ISO 8601 strings with milliseconds, as the model's timestampFormat says.
	if std["lastUpdatedAt"] != "2026-11-01T00:00:00.250Z" || pri["createdAt"] != "2026-10-30T00:00:00.000Z" {
		t.Fatalf("timestamps %v %v", std["lastUpdatedAt"], pri["createdAt"])
	}
	if pri["lifecycleStage"] != "pending_response" || pri["status"] != "warning" || pri["checkArn"] != nil {
		t.Fatalf("priority %v", pri)
	}
	costs := cost["pillarSpecificAggregates"].(map[string]any)["costOptimizing"].(map[string]any)
	if fmt.Sprintf("%v %v", costs["estimatedMonthlySavings"], costs["estimatedPercentMonthlySavings"]) != "12.5 3" || cost["status"] != "ok" {
		t.Fatalf("cost %v", cost)
	}
	for params, want := range map[string]string{
		"awsService=rds": "rec-pri",
		"checkIdentifier=" + url.QueryEscape("arn:aws:trustedadvisor:::check/sim-check-2"): "rec-cost",
		"pillar=security": "rec-std",
		"source=ta_check": "rec-cost",
		"status=warning":  "rec-pri",
		"status=ok":       "rec-cost",
		"type=priority":   "rec-pri",
		"type=standard":   "rec-std,rec-cost",
		"afterLastUpdatedAt=2026-11-02T00:00:00Z":                                              "rec-cost",
		"beforeLastUpdatedAt=2026-11-02T00:00:00Z":                                             "rec-std",
		"afterLastUpdatedAt=2026-11-01T00:00:00.250Z&beforeLastUpdatedAt=2026-11-03T00:00:00Z": "rec-pri",
	} {
		if got := taIDs(t, h.ta("GET", "/v1/recommendations?"+params, nil), "recommendationSummaries"); strings.Join(got, ",") != want {
			t.Errorf("%s: %v, want %s", params, got, want)
		}
	}
	full := taGetRec(t, h, taPriARN)
	if full["description"] != "Synthetic priority" || full["createdBy"] != "Synthetic account team" || full["lifecycleStage"] != "pending_response" {
		t.Fatalf("priority recommendation %v", full)
	}
	for _, member := range []string{"resolvedAt", "updateReason", "updateReasonCode", "updatedOnBehalfOf"} {
		if _, has := full[member]; has {
			t.Errorf("%s before any update: %v", member, full)
		}
	}
	// Identifiers name only this account's recommendations of the file.
	for _, arn := range []string{"arn:aws:trustedadvisor::111111111111:recommendation/rec-std", "arn:aws-cn:trustedadvisor::000000000000:recommendation/rec-std",
		"arn:aws:trustedadvisor::000000000000:recommendation/rec-none"} {
		expect(t, h.ta("GET", "/v1/recommendations/"+url.PathEscape(arn), nil), 404, "ResourceNotFoundException")
	}
	expect(t, h.ta("GET", "/v1/recommendations/"+url.PathEscape("arn:aws:trustedadvisor:::check/sim-check-1"), nil), 400, "ValidationException")
}

func TestTrustedAdvisorRecommendationResourcesAreListedAndFiltered(t *testing.T) {
	h := taHarness(t)
	path := "/v1/recommendations/" + url.PathEscape(taStdARN) + "/resources"
	r := h.ta("GET", path, nil)
	if got := taIDs(t, r, "recommendationResourceSummaries"); strings.Join(got, ",") != "res-ok,res-warn,res-err" {
		t.Fatalf("resources %v", got)
	}
	first := r.body["recommendationResourceSummaries"].([]any)[0].(map[string]any)
	if first["arn"] != taResPfx+"rec-std/res-ok" || first["recommendationArn"] != taStdARN || first["awsResourceId"] != "bucket-a" ||
		first["exclusionStatus"] != "included" || first["regionCode"] != "us-east-1" || first["lastUpdatedAt"] != "2026-11-01T00:00:00.000Z" ||
		first["metadata"].(map[string]any)["0"] != "us-east-1" {
		t.Fatalf("resource %v", first)
	}
	for params, want := range map[string]string{
		"regionCode=us-west-2":           "res-warn",
		"status=error":                   "res-err",
		"exclusionStatus=excluded":       "",
		"exclusionStatus=included":       "res-ok,res-warn,res-err",
		"regionCode=us-east-1&status=ok": "res-ok",
	} {
		if got := taIDs(t, h.ta("GET", path+"?"+params, nil), "recommendationResourceSummaries"); strings.Join(got, ",") != want {
			t.Errorf("%s: %v, want %s", params, got, want)
		}
	}
	if got := taIDs(t, h.ta("GET", "/v1/recommendations/"+url.PathEscape(taCostARN)+"/resources", nil), "recommendationResourceSummaries"); len(got) != 0 {
		t.Fatalf("cost resources %v", got)
	}
}

func TestTrustedAdvisorPagesFollowBoundTokens(t *testing.T) {
	h := taHarness(t)
	walk := func(path, member string) []string {
		var all []string
		token := ""
		for range 10 {
			params := map[string]string{"maxResults": "1"}
			if token != "" {
				params["nextToken"] = token
			}
			r := h.ta("GET", taQuery(path, params), nil)
			ids := taIDs(t, r, member)
			if len(ids) > 1 {
				t.Fatalf("page of %d", len(ids))
			}
			all = append(all, ids...)
			token = str(r.body["nextToken"])
			if token == "" {
				return all
			}
		}
		t.Fatal("paging did not end")
		return nil
	}
	if got := walk("/v1/checks", "checkSummaries"); strings.Join(got, ",") != "sim-check-1,sim-check-2" {
		t.Fatalf("checks %v", got)
	}
	if got := walk("/v1/recommendations", "recommendationSummaries"); strings.Join(got, ",") != "rec-std,rec-pri,rec-cost" {
		t.Fatalf("recommendations %v", got)
	}
	if got := walk("/v1/recommendations/"+url.PathEscape(taStdARN)+"/resources", "recommendationResourceSummaries"); strings.Join(got, ",") != "res-ok,res-warn,res-err" {
		t.Fatalf("resources %v", got)
	}
	// A page that holds everything carries no token.
	if r := h.ta("GET", "/v1/recommendations?maxResults=3", nil); r.body["nextToken"] != nil {
		t.Fatalf("token on the last page: %s", r.raw)
	}
	first := h.ta("GET", "/v1/recommendations?maxResults=1", nil)
	token := str(first.body["nextToken"])
	// A token is bound to its operation, its filters and the loaded file.
	expect(t, h.ta("GET", taQuery("/v1/checks", map[string]string{"nextToken": token}), nil), 400, "ValidationException")
	expect(t, h.ta("GET", taQuery("/v1/recommendations", map[string]string{"nextToken": token, "type": "standard"}), nil), 400, "ValidationException")
	expect(t, h.ta("GET", taQuery("/v1/recommendations", map[string]string{"nextToken": "not-a-token"}), nil), 400, "ValidationException")
	expect(t, h.ta("GET", taQuery("/v1/recommendations", map[string]string{"nextToken": token, "maxResults": "2"}), nil), 200, "")
	taRestart(t, h, strings.Replace(taDataJSON(), `"name": "Cost"`, `"name": "Cost two"`, 1))
	expect(t, h.ta("GET", taQuery("/v1/recommendations", map[string]string{"nextToken": token}), nil), 400, "ValidationException")
}

func TestTrustedAdvisorLifecycleFollowsTheDocumentedConsoleActions(t *testing.T) {
	stages := []string{"pending_response", "in_progress", "dismissed", "resolved"}
	allowed := map[string]bool{
		"pending_response>in_progress": true, "pending_response>dismissed": true, "pending_response>resolved": true,
		"in_progress>dismissed": true, "in_progress>resolved": true, "dismissed>in_progress": true,
	}
	for _, from := range stages {
		for _, to := range stages {
			t.Run(from+">"+to, func(t *testing.T) {
				h := taHarness(t)
				if from != "pending_response" {
					inject(t, h.db, fmt.Sprintf("INSERT INTO aws_ta_lifecycle VALUES('rec-pri','%s',NULL,%s,1,NULL)", from, map[bool]string{true: "'low_priority'", false: "NULL"}[from == "dismissed"]))
				}
				before := taRows(t, h.db)
				r := taLifecycle(h, taPriARN, map[string]any{"lifecycleStage": to, "updateReasonCode": "low_priority", "updateReason": "Synthetic reason text"})
				if !allowed[from+">"+to] {
					expect(t, r, 409, "ConflictException")
					if taRows(t, h.db) != before {
						t.Fatal("a refused change was stored")
					}
					return
				}
				expect(t, r, 200, "")
				if r.raw != "" {
					t.Fatalf("the API reference documents an empty body: %q", r.raw)
				}
				got := taGetRec(t, h, taPriARN)
				if got["lifecycleStage"] != to || got["updateReason"] != "Synthetic reason text" || got["updateReasonCode"] != "low_priority" || got["lastUpdatedAt"] != "2026-11-06T12:00:00.123Z" {
					t.Fatalf("after %s: %v", to, got)
				}
				if (got["resolvedAt"] == "2026-11-06T12:00:00.123Z") != (to == "resolved") {
					t.Fatalf("resolvedAt after %s: %v", to, got["resolvedAt"])
				}
			})
		}
	}
}

func TestTrustedAdvisorLifecycleRefusalsChangeNothing(t *testing.T) {
	h := taHarness(t)
	for name, tc := range map[string]struct {
		arn    string
		input  map[string]any
		status int
		code   string
	}{
		"standard recommendation": {taStdARN, map[string]any{"lifecycleStage": "in_progress"}, 400, "ValidationException"},
		"unknown recommendation":  {"arn:aws:trustedadvisor::000000000000:recommendation/none", map[string]any{"lifecycleStage": "in_progress"}, 404, "ResourceNotFoundException"},
		"other account":           {"arn:aws:trustedadvisor::111111111111:recommendation/rec-pri", map[string]any{"lifecycleStage": "in_progress"}, 404, "ResourceNotFoundException"},
		"dismiss without code":    {taPriARN, map[string]any{"lifecycleStage": "dismissed", "updateReason": "Synthetic reason"}, 400, "ValidationException"},
		"other without reason":    {taPriARN, map[string]any{"lifecycleStage": "resolved", "updateReasonCode": "other"}, 400, "ValidationException"},
		"reason too short":        {taPriARN, map[string]any{"lifecycleStage": "in_progress", "updateReason": "short"}, 400, "ValidationException"},
		"unknown stage":           {taPriARN, map[string]any{"lifecycleStage": "closed"}, 400, "ValidationException"},
		"unknown reason code":     {taPriARN, map[string]any{"lifecycleStage": "in_progress", "updateReasonCode": "bored"}, 400, "ValidationException"},
		"missing stage":           {taPriARN, map[string]any{}, 400, "ValidationException"},
		"same stage":              {taPriARN, map[string]any{"lifecycleStage": "pending_response"}, 409, "ConflictException"},
	} {
		before := taRows(t, h.db)
		expect(t, taLifecycle(h, tc.arn, tc.input), tc.status, tc.code)
		if taRows(t, h.db) != before {
			t.Fatalf("%s changed state", name)
		}
	}
	// Reopening a dismissed recommendation needs a reason.
	expect(t, taLifecycle(h, taPriARN, map[string]any{"lifecycleStage": "dismissed", "updateReasonCode": "not_applicable"}), 200, "")
	before := taRows(t, h.db)
	expect(t, taLifecycle(h, taPriARN, map[string]any{"lifecycleStage": "in_progress"}), 400, "ValidationException")
	if taRows(t, h.db) != before {
		t.Fatal("a refused reopen changed state")
	}
	expect(t, taLifecycle(h, taPriARN, map[string]any{"lifecycleStage": "in_progress", "updateReason": "Reopened for review"}), 200, "")
	got := taGetRec(t, h, taPriARN)
	if got["lifecycleStage"] != "in_progress" || got["updateReason"] != "Reopened for review" || got["updateReasonCode"] != nil {
		t.Fatalf("reopened %v", got)
	}
	// Resolved is final.
	expect(t, taLifecycle(h, taPriARN, map[string]any{"lifecycleStage": "resolved"}), 200, "")
	expect(t, taLifecycle(h, taPriARN, map[string]any{"lifecycleStage": "in_progress", "updateReason": "Reopened for review"}), 409, "ConflictException")
}

func TestTrustedAdvisorExclusionsChangeTheDerivedStatus(t *testing.T) {
	h := taHarness(t)
	r := taExclude(h, taEntry(taResPfx+"rec-std/res-err", true),
		taEntry(taResPfx+"rec-std/missing", true), taEntry("arn:aws:trustedadvisor::111111111111:recommendation-resource/rec-std/res-ok", true),
		taEntry(taResPfx+"rec-pri/res-pri", true), taEntry(taResPfx+"rec-none/res-ok", false))
	expect(t, r, 200, "")
	errs := r.body["batchUpdateRecommendationResourceExclusionErrors"].([]any)
	var got []string
	for _, e := range errs {
		m := e.(map[string]any)
		got = append(got, strings.TrimPrefix(str(m["arn"]), "arn:aws:trustedadvisor::")+"="+str(m["errorCode"]))
		if m["errorCode"] == "404" && m["errorMessage"] != taNotFound {
			t.Fatalf("message %v", m)
		}
	}
	if strings.Join(got, " ") != "000000000000:recommendation-resource/rec-std/missing=404 111111111111:recommendation-resource/rec-std/res-ok=404 000000000000:recommendation-resource/rec-pri/res-pri=400 000000000000:recommendation-resource/rec-none/res-ok=404" {
		t.Fatalf("errors %v", got)
	}
	std := taGetRec(t, h, taStdARN)
	agg := std["resourcesAggregates"].(map[string]any)
	if std["status"] != "warning" || fmt.Sprintf("%v %v %v", agg["okCount"], agg["warningCount"], agg["errorCount"]) != "1 1 0" || std["lastUpdatedAt"] != "2026-11-06T12:00:00.123Z" {
		t.Fatalf("after exclusion %v", std)
	}
	path := "/v1/recommendations/" + url.PathEscape(taStdARN) + "/resources"
	resources := h.ta("GET", path+"?exclusionStatus=excluded", nil)
	if ids := taIDs(t, resources, "recommendationResourceSummaries"); strings.Join(ids, ",") != "res-err" {
		t.Fatalf("excluded %v", ids)
	}
	if at := resources.body["recommendationResourceSummaries"].([]any)[0].(map[string]any)["lastUpdatedAt"]; at != "2026-11-06T12:00:00.123Z" {
		t.Fatalf("resource lastUpdatedAt %v", at)
	}
	if ids := taIDs(t, h.ta("GET", "/v1/recommendations?status=error", nil), "recommendationSummaries"); len(ids) != 0 {
		t.Fatalf("status filter uses the derived status: %v", ids)
	}
	// Excluding the warning leaves only an ok resource.
	expect(t, taExclude(h, taEntry(taResPfx+"rec-std/res-warn", true)), 200, "")
	if got := taGetRec(t, h, taStdARN)["status"]; got != "ok" {
		t.Fatalf("status %v", got)
	}
	// Including it again restores the warning, and a restart keeps the state.
	expect(t, taExclude(h, taEntry(taResPfx+"rec-std/res-warn", false)), 200, "")
	taRestart(t, h, taDataJSON())
	if got := taGetRec(t, h, taStdARN)["status"]; got != "warning" {
		t.Fatalf("status after restart %v", got)
	}
	if ids := taIDs(t, h.ta("GET", path+"?exclusionStatus=included", nil), "recommendationResourceSummaries"); strings.Join(ids, ",") != "res-ok,res-warn" {
		t.Fatalf("included %v", ids)
	}
}

func TestTrustedAdvisorExclusionRequestLimits(t *testing.T) {
	h := taHarness(t)
	var entries []any
	for i := range 26 {
		entries = append(entries, taEntry(fmt.Sprintf("%srec-std/r%d", taResPfx, i), true))
	}
	before := taRows(t, h.db)
	expect(t, taExclude(h, entries...), 400, "ValidationException")
	// 25 entries are the limit; the same ARN twice is refused, with the same or another value.
	expect(t, taExclude(h, entries[:25]...), 200, "")
	for _, extra := range []any{entries[0], taEntry(taResPfx+"rec-std/r0", false)} {
		expect(t, taExclude(h, entries[0], extra), 400, "ValidationException")
	}
	many := []any{}
	for range 26 {
		many = append(many, taEntry(taResPfx+"rec-std/res-ok", true))
	}
	expect(t, taExclude(h, many...), 400, "ValidationException")
	expect(t, taExclude(h, taEntry("arn:aws:trustedadvisor::000000000000:recommendation/rec-std", true)), 400, "ValidationException")
	expect(t, h.ta("PUT", "/v1/batch-update-recommendation-resource-exclusion", map[string]any{"recommendationResourceExclusions": []any{}}), 400, "ValidationException")
	if taRows(t, h.db) != before {
		t.Fatal("refused or unmatched exclusions changed state")
	}
}

func TestTrustedAdvisorStateIsSharedByEndpointRegionsAndRefusedElsewhere(t *testing.T) {
	h := taHarness(t)
	cfg := h.engine.cfg
	cfg.Regions = []string{"us-east-1", "us-west-2", "ap-northeast-1", "eu-west-1"}
	engine, err := New(h.db, cfg, []*Service{trustedAdvisor})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	expect(t, taLifecycle(h, taPriARN, map[string]any{"lifecycleStage": "in_progress"}), 200, "")
	for _, region := range []string{"us-west-2", "eu-west-1"} {
		r := h.taIn(region, "GET", "/v1/recommendations/"+url.PathEscape(taPriARN), nil)
		expect(t, r, 200, "")
		if got := r.body["recommendation"].(map[string]any)["lifecycleStage"]; got != "in_progress" {
			t.Fatalf("%s sees %v", region, got)
		}
	}
	before := taRows(t, h.db)
	expect(t, h.taIn("ap-northeast-1", "GET", "/v1/checks", nil), 400, "ValidationException")
	r := h.taIn("ap-northeast-1", "PUT", "/v1/recommendations/"+url.PathEscape(taPriARN)+"/lifecycle", map[string]any{"lifecycleStage": "resolved"})
	expect(t, r, 400, "ValidationException")
	if taRows(t, h.db) != before {
		t.Fatal("a refused Region changed state")
	}
}

func TestTrustedAdvisorAuthorizesEachOperationOnStarBeforeAnyLookup(t *testing.T) {
	ops := []struct {
		action string
		call   func(h *harness) reply
	}{
		{"ListChecks", func(h *harness) reply { return h.ta("GET", "/v1/checks", nil) }},
		{"ListRecommendations", func(h *harness) reply { return h.ta("GET", "/v1/recommendations", nil) }},
		{"GetRecommendation", func(h *harness) reply {
			return h.ta("GET", "/v1/recommendations/"+url.PathEscape("arn:aws:trustedadvisor::000000000000:recommendation/none"), nil)
		}},
		{"ListRecommendationResources", func(h *harness) reply {
			return h.ta("GET", "/v1/recommendations/"+url.PathEscape("arn:aws:trustedadvisor::000000000000:recommendation/none")+"/resources", nil)
		}},
		{"UpdateRecommendationLifecycle", func(h *harness) reply {
			return taLifecycle(h, taPriARN, map[string]any{"lifecycleStage": "in_progress"})
		}},
		{"BatchUpdateRecommendationResourceExclusion", func(h *harness) reply {
			return taExclude(h, taEntry(taResPfx+"rec-std/res-ok", true))
		}},
	}
	for _, op := range ops {
		t.Run(op.action, func(t *testing.T) {
			h := taHarness(t)
			action := "trustedadvisor:" + op.action
			h.policy.calls = nil
			r := op.call(h)
			if r.status == 403 || r.status == 500 {
				t.Fatalf("allowed: %d %s", r.status, r.raw)
			}
			if len(h.policy.calls) != 1 || h.policy.calls[0] != "simulator-admin "+action+" *" {
				t.Fatalf("checked %v", h.policy.calls)
			}
			before := taRows(t, h.db)
			h.policy.deny[action] = true
			expect(t, op.call(h), 403, "AccessDeniedException")
			delete(h.policy.deny, action)
			cfg := h.engine.cfg
			cfg.Authorize = func(_ context.Context, _, checked, _ string) (string, error) {
				if checked == action {
					return "implicitDeny", nil
				}
				return "allowed", nil
			}
			engine, err := New(h.db, cfg, []*Service{trustedAdvisor})
			if err != nil {
				t.Fatal(err)
			}
			h.engine = engine
			expect(t, op.call(h), 403, "AccessDeniedException")
			if taRows(t, h.db) != before {
				t.Fatal("a denied call changed state")
			}
		})
	}
}

// A caller denied ListChecks learns nothing about the operator file, not even its language.
func TestTrustedAdvisorListChecksAuthorizesBeforeTheLanguageCheck(t *testing.T) {
	h := taHarness(t)
	h.policy.deny["trustedadvisor:ListChecks"] = true
	for _, language := range []string{"ja", "en", "xx"} {
		r := h.ta("GET", "/v1/checks?language="+language, nil)
		if language == "xx" {
			// An enum value outside the model is refused before any handler runs.
			expect(t, r, 400, "ValidationException")
			continue
		}
		expect(t, r, 403, "AccessDeniedException")
	}
	delete(h.policy.deny, "trustedadvisor:ListChecks")
	expect(t, h.ta("GET", "/v1/checks?language=ja", nil), 400, "ValidationException")
}

// A restart without the data file shows nothing stored and erases nothing,
// even when a write answers 200 with only per-entry errors.
func TestTrustedAdvisorWritesWithoutDataKeepStoredState(t *testing.T) {
	h := taHarness(t)
	expect(t, taLifecycle(h, taPriARN, map[string]any{"lifecycleStage": "in_progress"}), 200, "")
	expect(t, taExclude(h, taEntry(taResPfx+"rec-std/res-err", true)), 200, "")
	before := taRows(t, h.db)
	taRestart(t, h, "")
	r := taExclude(h, taEntry(taResPfx+"rec-std/res-err", false))
	expect(t, r, 200, "")
	if errs := r.body["batchUpdateRecommendationResourceExclusionErrors"].([]any); len(errs) != 1 {
		t.Fatalf("errors %s", r.raw)
	}
	if after := taRows(t, h.db); after != before {
		t.Fatalf("a write without data erased stored state:\nbefore %s\nafter %s", before, after)
	}
	taRestart(t, h, taDataJSON())
	if got := taGetRec(t, h, taPriARN)["lifecycleStage"]; got != "in_progress" {
		t.Fatalf("stage after the data returned: %v", got)
	}
	if got := taGetRec(t, h, taStdARN)["status"]; got != "warning" {
		t.Fatalf("exclusion after the data returned: %v", got)
	}
}

// A batch in which every entry is refused stores nothing, so it is not the
// write that removes stale state, even when the loaded file lists nothing.
func TestTrustedAdvisorBatchThatStoresNoEntryRemovesNothing(t *testing.T) {
	h := taHarness(t)
	expect(t, taLifecycle(h, taPriARN, map[string]any{"lifecycleStage": "in_progress"}), 200, "")
	expect(t, taExclude(h, taEntry(taResPfx+"rec-std/res-err", true)), 200, "")
	before := taRows(t, h.db)
	refused := func(r reply, codes ...string) {
		t.Helper()
		expect(t, r, 200, "")
		var got []string
		for _, e := range r.body["batchUpdateRecommendationResourceExclusionErrors"].([]any) {
			got = append(got, e.(map[string]any)["errorCode"].(string))
		}
		if strings.Join(got, " ") != strings.Join(codes, " ") {
			t.Fatalf("entry errors %v, want %v: %s", got, codes, r.raw)
		}
	}
	taRestart(t, h, `{}`)
	refused(taExclude(h, taEntry(taResPfx+"rec-std/res-err", false)), "404")
	if after := taRows(t, h.db); after != before {
		t.Fatalf("a batch that stored nothing removed stored state:\nbefore %s\nafter %s", before, after)
	}
	taRestart(t, h, taDataJSON())
	inject(t, h.db, "INSERT INTO aws_ta_lifecycle VALUES('gone','resolved',NULL,NULL,1,1)", "INSERT INTO aws_ta_exclusions VALUES('gone','gone',1,1)")
	stale := taRows(t, h.db)
	refused(taExclude(h, taEntry(taResPfx+"rec-pri/res-pri", true), taEntry(taResPfx+"rec-std/missing", true)), "400", "404")
	if after := taRows(t, h.db); after != stale {
		t.Fatalf("a batch of refused entries removed stale state:\nbefore %s\nafter %s", stale, after)
	}
	// One stored entry beside a refused one makes the batch a write.
	refused(taExclude(h, taEntry(taResPfx+"rec-std/missing", true), taEntry(taResPfx+"rec-std/res-ok", true)), "404")
	if after := taRows(t, h.db); strings.Contains(after, "gone") || !strings.Contains(after, "rec-std:res-ok:1") || !strings.Contains(after, "rec-pri:in_progress") || !strings.Contains(after, "rec-std:res-err:1") {
		t.Fatalf("after a batch that stored an entry: %s", after)
	}
}

func TestTrustedAdvisorOrganizationOperationsAreNotImplemented(t *testing.T) {
	h := taHarness(t)
	org := url.PathEscape("arn:aws:trustedadvisor:::organization-recommendation/abc")
	for _, path := range []string{"/v1/organization-recommendations", "/v1/organization-recommendations/" + org,
		"/v1/organization-recommendations/" + org + "/accounts", "/v1/organization-recommendations/" + org + "/resources"} {
		expect(t, h.ta("GET", path, nil), 501, "UnknownOperationException")
	}
	expect(t, h.ta("PUT", "/v1/organization-recommendations/"+org+"/lifecycle", map[string]any{"lifecycleStage": "resolved"}), 501, "UnknownOperationException")
}

func TestTrustedAdvisorStateSurvivesRestartAndStaleRowsArePruned(t *testing.T) {
	h := taHarness(t)
	var n int
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_ta_lifecycle)+(SELECT count(*) FROM aws_ta_exclusions)+(SELECT count(*) FROM aws_catalog_resources)").Scan(&n); err != nil || n != 0 {
		t.Fatalf("start-up wrote %d rows: %v", n, err)
	}
	expect(t, taLifecycle(h, taPriARN, map[string]any{"lifecycleStage": "resolved", "updateReasonCode": "valid_business_case"}), 200, "")
	expect(t, taExclude(h, taEntry(taResPfx+"rec-std/res-err", true)), 200, "")
	h.now = h.now.Add(time.Hour)
	taRestart(t, h, taDataJSON())
	pri := taGetRec(t, h, taPriARN)
	if pri["lifecycleStage"] != "resolved" || pri["resolvedAt"] != "2026-11-06T12:00:00.123Z" || pri["updateReasonCode"] != "valid_business_case" {
		t.Fatalf("after restart %v", pri)
	}
	// A file without rec-pri and without res-err hides their state; the next
	// write removes it.
	reduced := strings.Replace(taDataJSON(), `"id": "rec-pri"`, `"id": "rec-new"`, 1)
	reduced = strings.Replace(reduced, `"id": "res-err"`, `"id": "res-new"`, 1)
	taRestart(t, h, reduced)
	if got := taGetRec(t, h, taStdARN)["status"]; got != "error" {
		t.Fatalf("a stale exclusion still applies: %v", got)
	}
	if got := taGetRec(t, h, "arn:aws:trustedadvisor::000000000000:recommendation/rec-new")["lifecycleStage"]; got != "pending_response" {
		t.Fatalf("a stale stage still applies: %v", got)
	}
	if rows := taRows(t, h.db); !strings.Contains(rows, "rec-pri") || !strings.Contains(rows, "res-err") {
		t.Fatalf("reads must not write: %s", rows)
	}
	expect(t, taExclude(h, taEntry(taResPfx+"rec-std/res-ok", true)), 200, "")
	if rows := taRows(t, h.db); strings.Contains(rows, "rec-pri") || strings.Contains(rows, "res-err") || !strings.Contains(rows, "rec-std:res-ok:1") {
		t.Fatalf("after pruning: %s", rows)
	}
	// Rows of a recommendation whose type changed in the file are ignored.
	inject(t, h.db, "INSERT INTO aws_ta_lifecycle VALUES('rec-std','dismissed',NULL,'other',1,NULL)",
		"INSERT INTO aws_ta_exclusions VALUES('rec-new','res-pri',1,1)")
	if got := taGetRec(t, h, taStdARN)["lifecycleStage"]; got != nil {
		t.Fatalf("a standard recommendation shows a stage: %v", got)
	}
	if got := taGetRec(t, h, "arn:aws:trustedadvisor::000000000000:recommendation/rec-new")["status"]; got != "warning" {
		t.Fatalf("a priority recommendation took an exclusion: %v", got)
	}
}

// A damaged stored row answers HTTP 500 and is left as it was.
func TestTrustedAdvisorDamagedRowsAreReportedNotGuessed(t *testing.T) {
	for name, statement := range map[string]string{
		"lifecycle without recommendation": "INSERT INTO aws_ta_lifecycle VALUES(NULL,'in_progress',NULL,NULL,1,NULL)",
		"lifecycle time not a number":      "INSERT INTO aws_ta_lifecycle VALUES('rec-pri','in_progress',NULL,NULL,'soon',NULL)",
		"exclusion time not a number":      "INSERT INTO aws_ta_exclusions VALUES('rec-std','res-ok',1,'soon')",
	} {
		t.Run(name, func(t *testing.T) {
			h := taHarness(t)
			inject(t, h.db, statement)
			before := taRows(t, h.db)
			expect(t, h.ta("GET", "/v1/recommendations", nil), 500, "")
			expect(t, h.ta("GET", "/v1/recommendations/"+url.PathEscape(taStdARN), nil), 500, "")
			expect(t, taExclude(h, taEntry(taResPfx+"rec-std/res-err", true)), 200, "")
			for _, line := range strings.Split(before, "\n") {
				if !strings.Contains(taRows(t, h.db), line) {
					t.Fatalf("the damaged row %q was rewritten", line)
				}
			}
		})
	}
}

func TestTrustedAdvisorConcurrentWritesNeverFail(t *testing.T) {
	h := taHarness(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var bad []string
	for i := range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var r reply
			switch i % 3 {
			case 0:
				r = taLifecycle(h, taPriARN, map[string]any{"lifecycleStage": "in_progress"})
			case 1:
				r = taLifecycle(h, taPriARN, map[string]any{"lifecycleStage": "dismissed", "updateReasonCode": "low_priority"})
			default:
				r = taExclude(h, taEntry(taResPfx+"rec-std/res-ok", i%2 == 0), taEntry(taResPfx+"rec-std/res-warn", true))
			}
			if r.status != 200 && r.status != 409 && r.status != 400 {
				mu.Lock()
				bad = append(bad, fmt.Sprint(r.status, r.raw))
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(bad) > 0 {
		t.Fatalf("unexpected answers: %v", bad)
	}
}

func TestTrustedAdvisorStorageFaultsLeaveNoPartialWrite(t *testing.T) {
	setupFor := func(lifecycle bool) func(t *testing.T, db *sql.DB) func(context.Context) error {
		return func(t *testing.T, db *sql.DB) func(context.Context) error {
			data, err := ParseTrustedAdvisorData([]byte(taDataJSON()))
			if err != nil {
				t.Fatal(err)
			}
			e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", TrustedAdvisor: data,
				Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil },
				Now:       func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 123e6, time.UTC) }}, []*Service{trustedAdvisor})
			if err != nil {
				t.Fatal(err)
			}
			b := e.bindings[0]
			call := func(name string, input map[string]any) (map[string]any, error) {
				return (&request{e: e, b: b, op: b.ops[name], official: b.model.Operations[name], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: "aws-global", input: input}).execute()
			}
			// A stale row makes the pruning part of every write.
			if _, err := db.Exec("INSERT INTO aws_ta_exclusions VALUES('gone','gone',1,1)"); err != nil {
				t.Fatal(err)
			}
			if _, err := call("UpdateRecommendationLifecycle", map[string]any{"recommendationIdentifier": taPriARN, "lifecycleStage": "in_progress"}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO aws_ta_lifecycle VALUES('gone','resolved',NULL,NULL,1,1)"); err != nil {
				t.Fatal(err)
			}
			return func(context.Context) error {
				if lifecycle {
					_, err := call("UpdateRecommendationLifecycle", map[string]any{"recommendationIdentifier": taPriARN, "lifecycleStage": "resolved"})
					return err
				}
				_, err := call("BatchUpdateRecommendationResourceExclusion", map[string]any{"recommendationResourceExclusions": []any{
					map[string]any{"arn": taResPfx + "rec-std/res-ok", "isExcluded": true}, map[string]any{"arn": taResPfx + "rec-std/res-err", "isExcluded": true}}})
				return err
			}
		}
	}
	t.Run("exclusions", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setupFor(false)) })
	t.Run("lifecycle", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setupFor(true)) })
	t.Run("retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setupFor(false)) })
}
