package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const fraudARNPrefix = "arn:aws:frauddetector:us-east-1:000000000000:"

func (h *harness) fd(op string, input map[string]any) reply {
	h.t.Helper()
	return h.fdIn("us-east-1", op, input)
}

func (h *harness) fdIn(region, op string, input map[string]any) reply {
	h.t.Helper()
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", strings.NewReader(string(data)))
	req.Header.Set("X-Amz-Target", "AWSHawksNestServiceFacade."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "frauddetector", region)
	return h.do(req)
}

// fraudDump renders every stored Fraud Detector row, to prove that a refused
// call changed nothing.
func (h *harness) fraudDump() string {
	h.t.Helper()
	rows, err := h.db.Query("SELECT region,kind,parent,id,name,arn,document,tags,generation FROM aws_catalog_resources WHERE service='frauddetector' ORDER BY seq")
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		values := make([]any, 9)
		for i := range values {
			values[i] = new(string)
		}
		if err := rows.Scan(values...); err != nil {
			h.t.Fatal(err)
		}
		for _, v := range values {
			out.WriteString(*v.(*string) + "|")
		}
		out.WriteString("\n")
	}
	return out.String()
}

func fraudRule(detector, id, version string) map[string]any {
	return map[string]any{"detectorId": detector, "ruleId": id, "ruleVersion": version}
}

func fraudEvent(variables map[string]any) map[string]any {
	return map[string]any{"detectorId": "payments", "eventId": "e-1", "eventTypeName": "purchase", "eventTimestamp": "2026-11-06T11:00:00Z",
		"entities": []any{map[string]any{"entityType": "customer", "entityId": "c-1"}}, "eventVariables": variables}
}

func fraudEventType(name string, more ...any) map[string]any {
	input := map[string]any{"name": name, "eventVariables": []any{"amount", "email", "count", "vip", "seen"}, "labels": []any{"fraud", "legit"},
		"entityTypes": []any{"customer"}, "eventIngestion": "DISABLED"}
	for i := 0; i+1 < len(more); i += 2 {
		input[more[i].(string)] = more[i+1]
	}
	return input
}

// fraudBase creates, in one Region, the variables, labels, entity type,
// outcomes, event type and detector the workflow tests build on.
func (h *harness) fraudBase(region string) {
	h.t.Helper()
	for _, v := range [][3]string{{"amount", "FLOAT", "0.0"}, {"email", "STRING", "unknown"}, {"count", "INTEGER", "0"}, {"vip", "BOOLEAN", "false"}, {"seen", "DATETIME", ""}} {
		expect(h.t, h.fdIn(region, "CreateVariable", map[string]any{"name": v[0], "dataType": v[1], "dataSource": "EVENT", "defaultValue": v[2]}), 200, "")
	}
	for _, name := range []string{"fraud", "legit"} {
		expect(h.t, h.fdIn(region, "PutLabel", map[string]any{"name": name}), 200, "")
	}
	expect(h.t, h.fdIn(region, "PutEntityType", map[string]any{"name": "customer"}), 200, "")
	for _, name := range []string{"approve", "review", "block"} {
		expect(h.t, h.fdIn(region, "PutOutcome", map[string]any{"name": name}), 200, "")
	}
	expect(h.t, h.fdIn(region, "PutEventType", fraudEventType("purchase")), 200, "")
	expect(h.t, h.fdIn(region, "PutDetector", map[string]any{"detectorId": "payments", "eventTypeName": "purchase", "description": "card payments"}), 200, "")
}

func (h *harness) fraudAddRule(id, expression string, outcomes ...any) {
	h.t.Helper()
	expect(h.t, h.fd("CreateRule", map[string]any{"detectorId": "payments", "ruleId": id, "expression": expression, "language": "DETECTORPL", "outcomes": outcomes}), 200, "")
}

func fraudResults(t *testing.T, r reply) string {
	t.Helper()
	expect(t, r, 200, "")
	var out []string
	for _, item := range r.body["ruleResults"].([]any) {
		result := item.(map[string]any)
		out = append(out, fmt.Sprint(result["ruleId"], result["outcomes"]))
	}
	return strings.Join(out, " ")
}

func fraudWorkflow(t *testing.T) *harness {
	h := newHarness(t, fraudDetector)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	h.fraudBase("us-east-1")
	h.fraudAddRule("high", `$amount > 1000 or regex_match(".*@evil\.example", lowercase($email))`, "block")
	h.fraudAddRule("medium", `$amount > 100`, "review", "approve")
	h.fraudAddRule("low", `$amount <= 100`, "approve")
	created := h.fd("CreateDetectorVersion", map[string]any{"detectorId": "payments", "description": "first",
		"rules": []any{fraudRule("payments", "high", "1"), fraudRule("payments", "medium", "1"), fraudRule("payments", "low", "1")}})
	expect(t, created, 200, "")
	if created.body["detectorId"] != "payments" || created.body["detectorVersionId"] != "1" || created.body["status"] != "DRAFT" || len(created.body) != 3 {
		t.Fatalf("created %v", created.body)
	}
	return h
}

func TestFraudDetectorEvaluatesRulesOverTheWireAcrossRestartAndRegions(t *testing.T) {
	h := fraudWorkflow(t)
	version := h.fd("GetDetectorVersion", map[string]any{"detectorId": "payments", "detectorVersionId": "1"})
	expect(t, version, 200, "")
	stamp := "2026-11-06T12:00:00.123Z"
	want := map[string]any{"detectorId": "payments", "detectorVersionId": "1", "description": "first", "status": "DRAFT", "ruleExecutionMode": "FIRST_MATCHED",
		"externalModelEndpoints": []any{}, "modelVersions": []any{}, "createdTime": stamp, "lastUpdatedTime": stamp, "arn": fraudARNPrefix + "detector-version/payments/1",
		"rules": []any{fraudRule("payments", "high", "1"), fraudRule("payments", "medium", "1"), fraudRule("payments", "low", "1")}}
	if fmt.Sprint(version.body) != fmt.Sprint(want) {
		t.Fatalf("version\n got %v\nwant %v", version.body, want)
	}
	// Without an ACTIVE version a prediction must name the version.
	expect(t, h.fd("GetEventPrediction", fraudEvent(map[string]any{"amount": "5000"})), 400, "ResourceNotFoundException")
	pinned := fraudEvent(map[string]any{"amount": "5000"})
	pinned["detectorVersionId"] = "1"
	got := h.fd("GetEventPrediction", pinned)
	if fraudResults(t, got) != "high[block]" || fmt.Sprint(got.body["modelScores"], got.body["externalModelOutputs"]) != "[] []" || len(got.body) != 3 {
		t.Fatalf("prediction %v", got.body)
	}
	expect(t, h.fd("UpdateDetectorVersionStatus", map[string]any{"detectorId": "payments", "detectorVersionId": "1", "status": "ACTIVE"}), 200, "")
	cases := []struct {
		variables map[string]any
		first     string
		all       string
	}{
		{map[string]any{"amount": "5000"}, "high[block]", "high[block] medium[review approve]"},
		{map[string]any{"amount": "150.5", "email": "a@b.example"}, "medium[review approve]", "medium[review approve]"},
		{map[string]any{"amount": "20", "email": "Mallory@Evil.Example"}, "high[block]", "high[block] low[approve]"},
		// A variable the event does not carry takes its default value, 0.0.
		{map[string]any{"email": "a@b.example"}, "low[approve]", "low[approve]"},
	}
	for _, c := range cases {
		if got := fraudResults(t, h.fd("GetEventPrediction", fraudEvent(c.variables))); got != c.first {
			t.Fatalf("%v: first matched %q, want %q", c.variables, got, c.first)
		}
	}
	// A second version evaluates every rule; activating it demotes the first.
	h.now = h.now.Add(time.Hour)
	expect(t, h.fd("CreateDetectorVersion", map[string]any{"detectorId": "payments", "ruleExecutionMode": "ALL_MATCHED",
		"rules": []any{fraudRule("payments", "high", "1"), fraudRule("payments", "medium", "1"), fraudRule("payments", "low", "1")}}), 200, "")
	expect(t, h.fd("UpdateDetectorVersionStatus", map[string]any{"detectorId": "payments", "detectorVersionId": "2", "status": "ACTIVE"}), 200, "")
	described := h.fd("DescribeDetector", map[string]any{"detectorId": "payments"})
	expect(t, described, 200, "")
	later := "2026-11-06T13:00:00.123Z"
	summaries := fmt.Sprint(described.body["detectorVersionSummaries"])
	if summaries != fmt.Sprint([]any{map[string]any{"detectorVersionId": "1", "status": "INACTIVE", "description": "first", "lastUpdatedTime": later},
		map[string]any{"detectorVersionId": "2", "status": "ACTIVE", "lastUpdatedTime": later}}) || described.body["arn"] != fraudARNPrefix+"detector/payments" || described.body["detectorId"] != "payments" {
		t.Fatalf("described %v", described.body)
	}
	check := func(h *harness) {
		t.Helper()
		for _, c := range cases {
			if got := fraudResults(t, h.fd("GetEventPrediction", fraudEvent(c.variables))); got != c.all {
				t.Fatalf("%v: all matched %q, want %q", c.variables, got, c.all)
			}
		}
	}
	check(h)
	// The state survives a restart on the same database.
	before := h.fraudDump()
	engine, err := New(h.db, h.engine.cfg, []*Service{fraudDetector})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	check(h)
	if h.fraudDump() != before {
		t.Fatal("a restart or a prediction changed stored state")
	}
	// Another Region sees none of it and builds its own.
	for op, member := range map[string]string{"GetDetectors": "detectors", "GetEventTypes": "eventTypes", "GetModels": "models"} {
		if r := h.fdIn("ap-northeast-1", op, map[string]any{}); r.status != 200 || len(r.body[member].([]any)) != 0 {
			t.Fatalf("%s in another Region: %v", op, r.raw)
		}
	}
	expect(t, h.fdIn("ap-northeast-1", "GetRules", map[string]any{"detectorId": "payments"}), 400, "ResourceNotFoundException")
	expect(t, h.fdIn("ap-northeast-1", "DescribeDetector", map[string]any{"detectorId": "payments"}), 400, "ResourceNotFoundException")
	expect(t, h.fdIn("ap-northeast-1", "GetDetectorVersion", map[string]any{"detectorId": "payments", "detectorVersionId": "1"}), 400, "ResourceNotFoundException")
	expect(t, h.fdIn("ap-northeast-1", "GetEventPrediction", fraudEvent(map[string]any{"amount": "1"})), 400, "ResourceNotFoundException")
	expect(t, h.fdIn("ap-northeast-1", "PutDetector", map[string]any{"detectorId": "payments", "eventTypeName": "purchase"}), 400, "ValidationException")
	h.fraudBase("ap-northeast-1")
	expect(t, h.fdIn("ap-northeast-1", "CreateRule", map[string]any{"detectorId": "payments", "ruleId": "high", "expression": `$count > 3`, "language": "DETECTORPL", "outcomes": []any{"review"}}), 200, "")
	expect(t, h.fdIn("ap-northeast-1", "CreateDetectorVersion", map[string]any{"detectorId": "payments", "rules": []any{fraudRule("payments", "high", "1")}}), 200, "")
	tokyo := fraudEvent(map[string]any{"count": "4", "amount": "5000"})
	tokyo["detectorVersionId"] = "1"
	if got := fraudResults(t, h.fdIn("ap-northeast-1", "GetEventPrediction", tokyo)); got != "high[review]" {
		t.Fatalf("Tokyo prediction %q", got)
	}
	// Deleting the other Region's variable is not stopped by this Region's event type.
	expect(t, h.fdIn("ap-northeast-1", "CreateVariable", map[string]any{"name": "spare", "dataType": "STRING", "dataSource": "EVENT", "defaultValue": ""}), 200, "")
	expect(t, h.fd("CreateVariable", map[string]any{"name": "spare", "dataType": "STRING", "dataSource": "EVENT", "defaultValue": ""}), 200, "")
	expect(t, h.fd("PutEventType", fraudEventType("purchase", "eventVariables", []any{"amount", "email", "count", "vip", "seen", "spare"})), 200, "")
	expect(t, h.fd("DeleteVariable", map[string]any{"name": "spare"}), 400, "ConflictException")
	expect(t, h.fdIn("ap-northeast-1", "DeleteVariable", map[string]any{"name": "spare"}), 200, "")
	check(h)
}

func TestFraudDetectorEventTypesKeepVariablesAndRefuseUnsupportedEffects(t *testing.T) {
	h := newHarness(t, fraudDetector)
	h.fraudBase("us-east-1")
	expect(t, h.fd("CreateVariable", map[string]any{"name": "extra", "dataType": "STRING", "dataSource": "EVENT", "defaultValue": ""}), 200, "")
	expect(t, h.fd("PutLabel", map[string]any{"name": "unsure"}), 200, "")
	expect(t, h.fd("PutEntityType", map[string]any{"name": "merchant"}), 200, "")
	before := h.fraudDump()
	without := fraudEventType("signup")
	delete(without, "eventIngestion")
	refused := []map[string]any{
		without,
		fraudEventType("signup", "eventIngestion", "ENABLED"),
		fraudEventType("signup", "eventOrchestration", map[string]any{"eventBridgeEnabled": true}),
		fraudEventType("signup", "eventVariables", []any{"amount", "missing"}),
		fraudEventType("signup", "labels", []any{"missing"}),
		fraudEventType("signup", "entityTypes", []any{"missing"}),
		fraudEventType("signup", "entityTypes", []any{}),
		fraudEventType("signup", "eventVariables", []any{}),
		fraudEventType("signup", "eventVariables", []any{"amount", "amount"}),
		fraudEventType("signup", "labels", []any{"fraud", "fraud"}),
		fraudEventType("signup", "entityTypes", []any{"customer", "customer"}),
		fraudEventType("Sign Up"),
		// Once added, variables and labels cannot be removed.
		fraudEventType("purchase", "eventVariables", []any{"amount", "email", "count", "vip"}),
		fraudEventType("purchase", "labels", []any{"fraud"}),
	}
	for _, input := range refused {
		expect(t, h.fd("PutEventType", input), 400, "ValidationException")
	}
	if h.fraudDump() != before {
		t.Fatal("a refused PutEventType changed state")
	}
	h.now = h.now.Add(time.Minute)
	expect(t, h.fd("PutEventType", fraudEventType("purchase", "description", "card purchase", "tags", fraudTags("team", "a"),
		"eventOrchestration", map[string]any{"eventBridgeEnabled": false})), 200, "")
	h.now = h.now.Add(time.Minute)
	update := fraudEventType("purchase", "eventVariables", []any{"extra", "amount", "email", "count", "vip", "seen"}, "entityTypes", []any{"merchant"}, "tags", fraudTags("env", "dev"))
	delete(update, "labels")
	expect(t, h.fd("PutEventType", update), 200, "")
	got := h.fd("GetEventTypes", map[string]any{"name": "purchase"})
	expect(t, got, 200, "")
	want := map[string]any{"name": "purchase", "description": "card purchase", "eventVariables": []any{"extra", "amount", "email", "count", "vip", "seen"},
		"labels": []any{"fraud", "legit"}, "entityTypes": []any{"merchant"}, "eventIngestion": "DISABLED", "eventOrchestration": map[string]any{"eventBridgeEnabled": false},
		"createdTime": "2026-11-06T12:00:00Z", "lastUpdatedTime": "2026-11-06T12:02:00Z", "arn": fraudARNPrefix + "event-type/purchase"}
	if items := got.body["eventTypes"].([]any); len(items) != 1 || fmt.Sprint(items[0]) != fmt.Sprint(want) {
		t.Fatalf("event type\n got %v\nwant %v", items, want)
	}
	arn := fraudARNPrefix + "event-type/purchase"
	if tags := tagsOf(t, h.fd("ListTagsForResource", map[string]any{"resourceARN": arn}), "tags", "key"); len(tags) != 2 || tags["team"] != "a" || tags["env"] != "dev" {
		t.Fatalf("tags %v", tags)
	}
	expect(t, h.fd("GetEventTypes", map[string]any{"name": "missing"}), 400, "ResourceNotFoundException")
	expect(t, h.fd("DeleteEventType", map[string]any{"name": "missing"}), 400, "ValidationException")
	// The documented quota is 100 event types per Region.
	for i := 1; i < fraudMaxEventTypes; i++ {
		expect(t, h.fd("PutEventType", fraudEventType(fmt.Sprint("type-", i), "labels", []any{})), 200, "")
	}
	expect(t, h.fd("PutEventType", fraudEventType("one-too-many")), 400, "ValidationException")
	expect(t, h.fd("PutEventType", fraudEventType("type-1", "description", "an update is not a new event type")), 200, "")
	// Pages hold 10 event types unless the request asks for 5 to 10.
	seen := map[string]bool{}
	token, pages := "", 0
	for {
		input := map[string]any{"maxResults": 7}
		if token != "" {
			input["nextToken"] = token
		}
		page := h.fd("GetEventTypes", input)
		expect(t, page, 200, "")
		for _, item := range page.body["eventTypes"].([]any) {
			seen[str(item.(map[string]any)["name"])] = true
		}
		pages++
		if token = str(page.body["nextToken"]); token == "" {
			break
		}
	}
	if len(seen) != 100 || pages != 15 {
		t.Fatalf("%d event types on %d pages", len(seen), pages)
	}
	if first := h.fd("GetEventTypes", map[string]any{}); len(first.body["eventTypes"].([]any)) != 10 || first.body["nextToken"] == nil {
		t.Fatalf("default page %v", first.raw)
	}
	expect(t, h.fd("GetEventTypes", map[string]any{"maxResults": 4}), 400, "ValidationException")
	expect(t, h.fd("GetEventTypes", map[string]any{"maxResults": 11}), 400, "ValidationException")
}

func TestFraudDetectorDeletesRefuseWhatIsInUse(t *testing.T) {
	h := fraudWorkflow(t)
	expect(t, h.fd("CreateModel", map[string]any{"modelId": "scores", "modelType": "ONLINE_FRAUD_INSIGHTS", "eventTypeName": "purchase"}), 200, "")
	before := h.fraudDump()
	conflict := func(op string, input map[string]any) {
		t.Helper()
		expect(t, h.fd(op, input), 400, "ConflictException")
		if h.fraudDump() != before {
			t.Fatalf("refused %s changed state", op)
		}
	}
	free := func(op string, input map[string]any) {
		t.Helper()
		expect(t, h.fd(op, input), 200, "")
		before = h.fraudDump()
	}
	conflict("DeleteVariable", map[string]any{"name": "amount"})
	conflict("DeleteLabel", map[string]any{"name": "fraud"})
	conflict("DeleteEntityType", map[string]any{"name": "customer"})
	conflict("DeleteOutcome", map[string]any{"name": "block"})
	conflict("DeleteEventType", map[string]any{"name": "purchase"})
	conflict("DeleteDetector", map[string]any{"detectorId": "payments"})
	// A rule version is held by ACTIVE and INACTIVE detector versions, not by a DRAFT one.
	status := func(id, to string) {
		t.Helper()
		free("UpdateDetectorVersionStatus", map[string]any{"detectorId": "payments", "detectorVersionId": id, "status": to})
	}
	status("1", "ACTIVE")
	conflict("DeleteRule", map[string]any{"rule": fraudRule("payments", "low", "1")})
	conflict("DeleteDetectorVersion", map[string]any{"detectorId": "payments", "detectorVersionId": "1"})
	status("1", "INACTIVE")
	conflict("DeleteRule", map[string]any{"rule": fraudRule("payments", "low", "1")})
	free("UpdateRuleVersion", map[string]any{"rule": fraudRule("payments", "low", "1"), "expression": `$amount <= 50`, "language": "DETECTORPL", "outcomes": []any{"approve"}})
	free("DeleteRule", map[string]any{"rule": fraudRule("payments", "low", "2")})
	free("DeleteDetectorVersion", map[string]any{"detectorId": "payments", "detectorVersionId": "1"})
	expect(t, h.fd("DeleteDetectorVersion", map[string]any{"detectorId": "payments", "detectorVersionId": "1"}), 400, "ResourceNotFoundException")
	// The detector still has rule versions; an event type still has its detector.
	conflict("DeleteDetector", map[string]any{"detectorId": "payments"})
	for _, id := range []string{"high", "medium", "low"} {
		conflict("DeleteEventType", map[string]any{"name": "purchase"})
		free("DeleteRule", map[string]any{"rule": fraudRule("payments", id, "1")})
	}
	expect(t, h.fd("DeleteRule", map[string]any{"rule": fraudRule("payments", "low", "1")}), 400, "ValidationException")
	free("DeleteOutcome", map[string]any{"name": "block"})
	free("DeleteDetector", map[string]any{"detectorId": "payments"})
	expect(t, h.fd("DeleteDetector", map[string]any{"detectorId": "payments"}), 400, "ValidationException")
	// The model alone still holds the event type.
	conflict("DeleteEventType", map[string]any{"name": "purchase"})
	free("DeleteModel", map[string]any{"modelId": "scores", "modelType": "ONLINE_FRAUD_INSIGHTS"})
	conflict("DeleteVariable", map[string]any{"name": "amount"})
	free("DeleteEventType", map[string]any{"name": "purchase"})
	for op, name := range map[string]string{"DeleteVariable": "amount", "DeleteLabel": "fraud", "DeleteEntityType": "customer"} {
		free(op, map[string]any{"name": name})
	}
}

func TestFraudDetectorRuleVersionsValidatePageAndCount(t *testing.T) {
	h := newHarness(t, fraudDetector)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	h.fraudBase("us-east-1")
	rule := func(more ...any) map[string]any {
		input := map[string]any{"detectorId": "payments", "ruleId": "high", "expression": `$amount > 1000`, "language": "DETECTORPL", "outcomes": []any{"block"}}
		for i := 0; i+1 < len(more); i += 2 {
			input[more[i].(string)] = more[i+1]
		}
		return input
	}
	before := h.fraudDump()
	long := `$amount > 1 # ` + strings.Repeat("é", fraudExpressionLimit)
	for _, input := range []map[string]any{
		rule("detectorId", "missing"),
		rule("outcomes", []any{"missing"}),
		rule("outcomes", []any{}),
		rule("outcomes", []any{"block", "block"}),
		rule("language", "SQL"),
		rule("expression", `$unknown > 1`),
		rule("expression", `$amount +`),
		rule("expression", `$amount in @high_value`),
		rule("expression", long[:len(`$amount > 1 # `)+2*(fraudExpressionLimit-len(`$amount > 1 # `))]),
		rule("ruleId", "Not Valid"),
	} {
		expect(t, h.fd("CreateRule", input), 400, "ValidationException")
	}
	if h.fraudDump() != before {
		t.Fatal("a refused CreateRule changed state")
	}
	// 3,999 characters, counted as characters and not bytes, are accepted.
	almost := long[:len(`$amount > 1 # `)+2*(fraudExpressionLimit-1-len(`$amount > 1 # `))]
	expect(t, h.fd("CreateRule", rule("ruleId", "longest", "expression", almost)), 200, "")
	created := h.fd("CreateRule", rule("description", "large payments", "tags", fraudTags("team", "a")))
	expect(t, created, 200, "")
	if fmt.Sprint(created.body) != fmt.Sprint(map[string]any{"rule": fraudRule("payments", "high", "1")}) {
		t.Fatalf("created %v", created.body)
	}
	expect(t, h.fd("CreateRule", rule()), 400, "ValidationException")
	h.now = h.now.Add(time.Minute)
	second := h.fd("UpdateRuleVersion", map[string]any{"rule": fraudRule("payments", "high", "1"), "expression": `$amount > 2000`, "language": "DETECTORPL", "outcomes": []any{"block", "review"}})
	expect(t, second, 200, "")
	if fmt.Sprint(second.body) != fmt.Sprint(map[string]any{"rule": fraudRule("payments", "high", "2")}) {
		t.Fatalf("second %v", second.body)
	}
	update := func(from string, more ...any) reply {
		input := map[string]any{"rule": fraudRule("payments", "high", from), "expression": `$amount > 3000`, "language": "DETECTORPL", "outcomes": []any{"block"}}
		for i := 0; i+1 < len(more); i += 2 {
			input[more[i].(string)] = more[i+1]
		}
		return h.fd("UpdateRuleVersion", input)
	}
	before = h.fraudDump()
	expect(t, update("9"), 400, "ResourceNotFoundException")
	expect(t, update("1", "expression", `$amount`), 400, "ValidationException")
	expect(t, update("1", "outcomes", []any{"missing"}), 400, "ValidationException")
	expect(t, h.fd("UpdateRuleMetadata", map[string]any{"rule": fraudRule("payments", "high", "9"), "description": "x"}), 400, "ResourceNotFoundException")
	if h.fraudDump() != before {
		t.Fatal("a refused rule update changed state")
	}
	// The next version follows the newest one, whichever version the request names.
	if third := update("1", "description", "third"); third.status != 200 || fmt.Sprint(third.body["rule"]) != fmt.Sprint(fraudRule("payments", "high", "3")) {
		t.Fatalf("third %v", third.raw)
	}
	// Another rule's versions do not move this rule's next version.
	if other := h.fd("UpdateRuleVersion", map[string]any{"rule": fraudRule("payments", "longest", "1"), "expression": `$amount > 1`, "language": "DETECTORPL", "outcomes": []any{"block"}}); fmt.Sprint(other.body["rule"]) != fmt.Sprint(fraudRule("payments", "longest", "2")) {
		t.Fatalf("other rule %v", other.raw)
	}
	expect(t, h.fd("DeleteRule", map[string]any{"rule": fraudRule("payments", "longest", "2")}), 200, "")
	h.now = h.now.Add(time.Minute)
	expect(t, h.fd("UpdateRuleMetadata", map[string]any{"rule": fraudRule("payments", "high", "1"), "description": "renamed"}), 200, "")
	one := h.fd("GetRules", map[string]any{"detectorId": "payments", "ruleId": "high", "ruleVersion": "1"})
	expect(t, one, 200, "")
	want := map[string]any{"ruleId": "high", "detectorId": "payments", "ruleVersion": "1", "description": "renamed", "expression": `$amount > 1000`, "language": "DETECTORPL",
		"outcomes": []any{"block"}, "createdTime": "2026-11-06T12:00:00.123Z", "lastUpdatedTime": "2026-11-06T12:02:00.123Z", "arn": fraudARNPrefix + "rule/payments/high/1"}
	if items := one.body["ruleDetails"].([]any); len(items) != 1 || fmt.Sprint(items[0]) != fmt.Sprint(want) {
		t.Fatalf("rule\n got %v\nwant %v", items, want)
	}
	if tags := tagsOf(t, h.fd("ListTagsForResource", map[string]any{"resourceARN": fraudARNPrefix + "rule/payments/high/1"}), "tags", "key"); len(tags) != 1 || tags["team"] != "a" {
		t.Fatalf("tags %v", tags)
	}
	versions := func(input map[string]any) string {
		t.Helper()
		r := h.fd("GetRules", input)
		expect(t, r, 200, "")
		var out []string
		for _, item := range r.body["ruleDetails"].([]any) {
			detail := item.(map[string]any)
			out = append(out, str(detail["ruleId"])+"/"+str(detail["ruleVersion"]))
		}
		return strings.Join(out, " ")
	}
	if got := versions(map[string]any{"detectorId": "payments", "ruleId": "high"}); got != "high/1 high/2 high/3" {
		t.Fatalf("versions of one rule: %s", got)
	}
	if got := versions(map[string]any{"detectorId": "payments"}); got != "longest/1 high/1 high/2 high/3" {
		t.Fatalf("all rules: %s", got)
	}
	if got := versions(map[string]any{"detectorId": "payments", "ruleId": "absent"}); got != "" {
		t.Fatalf("an unknown rule lists %q", got)
	}
	expect(t, h.fd("GetRules", map[string]any{"detectorId": "payments", "ruleId": "high", "ruleVersion": "9"}), 400, "ResourceNotFoundException")
	expect(t, h.fd("GetRules", map[string]any{"detectorId": "payments", "ruleVersion": "1"}), 400, "ValidationException")
	expect(t, h.fd("GetRules", map[string]any{"detectorId": "missing"}), 400, "ResourceNotFoundException")
	expect(t, h.fd("GetRules", map[string]any{"detectorId": "payments", "maxResults": 49}), 400, "ValidationException")
	// Deleting the newest version frees its number; the next one follows the newest left.
	expect(t, h.fd("DeleteRule", map[string]any{"rule": fraudRule("payments", "high", "3")}), 200, "")
	expect(t, h.fd("DeleteRule", map[string]any{"rule": fraudRule("payments", "high", "1")}), 200, "")
	if again := update("2"); fmt.Sprint(again.body["rule"]) != fmt.Sprint(fraudRule("payments", "high", "3")) {
		t.Fatalf("after deletion %v", again.raw)
	}
	// A page holds 100 rule versions unless the request asks for 50 to 99.
	for i := 0; i < 120; i++ {
		h.fraudAddRule(fmt.Sprint("bulk-", i), `$count > 1`, "review")
	}
	first := h.fd("GetRules", map[string]any{"detectorId": "payments"})
	if len(first.body["ruleDetails"].([]any)) != 100 || first.body["nextToken"] == nil {
		t.Fatalf("default page %d", len(first.body["ruleDetails"].([]any)))
	}
	page := h.fd("GetRules", map[string]any{"detectorId": "payments", "maxResults": 50})
	token := str(page.body["nextToken"])
	if len(page.body["ruleDetails"].([]any)) != 50 || len(token) != 32 {
		t.Fatalf("page %v", page.raw)
	}
	total := 50
	for token != "" {
		next := h.fd("GetRules", map[string]any{"detectorId": "payments", "maxResults": 50, "nextToken": token})
		expect(t, next, 200, "")
		total += len(next.body["ruleDetails"].([]any))
		// A token belongs to its filters: it cannot continue another listing.
		expect(t, h.fd("GetRules", map[string]any{"detectorId": "payments", "ruleId": "high", "nextToken": token}), 400, "ValidationException")
		token = str(next.body["nextToken"])
	}
	if total != 123 {
		t.Fatalf("paged %d rule versions", total)
	}
	expect(t, h.fd("GetRules", map[string]any{"detectorId": "payments", "nextToken": "not-a-token"}), 400, "ValidationException")
	// A rule's version has at most five digits.
	inject(t, h.db, `UPDATE aws_catalog_resources SET id='high/99999', arn=arn||'9999', document=json_set(document,'$.ruleVersion','99999') WHERE service='frauddetector' AND id='high/3'`)
	expect(t, update("99999"), 400, "ValidationException")
}

func TestFraudDetectorCountsRulesNotRuleVersionsAgainstTheQuota(t *testing.T) {
	h := newHarness(t, fraudDetector)
	h.fraudBase("us-east-1")
	h.fraudAddRule("first", `$count > 1`, "review")
	expect(t, h.fd("UpdateRuleVersion", map[string]any{"rule": fraudRule("payments", "first", "1"), "expression": `$count > 2`, "language": "DETECTORPL", "outcomes": []any{"review"}}), 200, "")
	// 4,998 further rules, and as many rules of another Region that do not count.
	for _, region := range []string{"us-east-1", "ap-northeast-1"} {
		inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<%d)
			INSERT INTO aws_catalog_resources SELECT 'frauddetector','%s','rule','other','r'||x||'/1','r'||x,'arn:aws:frauddetector:%s:000000000000:rule/other/r'||x||'/1','{}','{}',1000000+x+%d,1 FROM n`,
			fraudMaxRules-2, region, region, len(region)*100000))
	}
	h.fraudAddRule("last", `$count > 1`, "review")
	before := h.fraudDump()
	expect(t, h.fd("CreateRule", map[string]any{"detectorId": "payments", "ruleId": "over", "expression": `$count > 1`, "language": "DETECTORPL", "outcomes": []any{"review"}}), 400, "ValidationException")
	if h.fraudDump() != before {
		t.Fatal("a refused CreateRule changed state")
	}
	// A further version of an existing rule is not a further rule.
	expect(t, h.fd("UpdateRuleVersion", map[string]any{"rule": fraudRule("payments", "last", "1"), "expression": `$count > 2`, "language": "DETECTORPL", "outcomes": []any{"review"}}), 200, "")
}

func TestFraudDetectorVersionsFollowTheDocumentedStatusChanges(t *testing.T) {
	h := fraudWorkflow(t)
	rules := []any{fraudRule("payments", "high", "1")}
	version := func(more ...any) map[string]any {
		input := map[string]any{"detectorId": "payments", "rules": rules}
		for i := 0; i+1 < len(more); i += 2 {
			input[more[i].(string)] = more[i+1]
		}
		return input
	}
	before := h.fraudDump()
	for _, input := range []map[string]any{
		version("rules", []any{}),
		version("rules", []any{fraudRule("other", "high", "1")}),
		version("rules", []any{fraudRule("payments", "high", "1"), fraudRule("payments", "high", "2")}),
		version("modelVersions", []any{map[string]any{"modelId": "m", "modelType": "ONLINE_FRAUD_INSIGHTS", "modelVersionNumber": "1.00"}}),
		version("externalModelEndpoints", []any{"endpoint"}),
		version("ruleExecutionMode", "SOME_MATCHED"),
	} {
		expect(t, h.fd("CreateDetectorVersion", input), 400, "ValidationException")
	}
	expect(t, h.fd("CreateDetectorVersion", version("rules", []any{fraudRule("payments", "high", "7")})), 400, "ResourceNotFoundException")
	expect(t, h.fd("CreateDetectorVersion", version("detectorId", "missing", "rules", []any{fraudRule("missing", "high", "1")})), 400, "ResourceNotFoundException")
	status := func(id, to string) reply {
		return h.fd("UpdateDetectorVersionStatus", map[string]any{"detectorId": "payments", "detectorVersionId": id, "status": to})
	}
	statuses := func() string {
		t.Helper()
		described := h.fd("DescribeDetector", map[string]any{"detectorId": "payments"})
		expect(t, described, 200, "")
		var out []string
		for _, item := range described.body["detectorVersionSummaries"].([]any) {
			summary := item.(map[string]any)
			out = append(out, str(summary["detectorVersionId"])+"="+str(summary["status"]))
		}
		return strings.Join(out, " ")
	}
	// DRAFT to INACTIVE, to DRAFT and to the status a version already has are not documented changes.
	expect(t, status("1", "INACTIVE"), 400, "ValidationException")
	expect(t, status("1", "DRAFT"), 400, "ValidationException")
	expect(t, status("9", "ACTIVE"), 400, "ResourceNotFoundException")
	if h.fraudDump() != before {
		t.Fatal("a refused request changed state")
	}
	expect(t, status("1", "ACTIVE"), 200, "")
	expect(t, status("1", "ACTIVE"), 400, "ValidationException")
	expect(t, status("1", "DRAFT"), 400, "ValidationException")
	// Empty model lists are accepted; the execution mode defaults to FIRST_MATCHED.
	expect(t, h.fd("CreateDetectorVersion", version("modelVersions", []any{}, "externalModelEndpoints", []any{}, "tags", fraudTags("team", "a"))), 200, "")
	if tags := tagsOf(t, h.fd("ListTagsForResource", map[string]any{"resourceARN": fraudARNPrefix + "detector-version/payments/2"}), "tags", "key"); tags["team"] != "a" {
		t.Fatalf("tags %v", tags)
	}
	updated := map[string]any{"detectorId": "payments", "detectorVersionId": "2", "externalModelEndpoints": []any{}, "ruleExecutionMode": "ALL_MATCHED", "description": "two",
		"rules": []any{fraudRule("payments", "low", "1"), fraudRule("payments", "medium", "1")}}
	expect(t, h.fd("UpdateDetectorVersion", updated), 200, "")
	got := h.fd("GetDetectorVersion", map[string]any{"detectorId": "payments", "detectorVersionId": "2"}).body
	if got["ruleExecutionMode"] != "ALL_MATCHED" || got["description"] != "two" || fmt.Sprint(got["rules"]) != fmt.Sprint(updated["rules"]) || got["status"] != "DRAFT" {
		t.Fatalf("updated %v", got)
	}
	// An update without a mode returns to the documented default and keeps the description.
	delete(updated, "ruleExecutionMode")
	delete(updated, "description")
	expect(t, h.fd("UpdateDetectorVersion", updated), 200, "")
	if got := h.fd("GetDetectorVersion", map[string]any{"detectorId": "payments", "detectorVersionId": "2"}).body; got["ruleExecutionMode"] != "FIRST_MATCHED" || got["description"] != "two" {
		t.Fatalf("defaults %v", got)
	}
	before = h.fraudDump()
	updated["detectorVersionId"] = "1"
	expect(t, h.fd("UpdateDetectorVersion", updated), 400, "ValidationException") // ACTIVE
	updated["detectorVersionId"] = "9"
	expect(t, h.fd("UpdateDetectorVersion", updated), 400, "ResourceNotFoundException")
	updated["detectorVersionId"] = "2"
	updated["rules"] = []any{fraudRule("payments", "low", "9")}
	expect(t, h.fd("UpdateDetectorVersion", updated), 400, "ResourceNotFoundException")
	updated["rules"] = []any{}
	expect(t, h.fd("UpdateDetectorVersion", updated), 400, "ValidationException")
	expect(t, h.fd("UpdateDetectorVersionMetadata", map[string]any{"detectorId": "payments", "detectorVersionId": "9", "description": "x"}), 400, "ValidationException")
	if h.fraudDump() != before {
		t.Fatal("a refused update changed state")
	}
	// The description of a version can change in every status.
	expect(t, h.fd("UpdateDetectorVersionMetadata", map[string]any{"detectorId": "payments", "detectorVersionId": "1", "description": "live"}), 200, "")
	expect(t, h.fd("UpdateDetectorVersionMetadata", map[string]any{"detectorId": "payments", "detectorVersionId": "2", "description": "draft"}), 200, "")
	// Activating a version demotes the ACTIVE one: only one is ACTIVE at a time.
	expect(t, status("2", "ACTIVE"), 200, "")
	if got := statuses(); got != "1=INACTIVE 2=ACTIVE" {
		t.Fatalf("statuses %s", got)
	}
	expect(t, status("1", "INACTIVE"), 400, "ValidationException")
	expect(t, h.fd("UpdateDetectorVersionMetadata", map[string]any{"detectorId": "payments", "detectorVersionId": "1", "description": "old"}), 200, "")
	expect(t, status("1", "ACTIVE"), 200, "")
	if got := statuses(); got != "1=ACTIVE 2=INACTIVE" {
		t.Fatalf("statuses %s", got)
	}
	expect(t, status("1", "INACTIVE"), 200, "")
	if got := statuses(); got != "1=INACTIVE 2=INACTIVE" {
		t.Fatalf("statuses %s", got)
	}
	// A DRAFT version may lose a rule version; it then cannot be activated.
	expect(t, h.fd("UpdateRuleVersion", map[string]any{"rule": fraudRule("payments", "high", "1"), "expression": `$amount > 9`, "language": "DETECTORPL", "outcomes": []any{"block"}}), 200, "")
	expect(t, h.fd("CreateDetectorVersion", version("rules", []any{fraudRule("payments", "high", "2")})), 200, "")
	expect(t, h.fd("DeleteRule", map[string]any{"rule": fraudRule("payments", "high", "2")}), 200, "")
	before = h.fraudDump()
	expect(t, status("3", "ACTIVE"), 400, "ValidationException")
	pinned := fraudEvent(map[string]any{"amount": "1"})
	pinned["detectorVersionId"] = "3"
	expect(t, h.fd("GetEventPrediction", pinned), 400, "ResourceNotFoundException")
	if h.fraudDump() != before {
		t.Fatal("a refused activation changed state")
	}
	// A detector holds at most 100 draft versions; other versions do not count.
	for i := 0; i < fraudMaxDrafts-1; i++ {
		expect(t, h.fd("CreateDetectorVersion", version()), 200, "")
	}
	expect(t, h.fd("CreateDetectorVersion", version()), 400, "ValidationException")
	expect(t, status("4", "ACTIVE"), 200, "")
	last := h.fd("CreateDetectorVersion", version())
	if last.status != 200 || last.body["detectorVersionId"] != "103" {
		t.Fatalf("after activation %v", last.raw)
	}
	// Version identifiers have at most five digits.
	inject(t, h.db, `UPDATE aws_catalog_resources SET id='99999', arn=arn||'x' WHERE service='frauddetector' AND kind='detectorVersion' AND id='2'`)
	expect(t, status("5", "ACTIVE"), 200, "")
	expect(t, h.fd("CreateDetectorVersion", version()), 400, "ValidationException")
}

func TestFraudDetectorDescribeDetectorPagesVersions(t *testing.T) {
	h := fraudWorkflow(t)
	inject(t, h.db, `WITH RECURSIVE n(x) AS (SELECT 2 UNION ALL SELECT x+1 FROM n WHERE x<1500)
		INSERT INTO aws_catalog_resources SELECT 'frauddetector','us-east-1','detectorVersion','payments',x,x,'arn:aws:frauddetector:us-east-1:000000000000:detector-version/payments/'||x,
		json_object('detectorVersionId',''||x,'status','INACTIVE','lastUpdatedTime','2026-11-06T12:00:00Z'),'{}',1000000+x,1 FROM n`)
	first := h.fd("DescribeDetector", map[string]any{"detectorId": "payments"})
	expect(t, first, 200, "")
	token := str(first.body["nextToken"])
	if len(first.body["detectorVersionSummaries"].([]any)) != 1000 || token == "" {
		t.Fatalf("first page %d", len(first.body["detectorVersionSummaries"].([]any)))
	}
	second := h.fd("DescribeDetector", map[string]any{"detectorId": "payments", "nextToken": token})
	items := second.body["detectorVersionSummaries"].([]any)
	if len(items) != 500 || second.body["nextToken"] != nil || items[499].(map[string]any)["detectorVersionId"] != "1500" {
		t.Fatalf("second page %d %v", len(items), second.body["nextToken"])
	}
	expect(t, h.fd("DescribeDetector", map[string]any{"detectorId": "payments", "maxResults": 999}), 400, "ValidationException")
	expect(t, h.fd("DescribeDetector", map[string]any{"detectorId": "payments", "nextToken": strings.Repeat("0", 32)}), 400, "ValidationException")
	expect(t, h.fd("DescribeDetector", map[string]any{"detectorId": "missing"}), 400, "ResourceNotFoundException")
}

func TestFraudDetectorDetectorsAndModelsAreStoredMetadata(t *testing.T) {
	h := newHarness(t, fraudDetector)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	h.fraudBase("us-east-1")
	expect(t, h.fd("PutEventType", fraudEventType("signup")), 200, "")
	before := h.fraudDump()
	expect(t, h.fd("PutDetector", map[string]any{"detectorId": "new", "eventTypeName": "missing"}), 400, "ValidationException")
	expect(t, h.fd("PutDetector", map[string]any{"detectorId": "payments", "eventTypeName": "signup"}), 400, "ValidationException")
	expect(t, h.fd("PutDetector", map[string]any{"detectorId": "Bad Id", "eventTypeName": "purchase"}), 400, "ValidationException")
	if h.fraudDump() != before {
		t.Fatal("a refused PutDetector changed state")
	}
	h.now = h.now.Add(time.Minute)
	expect(t, h.fd("PutDetector", map[string]any{"detectorId": "payments", "eventTypeName": "purchase", "tags": fraudTags("team", "a")}), 200, "")
	got := h.fd("GetDetectors", map[string]any{"detectorId": "payments"})
	want := map[string]any{"detectorId": "payments", "description": "card payments", "eventTypeName": "purchase", "createdTime": "2026-11-06T12:00:00.123Z",
		"lastUpdatedTime": "2026-11-06T12:01:00.123Z", "arn": fraudARNPrefix + "detector/payments"}
	if items := got.body["detectors"].([]any); len(items) != 1 || fmt.Sprint(items[0]) != fmt.Sprint(want) {
		t.Fatalf("detector\n got %v\nwant %v", items, want)
	}
	expect(t, h.fd("PutDetector", map[string]any{"detectorId": "payments", "eventTypeName": "purchase", "description": "cards", "tags": fraudTags("env", "dev")}), 200, "")
	if tags := tagsOf(t, h.fd("ListTagsForResource", map[string]any{"resourceARN": fraudARNPrefix + "detector/payments"}), "tags", "key"); len(tags) != 2 || h.fd("GetDetectors", map[string]any{"detectorId": "payments"}).body["detectors"].([]any)[0].(map[string]any)["description"] != "cards" {
		t.Fatalf("tags %v", tags)
	}
	expect(t, h.fd("GetDetectors", map[string]any{"detectorId": "missing"}), 400, "ResourceNotFoundException")
	for i := 1; i < fraudMaxDetectors; i++ {
		expect(t, h.fd("PutDetector", map[string]any{"detectorId": fmt.Sprint("d-", i), "eventTypeName": "signup"}), 200, "")
	}
	expect(t, h.fd("PutDetector", map[string]any{"detectorId": "one-too-many", "eventTypeName": "signup"}), 400, "ValidationException")
	if page := h.fd("GetDetectors", map[string]any{}); len(page.body["detectors"].([]any)) != 10 || page.body["nextToken"] == nil {
		t.Fatalf("detector page %v", page.raw)
	}

	model := func(id, kind string, more ...any) map[string]any {
		input := map[string]any{"modelId": id, "modelType": kind, "eventTypeName": "purchase"}
		for i := 0; i+1 < len(more); i += 2 {
			input[more[i].(string)] = more[i+1]
		}
		return input
	}
	before = h.fraudDump()
	for _, input := range []map[string]any{
		model("scores", "ONLINE_FRAUD_INSIGHTS", "eventTypeName", "missing"),
		model("scores", "ONLINE_FRAUD_INSIGHTS", "eventTypeName", "Not A Name"),
		model("scores", "UNKNOWN_INSIGHTS"),
		model("Scores", "ONLINE_FRAUD_INSIGHTS"),
	} {
		expect(t, h.fd("CreateModel", input), 400, "ValidationException")
	}
	if h.fraudDump() != before {
		t.Fatal("a refused CreateModel changed state")
	}
	h.now = time.Date(2026, 11, 6, 13, 0, 0, 123_000_000, time.UTC)
	expect(t, h.fd("CreateModel", model("scores", "ONLINE_FRAUD_INSIGHTS", "description", "first", "tags", fraudTags("team", "a"))), 200, "")
	expect(t, h.fd("CreateModel", model("scores", "ONLINE_FRAUD_INSIGHTS")), 400, "ValidationException")
	// The same ID under another model type is another model.
	expect(t, h.fd("CreateModel", model("scores", "TRANSACTION_FRAUD_INSIGHTS")), 200, "")
	expect(t, h.fd("CreateModel", model("logins", "ACCOUNT_TAKEOVER_INSIGHTS")), 200, "")
	h.now = h.now.Add(time.Minute)
	expect(t, h.fd("UpdateModel", map[string]any{"modelId": "scores", "modelType": "ONLINE_FRAUD_INSIGHTS", "description": "second"}), 200, "")
	expect(t, h.fd("UpdateModel", map[string]any{"modelId": "missing", "modelType": "ONLINE_FRAUD_INSIGHTS", "description": "x"}), 400, "ResourceNotFoundException")
	one := h.fd("GetModels", map[string]any{"modelId": "scores", "modelType": "ONLINE_FRAUD_INSIGHTS"})
	wantModel := map[string]any{"modelId": "scores", "modelType": "ONLINE_FRAUD_INSIGHTS", "description": "second", "eventTypeName": "purchase",
		"createdTime": "2026-11-06T13:00:00.123Z", "lastUpdatedTime": "2026-11-06T13:01:00.123Z", "arn": fraudARNPrefix + "model/ONLINE_FRAUD_INSIGHTS/scores"}
	if items := one.body["models"].([]any); one.status != 200 || len(items) != 1 || fmt.Sprint(items[0]) != fmt.Sprint(wantModel) {
		t.Fatalf("model\n got %v\nwant %v", one.raw, wantModel)
	}
	if tags := tagsOf(t, h.fd("ListTagsForResource", map[string]any{"resourceARN": fraudARNPrefix + "model/ONLINE_FRAUD_INSIGHTS/scores"}), "tags", "key"); tags["team"] != "a" {
		t.Fatalf("tags %v", tags)
	}
	names := func(input map[string]any) string {
		t.Helper()
		r := h.fd("GetModels", input)
		expect(t, r, 200, "")
		var out []string
		for _, item := range r.body["models"].([]any) {
			out = append(out, str(item.(map[string]any)["modelType"])[:3]+"/"+str(item.(map[string]any)["modelId"]))
		}
		return strings.Join(out, " ") + "|" + str(r.body["nextToken"])
	}
	if got := names(map[string]any{}); got != "ONL/scores TRA/scores ACC/logins|" {
		t.Fatalf("all models %s", got)
	}
	if got := names(map[string]any{"modelType": "TRANSACTION_FRAUD_INSIGHTS"}); got != "TRA/scores|" {
		t.Fatalf("typed models %s", got)
	}
	expect(t, h.fd("GetModels", map[string]any{"modelId": "scores"}), 400, "ValidationException")
	expect(t, h.fd("GetModels", map[string]any{"modelId": "logins", "modelType": "ONLINE_FRAUD_INSIGHTS"}), 400, "ResourceNotFoundException")
	expect(t, h.fd("GetModels", map[string]any{"maxResults": 11}), 400, "ValidationException")
	// One model per page, followed twice.
	page := h.fd("GetModels", map[string]any{"maxResults": 1})
	second := h.fd("GetModels", map[string]any{"maxResults": 1, "nextToken": page.body["nextToken"]})
	third := h.fd("GetModels", map[string]any{"maxResults": 1, "nextToken": second.body["nextToken"]})
	if fmt.Sprintf("%v %v %v %v", len(page.body["models"].([]any)), second.body["models"].([]any)[0].(map[string]any)["modelType"], third.body["models"].([]any)[0].(map[string]any)["modelId"], third.body["nextToken"]) != "1 TRANSACTION_FRAUD_INSIGHTS logins <nil>" {
		t.Fatalf("pages %v %v %v", page.raw, second.raw, third.raw)
	}
	expect(t, h.fd("GetModels", map[string]any{"modelType": "ONLINE_FRAUD_INSIGHTS", "nextToken": page.body["nextToken"]}), 400, "ValidationException")
	expect(t, h.fd("DeleteModel", map[string]any{"modelId": "scores", "modelType": "TRANSACTION_FRAUD_INSIGHTS"}), 200, "")
	expect(t, h.fd("DeleteModel", map[string]any{"modelId": "scores", "modelType": "TRANSACTION_FRAUD_INSIGHTS"}), 400, "ValidationException")
	if got := names(map[string]any{}); got != "ONL/scores ACC/logins|" {
		t.Fatalf("after delete %s", got)
	}
	// The documented quota is 50 models per Region.
	for i := 2; i < fraudMaxModels; i++ {
		expect(t, h.fd("CreateModel", model(fmt.Sprint("m_", i), "ONLINE_FRAUD_INSIGHTS")), 200, "")
	}
	expect(t, h.fd("CreateModel", model("one_too_many", "ONLINE_FRAUD_INSIGHTS")), 400, "ValidationException")
	expect(t, h.fdIn("ap-northeast-1", "GetModels", map[string]any{"modelId": "scores", "modelType": "ONLINE_FRAUD_INSIGHTS"}), 400, "ResourceNotFoundException")
}

func TestFraudDetectorPredictionsValidateTheEvent(t *testing.T) {
	h := fraudWorkflow(t)
	h.fraudAddRule("typed", `$count > 2 and $vip and $seen != null and isbefore($seen, getcurrentdatetime())`, "review")
	h.fraudAddRule("unseen", `$seen == null`, "approve")
	h.fraudAddRule("stale", `isafter(getcurrentdatetime(), "2026-11-07T00:00:00Z")`, "review")
	h.fraudAddRule("ratio", `$amount / $count > 10`, "block")
	h.fraudAddRule("guarded", `$count == 0 or $amount / $count > 10`, "block")
	create := func(mode string, ids ...string) string {
		t.Helper()
		var rules []any
		for _, id := range ids {
			rules = append(rules, fraudRule("payments", id, "1"))
		}
		created := h.fd("CreateDetectorVersion", map[string]any{"detectorId": "payments", "rules": rules, "ruleExecutionMode": mode})
		expect(t, created, 200, "")
		return str(created.body["detectorVersionId"])
	}
	event := func(version string, variables map[string]any, more ...any) map[string]any {
		input := fraudEvent(variables)
		if version != "" {
			input["detectorVersionId"] = version
		}
		for i := 0; i+1 < len(more); i += 2 {
			input[more[i].(string)] = more[i+1]
		}
		return input
	}
	all := create("ALL_MATCHED", "typed", "unseen", "stale")
	full := map[string]any{"amount": "10", "count": "3", "vip": "True", "seen": "2026-11-06T11:59:59Z", "email": "a@b.example"}
	if got := fraudResults(t, h.fd("GetEventPrediction", event(all, full))); got != "typed[review]" {
		t.Fatalf("typed values: %q", got)
	}
	// A DateTime variable with an empty default that the event does not carry is null.
	if got := fraudResults(t, h.fd("GetEventPrediction", event(all, map[string]any{"amount": "10"}))); got != "unseen[approve]" {
		t.Fatalf("null: %q", got)
	}
	// getcurrentdatetime() reads the engine clock on every prediction.
	h.now = time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	if got := fraudResults(t, h.fd("GetEventPrediction", event(all, full))); got != "typed[review] stale[review]" {
		t.Fatalf("later: %q", got)
	}
	before := h.fraudDump()
	refused := []map[string]any{
		event(all, full, "eventTypeName", "signup"),
		event(all, full, "eventTypeName", "Not A Name"),
		event(all, full, "detectorId", "Not A Name"),
		event(all, full, "eventTimestamp", "2026-11-06"),
		event(all, full, "eventTimestamp", "2026-11-06T11:00:00+09:00"),
		event(all, full, "entities", []any{map[string]any{"entityType": "merchant", "entityId": "m-1"}}),
		event(all, full, "entities", []any{map[string]any{"entityType": "customer", "entityId": "has space"}}),
		event(all, full, "externalModelEndpointDataBlobs", map[string]any{"endpoint": map[string]any{"contentType": "text/csv"}}),
		event(all, map[string]any{}),
		event(all, map[string]any{"unknown": "1"}),
		event(all, map[string]any{"amount": "ten"}),
		event(all, map[string]any{"count": "1.5"}),
		event(all, map[string]any{"vip": "yes"}),
		event(all, map[string]any{"seen": "yesterday"}),
		event(all, map[string]any{"amount": ""}),
		event("0", full),
	}
	for _, input := range refused {
		if r := h.fd("GetEventPrediction", input); r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%v: %d %s", input, r.status, r.raw)
		}
	}
	expect(t, h.fd("GetEventPrediction", event("77", full)), 400, "ResourceNotFoundException")
	expect(t, h.fd("GetEventPrediction", event(all, full, "detectorId", "missing")), 400, "ResourceNotFoundException")
	expect(t, h.fd("GetEventPrediction", event("", full, "detectorId", "missing")), 400, "ResourceNotFoundException")
	// Empty blobs and several entities of the event type are accepted.
	expect(t, h.fd("GetEventPrediction", event(all, full, "externalModelEndpointDataBlobs", map[string]any{},
		"entities", []any{map[string]any{"entityType": "customer", "entityId": "a"}, map[string]any{"entityType": "customer", "entityId": "UNKNOWN"}})), 200, "")
	// A rule that cannot be evaluated fails the prediction; a short-circuited operand is never evaluated.
	expect(t, h.fd("GetEventPrediction", event(create("FIRST_MATCHED", "ratio"), map[string]any{"amount": "50"})), 400, "ValidationException")
	if got := fraudResults(t, h.fd("GetEventPrediction", event(create("FIRST_MATCHED", "guarded"), map[string]any{"amount": "50"}))); got != "guarded[block]" {
		t.Fatalf("guarded: %q", got)
	}
	null := h.fd("GetEventPrediction", event(create("FIRST_MATCHED", "typed"), map[string]any{"count": "3", "vip": "true"}))
	if got := fraudResults(t, null); got != "" || fmt.Sprint(null.body["ruleResults"]) != "[]" {
		t.Fatalf("no match: %v", null.raw)
	}
	if h.fraudDump() != before+h.fraudDump()[len(before):] || strings.Count(h.fraudDump(), "\n")-strings.Count(before, "\n") != 3 {
		t.Fatal("predictions changed stored rows")
	}
	// The ACTIVE version resolved for a request must still be ACTIVE when it is evaluated.
	expect(t, h.fd("UpdateDetectorVersionStatus", map[string]any{"detectorId": "payments", "detectorVersionId": all, "status": "ACTIVE"}), 200, "")
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if strings.Contains(resource, "detector-version/") {
			inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.status','INACTIVE') WHERE service='frauddetector' AND kind='detectorVersion'`)
		}
		return "allowed", nil
	}
	expect(t, h.fd("GetEventPrediction", event("", full)), 400, "ConflictException")
}

func TestFraudDetectorVariableDefaultsMatchTheirDataTypeAndOldRowsAreReported(t *testing.T) {
	h := newHarness(t, fraudDetector)
	variable := func(name, dataType, value string) map[string]any {
		return map[string]any{"name": name, "dataType": dataType, "dataSource": "EVENT", "defaultValue": value}
	}
	for _, c := range [][2]string{{"INTEGER", "1.5"}, {"INTEGER", ""}, {"FLOAT", "abc"}, {"BOOLEAN", "yes"}, {"DATETIME", "tomorrow"}} {
		expect(t, h.fd("CreateVariable", variable("bad", c[0], c[1])), 400, "ValidationException")
	}
	for i, c := range [][2]string{{"INTEGER", "-3"}, {"FLOAT", "1.5"}, {"BOOLEAN", "TRUE"}, {"DATETIME", ""}, {"DATETIME", "2026-11-06T12:00:00Z"}, {"STRING", ""}} {
		expect(t, h.fd("CreateVariable", variable(fmt.Sprint("ok", i), c[0], c[1])), 200, "")
	}
	expect(t, h.fd("UpdateVariable", map[string]any{"name": "ok0", "defaultValue": "x"}), 400, "ValidationException")
	expect(t, h.fd("UpdateVariable", map[string]any{"name": "ok0", "defaultValue": "9"}), 200, "")
	h.fraudBase("us-east-1")
	// The previous release stored any default value. Such rows still load after an upgrade,
	// are listed as they are, and are reported where a prediction or an update depends on them.
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES
		('frauddetector','us-east-1','variable','','age','age','arn:aws:frauddetector:us-east-1:000000000000:variable/age',
		'{"arn":"arn:aws:frauddetector:us-east-1:000000000000:variable/age","createdTime":"2026-10-01T00:00:00Z","dataSource":"EVENT","dataType":"INTEGER","defaultValue":"unknown","lastUpdatedTime":"2026-10-01T00:00:00Z","name":"age"}','{"team":"a"}',900000,1),
		('frauddetector','us-east-1','entityType','','old_customer','old_customer','arn:aws:frauddetector:us-east-1:000000000000:entity-type/old_customer',
		'{"arn":"arn:aws:frauddetector:us-east-1:000000000000:entity-type/old_customer","createdTime":"2026-10-01T00:00:00Z","lastUpdatedTime":"2026-10-01T00:00:00Z","name":"old_customer"}','{}',900001,1),
		('frauddetector','us-east-1','outcome','','old_outcome','old_outcome','arn:aws:frauddetector:us-east-1:000000000000:outcome/old_outcome',
		'{"arn":"arn:aws:frauddetector:us-east-1:000000000000:outcome/old_outcome","createdTime":"2026-10-01T00:00:00Z","lastUpdatedTime":"2026-10-01T00:00:00Z","name":"old_outcome"}','{}',900002,1)`)
	engine, err := New(h.db, h.engine.cfg, []*Service{fraudDetector})
	if err != nil {
		t.Fatal("start-up failed on rows of the previous release:", err)
	}
	h.engine = engine
	listed := h.fd("GetVariables", map[string]any{"name": "age"})
	if item := listed.body["variables"].([]any)[0].(map[string]any); listed.status != 200 || item["defaultValue"] != "unknown" || item["dataType"] != "INTEGER" {
		t.Fatalf("old variable %v", listed.raw)
	}
	expect(t, h.fd("PutEventType", map[string]any{"name": "old", "eventVariables": []any{"age", "amount"}, "entityTypes": []any{"old_customer"}, "eventIngestion": "DISABLED"}), 200, "")
	expect(t, h.fd("PutDetector", map[string]any{"detectorId": "old", "eventTypeName": "old"}), 200, "")
	expect(t, h.fd("CreateRule", map[string]any{"detectorId": "old", "ruleId": "adult", "expression": `$age >= 18`, "language": "DETECTORPL", "outcomes": []any{"old_outcome"}}), 200, "")
	expect(t, h.fd("CreateDetectorVersion", map[string]any{"detectorId": "old", "rules": []any{fraudRule("old", "adult", "1")}}), 200, "")
	event := func(variables map[string]any) map[string]any {
		return map[string]any{"detectorId": "old", "detectorVersionId": "1", "eventId": "e", "eventTypeName": "old", "eventTimestamp": "2026-11-06T11:00:00Z",
			"entities": []any{map[string]any{"entityType": "old_customer", "entityId": "c"}}, "eventVariables": variables}
	}
	if got := fraudResults(t, h.fd("GetEventPrediction", event(map[string]any{"age": "30"}))); got != "adult[old_outcome]" {
		t.Fatalf("sent value: %q", got)
	}
	missing := h.fd("GetEventPrediction", event(map[string]any{"amount": "1"}))
	if expect(t, missing, 400, "ValidationException"); !strings.Contains(missing.raw, "variable age") || !strings.Contains(missing.raw, "UpdateVariable") {
		t.Fatalf("report %s", missing.raw)
	}
	before := h.fraudDump()
	expect(t, h.fd("UpdateVariable", map[string]any{"name": "age", "description": "years"}), 400, "ValidationException")
	if h.fraudDump() != before {
		t.Fatal("the old row was changed without a valid default")
	}
	expect(t, h.fd("UpdateVariable", map[string]any{"name": "age", "description": "years", "defaultValue": "0"}), 200, "")
	if got := fraudResults(t, h.fd("GetEventPrediction", event(map[string]any{"amount": "1"}))); got != "" {
		t.Fatalf("corrected default: %q", got)
	}
	expect(t, h.fd("DeleteOutcome", map[string]any{"name": "old_outcome"}), 400, "ConflictException")
}

// fraudCalls lists every operation with the IAM resources the service
// authorization reference gives it.
func fraudCalls() []struct {
	op        string
	input     map[string]any
	resources []string
} {
	rule := fraudRule("payments", "high", "1")
	version := map[string]any{"detectorId": "payments", "detectorVersionId": "1"}
	with := func(base map[string]any, more ...any) map[string]any {
		out := map[string]any{}
		for k, v := range base {
			out[k] = v
		}
		for i := 0; i+1 < len(more); i += 2 {
			out[more[i].(string)] = more[i+1]
		}
		return out
	}
	pinned := with(fraudEvent(map[string]any{"amount": "1"}), "detectorVersionId", "1")
	return []struct {
		op        string
		input     map[string]any
		resources []string
	}{
		{"PutEventType", fraudEventType("purchase", "description", "changed"), []string{"event-type/purchase"}},
		{"GetEventTypes", map[string]any{}, []string{"event-type/*"}},
		{"DeleteEventType", map[string]any{"name": "purchase"}, []string{"event-type/purchase"}},
		{"PutDetector", map[string]any{"detectorId": "payments", "eventTypeName": "purchase", "description": "changed"}, []string{"detector/payments", "event-type/purchase"}},
		{"GetDetectors", map[string]any{}, []string{"detector/*"}},
		{"DescribeDetector", map[string]any{"detectorId": "payments"}, []string{"detector/payments"}},
		{"DeleteDetector", map[string]any{"detectorId": "payments"}, []string{"detector/payments"}},
		{"CreateRule", map[string]any{"detectorId": "payments", "ruleId": "new", "expression": `$count > 1`, "language": "DETECTORPL", "outcomes": []any{"review"}, "tags": fraudTags("a", "b")}, []string{"detector/payments"}},
		{"GetRules", map[string]any{"detectorId": "payments"}, []string{"rule/payments/*"}},
		{"GetRules", map[string]any{"detectorId": "payments", "ruleId": "high"}, []string{"rule/payments/high/*"}},
		{"GetRules", map[string]any{"detectorId": "payments", "ruleId": "high", "ruleVersion": "1"}, []string{"rule/payments/high/1"}},
		{"UpdateRuleMetadata", map[string]any{"rule": rule, "description": "changed"}, []string{"rule/payments/high/1"}},
		{"UpdateRuleVersion", map[string]any{"rule": rule, "expression": `$count > 1`, "language": "DETECTORPL", "outcomes": []any{"review"}}, []string{"rule/payments/high/1"}},
		{"DeleteRule", map[string]any{"rule": fraudRule("payments", "medium", "1")}, []string{"rule/payments/medium/1"}},
		{"CreateDetectorVersion", map[string]any{"detectorId": "payments", "rules": []any{rule}}, []string{"detector/payments"}},
		{"GetDetectorVersion", version, []string{"detector-version/payments/1"}},
		{"UpdateDetectorVersion", with(version, "externalModelEndpoints", []any{}, "rules", []any{rule}), []string{"detector/payments"}},
		{"UpdateDetectorVersionMetadata", with(version, "description", "changed"), []string{"detector-version/payments/1"}},
		{"UpdateDetectorVersionStatus", with(version, "status", "ACTIVE"), []string{"detector-version/payments/1"}},
		{"DeleteDetectorVersion", version, []string{"detector-version/payments/1"}},
		{"CreateModel", map[string]any{"modelId": "new", "modelType": "ONLINE_FRAUD_INSIGHTS", "eventTypeName": "purchase"}, []string{"model/ONLINE_FRAUD_INSIGHTS/new", "event-type/purchase"}},
		{"GetModels", map[string]any{}, []string{"model/*"}},
		{"GetModels", map[string]any{"modelType": "ONLINE_FRAUD_INSIGHTS"}, []string{"model/ONLINE_FRAUD_INSIGHTS/*"}},
		{"GetModels", map[string]any{"modelType": "ONLINE_FRAUD_INSIGHTS", "modelId": "scores"}, []string{"model/ONLINE_FRAUD_INSIGHTS/scores"}},
		{"UpdateModel", map[string]any{"modelId": "scores", "modelType": "ONLINE_FRAUD_INSIGHTS", "description": "changed"}, []string{"model/ONLINE_FRAUD_INSIGHTS/scores"}},
		{"DeleteModel", map[string]any{"modelId": "scores", "modelType": "ONLINE_FRAUD_INSIGHTS"}, []string{"model/ONLINE_FRAUD_INSIGHTS/scores"}},
		{"GetEventPrediction", pinned, []string{"detector/payments", "event-type/purchase", "detector-version/payments/1"}},
		{"DeleteVariable", map[string]any{"name": "spare"}, []string{"variable/spare"}},
		{"DeleteOutcome", map[string]any{"name": "spare"}, []string{"outcome/spare"}},
		{"DeleteLabel", map[string]any{"name": "spare"}, []string{"label/spare"}},
		{"DeleteEntityType", map[string]any{"name": "spare"}, []string{"entity-type/spare"}},
	}
}

func fraudAuthorized(t *testing.T) *harness {
	h := fraudWorkflow(t)
	expect(t, h.fd("CreateModel", map[string]any{"modelId": "scores", "modelType": "ONLINE_FRAUD_INSIGHTS", "eventTypeName": "purchase"}), 200, "")
	expect(t, h.fd("CreateVariable", map[string]any{"name": "spare", "dataType": "STRING", "dataSource": "EVENT", "defaultValue": ""}), 200, "")
	for _, op := range []string{"PutOutcome", "PutLabel", "PutEntityType"} {
		expect(t, h.fd(op, map[string]any{"name": "spare"}), 200, "")
	}
	return h
}

func TestFraudDetectorAuthorizesTheDocumentedResourcesBeforeAnyDisclosure(t *testing.T) {
	h := fraudAuthorized(t)
	before := h.fraudDump()
	for _, c := range fraudCalls() {
		name := c.op + fmt.Sprint(c.resources)
		// An explicit deny on each documented resource stops the call without a change.
		for _, resource := range c.resources {
			h.policy.deny = map[string]bool{"frauddetector:" + c.op + " " + fraudARNPrefix + resource: true}
			h.policy.calls = nil
			r := h.fd(c.op, c.input)
			if r.status != 400 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
				t.Fatalf("%s denied on %s: %d %s", name, resource, r.status, r.raw)
			}
			if h.fraudDump() != before {
				t.Fatalf("%s: a denied call changed state", name)
			}
		}
		// An implicit deny, a policy without a matching Allow, is refused the same way.
		h.engine.cfg.Authorize = func(_ context.Context, _, _, resource string) (string, error) {
			if resource == fraudARNPrefix+c.resources[len(c.resources)-1] {
				return "implicitDeny", nil
			}
			return "allowed", nil
		}
		if r := h.fd(c.op, c.input); r.status != 400 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" || h.fraudDump() != before {
			t.Fatalf("%s implicit deny: %d %s", name, r.status, r.raw)
		}
		h.engine.cfg.Authorize = h.policy.authorize
	}
	// A denied caller learns nothing: a missing resource answers like an existing one.
	h.policy.deny = map[string]bool{"frauddetector:GetDetectorVersion": true, "frauddetector:GetRules": true, "frauddetector:DescribeDetector": true, "frauddetector:GetEventPrediction": true, "frauddetector:GetModels": true}
	for op, input := range map[string]map[string]any{
		"GetDetectorVersion": {"detectorId": "absent", "detectorVersionId": "1"},
		"GetRules":           {"detectorId": "absent"},
		"DescribeDetector":   {"detectorId": "absent"},
		"GetEventPrediction": fraudEvent(map[string]any{"amount": "1"}),
		"GetModels":          {"modelId": "absent", "modelType": "ONLINE_FRAUD_INSIGHTS"},
	} {
		expect(t, h.fd(op, input), 400, "AccessDeniedException")
	}
	h.policy.deny = map[string]bool{}
	// With no version named, a caller refused the detector's versions is
	// refused whether or not one is ACTIVE, and a missing detector is missing.
	refuseVersions := func(_ context.Context, _, _, resource string) (string, error) {
		if strings.HasPrefix(resource, fraudARNPrefix+"detector-version/") {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	h.engine.cfg.Authorize = refuseVersions
	expect(t, h.fd("GetEventPrediction", fraudEvent(map[string]any{"amount": "1"})), 400, "AccessDeniedException")
	h.engine.cfg.Authorize = h.policy.authorize
	if r := h.fd("GetEventPrediction", fraudEvent(map[string]any{"amount": "1"})); r.code() != "ResourceNotFoundException" || !strings.Contains(r.raw, "has no ACTIVE version") {
		t.Fatalf("no ACTIVE version: %d %s", r.status, r.raw)
	}
	absent := fraudEvent(map[string]any{"amount": "1"})
	absent["detectorId"] = "absent"
	if r := h.fd("GetEventPrediction", absent); r.code() != "ResourceNotFoundException" || !strings.Contains(r.raw, "The detector absent does not exist.") {
		t.Fatalf("missing detector: %d %s", r.status, r.raw)
	}
	// With no version named, the ACTIVE version's ARN is authorized as well.
	expect(t, h.fd("UpdateDetectorVersionStatus", map[string]any{"detectorId": "payments", "detectorVersionId": "1", "status": "ACTIVE"}), 200, "")
	h.policy.deny = map[string]bool{"frauddetector:GetEventPrediction " + fraudARNPrefix + "detector-version/payments/1": true}
	expect(t, h.fd("GetEventPrediction", fraudEvent(map[string]any{"amount": "1"})), 400, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	h.engine.cfg.Authorize = refuseVersions
	expect(t, h.fd("GetEventPrediction", fraudEvent(map[string]any{"amount": "1"})), 400, "AccessDeniedException")
	h.engine.cfg.Authorize = h.policy.authorize
	// A policy that allows one detector cannot write a rule into another.
	expect(t, h.fd("PutDetector", map[string]any{"detectorId": "other", "eventTypeName": "purchase"}), 200, "")
	h.engine.cfg.Authorize = func(_ context.Context, _, _, resource string) (string, error) {
		if resource == fraudARNPrefix+"detector/payments" {
			return "allowed", nil
		}
		return "implicitDeny", nil
	}
	create := map[string]any{"detectorId": "payments", "ruleId": "scoped", "expression": `$count > 1`, "language": "DETECTORPL", "outcomes": []any{"review"}}
	expect(t, h.fd("CreateRule", create), 200, "")
	create["detectorId"] = "other"
	expect(t, h.fd("CreateRule", create), 400, "AccessDeniedException")
}

func TestFraudDetectorChecksExactlyTheDocumentedActions(t *testing.T) {
	for _, c := range fraudCalls() {
		h := fraudAuthorized(t)
		h.policy.calls = nil
		if r := h.fd(c.op, c.input); r.status != 200 && r.code() != "ConflictException" {
			t.Fatalf("%s: %d %s", c.op, r.status, r.raw)
		}
		var want []string
		for _, resource := range c.resources {
			want = append(want, "simulator-admin frauddetector:"+c.op+" "+fraudARNPrefix+resource)
		}
		if !slices.Equal(h.policy.calls, want) {
			t.Fatalf("%s authorized\n %v\nwant\n %v", c.op, h.policy.calls, want)
		}
	}
}

func TestFraudDetectorConcurrentWritesStayConsistent(t *testing.T) {
	h := fraudWorkflow(t)
	for i := 2; i <= 8; i++ {
		expect(t, h.fd("CreateDetectorVersion", map[string]any{"detectorId": "payments", "rules": []any{fraudRule("payments", "high", "1")}}), 200, "")
	}
	var wg sync.WaitGroup
	statuses := make(chan int, 64)
	run := func(op string, input map[string]any) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses <- h.fd(op, input).status
		}()
	}
	for i := 1; i <= 8; i++ {
		run("UpdateRuleVersion", map[string]any{"rule": fraudRule("payments", "high", "1"), "expression": fmt.Sprintf(`$amount > %d`, i), "language": "DETECTORPL", "outcomes": []any{"block"}})
		run("CreateDetectorVersion", map[string]any{"detectorId": "payments", "rules": []any{fraudRule("payments", "low", "1")}})
		run("UpdateDetectorVersionStatus", map[string]any{"detectorId": "payments", "detectorVersionId": fmt.Sprint(i), "status": "ACTIVE"})
		run("PutEventType", fraudEventType("signup", "description", fmt.Sprint("writer ", i)))
		run("PutDetector", map[string]any{"detectorId": "signups", "eventTypeName": "purchase"})
		run("CreateModel", map[string]any{"modelId": "scores", "modelType": "ONLINE_FRAUD_INSIGHTS", "eventTypeName": "purchase"})
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status != 200 && status != 400 {
			t.Fatalf("a concurrent write answered %d", status)
		}
	}
	rules := h.fd("GetRules", map[string]any{"detectorId": "payments", "ruleId": "high"}).body["ruleDetails"].([]any)
	seen := map[string]bool{}
	for _, item := range rules {
		seen[str(item.(map[string]any)["ruleVersion"])] = true
	}
	if len(rules) != 9 || len(seen) != 9 {
		t.Fatalf("%d rule versions, %d distinct", len(rules), len(seen))
	}
	summaries := h.fd("DescribeDetector", map[string]any{"detectorId": "payments"}).body["detectorVersionSummaries"].([]any)
	active, ids := 0, map[string]bool{}
	for _, item := range summaries {
		summary := item.(map[string]any)
		ids[str(summary["detectorVersionId"])] = true
		if summary["status"] == "ACTIVE" {
			active++
		}
	}
	if len(summaries) != 16 || len(ids) != 16 || active != 1 {
		t.Fatalf("%d versions, %d distinct, %d ACTIVE", len(summaries), len(ids), active)
	}
	if n := len(h.fd("GetModels", map[string]any{}).body["models"].([]any)); n != 1 {
		t.Fatalf("%d models", n)
	}
}

func TestFraudDetectorWritesAreAtomicUnderStorageFaults(t *testing.T) {
	version := map[string]any{"detectorId": "payments", "detectorVersionId": "2"}
	inputs := map[string]map[string]any{
		"PutEventType":                  fraudEventType("purchase", "description", "changed"),
		"PutEventType new":              fraudEventType("signup"),
		"PutDetector":                   {"detectorId": "payments", "eventTypeName": "purchase", "description": "changed"},
		"PutDetector new":               {"detectorId": "signups", "eventTypeName": "purchase"},
		"DescribeDetector":              {"detectorId": "payments"},
		"DeleteDetector":                {"detectorId": "empty"},
		"DeleteEventType":               {"name": "unused"},
		"DeleteVariable":                {"name": "spare"},
		"DeleteOutcome":                 {"name": "spare"},
		"CreateRule":                    {"detectorId": "payments", "ruleId": "new", "expression": `$amount > 2`, "language": "DETECTORPL", "outcomes": []any{"block"}},
		"GetRules":                      {"detectorId": "payments"},
		"UpdateRuleMetadata":            {"rule": fraudRule("payments", "high", "1"), "description": "changed"},
		"UpdateRuleVersion":             {"rule": fraudRule("payments", "high", "1"), "expression": `$amount > 2`, "language": "DETECTORPL", "outcomes": []any{"block"}},
		"DeleteRule":                    {"rule": fraudRule("payments", "spare", "1")},
		"CreateDetectorVersion":         {"detectorId": "payments", "rules": []any{fraudRule("payments", "high", "1")}},
		"GetDetectorVersion":            version,
		"UpdateDetectorVersion":         {"detectorId": "payments", "detectorVersionId": "2", "externalModelEndpoints": []any{}, "rules": []any{fraudRule("payments", "spare", "1")}},
		"UpdateDetectorVersionMetadata": {"detectorId": "payments", "detectorVersionId": "2", "description": "changed"},
		"UpdateDetectorVersionStatus":   {"detectorId": "payments", "detectorVersionId": "2", "status": "ACTIVE"},
		"DeleteDetectorVersion":         version,
		"CreateModel":                   {"modelId": "new", "modelType": "ONLINE_FRAUD_INSIGHTS", "eventTypeName": "purchase"},
		"GetModels":                     {},
		"UpdateModel":                   {"modelId": "scores", "modelType": "ONLINE_FRAUD_INSIGHTS", "description": "changed"},
		"DeleteModel":                   {"modelId": "scores", "modelType": "ONLINE_FRAUD_INSIGHTS"},
		"GetEventPrediction":            fraudEvent(map[string]any{"amount": "5000"}),
	}
	for target, input := range inputs {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
				Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) }}, []*Service{fraudDetector})
			if err != nil {
				t.Fatal(err)
			}
			h := &harness{t: t, db: db, engine: e, policy: &policy{deny: map[string]bool{}}}
			h.fraudBase("us-east-1")
			h.fraudAddRule("high", `$amount > 1000`, "block")
			h.fraudAddRule("spare", `$amount > 1`, "block")
			for i := 0; i < 2; i++ {
				expect(t, h.fd("CreateDetectorVersion", map[string]any{"detectorId": "payments", "rules": []any{fraudRule("payments", "high", "1")}}), 200, "")
			}
			expect(t, h.fd("UpdateDetectorVersionStatus", map[string]any{"detectorId": "payments", "detectorVersionId": "1", "status": "ACTIVE"}), 200, "")
			expect(t, h.fd("CreateModel", map[string]any{"modelId": "scores", "modelType": "ONLINE_FRAUD_INSIGHTS", "eventTypeName": "purchase"}), 200, "")
			expect(t, h.fd("PutEventType", fraudEventType("unused")), 200, "")
			expect(t, h.fd("PutDetector", map[string]any{"detectorId": "empty", "eventTypeName": "unused"}), 200, "")
			expect(t, h.fd("DeleteDetector", map[string]any{"detectorId": "empty"}), 200, "")
			expect(t, h.fd("PutDetector", map[string]any{"detectorId": "empty", "eventTypeName": "purchase"}), 200, "")
			expect(t, h.fd("CreateVariable", map[string]any{"name": "spare", "dataType": "STRING", "dataSource": "EVENT", "defaultValue": ""}), 200, "")
			expect(t, h.fd("PutOutcome", map[string]any{"name": "spare"}), 200, "")
			return func(ctx context.Context) error {
				if r := h.fd(strings.Fields(target)[0], input); r.status != 200 {
					return fmt.Errorf("status %d: %s", r.status, r.raw)
				}
				return nil
			}
		}
		// A failed request leaves every table as it was, and the same request then succeeds.
		t.Run(target, func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
		t.Run(target+" retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
	}
}

func TestFraudDetectorReportsDamagedRowsWithoutRepairingThem(t *testing.T) {
	pinned := fraudEvent(map[string]any{"amount": "1"})
	pinned["detectorVersionId"] = "1"
	newRule := map[string]any{"detectorId": "payments", "ruleId": "new", "expression": `$count > 1`, "language": "DETECTORPL", "outcomes": []any{"review"}}
	nextVersion := map[string]any{"rule": fraudRule("payments", "high", "1"), "expression": `$count > 1`, "language": "DETECTORPL", "outcomes": []any{"review"}}
	for statement, writes := range map[string][]string{
		`UPDATE aws_catalog_resources SET document=json_set(document,'$.expression','$amount >') WHERE service='frauddetector' AND id='high/1'`:   nil,
		`UPDATE aws_catalog_resources SET document=json_set(document,'$.eventTypeName','gone') WHERE service='frauddetector' AND kind='detector'`: {"CreateRule", "UpdateRuleVersion"},
		`DELETE FROM aws_catalog_resources WHERE service='frauddetector' AND kind='variable' AND id='amount'`:                                     {"CreateRule", "UpdateRuleVersion"},
		`DELETE FROM aws_catalog_resources WHERE service='frauddetector' AND kind='detector'`:                                                     {"UpdateRuleVersion"},
	} {
		h := fraudWorkflow(t)
		expect(t, h.fd("GetEventPrediction", pinned), 200, "")
		inject(t, h.db, statement)
		before := h.fraudDump()
		event := map[string]any{}
		for k, v := range pinned {
			event[k] = v
		}
		if strings.Contains(statement, "gone") {
			// The detector now names an event type that is not stored.
			event["eventTypeName"] = "gone"
		}
		if !strings.Contains(statement, "DELETE FROM aws_catalog_resources WHERE service='frauddetector' AND kind='detector'") {
			expect(t, h.fd("GetEventPrediction", event), 500, "")
		}
		for _, op := range writes {
			expect(t, h.fd(op, map[string]map[string]any{"CreateRule": newRule, "UpdateRuleVersion": nextVersion}[op]), 500, "")
		}
		if h.fraudDump() != before {
			t.Fatal("a damaged row was changed")
		}
	}
}

func TestFraudDetectorLimitsTagsOnEveryWrite(t *testing.T) {
	h := fraudWorkflow(t)
	var many []string
	for i := 0; i <= maxTagsPerResource; i++ {
		many = append(many, fmt.Sprint("k", i), "v")
	}
	before := h.fraudDump()
	for op, input := range map[string]map[string]any{
		"PutEventType":          fraudEventType("signup"),
		"PutDetector":           {"detectorId": "signups", "eventTypeName": "purchase"},
		"CreateRule":            {"detectorId": "payments", "ruleId": "new", "expression": `$count > 1`, "language": "DETECTORPL", "outcomes": []any{"review"}},
		"UpdateRuleVersion":     {"rule": fraudRule("payments", "high", "1"), "expression": `$count > 1`, "language": "DETECTORPL", "outcomes": []any{"review"}},
		"CreateDetectorVersion": {"detectorId": "payments", "rules": []any{fraudRule("payments", "high", "1")}},
		"CreateModel":           {"modelId": "scores", "modelType": "ONLINE_FRAUD_INSIGHTS", "eventTypeName": "purchase"},
	} {
		input["tags"] = fraudTags(many...)
		expect(t, h.fd(op, input), 400, "ValidationException")
		input["tags"] = fraudTags("has space", "ok", "k@x", "ok")
		input["tags"] = append(input["tags"].([]any), map[string]any{"key": "bad!key", "value": "x"})
		expect(t, h.fd(op, input), 400, "ValidationException")
	}
	if h.fraudDump() != before {
		t.Fatal("a refused tag set changed state")
	}
}

func TestFraudDetectorServedReferenceStatesTheWireStatusOfAccessDenied(t *testing.T) {
	h := newHarness(t, fraudDetector)
	h.policy.deny = map[string]bool{"frauddetector:GetLabels": true}
	denied := h.fd("GetLabels", map[string]any{})
	expect(t, denied, 400, "AccessDeniedException")
	doc, _ := json.Marshal(h.engine.OpenAPI()["frauddetector"])
	var parsed struct {
		Paths map[string]map[string]struct {
			Responses map[string]struct{ Description string }
		}
	}
	if err := json.Unmarshal(doc, &parsed); err != nil || len(parsed.Paths) == 0 {
		t.Fatal("no served reference", err)
	}
	for path, methods := range parsed.Paths {
		for _, operation := range methods {
			if _, has := operation.Responses["403"]; has || !strings.Contains(operation.Responses[fmt.Sprint(denied.status)].Description, "AccessDeniedException") {
				t.Fatalf("%s documents %v, the wire answers %d", path, operation.Responses, denied.status)
			}
		}
	}
}

// A tag key that begins with aws:, in any letter case, is refused by every
// operation that takes tags, and the refusal stores nothing.
func TestFraudDetectorRefusesTheReservedTagPrefix(t *testing.T) {
	h := fraudWorkflow(t)
	reserved := fraudTags("team", "a", "AWS:team", "b")
	before := h.fraudDump()
	for op, input := range map[string]map[string]any{
		"PutEntityType":         {"name": "merchant2", "tags": reserved},
		"PutLabel":              {"name": "unsure", "tags": reserved},
		"PutOutcome":            {"name": "hold", "tags": reserved},
		"CreateVariable":        {"name": "spare", "dataType": "STRING", "dataSource": "EVENT", "defaultValue": "", "tags": reserved},
		"CreateList":            {"name": "blocked", "tags": reserved},
		"PutEventType":          fraudEventType("refund", "tags", reserved),
		"PutDetector":           {"detectorId": "other", "eventTypeName": "purchase", "tags": reserved},
		"CreateRule":            {"detectorId": "payments", "ruleId": "tagged", "expression": `$count > 1`, "language": "DETECTORPL", "outcomes": []any{"review"}, "tags": reserved},
		"CreateDetectorVersion": {"detectorId": "payments", "rules": []any{fraudRule("payments", "high", "1")}, "tags": reserved},
		"CreateModel":           {"modelId": "scores", "modelType": "ONLINE_FRAUD_INSIGHTS", "eventTypeName": "purchase", "tags": reserved},
		"TagResource":           {"resourceARN": fraudARNPrefix + "detector/payments", "tags": reserved},
	} {
		if r := h.fd(op, input); r.status != 400 || r.code() != "ValidationException" || !strings.Contains(r.raw, "AWS:team begins with aws:") {
			t.Errorf("%s: %d %s", op, r.status, r.raw)
		}
	}
	if h.fraudDump() != before {
		t.Fatal("a refused tag changed state")
	}
	// Only the prefix is reserved.
	expect(t, h.fd("TagResource", map[string]any{"resourceARN": fraudARNPrefix + "detector/payments", "tags": fraudTags("aws", "1", "team:aws:x", "2")}), 200, "")
}
