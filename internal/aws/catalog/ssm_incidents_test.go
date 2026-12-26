package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func incHarness(t *testing.T) *harness { return newHarness(t, incidentManager, incidentContacts) }

func incPost(h *harness, op string, input map[string]any) reply {
	h.t.Helper()
	return h.rest("ssm-incidents", "POST", "/"+op, input)
}

func incGet(h *harness, op, arnMember, arn string) reply {
	h.t.Helper()
	return h.rest("ssm-incidents", "GET", "/"+op+"?"+arnMember+"="+url.QueryEscape(arn), nil)
}

func incSet(t *testing.T, h *harness, regions ...string) string {
	t.Helper()
	input := map[string]any{}
	for _, r := range regions {
		input[r] = map[string]any{}
	}
	got := incPost(h, "createReplicationSet", map[string]any{"regions": input})
	expect(t, got, 201, "")
	return str(got.body["arn"])
}

func incPlan(t *testing.T, h *harness, name string, template map[string]any) string {
	t.Helper()
	if template == nil {
		template = map[string]any{}
	}
	if template["title"] == nil {
		template["title"] = "Outage"
	}
	if template["impact"] == nil {
		template["impact"] = 3
	}
	got := incPost(h, "createResponsePlan", map[string]any{"name": name, "incidentTemplate": template})
	expect(t, got, 201, "")
	return str(got.body["arn"])
}

func incStart(t *testing.T, h *harness, plan string, extra map[string]any) string {
	t.Helper()
	input := map[string]any{"responsePlanArn": plan}
	for k, v := range extra {
		input[k] = v
	}
	got := incPost(h, "startIncident", input)
	expect(t, got, 200, "")
	return str(got.body["incidentRecordArn"])
}

func incRows(t *testing.T, h *harness) (rows, next int) {
	t.Helper()
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_catalog_resources), (SELECT next FROM aws_catalog_sequence WHERE id=1)").Scan(&rows, &next); err != nil {
		t.Fatal(err)
	}
	return rows, next
}

func TestIncidentManagerStartsNoRowAtStartUp(t *testing.T) {
	h := incHarness(t)
	if rows, next := incRows(t, h); rows != 0 || next != 1 {
		t.Fatalf("a fresh store must hold no row, got %d rows and next %d", rows, next)
	}
}

func TestIncidentRequiresReplicationSetAndFollowsTheTemplate(t *testing.T) {
	h := incHarness(t)
	plan := incPlan(t, h, "web", map[string]any{"title": "Web down", "impact": 2, "summary": "s", "notificationTargets": []any{map[string]any{"snsTopicArn": "arn:aws:sns:us-east-1:000000000000:t"}},
		"incidentTags": map[string]any{"team": "web"}})
	before, _ := incRows(t, h)
	expect(t, incPost(h, "startIncident", map[string]any{"responsePlanArn": plan}), 404, "ResourceNotFoundException")
	if after, _ := incRows(t, h); after != before {
		t.Fatal("a refused start must change nothing")
	}
	set := incSet(t, h, "us-east-1")
	h.now = h.now.Add(time.Minute)
	arn := incStart(t, h, plan, nil)
	if !strings.HasPrefix(arn, "arn:aws:ssm-incidents::000000000000:incident-record/web/") {
		t.Fatalf("incident ARN %s", arn)
	}
	got := incGet(h, "getIncidentRecord", "arn", arn)
	expect(t, got, 200, "")
	record := got.body["incidentRecord"].(map[string]any)
	source := record["incidentRecordSource"].(map[string]any)
	if record["title"] != "Web down" || fmt.Sprint(record["impact"]) != "2" || record["status"] != "OPEN" || record["summary"] != "s" ||
		source["source"] != "aws.ssm-incidents.custom" || source["createdBy"] != "simulator-admin" || record["lastModifiedBy"] != "simulator-admin" ||
		record["dedupeString"] == "" || record["automationExecutions"] != nil || record["resolvedTime"] != nil ||
		fmt.Sprint(record["creationTime"]) != fmt.Sprint(h.now.Unix()) {
		t.Fatalf("record %v", record)
	}
	if _, leaked := record["simulatorResponsePlan"]; leaked || strings.Contains(got.raw, "simulatorResponsePlan") || strings.Contains(got.raw, "simulatorToken") {
		t.Fatalf("private members leaked: %s", got.raw)
	}
	tags := incGet(h, "tags/"+url.PathEscape(arn), "x", "y")
	_ = tags
	listed := h.rest("ssm-incidents", "GET", "/tags/"+url.PathEscape(arn), nil)
	expect(t, listed, 200, "")
	if listed.body["tags"].(map[string]any)["team"] != "web" {
		t.Fatalf("template tags %v", listed.body)
	}
	// Overrides and related items given at start.
	other := incStart(t, h, plan, map[string]any{"title": "Custom", "impact": 5, "relatedItems": []any{
		map[string]any{"identifier": map[string]any{"type": "ANALYSIS", "value": map[string]any{"url": "https://example.test/a"}}, "title": "a"}}})
	got = incGet(h, "getIncidentRecord", "arn", other)
	record = got.body["incidentRecord"].(map[string]any)
	if record["title"] != "Custom" || fmt.Sprint(record["impact"]) != "5" {
		t.Fatalf("overrides %v", record)
	}
	items := incPost(h, "listRelatedItems", map[string]any{"incidentRecordArn": other})
	expect(t, items, 200, "")
	rel := items.body["relatedItems"].([]any)
	if len(rel) != 1 || !strings.HasPrefix(str(rel[0].(map[string]any)["generatedId"]), "related-item/ANALYSIS/") || rel[0].(map[string]any)["title"] != "a" {
		t.Fatalf("related items %v", items.body)
	}
	_ = set
}

func TestIncidentDeduplicationAbsorbsOnlyOpenIncidentsWithTheSameString(t *testing.T) {
	h := incHarness(t)
	incSet(t, h, "us-east-1")
	plan := incPlan(t, h, "dup", map[string]any{"dedupeString": "root-cause"})
	free := incPlan(t, h, "free", nil)
	first := incStart(t, h, plan, nil)
	rows, _ := incRows(t, h)
	if again := incStart(t, h, plan, nil); again != first {
		t.Fatalf("a duplicate must return the existing incident: %s vs %s", again, first)
	}
	if after, _ := incRows(t, h); after != rows {
		t.Fatal("a duplicate must create nothing")
	}
	// Without a dedupe string each start is its own incident.
	if a, b := incStart(t, h, free, nil), incStart(t, h, free, nil); a == b {
		t.Fatal("incidents without a dedupe string must not deduplicate")
	}
	expect(t, incPost(h, "updateIncidentRecord", map[string]any{"arn": first, "status": "RESOLVED"}), 204, "")
	if next := incStart(t, h, plan, nil); next == first {
		t.Fatal("a resolved incident must not absorb a new one")
	}
}

func TestIncidentUpdateResolvesOnTheEngineClockAndRefusesReopening(t *testing.T) {
	h := incHarness(t)
	incSet(t, h, "us-east-1")
	arn := incStart(t, h, incPlan(t, h, "p", nil), nil)
	h.now = h.now.Add(90 * time.Second)
	expect(t, incPost(h, "updateIncidentRecord", map[string]any{"arn": arn, "title": "T2", "summary": "S2", "impact": 1,
		"notificationTargets": []any{map[string]any{"snsTopicArn": "arn:aws:sns:us-east-1:000000000000:n"}},
		"chatChannel":         map[string]any{"chatbotSns": []any{"arn:aws:sns:us-east-1:000000000000:chat"}}, "clientToken": "u1"}), 204, "")
	record := incGet(h, "getIncidentRecord", "arn", arn).body["incidentRecord"].(map[string]any)
	if record["title"] != "T2" || record["summary"] != "S2" || fmt.Sprint(record["impact"]) != "1" || record["resolvedTime"] != nil ||
		fmt.Sprint(record["lastModifiedTime"]) != fmt.Sprint(h.now.Unix()) || record["chatChannel"] == nil {
		t.Fatalf("update %v", record)
	}
	expect(t, incPost(h, "updateIncidentRecord", map[string]any{"arn": arn, "chatChannel": map[string]any{"empty": map[string]any{}}}), 204, "")
	if incGet(h, "getIncidentRecord", "arn", arn).body["incidentRecord"].(map[string]any)["chatChannel"] != nil {
		t.Fatal("the empty chat channel must remove it")
	}
	h.now = h.now.Add(time.Hour)
	expect(t, incPost(h, "updateIncidentRecord", map[string]any{"arn": arn, "status": "RESOLVED"}), 204, "")
	record = incGet(h, "getIncidentRecord", "arn", arn).body["incidentRecord"].(map[string]any)
	if record["status"] != "RESOLVED" || fmt.Sprint(record["resolvedTime"]) != fmt.Sprint(h.now.Unix()) {
		t.Fatalf("resolve %v", record)
	}
	h.now = h.now.Add(time.Hour)
	expect(t, incPost(h, "updateIncidentRecord", map[string]any{"arn": arn, "status": "RESOLVED"}), 204, "")
	if got := incGet(h, "getIncidentRecord", "arn", arn).body["incidentRecord"].(map[string]any)["resolvedTime"]; fmt.Sprint(got) != fmt.Sprint(h.now.Add(-time.Hour).Unix()) {
		t.Fatalf("resolving twice must keep the first resolvedTime: %v", got)
	}
	expect(t, incPost(h, "updateIncidentRecord", map[string]any{"arn": arn, "status": "OPEN"}), 400, "ValidationException")
	expect(t, incPost(h, "updateIncidentRecord", map[string]any{"arn": arn + "x", "status": "RESOLVED"}), 404, "ResourceNotFoundException")
}

func TestIncidentTimelineOrdersAndFiltersEvents(t *testing.T) {
	h := incHarness(t)
	incSet(t, h, "us-east-1")
	arn := incStart(t, h, incPlan(t, h, "tl", nil), nil)
	at := func(minutes int) string {
		return h.now.Add(time.Duration(minutes) * time.Minute).UTC().Format(time.RFC3339)
	}
	mk := func(minutes int, kind, data string, refs []any) string {
		input := map[string]any{"incidentRecordArn": arn, "eventTime": at(minutes), "eventType": kind, "eventData": data}
		if refs != nil {
			input["eventReferences"] = refs
		}
		got := incPost(h, "createTimelineEvent", input)
		expect(t, got, 201, "")
		return str(got.body["eventId"])
	}
	late := mk(30, "Custom Event", "late", nil)
	early := mk(10, "Note", "early", []any{map[string]any{"resource": arn}})
	mk(20, "Custom Event", "middle", nil)
	expect(t, incPost(h, "createTimelineEvent", map[string]any{"incidentRecordArn": arn, "eventTime": at(1), "eventType": "Incident start", "eventData": "x"}), 400, "ValidationException")
	expect(t, incPost(h, "createTimelineEvent", map[string]any{"incidentRecordArn": arn, "eventTime": at(1), "eventType": "Note", "eventData": "x",
		"eventReferences": []any{map[string]any{"relatedItemId": "related-item/OTHER/" + strings.Repeat("A", 32)}}}), 404, "ResourceNotFoundException")
	expect(t, incPost(h, "createTimelineEvent", map[string]any{"incidentRecordArn": arn, "eventTime": at(1), "eventType": "Note", "eventData": "x",
		"eventReferences": []any{map[string]any{"resource": arn, "relatedItemId": "z"}}}), 400, "ValidationException")
	data := func(order string, extra map[string]any) []string {
		input := map[string]any{"incidentRecordArn": arn, "sortBy": "EVENT_TIME", "sortOrder": order}
		for k, v := range extra {
			input[k] = v
		}
		got := incPost(h, "listTimelineEvents", input)
		expect(t, got, 200, "")
		out := []string{}
		for _, e := range got.body["eventSummaries"].([]any) {
			id := str(e.(map[string]any)["eventId"])
			ev := incGet(h, "getTimelineEvent", "incidentRecordArn", arn)
			_ = ev
			out = append(out, id)
		}
		return out
	}
	if got := data("ASCENDING", nil); len(got) != 4 || got[1] != early || got[3] != late { // The start is the first event.
		t.Fatalf("ascending %v", got)
	}
	if got := data("DESCENDING", nil); got[0] != late || got[2] != early {
		t.Fatalf("descending %v", got)
	}
	filter := func(key string, condition map[string]any) []string {
		return data("ASCENDING", map[string]any{"filters": []any{map[string]any{"key": key, "condition": condition}}})
	}
	if got := filter("eventType", map[string]any{"equals": map[string]any{"stringValues": []any{"Note"}}}); len(got) != 1 || got[0] != early {
		t.Fatalf("type filter %v", got)
	}
	if got := filter("eventTime", map[string]any{"after": at(15)}); len(got) != 2 {
		t.Fatalf("after filter %v", got)
	}
	if got := filter("eventTime", map[string]any{"before": at(15)}); len(got) != 2 {
		t.Fatalf("before filter %v", got)
	}
	if got := filter("eventReference", map[string]any{"equals": map[string]any{"stringValues": []any{arn}}}); len(got) != 1 {
		t.Fatalf("reference filter %v", got)
	}
	for _, bad := range []map[string]any{{"key": "nope", "condition": map[string]any{"after": at(1)}}, {"key": "eventTime", "condition": map[string]any{"equals": map[string]any{"stringValues": []any{"x"}}}},
		{"key": "eventType", "condition": map[string]any{"after": at(1)}}, {"key": "eventType", "condition": map[string]any{"equals": map[string]any{"integerValues": []any{1}}}}, {"key": "eventTime", "condition": map[string]any{}}} {
		expect(t, incPost(h, "listTimelineEvents", map[string]any{"incidentRecordArn": arn, "filters": []any{bad}}), 400, "ValidationException")
	}
	// Paging follows the token and is bound to the request.
	first := incPost(h, "listTimelineEvents", map[string]any{"incidentRecordArn": arn, "maxResults": 2})
	if len(first.body["eventSummaries"].([]any)) != 2 || first.body["nextToken"] == nil {
		t.Fatalf("first page %v", first.body)
	}
	second := incPost(h, "listTimelineEvents", map[string]any{"incidentRecordArn": arn, "maxResults": 2, "nextToken": first.body["nextToken"]})
	if len(second.body["eventSummaries"].([]any)) != 2 || second.body["nextToken"] != nil {
		t.Fatalf("second page %v", second.body)
	}
	expect(t, incPost(h, "listTimelineEvents", map[string]any{"incidentRecordArn": arn, "maxResults": 2, "nextToken": "bogus"}), 400, "ValidationException")
	expect(t, incPost(h, "listTimelineEvents", map[string]any{"incidentRecordArn": arn, "maxResults": 2, "sortOrder": "DESCENDING", "nextToken": first.body["nextToken"]}), 400, "ValidationException")

	// Get, update (references are replaced) and idempotent delete.
	got := h.rest("ssm-incidents", "GET", "/getTimelineEvent?incidentRecordArn="+url.QueryEscape(arn)+"&eventId="+early, nil)
	expect(t, got, 200, "")
	if ev := got.body["event"].(map[string]any); ev["eventData"] != "early" || ev["eventType"] != "Note" || len(ev["eventReferences"].([]any)) != 1 {
		t.Fatalf("event %v", ev)
	}
	h.now = h.now.Add(time.Hour)
	expect(t, incPost(h, "updateTimelineEvent", map[string]any{"incidentRecordArn": arn, "eventId": early, "eventData": "edited", "eventReferences": []any{}, "eventType": "Custom Event", "eventTime": at(5)}), 204, "")
	ev := h.rest("ssm-incidents", "GET", "/getTimelineEvent?incidentRecordArn="+url.QueryEscape(arn)+"&eventId="+early, nil).body["event"].(map[string]any)
	if ev["eventData"] != "edited" || ev["eventType"] != "Custom Event" || len(ev["eventReferences"].([]any)) != 0 || fmt.Sprint(ev["eventUpdatedTime"]) != fmt.Sprint(h.now.Unix()) {
		t.Fatalf("updated %v", ev)
	}
	expect(t, incPost(h, "updateTimelineEvent", map[string]any{"incidentRecordArn": arn, "eventId": early, "eventType": "Incident start"}), 400, "ValidationException")
	expect(t, incPost(h, "updateTimelineEvent", map[string]any{"incidentRecordArn": arn, "eventId": "missing"}), 404, "ResourceNotFoundException")
	expect(t, incPost(h, "deleteTimelineEvent", map[string]any{"incidentRecordArn": arn, "eventId": late}), 204, "")
	expect(t, incPost(h, "deleteTimelineEvent", map[string]any{"incidentRecordArn": arn, "eventId": late}), 204, "")
	expect(t, h.rest("ssm-incidents", "GET", "/getTimelineEvent?incidentRecordArn="+url.QueryEscape(arn)+"&eventId="+late, nil), 404, "ResourceNotFoundException")
	expect(t, incPost(h, "createTimelineEvent", map[string]any{"incidentRecordArn": arn + "x", "eventTime": at(1), "eventType": "Note", "eventData": "x"}), 404, "ResourceNotFoundException")
}

func TestIncidentTimelineEventLimitAndClientTokens(t *testing.T) {
	h := incHarness(t)
	incSet(t, h, "us-east-1")
	arn := incStart(t, h, incPlan(t, h, "lim", nil), nil)
	event := func(token, data string) reply {
		return incPost(h, "createTimelineEvent", map[string]any{"incidentRecordArn": arn, "eventTime": "2026-11-06T12:00:00Z", "eventType": "Note", "eventData": data, "clientToken": token})
	}
	first := event("tok", "a")
	expect(t, first, 201, "")
	if again := event("tok", "a"); again.status != 201 || again.body["eventId"] != first.body["eventId"] {
		t.Fatalf("the same token must replay: %s", again.raw)
	}
	expect(t, event("tok", "different"), 409, "ConflictException")
	var count int
	h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind='timelineEvent'").Scan(&count)
	if count != 2 {
		t.Fatalf("replays must store one event beside the start, got %d", count)
	}
	for i := 2; i < incidentsMaxEvents; i++ {
		if _, err := h.db.Exec("INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) SELECT service,region,kind,parent,?,?,?,document,tags,?,1 FROM (SELECT * FROM aws_catalog_resources WHERE kind='timelineEvent' LIMIT 1)", fmt.Sprint("e", i), fmt.Sprint("e", i), fmt.Sprint("arn-e", i), 1000+i); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, event("", "overflow"), 400, "ValidationException")
	// A full timeline does not stop an update, which then leaves no event.
	expect(t, incPost(h, "updateIncidentRecord", map[string]any{"arn": arn, "status": "RESOLVED"}), 204, "")
	if h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind='timelineEvent'").Scan(&count); count != incidentsMaxEvents {
		t.Fatalf("%d events", count)
	}
}

func TestIncidentRelatedItemsAreBoundedAndRefuseExternalSystems(t *testing.T) {
	h := incHarness(t)
	incSet(t, h, "us-east-1")
	arn := incStart(t, h, incPlan(t, h, "rel", nil), nil)
	item := func(kind, member, value string) map[string]any {
		return map[string]any{"identifier": map[string]any{"type": kind, "value": map[string]any{member: value}}}
	}
	add := func(v map[string]any) reply {
		return incPost(h, "updateRelatedItems", map[string]any{"incidentRecordArn": arn, "relatedItemsUpdate": map[string]any{"itemToAdd": v}, "clientToken": "x"})
	}
	expect(t, add(item("METRIC", "metricDefinition", "{}")), 204, "")
	expect(t, add(item("METRIC", "metricDefinition", "{}")), 409, "ConflictException")
	expect(t, add(item("OTHER", "arn", "arn:aws:s3:::b")), 204, "")
	expect(t, add(map[string]any{"identifier": map[string]any{"type": "OTHER", "value": map[string]any{"pagerDutyIncidentDetail": map[string]any{"id": "P1"}}}}), 400, "ValidationException")
	expect(t, add(map[string]any{"identifier": map[string]any{"type": "OTHER", "value": map[string]any{}}}), 400, "ValidationException")
	expect(t, add(map[string]any{"identifier": map[string]any{"type": "OTHER", "value": map[string]any{"arn": "arn:aws:s3:::b", "url": "https://x.test"}}}), 400, "ValidationException")
	expect(t, incPost(h, "updateRelatedItems", map[string]any{"incidentRecordArn": arn, "relatedItemsUpdate": map[string]any{}}), 400, "ValidationException")
	expect(t, incPost(h, "updateRelatedItems", map[string]any{"incidentRecordArn": arn, "relatedItemsUpdate": map[string]any{"itemToAdd": item("OTHER", "url", "https://x.test"), "itemToRemove": item("OTHER", "url", "https://x.test")}}), 400, "ValidationException")
	expect(t, incPost(h, "updateRelatedItems", map[string]any{"incidentRecordArn": arn, "relatedItemsUpdate": map[string]any{"itemToRemove": item("OTHER", "arn", "arn:aws:s3:::b")["identifier"]}}), 204, "")
	expect(t, incPost(h, "updateRelatedItems", map[string]any{"incidentRecordArn": arn, "relatedItemsUpdate": map[string]any{"itemToRemove": item("OTHER", "arn", "arn:aws:s3:::b")["identifier"]}}), 404, "ResourceNotFoundException")
	expect(t, incPost(h, "updateRelatedItems", map[string]any{"incidentRecordArn": arn + "x", "relatedItemsUpdate": map[string]any{"itemToAdd": item("OTHER", "url", "https://x.test")}}), 404, "ResourceNotFoundException")
	if got := incPost(h, "listRelatedItems", map[string]any{"incidentRecordArn": arn}); len(got.body["relatedItems"].([]any)) != 1 {
		t.Fatalf("related items %v", got.body)
	}
	// The official ListRelatedItems models no not-found error.
	expect(t, incPost(h, "listRelatedItems", map[string]any{"incidentRecordArn": arn + "x"}), 400, "ValidationException")
	// Fifty is the documented maximum, counting the items given at start.
	for i := 1; i < incidentsMaxRelatedItems; i++ {
		expect(t, add(item("OTHER", "url", fmt.Sprintf("https://x.test/%d", i))), 204, "")
	}
	expect(t, add(item("OTHER", "url", "https://x.test/over")), 400, "ValidationException")
	plan := incPlan(t, h, "many", nil)
	many := []any{}
	for i := 0; i <= incidentsMaxRelatedItems; i++ {
		many = append(many, item("OTHER", "url", fmt.Sprintf("https://y.test/%d", i)))
	}
	rows, _ := incRows(t, h)
	expect(t, incPost(h, "startIncident", map[string]any{"responsePlanArn": plan, "relatedItems": many}), 400, "ValidationException")
	if after, _ := incRows(t, h); after != rows {
		t.Fatal("a refused start must store no incident")
	}
	dup := []any{item("OTHER", "url", "https://z.test"), item("OTHER", "url", "https://z.test")}
	expect(t, incPost(h, "startIncident", map[string]any{"responsePlanArn": plan, "relatedItems": dup}), 409, "ConflictException")
}

func TestIncidentRecordsListFilterPageAndDelete(t *testing.T) {
	h := incHarness(t)
	incSet(t, h, "us-east-1")
	plan := incPlan(t, h, "lst", nil)
	var arns []string
	for i := 0; i < 3; i++ {
		h.now = h.now.Add(time.Hour)
		arns = append(arns, incStart(t, h, plan, map[string]any{"impact": i + 1}))
	}
	expect(t, incPost(h, "updateIncidentRecord", map[string]any{"arn": arns[0], "status": "RESOLVED"}), 204, "")
	list := func(extra map[string]any) []any {
		if extra == nil {
			extra = map[string]any{}
		}
		got := incPost(h, "listIncidentRecords", extra)
		expect(t, got, 200, "")
		return got.body["incidentRecordSummaries"].([]any)
	}
	f := func(key string, condition map[string]any) map[string]any {
		return map[string]any{"filters": []any{map[string]any{"key": key, "condition": condition}}}
	}
	if len(list(nil)) != 3 {
		t.Fatal("all incidents")
	}
	if got := list(f("status", map[string]any{"equals": map[string]any{"stringValues": []any{"OPEN"}}})); len(got) != 2 {
		t.Fatalf("status %v", got)
	}
	if got := list(f("impact", map[string]any{"equals": map[string]any{"integerValues": []any{2, 3}}})); len(got) != 2 {
		t.Fatalf("impact %v", got)
	}
	if got := list(f("createdBy", map[string]any{"equals": map[string]any{"stringValues": []any{"simulator-admin"}}})); len(got) != 3 {
		t.Fatalf("createdBy %v", got)
	}
	if got := list(f("createdBy", map[string]any{"equals": map[string]any{"stringValues": []any{"someone"}}})); len(got) != 0 {
		t.Fatalf("createdBy other %v", got)
	}
	if got := list(f("creationTime", map[string]any{"after": h.now.Add(-90 * time.Minute).Format(time.RFC3339)})); len(got) != 2 {
		t.Fatalf("after %v", got)
	}
	both := map[string]any{"filters": []any{
		map[string]any{"key": "status", "condition": map[string]any{"equals": map[string]any{"stringValues": []any{"OPEN"}}}},
		map[string]any{"key": "impact", "condition": map[string]any{"equals": map[string]any{"integerValues": []any{1}}}}}}
	if got := list(both); len(got) != 0 {
		t.Fatalf("filters must be ANDed: %v", got)
	}
	summary := list(nil)[0].(map[string]any)
	if summary["arn"] != arns[0] || summary["status"] != "RESOLVED" || summary["resolvedTime"] == nil || summary["title"] == nil || summary["summary"] != nil {
		t.Fatalf("summary %v", summary)
	}
	expect(t, incPost(h, "listIncidentRecords", f("bogus", map[string]any{"after": "2026-01-01T00:00:00Z"})), 400, "ValidationException")
	page := incPost(h, "listIncidentRecords", map[string]any{"maxResults": 2})
	next := incPost(h, "listIncidentRecords", map[string]any{"maxResults": 2, "nextToken": page.body["nextToken"]})
	if len(page.body["incidentRecordSummaries"].([]any)) != 2 || len(next.body["incidentRecordSummaries"].([]any)) != 1 || next.body["nextToken"] != nil {
		t.Fatalf("pages %v %v", page.body, next.body)
	}
	// Deleting an incident removes its timeline events and related items, and
	// deleting a missing one succeeds.
	incPost(h, "createTimelineEvent", map[string]any{"incidentRecordArn": arns[1], "eventTime": "2026-11-06T12:00:00Z", "eventType": "Note", "eventData": "x"})
	incPost(h, "updateRelatedItems", map[string]any{"incidentRecordArn": arns[1], "relatedItemsUpdate": map[string]any{"itemToAdd": map[string]any{"identifier": map[string]any{"type": "OTHER", "value": map[string]any{"url": "https://x.test"}}}}})
	expect(t, incPost(h, "deleteIncidentRecord", map[string]any{"arn": arns[1]}), 204, "")
	expect(t, incPost(h, "deleteIncidentRecord", map[string]any{"arn": arns[1]}), 204, "")
	var children int
	h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind IN ('timelineEvent','relatedItem') AND parent NOT IN (SELECT id FROM aws_catalog_resources WHERE kind='incidentRecord')").Scan(&children)
	if children != 0 {
		t.Fatalf("children of a deleted incident remain: %d", children)
	}
	expect(t, incGet(h, "getIncidentRecord", "arn", arns[1]), 404, "ResourceNotFoundException")
}

func TestReplicationSetLifecycle(t *testing.T) {
	h := incHarness(t)
	got := incPost(h, "createReplicationSet", map[string]any{"regions": map[string]any{"us-east-1": map[string]any{"sseKmsKeyId": "arn:aws:kms:us-east-1:000000000000:key/k"}}, "tags": map[string]any{"a": "b"}, "clientToken": "c1"})
	expect(t, got, 201, "")
	arn := str(got.body["arn"])
	if !strings.HasPrefix(arn, "arn:aws:ssm-incidents::000000000000:replication-set/") {
		t.Fatalf("replication set ARN %s", arn)
	}
	// The same token replays; any other create meets the one-set quota.
	if again := incPost(h, "createReplicationSet", map[string]any{"regions": map[string]any{"us-east-1": map[string]any{"sseKmsKeyId": "arn:aws:kms:us-east-1:000000000000:key/k"}}, "tags": map[string]any{"a": "b"}, "clientToken": "c1"}); again.status != 201 || again.body["arn"] != arn {
		t.Fatalf("replay %s", again.raw)
	}
	expect(t, incPost(h, "createReplicationSet", map[string]any{"regions": map[string]any{"us-east-1": map[string]any{}}, "clientToken": "c1"}), 409, "ConflictException")
	expect(t, incPost(h, "createReplicationSet", map[string]any{"regions": map[string]any{"us-east-1": map[string]any{}}}), 402, "ServiceQuotaExceededException")
	record := incGet(h, "getReplicationSet", "arn", arn).body["replicationSet"].(map[string]any)
	info := record["regionMap"].(map[string]any)["us-east-1"].(map[string]any)
	if record["status"] != "ACTIVE" || record["deletionProtected"] != false || info["status"] != "ACTIVE" || info["sseKmsKeyId"] != "arn:aws:kms:us-east-1:000000000000:key/k" || record["createdBy"] != "simulator-admin" || record["arn"] != arn {
		t.Fatalf("replication set %v", record)
	}
	listed := incPost(h, "listReplicationSets", map[string]any{})
	if got := listed.body["replicationSetArns"].([]any); len(got) != 1 || got[0] != arn {
		t.Fatalf("listed %v", listed.body)
	}
	update := func(action map[string]any) reply {
		return incPost(h, "updateReplicationSet", map[string]any{"arn": arn, "actions": []any{action}})
	}
	add := func(region string) map[string]any {
		return map[string]any{"addRegionAction": map[string]any{"regionName": region}}
	}
	expect(t, update(add("ap-northeast-1")), 204, "")
	expect(t, update(add("ap-northeast-1")), 400, "ValidationException")
	expect(t, update(add("mars-1")), 400, "ValidationException")
	expect(t, update(map[string]any{}), 400, "ValidationException")
	expect(t, update(map[string]any{"addRegionAction": map[string]any{"regionName": "us-east-1"}, "deleteRegionAction": map[string]any{"regionName": "us-east-1"}}), 400, "ValidationException")
	expect(t, update(map[string]any{"deleteRegionAction": map[string]any{"regionName": "eu-west-1"}}), 400, "ValidationException")
	// A Region can be deleted only 24 hours after it was added; the clock decides.
	remove := map[string]any{"deleteRegionAction": map[string]any{"regionName": "ap-northeast-1"}}
	expect(t, update(remove), 409, "ConflictException")
	h.now = h.now.Add(24*time.Hour - time.Millisecond)
	expect(t, update(remove), 409, "ConflictException")
	h.now = h.now.Add(time.Millisecond)
	expect(t, update(map[string]any{"deleteRegionAction": map[string]any{"regionName": "us-east-1"}}), 204, "")
	expect(t, update(remove), 400, "ValidationException")
	// Four Regions would exceed the documented maximum of three.
	h2 := newHarness(t, incidentManager)
	h2.engine.cfg.Regions = []string{"us-east-1", "ap-northeast-1", "us-west-2", "eu-west-1"}
	arn2 := incSet(t, h2, "us-east-1", "ap-northeast-1", "us-west-2")
	expect(t, incPost(h2, "updateReplicationSet", map[string]any{"arn": arn2, "actions": []any{add("eu-west-1")}}), 400, "ValidationException")
	expect(t, incPost(h2, "createReplicationSet", map[string]any{"regions": map[string]any{}}), 400, "ValidationException")
	// Deletion protection blocks DeleteReplicationSet until it is turned off.
	expect(t, incPost(h, "updateDeletionProtection", map[string]any{"arn": arn, "deletionProtected": true}), 204, "")
	if incGet(h, "getReplicationSet", "arn", arn).body["replicationSet"].(map[string]any)["deletionProtected"] != true {
		t.Fatal("protection not stored")
	}
	plan := incPlan(t, h, "gone", nil)
	incident := incStart(t, h, plan, nil)
	expect(t, h.rest("ssm-incidents", "POST", "/deleteReplicationSet?arn="+url.QueryEscape(arn), nil), 400, "ValidationException")
	expect(t, incGet(h, "getIncidentRecord", "arn", incident), 200, "")
	expect(t, incPost(h, "updateDeletionProtection", map[string]any{"arn": arn, "deletionProtected": false}), 204, "")
	expect(t, h.rest("ssm-incidents", "POST", "/deleteReplicationSet?arn="+url.QueryEscape(arn), nil), 204, "")
	if rows, _ := incRows(t, h); rows != 0 {
		t.Fatalf("deleting the replication set deletes all Incident Manager data, %d rows remain", rows)
	}
	for _, r := range []reply{incGet(h, "getReplicationSet", "arn", arn), h.rest("ssm-incidents", "POST", "/deleteReplicationSet?arn="+url.QueryEscape(arn), nil),
		incPost(h, "updateDeletionProtection", map[string]any{"arn": arn, "deletionProtected": true}), update(add("us-east-1"))} {
		expect(t, r, 404, "ResourceNotFoundException")
	}
}

func TestIncidentRefusalsAndTagTargets(t *testing.T) {
	h := incHarness(t)
	incSet(t, h, "us-east-1")
	plan := incPlan(t, h, "ref", nil)
	arn := incStart(t, h, plan, nil)
	rows, next := incRows(t, h)
	expect(t, incPost(h, "startIncident", map[string]any{"responsePlanArn": plan, "triggerDetails": map[string]any{"source": "aws.cloudwatch", "timestamp": "2026-11-06T12:00:00Z"}}), 400, "ValidationException")
	expect(t, incPost(h, "startIncident", map[string]any{"responsePlanArn": plan + "-missing"}), 404, "ResourceNotFoundException")
	expect(t, incPost(h, "startIncident", map[string]any{"responsePlanArn": arn}), 404, "ResourceNotFoundException")
	expect(t, incGet(h, "getIncidentRecord", "arn", plan), 404, "ResourceNotFoundException")
	if r, n := incRows(t, h); r != rows || n != next {
		t.Fatal("refusals must change nothing")
	}
	for _, op := range []string{"batchGetIncidentFindings", "listIncidentFindings", "putResourcePolicy", "getResourcePolicies", "deleteResourcePolicy"} {
		expect(t, incPost(h, op, map[string]any{"incidentRecordArn": arn, "resourceArn": plan, "policy": "{}", "policyId": "p", "findingIds": []any{"f"}}), 501, "UnknownOperationException")
	}
	// Incidents carry tags; their children do not.
	expect(t, incPost(h, "tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"k": "v"}}), 204, "")
	child := incPost(h, "createTimelineEvent", map[string]any{"incidentRecordArn": arn, "eventTime": "2026-11-06T12:00:00Z", "eventType": "Note", "eventData": "x"})
	var childARN string
	h.db.QueryRow("SELECT arn FROM aws_catalog_resources WHERE kind='timelineEvent'").Scan(&childARN)
	_ = child
	expect(t, incPost(h, "tags/"+url.PathEscape(childARN), map[string]any{"tags": map[string]any{"k": "v"}}), 400, "ValidationException")
	expect(t, h.rest("ssm-incidents", "GET", "/tags/"+url.PathEscape(childARN), nil), 400, "ValidationException")
}

func TestIncidentStartNeedsNoTagPermissionButCreateReplicationSetWithTagsDoes(t *testing.T) {
	h := incHarness(t)
	h.policy.deny["ssm-incidents:TagResource"] = true
	tagged := map[string]any{"regions": map[string]any{"us-east-1": map[string]any{}}, "tags": map[string]any{"a": "b"}}
	rows, next := incRows(t, h)
	expect(t, incPost(h, "createReplicationSet", tagged), 403, "AccessDeniedException")
	if r, n := incRows(t, h); r != rows || n != next {
		t.Fatal("a create denied for tagging must store nothing")
	}
	// Without tags the same caller may create the set.
	expect(t, incPost(h, "createReplicationSet", map[string]any{"regions": tagged["regions"]}), 201, "")
	// StartIncident maps to StartIncident only, so template tags need no TagResource permission.
	plan := incPlan(t, h, "tagged", map[string]any{"incidentTags": map[string]any{"team": "a"}})
	arn := incStart(t, h, plan, nil)
	// ListTagsForResource is a different action and stays allowed.
	if got := h.rest("ssm-incidents", "GET", "/tags/"+url.PathEscape(arn), nil); got.body["tags"].(map[string]any)["team"] != "a" {
		t.Fatalf("template tags %v", got.body)
	}
}

func TestIncidentDenialsPrecedeLookups(t *testing.T) {
	h := incHarness(t)
	set := incSet(t, h, "us-east-1")
	plan := incPlan(t, h, "deny", map[string]any{"incidentTags": map[string]any{"team": "a"}})
	rows, next := incRows(t, h)
	arn := incStart(t, h, plan, nil)
	event := incPost(h, "createTimelineEvent", map[string]any{"incidentRecordArn": arn, "eventTime": "2026-11-06T12:00:00Z", "eventType": "Note", "eventData": "x"})
	related := map[string]any{"itemToAdd": map[string]any{"identifier": map[string]any{"type": "OTHER", "value": map[string]any{"url": "https://x.test"}}}}
	rows, next = incRows(t, h)
	cases := map[string]func(missing bool) reply{
		"CreateReplicationSet": func(bool) reply {
			return incPost(h, "createReplicationSet", map[string]any{"regions": map[string]any{"ap-northeast-1": map[string]any{}}})
		},
		"GetReplicationSet":   func(m bool) reply { return incGet(h, "getReplicationSet", "arn", set+map[bool]string{true: "x"}[m]) },
		"ListReplicationSets": func(bool) reply { return incPost(h, "listReplicationSets", map[string]any{}) },
		"UpdateReplicationSet": func(m bool) reply {
			return incPost(h, "updateReplicationSet", map[string]any{"arn": set + map[bool]string{true: "x"}[m], "actions": []any{map[string]any{"addRegionAction": map[string]any{"regionName": "ap-northeast-1"}}}})
		},
		"UpdateDeletionProtection": func(m bool) reply {
			return incPost(h, "updateDeletionProtection", map[string]any{"arn": set + map[bool]string{true: "x"}[m], "deletionProtected": true})
		},
		"DeleteReplicationSet": func(m bool) reply {
			return h.rest("ssm-incidents", "POST", "/deleteReplicationSet?arn="+url.QueryEscape(set+map[bool]string{true: "x"}[m]), nil)
		},
		"StartIncident": func(m bool) reply {
			return incPost(h, "startIncident", map[string]any{"responsePlanArn": plan + map[bool]string{true: "x"}[m]})
		},
		"GetIncidentRecord":   func(m bool) reply { return incGet(h, "getIncidentRecord", "arn", arn+map[bool]string{true: "x"}[m]) },
		"ListIncidentRecords": func(bool) reply { return incPost(h, "listIncidentRecords", map[string]any{}) },
		"UpdateIncidentRecord": func(m bool) reply {
			return incPost(h, "updateIncidentRecord", map[string]any{"arn": arn + map[bool]string{true: "x"}[m], "status": "RESOLVED"})
		},
		"DeleteIncidentRecord": func(m bool) reply {
			return incPost(h, "deleteIncidentRecord", map[string]any{"arn": arn + map[bool]string{true: "x"}[m]})
		},
		"CreateTimelineEvent": func(m bool) reply {
			return incPost(h, "createTimelineEvent", map[string]any{"incidentRecordArn": arn + map[bool]string{true: "x"}[m], "eventTime": "2026-11-06T12:00:00Z", "eventType": "Note", "eventData": "y"})
		},
		"GetTimelineEvent": func(m bool) reply {
			return h.rest("ssm-incidents", "GET", "/getTimelineEvent?incidentRecordArn="+url.QueryEscape(arn+map[bool]string{true: "x"}[m])+"&eventId="+str(event.body["eventId"]), nil)
		},
		"ListTimelineEvents": func(m bool) reply {
			return incPost(h, "listTimelineEvents", map[string]any{"incidentRecordArn": arn + map[bool]string{true: "x"}[m]})
		},
		"UpdateTimelineEvent": func(m bool) reply {
			return incPost(h, "updateTimelineEvent", map[string]any{"incidentRecordArn": arn + map[bool]string{true: "x"}[m], "eventId": str(event.body["eventId"]), "eventData": "z"})
		},
		"DeleteTimelineEvent": func(m bool) reply {
			return incPost(h, "deleteTimelineEvent", map[string]any{"incidentRecordArn": arn + map[bool]string{true: "x"}[m], "eventId": str(event.body["eventId"])})
		},
		"UpdateRelatedItems": func(m bool) reply {
			return incPost(h, "updateRelatedItems", map[string]any{"incidentRecordArn": arn + map[bool]string{true: "x"}[m], "relatedItemsUpdate": related})
		},
		"ListRelatedItems": func(m bool) reply {
			return incPost(h, "listRelatedItems", map[string]any{"incidentRecordArn": arn + map[bool]string{true: "x"}[m]})
		},
	}
	for name, call := range cases {
		h.policy.deny["ssm-incidents:"+name] = true
		// A denied caller learns neither that a resource exists nor that it does not.
		for _, missing := range []bool{false, true} {
			if got := call(missing); got.status != 403 || got.code() != "AccessDeniedException" {
				t.Fatalf("%s (missing=%v) denied: %d %s", name, missing, got.status, got.raw)
			}
		}
		delete(h.policy.deny, "ssm-incidents:"+name)
	}
	if r, n := incRows(t, h); r != rows || n != next {
		t.Fatal("denied requests must change nothing")
	}
	if got := incGet(h, "getIncidentRecord", "arn", arn).body["incidentRecord"].(map[string]any); got["status"] != "OPEN" {
		t.Fatal("a denied update changed the incident")
	}
}

func TestIncidentWritesAreAtomicUnderStorageFaults(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		run  func(h *harness, arn, set string) reply
	}{
		{"StartIncident", func(h *harness, arn, set string) reply {
			return incPost(h, "startIncident", map[string]any{"responsePlanArn": "arn:aws:ssm-incidents::000000000000:response-plan/f", "relatedItems": []any{
				map[string]any{"identifier": map[string]any{"type": "OTHER", "value": map[string]any{"url": "https://x.test"}}}}})
		}},
		{"UpdateIncidentRecord", func(h *harness, arn, set string) reply {
			return incPost(h, "updateIncidentRecord", map[string]any{"arn": arn, "status": "RESOLVED"})
		}},
		{"CreateTimelineEvent", func(h *harness, arn, set string) reply {
			return incPost(h, "createTimelineEvent", map[string]any{"incidentRecordArn": arn, "eventTime": "2026-11-06T12:00:00Z", "eventType": "Note", "eventData": "x"})
		}},
		{"DeleteIncidentRecord", func(h *harness, arn, set string) reply {
			return incPost(h, "deleteIncidentRecord", map[string]any{"arn": arn})
		}},
		{"UpdateReplicationSet", func(h *harness, arn, set string) reply {
			return incPost(h, "updateReplicationSet", map[string]any{"arn": set, "actions": []any{map[string]any{"addRegionAction": map[string]any{"regionName": "ap-northeast-1"}}}})
		}},
		{"DeleteReplicationSet", func(h *harness, arn, set string) reply {
			return h.rest("ssm-incidents", "POST", "/deleteReplicationSet?arn="+url.QueryEscape(set), nil)
		}},
		{"CreateReplicationSet", func(h *harness, arn, set string) reply {
			return incPost(h, "createReplicationSet", map[string]any{"regions": map[string]any{"us-east-1": map[string]any{}}})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: now}
				engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{incidentManager, incidentContacts})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				var arn, set string
				if c.name != "CreateReplicationSet" {
					set = incSet(t, h, "us-east-1")
					plan := incPlan(t, h, "f", nil)
					arn = incStart(t, h, plan, nil)
				}
				return func(context.Context) error {
					got := c.run(h, arn, set)
					switch {
					case got.status < 300:
						return nil
					case got.status == 500 && !strings.Contains(got.raw, errInjectedStorage.Error()):
						return fmt.Errorf("%s: %d %s", c.name, got.status, got.raw)
					}
					t.Fatalf("storage fault misreported by %s: %d %s", c.name, got.status, got.raw)
					return nil
				}
			})
		})
	}
}

func TestIncidentDamagedStoredRowsAreReportedNotHidden(t *testing.T) {
	h := incHarness(t)
	incSet(t, h, "us-east-1")
	arn := incStart(t, h, incPlan(t, h, "dmg", map[string]any{"dedupeString": "one"}), nil)
	inject(t, h.db, "UPDATE aws_catalog_resources SET document='[' WHERE kind='incidentRecord'")
	for _, r := range []reply{incGet(h, "getIncidentRecord", "arn", arn), incPost(h, "listIncidentRecords", map[string]any{}),
		incPost(h, "updateIncidentRecord", map[string]any{"arn": arn, "status": "RESOLVED"}), incPost(h, "startIncident", map[string]any{"responsePlanArn": "arn:aws:ssm-incidents::000000000000:response-plan/dmg"})} {
		if r.status != 500 {
			t.Fatalf("a damaged row must fail the request: %d %s", r.status, r.raw)
		}
	}
}

func TestIncidentStartReplaysClientTokensAndCopiesTheChatChannel(t *testing.T) {
	h := incHarness(t)
	incSet(t, h, "us-east-1")
	created := incPost(h, "createResponsePlan", map[string]any{"name": "chat", "incidentTemplate": map[string]any{"title": "T", "impact": 4},
		"chatChannel": map[string]any{"chatbotSns": []any{"arn:aws:sns:us-east-1:000000000000:chat"}}})
	expect(t, created, 201, "")
	plan := str(created.body["arn"])
	first := incPost(h, "startIncident", map[string]any{"responsePlanArn": plan, "clientToken": "same"})
	expect(t, first, 200, "")
	if again := incPost(h, "startIncident", map[string]any{"responsePlanArn": plan, "clientToken": "same"}); again.status != 200 || again.body["incidentRecordArn"] != first.body["incidentRecordArn"] {
		t.Fatalf("replay %s", again.raw)
	}
	expect(t, incPost(h, "startIncident", map[string]any{"responsePlanArn": plan, "clientToken": "same", "title": "other"}), 409, "ConflictException")
	var count int
	h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind='incidentRecord'").Scan(&count)
	if count != 1 {
		t.Fatalf("replays must store one incident, got %d", count)
	}
	record := incGet(h, "getIncidentRecord", "arn", str(first.body["incidentRecordArn"])).body["incidentRecord"].(map[string]any)
	channel, _ := record["chatChannel"].(map[string]any)
	if len(channel["chatbotSns"].([]any)) != 1 {
		t.Fatalf("the plan's chat channel must be copied: %v", record)
	}
	// An unknown Region and a customer key on an added Region.
	expect(t, incPost(h, "createReplicationSet", map[string]any{"regions": map[string]any{"mars-1": map[string]any{}}}), 400, "ValidationException")
}

func TestReplicationSetRecordsKeysOfAddedRegions(t *testing.T) {
	h := incHarness(t)
	arn := incSet(t, h, "us-east-1")
	expect(t, incPost(h, "updateReplicationSet", map[string]any{"arn": arn, "actions": []any{map[string]any{"addRegionAction": map[string]any{"regionName": "ap-northeast-1", "sseKmsKeyId": "key-2"}}}}), 204, "")
	info := incGet(h, "getReplicationSet", "arn", arn).body["replicationSet"].(map[string]any)["regionMap"].(map[string]any)["ap-northeast-1"].(map[string]any)
	if info["sseKmsKeyId"] != "key-2" {
		t.Fatalf("key %v", info)
	}
	paged := incPost(h, "listReplicationSets", map[string]any{"maxResults": 1})
	if paged.status != 200 || paged.body["nextToken"] != nil {
		t.Fatalf("list %s", paged.raw)
	}
	expect(t, incPost(h, "listReplicationSets", map[string]any{"nextToken": "bogus"}), 400, "ValidationException")
}

func TestIncidentTimelineUpdateRefusesUnknownRelatedItemReferences(t *testing.T) {
	h := incHarness(t)
	incSet(t, h, "us-east-1")
	arn := incStart(t, h, incPlan(t, h, "refs", nil), nil)
	id := str(incPost(h, "createTimelineEvent", map[string]any{"incidentRecordArn": arn, "eventTime": "2026-11-06T12:00:00Z", "eventType": "Note", "eventData": "x"}).body["eventId"])
	expect(t, incPost(h, "updateTimelineEvent", map[string]any{"incidentRecordArn": arn, "eventId": id, "eventReferences": []any{map[string]any{"relatedItemId": "related-item/OTHER/" + strings.Repeat("B", 32)}}}), 404, "ResourceNotFoundException")
	expect(t, incPost(h, "updateRelatedItems", map[string]any{"incidentRecordArn": arn, "relatedItemsUpdate": map[string]any{"itemToAdd": map[string]any{"identifier": map[string]any{"type": "OTHER", "value": map[string]any{"url": "https://r.test"}}}}}), 204, "")
	related := incPost(h, "listRelatedItems", map[string]any{"incidentRecordArn": arn}).body["relatedItems"].([]any)[0].(map[string]any)["generatedId"]
	expect(t, incPost(h, "updateTimelineEvent", map[string]any{"incidentRecordArn": arn, "eventId": id, "eventReferences": []any{map[string]any{"relatedItemId": related}}}), 204, "")
}

// The service authorization reference gives the replication set as the resource
// of TagResource, so tags sent with CreateReplicationSet are authorized on the
// new set's ARN: a Deny on replication sets refuses them and an Allow on
// replication sets is enough.
func TestCreateReplicationSetAuthorizesTagResourceOnTheNewSet(t *testing.T) {
	const sets = "arn:aws:ssm-incidents::000000000000:replication-set/"
	tagged := map[string]any{"regions": map[string]any{"us-east-1": map[string]any{}}, "tags": map[string]any{"a": "b"}}
	// Allow ssm-incidents:* on *, Deny ssm-incidents:TagResource on replication-set/*.
	h := incHarness(t)
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		switch {
		case action == "ssm-incidents:TagResource" && strings.HasPrefix(resource, sets):
			return "explicitDeny", nil
		case strings.HasPrefix(action, "ssm-incidents:"):
			return "allowed", nil
		}
		return "implicitDeny", nil
	}
	rows, next := incRows(t, h)
	expect(t, incPost(h, "createReplicationSet", tagged), 403, "AccessDeniedException")
	if r, n := incRows(t, h); r != rows || n != next {
		t.Fatal("a create denied for tagging the new set must store nothing")
	}
	// Allow CreateReplicationSet on * and ssm-incidents:TagResource on replication-set/* only.
	h = incHarness(t)
	var taggedOn []string
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		switch {
		case action == "ssm-incidents:CreateReplicationSet" && resource == "*":
			return "allowed", nil
		case action == "ssm-incidents:TagResource" && strings.HasPrefix(resource, sets):
			taggedOn = append(taggedOn, resource)
			return "allowed", nil
		}
		return "implicitDeny", nil
	}
	created := incPost(h, "createReplicationSet", tagged)
	expect(t, created, 201, "")
	if len(taggedOn) != 1 || taggedOn[0] != created.body["arn"] {
		t.Fatalf("TagResource was authorized on %v, not on the new set %v", taggedOn, created.body["arn"])
	}
}

// A client-token replay returns the existing set, so its tags are authorized
// on that set's ARN: an Allow on that ARN alone is enough, and no ARN of a set
// that is never created is evaluated.
func TestCreateReplicationSetReplayAuthorizesTagResourceOnTheExistingSet(t *testing.T) {
	tagged := map[string]any{"regions": map[string]any{"us-east-1": map[string]any{}}, "tags": map[string]any{"a": "b"}, "clientToken": "c1"}
	h := incHarness(t)
	created := incPost(h, "createReplicationSet", tagged)
	expect(t, created, 201, "")
	arn := str(created.body["arn"])
	// Allow CreateReplicationSet on * and ssm-incidents:TagResource on the existing set only.
	var taggedOn []string
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		switch {
		case action == "ssm-incidents:CreateReplicationSet" && resource == "*":
			return "allowed", nil
		case action == "ssm-incidents:TagResource":
			taggedOn = append(taggedOn, resource)
			if resource == arn {
				return "allowed", nil
			}
		}
		return "implicitDeny", nil
	}
	rows, next := incRows(t, h)
	again := incPost(h, "createReplicationSet", tagged)
	expect(t, again, 201, "")
	if again.body["arn"] != arn || len(taggedOn) != 1 || taggedOn[0] != arn {
		t.Fatalf("replay returned %v with TagResource evaluated on %v", again.body["arn"], taggedOn)
	}
	if r, n := incRows(t, h); r != rows || n != next {
		t.Fatal("a replay must store nothing")
	}
}

// A set deleted after TagResource was evaluated on it must not let the same
// request create, and tag, a new set that was never evaluated.
func TestCreateReplicationSetReplayRefusesASetChangedAfterAuthorization(t *testing.T) {
	tagged := map[string]any{"regions": map[string]any{"us-east-1": map[string]any{}}, "tags": map[string]any{"a": "b"}, "clientToken": "c1"}
	h := incHarness(t)
	created := incPost(h, "createReplicationSet", tagged)
	expect(t, created, 201, "")
	arn := str(created.body["arn"])
	var taggedOn []string
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "ssm-incidents:TagResource" {
			taggedOn = append(taggedOn, resource)
			if resource == arn {
				// A DeleteReplicationSet commits after the replay was found.
				if _, err := h.db.Exec("DELETE FROM aws_catalog_resources WHERE arn=?", arn); err != nil {
					return "", err
				}
			}
		}
		return h.policy.authorize(ctx, principal, action, resource)
	}
	rows, next := incRows(t, h)
	expect(t, incPost(h, "createReplicationSet", tagged), 409, "ConflictException")
	// Only the deleted set is gone.
	if r, n := incRows(t, h); r != rows-1 || n != next {
		t.Fatal("a refused create must store nothing")
	}
	// The retry evaluates TagResource on the set it creates.
	retried := incPost(h, "createReplicationSet", tagged)
	expect(t, retried, 201, "")
	if len(taggedOn) != 2 || taggedOn[0] != arn || taggedOn[1] != retried.body["arn"] || retried.body["arn"] == arn {
		t.Fatalf("TagResource evaluated on %v, retry created %v", taggedOn, retried.body["arn"])
	}
}

// A Region whose stored addition time is missing or unreadable cannot be held
// to the 24-hour rule, so deleting it is refused and nothing changes.
func TestReplicationSetRegionDeletionRefusesAnUnreadableAddedTime(t *testing.T) {
	for name, damage := range map[string]string{
		"missing":    `json_remove(document, '$.regionMap."ap-northeast-1".statusUpdateDateTime')`,
		"unreadable": `json_set(document, '$.regionMap."ap-northeast-1".statusUpdateDateTime', 'yesterday')`,
	} {
		t.Run(name, func(t *testing.T) {
			h := incHarness(t)
			arn := incSet(t, h, "us-east-1", "ap-northeast-1")
			h.now = h.now.Add(48 * time.Hour)
			inject(t, h.db, "UPDATE aws_catalog_resources SET document="+damage+" WHERE kind='replicationSet'")
			stored := func() string {
				var document string
				if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE kind='replicationSet'").Scan(&document); err != nil {
					t.Fatal(err)
				}
				return document
			}
			before := stored()
			rows, next := incRows(t, h)
			got := incPost(h, "updateReplicationSet", map[string]any{"arn": arn, "actions": []any{map[string]any{"deleteRegionAction": map[string]any{"regionName": "ap-northeast-1"}}}})
			if got.status != 500 || got.code() != "InternalServerException" || !strings.Contains(got.raw, "The stored replication set cannot be read") {
				t.Fatalf("the deletion must be refused as unreadable: %d %s", got.status, got.raw)
			}
			if r, n := incRows(t, h); stored() != before || r != rows || n != next {
				t.Fatal("a refused Region deletion changed the stored replication set")
			}
		})
	}
}

// The served reference must route an unsigned Scalar "Send": without the
// required X-Simulator-Service default, POST /listIncidentRecords reached the
// S3 path-style router of the server and answered InvalidBucketName.
func TestIncidentServedReferenceRoutesUnsignedRequests(t *testing.T) {
	h := incHarness(t)
	incSet(t, h, "us-east-1")
	plan := incPlan(t, h, "routed", nil)
	arn := incStart(t, h, plan, nil)
	paths := h.engine.OpenAPI()["ssm-incidents"]["paths"].(map[string]any)
	for path, entry := range paths {
		for method, raw := range entry.(map[string]any) {
			params, _ := raw.(map[string]any)["parameters"].([]any)
			found := false
			for _, p := range params {
				p := p.(map[string]any)
				if p["name"] != "X-Simulator-Service" {
					continue
				}
				found = true
				if p["required"] != true || p["example"] != "ssm-incidents" || p["schema"].(map[string]any)["default"] != "ssm-incidents" {
					t.Fatalf("%s %s does not route an unsigned request: %v", method, path, p)
				}
			}
			if !found {
				t.Fatalf("%s %s has no routing header", method, path)
			}
		}
	}
	server := httptest.NewServer(h.engine)
	t.Cleanup(server.Close)
	req, err := http.NewRequest(http.MethodPost, server.URL+"/listIncidentRecords", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Simulator-Service", "ssm-incidents")
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out struct{ IncidentRecordSummaries []struct{ Arn string } }
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil || res.StatusCode != 200 || len(out.IncidentRecordSummaries) != 1 || out.IncidentRecordSummaries[0].Arn != arn {
		t.Fatalf("status %d, %v, %+v", res.StatusCode, err, out)
	}
}

// The service authorization reference lists ssm-incidents:TagResource as a
// dependent action of CreateResponsePlan: tags sent on create are authorized
// on the new plan's ARN, and a create without tags needs no TagResource.
func TestCreateResponsePlanAuthorizesTagResourceOnTheNewPlan(t *testing.T) {
	const plan = "arn:aws:ssm-incidents::000000000000:response-plan/tagged"
	input := func(tags bool) map[string]any {
		in := map[string]any{"name": "tagged", "incidentTemplate": map[string]any{"title": "t", "impact": 3}}
		if tags {
			in["tags"] = map[string]any{"team": "a"}
		}
		return in
	}
	for _, c := range []struct {
		name   string
		tags   bool
		tag    string
		status int
	}{
		{"allowed", true, "allowed", 200},
		{"implicit deny", true, "implicitDeny", 403},
		{"explicit deny", true, "explicitDeny", 403},
		{"no tags needs no TagResource", false, "explicitDeny", 200},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := incHarness(t)
			var tagged []string
			h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
				switch action {
				case "ssm-incidents:CreateResponsePlan":
					return "allowed", nil
				case "ssm-incidents:TagResource":
					tagged = append(tagged, resource)
					return c.tag, nil
				}
				return "implicitDeny", nil
			}
			rows, next := incRows(t, h)
			reply := incPost(h, "createResponsePlan", input(c.tags))
			if c.status != 200 {
				expect(t, reply, 403, "AccessDeniedException")
				if r, n := incRows(t, h); r != rows || n != next {
					t.Fatal("a create denied for its tags must store nothing")
				}
			} else if reply.status != 200 && reply.status != 201 {
				t.Fatalf("create: %d %v", reply.status, reply.body)
			}
			if want := map[bool]int{true: 1, false: 0}[c.tags]; len(tagged) != want || (want == 1 && tagged[0] != plan) {
				t.Fatalf("TagResource evaluated on %v", tagged)
			}
		})
	}
}

// The service authorization reference lists iam:PassRole as a dependent
// action of CreateResponsePlan and UpdateResponsePlan for the Automation
// role of a plan's actions. A denied role stores and changes nothing.
func TestResponsePlanPassRoleOnAutomationRoles(t *testing.T) {
	const roleA, roleB = "arn:aws:iam::000000000000:role/runbook-a", "arn:aws:iam::000000000000:role/runbook-b"
	h0 := incHarness(t)
	expect(t, incPost(h0, "createResponsePlan", map[string]any{"name": "two", "incidentTemplate": map[string]any{"title": "t", "impact": 3},
		"actions": []any{map[string]any{"ssmAutomation": map[string]any{"roleArn": roleA, "documentName": "d"}}, map[string]any{"ssmAutomation": map[string]any{"roleArn": roleB, "documentName": "d"}}}}), 400, "ValidationException")
	actions := func(roles ...string) []any {
		out := []any{}
		for _, r := range roles {
			out = append(out, map[string]any{"ssmAutomation": map[string]any{"roleArn": r, "documentName": "AWS-RestartEC2Instance"}})
		}
		return out
	}
	for _, c := range []struct {
		name     string
		decision string
		ok       bool
	}{{"allowed", "allowed", true}, {"implicit deny", "implicitDeny", false}, {"explicit deny", "explicitDeny", false}} {
		t.Run(c.name, func(t *testing.T) {
			h := incHarness(t)
			var passed []string
			h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
				switch {
				case action == "iam:PassRole":
					passed = append(passed, resource)
					if resource == roleB {
						return c.decision, nil
					}
					return "allowed", nil
				case strings.HasPrefix(action, "ssm-incidents:"):
					return "allowed", nil
				}
				return "implicitDeny", nil
			}
			create := map[string]any{"name": "runbook", "incidentTemplate": map[string]any{"title": "t", "impact": 3}, "actions": actions(roleB)}
			rows, next := incRows(t, h)
			reply := incPost(h, "createResponsePlan", create)
			if !c.ok {
				expect(t, reply, 403, "AccessDeniedException")
				if r, n := incRows(t, h); r != rows || n != next {
					t.Fatal("a create denied for its role must store nothing")
				}
			} else if reply.status != 200 && reply.status != 201 {
				t.Fatalf("create: %d %v", reply.status, reply.body)
			}
			if len(passed) != 1 || passed[0] != roleB {
				t.Fatalf("PassRole evaluated on %v", passed)
			}
			// UpdateResponsePlan: a plan without actions gains roleB.
			plan := incPlan(t, h, "plain", nil)
			passed = nil
			update := incPost(h, "updateResponsePlan", map[string]any{"arn": plan, "actions": actions(roleB)})
			got := incGet(h, "getResponsePlan", "arn", plan)
			if c.ok {
				expect(t, update, 204, "")
				if a, _ := got.body["actions"].([]any); len(a) != 1 {
					t.Fatalf("actions not stored: %v", got.body)
				}
			} else {
				expect(t, update, 403, "AccessDeniedException")
				if _, has := got.body["actions"]; has {
					t.Fatalf("a denied update changed the plan: %v", got.body)
				}
			}
			if len(passed) != 1 || passed[0] != roleB {
				t.Fatalf("PassRole evaluated on %v", passed)
			}
			// An update without actions passes no role.
			passed = nil
			expect(t, incPost(h, "updateResponsePlan", map[string]any{"arn": plan, "displayName": "x"}), 204, "")
			if len(passed) != 0 {
				t.Fatalf("PassRole evaluated on %v", passed)
			}
		})
	}
}

// UpdateResponsePlan needs ssm-incidents:TagResource for incidentTemplateTags,
// because later incidents carry them.
func TestUpdateResponsePlanChangesTheTemplateAndAuthorizesItsTags(t *testing.T) {
	h := incHarness(t)
	incSet(t, h, "us-east-1")
	plan := incPlan(t, h, "fixed", nil)
	change := map[string]any{"arn": plan, "incidentTemplateTitle": "New", "incidentTemplateDedupeString": "d", "incidentTemplateTags": map[string]any{"k": "v"}}
	h.policy.deny["ssm-incidents:TagResource"] = true
	expect(t, incPost(h, "updateResponsePlan", change), 403, "AccessDeniedException")
	if got := incGet(h, "getResponsePlan", "arn", plan); got.body["incidentTemplate"].(map[string]any)["title"] != "Outage" {
		t.Fatalf("a denied update changed the plan: %v", got.body)
	}
	delete(h.policy.deny, "ssm-incidents:TagResource")
	expect(t, incPost(h, "updateResponsePlan", change), 204, "")
	incident := incStart(t, h, plan, nil)
	record := incGet(h, "getIncidentRecord", "arn", incident).body["incidentRecord"].(map[string]any)
	tags := h.rest("ssm-incidents", "GET", "/tags/"+url.PathEscape(incident), nil).body["tags"].(map[string]any)
	if record["title"] != "New" || record["dedupeString"] != "d" || fmt.Sprint(record["impact"]) != "3" || tags["k"] != "v" {
		t.Fatalf("record %v, tags %v", record, tags)
	}
}
