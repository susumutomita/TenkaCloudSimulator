package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// dgFileJSON is operator-supplied synthetic data written the way the
// documented file is. Times are relative to the harness clock 2026-11-06T12:00Z.
func dgFileJSON() string {
	return `{"Insights":[
	{"Region":"us-east-1","Type":"REACTIVE","Id":"r1-orders","Name":"Lambda errors in orders","Severity":"HIGH",
	 "Description":"Errors rose in the orders function.","SsmOpsItemId":"oi-1",
	 "InsightTimeRange":{"StartTime":"2026-11-01T00:00:00.250Z","EndTime":"2026-11-10T00:00:00Z"},
	 "ResourceCollection":{"CloudFormation":{"StackNames":["orders"]}},
	 "ServiceCollection":{"ServiceNames":["LAMBDA"]},
	 "AssociatedResourceArns":["arn:aws:lambda:us-east-1:000000000000:function:orders"],
	 "Recommendations":[{"Name":"Raise concurrency","Description":"Increase reserved concurrency.","Link":"https://docs.aws.amazon.com/lambda/","Reason":"Throttles rose.","Category":"CONFIGURATION"},
	   {"Name":"Roll back","Description":"Roll back the deployment.","RelatedEvents":[{"Name":"UpdateFunctionCode","Resources":[{"Name":"orders","Type":"AWS::Lambda::Function"}]}]}],
	 "Events":[{"Id":"e1","Time":"2026-11-01T01:00:00Z","EventSource":"lambda.amazonaws.com","Name":"UpdateFunctionCode","DataSource":"AWS_CLOUD_TRAIL","EventClass":"DEPLOYMENT",
	            "ResourceCollection":{"CloudFormation":{"StackNames":["orders"]}},"Resources":[{"Type":"AWS::Lambda::Function","Name":"orders","Arn":"arn:aws:lambda:us-east-1:000000000000:function:orders"}]},
	           {"Id":"e2","Time":"2026-11-08T00:00:00Z","EventSource":"lambda.amazonaws.com","Name":"UpdateFunctionConfiguration","DataSource":"AWS_CLOUD_TRAIL","EventClass":"CONFIG_CHANGE"}]},
	{"Region":"us-east-1","Type":"REACTIVE","Id":"r2-checkout","Name":"Latency in checkout","Severity":"LOW",
	 "InsightTimeRange":{"StartTime":1759276800,"EndTime":1759363200},
	 "ResourceCollection":{"Tags":[{"AppBoundaryKey":"devops-guru-app","TagValues":["checkout"]}]},
	 "Events":[{"Id":"e3","Time":1759280400,"EventSource":"codedeploy.amazonaws.com","Name":"Deployment","DataSource":"AWS_CODE_DEPLOY","EventClass":"DEPLOYMENT"}]},
	{"Region":"us-east-1","Type":"PROACTIVE","Id":"p1-table","Name":"Table capacity","Severity":"MEDIUM",
	 "InsightTimeRange":{"StartTime":"2026-11-05T00:00:00Z"},
	 "PredictionTimeRange":{"StartTime":"2026-11-20T00:00:00Z","EndTime":"2026-11-21T00:00:00Z"},
	 "ServiceCollection":{"ServiceNames":["DYNAMO_DB"]}},
	{"Region":"ap-northeast-1","Type":"REACTIVE","Id":"r3-tokyo","Name":"Tokyo errors","Severity":"HIGH",
	 "InsightTimeRange":{"StartTime":"2026-11-02T00:00:00Z"}},
	{"Region":"us-east-1","Type":"REACTIVE","Id":"r4-later","Name":"Later insight","Severity":"MEDIUM",
	 "InsightTimeRange":{"StartTime":"2026-12-01T00:00:00Z"}}
	]}`
}

func dgHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, devopsGuru)
	dgRestart(t, h, dgFileJSON())
	return h
}

// dgRestart builds a new engine over the same database, as a process restart does.
func dgRestart(t *testing.T, h *harness, file string) {
	t.Helper()
	cfg := h.engine.cfg
	cfg.DevOpsGuru = nil
	if file != "" {
		parsed, err := ParseDevOpsGuruInsights([]byte(file))
		if err != nil {
			t.Fatal(err)
		}
		cfg.DevOpsGuru = parsed
	}
	engine, err := New(h.db, cfg, []*Service{devopsGuru})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
}

func (h *harness) dgIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "devops-guru", region)
	return h.do(req)
}

func (h *harness) dg(method, path string, input any) reply {
	h.t.Helper()
	return h.dgIn("us-east-1", method, path, input)
}

func dgIDs(r reply, member string) []string {
	var out []string
	list, _ := r.body[member].([]any)
	for _, item := range list {
		m, _ := item.(map[string]any)
		out = append(out, str(m["Id"]))
	}
	return out
}

func dgAny(kind string) map[string]any {
	return map[string]any{"StatusFilter": map[string]any{"Any": map[string]any{"Type": kind, "StartTimeRange": map[string]any{"FromTime": 0}}}}
}

func dgCount(t *testing.T, h *harness, table string) (n int) {
	t.Helper()
	if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func dgSame(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestDevOpsGuruInsightStatusFollowsTheEngineClock(t *testing.T) {
	h := dgHarness(t)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123e6, time.UTC)
	ongoing := map[string]any{"StatusFilter": map[string]any{"Ongoing": map[string]any{"Type": "REACTIVE"}}}
	r := h.dg("POST", "/insights", ongoing)
	expect(t, r, 200, "")
	dgSame(t, dgIDs(r, "ReactiveInsights"), "r1-orders")
	if _, ok := r.body["ProactiveInsights"]; ok {
		t.Fatalf("a REACTIVE listing carries proactive insights: %s", r.raw)
	}
	first := r.body["ReactiveInsights"].([]any)[0].(map[string]any)
	timeRange := first["InsightTimeRange"].(map[string]any)
	if first["Status"] != "ONGOING" || timeRange["EndTime"] != nil {
		t.Fatalf("an ongoing insight reveals its end: %s", r.raw)
	}
	if n, ok := timeRange["StartTime"].(json.Number); !ok || n.String() != "1793491200.25" {
		t.Fatalf("StartTime is not epoch seconds with milliseconds: %s", r.raw)
	}
	r = h.dg("POST", "/insights", dgAny("REACTIVE"))
	dgSame(t, dgIDs(r, "ReactiveInsights"), "r1-orders", "r2-checkout")
	closed := map[string]any{"StatusFilter": map[string]any{"Closed": map[string]any{"Type": "REACTIVE", "EndTimeRange": map[string]any{"FromTime": "2025-10-01T00:00:00Z"}}}}
	dgSame(t, dgIDs(h.dg("POST", "/insights", closed), "ReactiveInsights"), "r2-checkout")

	// The end passes: the insight closes on read, with no stored change.
	h.now = time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	r = h.dg("POST", "/insights", closed)
	dgSame(t, dgIDs(r, "ReactiveInsights"), "r1-orders", "r2-checkout")
	end := r.body["ReactiveInsights"].([]any)[0].(map[string]any)["InsightTimeRange"].(map[string]any)["EndTime"]
	if n, _ := end.(json.Number); n.String() != "1794268800" {
		t.Fatalf("closed EndTime: %s", r.raw)
	}
	dgSame(t, dgIDs(h.dg("POST", "/insights", ongoing), "ReactiveInsights"))
	narrow := map[string]any{"StatusFilter": map[string]any{"Closed": map[string]any{"Type": "REACTIVE", "EndTimeRange": map[string]any{"FromTime": "2026-11-09T00:00:00Z", "ToTime": "2026-11-10T00:00:00Z"}}}}
	dgSame(t, dgIDs(h.dg("POST", "/insights", narrow), "ReactiveInsights"), "r1-orders")

	// An insight exists only from its start, well past one period too.
	dgSame(t, dgIDs(h.dg("POST", "/insights", dgAny("REACTIVE")), "ReactiveInsights"), "r1-orders", "r2-checkout")
	h.now = time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	dgSame(t, dgIDs(h.dg("POST", "/insights", dgAny("REACTIVE")), "ReactiveInsights"), "r4-later", "r1-orders", "r2-checkout")
	dgSame(t, dgIDs(h.dg("POST", "/insights", ongoing), "ReactiveInsights"), "r4-later")

	p := h.dg("POST", "/insights", dgAny("PROACTIVE"))
	dgSame(t, dgIDs(p, "ProactiveInsights"), "p1-table")
	if p.body["ProactiveInsights"].([]any)[0].(map[string]any)["PredictionTimeRange"] == nil {
		t.Fatalf("proactive summary lacks PredictionTimeRange: %s", p.raw)
	}
}

func TestDevOpsGuruDescribeInsightAnswersTheTypedShape(t *testing.T) {
	h := dgHarness(t)
	r := h.dg("GET", "/insights/r1-orders", nil)
	expect(t, r, 200, "")
	insight, ok := r.body["ReactiveInsight"].(map[string]any)
	if !ok || insight["Description"] != "Errors rose in the orders function." || insight["SsmOpsItemId"] != "oi-1" || insight["Status"] != "ONGOING" {
		t.Fatalf("reactive insight: %s", r.raw)
	}
	if insight["ServiceCollection"] != nil || insight["AssociatedResourceArns"] != nil {
		t.Fatalf("members outside the official ReactiveInsight shape leaked: %s", r.raw)
	}
	r = h.dg("GET", "/insights/p1-table", nil)
	if p, ok := r.body["ProactiveInsight"].(map[string]any); !ok || p["PredictionTimeRange"] == nil {
		t.Fatalf("proactive insight: %s", r.raw)
	}
	for _, id := range []string{"r4-later", "r3-tokyo", "missing"} {
		r = h.dg("GET", "/insights/"+id, nil)
		expect(t, r, 404, "ResourceNotFoundException")
		if r.body["ResourceId"] != id || r.body["ResourceType"] != "Insight" {
			t.Fatalf("modeled not-found members missing: %s", r.raw)
		}
	}
	expect(t, h.dg("GET", "/insights/r1-orders?AccountId=111111111111", nil), 400, "ValidationException")
	expect(t, h.dg("GET", "/insights/r1-orders?AccountId=000000000000", nil), 200, "")
	expect(t, h.dg("GET", "/insights/bad%20id", nil), 400, "ValidationException")
	// Region isolation: the Tokyo insight is served only in its Region.
	expect(t, h.dgIn("ap-northeast-1", "GET", "/insights/r3-tokyo", nil), 200, "")
	expect(t, h.dgIn("ap-northeast-1", "GET", "/insights/r1-orders", nil), 404, "ResourceNotFoundException")
	dgSame(t, dgIDs(h.dgIn("ap-northeast-1", "POST", "/insights", dgAny("REACTIVE")), "ReactiveInsights"), "r3-tokyo")
}

func TestDevOpsGuruListInsightsRefusesAmbiguousFilters(t *testing.T) {
	h := dgHarness(t)
	two := map[string]any{"StatusFilter": map[string]any{"Ongoing": map[string]any{"Type": "REACTIVE"}, "Any": map[string]any{"Type": "REACTIVE", "StartTimeRange": map[string]any{}}}}
	expect(t, h.dg("POST", "/insights", two), 400, "ValidationException")
	expect(t, h.dg("POST", "/insights", map[string]any{"StatusFilter": map[string]any{}}), 400, "ValidationException")
	reversed := map[string]any{"StatusFilter": map[string]any{"Any": map[string]any{"Type": "REACTIVE", "StartTimeRange": map[string]any{"FromTime": 2000, "ToTime": 1000}}}}
	expect(t, h.dg("POST", "/insights", reversed), 400, "ValidationException")
	closed := map[string]any{"StatusFilter": map[string]any{"Closed": map[string]any{"Type": "REACTIVE", "EndTimeRange": map[string]any{"FromTime": 2000, "ToTime": 1000}}}}
	expect(t, h.dg("POST", "/insights", closed), 400, "ValidationException")
	expect(t, h.dg("POST", "/events", map[string]any{"Filters": map[string]any{}, "NextToken": "00000000-0000-0000-0000-000000000000"}), 400, "ValidationException")
	expect(t, h.dg("POST", "/insights/search", map[string]any{"Type": "REACTIVE", "StartTimeRange": map[string]any{"FromTime": 2000, "ToTime": 1000}}), 400, "ValidationException")
	expect(t, h.dg("POST", "/events", map[string]any{"Filters": map[string]any{"EventTimeRange": map[string]any{"FromTime": 2000, "ToTime": 1000}}}), 400, "ValidationException")
	expect(t, h.dg("POST", "/insights", map[string]any{"StatusFilter": map[string]any{"Ongoing": map[string]any{"Type": "REACTIVE"}}, "MaxResults": 101}), 400, "ValidationException")
}

func TestDevOpsGuruSearchInsightsJoinsFiltersWithAnd(t *testing.T) {
	h := dgHarness(t)
	search := func(filters map[string]any) []string {
		t.Helper()
		input := map[string]any{"Type": "REACTIVE", "StartTimeRange": map[string]any{"FromTime": 0}}
		if filters != nil {
			input["Filters"] = filters
		}
		r := h.dg("POST", "/insights/search", input)
		expect(t, r, 200, "")
		return dgIDs(r, "ReactiveInsights")
	}
	dgSame(t, search(nil), "r1-orders", "r2-checkout")
	dgSame(t, search(map[string]any{"Severities": []string{"LOW"}}), "r2-checkout")
	dgSame(t, search(map[string]any{"Severities": []string{"LOW", "HIGH"}}), "r1-orders", "r2-checkout")
	dgSame(t, search(map[string]any{"Severities": []string{}}), "r1-orders", "r2-checkout")
	dgSame(t, search(map[string]any{"Statuses": []string{"CLOSED"}}), "r2-checkout")
	dgSame(t, search(map[string]any{"Statuses": []string{"ONGOING"}, "Severities": []string{"LOW"}}))
	dgSame(t, search(map[string]any{"ResourceCollection": map[string]any{"CloudFormation": map[string]any{"StackNames": []string{"orders"}}}}), "r1-orders")
	dgSame(t, search(map[string]any{"ResourceCollection": map[string]any{"CloudFormation": map[string]any{"StackNames": []string{"other"}}}}))
	dgSame(t, search(map[string]any{"ResourceCollection": map[string]any{"Tags": []any{map[string]any{"AppBoundaryKey": "devops-guru-app", "TagValues": []string{"checkout"}}}}}), "r2-checkout")
	dgSame(t, search(map[string]any{"ResourceCollection": map[string]any{"Tags": []any{map[string]any{"AppBoundaryKey": "devops-guru-app", "TagValues": []string{"cart"}}}}}))
	dgSame(t, search(map[string]any{"ResourceCollection": map[string]any{"Tags": []any{map[string]any{"AppBoundaryKey": "devops-guru-other", "TagValues": []string{"checkout"}}}}}))
	dgSame(t, search(map[string]any{"ServiceCollection": map[string]any{"ServiceNames": []string{"LAMBDA"}}}), "r1-orders")
	dgSame(t, search(map[string]any{"ServiceCollection": map[string]any{"ServiceNames": []string{"RDS"}}}))
	r := h.dg("POST", "/insights/search", map[string]any{"Type": "REACTIVE", "StartTimeRange": map[string]any{"FromTime": "2026-10-15T00:00:00Z"}})
	dgSame(t, dgIDs(r, "ReactiveInsights"), "r1-orders")
	r = h.dg("POST", "/insights/search", map[string]any{"Type": "REACTIVE", "StartTimeRange": map[string]any{"ToTime": "2026-10-15T00:00:00Z"}})
	dgSame(t, dgIDs(r, "ReactiveInsights"), "r2-checkout")
}

var dgUUID = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

func TestDevOpsGuruPageTokensAreBoundToTheirFilters(t *testing.T) {
	h := dgHarness(t)
	input := dgAny("REACTIVE")
	input["MaxResults"] = 1
	first := h.dg("POST", "/insights", input)
	dgSame(t, dgIDs(first, "ReactiveInsights"), "r1-orders")
	token := str(first.body["NextToken"])
	if !dgUUID.MatchString(token) {
		t.Fatalf("NextToken is not the modeled UUID: %q", token)
	}
	input["NextToken"] = token
	second := h.dg("POST", "/insights", input)
	dgSame(t, dgIDs(second, "ReactiveInsights"), "r2-checkout")
	if second.body["NextToken"] != nil {
		t.Fatalf("the last page carries a token: %s", second.raw)
	}
	// The same token under another filter or operation is refused.
	other := map[string]any{"StatusFilter": map[string]any{"Ongoing": map[string]any{"Type": "REACTIVE"}}, "NextToken": token}
	expect(t, h.dg("POST", "/insights", other), 400, "ValidationException")
	expect(t, h.dg("POST", "/insights/search", map[string]any{"Type": "REACTIVE", "StartTimeRange": map[string]any{"FromTime": 0}, "NextToken": token}), 400, "ValidationException")
	expect(t, h.dgIn("ap-northeast-1", "POST", "/insights", input), 400, "ValidationException")
	input["NextToken"] = "00000000-0000-0000-0000-000000000000"
	expect(t, h.dg("POST", "/insights", input), 400, "ValidationException")
	// MaxResults may change between pages.
	input["NextToken"], input["MaxResults"] = token, 5
	dgSame(t, dgIDs(h.dg("POST", "/insights", input), "ReactiveInsights"), "r2-checkout")

	events := h.dg("POST", "/events", map[string]any{"Filters": map[string]any{}, "MaxResults": 1})
	if len(events.body["Events"].([]any)) != 1 || events.body["NextToken"] == nil {
		t.Fatalf("event page: %s", events.raw)
	}
	next := h.dg("POST", "/events", map[string]any{"Filters": map[string]any{}, "MaxResults": 1, "NextToken": events.body["NextToken"]})
	if next.body["Events"].([]any)[0].(map[string]any)["Id"] != "e3" || next.body["NextToken"] != nil {
		t.Fatalf("second event page: %s", next.raw)
	}
}

func TestDevOpsGuruEventsAppearAtTheirTimeAndFilterWithAnd(t *testing.T) {
	h := dgHarness(t)
	ids := func(filters map[string]any) []string {
		t.Helper()
		r := h.dg("POST", "/events", map[string]any{"Filters": filters})
		expect(t, r, 200, "")
		return dgIDs(r, "Events")
	}
	dgSame(t, ids(map[string]any{}), "e1", "e3")
	dgSame(t, ids(map[string]any{"InsightId": "r1-orders"}), "e1")
	dgSame(t, ids(map[string]any{"EventClass": "DEPLOYMENT", "DataSource": "AWS_CODE_DEPLOY"}), "e3")
	dgSame(t, ids(map[string]any{"EventSource": "lambda.amazonaws.com"}), "e1")
	dgSame(t, ids(map[string]any{"EventSource": "lambda.amazonaws.com", "DataSource": "AWS_CODE_DEPLOY"}))
	dgSame(t, ids(map[string]any{"ResourceCollection": map[string]any{"CloudFormation": map[string]any{"StackNames": []string{"orders"}}}}), "e1")
	dgSame(t, ids(map[string]any{"EventTimeRange": map[string]any{"FromTime": "2026-11-01T00:00:00Z", "ToTime": "2026-11-01T01:00:00Z"}}), "e1")
	dgSame(t, ids(map[string]any{"EventTimeRange": map[string]any{"FromTime": "2026-11-01T01:00:00.001Z", "ToTime": "2026-11-02T00:00:00Z"}}))
	h.now = time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	dgSame(t, ids(map[string]any{"InsightId": "r1-orders"}), "e2", "e1")
	r := h.dg("POST", "/events", map[string]any{"Filters": map[string]any{"InsightId": "r1-orders"}})
	first := r.body["Events"].([]any)[1].(map[string]any)
	if n, ok := first["Time"].(json.Number); !ok || n.String() != "1793494800" {
		t.Fatalf("event Time wire type: %s", r.raw)
	}
	if first["Resources"].([]any)[0].(map[string]any)["Arn"] == nil {
		t.Fatalf("event resources: %s", r.raw)
	}
	r = h.dg("POST", "/events", map[string]any{"Filters": map[string]any{"InsightId": "nope"}})
	expect(t, r, 404, "ResourceNotFoundException")
	if r.body["ResourceId"] != "nope" {
		t.Fatalf("not-found members: %s", r.raw)
	}
	expect(t, h.dg("POST", "/events", map[string]any{"Filters": map[string]any{}, "AccountId": "111111111111"}), 400, "ValidationException")
	dgSame(t, dgIDs(h.dgIn("ap-northeast-1", "POST", "/events", map[string]any{"Filters": map[string]any{}}), "Events"))
}

func TestDevOpsGuruRecommendationsBelongToTheirInsight(t *testing.T) {
	h := dgHarness(t)
	r := h.dg("POST", "/recommendations", map[string]any{"InsightId": "r1-orders", "Locale": "EN_US"})
	expect(t, r, 200, "")
	recs := r.body["Recommendations"].([]any)
	if len(recs) != 2 || recs[0].(map[string]any)["Name"] != "Raise concurrency" || recs[1].(map[string]any)["RelatedEvents"] == nil || r.body["NextToken"] != nil {
		t.Fatalf("recommendations: %s", r.raw)
	}
	r = h.dg("POST", "/recommendations", map[string]any{"InsightId": "r2-checkout"})
	if recs, ok := r.body["Recommendations"].([]any); !ok || len(recs) != 0 {
		t.Fatalf("an insight without recommendations answers an empty list: %s", r.raw)
	}
	expect(t, h.dg("POST", "/recommendations", map[string]any{"InsightId": "r1-orders", "Locale": "JA_JP"}), 400, "ValidationException")
	expect(t, h.dg("POST", "/recommendations", map[string]any{"InsightId": "r1-orders", "NextToken": "00000000-0000-0000-0000-000000000000"}), 400, "ValidationException")
	expect(t, h.dg("POST", "/recommendations", map[string]any{"InsightId": "r4-later"}), 404, "ResourceNotFoundException")
	expect(t, h.dg("POST", "/recommendations", map[string]any{"InsightId": "r1-orders", "AccountId": "111111111111"}), 400, "ValidationException")
}

func TestDevOpsGuruDeleteInsightRemovesItsDataAndSurvivesRestart(t *testing.T) {
	h := dgHarness(t)
	expect(t, h.dg("PUT", "/feedback", map[string]any{"InsightFeedback": map[string]any{"Id": "r1-orders", "Feedback": "RECOMMENDATION_USEFUL"}}), 200, "")
	// Another Region cannot delete it.
	expect(t, h.dgIn("ap-northeast-1", "DELETE", "/insights/r1-orders", nil), 404, "ResourceNotFoundException")
	r := h.dg("DELETE", "/insights/r1-orders", nil)
	expect(t, r, 200, "")
	if strings.TrimSpace(r.raw) != "{}" && strings.TrimSpace(r.raw) != "" {
		t.Fatalf("DeleteInsight answers an empty body: %q", r.raw)
	}
	check := func() {
		t.Helper()
		expect(t, h.dg("GET", "/insights/r1-orders", nil), 404, "ResourceNotFoundException")
		expect(t, h.dg("POST", "/recommendations", map[string]any{"InsightId": "r1-orders"}), 404, "ResourceNotFoundException")
		expect(t, h.dg("POST", "/events", map[string]any{"Filters": map[string]any{"InsightId": "r1-orders"}}), 404, "ResourceNotFoundException")
		dgSame(t, dgIDs(h.dg("POST", "/events", map[string]any{"Filters": map[string]any{}}), "Events"), "e3")
		dgSame(t, dgIDs(h.dg("POST", "/insights", dgAny("REACTIVE")), "ReactiveInsights"), "r2-checkout")
		expect(t, h.dg("POST", "/feedback", map[string]any{"InsightId": "r1-orders"}), 404, "ResourceNotFoundException")
		expect(t, h.dg("DELETE", "/insights/r1-orders", nil), 404, "ResourceNotFoundException")
		expect(t, h.dg("PUT", "/feedback", map[string]any{"InsightFeedback": map[string]any{"Id": "r1-orders", "Feedback": "VALID_COLLECTION"}}), 404, "ResourceNotFoundException")
	}
	check()
	if dgCount(t, h, "aws_devopsguru_feedback") != 0 {
		t.Fatal("feedback of a deleted insight remains")
	}
	dgRestart(t, h, dgFileJSON())
	check()
	expect(t, h.dgIn("ap-northeast-1", "GET", "/insights/r3-tokyo", nil), 200, "")
	// An ongoing insight can be deleted as well, and a future one cannot.
	expect(t, h.dg("DELETE", "/insights/p1-table", nil), 200, "")
	expect(t, h.dg("DELETE", "/insights/r4-later", nil), 404, "ResourceNotFoundException")
	if dgCount(t, h, "aws_devopsguru_deleted") != 2 {
		t.Fatal("a refused delete stored a row")
	}
}

func TestDevOpsGuruFeedbackKeepsTheLatestPerInsight(t *testing.T) {
	h := dgHarness(t)
	put := func(id, option string) reply {
		return h.dg("PUT", "/feedback", map[string]any{"InsightFeedback": map[string]any{"Id": id, "Feedback": option}})
	}
	r := h.dg("POST", "/feedback", map[string]any{})
	expect(t, r, 200, "")
	if r.body["InsightFeedback"] != nil {
		t.Fatalf("feedback before any was given: %s", r.raw)
	}
	expect(t, put("r1-orders", "VALID_COLLECTION"), 200, "")
	expect(t, put("r2-checkout", "DATA_NOISY_ANOMALY"), 200, "")
	latest := func(input map[string]any) map[string]any {
		t.Helper()
		r := h.dg("POST", "/feedback", input)
		expect(t, r, 200, "")
		m, _ := r.body["InsightFeedback"].(map[string]any)
		return m
	}
	if f := latest(map[string]any{}); f["Id"] != "r2-checkout" || f["Feedback"] != "DATA_NOISY_ANOMALY" {
		t.Fatalf("most recent feedback: %v", f)
	}
	expect(t, put("r1-orders", "ALERT_TOO_SENSITIVE"), 200, "")
	if f := latest(map[string]any{}); f["Id"] != "r1-orders" || f["Feedback"] != "ALERT_TOO_SENSITIVE" {
		t.Fatalf("replaced feedback is the most recent: %v", f)
	}
	if f := latest(map[string]any{"InsightId": "r2-checkout"}); f["Feedback"] != "DATA_NOISY_ANOMALY" {
		t.Fatalf("feedback by insight: %v", f)
	}
	if f := latest(map[string]any{"InsightId": "p1-table"}); f != nil {
		t.Fatalf("an insight without feedback: %v", f)
	}
	if f := h.dgIn("ap-northeast-1", "POST", "/feedback", map[string]any{}); f.body["InsightFeedback"] != nil {
		t.Fatalf("feedback leaked to another Region: %s", f.raw)
	}
	expect(t, put("r4-later", "VALID_COLLECTION"), 404, "ResourceNotFoundException")
	expect(t, h.dg("PUT", "/feedback", map[string]any{"InsightFeedback": map[string]any{"Id": "r1-orders"}}), 400, "ValidationException")
	expect(t, h.dg("PUT", "/feedback", map[string]any{"InsightFeedback": map[string]any{"Feedback": "VALID_COLLECTION"}}), 400, "ValidationException")
	expect(t, h.dg("PUT", "/feedback", map[string]any{}), 400, "ValidationException")
	expect(t, put("r1-orders", "GREAT"), 400, "ValidationException")
	if dgCount(t, h, "aws_devopsguru_feedback") != 2 {
		t.Fatal("a refused PutFeedback changed the feedback")
	}
	dgRestart(t, h, dgFileJSON())
	if f := latest(map[string]any{}); f["Id"] != "r1-orders" {
		t.Fatalf("feedback after restart: %v", f)
	}
}

func dgStacks(names ...string) map[string]any {
	return map[string]any{"CloudFormation": map[string]any{"StackNames": names}}
}

func dgTags(key string, values ...string) map[string]any {
	if values == nil {
		values = []string{}
	}
	return map[string]any{"Tags": []any{map[string]any{"AppBoundaryKey": key, "TagValues": values}}}
}

func (h *harness) dgUpdate(region, action string, collection map[string]any) reply {
	h.t.Helper()
	return h.dgIn(region, "PUT", "/resource-collections", map[string]any{"Action": action, "ResourceCollection": collection})
}

func TestDevOpsGuruResourceCollectionStacksAndTags(t *testing.T) {
	h := dgHarness(t)
	get := func(region, kind string) map[string]any {
		t.Helper()
		r := h.dgIn(region, "GET", "/resource-collections/"+kind, nil)
		expect(t, r, 200, "")
		return r.body["ResourceCollection"].(map[string]any)
	}
	if fmt.Sprint(get("us-east-1", "AWS_CLOUD_FORMATION")) != "map[CloudFormation:map[StackNames:[]]]" || fmt.Sprint(get("us-east-1", "AWS_TAGS")) != "map[Tags:[]]" {
		t.Fatal("an empty collection is not answered as empty lists")
	}
	expect(t, h.dgUpdate("us-east-1", "ADD", dgStacks("orders", "billing", "orders")), 200, "")
	if fmt.Sprint(get("us-east-1", "AWS_CLOUD_FORMATION")) != "map[CloudFormation:map[StackNames:[orders billing]]]" {
		t.Fatalf("stacks: %v", get("us-east-1", "AWS_CLOUD_FORMATION"))
	}
	refused := []map[string]any{
		dgTags("devops-guru-app", "a"),                               // the other kind
		{"CloudFormation": map[string]any{"StackNames": []string{}}}, // nothing named
		{"CloudFormation": map[string]any{"StackNames": []string{"1bad"}}},
		{"CloudFormation": map[string]any{"StackNames": []string{"orders"}}, "Tags": []any{}},
		{},
	}
	for _, collection := range refused {
		expect(t, h.dgUpdate("us-east-1", "ADD", collection), 400, "ValidationException")
	}
	expect(t, h.dgUpdate("us-east-1", "REMOVE", dgStacks("orders", "missing")), 400, "ValidationException")
	if dgCount(t, h, "aws_devopsguru_stacks") != 2 {
		t.Fatal("a refused REMOVE removed a stack")
	}
	expect(t, h.dgUpdate("us-east-1", "REMOVE", dgStacks("orders", "billing")), 200, "")
	// Region isolation: Tokyo keeps its own collection.
	expect(t, h.dgUpdate("ap-northeast-1", "ADD", dgStacks("tokyo")), 200, "")

	for _, key := range []string{"app", "devops-gurux", "devopsguru-app"} {
		expect(t, h.dgUpdate("us-east-1", "ADD", dgTags(key, "a")), 400, "ValidationException")
	}
	expect(t, h.dgUpdate("us-east-1", "ADD", dgTags("DevOps-Guru-App", "checkout", "")), 200, "")
	expect(t, h.dgUpdate("us-east-1", "ADD", dgTags("devops-guru-app", "x")), 400, "ValidationException")
	expect(t, h.dgUpdate("us-east-1", "ADD", dgStacks("orders")), 400, "ValidationException")
	two := map[string]any{"Tags": []any{map[string]any{"AppBoundaryKey": "DevOps-Guru-App", "TagValues": []string{"a"}}, map[string]any{"AppBoundaryKey": "devops-guru-b", "TagValues": []string{"b"}}}}
	expect(t, h.dgUpdate("us-east-1", "ADD", two), 400, "ValidationException")
	expect(t, h.dgUpdate("us-east-1", "ADD", dgTags("DevOps-Guru-App", "cart")), 200, "")
	tags := get("us-east-1", "AWS_TAGS")["Tags"].([]any)
	if fmt.Sprint(tags) != "[map[AppBoundaryKey:DevOps-Guru-App TagValues:[checkout  cart]]]" {
		t.Fatalf("tags: %v", tags)
	}
	expect(t, h.dgUpdate("us-east-1", "REMOVE", dgTags("DevOps-Guru-App", "nope")), 400, "ValidationException")
	expect(t, h.dgUpdate("us-east-1", "REMOVE", dgTags("devops-guru-app", "cart")), 400, "ValidationException")
	expect(t, h.dgUpdate("us-east-1", "REMOVE", dgTags("DevOps-Guru-App", "cart")), 200, "")
	expect(t, h.dgIn("us-east-1", "GET", "/resource-collections/AWS_SERVICE", nil), 400, "ValidationException")

	dgRestart(t, h, dgFileJSON())
	if fmt.Sprint(get("us-east-1", "AWS_TAGS")) != "map[Tags:[map[AppBoundaryKey:DevOps-Guru-App TagValues:[checkout ]]]]" {
		t.Fatalf("tags after restart: %v", get("us-east-1", "AWS_TAGS"))
	}
	if fmt.Sprint(get("ap-northeast-1", "AWS_CLOUD_FORMATION")) != "map[CloudFormation:map[StackNames:[tokyo]]]" || fmt.Sprint(get("ap-northeast-1", "AWS_TAGS")) != "map[Tags:[]]" {
		t.Fatal("Regions share a collection")
	}
	// REMOVE of the key alone removes it with every value.
	expect(t, h.dgUpdate("us-east-1", "REMOVE", dgTags("DevOps-Guru-App")), 200, "")
	if dgCount(t, h, "aws_devopsguru_tag_values") != 0 || dgCount(t, h, "aws_devopsguru_tag_key") != 0 {
		t.Fatal("removing the key left values")
	}
	expect(t, h.dgUpdate("us-east-1", "ADD", dgTags("devops-guru-k")), 200, "")
	if fmt.Sprint(get("us-east-1", "AWS_TAGS")) != "map[Tags:[map[AppBoundaryKey:devops-guru-k TagValues:[]]]]" {
		t.Fatalf("a key without values: %v", get("us-east-1", "AWS_TAGS"))
	}
}

// A resource collection is CloudFormation stacks or tags: a request that names
// valid stacks and a valid tag filter at once is refused for each action and
// stores neither, rather than applying only the stacks.
func TestDevOpsGuruResourceCollectionRefusesStacksAndTagsTogether(t *testing.T) {
	h := dgHarness(t)
	both := map[string]any{"CloudFormation": map[string]any{"StackNames": []string{"orders"}},
		"Tags": []any{map[string]any{"AppBoundaryKey": "devops-guru-app", "TagValues": []string{"a"}}}}
	for _, action := range []string{"ADD", "REMOVE"} {
		r := h.dgUpdate("us-east-1", action, both)
		expect(t, r, 400, "ValidationException")
		if !strings.Contains(r.raw, "not both") {
			t.Fatalf("%s: %s", action, r.raw)
		}
		for _, table := range []string{"aws_devopsguru_stacks", "aws_devopsguru_tag_key", "aws_devopsguru_tag_values"} {
			if dgCount(t, h, table) != 0 {
				t.Fatalf("%s of stacks and tags stored rows in %s", action, table)
			}
		}
	}
	// Each half alone is accepted.
	expect(t, h.dgUpdate("us-east-1", "ADD", dgStacks("orders")), 200, "")
	expect(t, h.dgUpdate("us-east-1", "REMOVE", dgStacks("orders")), 200, "")
	expect(t, h.dgUpdate("us-east-1", "ADD", dgTags("devops-guru-app", "a")), 200, "")
}

func TestDevOpsGuruResourceCollectionQuotaAndPaging(t *testing.T) {
	h := dgHarness(t)
	for batch := 0; batch < 10; batch++ {
		names := make([]string, 100)
		for i := range names {
			names[i] = fmt.Sprintf("s%04d", batch*100+i)
		}
		expect(t, h.dgUpdate("us-east-1", "ADD", dgStacks(names...)), 200, "")
	}
	// 1,000 is the documented quota; the request that would pass it changes nothing.
	expect(t, h.dgUpdate("us-east-1", "ADD", dgStacks("extra", "s0000")), 400, "ValidationException")
	if dgCount(t, h, "aws_devopsguru_stacks") != 1000 {
		t.Fatal("a refused ADD stored stacks")
	}
	expect(t, h.dgUpdate("us-east-1", "ADD", dgStacks("s0000")), 200, "")
	tooMany := make([]string, 101)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("x%d", i)
	}
	expect(t, h.dgUpdate("us-east-1", "REMOVE", dgStacks(tooMany...)), 400, "ValidationException")
	first := h.dg("GET", "/resource-collections/AWS_CLOUD_FORMATION", nil)
	names := first.body["ResourceCollection"].(map[string]any)["CloudFormation"].(map[string]any)["StackNames"].([]any)
	token := str(first.body["NextToken"])
	if len(names) != 500 || !dgUUID.MatchString(token) {
		t.Fatalf("first page: %d names, token %q", len(names), token)
	}
	second := h.dg("GET", "/resource-collections/AWS_CLOUD_FORMATION?NextToken="+token, nil)
	names = second.body["ResourceCollection"].(map[string]any)["CloudFormation"].(map[string]any)["StackNames"].([]any)
	if len(names) != 500 || names[0] != "s0500" || second.body["NextToken"] != nil {
		t.Fatalf("second page: %s", second.raw[:200])
	}
	expect(t, h.dg("GET", "/resource-collections/AWS_TAGS?NextToken="+token, nil), 400, "ValidationException")
	expect(t, h.dgIn("ap-northeast-1", "GET", "/resource-collections/AWS_CLOUD_FORMATION?NextToken="+token, nil), 400, "ValidationException")
}

func TestDevOpsGuruTagValueBound(t *testing.T) {
	h := dgHarness(t)
	for batch := 0; batch < 10; batch++ {
		values := make([]string, 100)
		for i := range values {
			values[i] = fmt.Sprintf("v%04d", batch*100+i)
		}
		expect(t, h.dgUpdate("us-east-1", "ADD", dgTags("devops-guru-app", values...)), 200, "")
	}
	expect(t, h.dgUpdate("us-east-1", "ADD", dgTags("devops-guru-app", "more")), 400, "ValidationException")
	if dgCount(t, h, "aws_devopsguru_tag_values") != 1000 {
		t.Fatal("a refused ADD stored a tag value")
	}
	r := h.dg("GET", "/resource-collections/AWS_TAGS", nil)
	tags := r.body["ResourceCollection"].(map[string]any)["Tags"].([]any)
	if len(tags[0].(map[string]any)["TagValues"].([]any)) != 500 || r.body["NextToken"] == nil {
		t.Fatalf("tag page: %d", len(tags))
	}
	token := str(r.body["NextToken"])
	r = h.dg("GET", "/resource-collections/AWS_TAGS?NextToken="+token, nil)
	if vals := r.body["ResourceCollection"].(map[string]any)["Tags"].([]any)[0].(map[string]any)["TagValues"].([]any); len(vals) != 500 || vals[0] != "v0500" {
		t.Fatalf("second tag page: %v", vals[0])
	}
	// The same last value under another key is a different collection.
	expect(t, h.dgUpdate("us-east-1", "REMOVE", dgTags("devops-guru-app")), 200, "")
	expect(t, h.dgUpdate("us-east-1", "ADD", dgTags("devops-guru-other", "v0499", "other")), 200, "")
	expect(t, h.dg("GET", "/resource-collections/AWS_TAGS?NextToken="+token, nil), 400, "ValidationException")
	expect(t, h.dg("GET", "/resource-collections/AWS_TAGS", nil), 200, "")
}

func TestDevOpsGuruRefusesNewCustomersAfterTheDocumentedDate(t *testing.T) {
	h := newHarness(t, devopsGuru)
	h.now = time.Date(2026, 10, 29, 0, 0, 0, 0, time.UTC)
	r := h.dgUpdate("us-east-1", "ADD", dgStacks("orders"))
	expect(t, r, 400, "ValidationException")
	if !strings.Contains(r.raw, "October 29, 2026") || dgCount(t, h, "aws_devopsguru_stacks") != 0 {
		t.Fatalf("new customer: %s", r.raw)
	}
	dgSame(t, dgIDs(h.dg("POST", "/insights", dgAny("REACTIVE")), "ReactiveInsights"))
	expect(t, h.dg("GET", "/insights/r1-orders", nil), 404, "ResourceNotFoundException")
	// A customer from before the date keeps using it.
	h.now = time.Date(2026, 10, 28, 23, 59, 59, 999e6, time.UTC)
	expect(t, h.dgUpdate("ap-northeast-1", "ADD", dgStacks("early")), 200, "")
	h.now = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	expect(t, h.dgUpdate("us-east-1", "ADD", dgStacks("orders")), 200, "")
	// A process started with the operator file models an existing customer.
	f := dgHarness(t)
	expect(t, f.dgUpdate("us-east-1", "ADD", dgStacks("orders")), 200, "")
}

func TestDevOpsGuruOperationsEndWithSupport(t *testing.T) {
	h := dgHarness(t)
	h.now = time.Date(2027, 9, 30, 23, 59, 59, 999e6, time.UTC)
	expect(t, h.dg("POST", "/insights", dgAny("REACTIVE")), 200, "")
	h.now = time.Date(2027, 10, 1, 0, 0, 0, 0, time.UTC)
	for _, call := range []struct{ method, path string }{{"POST", "/insights"}, {"PUT", "/resource-collections"}, {"DELETE", "/insights/r1-orders"}} {
		var input any = dgAny("REACTIVE")
		if call.path == "/resource-collections" {
			input = map[string]any{"Action": "ADD", "ResourceCollection": dgStacks("x")}
		}
		if call.method == "DELETE" {
			input = nil
		}
		r := h.dg(call.method, call.path, input)
		expect(t, r, 400, "ValidationException")
		if !strings.Contains(r.raw, "end of support") {
			t.Fatalf("end of support: %s", r.raw)
		}
	}
	if dgCount(t, h, "aws_devopsguru_stacks")+dgCount(t, h, "aws_devopsguru_deleted") != 0 {
		t.Fatal("a refused call changed state")
	}
}

// dgDecisions answers a fixed IAM decision per action.
type dgDecisions struct {
	mu        sync.Mutex
	decisions map[string]string
	calls     []string
}

func (d *dgDecisions) authorize(_ context.Context, _, action, resource string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, action+" "+resource)
	if decision, ok := d.decisions[action]; ok {
		return decision, nil
	}
	return "allowed", nil
}

func TestDevOpsGuruAuthorizesEveryOperationOnStarBeforeAnyChange(t *testing.T) {
	h := dgHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	d := &dgDecisions{decisions: map[string]string{}}
	cfg := h.engine.cfg
	cfg.Authorize = d.authorize
	engine, err := New(h.db, cfg, []*Service{devopsGuru})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	calls := []struct {
		op, method, path string
		input            any
	}{
		{"GetResourceCollection", "GET", "/resource-collections/AWS_CLOUD_FORMATION", nil},
		{"UpdateResourceCollection", "PUT", "/resource-collections", map[string]any{"Action": "ADD", "ResourceCollection": dgStacks("orders")}},
		{"ListInsights", "POST", "/insights", dgAny("REACTIVE")},
		{"SearchInsights", "POST", "/insights/search", map[string]any{"Type": "REACTIVE", "StartTimeRange": map[string]any{}}},
		{"DescribeInsight", "GET", "/insights/r1-orders", nil},
		{"ListRecommendations", "POST", "/recommendations", map[string]any{"InsightId": "r1-orders"}},
		{"ListEvents", "POST", "/events", map[string]any{"Filters": map[string]any{}}},
		{"PutFeedback", "PUT", "/feedback", map[string]any{"InsightFeedback": map[string]any{"Id": "r1-orders", "Feedback": "VALID_COLLECTION"}}},
		{"DescribeFeedback", "POST", "/feedback", map[string]any{"InsightId": "missing"}},
		{"DeleteInsight", "DELETE", "/insights/r1-orders", nil},
	}
	for _, decision := range []string{"implicitDeny", "explicitDeny"} {
		for _, c := range calls {
			d.decisions = map[string]string{"devops-guru:" + c.op: decision}
			r := h.dg(c.method, c.path, c.input)
			expect(t, r, 403, "AccessDeniedException")
			if strings.Contains(r.raw, "r1-orders") || strings.Contains(r.raw, "missing") {
				t.Fatalf("%s disclosed data to a denied caller: %s", c.op, r.raw)
			}
		}
	}
	for _, table := range []string{"aws_devopsguru_stacks", "aws_devopsguru_feedback", "aws_devopsguru_deleted"} {
		if dgCount(t, h, table) != 0 {
			t.Fatalf("a denied call wrote %s", table)
		}
	}
	d.decisions, d.calls = map[string]string{}, nil
	for _, c := range calls {
		r := h.dg(c.method, c.path, c.input)
		if r.status == 403 || r.status >= 500 {
			t.Fatalf("%s allowed: %d %s", c.op, r.status, r.raw)
		}
	}
	for i, c := range calls {
		if d.calls[i] != "devops-guru:"+c.op+" *" {
			t.Fatalf("call %d checked %q", i, d.calls[i])
		}
	}
	if len(d.calls) != len(calls) {
		t.Fatalf("extra IAM checks: %v", d.calls)
	}
}

func TestDevOpsGuruUnboundOperationsAnswerNotImplemented(t *testing.T) {
	h := dgHarness(t)
	for _, call := range []struct{ method, path string }{
		{"GET", "/accounts/health"}, {"GET", "/anomalies/a1"}, {"PUT", "/channels"}, {"POST", "/organization/insights"}, {"GET", "/service-integrations"},
	} {
		r := h.dg(call.method, call.path, nil)
		expect(t, r, 501, "UnknownOperationException")
	}
}

func TestDevOpsGuruConcurrentWritesNeverFail(t *testing.T) {
	h := dgHarness(t)
	var wg sync.WaitGroup
	failures := make(chan string, 64)
	for i := 0; i < 16; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			options := []string{"VALID_COLLECTION", "DATA_INCORRECT"}
			if r := h.dg("PUT", "/feedback", map[string]any{"InsightFeedback": map[string]any{"Id": "r1-orders", "Feedback": options[i%2]}}); r.status != 200 {
				failures <- r.raw
			}
		}(i)
		go func(i int) {
			defer wg.Done()
			if r := h.dgUpdate("us-east-1", "ADD", dgStacks(fmt.Sprintf("s%d", i%4))); r.status != 200 {
				failures <- r.raw
			}
		}(i)
	}
	wg.Wait()
	close(failures)
	for raw := range failures {
		t.Fatalf("concurrent write failed: %s", raw)
	}
	if dgCount(t, h, "aws_devopsguru_stacks") != 4 || dgCount(t, h, "aws_devopsguru_feedback") != 1 {
		t.Fatal("concurrent writes stored duplicates")
	}
	var wg2 sync.WaitGroup
	statuses := make(chan int, 8)
	for i := 0; i < 8; i++ {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			statuses <- h.dg("DELETE", "/insights/r2-checkout", nil).status
		}()
	}
	wg2.Wait()
	close(statuses)
	ok := 0
	for status := range statuses {
		switch status {
		case 200:
			ok++
		case 404:
		default:
			t.Fatalf("concurrent delete answered %d", status)
		}
	}
	if ok != 1 {
		t.Fatalf("%d concurrent deletes succeeded", ok)
	}
}

func TestDevOpsGuruInsightsFileIsValidatedWhole(t *testing.T) {
	entry := func(extra string) string {
		return `{"Insights":[{"Region":"us-east-1","Type":"REACTIVE","Id":"i1","Name":"n","Severity":"LOW","InsightTimeRange":{"StartTime":"2026-01-01T00:00:00Z"}` + extra + `}]}`
	}
	if _, err := ParseDevOpsGuruInsights([]byte(entry(""))); err != nil {
		t.Fatal(err)
	}
	bad := map[string]string{
		"duplicate key":        `{"Insights":[],"Insights":[]}`,
		"trailing document":    `{"Insights":[]}]`,
		"second document":      `{"Insights":[]}{}`,
		"unknown top level":    `{"Insights":[],"Other":1}`,
		"not a list":           `{"Insights":{}}`,
		"unknown member":       entry(`,"Colour":"red"`),
		"status supplied":      entry(`,"Status":"CLOSED"`),
		"lower-case member":    entry(`,"description":"x"`),
		"bad type":             strings.Replace(entry(""), `"REACTIVE"`, `"OTHER"`, 1),
		"no region":            strings.Replace(entry(""), `"Region":"us-east-1",`, ``, 1),
		"no id":                strings.Replace(entry(""), `"Id":"i1",`, ``, 1),
		"no name":              strings.Replace(entry(""), `"Name":"n",`, ``, 1),
		"no severity":          strings.Replace(entry(""), `"Severity":"LOW",`, ``, 1),
		"bad severity":         strings.Replace(entry(""), `"LOW"`, `"CRITICAL"`, 1),
		"bad id pattern":       strings.Replace(entry(""), `"i1"`, `"bad id!"`, 1),
		"micro precision":      strings.Replace(entry(""), `00:00:00Z`, `00:00:00.000001Z`, 1),
		"before 1970":          strings.Replace(entry(""), `2026-01-01`, `0001-01-01`, 1),
		"end before start":     strings.Replace(entry(""), `"InsightTimeRange":{"StartTime":"2026-01-01T00:00:00Z"}`, `"InsightTimeRange":{"StartTime":2,"EndTime":1}`, 1),
		"null document":        `null`,
		"entry not object":     `{"Insights":[1]}`,
		"events not list":      entry(`,"Events":{}`),
		"event micro time":     entry(`,"Events":[{"Id":"e","Time":"2026-01-01T00:00:00.0000001Z"}]`),
		"nested key control":   strings.Replace(entry(""), `"StartTime":"2026`, `"Start\u0001":1,"StartTime":"2026`, 1),
		"list item control":    entry(`,"AssociatedResourceArns":["arn:aws:lambda:us-east-1:000000000000:function:\u0001"]`),
		"deep nesting":         `{"Insights":` + strings.Repeat("[", dgMaxDepth+2) + strings.Repeat("]", dgMaxDepth+2) + `}`,
		"invalid json":         `{"Insights":[}`,
		"invalid key":          `{1:2}`,
		"reactive prediction":  entry(`,"PredictionTimeRange":{"StartTime":1}`),
		"control character":    entry(`,"Description":"a\u0000b"`),
		"newline":              entry(`,"Description":"a\nb"`),
		"long description":     entry(`,"Description":"` + strings.Repeat("x", dgMaxText+1) + `"`),
		"eleven recs":          entry(`,"Recommendations":[` + strings.TrimSuffix(strings.Repeat(`{"Name":"r"},`, 11), ",") + `]`),
		"event without id":     entry(`,"Events":[{"Time":1}]`),
		"event without time":   entry(`,"Events":[{"Id":"e"}]`),
		"duplicate event":      entry(`,"Events":[{"Id":"e","Time":1},{"Id":"e","Time":2}]`),
		"bad event source":     entry(`,"Events":[{"Id":"e","Time":1,"EventSource":"Lambda"}]`),
		"bad event class":      entry(`,"Events":[{"Id":"e","Time":1,"EventClass":"OTHER"}]`),
		"bad service name":     entry(`,"ServiceCollection":{"ServiceNames":["NOPE"]}`),
		"bad stack name":       entry(`,"ResourceCollection":{"CloudFormation":{"StackNames":["1x"]}}`),
		"tag without values":   entry(`,"ResourceCollection":{"Tags":[{"AppBoundaryKey":"k"}]}`),
		"short resource arn":   entry(`,"AssociatedResourceArns":["arn:x"]`),
		"long event id":        entry(`,"Events":[{"Id":"` + strings.Repeat("e", dgMaxEventID+1) + `","Time":1}]`),
		"proactive bad end":    strings.Replace(entry(`,"PredictionTimeRange":{"StartTime":2,"EndTime":1}`), "REACTIVE", "PROACTIVE", 1),
		"duplicate insight id": `{"Insights":[` + strings.TrimSuffix(strings.TrimPrefix(entry(""), `{"Insights":[`), `]}`) + `,` + strings.TrimSuffix(strings.TrimPrefix(entry(""), `{"Insights":[`), `]}`) + `]}`,
		"not utf-8":            "{\"Insights\":[\xff]}",
	}
	for name, file := range bad {
		if _, err := ParseDevOpsGuruInsights([]byte(file)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	many := `{"Insights":[` + strings.TrimSuffix(strings.Repeat(`{"Region":"us-east-1"},`, dgMaxInsights+1), ",") + `]}`
	if _, err := ParseDevOpsGuruInsights([]byte(many)); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Errorf("too many insights: %v", err)
	}
	events := make([]string, dgMaxEvents+1)
	for i := range events {
		events[i] = fmt.Sprintf(`{"Id":"e%d","Time":1}`, i)
	}
	if _, err := ParseDevOpsGuruInsights([]byte(entry(`,"Events":[` + strings.Join(events, ",") + `]`))); err == nil {
		t.Error("too many events accepted")
	}
	// A proactive insight may carry its prediction, and events in two Regions may share an Id.
	ok := `{"Insights":[{"Region":"us-east-1","Type":"PROACTIVE","Id":"p","Name":"n","Severity":"LOW","InsightTimeRange":{"StartTime":1},"PredictionTimeRange":{"StartTime":5},"Events":[{"Id":"e","Time":1}]},
		{"Region":"ap-northeast-1","Type":"REACTIVE","Id":"q","Name":"n","Severity":"LOW","InsightTimeRange":{"StartTime":1},"Events":[{"Id":"e","Time":1}]}]}`
	parsed, err := ParseDevOpsGuruInsights([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(parsed.Regions(), ",") != "ap-northeast-1,us-east-1" {
		t.Fatalf("regions: %v", parsed.Regions())
	}
	// A Region the simulator does not serve stops the start.
	h := newHarness(t, devopsGuru)
	cfg := h.engine.cfg
	cfg.DevOpsGuru, _ = ParseDevOpsGuruInsights([]byte(strings.Replace(entry(""), "us-east-1", "eu-west-3", 1)))
	if _, err := New(h.db, cfg, []*Service{devopsGuru}); err == nil || !strings.Contains(err.Error(), "eu-west-3") {
		t.Fatalf("unserved Region: %v", err)
	}
}

func TestDevOpsGuruLoadRefusesLinksAndLargeFiles(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "insights.json")
	if err := os.WriteFile(good, []byte(dgFileJSON()), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDevOpsGuruInsights(good); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDevOpsGuruInsights(link); err == nil {
		t.Fatal("a link was accepted")
	}
	large := filepath.Join(dir, "large.json")
	if err := os.WriteFile(large, bytes.Repeat([]byte(" "), dgFileLimit+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDevOpsGuruInsights(large); err == nil {
		t.Fatal("a large file was accepted")
	}
	if _, err := ParseDevOpsGuruInsights(bytes.Repeat([]byte(" "), dgFileLimit+1)); err == nil {
		t.Fatal("a large document was accepted")
	}
	if _, err := LoadDevOpsGuruInsights(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("a missing file was accepted")
	}
}

func TestDevOpsGuruStartupStoresNoRow(t *testing.T) {
	h := dgHarness(t)
	for _, table := range []string{"aws_catalog_resources", "aws_devopsguru_stacks", "aws_devopsguru_tag_key", "aws_devopsguru_tag_values", "aws_devopsguru_deleted", "aws_devopsguru_feedback"} {
		if dgCount(t, h, table) != 0 {
			t.Fatalf("start-up stored a row in %s", table)
		}
	}
}

type dgCall struct {
	region, method, path string
	input                any
}

func dgServe(ctx context.Context, e *Engine, c dgCall) (int, string) {
	var body []byte
	if c.input != nil {
		body, _ = json.Marshal(c.input)
	}
	req := httptest.NewRequest(c.method, c.path, bytes.NewReader(body)).WithContext(ctx)
	sign(req, "devops-guru", c.region)
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, req)
	return recorder.Code, recorder.Body.String()
}

func TestDevOpsGuruStorageFaultsLeaveStateUnchanged(t *testing.T) {
	file, err := ParseDevOpsGuruInsights([]byte(dgFileJSON()))
	if err != nil {
		t.Fatal(err)
	}
	feedback := dgCall{"us-east-1", "PUT", "/feedback", map[string]any{"InsightFeedback": map[string]any{"Id": "r1-orders", "Feedback": "VALID_COLLECTION"}}}
	cases := []struct {
		name string
		mode faultMode
		prep []dgCall
		call dgCall
	}{
		{"add stacks", faultAtomic, []dgCall{{"us-east-1", "PUT", "/resource-collections", map[string]any{"Action": "ADD", "ResourceCollection": dgStacks("a")}}},
			dgCall{"us-east-1", "PUT", "/resource-collections", map[string]any{"Action": "ADD", "ResourceCollection": dgStacks("b", "c")}}},
		{"remove stacks", faultAtomic, []dgCall{{"us-east-1", "PUT", "/resource-collections", map[string]any{"Action": "ADD", "ResourceCollection": dgStacks("a", "b")}}},
			dgCall{"us-east-1", "PUT", "/resource-collections", map[string]any{"Action": "REMOVE", "ResourceCollection": dgStacks("a", "b")}}},
		{"add tags", faultAtomic, nil, dgCall{"us-east-1", "PUT", "/resource-collections", map[string]any{"Action": "ADD", "ResourceCollection": dgTags("devops-guru-a", "x", "y")}}},
		{"remove tag values", faultAtomic, []dgCall{{"us-east-1", "PUT", "/resource-collections", map[string]any{"Action": "ADD", "ResourceCollection": dgTags("devops-guru-a", "x", "y")}}},
			dgCall{"us-east-1", "PUT", "/resource-collections", map[string]any{"Action": "REMOVE", "ResourceCollection": dgTags("devops-guru-a", "x", "y")}}},
		{"remove tag key", faultAtomic, []dgCall{{"us-east-1", "PUT", "/resource-collections", map[string]any{"Action": "ADD", "ResourceCollection": dgTags("devops-guru-a", "x")}}},
			dgCall{"us-east-1", "PUT", "/resource-collections", map[string]any{"Action": "REMOVE", "ResourceCollection": dgTags("devops-guru-a")}}},
		{"delete insight", faultAtomic, []dgCall{feedback}, dgCall{"us-east-1", "DELETE", "/insights/r1-orders", nil}},
		{"put feedback", faultAtomic, nil, feedback},
		{"get stacks", faultReported, []dgCall{{"us-east-1", "PUT", "/resource-collections", map[string]any{"Action": "ADD", "ResourceCollection": dgStacks("a")}}},
			dgCall{"us-east-1", "GET", "/resource-collections/AWS_CLOUD_FORMATION", nil}},
		{"get tags", faultReported, []dgCall{{"us-east-1", "PUT", "/resource-collections", map[string]any{"Action": "ADD", "ResourceCollection": dgTags("devops-guru-a", "x")}}},
			dgCall{"us-east-1", "GET", "/resource-collections/AWS_TAGS", nil}},
		{"list insights", faultReported, nil, dgCall{"us-east-1", "POST", "/insights", dgAny("REACTIVE")}},
		{"list events", faultReported, nil, dgCall{"us-east-1", "POST", "/events", map[string]any{"Filters": map[string]any{}}}},
		{"describe insight", faultReported, nil, dgCall{"us-east-1", "GET", "/insights/r1-orders", nil}},
		{"describe feedback", faultReported, []dgCall{feedback}, dgCall{"us-east-1", "POST", "/feedback", map[string]any{}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				e, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
					Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) }, DevOpsGuru: file}, []*Service{devopsGuru})
				if err != nil {
					t.Fatal(err)
				}
				for _, p := range c.prep {
					if status, raw := dgServe(context.Background(), e, p); status != 200 {
						t.Fatalf("prepare: %d %s", status, raw)
					}
				}
				return func(ctx context.Context) error {
					if status, raw := dgServe(ctx, e, c.call); status != 200 {
						return fmt.Errorf("status %d: %s", status, raw)
					}
					return nil
				}
			}
			sweepFaultsMode(t, c.mode, setup)
			if c.mode == faultAtomic {
				sweepFaultsMode(t, faultRecover, setup)
			}
		})
	}
}

func TestDevOpsGuruOrdersEqualTimesById(t *testing.T) {
	h := newHarness(t, devopsGuru)
	dgRestart(t, h, `{"Insights":[
	{"Region":"us-east-1","Type":"REACTIVE","Id":"b","Name":"n","Severity":"LOW","InsightTimeRange":{"StartTime":1},"Events":[{"Id":"y","Time":5},{"Id":"x","Time":5}]},
	{"Region":"us-east-1","Type":"REACTIVE","Id":"a","Name":"n","Severity":"LOW","InsightTimeRange":{"StartTime":1}},
	{"Region":"us-east-1","Type":"REACTIVE","Id":"c","Name":"n","Severity":"LOW","InsightTimeRange":{"StartTime":2}}]}`)
	dgSame(t, dgIDs(h.dg("POST", "/insights", dgAny("REACTIVE")), "ReactiveInsights"), "c", "a", "b")
	dgSame(t, dgIDs(h.dg("POST", "/events", map[string]any{"Filters": map[string]any{}}), "Events"), "x", "y")
}
