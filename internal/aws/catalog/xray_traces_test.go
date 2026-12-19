package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

func xrayHarness(t *testing.T) *harness {
	t.Helper()
	return newHarness(t, xray)
}

// xrayCall sends one X-Ray operation signed for a Region.
func xrayCall(h *harness, region, path string, input any) reply {
	h.t.Helper()
	body, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", path, bytes.NewReader(body))
	sign(req, "xray", region)
	return h.do(req)
}

func xrayTraceID(at time.Time, n int) string {
	return fmt.Sprintf("1-%08x-%024x", at.Unix(), n)
}

// xrayDocument builds a completed segment; a nil member value removes it.
func xrayDocument(t *testing.T, trace, id string, members map[string]any) string {
	t.Helper()
	document := map[string]any{"trace_id": trace, "id": id, "name": "checkout", "start_time": 10, "end_time": 11}
	for key, value := range members {
		if value == nil {
			delete(document, key)
		} else {
			document[key] = value
		}
	}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// xrayPut sends documents and returns the UnprocessedTraceSegments list.
func xrayPut(t *testing.T, h *harness, region string, documents ...string) []any {
	t.Helper()
	list := make([]any, len(documents))
	for i, document := range documents {
		list[i] = document
	}
	r := xrayCall(h, region, "/TraceSegments", map[string]any{"TraceSegmentDocuments": list})
	expect(t, r, 200, "")
	unprocessed, ok := r.body["UnprocessedTraceSegments"].([]any)
	if !ok || len(r.body) != 1 {
		t.Fatalf("PutTraceSegments must return only UnprocessedTraceSegments: %s", r.raw)
	}
	return unprocessed
}

func xrayAccept(t *testing.T, h *harness, region string, documents ...string) {
	t.Helper()
	if unprocessed := xrayPut(t, h, region, documents...); len(unprocessed) != 0 {
		t.Fatalf("documents were refused: %v", unprocessed)
	}
}

// xrayRows counts the stored traces and segments of one Region.
func xrayRows(t *testing.T, h *harness, region string) (traces, segments int) {
	t.Helper()
	if err := h.db.QueryRow("SELECT count(*) FROM aws_xray_traces WHERE region=?", region).Scan(&traces); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow("SELECT count(*) FROM aws_xray_segments s JOIN aws_xray_traces t ON t.seq=s.trace WHERE t.region=?", region).Scan(&segments); err != nil {
		t.Fatal(err)
	}
	return traces, segments
}

func xrayNumber(t *testing.T, value any) float64 {
	t.Helper()
	number, ok := value.(json.Number)
	if !ok {
		t.Fatalf("want a JSON number, got %T %v", value, value)
	}
	f, err := number.Float64()
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func xrayWindow(from, to time.Time) map[string]any {
	return map[string]any{"StartTime": from.Unix(), "EndTime": to.Unix()}
}

func xraySummaryIDs(t *testing.T, r reply) []string {
	t.Helper()
	expect(t, r, 200, "")
	ids := []string{}
	for _, item := range r.body["TraceSummaries"].([]any) {
		ids = append(ids, str(item.(map[string]any)["Id"]))
	}
	return ids
}

func xrayBatch(h *harness, region string, ids ...string) reply {
	list := make([]any, len(ids))
	for i, id := range ids {
		list[i] = id
	}
	return xrayCall(h, region, "/Traces", map[string]any{"TraceIds": list})
}

func TestXRayTraceSegmentsAreStoredAndReadThroughOfficialShapes(t *testing.T) {
	h := xrayHarness(t)
	at := h.now.Add(-time.Minute)
	base := float64(at.Unix())
	trace := xrayTraceID(at, 1)
	root := xrayDocument(t, trace, "aaaaaaaaaaaaaaaa", map[string]any{
		"start_time": base, "end_time": base + 1.5, "fault": true, "user": "alice",
		"annotations": map[string]any{"tier": "gold", "retries": 2, "cached": false},
		"http": map[string]any{
			"request":  map[string]any{"url": "https://shop.example/cart", "method": "POST", "user_agent": "curl/8", "client_ip": "203.0.113.7", "x_forwarded_for": true},
			"response": map[string]any{"status": 502, "content_length": 12},
		},
		"subsegments": []any{map[string]any{"id": "cccccccccccccccc", "name": "db", "start_time": base, "end_time": base + 1, "throttle": true, "annotations": map[string]any{"nested": "ignored"}}},
	})
	child := xrayDocument(t, trace, "bbbbbbbbbbbbbbbb", map[string]any{
		"name": "inventory", "parent_id": "aaaaaaaaaaaaaaaa", "start_time": base + 0.25, "end_time": base + 2.25, "throttle": true,
		"error": true, "user": "bob", "annotations": map[string]any{"tier": "silver"},
		"http": map[string]any{"response": map[string]any{"status": 429}},
	})
	xrayAccept(t, h, "us-east-1", child, root)

	missing := xrayTraceID(at, 2)
	got := xrayBatch(h, "us-east-1", trace, missing, "not-a-trace-id", trace)
	expect(t, got, 200, "")
	if len(got.body) != 2 || !reflect.DeepEqual(got.body["UnprocessedTraceIds"], []any{missing, "not-a-trace-id"}) {
		t.Fatalf("unknown and malformed IDs must be reported once each: %s", got.raw)
	}
	traces := got.body["Traces"].([]any)
	if len(traces) != 1 {
		t.Fatalf("a repeated trace ID must be returned once: %s", got.raw)
	}
	found := traces[0].(map[string]any)
	if len(found) != 4 || found["Id"] != trace || found["LimitExceeded"] != false || xrayNumber(t, found["Duration"]) != 2.25 {
		t.Fatalf("trace %v", found)
	}
	wantSegments := []any{
		map[string]any{"Id": "aaaaaaaaaaaaaaaa", "Document": root},
		map[string]any{"Id": "bbbbbbbbbbbbbbbb", "Document": child},
	}
	if !reflect.DeepEqual(found["Segments"], wantSegments) {
		t.Fatalf("segments must carry the stored text ordered by ID: %v", found["Segments"])
	}

	listed := xrayCall(h, "us-east-1", "/TraceSummaries", xrayWindow(h.now.Add(-time.Hour), h.now))
	expect(t, listed, 200, "")
	if len(listed.body) != 3 || xrayNumber(t, listed.body["TracesProcessedCount"]) != 1 || xrayNumber(t, listed.body["ApproximateTime"]) != float64(h.now.Add(-time.Hour).Unix()) {
		t.Fatalf("summary page %s", listed.raw)
	}
	summary := listed.body["TraceSummaries"].([]any)[0].(map[string]any)
	members := []string{}
	for name := range summary {
		members = append(members, name)
	}
	sort.Strings(members)
	// Only members computed from stored segments may appear.
	if want := []string{"Annotations", "Duration", "HasError", "HasFault", "HasThrottle", "Http", "Id", "IsPartial", "ResponseTime", "StartTime", "Users"}; !reflect.DeepEqual(members, want) {
		t.Fatalf("summary members %v, want %v", members, want)
	}
	if summary["Id"] != trace || xrayNumber(t, summary["StartTime"]) != base || xrayNumber(t, summary["Duration"]) != 2.25 || xrayNumber(t, summary["ResponseTime"]) != 1.5 {
		t.Fatalf("summary times %v", summary)
	}
	// Fault and error describe the root segment; throttle describes any segment.
	if summary["HasFault"] != true || summary["HasError"] != false || summary["HasThrottle"] != true || summary["IsPartial"] != false {
		t.Fatalf("summary flags %v", summary)
	}
	wantHTTP := map[string]any{"HttpURL": "https://shop.example/cart", "HttpMethod": "POST", "UserAgent": "curl/8", "ClientIp": "203.0.113.7", "HttpStatus": json.Number("502")}
	if !reflect.DeepEqual(summary["Http"], wantHTTP) {
		t.Fatalf("summary http %v", summary["Http"])
	}
	if want := []any{map[string]any{"UserName": "alice"}, map[string]any{"UserName": "bob"}}; !reflect.DeepEqual(summary["Users"], want) {
		t.Fatalf("summary users %v", summary["Users"])
	}
	value := func(member string, v any) any { return map[string]any{"AnnotationValue": map[string]any{member: v}} }
	wantAnnotations := map[string]any{
		"tier":    []any{value("StringValue", "gold"), value("StringValue", "silver")},
		"retries": []any{value("NumberValue", json.Number("2"))},
		"cached":  []any{value("BooleanValue", false)},
	}
	if !reflect.DeepEqual(summary["Annotations"], wantAnnotations) {
		t.Fatalf("summary annotations %v", summary["Annotations"])
	}
}

func TestXRayTraceWithoutRootOmitsRootMembers(t *testing.T) {
	h := xrayHarness(t)
	at := h.now.Add(-time.Minute)
	base := float64(at.Unix())
	trace := xrayTraceID(at, 1)
	xrayAccept(t, h, "us-east-1", xrayDocument(t, trace, "bbbbbbbbbbbbbbbb", map[string]any{
		"parent_id": "aaaaaaaaaaaaaaaa", "start_time": base, "end_time": base + 1, "fault": true, "error": true,
		"http": map[string]any{"response": map[string]any{"status": 500}},
	}))
	listed := xrayCall(h, "us-east-1", "/TraceSummaries", xrayWindow(h.now.Add(-time.Hour), h.now))
	expect(t, listed, 200, "")
	summary := listed.body["TraceSummaries"].([]any)[0].(map[string]any)
	for _, member := range []string{"HasFault", "HasError", "ResponseTime", "Http", "Users", "Annotations"} {
		if _, present := summary[member]; present {
			t.Fatalf("%s cannot be computed without a root segment: %v", member, summary)
		}
	}
	if xrayNumber(t, summary["Duration"]) != 1 || summary["HasThrottle"] != false || summary["IsPartial"] != false {
		t.Fatalf("summary %v", summary)
	}
}

func TestXRayRefusedSegmentDocumentChangesNothing(t *testing.T) {
	h := xrayHarness(t)
	at := h.now.Add(-time.Minute)
	trace := xrayTraceID(at, 0xbad)
	const id = "0123456789abcdef"
	with := func(members map[string]any) string { return xrayDocument(t, trace, id, members) }
	deep := strings.Repeat(`{"a":`, 70) + "1" + strings.Repeat("}", 70)
	cases := []struct {
		name, document, code, id string
	}{
		{"truncated JSON", `{"id":`, "ParseError", ""},
		{"array of subsegments", "[" + with(nil) + "]", "ParseError", ""},
		{"JSON string", `"segment"`, "ParseError", ""},
		{"two JSON values", with(nil) + with(nil), "ParseError", ""},
		{"repeated member name", `{"id":"0123456789abcdef","id":"0123456789abcdef","trace_id":"` + trace + `","name":"a","start_time":1,"end_time":2}`, "ParseError", ""},
		{"nesting beyond the bound", with(map[string]any{"metadata": json.RawMessage(deep)}), "ParseError", ""},
		{"independent subsegment", with(map[string]any{"type": "subsegment", "parent_id": "aaaaaaaaaaaaaaaa"}), "UnsupportedDocument", id},
		{"missing id", with(map[string]any{"id": nil}), "InvalidId", ""},
		{"uppercase id", with(map[string]any{"id": "0123456789ABCDEF"}), "InvalidId", "0123456789ABCDEF"},
		{"short id", with(map[string]any{"id": "0123456789abcde"}), "InvalidId", "0123456789abcde"},
		{"numeric id", with(map[string]any{"id": 7}), "InvalidId", ""},
		{"64 character id is echoed", with(map[string]any{"id": strings.Repeat("a", 64)}), "InvalidId", strings.Repeat("a", 64)},
		{"longer id is not echoed", with(map[string]any{"id": strings.Repeat("a", 65)}), "InvalidId", ""},
		{"missing trace_id", with(map[string]any{"trace_id": nil}), "InvalidTraceId", id},
		{"trace_id version 2", with(map[string]any{"trace_id": "2" + trace[1:]}), "InvalidTraceId", id},
		{"uppercase trace_id", with(map[string]any{"trace_id": strings.ToUpper(trace)}), "InvalidTraceId", id},
		{"short trace_id", with(map[string]any{"trace_id": trace[:len(trace)-1]}), "InvalidTraceId", id},
		{"missing name", with(map[string]any{"name": nil}), "InvalidName", id},
		{"empty name", with(map[string]any{"name": ""}), "InvalidName", id},
		{"201 character name", with(map[string]any{"name": strings.Repeat("é", 201)}), "InvalidName", id},
		{"numeric name", with(map[string]any{"name": 5}), "InvalidName", id},
		{"missing start_time", with(map[string]any{"start_time": nil}), "InvalidStartTime", id},
		{"string start_time", with(map[string]any{"start_time": "10"}), "InvalidStartTime", id},
		{"negative start_time", with(map[string]any{"start_time": -1}), "InvalidStartTime", id},
		{"overflowing start_time", with(map[string]any{"start_time": json.RawMessage("1e400")}), "InvalidStartTime", id},
		{"missing end_time", with(map[string]any{"end_time": nil}), "InvalidEndTime", id},
		{"end before start", with(map[string]any{"end_time": 9.999}), "InvalidEndTime", id},
		{"string end_time", with(map[string]any{"end_time": "11"}), "InvalidEndTime", id},
		{"in progress with end_time", with(map[string]any{"in_progress": true}), "InvalidEndTime", id},
		{"not in progress without end_time", with(map[string]any{"in_progress": false, "end_time": nil}), "InvalidEndTime", id},
		{"string in_progress", with(map[string]any{"in_progress": "true"}), "InvalidMember", id},
		{"malformed parent_id", with(map[string]any{"parent_id": "root"}), "InvalidParentId", id},
		{"string fault", with(map[string]any{"fault": "true"}), "InvalidMember", id},
		{"numeric error", with(map[string]any{"error": 1}), "InvalidMember", id},
		{"null throttle", with(map[string]any{"throttle": json.RawMessage("null")}), "InvalidMember", id},
		{"numeric user", with(map[string]any{"user": 7}), "InvalidMember", id},
		{"empty user", with(map[string]any{"user": ""}), "InvalidMember", id},
		{"annotations list", with(map[string]any{"annotations": []any{"a"}}), "InvalidMember", id},
		{"nested annotation", with(map[string]any{"annotations": map[string]any{"k": map[string]any{"n": 1}}}), "InvalidMember", id},
		{"null annotation", with(map[string]any{"annotations": map[string]any{"k": json.RawMessage("null")}}), "InvalidMember", id},
		{"overflowing annotation", with(map[string]any{"annotations": map[string]any{"k": json.RawMessage("1e400")}}), "InvalidMember", id},
		{"string http", with(map[string]any{"http": "GET /"}), "InvalidMember", id},
		{"string http request", with(map[string]any{"http": map[string]any{"request": "GET /"}}), "InvalidMember", id},
		{"list http response", with(map[string]any{"http": map[string]any{"response": []any{200}}}), "InvalidMember", id},
		{"numeric http url", with(map[string]any{"http": map[string]any{"request": map[string]any{"url": 5}}}), "InvalidMember", id},
		{"string http status", with(map[string]any{"http": map[string]any{"response": map[string]any{"status": "200"}}}), "InvalidMember", id},
		{"fractional http status", with(map[string]any{"http": map[string]any{"response": map[string]any{"status": 200.5}}}), "InvalidMember", id},
	}
	for i, c := range cases {
		good := xrayTraceID(at, i+1)
		unprocessed := xrayPut(t, h, "us-east-1", c.document, xrayDocument(t, good, "aaaaaaaaaaaaaaaa", nil))
		if len(unprocessed) != 1 {
			t.Fatalf("%s: want one refusal, got %v", c.name, unprocessed)
		}
		entry := unprocessed[0].(map[string]any)
		gotID, hasID := entry["Id"]
		if entry["ErrorCode"] != c.code || str(entry["Message"]) == "" || hasID != (c.id != "") || hasID && gotID != c.id {
			t.Fatalf("%s: want %s for %q, got %v", c.name, c.code, c.id, entry)
		}
		// The valid document of the same request is stored; the refused one leaves no row.
		if traces, segments := xrayRows(t, h, "us-east-1"); traces != i+1 || segments != i+1 {
			t.Fatalf("%s: stored %d traces and %d segments, want %d", c.name, traces, segments, i+1)
		}
		expect(t, xrayBatch(h, "us-east-1", good), 200, "")
	}
	if got := xrayBatch(h, "us-east-1", trace); !reflect.DeepEqual(got.body["UnprocessedTraceIds"], []any{trace}) {
		t.Fatalf("a refused document must not create its trace: %s", got.raw)
	}

	// Refusals keep the input order and a request without a valid document writes nothing.
	before, _ := xrayRows(t, h, "us-east-1")
	unprocessed := xrayPut(t, h, "us-east-1", with(map[string]any{"name": ""}), `{`, with(map[string]any{"id": "short"}))
	codes := []string{}
	for _, item := range unprocessed {
		codes = append(codes, str(item.(map[string]any)["ErrorCode"]))
	}
	if after, _ := xrayRows(t, h, "us-east-1"); after != before || !reflect.DeepEqual(codes, []string{"InvalidName", "ParseError", "InvalidId"}) {
		t.Fatalf("refusals %v, traces %d -> %d", codes, before, after)
	}

	// A name of exactly 200 characters and optional members of the right type are accepted.
	xrayAccept(t, h, "us-east-1", xrayDocument(t, xrayTraceID(at, 0xfff), id, map[string]any{
		"name": strings.Repeat("é", 200), "in_progress": false, "fault": false, "metadata": json.RawMessage(strings.Repeat(`{"a":`, 60) + "1" + strings.Repeat("}", 60)),
	}))
}

func TestXRayInProgressSegmentIsReplacedByItsCompletion(t *testing.T) {
	h := xrayHarness(t)
	at := h.now.Add(-time.Minute)
	base := float64(at.Unix())
	trace := xrayTraceID(at, 1)
	open := xrayDocument(t, trace, "aaaaaaaaaaaaaaaa", map[string]any{"start_time": base, "end_time": nil, "in_progress": true})
	xrayAccept(t, h, "us-east-1", open)
	window := xrayWindow(h.now.Add(-time.Hour), h.now)
	summary := xrayCall(h, "us-east-1", "/TraceSummaries", window).body["TraceSummaries"].([]any)[0].(map[string]any)
	if summary["IsPartial"] != true || summary["Duration"] != nil || summary["ResponseTime"] != nil {
		t.Fatalf("an in-progress trace has no duration yet: %v", summary)
	}
	if found := xrayBatch(h, "us-east-1", trace).body["Traces"].([]any)[0].(map[string]any); found["Duration"] != nil || found["Segments"].([]any)[0].(map[string]any)["Document"] != open {
		t.Fatalf("in-progress trace %v", found)
	}

	done := xrayDocument(t, trace, "aaaaaaaaaaaaaaaa", map[string]any{"start_time": base, "end_time": base + 3})
	xrayAccept(t, h, "us-east-1", done)
	if traces, segments := xrayRows(t, h, "us-east-1"); traces != 1 || segments != 1 {
		t.Fatalf("the completion must replace the in-progress segment, stored %d/%d", traces, segments)
	}
	found := xrayBatch(h, "us-east-1", trace).body["Traces"].([]any)[0].(map[string]any)
	if segments := found["Segments"].([]any); len(segments) != 1 || segments[0].(map[string]any)["Document"] != done || xrayNumber(t, found["Duration"]) != 3 {
		t.Fatalf("completed trace %v", found)
	}
	summary = xrayCall(h, "us-east-1", "/TraceSummaries", window).body["TraceSummaries"].([]any)[0].(map[string]any)
	if summary["IsPartial"] != false || xrayNumber(t, summary["Duration"]) != 3 || xrayNumber(t, summary["ResponseTime"]) != 3 {
		t.Fatalf("completed summary %v", summary)
	}
}

// xraySized pads a valid document to an exact byte length.
func xraySized(t *testing.T, trace, id string, size int) string {
	t.Helper()
	empty := xrayDocument(t, trace, id, map[string]any{"metadata": map[string]any{"pad": ""}})
	document := xrayDocument(t, trace, id, map[string]any{"metadata": map[string]any{"pad": strings.Repeat("x", size-len(empty))}})
	if len(document) != size {
		t.Fatalf("padded document is %d bytes, want %d", len(document), size)
	}
	return document
}

func TestXRaySegmentAndTraceLimitsRefuseWithoutEvicting(t *testing.T) {
	h := xrayHarness(t)
	at := h.now.Add(-time.Minute)
	trace := xrayTraceID(at, 1)

	// A document of exactly 64 KiB is stored; one more byte is refused.
	xrayAccept(t, h, "us-east-1", xraySized(t, trace, "0000000000000000", xrayMaxSegmentBytes))
	refused := xrayPut(t, h, "us-east-1", xraySized(t, trace, "0000000000000001", xrayMaxSegmentBytes+1))
	if len(refused) != 1 || refused[0].(map[string]any)["ErrorCode"] != "SegmentTooLarge" || refused[0].(map[string]any)["Id"] != nil {
		t.Fatalf("oversize document %v", refused)
	}

	// A trace holds 100 segments; the 101st is refused and a replacement is not.
	documents := []string{}
	for i := 1; i < xrayMaxTraceSegments; i++ {
		documents = append(documents, xrayDocument(t, trace, fmt.Sprintf("%016x", i), nil))
	}
	xrayAccept(t, h, "us-east-1", documents...)
	extra := xrayDocument(t, trace, fmt.Sprintf("%016x", xrayMaxTraceSegments), nil)
	other := xrayDocument(t, xrayTraceID(at, 2), "aaaaaaaaaaaaaaaa", nil)
	refused = xrayPut(t, h, "us-east-1", extra, other)
	if len(refused) != 1 || refused[0].(map[string]any)["ErrorCode"] != "SegmentLimitExceeded" || refused[0].(map[string]any)["Id"] != fmt.Sprintf("%016x", xrayMaxTraceSegments) {
		t.Fatalf("segment cap %v", refused)
	}
	xrayAccept(t, h, "us-east-1", xrayDocument(t, trace, "0000000000000001", map[string]any{"name": "replaced"}))
	if traces, segments := xrayRows(t, h, "us-east-1"); traces != 2 || segments != xrayMaxTraceSegments+1 {
		t.Fatalf("stored %d traces and %d segments", traces, segments)
	}
	if got := xrayBatch(h, "us-east-1", trace).body["Traces"].([]any)[0].(map[string]any)["Segments"].([]any); len(got) != xrayMaxTraceSegments {
		t.Fatalf("the capped trace must keep its %d segments, got %d", xrayMaxTraceSegments, len(got))
	}
	// The cap counts one Region's segments: the same trace ID is empty elsewhere.
	xrayAccept(t, h, "ap-northeast-1", extra)
	if traces, segments := xrayRows(t, h, "ap-northeast-1"); traces != 1 || segments != 1 {
		t.Fatalf("another Region stored %d traces and %d segments", traces, segments)
	}
}

func TestXRayRegionTraceLimitRefusesNewTracesWithoutEvicting(t *testing.T) {
	h := xrayHarness(t)
	at := h.now.Add(-time.Minute)
	oldest := xrayTraceID(at, 1)
	xrayAccept(t, h, "us-east-1", xrayDocument(t, oldest, "aaaaaaaaaaaaaaaa", nil))
	// Fill the Region to one below its cap directly; the boundary goes through the API.
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO aws_xray_traces(region,trace_id,epoch,updated_ms) SELECT 'us-east-1', printf('1-%08x-%024x', ?, i), ?, ? FROM n`,
		xrayMaxRegionTraces-1, at.Unix(), at.Unix(), h.now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`INSERT INTO aws_xray_segments(trace,id,document,bytes) SELECT seq,'aaaaaaaaaaaaaaaa','{}',2 FROM aws_xray_traces WHERE trace_id<>?`, oldest); err != nil {
		t.Fatal(err)
	}
	last := xrayTraceID(at, xrayMaxRegionTraces)
	over := xrayTraceID(at, xrayMaxRegionTraces+1)
	refused := xrayPut(t, h, "us-east-1",
		xrayDocument(t, last, "aaaaaaaaaaaaaaaa", nil),
		xrayDocument(t, over, "aaaaaaaaaaaaaaaa", nil),
		xrayDocument(t, oldest, "bbbbbbbbbbbbbbbb", nil))
	if len(refused) != 1 || refused[0].(map[string]any)["ErrorCode"] != "TraceLimitExceeded" {
		t.Fatalf("trace cap %v", refused)
	}
	if traces, _ := xrayRows(t, h, "us-east-1"); traces != xrayMaxRegionTraces {
		t.Fatalf("stored %d traces, want %d", traces, xrayMaxRegionTraces)
	}
	got := xrayBatch(h, "us-east-1", oldest, last, over)
	if !reflect.DeepEqual(got.body["UnprocessedTraceIds"], []any{over}) || len(got.body["Traces"].([]any)) != 2 {
		t.Fatalf("the oldest trace must survive the full Region: %s", got.raw)
	}
	if segments := got.body["Traces"].([]any)[0].(map[string]any)["Segments"].([]any); len(segments) != 2 {
		t.Fatalf("an existing trace still accepts segments at the cap: %v", segments)
	}
	// Another Region has its own budget.
	xrayAccept(t, h, "ap-northeast-1", xrayDocument(t, over, "aaaaaaaaaaaaaaaa", nil))
}

func TestXRayRegionByteLimitRefusesWithoutEvicting(t *testing.T) {
	h := xrayHarness(t)
	at := h.now.Add(-time.Minute)
	first := xrayTraceID(at, 1)
	big := xraySized(t, first, "0000000000000000", xrayMaxSegmentBytes)
	xrayAccept(t, h, "us-east-1", big)
	// Fill the Region to one full document below its byte budget.
	full := xrayMaxRegionBytes / xrayMaxSegmentBytes
	for i := 1; i < full-1; i++ {
		trace := xrayTraceID(at, 1+i/xrayMaxTraceSegments)
		var seq int64
		if err := h.db.QueryRow(`INSERT INTO aws_xray_traces(region,trace_id,epoch,updated_ms) VALUES('us-east-1',?,?,?)
			ON CONFLICT(region,trace_id) DO UPDATE SET updated_ms=excluded.updated_ms RETURNING seq`, trace, at.Unix(), h.now.UnixMilli()).Scan(&seq); err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprintf("%016x", i)
		if _, err := h.db.Exec("INSERT INTO aws_xray_segments(trace,id,document,bytes) VALUES(?,?,?,?)", seq, id, xraySized(t, trace, id, xrayMaxSegmentBytes), xrayMaxSegmentBytes); err != nil {
			t.Fatal(err)
		}
	}
	fresh := xrayTraceID(at, 0xaaa)
	xrayAccept(t, h, "us-east-1", xraySized(t, fresh, "aaaaaaaaaaaaaaaa", xrayMaxSegmentBytes))
	small := xrayDocument(t, xrayTraceID(at, 0xbbb), "bbbbbbbbbbbbbbbb", nil)
	refused := xrayPut(t, h, "us-east-1", small)
	if len(refused) != 1 || refused[0].(map[string]any)["ErrorCode"] != "StorageLimitExceeded" || refused[0].(map[string]any)["Id"] != "bbbbbbbbbbbbbbbb" {
		t.Fatalf("byte budget %v", refused)
	}
	if got := xrayBatch(h, "us-east-1", first, xrayTraceID(at, 0xbbb)); !reflect.DeepEqual(got.body["UnprocessedTraceIds"], []any{xrayTraceID(at, 0xbbb)}) ||
		got.body["Traces"].([]any)[0].(map[string]any)["Segments"].([]any)[0].(map[string]any)["Document"] != big {
		t.Fatalf("the full Region must keep its oldest document and store no new trace: %.200s", got.raw)
	}
	// Replacing a stored document with a smaller one frees its bytes.
	xrayAccept(t, h, "us-east-1", xrayDocument(t, fresh, "aaaaaaaaaaaaaaaa", nil))
	xrayAccept(t, h, "us-east-1", small)
	xrayAccept(t, h, "ap-northeast-1", small)
	// The budget is counted across the documents of one request: the first
	// fills the Region exactly and the second is refused.
	var used int
	if err := h.db.QueryRow("SELECT sum(s.bytes) FROM aws_xray_segments s JOIN aws_xray_traces t ON t.seq=s.trace WHERE t.region='us-east-1'").Scan(&used); err != nil {
		t.Fatal(err)
	}
	exact := xraySized(t, xrayTraceID(at, 0xccc), "cccccccccccccccc", xrayMaxRegionBytes-used)
	refused = xrayPut(t, h, "us-east-1", exact, xrayDocument(t, xrayTraceID(at, 0xddd), "dddddddddddddddd", nil))
	if len(refused) != 1 || refused[0].(map[string]any)["ErrorCode"] != "StorageLimitExceeded" || refused[0].(map[string]any)["Id"] != "dddddddddddddddd" {
		t.Fatalf("byte budget within one request %v", refused)
	}
}

func TestXRayTraceIDTimeWindowFollowsTheSimulatorClock(t *testing.T) {
	h := xrayHarness(t)
	cases := []struct {
		name   string
		at     time.Time
		accept bool
	}{
		{"exactly 30 days old", h.now.Add(-30 * 24 * time.Hour), true},
		{"30 days and one second old", h.now.Add(-30*24*time.Hour - time.Second), false},
		{"exactly 5 minutes ahead", h.now.Add(5 * time.Minute), true},
		{"5 minutes and one second ahead", h.now.Add(5*time.Minute + time.Second), false},
	}
	for i, c := range cases {
		trace := xrayTraceID(c.at, i+1)
		unprocessed := xrayPut(t, h, "us-east-1", xrayDocument(t, trace, "aaaaaaaaaaaaaaaa", nil))
		if c.accept != (len(unprocessed) == 0) {
			t.Fatalf("%s: accept=%v, got %v", c.name, c.accept, unprocessed)
		}
		if !c.accept && (unprocessed[0].(map[string]any)["ErrorCode"] != "TraceIdTimeOutOfRange" || unprocessed[0].(map[string]any)["Id"] != "aaaaaaaaaaaaaaaa") {
			t.Fatalf("%s: %v", c.name, unprocessed)
		}
		stored := len(xrayBatch(h, "us-east-1", trace).body["Traces"].([]any)) == 1
		if stored != c.accept {
			t.Fatalf("%s: stored=%v", c.name, stored)
		}
	}
}

func TestXRayExpiredTracesAreNeverReturnedAndPrunedByTheNextWrite(t *testing.T) {
	h := xrayHarness(t)
	written := h.now
	trace := xrayTraceID(written, 1)
	document := xrayDocument(t, trace, "aaaaaaaaaaaaaaaa", nil)
	xrayAccept(t, h, "us-east-1", document)
	xrayAccept(t, h, "ap-northeast-1", document)
	window := xrayWindow(written.Add(-time.Hour), written.Add(time.Hour))

	h.now = written.Add(30 * 24 * time.Hour)
	if got := xrayBatch(h, "us-east-1", trace); len(got.body["Traces"].([]any)) != 1 {
		t.Fatalf("a trace exactly 30 days old is still returned: %s", got.raw)
	}
	if ids := xraySummaryIDs(t, xrayCall(h, "us-east-1", "/TraceSummaries", window)); !reflect.DeepEqual(ids, []string{trace}) {
		t.Fatalf("summaries at 30 days %v", ids)
	}

	h.now = h.now.Add(time.Second)
	for _, region := range []string{"us-east-1", "ap-northeast-1"} {
		got := xrayBatch(h, region, trace)
		expect(t, got, 200, "")
		if len(got.body["Traces"].([]any)) != 0 || !reflect.DeepEqual(got.body["UnprocessedTraceIds"], []any{trace}) {
			t.Fatalf("%s returned an expired trace: %s", region, got.raw)
		}
		for _, kind := range []string{"TraceId", "Event"} {
			query := xrayWindow(written.Add(-time.Hour), written.Add(time.Hour))
			query["TimeRangeType"] = kind
			listed := xrayCall(h, region, "/TraceSummaries", query)
			if ids := xraySummaryIDs(t, listed); len(ids) != 0 || xrayNumber(t, listed.body["TracesProcessedCount"]) != 0 {
				t.Fatalf("%s %s summaries returned an expired trace: %s", region, kind, listed.raw)
			}
		}
		// Reads never delete: the rows stay until the Region is written again.
		if traces, segments := xrayRows(t, h, region); traces != 1 || segments != 1 {
			t.Fatalf("%s rows before the next write: %d/%d", region, traces, segments)
		}
	}
	// An expired trace cannot be extended, and a refused request does not prune.
	if refused := xrayPut(t, h, "us-east-1", xrayDocument(t, trace, "bbbbbbbbbbbbbbbb", nil)); len(refused) != 1 || refused[0].(map[string]any)["ErrorCode"] != "TraceIdTimeOutOfRange" {
		t.Fatalf("expired trace ID %v", refused)
	}
	if traces, _ := xrayRows(t, h, "us-east-1"); traces != 1 {
		t.Fatalf("a refused request must not prune, traces=%d", traces)
	}

	fresh := xrayTraceID(h.now, 2)
	xrayAccept(t, h, "us-east-1", xrayDocument(t, fresh, "aaaaaaaaaaaaaaaa", nil))
	var left string
	if err := h.db.QueryRow("SELECT group_concat(trace_id) FROM aws_xray_traces WHERE region='us-east-1'").Scan(&left); err != nil || left != fresh {
		t.Fatalf("the next write must prune the expired trace, left %q (%v)", left, err)
	}
	if traces, segments := xrayRows(t, h, "us-east-1"); traces != 1 || segments != 1 {
		t.Fatalf("rows after pruning: %d/%d", traces, segments)
	}
	// The expired trace took its segment with it: one segment is left per Region.
	var segments int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_xray_segments").Scan(&segments); err != nil || segments != 2 {
		t.Fatalf("segments left after pruning: %d (%v)", segments, err)
	}
	// Pruning is scoped to the written Region.
	if traces, segments := xrayRows(t, h, "ap-northeast-1"); traces != 1 || segments != 1 {
		t.Fatalf("another Region was pruned: %d/%d", traces, segments)
	}
}

// A storage failure at any point of a request is reported as a server error
// and leaves every table as it was, including the traces due for pruning.
func TestXRayStorageFailureLeavesNoPartialWrite(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	const kept, opened = "aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb"
	live := xrayTraceID(now.Add(-time.Minute), 1)
	rule := map[string]any{"SamplingRule": xrayRule("orders", nil), "Tags": []any{map[string]any{"Key": "team", "Value": "payments"}}}
	seed := func(t *testing.T, h *harness) {
		// One trace old enough to be pruned by the next write, and one live
		// trace holding a completed and an in-progress segment.
		h.now = now.Add(-31 * 24 * time.Hour)
		xrayAccept(t, h, "us-east-1", xrayDocument(t, xrayTraceID(h.now, 9), kept, nil))
		h.now = now
		xrayAccept(t, h, "us-east-1", xrayDocument(t, live, kept, nil),
			xrayDocument(t, live, opened, map[string]any{"end_time": nil, "in_progress": true}))
	}
	create := func(t *testing.T, h *harness) {
		expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", rule), 200, "")
	}
	cases := []struct {
		name, path string
		prepare    func(*testing.T, *harness)
		input      func(*testing.T) map[string]any
	}{
		{"PutTraceSegments", "/TraceSegments", seed, func(t *testing.T) map[string]any {
			return map[string]any{"TraceSegmentDocuments": []any{
				xrayDocument(t, live, opened, nil), xrayDocument(t, live, "cccccccccccccccc", nil), "{",
				xrayDocument(t, xrayTraceID(now, 2), kept, nil),
			}}
		}},
		{"BatchGetTraces", "/Traces", seed, func(*testing.T) map[string]any { return map[string]any{"TraceIds": []any{live}} }},
		{"GetTraceSummaries", "/TraceSummaries", seed, func(*testing.T) map[string]any { return xrayWindow(now.Add(-time.Hour), now) }},
		{"CreateSamplingRule", "/CreateSamplingRule", nil, func(*testing.T) map[string]any { return rule }},
		{"GetSamplingRules", "/GetSamplingRules", create, func(*testing.T) map[string]any { return map[string]any{} }},
		{"UpdateSamplingRule", "/UpdateSamplingRule", create, func(*testing.T) map[string]any {
			return map[string]any{"SamplingRuleUpdate": map[string]any{"RuleName": "orders", "FixedRate": 0.25}}
		}},
		{"DeleteSamplingRule", "/DeleteSamplingRule", create, func(*testing.T) map[string]any { return map[string]any{"RuleName": "orders"} }},
		// The first update of the built-in Default rule stores it.
		{"UpdateSamplingRule of the Default rule", "/UpdateSamplingRule", nil, func(*testing.T) map[string]any {
			return map[string]any{"SamplingRuleUpdate": map[string]any{"RuleName": "Default", "ReservoirSize": 3}}
		}},
	}
	open := func(h *harness) (*Engine, error) {
		return New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{xray})
	}
	serve := func(t *testing.T, db *sql.DB) *harness {
		h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: now}
		engine, err := open(h)
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
		return h
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := serve(t, db)
				if c.prepare != nil {
					c.prepare(t, h)
				}
				return func(context.Context) error {
					r := xrayCall(h, "us-east-1", c.path, c.input(t))
					switch {
					case r.status == 200:
						return nil
					case r.status == 500 && !strings.Contains(r.raw, errInjectedStorage.Error()):
						return fmt.Errorf("%s: %d %s", c.path, r.status, r.raw)
					}
					t.Fatalf("storage fault misreported by %s: %d %s", c.path, r.status, r.raw)
					return nil
				}
			})
		})
	}
	// Creating the trace tables at start is all or nothing, and a later start completes it.
	for _, mode := range []faultMode{faultAtomic, faultRecover} {
		sweepFaultsMode(t, mode, func(t *testing.T, db *sql.DB) func(context.Context) error {
			if _, err := newStoreAt(db, now); err != nil {
				t.Fatal(err)
			}
			h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: now}
			return func(context.Context) error {
				_, err := open(h)
				return err
			}
		})
	}
}

// Stored data changed outside the API is reported as a server error instead
// of being returned, skipped or rewritten from a guess.
func TestXRayDamagedStoredDataIsReportedNotHidden(t *testing.T) {
	h := xrayHarness(t)
	trace := xrayTraceID(h.now, 1)
	document := xrayDocument(t, trace, "aaaaaaaaaaaaaaaa", nil)
	xrayAccept(t, h, "us-east-1", document)
	xrayAccept(t, h, "ap-northeast-1", document)
	window := xrayWindow(h.now.Add(-time.Hour), h.now.Add(time.Hour))
	inject(t, h.db, "UPDATE aws_xray_segments SET document='{}' WHERE trace=(SELECT seq FROM aws_xray_traces WHERE region='us-east-1')")
	for _, r := range []reply{xrayBatch(h, "us-east-1", trace), xrayCall(h, "us-east-1", "/TraceSummaries", window)} {
		if r.status != 500 || strings.Contains(r.raw, "Traces") || strings.Contains(r.raw, "TraceSummaries") {
			t.Fatalf("a damaged segment must fail the read: %d %s", r.status, r.raw)
		}
	}
	if got := xrayBatch(h, "ap-northeast-1", trace); got.status != 200 || len(got.body["Traces"].([]any)) != 1 {
		t.Fatalf("damage in one Region must not affect another: %d %s", got.status, got.raw)
	}
	// Sending the segment again replaces the damaged document.
	xrayAccept(t, h, "us-east-1", document)
	if got := xrayBatch(h, "us-east-1", trace); got.status != 200 || got.body["Traces"].([]any)[0].(map[string]any)["Segments"].([]any)[0].(map[string]any)["Document"] != document {
		t.Fatalf("the resent segment must be readable: %d %s", got.status, got.raw)
	}
	if ids := xraySummaryIDs(t, xrayCall(h, "us-east-1", "/TraceSummaries", window)); !reflect.DeepEqual(ids, []string{trace}) {
		t.Fatalf("summaries after repair %v", ids)
	}

	for _, name := range []string{"Default", "orders"} {
		update := map[string]any{"SamplingRuleUpdate": map[string]any{"RuleName": name, "FixedRate": 0.5}}
		if name != "Default" {
			expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule(name, nil)}), 200, "")
		}
		// The first update stores the Default rule, so it can be damaged like any other.
		expect(t, xrayCall(h, "us-east-1", "/UpdateSamplingRule", update), 200, "")
		inject(t, h.db, "UPDATE aws_catalog_resources SET document='{}' WHERE service='xray' AND region='us-east-1' AND name='"+name+"'")
		if r := xrayCall(h, "us-east-1", "/UpdateSamplingRule", update); r.status != 500 {
			t.Fatalf("a damaged sampling rule must fail the update: %d %s", r.status, r.raw)
		}
		if r := xrayCall(h, "us-east-1", "/GetSamplingRules", map[string]any{}); r.status != 500 || strings.Contains(r.raw, "SamplingRuleRecords") {
			t.Fatalf("a damaged sampling rule must fail the listing: %d %s", r.status, r.raw)
		}
		var stored string
		if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE service='xray' AND region='us-east-1' AND name=?", name).Scan(&stored); err != nil || stored != "{}" {
			t.Fatalf("the damaged rule must be left for repair, got %q (%v)", stored, err)
		}
		if _, order := xrayRecords(t, h, "ap-northeast-1"); !reflect.DeepEqual(order, []string{"Default"}) {
			t.Fatalf("damage in one Region must not affect another: %v", order)
		}
		inject(t, h.db, "DELETE FROM aws_catalog_resources WHERE service='xray' AND region='us-east-1' AND name='"+name+"'")
	}
}

func TestXRayTracesAreIsolatedByRegion(t *testing.T) {
	h := xrayHarness(t)
	at := h.now.Add(-time.Minute)
	trace := xrayTraceID(at, 1)
	east := xrayDocument(t, trace, "aaaaaaaaaaaaaaaa", map[string]any{"name": "east"})
	xrayAccept(t, h, "us-east-1", east)
	window := xrayWindow(h.now.Add(-time.Hour), h.now)

	if got := xrayBatch(h, "ap-northeast-1", trace); len(got.body["Traces"].([]any)) != 0 || !reflect.DeepEqual(got.body["UnprocessedTraceIds"], []any{trace}) {
		t.Fatalf("another Region read the trace: %s", got.raw)
	}
	if ids := xraySummaryIDs(t, xrayCall(h, "ap-northeast-1", "/TraceSummaries", window)); len(ids) != 0 {
		t.Fatalf("another Region listed the trace: %v", ids)
	}

	// The same trace ID in another Region is a separate trace.
	west := xrayDocument(t, trace, "bbbbbbbbbbbbbbbb", map[string]any{"name": "tokyo"})
	xrayAccept(t, h, "ap-northeast-1", west)
	xrayPut(t, h, "ap-northeast-1", `{`, xrayDocument(t, trace, "aaaaaaaaaaaaaaaa", map[string]any{"name": ""}))
	for region, want := range map[string]string{"us-east-1": east, "ap-northeast-1": west} {
		segments := xrayBatch(h, region, trace).body["Traces"].([]any)[0].(map[string]any)["Segments"].([]any)
		if len(segments) != 1 || segments[0].(map[string]any)["Document"] != want {
			t.Fatalf("%s segments %v", region, segments)
		}
	}
}

func TestXRayTracesAndSamplingRulesSurviveRestart(t *testing.T) {
	h := xrayHarness(t)
	at := h.now.Add(-time.Minute)
	trace := xrayTraceID(at, 1)
	document := xrayDocument(t, trace, "aaaaaaaaaaaaaaaa", nil)
	xrayAccept(t, h, "us-east-1", document)
	expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule("orders", nil)}), 200, "")
	expect(t, xrayCall(h, "us-east-1", "/UpdateSamplingRule", map[string]any{"SamplingRuleUpdate": map[string]any{"RuleName": "Default", "FixedRate": 0.25}}), 200, "")
	before := xrayCall(h, "us-east-1", "/GetSamplingRules", map[string]any{})
	expect(t, before, 200, "")

	h.now = h.now.Add(time.Hour)
	engine, err := New(h.db, h.engine.cfg, []*Service{xray})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	found := xrayBatch(h, "us-east-1", trace)
	expect(t, found, 200, "")
	if segments := found.body["Traces"].([]any)[0].(map[string]any)["Segments"].([]any); len(segments) != 1 || segments[0].(map[string]any)["Document"] != document {
		t.Fatalf("trace after restart %s", found.raw)
	}
	// A restart keeps the custom rule and the updated Default rule, and stores nothing new.
	after := xrayCall(h, "us-east-1", "/GetSamplingRules", map[string]any{})
	if !reflect.DeepEqual(before.body, after.body) || len(after.body["SamplingRuleRecords"].([]any)) != 2 {
		t.Fatalf("sampling rules changed across restart:\n%s\n%s", before.raw, after.raw)
	}
	if records, _ := xrayRecords(t, h, "us-east-1"); xrayNumber(t, records["Default"]["SamplingRule"].(map[string]any)["FixedRate"]) != 0.25 {
		t.Fatalf("the updated Default rule did not survive the restart: %v", records["Default"])
	}
	if rows := opsRows(t, h, "xray"); rows != 2 {
		t.Fatalf("want the custom rule and the updated Default rule, got %d rows", rows)
	}
	if _, order := xrayRecords(t, h, "ap-northeast-1"); !reflect.DeepEqual(order, []string{"Default"}) {
		t.Fatalf("the built-in Default rule of an untouched Region after restart: %v", order)
	}
}

func TestXRayTraceOperationsAuthorizeBeforeDisclosure(t *testing.T) {
	h := xrayHarness(t)
	at := h.now.Add(-time.Minute)
	trace := xrayTraceID(at, 1)
	document := xrayDocument(t, trace, "aaaaaaaaaaaaaaaa", nil)
	window := xrayWindow(h.now.Add(-time.Hour), h.now)
	put := map[string]any{"TraceSegmentDocuments": []any{document}}

	allowed := xrayCall(h, "us-east-1", "/TraceSegments", put)
	expect(t, allowed, 200, "")
	if allowed.header.Get("X-Simulator-IAM-Decision") != "allowed" || h.policy.calls[len(h.policy.calls)-1] != "simulator-admin xray:PutTraceSegments *" {
		t.Fatalf("allow decision %v %v", allowed.header, h.policy.calls)
	}

	h.policy.deny["xray:PutTraceSegments"] = true
	other := xrayDocument(t, xrayTraceID(at, 2), "aaaaaaaaaaaaaaaa", nil)
	for _, documents := range [][]any{{other}, {`{`}, {other, `{`}} {
		denied := xrayCall(h, "us-east-1", "/TraceSegments", map[string]any{"TraceSegmentDocuments": documents})
		expect(t, denied, 403, "AccessDeniedException")
		if denied.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || strings.Contains(denied.raw, "Unprocessed") {
			t.Fatalf("denied ingest disclosed validation: %s", denied.raw)
		}
	}
	if traces, segments := xrayRows(t, h, "us-east-1"); traces != 1 || segments != 1 {
		t.Fatalf("a denied ingest changed state: %d/%d", traces, segments)
	}

	h.policy.deny["xray:BatchGetTraces"] = true
	known, unknown := xrayBatch(h, "us-east-1", trace), xrayBatch(h, "us-east-1", xrayTraceID(at, 9))
	expect(t, known, 403, "AccessDeniedException")
	expect(t, unknown, 403, "AccessDeniedException")
	if known.raw != unknown.raw || strings.Contains(known.raw, trace) {
		t.Fatalf("a denied read told stored and missing traces apart: %s / %s", known.raw, unknown.raw)
	}
	// Authorization precedes the request checks, so a denied caller learns no limits either.
	expect(t, xrayBatch(h, "us-east-1"), 403, "AccessDeniedException")

	h.policy.deny["xray:GetTraceSummaries"] = true
	expect(t, xrayCall(h, "us-east-1", "/TraceSummaries", window), 403, "AccessDeniedException")
	unsupported := xrayWindow(h.now.Add(-time.Hour), h.now)
	unsupported["TimeRangeType"] = "Service"
	expect(t, xrayCall(h, "us-east-1", "/TraceSummaries", unsupported), 403, "AccessDeniedException")

	// An implicit deny is refused the same way.
	h.policy.deny = map[string]bool{}
	h.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
	for path, input := range map[string]any{"/TraceSegments": put, "/Traces": map[string]any{"TraceIds": []any{trace}}, "/TraceSummaries": window} {
		denied := xrayCall(h, "us-east-1", path, input)
		expect(t, denied, 403, "AccessDeniedException")
		if denied.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" {
			t.Fatalf("%s decision %v", path, denied.header)
		}
	}
	h.engine.cfg.Authorize = h.policy.authorize
	h.policy.calls = nil
	expect(t, xrayBatch(h, "us-east-1", trace), 200, "")
	expect(t, xrayCall(h, "us-east-1", "/TraceSummaries", window), 200, "")
	if want := []string{"simulator-admin xray:BatchGetTraces *", "simulator-admin xray:GetTraceSummaries *"}; !reflect.DeepEqual(h.policy.calls, want) {
		t.Fatalf("authorization calls %v", h.policy.calls)
	}
}

func TestXRayBatchGetTracesBoundsItsRequest(t *testing.T) {
	h := xrayHarness(t)
	at := h.now.Add(-time.Minute)
	ids := []string{}
	for i := 1; i <= 6; i++ {
		ids = append(ids, xrayTraceID(at, i))
		xrayAccept(t, h, "us-east-1", xrayDocument(t, ids[i-1], "aaaaaaaaaaaaaaaa", nil))
	}
	five := xrayBatch(h, "us-east-1", ids[4], ids[0], ids[1], ids[2], ids[3])
	expect(t, five, 200, "")
	order := []string{}
	for _, item := range five.body["Traces"].([]any) {
		order = append(order, str(item.(map[string]any)["Id"]))
	}
	if want := []string{ids[4], ids[0], ids[1], ids[2], ids[3]}; !reflect.DeepEqual(order, want) {
		t.Fatalf("traces must follow the request order: %v", order)
	}
	expect(t, xrayBatch(h, "us-east-1", ids...), 400, "InvalidRequestException")
	expect(t, xrayBatch(h, "us-east-1"), 400, "InvalidRequestException")
	expect(t, xrayCall(h, "us-east-1", "/Traces", map[string]any{"TraceIds": []any{ids[0]}, "NextToken": "page"}), 400, "InvalidRequestException")
	// The official TraceId shape allows at most 35 characters.
	expect(t, xrayBatch(h, "us-east-1", ids[0]+"0"), 400, "InvalidRequestException")
	expect(t, xrayCall(h, "us-east-1", "/Traces", map[string]any{}), 400, "InvalidRequestException")
}

func TestXRayTraceSummaryRequestsRefuseUnsupportedQueries(t *testing.T) {
	h := xrayHarness(t)
	from := h.now.Add(-6 * time.Hour)
	with := func(to time.Time, members map[string]any) map[string]any {
		query := xrayWindow(from, to)
		for key, value := range members {
			query[key] = value
		}
		return query
	}
	accepted := []map[string]any{
		with(h.now, nil),
		with(h.now, map[string]any{"TimeRangeType": "TraceId", "Sampling": false, "FilterExpression": ""}),
		with(h.now, map[string]any{"TimeRangeType": "Event"}),
	}
	for _, query := range accepted {
		expect(t, xrayCall(h, "us-east-1", "/TraceSummaries", query), 200, "")
	}
	refused := []map[string]any{
		{"EndTime": h.now.Unix()},
		{"StartTime": from.Unix()},
		with(from, nil),
		with(from.Add(-time.Second), nil),
		with(h.now.Add(time.Second), nil),
		with(h.now, map[string]any{"TimeRangeType": "Service"}),
		with(h.now, map[string]any{"TimeRangeType": "Segment"}),
		with(h.now, map[string]any{"Sampling": true}),
		with(h.now, map[string]any{"SamplingStrategy": map[string]any{"Name": "FixedRate", "Value": 0.5}}),
		with(h.now, map[string]any{"SamplingStrategy": map[string]any{}}),
		with(h.now, map[string]any{"FilterExpression": "service(\"checkout\")"}),
		with(h.now, map[string]any{"NextToken": "0000000000000000"}),
		with(h.now, map[string]any{"MaxResults": 10}),
	}
	for _, query := range refused {
		expect(t, xrayCall(h, "us-east-1", "/TraceSummaries", query), 400, "InvalidRequestException")
	}
}

func TestXRayTraceSummariesPageNewestFirstWithBoundTokens(t *testing.T) {
	h := xrayHarness(t)
	const total = 2*xraySummaryPage + 5
	documents := []string{}
	ids := []string{}
	for i := 0; i < total; i++ {
		// Three traces share each second, so a page boundary falls inside a tie.
		ids = append(ids, xrayTraceID(h.now.Add(-time.Duration(i/3)*time.Second), i+1))
		documents = append(documents, xrayDocument(t, ids[i], "aaaaaaaaaaaaaaaa", nil))
	}
	xrayAccept(t, h, "us-east-1", documents...)
	want := []string{}
	for group := 0; group*3 < total; group++ {
		for i := min(group*3+2, total-1); i >= group*3; i-- {
			want = append(want, ids[i])
		}
	}
	from, to := h.now.Add(-2*time.Hour), h.now.Add(time.Minute)
	page := func(token string) reply {
		query := xrayWindow(from, to)
		if token != "" {
			query["NextToken"] = token
		}
		return xrayCall(h, "us-east-1", "/TraceSummaries", query)
	}
	got := []string{}
	first := page("")
	token := str(first.body["NextToken"])
	for r, pages := first, 1; ; pages++ {
		listed := xraySummaryIDs(t, r)
		got = append(got, listed...)
		if xrayNumber(t, r.body["TracesProcessedCount"]) != float64(len(listed)) {
			t.Fatalf("page %d count %v for %d summaries", pages, r.body["TracesProcessedCount"], len(listed))
		}
		next, more := r.body["NextToken"].(string)
		approximate := xrayNumber(t, r.body["ApproximateTime"])
		if !more {
			if pages != 3 || len(listed) != 5 || approximate != float64(from.Unix()) {
				t.Fatalf("last page %d holds %d summaries, time %v", pages, len(listed), approximate)
			}
			break
		}
		// A page that is followed by another starts at its oldest trace.
		oldest := h.now.Add(-time.Duration((pages*xraySummaryPage-1)/3) * time.Second)
		if len(listed) != xraySummaryPage || len(next) != 48 || approximate != float64(oldest.Unix()) {
			t.Fatalf("page %d holds %d summaries, token %q, time %v", pages, len(listed), next, approximate)
		}
		r = page(next)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("summaries must run newest first without gaps or repeats:\n got %v\nwant %v", got, want)
	}

	// A token continues only the query, Region and time range that issued it.
	rebound := []map[string]any{
		xrayWindow(from, to.Add(time.Second)),
		xrayWindow(from.Add(time.Second), to),
		{"StartTime": from.Unix(), "EndTime": to.Unix(), "TimeRangeType": "Event"},
	}
	for _, query := range rebound {
		query["NextToken"] = token
		expect(t, xrayCall(h, "us-east-1", "/TraceSummaries", query), 400, "InvalidRequestException")
	}
	same := xrayWindow(from, to)
	same["NextToken"] = token
	expect(t, xrayCall(h, "ap-northeast-1", "/TraceSummaries", same), 400, "InvalidRequestException")
	expect(t, xrayCall(h, "us-east-1", "/TraceSummaries", same), 200, "")
	outside := fmt.Sprintf("%s%016x%016x", token[:16], to.UnixMilli()+1, 1)
	for _, forged := range []string{"f" + token[1:], strings.ToUpper(token), token[:47], token + "0", token[:32] + strings.Repeat("0", 16), outside} {
		if forged == token {
			continue
		}
		same["NextToken"] = forged
		expect(t, xrayCall(h, "us-east-1", "/TraceSummaries", same), 400, "InvalidRequestException")
	}
}

func TestXRayEventTimeRangeReadsTheLastSegmentWrite(t *testing.T) {
	h := xrayHarness(t)
	old := xrayTraceID(h.now.Add(-48*time.Hour), 1)
	recent := xrayTraceID(h.now.Add(-time.Minute), 2)
	xrayAccept(t, h, "us-east-1", xrayDocument(t, old, "aaaaaaaaaaaaaaaa", nil), xrayDocument(t, recent, "aaaaaaaaaaaaaaaa", nil))
	list := func(kind string, from, to time.Time) []string {
		query := xrayWindow(from, to)
		query["TimeRangeType"] = kind
		return xraySummaryIDs(t, xrayCall(h, "us-east-1", "/TraceSummaries", query))
	}
	written := h.now
	if ids := list("TraceId", written.Add(-time.Hour), written); !reflect.DeepEqual(ids, []string{recent}) {
		t.Fatalf("the TraceId range reads the trace ID time: %v", ids)
	}
	if ids := list("TraceId", written.Add(-49*time.Hour), written.Add(-47*time.Hour)); !reflect.DeepEqual(ids, []string{old}) {
		t.Fatalf("the TraceId range of two days ago: %v", ids)
	}
	if ids := list("Event", written.Add(-time.Hour), written); !reflect.DeepEqual(ids, []string{recent, old}) {
		t.Fatalf("the Event range reads the write time: %v", ids)
	}
	if ids := list("Event", written.Add(-49*time.Hour), written.Add(-47*time.Hour)); len(ids) != 0 {
		t.Fatalf("nothing was written two days ago: %v", ids)
	}

	// A later segment moves only its own trace into a later Event range.
	h.now = written.Add(10 * time.Minute)
	xrayAccept(t, h, "us-east-1", xrayDocument(t, old, "bbbbbbbbbbbbbbbb", nil))
	if ids := list("Event", written.Add(5*time.Minute), written.Add(15*time.Minute)); !reflect.DeepEqual(ids, []string{old}) {
		t.Fatalf("Event range after the later write: %v", ids)
	}
	if ids := list("Event", written.Add(-time.Hour), written); !reflect.DeepEqual(ids, []string{recent}) {
		t.Fatalf("Event range of the first write: %v", ids)
	}
}

func TestXRayUnboundOperationsStillReturnNotImplemented(t *testing.T) {
	h := xrayHarness(t)
	b := h.binding("xray")
	bound := []string{}
	for name := range b.ops {
		bound = append(bound, name)
	}
	sort.Strings(bound)
	want := []string{"BatchGetTraces", "CreateGroup", "CreateSamplingRule", "DeleteGroup", "DeleteSamplingRule", "GetGroup", "GetGroups", "GetSamplingRules",
		"GetTraceSummaries", "ListTagsForResource", "PutTraceSegments", "TagResource", "UntagResource", "UpdateGroup", "UpdateSamplingRule"}
	if !reflect.DeepEqual(bound, want) {
		t.Fatalf("bound operations %v", bound)
	}
	refused := 0
	for name, route := range b.model.Routes {
		if b.ops[name] != nil {
			continue
		}
		r := xrayCall(h, "us-east-1", route.HTTP.RequestURI, map[string]any{})
		expect(t, r, 501, "UnknownOperationException")
		refused++
	}
	// Nothing consumes sampling rules or serves graphs, insights or encryption.
	for _, name := range []string{"GetSamplingTargets", "GetServiceGraph", "GetTraceGraph", "GetInsightSummaries", "GetEncryptionConfig", "PutEncryptionConfig",
		"PutTelemetryRecords", "StartTraceRetrieval", "GetIndexingRules", "PutResourcePolicy", "ListResourcePolicies"} {
		if _, official := b.model.Routes[name]; !official || b.ops[name] != nil {
			t.Fatalf("%s must be an official operation that stays unbound", name)
		}
	}
	if refused != len(b.model.Routes)-len(want) || refused != 23 {
		t.Fatalf("refused %d of %d official operations", refused, len(b.model.Routes))
	}
}
