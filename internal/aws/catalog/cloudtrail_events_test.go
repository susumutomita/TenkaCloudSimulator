package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// trailCall sends one CloudTrail operation signed for a Region with an access key.
func trailCall(h *harness, region, key, op string, input any) reply {
	h.t.Helper()
	b := h.binding("cloudtrail")
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("User-Agent", "trail-test/1.0")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+key+"/20261106/"+region+"/cloudtrail/aws4_request, SignedHeaders=host, Signature=0")
	return h.do(req)
}

// newTrailHarness binds the services with the event history enabled, as the
// server composition does.
func newTrailHarness(t *testing.T, services ...*Service) *harness {
	t.Helper()
	h := newHarness(t, services...)
	h.engine.cfg.CloudTrailEventHistory = true
	engine, err := New(h.db, h.engine.cfg, services)
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	return h
}

func lookup(h *harness, input map[string]any) []map[string]any {
	h.t.Helper()
	r := h.json1("cloudtrail", "LookupEvents", input)
	expect(h.t, r, 200, "")
	out := []map[string]any{}
	for _, item := range r.body["Events"].([]any) {
		out = append(out, item.(map[string]any))
	}
	return out
}

func eventNames(events []map[string]any) string {
	names := []string{}
	for _, event := range events {
		names = append(names, str(event["EventName"]))
	}
	return strings.Join(names, ",")
}

func eventRows(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM aws_cloudtrail_events").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCloudTrailRecordsExecutedOperationsWithTheirOutcome(t *testing.T) {
	h := newTrailHarness(t, cloudTrail, awsConfig)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 789_000_000, time.UTC)
	if n := eventRows(t, h.db); n != 0 {
		t.Fatalf("start-up stored %d events", n)
	}
	expect(t, trailCall(h, "us-east-1", "TCSIMALICE", "CreateTrail", map[string]any{"Name": "audit", "S3BucketName": "logs"}), 200, "")
	h.now = h.now.Add(time.Second)
	expect(t, trailCall(h, "us-east-1", "TCSIMALICE", "CreateTrail", map[string]any{"Name": "audit", "S3BucketName": "logs"}), 400, "TrailAlreadyExistsException")
	h.now = h.now.Add(time.Second)
	expect(t, h.json1("config", "ListStoredQueries", map[string]any{}), 200, "")
	h.now = h.now.Add(time.Second)
	// An unsigned request has no access key.
	unsigned := httptest.NewRequest("POST", "/", strings.NewReader(`{"Name":"audit"}`))
	unsigned.Header.Set("X-Amz-Target", h.binding("cloudtrail").model.Metadata.TargetPrefix+".GetTrail")
	unsigned.Header.Set("X-Simulator-Principal", "alice")
	expect(t, h.do(unsigned), 200, "")
	h.now = h.now.Add(time.Second)

	raw := h.json1("cloudtrail", "LookupEvents", map[string]any{})
	expect(t, raw, 200, "")
	events := lookup(h, map[string]any{})
	// The second lookup also lists the first one.
	if got := eventNames(events); got != "LookupEvents,GetTrail,ListStoredQueries,CreateTrail,CreateTrail" {
		t.Fatalf("events %s", got)
	}
	if _, numeric := raw.body["Events"].([]any)[0].(map[string]any)["EventTime"].(json.Number); !numeric {
		t.Fatalf("EventTime is not epoch seconds on the wire: %s", raw.raw)
	}
	if _, more := raw.body["NextToken"]; more {
		t.Fatalf("unexpected token %s", raw.raw)
	}
	get, list, refused, created := events[1], events[2], events[3], events[4]
	if created["ReadOnly"] != "false" || created["AccessKeyId"] != "TCSIMALICE" || created["Username"] != "simulator-admin" || created["EventSource"] != "cloudtrail.amazonaws.com" ||
		fmt.Sprint(created["EventTime"]) != "1793966400" || len(created["Resources"].([]any)) != 0 {
		t.Fatalf("created %v", created)
	}
	if list["ReadOnly"] != "true" || list["EventSource"] != "config.amazonaws.com" || list["AccessKeyId"] != "TCSIMEXAMPLE" {
		t.Fatalf("list %v", list)
	}
	if _, has := get["AccessKeyId"]; has || get["Username"] != "alice" {
		t.Fatalf("unsigned %v", get)
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(str(refused["CloudTrailEvent"])), &record); err != nil {
		t.Fatal(err)
	}
	identity := record["userIdentity"].(map[string]any)
	if record["errorCode"] != "TrailAlreadyExistsException" || !strings.Contains(str(record["errorMessage"]), "already exists") || record["eventVersion"] != "1.11" ||
		record["eventTime"] != "2026-11-06T12:00:01Z" || record["eventName"] != "CreateTrail" || record["awsRegion"] != "us-east-1" || record["readOnly"] != false ||
		record["eventType"] != "AwsApiCall" || record["managementEvent"] != true || record["eventCategory"] != "Management" || record["recipientAccountId"] != "000000000000" ||
		record["eventID"] != refused["EventId"] || record["userAgent"] != "trail-test/1.0" || record["sourceIPAddress"] != "192.0.2.1" || len(str(record["requestID"])) != 36 ||
		identity["type"] != "Unknown" || identity["principalId"] != "simulator-admin" || identity["userName"] != "simulator-admin" || identity["accessKeyId"] != "TCSIMALICE" || identity["accountId"] != "000000000000" {
		t.Fatalf("record %v", record)
	}
	for _, member := range []string{"requestParameters", "responseElements"} {
		if value, present := record[member]; !present || value != nil {
			t.Fatalf("%s must be null: %v", member, record)
		}
	}
	record = nil
	if err := json.Unmarshal([]byte(str(created["CloudTrailEvent"])), &record); err != nil {
		t.Fatal(err)
	}
	if _, failed := record["errorCode"]; failed {
		t.Fatalf("successful call has an error code: %v", record)
	}
	if strings.Contains(str(created["CloudTrailEvent"]), "logs") {
		t.Fatalf("request parameters leaked into the event: %v", created)
	}
}

func TestCloudTrailDoesNotRecordUnresolvedOrFailedRequests(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	expect(t, h.json1("cloudtrail", "GetEventSelectors", map[string]any{"TrailName": "audit"}), 501, "UnknownOperationException")
	bad := httptest.NewRequest("POST", "/", strings.NewReader(`{`))
	bad.Header.Set("X-Amz-Target", h.binding("cloudtrail").model.Metadata.TargetPrefix+".ListTrails")
	if r := h.do(bad); r.status != 400 {
		t.Fatalf("unreadable body %d", r.status)
	}
	wrong := httptest.NewRequest("POST", "/", strings.NewReader(`{}`))
	wrong.Header.Set("X-Amz-Target", h.binding("cloudtrail").model.Metadata.TargetPrefix+".ListTrails")
	wrong.Header.Set("X-Simulator-Region", "mars-1")
	if r := h.do(wrong); r.status != 400 {
		t.Fatalf("wrong Region %d", r.status)
	}
	expect(t, h.json1("cloudtrail", "CreateTrail", map[string]any{"Name": "audit", "S3BucketName": "logs"}), 200, "")
	inject(t, h.db, "UPDATE aws_catalog_resources SET document='{' WHERE service='cloudtrail'")
	before := eventRows(t, h.db)
	if r := h.json1("cloudtrail", "GetTrail", map[string]any{"Name": "audit"}); r.status != 500 {
		t.Fatalf("corrupt trail %d %s", r.status, r.raw)
	}
	if before != 1 || eventRows(t, h.db) != 1 {
		t.Fatalf("events %d then %d, want only CreateTrail", before, eventRows(t, h.db))
	}
	// A validation refusal of a resolved operation is an executed request.
	expect(t, h.json1("cloudtrail", "LookupEvents", map[string]any{"MaxResults": 51}), 400, "InvalidMaxResultsException")
	expect(t, h.json1("cloudtrail", "LookupEvents", map[string]any{"MaxResults": 0}), 400, "InvalidMaxResultsException")
	if n := eventRows(t, h.db); n != 3 {
		t.Fatalf("events %d", n)
	}

	// A composition that does not ask for the event history records nothing.
	quiet := newHarness(t, cloudTrail)
	expect(t, quiet.json1("cloudtrail", "ListTrails", map[string]any{}), 200, "")
	if n := eventRows(t, quiet.db); n != 0 {
		t.Fatalf("%d events without the event history", n)
	}
	// Without AWS CloudTrail no event history exists.
	other := newHarness(t, awsConfig)
	other.engine.cfg.CloudTrailEventHistory = true
	engine, err := New(other.db, other.engine.cfg, []*Service{awsConfig})
	if err != nil {
		t.Fatal(err)
	}
	other.engine = engine
	expect(t, other.json1("config", "ListStoredQueries", map[string]any{}), 200, "")
	var tables int
	if err := other.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='aws_cloudtrail_events'").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("event table without the service: %d %v", tables, err)
	}
}

func TestCloudTrailRecordsDecodedQuotaValidationErrors(t *testing.T) {
	h := newTrailHarness(t, cloudTrail, serviceQuotas)
	expect(t, h.json1("service-quotas", "ListServices", map[string]any{"MaxResults": "1"}), 400, "IllegalArgumentException")
	expect(t, h.json1("service-quotas", "RequestServiceQuotaIncrease", map[string]any{
		"ServiceCode": "b2bi", "QuotaCode": b2biProfilesQuota, "DesiredValue": "8",
	}), 400, "IllegalArgumentException")
	events := lookup(h, map[string]any{})
	if got := eventNames(events); got != "RequestServiceQuotaIncrease,ListServices" {
		t.Fatalf("recorded events %s", got)
	}
	for _, event := range events {
		if !strings.Contains(str(event["CloudTrailEvent"]), `"errorCode":"IllegalArgumentException"`) {
			t.Fatalf("wrong validation outcome: %v", event)
		}
	}
}

func TestCloudTrailReusesQueryRequestIDs(t *testing.T) {
	h := newTrailHarness(t, cloudTrail, rds)
	success := h.query("DescribeDBSubnetGroups")
	success.result(t, "DescribeDBSubnetGroups")
	refused := h.query("DescribeDBSubnetGroups", "DBSubnetGroupName", "missing")
	expectQuery(t, refused, 404, "DBSubnetGroupNotFoundFault")
	events := lookup(h, map[string]any{})
	if got := eventNames(events); got != "DescribeDBSubnetGroups,DescribeDBSubnetGroups" {
		t.Fatalf("recorded events %s", got)
	}
	for i, response := range []queryReply{refused, success} {
		var record map[string]any
		if err := json.Unmarshal([]byte(str(events[i]["CloudTrailEvent"])), &record); err != nil {
			t.Fatal(err)
		}
		if id := response.header.Get("X-Amzn-RequestId"); id == "" || record["requestID"] != id {
			t.Errorf("response %d RequestId %q, event requestID %v", response.status, id, record["requestID"])
		}
	}
}

func TestCloudTrailLookupAttributesSelectExactMatches(t *testing.T) {
	h := newTrailHarness(t, cloudTrail, awsConfig)
	expect(t, trailCall(h, "us-east-1", "TCSIMALICE", "CreateTrail", map[string]any{"Name": "audit", "S3BucketName": "logs"}), 200, "")
	expect(t, trailCall(h, "us-east-1", "TCSIMBOB", "ListTrails", map[string]any{}), 200, "")
	other := httptest.NewRequest("POST", "/", strings.NewReader(`{}`))
	other.Header.Set("X-Amz-Target", h.binding("config").model.Metadata.TargetPrefix+".ListStoredQueries")
	other.Header.Set("X-Simulator-Principal", "bob")
	expect(t, h.do(other), 200, "")
	all := lookup(h, map[string]any{})
	if eventNames(all) != "ListStoredQueries,ListTrails,CreateTrail" {
		t.Fatalf("all %s", eventNames(all))
	}
	attribute := func(key, value string) map[string]any {
		return map[string]any{"LookupAttributes": []any{map[string]any{"AttributeKey": key, "AttributeValue": value}}}
	}
	for _, c := range []struct{ key, value, want string }{
		{"EventId", str(all[1]["EventId"]), "ListTrails"},
		{"EventName", "CreateTrail", "CreateTrail"},
		{"EventName", "createtrail", ""},
		{"EventSource", "config.amazonaws.com", "ListStoredQueries"},
		{"ReadOnly", "false", "CreateTrail"},
		{"ReadOnly", "False", ""},
		{"Username", "bob", "ListStoredQueries"},
		{"AccessKeyId", "TCSIMBOB", "ListTrails"},
		{"AccessKeyId", "TCSIM", ""},
	} {
		if got := eventNames(lookup(h, attribute(c.key, c.value))); got != c.want {
			t.Errorf("%s=%s: got %q, want %q", c.key, c.value, got, c.want)
		}
	}
	// ReadOnly=true also lists the lookups made above, all read-only.
	for _, event := range lookup(h, attribute("ReadOnly", "true")) {
		if event["EventName"] == "CreateTrail" {
			t.Fatal("ReadOnly=true returned a write event")
		}
	}
	rows := eventRows(t, h.db)
	for name, input := range map[string]map[string]any{
		"two attributes": {"LookupAttributes": []any{map[string]any{"AttributeKey": "EventName", "AttributeValue": "a"}, map[string]any{"AttributeKey": "Username", "AttributeValue": "b"}}},
		"resource type":  attribute("ResourceType", "AWS::CloudTrail::Trail"),
		"resource name":  attribute("ResourceName", "audit"),
		"weighted value": attribute("EventName", strings.Repeat("_", 1001)),
	} {
		expect(t, h.json1("cloudtrail", "LookupEvents", input), 400, "InvalidLookupAttributesException")
		rows++
		if eventRows(t, h.db) != rows {
			t.Fatalf("%s: refused lookup not recorded exactly once", name)
		}
	}
	expect(t, h.json1("cloudtrail", "LookupEvents", attribute("EventName", strings.Repeat("_", 1000))), 200, "")
	expect(t, h.json1("cloudtrail", "LookupEvents", attribute("EventName", strings.Repeat("a", 2000))), 200, "")
	expect(t, h.json1("cloudtrail", "LookupEvents", attribute("EventName", strings.Repeat("a", 2001))), 400, "InvalidLookupAttributesException")
	expect(t, h.json1("cloudtrail", "LookupEvents", attribute("EventName", "")), 400, "InvalidLookupAttributesException")
	expect(t, h.json1("cloudtrail", "LookupEvents", attribute("Unknown", "a")), 400, "InvalidLookupAttributesException")
	expect(t, h.json1("cloudtrail", "LookupEvents", map[string]any{"LookupAttributes": []any{map[string]any{"AttributeKey": "EventName"}}}), 400, "InvalidLookupAttributesException")
	expect(t, h.json1("cloudtrail", "LookupEvents", map[string]any{"EventCategory": "management"}), 400, "InvalidEventCategoryException")
	expect(t, h.json1("cloudtrail", "LookupEvents", map[string]any{"MaxResults": "ten"}), 400, "InvalidMaxResultsException")
	expect(t, h.json1("cloudtrail", "LookupEvents", map[string]any{"MaxResults": 1.5}), 400, "InvalidMaxResultsException")
	// A member the reference names no exception for keeps the common validation error.
	for _, input := range []map[string]any{{"NextToken": 5}, {"MaxResults": 10, "StartTime": "soon"}, {"EventCategory": "insight", "Bogus": 1},
		{"LookupAttributes": []any{map[string]any{"AttributeKey": "EventName", "AttributeValue": "a"}}, "EndTime": "later"}} {
		if r := h.json1("cloudtrail", "LookupEvents", input); r.status != 400 || strings.HasPrefix(r.code(), "Invalid") {
			t.Fatalf("%v: %d %s", input, r.status, r.raw)
		}
	}
	if got := lookup(h, map[string]any{"EventCategory": "insight"}); len(got) != 0 {
		t.Fatalf("insight lookup returned management events: %s", eventNames(got))
	}
	for value, want := range map[string]int{"a_b": 4, "a b,c\nd": 10, "plain": 5, "": 0} {
		if got := lookupAttributeWeight(value); got != want {
			t.Errorf("weight of %q is %d, want %d", value, got, want)
		}
	}
}

func TestCloudTrailLookupTimeRangeAndRetentionFollowTheEngineClock(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	start := time.Date(2026, 11, 6, 12, 0, 0, 250_000_000, time.UTC)
	h.now = start
	for i := 0; i < 4; i++ {
		expect(t, h.json1("cloudtrail", "ListTrails", map[string]any{}), 200, "")
		h.now = h.now.Add(time.Second)
	}
	// Events are at 12:00:00, :01, :02 and :03 (whole seconds).
	second := func(n int) float64 { return float64(start.Truncate(time.Second).Unix() + int64(n)) }
	count := func(input map[string]any) int {
		t.Helper()
		n := 0
		for _, event := range lookup(h, input) {
			if event["EventName"] == "ListTrails" {
				n++
			}
		}
		return n
	}
	for _, c := range []struct {
		name  string
		input map[string]any
		want  int
	}{
		{"start inclusive", map[string]any{"StartTime": second(1)}, 3},
		{"start after a fraction", map[string]any{"StartTime": second(1) + 0.001}, 2},
		{"end inclusive", map[string]any{"EndTime": second(1)}, 2},
		{"end with a fraction", map[string]any{"EndTime": second(1) + 0.999}, 2},
		{"one second", map[string]any{"StartTime": second(2), "EndTime": second(2)}, 1},
		{"own event time", map[string]any{"StartTime": second(3), "EndTime": second(3)}, 1},
	} {
		if got := count(c.input); got != c.want {
			t.Errorf("%s: %d events, want %d", c.name, got, c.want)
		}
	}
	expect(t, h.json1("cloudtrail", "LookupEvents", map[string]any{"StartTime": second(2), "EndTime": second(1)}), 400, "InvalidTimeRangeException")

	// 90 days after the second event, the first two are outside the window on
	// read even though nothing removed them yet.
	stored := eventRows(t, h.db)
	h.now = start.Truncate(time.Second).Add(time.Second + cloudTrailRetention + time.Second)
	inside := 0
	r := h.json1("cloudtrail", "LookupEvents", map[string]any{})
	for _, item := range r.body["Events"].([]any) {
		event := item.(map[string]any)
		if event["EventName"] == "ListTrails" {
			inside++
		}
	}
	if inside != 2 {
		t.Fatalf("%d of the four events are inside the window, want 2: %s", inside, r.raw)
	}
	// Expired rows are removed by the periodic pruning, not by every request.
	expired := func() int {
		t.Helper()
		var n int
		if err := h.db.QueryRow("SELECT count(*) FROM aws_cloudtrail_events WHERE event_s<?", h.now.Add(-cloudTrailRetention).Unix()).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if expired() != 2 || eventRows(t, h.db) != stored+1 {
		t.Fatalf("one request pruned the history: %d expired rows of %d", expired(), eventRows(t, h.db))
	}
	requests := 0
	for ; expired() != 0 && requests < cloudTrailPruneInterval; requests++ {
		expect(t, trailCall(h, "us-east-1", "TCSIMEXAMPLE", "GetEventSelectors", map[string]any{"TrailName": "none"}), 501, "")
		expect(t, h.json1("cloudtrail", "ListTrails", map[string]any{}), 200, "")
	}
	if expired() != 0 || requests < 2 {
		t.Fatalf("%d expired rows after %d more requests", expired(), requests)
	}
}

func TestCloudTrailRetentionBoundaryIsInclusive(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	start := time.Date(2026, 11, 6, 12, 0, 0, 250_000_000, time.UTC)
	h.now = start
	expect(t, h.json1("cloudtrail", "ListTrails", map[string]any{}), 200, "")
	listed := func() int {
		t.Helper()
		n := 0
		for _, event := range lookup(h, map[string]any{}) {
			if event["EventName"] == "ListTrails" {
				n++
			}
		}
		return n
	}
	// An event exactly 90 days old is still returned; a second later it is not.
	h.now = start.Truncate(time.Second).Add(cloudTrailRetention)
	if got := listed(); got != 1 {
		t.Fatalf("at the boundary %d events, want 1", got)
	}
	h.now = h.now.Add(time.Second)
	if got := listed(); got != 0 {
		t.Fatalf("one second past the boundary %d events", got)
	}
	// Well past a second and third window nothing of the first period is left.
	h.now = h.now.Add(3 * cloudTrailRetention)
	if got := listed(); got != 0 {
		t.Fatalf("after three more periods %d events", got)
	}
}

func TestCloudTrailLookupPagesAreBoundToTheirParameters(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	// 120 events, three per second, so pages split inside a second.
	inject(t, h.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<120)
		INSERT INTO aws_cloudtrail_events(region,event_id,event_s,source,name,read_only,username,access_key,record)
		SELECT 'us-east-1','id-'||i,1793966400+i/3,'cloudtrail.amazonaws.com','ListTrails','true','simulator-admin','','{}' FROM n`)
	attribute := map[string]any{"AttributeKey": "EventName", "AttributeValue": "ListTrails"}
	input := map[string]any{"LookupAttributes": []any{attribute}}
	seen := map[string]bool{}
	sizes := []int{}
	var order []string
	token := ""
	for page := 0; page < 10; page++ {
		request := map[string]any{"LookupAttributes": []any{attribute}}
		if token != "" {
			request["NextToken"] = token
		}
		if page == 1 {
			// An explicit default can continue an implicit default, and vice versa.
			request["MaxResults"] = cloudTrailPageSize
		}
		r := h.json1("cloudtrail", "LookupEvents", request)
		expect(t, r, 200, "")
		events := r.body["Events"].([]any)
		sizes = append(sizes, len(events))
		for _, item := range events {
			id := str(item.(map[string]any)["EventId"])
			if seen[id] {
				t.Fatalf("event %s listed twice", id)
			}
			seen[id] = true
			order = append(order, id)
		}
		token = str(r.body["NextToken"])
		if token == "" {
			break
		}
	}
	if fmt.Sprint(sizes) != "[50 50 20]" || len(seen) != 120 || order[0] != "id-120" || order[119] != "id-1" {
		t.Fatalf("pages %v, %d events, first %s last %s", sizes, len(seen), order[0], order[len(order)-1])
	}
	first := h.json1("cloudtrail", "LookupEvents", map[string]any{"LookupAttributes": []any{attribute}, "MaxResults": 7})
	if n := len(first.body["Events"].([]any)); n != 7 {
		t.Fatalf("MaxResults 7 returned %d", n)
	}
	token = str(first.body["NextToken"])
	input["NextToken"] = token
	input["MaxResults"] = 7
	second := h.json1("cloudtrail", "LookupEvents", input)
	expect(t, second, 200, "")
	if id := str(second.body["Events"].([]any)[0].(map[string]any)["EventId"]); id != "id-113" {
		t.Fatalf("second page starts at %s", id)
	}
	expect(t, h.json1("cloudtrail", "LookupEvents", map[string]any{"NextToken": token, "LookupAttributes": []any{attribute}, "MaxResults": 8}), 400, "InvalidNextTokenException")
	expect(t, h.json1("cloudtrail", "LookupEvents", map[string]any{"NextToken": token, "LookupAttributes": []any{attribute}}), 400, "InvalidNextTokenException")
	for name, request := range map[string]map[string]any{
		"no attribute":    {"NextToken": token},
		"other attribute": {"NextToken": token, "LookupAttributes": []any{map[string]any{"AttributeKey": "EventName", "AttributeValue": "GetTrail"}}},
		"other start":     {"NextToken": token, "LookupAttributes": []any{attribute}, "StartTime": 1793966400},
		"other end":       {"NextToken": token, "LookupAttributes": []any{attribute}, "EndTime": 1793966500},
		"other category":  {"NextToken": token, "LookupAttributes": []any{attribute}, "EventCategory": "insight"},
		"garbage":         {"NextToken": "zz", "LookupAttributes": []any{attribute}},
		"altered":         {"NextToken": token[:47] + "g", "LookupAttributes": []any{attribute}},
		"negative":        {"NextToken": token[:16] + "-000000000000001" + token[32:], "LookupAttributes": []any{attribute}},
		"signed sequence": {"NextToken": token[:32] + "+000000000000001", "LookupAttributes": []any{attribute}},
	} {
		request["MaxResults"] = 7
		if r := h.json1("cloudtrail", "LookupEvents", request); r.status != 400 || r.code() != "InvalidNextTokenException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if r := trailCall(h, "ap-northeast-1", "TCSIMEXAMPLE", "LookupEvents", input); r.code() != "InvalidNextTokenException" {
		t.Fatalf("token accepted in another Region: %s", r.raw)
	}
}

func TestCloudTrailEventsAreIsolatedByRegionAndBounded(t *testing.T) {
	h := newTrailHarness(t, cloudTrail, globalAccelerator)
	h.faults = nil // The test counts what its doubles are asked.
	// Global Accelerator answers only requests signed for us-west-2; the event
	// of a global service is still recorded in us-east-1.
	gaServeWest(h, cloudTrail, globalAccelerator)
	expect(t, trailCall(h, "ap-northeast-1", "TCSIMEXAMPLE", "ListTrails", map[string]any{}), 200, "")
	expect(t, gaIn(h, gaRegion, "ListAccelerators", map[string]any{}), 200, "")
	tokyo := trailCall(h, "ap-northeast-1", "TCSIMEXAMPLE", "LookupEvents", map[string]any{})
	expect(t, tokyo, 200, "")
	if events := tokyo.body["Events"].([]any); len(events) != 1 || !strings.Contains(str(events[0].(map[string]any)["CloudTrailEvent"]), `"awsRegion":"ap-northeast-1"`) {
		t.Fatalf("ap-northeast-1 %s", tokyo.raw)
	}
	virginia := lookup(h, map[string]any{})
	if eventNames(virginia) != "ListAccelerators" || virginia[0]["EventSource"] != "globalaccelerator.amazonaws.com" || !strings.Contains(str(virginia[0]["CloudTrailEvent"]), `"awsRegion":"us-east-1"`) {
		t.Fatalf("us-east-1 %v", virginia)
	}

	// The per-Region bound is enforced on the first event this engine stores
	// in a Region and every cloudTrailPruneInterval stored events after it, and
	// removes the Region's oldest events only.
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_cloudtrail_events(region,event_id,event_s,source,name,read_only,username,access_key,record)
		SELECT 'us-east-1','bulk-'||i,%d,'cloudtrail.amazonaws.com','ListTrails','true','simulator-admin','','{}' FROM n`, cloudTrailEventLimit, h.now.Unix()))
	counts := func() (east, tokyoRows, old int) {
		t.Helper()
		if err := h.db.QueryRow(`SELECT (SELECT count(*) FROM aws_cloudtrail_events WHERE region='us-east-1'),
			(SELECT count(*) FROM aws_cloudtrail_events WHERE region='ap-northeast-1'),
			(SELECT count(*) FROM aws_cloudtrail_events WHERE name IN ('ListAccelerators','LookupEvents') AND region='us-east-1' OR event_id='bulk-1')`).Scan(&east, &tokyoRows, &old); err != nil {
			t.Fatal(err)
		}
		return
	}
	// This engine has stored two us-east-1 events so far, and the first one
	// pruned; the next 254 only insert. The rows injected above were not
	// stored by this engine, so the Region now holds one more than the bound.
	for i := 0; i < cloudTrailPruneInterval-2; i++ {
		expect(t, h.json1("cloudtrail", "ListTrails", map[string]any{}), 200, "")
	}
	if east, _, old := counts(); east != cloudTrailEventLimit+cloudTrailPruneInterval || old != 3 {
		t.Fatalf("pruned before the interval: us-east-1 %d, oldest kept %d", east, old)
	}
	expect(t, h.json1("cloudtrail", "ListTrails", map[string]any{}), 200, "")
	if east, tokyoRows, old := counts(); east != cloudTrailEventLimit || tokyoRows != 2 || old != 0 {
		t.Fatalf("us-east-1 %d, ap-northeast-1 %d, oldest kept %d", east, tokyoRows, old)
	}
	var newest string
	if err := h.db.QueryRow("SELECT name FROM aws_cloudtrail_events WHERE region='us-east-1' ORDER BY seq DESC LIMIT 1").Scan(&newest); err != nil || newest != "ListTrails" {
		t.Fatalf("newest %q %v", newest, err)
	}
}

// The count of events since the last pruning lives in memory: a restarted
// engine prunes on the first event it stores in a Region, so restarts never
// let the history grow past the bound plus one interval.
func TestCloudTrailPrunesOnTheFirstEventAfterARestart(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	h.faults = nil // The test counts what its doubles are asked.
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_cloudtrail_events(region,event_id,event_s,source,name,read_only,username,access_key,record)
		SELECT 'us-east-1','bulk-'||i,%d,'cloudtrail.amazonaws.com','ListTrails','true','simulator-admin','','{}' FROM n`, cloudTrailEventLimit+1, h.now.Unix()))
	for restart := 0; restart < 4; restart++ {
		restarted, err := New(h.db, h.engine.cfg, []*Service{cloudTrail})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = restarted
		expect(t, h.json1("cloudtrail", "ListTrails", map[string]any{}), 200, "")
		if rows := eventRows(t, h.db); rows != cloudTrailEventLimit {
			t.Fatalf("restart %d: %d events after the first stored one, want %d", restart, rows, cloudTrailEventLimit)
		}
		for i := 0; i < 200; i++ {
			expect(t, h.json1("cloudtrail", "ListTrails", map[string]any{}), 200, "")
		}
		if rows := eventRows(t, h.db); rows != cloudTrailEventLimit+200 {
			t.Fatalf("restart %d: %d events, want %d", restart, rows, cloudTrailEventLimit+200)
		}
	}
}

func TestCloudTrailRetriesPruningAfterFailedWrites(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	db := newFaultDB(t)
	engine, err := New(db.DB, h.engine.cfg, []*Service{cloudTrail})
	if err != nil {
		t.Fatal(err)
	}
	h.engine, h.db = engine, db.DB
	const full = cloudTrailEventLimit + cloudTrailPruneInterval - 1
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_cloudtrail_events(region,event_id,event_s,source,name,read_only,username,access_key,record)
		SELECT 'us-east-1','bulk-'||i,%d,'cloudtrail.amazonaws.com','ListTrails','true','simulator-admin','','{}' FROM n`, full, h.now.Unix()))

	// A resolved validation refusal executes no SQL outside the audit write.
	// Even if storage fails, the client must receive the original response.
	call := func() {
		t.Helper()
		expect(t, h.json1("cloudtrail", "LookupEvents", map[string]any{"MaxResults": 0}), 400, "InvalidMaxResultsException")
	}
	for i, stage := range []string{"begin", "insert", "expire", "bound", "commit"} {
		db.arm(int64(i + 1))
		call()
		db.disarm()
		if rows := eventRows(t, h.db); rows != full {
			t.Fatalf("failed %s left %d events, want %d", stage, rows, full)
		}
	}
	call()
	if rows := eventRows(t, h.db); rows != cloudTrailEventLimit {
		t.Fatalf("first successful write after rollback left %d events", rows)
	}

	// A failed ordinary insert does not consume an interval slot.
	db.arm(1)
	call()
	db.disarm()
	for i := 1; i < cloudTrailPruneInterval; i++ {
		call()
	}
	if rows := eventRows(t, h.db); rows != full {
		t.Fatalf("pruned early after a failed insert: %d events", rows)
	}
	// A failed periodic pruning must also be retried on the next write.
	db.arm(5)
	call()
	db.disarm()
	if rows := eventRows(t, h.db); rows != full {
		t.Fatalf("failed periodic commit left %d events", rows)
	}
	call()
	if rows := eventRows(t, h.db); rows != cloudTrailEventLimit {
		t.Fatalf("periodic pruning was not retried: %d events", rows)
	}
}

// The pruning statements must be answered from indexes: a plan that sorts or
// scans the history would make every pruning cost grow with its size.
func TestCloudTrailPruningUsesIndexes(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	plan := func(statement string, args ...any) string {
		t.Helper()
		rows, err := h.db.Query("EXPLAIN QUERY PLAN "+statement, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			out = append(out, detail)
		}
		return strings.Join(out, "; ")
	}
	bound := plan(cloudTrailPruneBound, "us-east-1", "us-east-1", cloudTrailEventLimit)
	if strings.Contains(bound, "TEMP B-TREE") || strings.Contains(bound, "SCAN") || strings.Count(bound, "aws_cloudtrail_events_recorded") != 2 {
		t.Fatalf("bound pruning plan: %s", bound)
	}
	expired := plan(cloudTrailPruneExpired, "us-east-1", 0)
	if strings.Contains(expired, "TEMP B-TREE") || strings.Contains(expired, "SCAN") || !strings.Contains(expired, "USING") {
		t.Fatalf("retention pruning plan: %s", expired)
	}
	insert := plan(cloudTrailInsert, "us-east-1", "id", 0, "s", "n", "true", "u", "", "{}", "[]")
	if strings.Contains(insert, "SCAN") || strings.Contains(insert, "SEARCH") {
		t.Fatalf("insert plan reads the history: %s", insert)
	}
}

func TestCloudTrailLookupAuthorizationPrecedesDisclosure(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	expect(t, h.json1("cloudtrail", "ListTrails", map[string]any{}), 200, "")
	h.policy.calls = nil
	expect(t, h.json1("cloudtrail", "LookupEvents", map[string]any{}), 200, "")
	if fmt.Sprint(h.policy.calls) != "[simulator-admin cloudtrail:LookupEvents *]" {
		t.Fatalf("authorization calls %v", h.policy.calls)
	}
	h.policy.deny["cloudtrail:LookupEvents"] = true
	denied := h.json1("cloudtrail", "LookupEvents", map[string]any{})
	expect(t, denied, 403, "AccessDeniedException")
	if strings.Contains(denied.raw, "Events") || denied.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
		t.Fatalf("denied lookup %s", denied.raw)
	}
	// A bad token is not examined for a denied caller.
	expect(t, h.json1("cloudtrail", "LookupEvents", map[string]any{"NextToken": "zz"}), 403, "AccessDeniedException")
	h.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
	implicit := h.json1("cloudtrail", "LookupEvents", map[string]any{})
	expect(t, implicit, 403, "AccessDeniedException")
	if implicit.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" {
		t.Fatalf("decision %v", implicit.header)
	}
	h.engine.cfg.Authorize = h.policy.authorize
	delete(h.policy.deny, "cloudtrail:LookupEvents")
	// The denied lookups are themselves audit events with the returned error.
	events := lookup(h, map[string]any{})
	if !strings.Contains(str(events[0]["CloudTrailEvent"]), `"errorCode":"AccessDeniedException"`) || !strings.Contains(str(events[0]["CloudTrailEvent"]), "implicitDeny") {
		t.Fatalf("denied event %v", events[0])
	}
}

func TestCloudTrailLoggingStateLifecycle(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	created := h.json1("cloudtrail", "CreateTrail", map[string]any{"Name": "audit", "S3BucketName": "logs"})
	expect(t, created, 200, "")
	arn := str(created.body["TrailARN"])
	status := h.json1("cloudtrail", "GetTrailStatus", map[string]any{"Name": "audit"})
	expect(t, status, 200, "")
	if len(status.body) != 1 || status.body["IsLogging"] != false {
		t.Fatalf("new trail status %s", status.raw)
	}
	started := h.json1("cloudtrail", "StartLogging", map[string]any{"Name": "audit"})
	expect(t, started, 200, "")
	if len(started.body) != 0 {
		t.Fatalf("StartLogging output %s", started.raw)
	}
	status = h.json1("cloudtrail", "GetTrailStatus", map[string]any{"Name": arn})
	if status.body["IsLogging"] != true || fmt.Sprint(status.body["StartLoggingTime"]) != "1793966400.123" || len(status.body) != 2 {
		t.Fatalf("started status %s", status.raw)
	}
	// UpdateTrail keeps the logging state and GetTrail does not show it.
	expect(t, h.json1("cloudtrail", "UpdateTrail", map[string]any{"Name": "audit", "S3KeyPrefix": "p"}), 200, "")
	trail := h.json1("cloudtrail", "GetTrail", map[string]any{"Name": "audit"})
	if strings.Contains(trail.raw, "Logging") || trail.body["Trail"].(map[string]any)["S3KeyPrefix"] != "p" {
		t.Fatalf("trail %s", trail.raw)
	}
	h.now = h.now.Add(90 * time.Second)
	expect(t, h.json1("cloudtrail", "StopLogging", map[string]any{"Name": arn}), 200, "")
	status = h.json1("cloudtrail", "GetTrailStatus", map[string]any{"Name": "audit"})
	if status.body["IsLogging"] != false || fmt.Sprint(status.body["StartLoggingTime"]) != "1793966400.123" || fmt.Sprint(status.body["StopLoggingTime"]) != "1793966490.123" {
		t.Fatalf("stopped status %s", status.raw)
	}
	// Both calls are idempotent and record the latest time.
	h.now = h.now.Add(time.Second)
	expect(t, h.json1("cloudtrail", "StopLogging", map[string]any{"Name": "audit"}), 200, "")
	expect(t, h.json1("cloudtrail", "StartLogging", map[string]any{"Name": "audit"}), 200, "")
	expect(t, h.json1("cloudtrail", "StartLogging", map[string]any{"Name": "audit"}), 200, "")
	status = h.json1("cloudtrail", "GetTrailStatus", map[string]any{"Name": "audit"})
	if status.body["IsLogging"] != true || fmt.Sprint(status.body["StartLoggingTime"]) != "1793966491.123" || fmt.Sprint(status.body["StopLoggingTime"]) != "1793966491.123" {
		t.Fatalf("restarted status %s", status.raw)
	}

	// The state survives a restart, and so does the event history.
	events := len(lookup(h, map[string]any{}))
	restarted, err := New(h.db, h.engine.cfg, []*Service{cloudTrail})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	status = h.json1("cloudtrail", "GetTrailStatus", map[string]any{"Name": "audit"})
	if status.body["IsLogging"] != true || fmt.Sprint(status.body["StopLoggingTime"]) != "1793966491.123" {
		t.Fatalf("status after restart %s", status.raw)
	}
	if after := lookup(h, map[string]any{}); len(after) != events+2 || after[len(after)-1]["EventName"] != "CreateTrail" {
		t.Fatalf("history after restart: %d events, had %d", len(after), events)
	}

	// Another Region has neither the trail nor its state.
	for _, op := range []string{"GetTrailStatus", "StartLogging", "StopLogging"} {
		expect(t, trailCall(h, "ap-northeast-1", "TCSIMEXAMPLE", op, map[string]any{"Name": "audit"}), 400, "TrailNotFoundException")
		expect(t, trailCall(h, "ap-northeast-1", "TCSIMEXAMPLE", op, map[string]any{"Name": arn}), 400, "TrailNotFoundException")
	}
	expect(t, h.json1("cloudtrail", "DeleteTrail", map[string]any{"Name": "audit"}), 200, "")
	expect(t, h.json1("cloudtrail", "GetTrailStatus", map[string]any{"Name": "audit"}), 400, "TrailNotFoundException")
	// A new trail of the same name starts without the old state.
	expect(t, h.json1("cloudtrail", "CreateTrail", map[string]any{"Name": "audit", "S3BucketName": "logs"}), 200, "")
	status = h.json1("cloudtrail", "GetTrailStatus", map[string]any{"Name": "audit"})
	if len(status.body) != 1 || status.body["IsLogging"] != false {
		t.Fatalf("recreated trail status %s", status.raw)
	}
}

func TestCloudTrailLoggingRefusalsChangeNothing(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	expect(t, h.json1("cloudtrail", "CreateTrail", map[string]any{"Name": "audit", "S3BucketName": "logs"}), 200, "")
	arn := "arn:aws:cloudtrail:us-east-1:000000000000:trail/audit"
	snapshot := func() string {
		var document string
		if err := h.db.QueryRow("SELECT document||generation FROM aws_catalog_resources WHERE arn=?", arn).Scan(&document); err != nil {
			t.Fatal(err)
		}
		return document
	}
	before := snapshot()
	for _, op := range []string{"StartLogging", "StopLogging", "GetTrailStatus"} {
		for name, c := range map[string]struct{ value, code string }{
			"missing trail":      {"other", "TrailNotFoundException"},
			"missing ARN":        {"arn:aws:cloudtrail:us-east-1:000000000000:trail/other", "TrailNotFoundException"},
			"short name":         {"ab", "InvalidTrailNameException"},
			"name with a space":  {"my trail", "InvalidTrailNameException"},
			"adjacent symbols":   {"my-_trail", "InvalidTrailNameException"},
			"other service ARN":  {"arn:aws:s3:us-east-1:000000000000:trail/audit", "CloudTrailARNInvalidException"},
			"other partition":    {"arn:aws-cn:cloudtrail:us-east-1:000000000000:trail/audit", "CloudTrailARNInvalidException"},
			"other account":      {"arn:aws:cloudtrail:us-east-1:111111111111:trail/audit", "CloudTrailARNInvalidException"},
			"no Region":          {"arn:aws:cloudtrail::000000000000:trail/audit", "CloudTrailARNInvalidException"},
			"other resource":     {"arn:aws:cloudtrail:us-east-1:000000000000:channel/audit", "CloudTrailARNInvalidException"},
			"extra ARN part":     {"arn:aws:cloudtrail:us-east-1:000000000000:trail/audit:x", "CloudTrailARNInvalidException"},
			"bad name in an ARN": {"arn:aws:cloudtrail:us-east-1:000000000000:trail/a", "CloudTrailARNInvalidException"},
		} {
			if r := h.json1("cloudtrail", op, map[string]any{"Name": c.value}); r.status != 400 || r.code() != c.code {
				t.Errorf("%s %s: %d %s", op, name, r.status, r.raw)
			}
		}
		expect(t, h.json1("cloudtrail", op, map[string]any{}), 400, "")
		// Authorization names exactly the trail ARN, also for a trail that does not exist.
		h.policy.calls = nil
		expect(t, h.json1("cloudtrail", op, map[string]any{"Name": "audit"}), 200, "")
		if fmt.Sprint(h.policy.calls) != "[simulator-admin cloudtrail:"+op+" "+arn+"]" {
			t.Fatalf("%s authorization calls %v", op, h.policy.calls)
		}
		expect(t, h.json1("cloudtrail", "StopLogging", map[string]any{"Name": "audit"}), 200, "")
		before = snapshot()
		h.policy.deny["cloudtrail:"+op] = true
		expect(t, h.json1("cloudtrail", op, map[string]any{"Name": "audit"}), 403, "AccessDeniedException")
		expect(t, h.json1("cloudtrail", op, map[string]any{"Name": "other"}), 403, "AccessDeniedException")
		delete(h.policy.deny, "cloudtrail:"+op)
		h.policy.deny["cloudtrail:"+op+" "+arn] = true
		expect(t, h.json1("cloudtrail", op, map[string]any{"Name": arn}), 403, "AccessDeniedException")
		expect(t, h.json1("cloudtrail", op, map[string]any{"Name": "other"}), 400, "TrailNotFoundException")
		delete(h.policy.deny, "cloudtrail:"+op+" "+arn)
		h.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
		implicit := h.json1("cloudtrail", op, map[string]any{"Name": "audit"})
		expect(t, implicit, 403, "AccessDeniedException")
		if implicit.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" {
			t.Fatalf("decision %v", implicit.header)
		}
		h.engine.cfg.Authorize = h.policy.authorize
		if after := snapshot(); after != before {
			t.Fatalf("%s refusals changed the trail:\n%s\n%s", op, before, after)
		}
	}
}

func TestCloudTrailConcurrentLoggingCallsAllSucceed(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	h.faults = nil // Requests run at the same time.
	expect(t, h.json1("cloudtrail", "CreateTrail", map[string]any{"Name": "audit", "S3BucketName": "logs"}), 200, "")
	before := eventRows(t, h.db)
	var wg sync.WaitGroup
	statuses := make([]int, 24)
	for i := range statuses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			op := "StartLogging"
			if i%2 == 1 {
				op = "StopLogging"
			}
			b := h.binding("cloudtrail")
			req := httptest.NewRequest("POST", "/", strings.NewReader(`{"Name":"audit"}`))
			req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
			recorder := httptest.NewRecorder()
			h.engine.ServeHTTP(recorder, req)
			statuses[i] = recorder.Code
		}()
	}
	wg.Wait()
	for i, status := range statuses {
		if status != 200 {
			t.Fatalf("call %d answered %d", i, status)
		}
	}
	if got := eventRows(t, h.db); got != before+len(statuses) {
		t.Fatalf("%d events for %d concurrent calls", got-before, len(statuses))
	}
	status := h.json1("cloudtrail", "GetTrailStatus", map[string]any{"Name": "audit"})
	if status.body["StartLoggingTime"] == nil || status.body["StopLoggingTime"] == nil {
		t.Fatalf("status %s", status.raw)
	}
}

func TestCloudTrailTrailsStoredByThePreviousReleaseStillWork(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	// A row exactly as the previous release stored it: no logging members.
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES
		('cloudtrail','us-east-1','trail','','old','old','arn:aws:cloudtrail:us-east-1:000000000000:trail/old',
		'{"HasCustomEventSelectors":false,"HasInsightSelectors":false,"HomeRegion":"us-east-1","IsMultiRegionTrail":false,"IsOrganizationTrail":false,"LogFileValidationEnabled":false,"Name":"old","S3BucketName":"logs","TrailARN":"arn:aws:cloudtrail:us-east-1:000000000000:trail/old"}',
		'{"team":"a"}',1,1)`, "UPDATE aws_catalog_sequence SET next=2")
	restarted, err := New(h.db, h.engine.cfg, []*Service{cloudTrail})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	status := h.json1("cloudtrail", "GetTrailStatus", map[string]any{"Name": "old"})
	expect(t, status, 200, "")
	if len(status.body) != 1 || status.body["IsLogging"] != false {
		t.Fatalf("old trail status %s", status.raw)
	}
	expect(t, h.json1("cloudtrail", "StartLogging", map[string]any{"Name": "old"}), 200, "")
	status = h.json1("cloudtrail", "GetTrailStatus", map[string]any{"Name": "old"})
	if status.body["IsLogging"] != true {
		t.Fatalf("old trail after StartLogging %s", status.raw)
	}
	var tags string
	if err := h.db.QueryRow("SELECT tags FROM aws_catalog_resources WHERE id='old'").Scan(&tags); err != nil || tags != `{"team":"a"}` {
		t.Fatalf("tags %s %v", tags, err)
	}
}

func TestCloudTrailCorruptEventRecordIsReportedAndKept(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	inject(t, h.db, `INSERT INTO aws_cloudtrail_events(region,event_id,event_s,source,name,read_only,username,access_key,record)
		VALUES('us-east-1','broken',1793966400,'cloudtrail.amazonaws.com','ListTrails','true','simulator-admin','','{')`)
	if r := h.json1("cloudtrail", "LookupEvents", map[string]any{}); r.status != 500 {
		t.Fatalf("corrupt record %d %s", r.status, r.raw)
	}
	var record string
	if err := h.db.QueryRow("SELECT record FROM aws_cloudtrail_events WHERE event_id='broken'").Scan(&record); err != nil || record != "{" {
		t.Fatalf("record %q %v", record, err)
	}
}

func TestCloudTrailStartLoggingStorageFaultsAreAtomic(t *testing.T) {
	sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
		h := newHarnessOn(t, db)
		h.engine.cfg.CloudTrailEventHistory = true
		engine, err := New(db, h.engine.cfg, []*Service{cloudTrail})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
		expect(t, h.json1("cloudtrail", "CreateTrail", map[string]any{"Name": "audit", "S3BucketName": "logs"}), 200, "")
		return func(context.Context) error {
			if r := h.json1("cloudtrail", "StartLogging", map[string]any{"Name": "audit"}); r.status != 200 {
				return fmt.Errorf("%d %s", r.status, r.raw)
			}
			return nil
		}
	})
}

func TestCloudTrailEventOutcomeComesFromEveryErrorWriter(t *testing.T) {
	if clipped := cloudTrailClip(strings.Repeat("a", 1023) + "é"); len(clipped) != 1023 {
		t.Fatalf("clipped to %d bytes", len(clipped))
	}
	if clipped := cloudTrailClip(strings.Repeat("a", 1024)); len(clipped) != 1024 {
		t.Fatalf("clipped to %d bytes", len(clipped))
	}

	// A Query protocol service records the code of its XML error envelope.
	h := newTrailHarness(t, cloudTrail, rds)
	expectQuery(t, h.query("DescribeDBSubnetGroups", "DBSubnetGroupName", "missing"), 404, "DBSubnetGroupNotFoundFault")
	events := lookup(h, map[string]any{})
	if eventNames(events) != "DescribeDBSubnetGroups" || events[0]["EventSource"] != "rds.amazonaws.com" || !strings.Contains(str(events[0]["CloudTrailEvent"]), `"errorCode":"DBSubnetGroupNotFoundFault"`) ||
		!strings.Contains(str(events[0]["CloudTrailEvent"]), `"errorMessage":"`) {
		t.Fatalf("query event %v", events)
	}
	// A service-specific error envelope sets only the error type header: the
	// event has that code and no message.
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("POST", "/", nil)
	writer, done := h.engine.audited(recorder, request, h.binding("cloudtrail"), &Op{Name: "GetTrail", Kind: Read}, "us-east-1", "simulator-admin")
	writer.Header().Set("X-Amzn-ErrorType", "SpecificException")
	writer.WriteHeader(http.StatusConflict)
	done()
	// The event is stored when the status line is written, before the handler
	// ends, and a second status or the end of the handler stores nothing more.
	before := eventRows(t, h.db)
	early, finishEarly := h.engine.audited(httptest.NewRecorder(), request, h.binding("cloudtrail"), &Op{Name: "UpdateTrail", Kind: Update}, "us-east-1", "simulator-admin")
	early.WriteHeader(http.StatusOK)
	if eventRows(t, h.db) != before+1 {
		t.Fatal("the event was not stored when the status line was written")
	}
	early.WriteHeader(http.StatusBadRequest)
	finishEarly()
	if eventRows(t, h.db) != before+1 {
		t.Fatal("one request stored more than one event")
	}
	// A handler that panics stores no event and the panic continues.
	func() {
		defer func() {
			if recover() != "handler failed" {
				t.Fatal("the panic did not continue")
			}
		}()
		_, finishPanic := h.engine.audited(httptest.NewRecorder(), request, h.binding("cloudtrail"), &Op{Name: "CreateTrail", Kind: Create}, "us-east-1", "simulator-admin")
		defer finishPanic()
		panic("handler failed")
	}()
	if eventRows(t, h.db) != before+1 {
		t.Fatal("a panicking handler stored an event")
	}
	// A long message from the common error writer is clipped to 1 KB.
	long, end := h.engine.audited(httptest.NewRecorder(), request, h.binding("cloudtrail"), &Op{Name: "DeleteTrail", Kind: Delete}, "us-east-1", "simulator-admin")
	writeError(long, h.binding("cloudtrail").model, "TrailNotFoundException", 400, strings.Repeat("m", 3000))
	end()
	var clipped string
	if err := h.db.QueryRow("SELECT json_extract(record,'$.errorMessage') FROM aws_cloudtrail_events WHERE name='DeleteTrail'").Scan(&clipped); err != nil || clipped != strings.Repeat("m", 1024) {
		t.Fatalf("stored message has %d bytes, %v", len(clipped), err)
	}
	// A handler that ends without writing a status is recorded as a success.
	silent, finish := h.engine.audited(httptest.NewRecorder(), request, h.binding("cloudtrail"), &Op{Name: "ListTrails", Kind: List}, "us-east-1", "simulator-admin")
	_ = silent
	finish()
	events = lookup(h, map[string]any{})
	specific, quiet := str(events[3]["CloudTrailEvent"]), str(events[0]["CloudTrailEvent"])
	if eventNames(events) != "ListTrails,DeleteTrail,UpdateTrail,GetTrail,LookupEvents,DescribeDBSubnetGroups" || !strings.Contains(specific, `"errorCode":"SpecificException"`) || strings.Contains(specific, "errorMessage") || strings.Contains(quiet, "errorCode") {
		t.Fatalf("events %v", events)
	}
}

func TestCloudTrailReadOnlyClassification(t *testing.T) {
	for _, c := range []struct {
		op   Op
		want bool
	}{
		{Op{Name: "GetTrail", Kind: Read}, true},
		{Op{Name: "ListTrails", Kind: List}, true},
		{Op{Name: "ListTagsForResource", Kind: ListTags}, true},
		{Op{Name: "CreateTrail", Kind: Create}, false},
		{Op{Name: "UpdateTrail", Kind: Update}, false},
		{Op{Name: "DeleteTrail", Kind: Delete}, false},
		{Op{Name: "PutThing", Kind: Put}, false},
		{Op{Name: "TagResource", Kind: Tag}, false},
		{Op{Name: "UntagResource", Kind: Untag}, false},
		{Op{Name: "LookupEvents", Kind: Native}, true},
		{Op{Name: "GetTrailStatus", Kind: Native}, true},
		{Op{Name: "DescribeThing", Kind: Native}, true},
		{Op{Name: "SearchThings", Kind: Native}, true},
		{Op{Name: "BatchGetThings", Kind: Native}, true},
		{Op{Name: "ListThings", Kind: Native}, true},
		{Op{Name: "BatchPutThings", Kind: Native}, false},
		{Op{Name: "QueryThings", Kind: Query}, false},
		{Op{Name: "StartLogging", Kind: Native}, false},
		{Op{Name: "StopLogging", Kind: Native}, false},
		{Op{Name: "SendEmail", Kind: Native}, false},
	} {
		if got := cloudTrailReadOnly(&c.op); got != c.want {
			t.Errorf("%s: %v", c.op.Name, got)
		}
	}
}
