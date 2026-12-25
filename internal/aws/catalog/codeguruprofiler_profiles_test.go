package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var cgpTokens atomic.Int64

// cgpClock has non-zero milliseconds so a revert to second precision shows.
var cgpClock = time.Date(2026, 11, 6, 12, 1, 2, 345_000_000, time.UTC)

func newCGP(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, codeGuruProfiler)
	h.now = cgpClock
	return h
}

// cgpCall sends one rest-json request with explicit headers and a raw body.
func (h *harness) cgpCall(region, method, path string, header map[string]string, body []byte) reply {
	h.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	sign(req, "codeguru-profiler", region)
	return h.do(req)
}

func (h *harness) cgpGroup(region, name string) {
	h.t.Helper()
	data, _ := json.Marshal(map[string]any{"profilingGroupName": name})
	expect(h.t, h.cgpCall(region, "POST", fmt.Sprint("/profilingGroups?clientToken=", name, "-", cgpTokens.Add(1)), nil, data), 201, "")
}

func (h *harness) cgpPost(region, group, token string, profile any) reply {
	h.t.Helper()
	data, ok := profile.([]byte)
	if !ok {
		data, _ = json.Marshal(profile)
	}
	path := "/profilingGroups/" + group + "/agentProfile"
	if token != "" {
		path += "?profileToken=" + token
	}
	return h.cgpCall(region, "POST", path, map[string]string{"Content-Type": "application/json"}, data)
}

func (h *harness) cgpGet(region, group, query string) reply {
	h.t.Helper()
	return h.cgpCall(region, "GET", "/profilingGroups/"+group+"/profile?"+query, map[string]string{"Accept": "application/json"}, nil)
}

func (h *harness) cgpTimes(region, group, query string) reply {
	h.t.Helper()
	return h.cgpCall(region, "GET", "/profilingGroups/"+group+"/profileTimes?"+query, nil, nil)
}

// cgpProfile builds an agent profile with one stack per frame path and count.
func cgpProfile(stacks map[string]int) map[string]any {
	root := map[string]any{}
	for path, count := range stacks {
		node := root
		for _, frame := range strings.Split(path, "/") {
			children, _ := node["children"].(map[string]any)
			if children == nil {
				children = map[string]any{}
				node["children"] = children
			}
			next, _ := children[frame].(map[string]any)
			if next == nil {
				next = map[string]any{}
				children[frame] = next
			}
			node = next
		}
		node["counts"] = map[string]any{"WALL_TIME": count}
	}
	return map[string]any{"start": 1, "end": 2, "agentMetadata": map[string]any{"agentInfo": map[string]any{"type": "PythonAgent"}}, "debugInfo": map[string]any{}, "callgraph": root}
}

// cgpGraph decodes the aggregated profile of a GetProfile reply.
func cgpGraph(t *testing.T, r reply) (map[string]any, map[string]any) {
	t.Helper()
	expect(t, r, 200, "")
	if r.header.Get("Content-Type") != "application/json" {
		t.Fatalf("content type %q", r.header.Get("Content-Type"))
	}
	var out map[string]any
	decoder := json.NewDecoder(strings.NewReader(r.raw))
	decoder.UseNumber()
	if err := decoder.Decode(&out); err != nil {
		t.Fatalf("profile %s: %v", r.raw, err)
	}
	graph, _ := out["callgraph"].(map[string]any)
	return out, graph
}

func cgpCount(graph map[string]any, path string) string {
	node := graph
	for _, frame := range strings.Split(path, "/") {
		children, _ := node["children"].(map[string]any)
		next, _ := children[frame].(map[string]any)
		if next == nil {
			return "absent"
		}
		node = next
	}
	counts, _ := node["counts"].(map[string]any)
	return fmt.Sprint(counts["WALL_TIME"])
}

func cgpStarts(t *testing.T, r reply) []string {
	t.Helper()
	expect(t, r, 200, "")
	items, _ := r.body["profileTimes"].([]any)
	out := []string{}
	for _, item := range items {
		text, _ := item.(map[string]any)["start"].(string)
		start, err := time.Parse("2006-01-02T15:04:05.000Z", text)
		if err != nil {
			t.Fatalf("start is not an ISO 8601 timestamp with milliseconds: %s", r.raw)
		}
		out = append(out, start.Format("01-02T15:04"))
	}
	return out
}

// cgpState dumps every CodeGuru Profiler row, including the group documents.
func cgpState(t *testing.T, db *sql.DB) string {
	t.Helper()
	var b strings.Builder
	for _, query := range []string{
		"SELECT group_arn||' '||start_ms||' '||callgraph||' '||nodes||' '||profiles FROM aws_codeguru_aggregates ORDER BY 1",
		"SELECT group_arn||' '||token||' '||digest||' '||created_ms FROM aws_codeguru_profile_tokens ORDER BY 1",
		"SELECT arn||' '||document||' '||generation FROM aws_catalog_resources ORDER BY 1",
		"SELECT group_arn||' '||COALESCE(orchestrated,'-')||' '||COALESCE(reported,'-') FROM aws_codeguru_agent_status ORDER BY 1",
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			b.WriteString(line + "\n")
		}
		rows.Close()
	}
	return b.String()
}

func cgpWindow(from, to time.Time) string {
	return "startTime=" + url.QueryEscape(from.Format(time.RFC3339Nano)) + "&endTime=" + url.QueryEscape(to.Format(time.RFC3339Nano))
}

func TestCodeGuruProfilerAgentConfigurationFollowsGroupAndRecordsStatus(t *testing.T) {
	h := newCGP(t)
	h.cgpGroup("us-east-1", "svc")
	configured := h.cgpCall("us-east-1", "POST", "/profilingGroups/svc/configureAgent", nil, []byte(`{"fleetInstanceId":"i-0abc","metadata":{"AgentId":"a-1"}}`))
	expect(t, configured, 200, "")
	config := configured.body
	if config["shouldProfile"] != true || config["periodInSeconds"] != json.Number("300") || config["agentParameters"] != nil {
		t.Fatalf("configuration %s", configured.raw)
	}
	described := h.cgpCall("us-east-1", "GET", "/profilingGroups/svc", nil, nil)
	status := described.body["profilingStatus"].(map[string]any)
	if status["latestAgentOrchestratedAt"] != "2026-11-06T12:01:02.345Z" || status["latestAgentProfileReportedAt"] != nil {
		t.Fatalf("status %s", described.raw)
	}
	update, _ := json.Marshal(map[string]any{"agentOrchestrationConfig": map[string]any{"profilingEnabled": false}})
	expect(t, h.cgpCall("us-east-1", "PUT", "/profilingGroups/svc", nil, update), 200, "")
	h.now = h.now.Add(time.Minute)
	configured = h.cgpCall("us-east-1", "POST", "/profilingGroups/svc/configureAgent", nil, nil)
	if configured.body["shouldProfile"] != false {
		t.Fatalf("disabled group still profiles: %s", configured.raw)
	}
	// The orchestration setting survives the status update.
	described = h.cgpCall("us-east-1", "GET", "/profilingGroups/svc", nil, nil)
	if described.body["agentOrchestrationConfig"].(map[string]any)["profilingEnabled"] != false ||
		described.body["profilingStatus"].(map[string]any)["latestAgentOrchestratedAt"] != "2026-11-06T12:02:02.345Z" {
		t.Fatalf("described %s", described.raw)
	}
	expect(t, h.cgpCall("us-east-1", "POST", "/profilingGroups/none/configureAgent", nil, nil), 404, "ResourceNotFoundException")
	expect(t, h.cgpCall("us-east-1", "POST", "/profilingGroups/svc/configureAgent", nil, []byte(`{"metadata":{"Unknown":"x"}}`)), 400, "ValidationException")
}

func TestCodeGuruProfilerAggregatesPostedProfilesByUTCBucket(t *testing.T) {
	h := newCGP(t)
	h.cgpGroup("us-east-1", "svc")
	expect(t, h.cgpPost("us-east-1", "svc", "", cgpProfile(map[string]int{"main/work/io": 3, "main/idle": 1})), 204, "")
	h.now = h.now.Add(2 * time.Minute)
	expect(t, h.cgpPost("us-east-1", "svc", "", cgpProfile(map[string]int{"main/work/io": 4})), 204, "")
	h.now = h.now.Add(10 * time.Minute) // 12:13:02, the 12:10 bucket
	expect(t, h.cgpPost("us-east-1", "svc", "", cgpProfile(map[string]int{"main/work/io": 10})), 204, "")
	h.now = h.now.Add(65 * time.Minute) // 13:18:02
	expect(t, h.cgpPost("us-east-1", "svc", "", cgpProfile(map[string]int{"main/other": 5})), 204, "")

	var rows, profiles int
	if err := h.db.QueryRow("SELECT count(*), sum(profiles) FROM aws_codeguru_aggregates").Scan(&rows, &profiles); err != nil || rows != 3 || profiles != 4 {
		t.Fatalf("rows %d profiles %d err %v", rows, profiles, err)
	}
	day := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	window := cgpWindow(day, day.Add(24*time.Hour))
	if got := strings.Join(cgpStarts(t, h.cgpTimes("us-east-1", "svc", "period=PT5M&"+window)), ","); got != "11-06T13:15,11-06T12:10,11-06T12:00" {
		t.Fatalf("PT5M descending %s", got)
	}
	if got := strings.Join(cgpStarts(t, h.cgpTimes("us-east-1", "svc", "period=PT1H&orderBy=TimestampAscending&"+window)), ","); got != "11-06T12:00,11-06T13:00" {
		t.Fatalf("PT1H %s", got)
	}
	if got := strings.Join(cgpStarts(t, h.cgpTimes("us-east-1", "svc", "period=P1D&"+window)), ","); got != "11-06T00:00" {
		t.Fatalf("P1D %s", got)
	}
	// The window keeps aggregates that start at or after startTime and before endTime.
	narrow := cgpWindow(time.Date(2026, 11, 6, 12, 5, 0, 0, time.UTC), time.Date(2026, 11, 6, 13, 15, 0, 0, time.UTC))
	if got := strings.Join(cgpStarts(t, h.cgpTimes("us-east-1", "svc", "period=PT5M&"+narrow)), ","); got != "11-06T12:10" {
		t.Fatalf("narrow %s", got)
	}

	// Hour 12:00-13:00 combines both five-minute aggregates of that hour.
	out, graph := cgpGraph(t, h.cgpGet("us-east-1", "svc", cgpWindow(day.Add(12*time.Hour), day.Add(13*time.Hour))))
	if cgpCount(graph, "main/work/io") != "17" || cgpCount(graph, "main/idle") != "1" || cgpCount(graph, "main/other") != "absent" {
		t.Fatalf("hour graph %v", graph)
	}
	// The two five-minute aggregates are the finest ones wholly inside the hour.
	if out["start"] != json.Number(fmt.Sprint(day.Add(12*time.Hour).UnixMilli())) || out["end"] != json.Number(fmt.Sprint(day.Add(12*time.Hour+15*time.Minute).UnixMilli())) {
		t.Fatalf("hour bounds %v %v", out["start"], out["end"])
	}
	// A range from 12:00 to 12:08 holds only the 12:00 bucket wholly.
	_, graph = cgpGraph(t, h.cgpGet("us-east-1", "svc", "startTime="+url.QueryEscape("2026-11-06T12:00:00Z")+"&period=PT8M"))
	if cgpCount(graph, "main/work/io") != "7" {
		t.Fatalf("partial graph %v", graph)
	}
	// period alone ends with the current bucket (13:20): 11:50 to 13:20 holds the 12:00, 12:10 and 13:15 buckets.
	_, graph = cgpGraph(t, h.cgpGet("us-east-1", "svc", "period=PT1H30M"))
	if cgpCount(graph, "main/work/io") != "17" || cgpCount(graph, "main/other") != "5" {
		t.Fatalf("latest graph %v", graph)
	}
	// endTime with period, and maxDepth dropping deeper frames with their counts.
	_, graph = cgpGraph(t, h.cgpGet("us-east-1", "svc", "endTime="+url.QueryEscape("2026-11-07T00:00:00Z")+"&period=P1D&maxDepth=2"))
	if cgpCount(graph, "main/work") != "<nil>" || cgpCount(graph, "main/work/io") != "absent" || cgpCount(graph, "main/idle") != "1" {
		t.Fatalf("depth graph %v", graph)
	}
	// An empty range answers an empty call graph with the requested bounds.
	out, graph = cgpGraph(t, h.cgpGet("us-east-1", "svc", cgpWindow(day.Add(-48*time.Hour), day.Add(-47*time.Hour))))
	if len(graph) != 0 || out["start"] != json.Number(fmt.Sprint(day.Add(-48*time.Hour).UnixMilli())) {
		t.Fatalf("empty %s", out)
	}
	described := h.cgpCall("us-east-1", "GET", "/profilingGroups/svc", nil, nil)
	if described.body["profilingStatus"].(map[string]any)["latestAgentProfileReportedAt"] != "2026-11-06T13:18:02.345Z" {
		t.Fatalf("reported %s", described.raw)
	}
}

func TestCodeGuruProfilerRetentionIsEvaluatedOnRead(t *testing.T) {
	h := newCGP(t)
	h.cgpGroup("us-east-1", "svc")
	expect(t, h.cgpPost("us-east-1", "svc", "", cgpProfile(map[string]int{"a": 2})), 204, "")
	bucket := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	window := cgpWindow(bucket.Add(-24*time.Hour), bucket.Add(24*time.Hour))
	listed := func(period string) string {
		return strings.Join(cgpStarts(t, h.cgpTimes("us-east-1", "svc", "period="+period+"&"+window)), ",")
	}
	fiveMinutes := cgpWindow(bucket, bucket.Add(5*time.Minute))
	hour := cgpWindow(bucket, bucket.Add(time.Hour))
	daily := cgpWindow(bucket.Add(-12*time.Hour), bucket.Add(12*time.Hour))
	count := func(query string) string {
		_, graph := cgpGraph(t, h.cgpGet("us-east-1", "svc", query))
		return cgpCount(graph, "a")
	}
	steps := []struct {
		at                 time.Time
		pt5m, pt1h, p1d    string
		five, hourly, days string
	}{
		{bucket.AddDate(0, 0, 15).Add(-time.Millisecond), "11-06T12:00", "11-06T12:00", "11-06T00:00", "2", "2", "2"},
		{bucket.AddDate(0, 0, 15), "", "11-06T12:00", "11-06T00:00", "absent", "2", "2"},
		{bucket.AddDate(0, 0, 60), "", "", "11-06T00:00", "absent", "absent", "2"},
		{time.Date(2029, 11, 6, 0, 0, 0, 0, time.UTC).Add(-time.Millisecond), "", "", "11-06T00:00", "absent", "absent", "2"},
		{time.Date(2029, 11, 6, 0, 0, 0, 0, time.UTC), "", "", "", "absent", "absent", "absent"},
	}
	for _, step := range steps {
		h.now = step.at
		if got := listed("PT5M") + "|" + listed("PT1H") + "|" + listed("P1D"); got != step.pt5m+"|"+step.pt1h+"|"+step.p1d {
			t.Fatalf("at %s listed %s", step.at, got)
		}
		if got := count(fiveMinutes) + "|" + count(hour) + "|" + count(daily); got != step.five+"|"+step.hourly+"|"+step.days {
			t.Fatalf("at %s profile counts %s", step.at, got)
		}
	}
	// The next post prunes aggregates beyond the daily retention; the new one stays.
	h.now = time.Date(2029, 11, 8, 0, 0, 0, 0, time.UTC)
	expect(t, h.cgpPost("us-east-1", "svc", "", cgpProfile(map[string]int{"b": 1})), 204, "")
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_codeguru_aggregates").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows after pruning %d %v", rows, err)
	}
}

func TestCodeGuruProfilerProfileTokensDeduplicateFor24Hours(t *testing.T) {
	h := newCGP(t)
	h.cgpGroup("us-east-1", "svc")
	profile := cgpProfile(map[string]int{"a": 2})
	expect(t, h.cgpPost("us-east-1", "svc", "tok-1", profile), 204, "")
	before := cgpState(t, h.db)
	expect(t, h.cgpPost("us-east-1", "svc", "tok-1", profile), 204, "")
	if cgpState(t, h.db) != before {
		t.Fatal("a replayed profile token stored the profile again")
	}
	expect(t, h.cgpPost("us-east-1", "svc", "tok-1", cgpProfile(map[string]int{"a": 3})), 400, "ValidationException")
	if cgpState(t, h.db) != before {
		t.Fatal("a conflicting profile token changed state")
	}
	h.now = h.now.Add(24 * time.Hour)
	expect(t, h.cgpPost("us-east-1", "svc", "tok-1", profile), 204, "")
	var profiles int
	if err := h.db.QueryRow("SELECT sum(profiles) FROM aws_codeguru_aggregates").Scan(&profiles); err != nil || profiles != 2 {
		t.Fatalf("profiles %d %v", profiles, err)
	}
	// The token cap counts only this group's tokens of the last 24 hours.
	h.cgpGroup("us-east-1", "other")
	arn := "arn:aws:codeguru-profiler:us-east-1:000000000000:profilingGroup/svc"
	for i := range cgpGroupTokens - 1 {
		if _, err := h.db.Exec("INSERT INTO aws_codeguru_profile_tokens VALUES(?,?,?,?)", arn, fmt.Sprint("fill-", i), "x", h.now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, h.cgpPost("us-east-1", "other", "tok-2", profile), 204, "")
	before = cgpState(t, h.db)
	expect(t, h.cgpPost("us-east-1", "svc", "tok-2", profile), 400, "ValidationException")
	if cgpState(t, h.db) != before {
		t.Fatal("a refused token changed state")
	}
	expect(t, h.cgpPost("us-east-1", "svc", "", profile), 204, "")
}

func TestCodeGuruProfilerRefusesProfilesItCannotReadWithoutSideEffects(t *testing.T) {
	h := newCGP(t)
	h.cgpGroup("us-east-1", "svc")
	expect(t, h.cgpPost("us-east-1", "svc", "", cgpProfile(map[string]int{"a": 1})), 204, "")
	deep := map[string]any{}
	node := deep
	for range cgpProfileDepth + 1 {
		next := map[string]any{}
		node["children"] = map[string]any{"f": next}
		node = next
	}
	wide := map[string]any{}
	for i := range cgpProfileNodes {
		wide[fmt.Sprint("f", i)] = map[string]any{}
	}
	cases := map[string]any{
		"gzip":            []byte{0x1f, 0x8b, 0x08, 0x00},
		"array":           []byte(`[1]`),
		"trailing":        []byte(`{"start":1,"end":2,"callgraph":{}}]`),
		"two values":      []byte(`{"start":1,"end":2,"callgraph":{}} {}`),
		"unknown member":  map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{}, "extra": 1},
		"no callgraph":    map[string]any{"start": 1, "end": 2},
		"no start":        map[string]any{"end": 2, "callgraph": map[string]any{}},
		"text end":        map[string]any{"start": 1, "end": "2", "callgraph": map[string]any{}},
		"reversed":        map[string]any{"start": 3, "end": 2, "callgraph": map[string]any{}},
		"fraction start":  []byte(`{"start":1.5,"end":2,"callgraph":{}}`),
		"metadata list":   map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{}, "agentMetadata": []any{}},
		"node member":     map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"self": 1}},
		"node list":       map[string]any{"start": 1, "end": 2, "callgraph": []any{}},
		"negative count":  map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"counts": map[string]any{"WALL_TIME": -1}}},
		"float count":     []byte(`{"start":1,"end":2,"callgraph":{"counts":{"WALL_TIME":1.5}}}`),
		"huge count":      map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"counts": map[string]any{"WALL_TIME": 1e12 + 1}}},
		"count type":      map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"counts": map[string]any{"WALL TIME": 1}}},
		"counts list":     map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"counts": []any{}}},
		"control frame":   map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"children": map[string]any{"a\x00b": map[string]any{}}}},
		"empty frame":     map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"children": map[string]any{"": map[string]any{}}}},
		"long frame":      map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"children": map[string]any{strings.Repeat("f", cgpFrameBytes+1): map[string]any{}}}},
		"children list":   map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"children": []any{}}},
		"file number":     map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"file": 1}},
		"file control":    map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"file": "a\nb"}},
		"line three":      map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"line": []any{1, 2, 3}}},
		"line negative":   map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"line": []any{-1}}},
		"line text":       map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"line": "1"}},
		"too deep":        map[string]any{"start": 1, "end": 2, "callgraph": deep},
		"too many nodes":  map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"children": wide}},
		"invalid utf8":    []byte("{\"start\":1,\"end\":2,\"callgraph\":{\"children\":{\"\xff\":{}}}}"),
		"start too large": map[string]any{"start": 253402300800000, "end": 253402300800000, "callgraph": map[string]any{}},
	}
	before := cgpState(t, h.db)
	for name, profile := range cases {
		if r := h.cgpPost("us-east-1", "svc", "", profile); r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	for _, media := range []string{"application/x-amzn-ion", "text/plain", ""} {
		r := h.cgpCall("us-east-1", "POST", "/profilingGroups/svc/agentProfile", map[string]string{"Content-Type": media}, []byte(`{"start":1,"end":2,"callgraph":{}}`))
		expect(t, r, 400, "ValidationException")
	}
	if cgpState(t, h.db) != before {
		t.Fatal("a refused profile changed state")
	}
	// The boundary values themselves are accepted.
	wide["f0"] = map[string]any{}
	delete(wide, fmt.Sprint("f", cgpProfileNodes-1))
	expect(t, h.cgpPost("us-east-1", "svc", "", map[string]any{"start": 1, "end": 1, "callgraph": map[string]any{"children": wide, "counts": map[string]any{"WALL_TIME": 1e12}, "line": []any{1, 2}, "file": "a.py"}}), 204, "")
	expect(t, h.cgpCall("us-east-1", "POST", "/profilingGroups/svc/agentProfile", map[string]string{"Content-Type": "application/json; charset=utf-8"}, []byte(`{"start":1,"end":2,"callgraph":{}}`)), 204, "")
}

func TestCodeGuruProfilerBucketAndStorageBudgetsRefuseWholePosts(t *testing.T) {
	h := newCGP(t)
	h.cgpGroup("us-east-1", "svc")
	wide := func(prefix string) map[string]any {
		children := map[string]any{}
		for i := range cgpProfileNodes - 1 {
			children[fmt.Sprint(prefix, i)] = map[string]any{}
		}
		return map[string]any{"start": 1, "end": 2, "callgraph": map[string]any{"children": children}}
	}
	for i := range 4 {
		expect(t, h.cgpPost("us-east-1", "svc", "", wide(fmt.Sprint("p", i, "-"))), 204, "")
	}
	before := cgpState(t, h.db)
	expect(t, h.cgpPost("us-east-1", "svc", "", wide("p4-")), 400, "ValidationException")
	if cgpState(t, h.db) != before {
		t.Fatal("an overfull bucket changed state")
	}
	// The same frames merge without new nodes, and the next bucket starts afresh.
	expect(t, h.cgpPost("us-east-1", "svc", "", wide("p0-")), 204, "")
	h.now = h.now.Add(5 * time.Minute)
	expect(t, h.cgpPost("us-east-1", "svc", "", wide("p4-")), 204, "")

	h.cgpGroup("us-east-1", "big")
	filler := `{"pad":"` + strings.Repeat("x", 1<<20) + `"}`
	arn := "arn:aws:codeguru-profiler:us-east-1:000000000000:profilingGroup/big"
	for i := range 64 {
		if _, err := h.db.Exec("INSERT INTO aws_codeguru_aggregates VALUES(?,?,?,1,1)", arn, int64(i)*300000, filler); err != nil {
			t.Fatal(err)
		}
	}
	before = cgpState(t, h.db)
	expect(t, h.cgpPost("us-east-1", "svc", "", cgpProfile(map[string]int{"z": 1})), 400, "ValidationException")
	if cgpState(t, h.db) != before {
		t.Fatal("an exhausted budget changed state")
	}
	// Deleting a group deletes its aggregates and tokens, which frees the budget.
	expect(t, h.cgpCall("us-east-1", "DELETE", "/profilingGroups/big", nil, nil), 204, "")
	expect(t, h.cgpPost("us-east-1", "svc", "tok", cgpProfile(map[string]int{"z": 1})), 204, "")
	expect(t, h.cgpCall("us-east-1", "DELETE", "/profilingGroups/svc", nil, nil), 204, "")
	var left int
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_codeguru_aggregates)+(SELECT count(*) FROM aws_codeguru_profile_tokens)").Scan(&left); err != nil || left != 0 {
		t.Fatalf("left %d %v", left, err)
	}
	h.cgpGroup("us-east-1", "svc")
	day := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	if got := cgpStarts(t, h.cgpTimes("us-east-1", "svc", "period=P1D&"+cgpWindow(day, day.Add(24*time.Hour)))); len(got) != 0 {
		t.Fatalf("a recreated group sees old aggregates: %v", got)
	}
}

func TestCodeGuruProfilerGetProfileRangeRules(t *testing.T) {
	h := newCGP(t)
	h.cgpGroup("us-east-1", "svc")
	start := url.QueryEscape("2026-11-06T00:00:00Z")
	end := url.QueryEscape("2026-11-06T01:00:00Z")
	for _, query := range []string{
		"startTime=" + start + "&endTime=" + end + "&period=PT1H",
		"startTime=" + start,
		"endTime=" + end,
		"",
		"startTime=" + end + "&endTime=" + start,
		"startTime=" + start + "&endTime=" + start,
		"startTime=" + start + "&endTime=" + url.QueryEscape("2026-11-13T00:00:00.001Z"),
		"period=P7DT1S", "period=P2W", "period=P1M", "period=P1Y", "period=P", "period=PT", "period=PT0S", "period=1D", "period=PT1.5000S",
		"startTime=" + url.QueryEscape("0000-01-01T00:00:00Z") + "&period=PT1H",
		"period=PT1H&maxDepth=0",
		"endTime=" + url.QueryEscape("0000-01-01T00:00:00Z") + "&period=PT1H",
	} {
		if r := h.cgpGet("us-east-1", "svc", query); r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%q: %d %s", query, r.status, r.raw)
		}
	}
	for _, query := range []string{"period=P1W", "period=P7D", "period=PT0.5S", "period=P1DT1H1M1S", "startTime=" + start + "&endTime=" + url.QueryEscape("2026-11-13T00:00:00Z")} {
		cgpGraph(t, h.cgpGet("us-east-1", "svc", query))
	}
	for _, accept := range []string{"", "application/x-amzn-ion"} {
		r := h.cgpCall("us-east-1", "GET", "/profilingGroups/svc/profile?period=PT1H", map[string]string{"Accept": accept}, nil)
		expect(t, r, 400, "ValidationException")
	}
	if d, err := cgpParseDuration("PT1.25S"); err != nil || d != 1250*time.Millisecond {
		t.Fatalf("fraction %v %v", d, err)
	}
	expect(t, h.cgpGet("us-east-1", "none", "period=PT1H"), 404, "ResourceNotFoundException")
	expect(t, h.cgpTimes("us-east-1", "none", "period=PT5M&"+cgpWindow(cgpClock, cgpClock.Add(time.Hour))), 404, "ResourceNotFoundException")
	expect(t, h.cgpTimes("us-east-1", "svc", "period=PT5M&"+cgpWindow(cgpClock, cgpClock)), 400, "ValidationException")
	expect(t, h.cgpTimes("us-east-1", "svc", "period=PT10M&"+cgpWindow(cgpClock, cgpClock.Add(time.Hour))), 400, "ValidationException")
	expect(t, h.cgpTimes("us-east-1", "svc", "period=PT5M&startTime="+url.QueryEscape("0000-01-01T00:00:00Z")+"&endTime="+end), 400, "ValidationException")
}

func TestCodeGuruProfilerListProfileTimesPagesWithSignedTokens(t *testing.T) {
	h := newCGP(t)
	h.cgpGroup("us-east-1", "svc")
	for range 5 {
		expect(t, h.cgpPost("us-east-1", "svc", "", cgpProfile(map[string]int{"a": 1})), 204, "")
		h.now = h.now.Add(5 * time.Minute)
	}
	window := "period=PT5M&orderBy=TimestampAscending&" + cgpWindow(cgpClock.Add(-time.Hour), cgpClock.Add(time.Hour))
	var seen []string
	token := ""
	for page := 0; ; page++ {
		query := window + "&maxResults=2"
		if token != "" {
			query += "&nextToken=" + token
		}
		r := h.cgpTimes("us-east-1", "svc", query)
		seen = append(seen, cgpStarts(t, r)...)
		next, _ := r.body["nextToken"].(string)
		if next == "" {
			if page != 2 {
				t.Fatalf("pages %d", page)
			}
			break
		}
		if len(next) > 64 || strings.Trim(next, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
			t.Fatalf("token %q breaks the model pattern", next)
		}
		token = next
	}
	if strings.Join(seen, ",") != "11-06T12:00,11-06T12:05,11-06T12:10,11-06T12:15,11-06T12:20" {
		t.Fatalf("seen %v", seen)
	}
	first := h.cgpTimes("us-east-1", "svc", window+"&maxResults=2")
	next := first.body["nextToken"].(string)
	// A token answers only the request it was issued for.
	expect(t, h.cgpTimes("us-east-1", "svc", strings.Replace(window, "Ascending", "Descending", 1)+"&maxResults=2&nextToken="+next), 400, "ValidationException")
	last := "A"
	if strings.HasSuffix(next, last) {
		last = "B" // The token must not end as it did.
	}
	expect(t, h.cgpTimes("us-east-1", "svc", window+"&maxResults=2&nextToken="+next[:len(next)-1]+last), 400, "ValidationException")
	expect(t, h.cgpTimes("us-east-1", "svc", window+"&maxResults=2&nextToken=AAAA"), 400, "ValidationException")
	other := h.cgpCall("us-east-1", "GET", "/profilingGroups/svc/profileTimes?"+window+"&maxResults=2&nextToken="+next, map[string]string{"X-Simulator-Principal": "someone-else"}, nil)
	expect(t, other, 400, "ValidationException")
	if all := cgpStarts(t, h.cgpTimes("us-east-1", "svc", window)); len(all) != 5 {
		t.Fatalf("unpaged %v", all)
	}
}

func TestCodeGuruProfilerAuthorizesBeforeDisclosureAndChange(t *testing.T) {
	h := newCGP(t)
	h.cgpGroup("us-east-1", "svc")
	arn := "arn:aws:codeguru-profiler:us-east-1:000000000000:profilingGroup/"
	calls := map[string]func(group string) reply{
		"ConfigureAgent": func(g string) reply {
			return h.cgpCall("us-east-1", "POST", "/profilingGroups/"+g+"/configureAgent", nil, nil)
		},
		"PostAgentProfile": func(g string) reply { return h.cgpPost("us-east-1", g, "", cgpProfile(map[string]int{"a": 1})) },
		"GetProfile":       func(g string) reply { return h.cgpGet("us-east-1", g, "period=PT1H") },
		"ListProfileTimes": func(g string) reply {
			return h.cgpTimes("us-east-1", g, "period=PT5M&"+cgpWindow(cgpClock, cgpClock.Add(time.Hour)))
		},
	}
	for action, call := range calls {
		h.policy.calls = nil
		if r := call("svc"); r.status >= 300 {
			t.Fatalf("%s allowed: %d %s", action, r.status, r.raw)
		}
		if len(h.policy.calls) != 1 || h.policy.calls[0] != "simulator-admin codeguru-profiler:"+action+" "+arn+"svc" {
			t.Fatalf("%s checked %v", action, h.policy.calls)
		}
		before := cgpState(t, h.db)
		h.policy.deny["codeguru-profiler:"+action+" "+arn+"svc"] = true
		h.policy.deny["codeguru-profiler:"+action+" "+arn+"missing"] = true
		for _, group := range []string{"svc", "missing"} {
			r := call(group)
			expect(t, r, 403, "AccessDeniedException")
			if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
				t.Fatalf("%s decision %q", action, r.header.Get("X-Simulator-IAM-Decision"))
			}
		}
		if cgpState(t, h.db) != before {
			t.Fatalf("denied %s changed state", action)
		}
		delete(h.policy.deny, "codeguru-profiler:"+action+" "+arn+"svc")
		delete(h.policy.deny, "codeguru-profiler:"+action+" "+arn+"missing")
	}
	authorize := h.engine.cfg.Authorize
	h.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
	before := cgpState(t, h.db)
	for action, call := range calls {
		r := call("svc")
		expect(t, r, 403, "AccessDeniedException")
		if r.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" {
			t.Fatalf("%s implicit decision %q", action, r.header.Get("X-Simulator-IAM-Decision"))
		}
	}
	if cgpState(t, h.db) != before {
		t.Fatal("an implicit deny changed state")
	}
	h.engine.cfg.Authorize = authorize
}

func TestCodeGuruProfilerRegionsAreIsolated(t *testing.T) {
	h := newCGP(t)
	h.cgpGroup("us-east-1", "svc")
	expect(t, h.cgpPost("us-east-1", "svc", "tok", cgpProfile(map[string]int{"east": 1})), 204, "")
	expect(t, h.cgpPost("ap-northeast-1", "svc", "", cgpProfile(map[string]int{"tokyo": 1})), 404, "ResourceNotFoundException")
	expect(t, h.cgpCall("ap-northeast-1", "GET", "/profilingGroups/svc/profile?period=PT1H", map[string]string{"Accept": "application/json"}, nil), 404, "ResourceNotFoundException")
	h.cgpGroup("ap-northeast-1", "svc")
	// The same token in another Region's group of the same name is a new profile.
	expect(t, h.cgpPost("ap-northeast-1", "svc", "tok", cgpProfile(map[string]int{"tokyo": 1})), 204, "")
	_, east := cgpGraph(t, h.cgpGet("us-east-1", "svc", "period=PT1H"))
	_, tokyo := cgpGraph(t, h.cgpGet("ap-northeast-1", "svc", "period=PT1H"))
	if cgpCount(east, "east") != "1" || cgpCount(east, "tokyo") != "absent" || cgpCount(tokyo, "tokyo") != "1" || cgpCount(tokyo, "east") != "absent" {
		t.Fatalf("east %v tokyo %v", east, tokyo)
	}
	expect(t, h.cgpCall("ap-northeast-1", "DELETE", "/profilingGroups/svc", nil, nil), 204, "")
	_, east = cgpGraph(t, h.cgpGet("us-east-1", "svc", "period=PT1H"))
	if cgpCount(east, "east") != "1" {
		t.Fatalf("deleting the Tokyo group removed us-east-1 data: %v", east)
	}
}

func TestCodeGuruProfilerStateSurvivesRestart(t *testing.T) {
	h := newCGP(t)
	h.cgpGroup("us-east-1", "svc")
	expect(t, h.cgpPost("us-east-1", "svc", "tok", cgpProfile(map[string]int{"a/b": 4})), 204, "")
	restarted, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{codeGuruProfiler})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	_, graph := cgpGraph(t, h.cgpGet("us-east-1", "svc", "period=PT1H"))
	if cgpCount(graph, "a/b") != "4" {
		t.Fatalf("graph after restart %v", graph)
	}
	before := cgpState(t, h.db)
	expect(t, h.cgpPost("us-east-1", "svc", "tok", cgpProfile(map[string]int{"a/b": 4})), 204, "")
	if cgpState(t, h.db) != before {
		t.Fatal("the profile token did not survive the restart")
	}
	listed := h.cgpTimes("us-east-1", "svc", "period=PT5M&"+cgpWindow(cgpClock.Add(-time.Hour), cgpClock.Add(time.Hour)))
	if got := cgpStarts(t, listed); len(got) != 1 {
		t.Fatalf("times after restart %v", got)
	}
}

func TestCodeGuruProfilerReadsGroupsStoredByThePreviousRelease(t *testing.T) {
	h := newCGP(t)
	// The generic catalog of the previous release stored this document and no profilingStatus.
	if _, err := h.db.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		VALUES('codeguruprofiler','us-east-1','profilingGroup','','legacy','legacy','arn:aws:codeguru-profiler:us-east-1:000000000000:profilingGroup/legacy',
		'{"agentOrchestrationConfig":{"profilingEnabled":false},"arn":"arn:aws:codeguru-profiler:us-east-1:000000000000:profilingGroup/legacy","computePlatform":"Default","createdAt":"2026-01-02T03:04:05.678Z","name":"legacy","updatedAt":"2026-01-02T03:04:05.678Z"}',
		'{"team":"a"}',7,1)`); err != nil {
		t.Fatal(err)
	}
	configured := h.cgpCall("us-east-1", "POST", "/profilingGroups/legacy/configureAgent", nil, nil)
	if configured.body["shouldProfile"] != false {
		t.Fatalf("legacy configuration %s", configured.raw)
	}
	expect(t, h.cgpPost("us-east-1", "legacy", "", cgpProfile(map[string]int{"a": 1})), 204, "")
	described := h.cgpCall("us-east-1", "GET", "/profilingGroups/legacy", nil, nil)
	status := described.body["profilingStatus"].(map[string]any)
	if status["latestAgentOrchestratedAt"] == nil || status["latestAgentProfileReportedAt"] == nil || described.body["tags"].(map[string]any)["team"] != "a" ||
		described.body["createdAt"] != "2026-01-02T03:04:05.678Z" {
		t.Fatalf("legacy described %s", described.raw)
	}
	listed := h.cgpCall("us-east-1", "GET", "/profilingGroups?includeDescription=true", nil, nil)
	if !strings.Contains(listed.raw, "latestAgentProfileReportedAt") {
		t.Fatalf("listed %s", listed.raw)
	}
}

func TestCodeGuruProfilerConcurrentPostsAllLand(t *testing.T) {
	h := newCGP(t)
	h.faults = nil // Requests run at the same time.
	h.cgpGroup("us-east-1", "svc")
	var wg sync.WaitGroup
	statuses := make(chan int, 24)
	for i := range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			data, _ := json.Marshal(cgpProfile(map[string]int{"a": 1}))
			req := httptest.NewRequest("POST", fmt.Sprintf("/profilingGroups/svc/agentProfile?profileToken=t%d", i), bytes.NewReader(data))
			req.Header.Set("Content-Type", "application/json")
			sign(req, "codeguru-profiler", "us-east-1")
			recorder := httptest.NewRecorder()
			h.engine.ServeHTTP(recorder, req)
			statuses <- recorder.Code
			if i%3 == 0 {
				req := httptest.NewRequest("POST", "/profilingGroups/svc/configureAgent", nil)
				sign(req, "codeguru-profiler", "us-east-1")
				recorder := httptest.NewRecorder()
				h.engine.ServeHTTP(recorder, req)
				if recorder.Code != http.StatusOK {
					statuses <- recorder.Code
				}
			}
		}()
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status != http.StatusNoContent {
			t.Fatalf("status %d", status)
		}
	}
	_, graph := cgpGraph(t, h.cgpGet("us-east-1", "svc", "period=PT1H"))
	if cgpCount(graph, "a") != "24" {
		t.Fatalf("graph %v", graph)
	}
}

func TestCodeGuruProfilerPostIsAtomicUnderStorageFaults(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return cgpClock }}, []*Service{codeGuruProfiler})
		if err != nil {
			t.Fatal(err)
		}
		serve := func(ctx context.Context, method, path string, body []byte) int {
			req := httptest.NewRequest(method, path, bytes.NewReader(body)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			sign(req, "codeguru-profiler", "us-east-1")
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, req)
			return recorder.Code
		}
		if code := serve(context.Background(), "POST", "/profilingGroups?clientToken=c", []byte(`{"profilingGroupName":"svc"}`)); code != 201 {
			t.Fatalf("create %d", code)
		}
		data, _ := json.Marshal(cgpProfile(map[string]int{"a/b": 2}))
		if code := serve(context.Background(), "POST", "/profilingGroups/svc/agentProfile?profileToken=first", data); code != 204 {
			t.Fatalf("first post %d", code)
		}
		return func(ctx context.Context) error {
			if code := serve(ctx, "POST", "/profilingGroups/svc/agentProfile?profileToken=second", data); code != 204 {
				return fmt.Errorf("status %d", code)
			}
			return nil
		}
	}
	t.Run("all writes survive failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	t.Run("explicit retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
}

func TestCodeGuruProfilerDamagedAggregatesAreReported(t *testing.T) {
	h := newCGP(t)
	h.cgpGroup("us-east-1", "svc")
	expect(t, h.cgpPost("us-east-1", "svc", "", cgpProfile(map[string]int{"a": 1})), 204, "")
	if _, err := h.db.Exec("UPDATE aws_codeguru_aggregates SET callgraph='[1]'"); err != nil {
		t.Fatal(err)
	}
	before := cgpState(t, h.db)
	expect(t, h.cgpGet("us-east-1", "svc", "period=PT1H"), 500, "")
	expect(t, h.cgpPost("us-east-1", "svc", "", cgpProfile(map[string]int{"a": 1})), 500, "")
	if cgpState(t, h.db) != before {
		t.Fatal("a damaged aggregate was changed")
	}
}

func TestCodeGuruProfilerUnboundOperationsStayUnimplemented(t *testing.T) {
	h := newCGP(t)
	h.cgpGroup("us-east-1", "svc")
	for _, c := range [][2]string{
		{"GET", "/internal/profilingGroups/svc/recommendations?startTime=1&endTime=2"},
		{"GET", "/internal/profilingGroups/svc/findingsReports?startTime=1&endTime=2"},
		{"GET", "/internal/findingsReports"},
		{"POST", "/profilingGroups/svc/frames/-/metrics?startTime=1&endTime=2"},
		{"POST", "/internal/profilingGroups/svc/anomalies/a/feedback"},
		{"POST", "/profilingGroups/svc/notificationConfiguration"},
		{"GET", "/profilingGroups/svc/notificationConfiguration"},
		{"DELETE", "/profilingGroups/svc/notificationConfiguration/00000000-0000-0000-0000-000000000000"},
		{"GET", "/profilingGroups/svc/policy"},
		{"PUT", "/profilingGroups/svc/policy/agentPermissions"},
		{"DELETE", "/profilingGroups/svc/policy/agentPermissions?revisionId=00000000-0000-0000-0000-000000000000"},
	} {
		expect(t, h.cgpCall("us-east-1", c[0], c[1], nil, nil), 501, "UnknownOperationException")
	}
}

func TestCodeGuruProfilerGroupQuotaIsTheDocumentedDefault(t *testing.T) {
	h := newCGP(t)
	for i := range 500 {
		h.cgpGroup("us-east-1", fmt.Sprint("g", i))
	}
	expect(t, h.cgpCall("us-east-1", "POST", "/profilingGroups?clientToken=last", nil, []byte(`{"profilingGroupName":"g500"}`)), 402, "ServiceQuotaExceededException")
	h.cgpGroup("ap-northeast-1", "g500")
}

func TestCodeGuruProfilerProfileTimePagesContinueAfterTheLastTimeWhenNewAggregatesAppear(t *testing.T) {
	h := newCGP(t)
	h.cgpGroup("us-east-1", "svc")
	for range 3 {
		expect(t, h.cgpPost("us-east-1", "svc", "", cgpProfile(map[string]int{"a": 1})), 204, "")
		h.now = h.now.Add(5 * time.Minute)
	}
	// Descending, the default order: 12:10, 12:05, 12:00.
	window := "period=PT5M&maxResults=1&" + cgpWindow(cgpClock.Add(-time.Hour), cgpClock.Add(2*time.Hour))
	first := h.cgpTimes("us-east-1", "svc", window)
	if got := cgpStarts(t, first); len(got) != 1 || got[0] != "11-06T12:10" {
		t.Fatalf("first page %v", got)
	}
	// A new aggregate at 12:15 appears between the pages; the next page must not repeat 12:10.
	expect(t, h.cgpPost("us-east-1", "svc", "", cgpProfile(map[string]int{"a": 1})), 204, "")
	second := h.cgpTimes("us-east-1", "svc", window+"&nextToken="+first.body["nextToken"].(string))
	if got := cgpStarts(t, second); len(got) != 1 || got[0] != "11-06T12:05" {
		t.Fatalf("second page %v", got)
	}
	third := h.cgpTimes("us-east-1", "svc", window+"&nextToken="+second.body["nextToken"].(string))
	if got := cgpStarts(t, third); len(got) != 1 || got[0] != "11-06T12:00" || third.body["nextToken"] != nil {
		t.Fatalf("third page %v %s", got, third.raw)
	}
	// Ascending continues after the last time too, without maxResults on the later page returning the rest.
	ascending := "period=PT5M&orderBy=TimestampAscending&" + cgpWindow(cgpClock.Add(-time.Hour), cgpClock.Add(2*time.Hour))
	page := h.cgpTimes("us-east-1", "svc", ascending+"&maxResults=2")
	if got := cgpStarts(t, page); strings.Join(got, ",") != "11-06T12:00,11-06T12:05" {
		t.Fatalf("ascending %v", got)
	}
	rest := h.cgpTimes("us-east-1", "svc", ascending+"&maxResults=2&nextToken="+page.body["nextToken"].(string))
	if got := cgpStarts(t, rest); strings.Join(got, ",") != "11-06T12:10,11-06T12:15" || rest.body["nextToken"] != nil {
		t.Fatalf("ascending rest %v %s", got, rest.raw)
	}
}

func TestCodeGuruProfilerAgentTrafficNeverRewritesTheGroupRow(t *testing.T) {
	h := newCGP(t)
	h.faults = nil // Requests run at the same time.
	h.cgpGroup("us-east-1", "svc")
	var generation int
	read := func() int {
		if err := h.db.QueryRow("SELECT generation FROM aws_catalog_resources WHERE name='svc'").Scan(&generation); err != nil {
			t.Fatal(err)
		}
		return generation
	}
	before := read()
	expect(t, h.cgpCall("us-east-1", "POST", "/profilingGroups/svc/configureAgent", nil, nil), 200, "")
	expect(t, h.cgpPost("us-east-1", "svc", "", cgpProfile(map[string]int{"a": 1})), 204, "")
	if read() != before {
		t.Fatal("agent traffic changed the group row's generation")
	}
	// Update returns the agent status; Create replays never show one.
	update, _ := json.Marshal(map[string]any{"agentOrchestrationConfig": map[string]any{"profilingEnabled": true}})
	updated := h.cgpCall("us-east-1", "PUT", "/profilingGroups/svc", nil, update)
	expect(t, updated, 200, "")
	if status, _ := updated.body["profilingStatus"].(map[string]any); status["latestAgentProfileReportedAt"] != "2026-11-06T12:01:02.345Z" {
		t.Fatalf("updated %s", updated.raw)
	}
	created := h.cgpCall("us-east-1", "POST", "/profilingGroups?clientToken=fresh", nil, []byte(`{"profilingGroupName":"fresh"}`))
	if created.body["profilingStatus"] != nil {
		t.Fatalf("created %s", created.raw)
	}

	// Agents post and configure while the group is tagged, updated and finally deleted.
	arn := url.PathEscape("arn:aws:codeguru-profiler:us-east-1:000000000000:profilingGroup/svc")
	stop := make(chan struct{})
	var agents sync.WaitGroup
	failures := make(chan string, 64)
	for i := range 4 {
		agents.Add(1)
		go func() {
			defer agents.Done()
			data, _ := json.Marshal(cgpProfile(map[string]int{"a": 1}))
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				path, code, body := "/profilingGroups/svc/agentProfile", http.StatusNoContent, data
				if (i+n)%2 == 1 {
					path, code, body = "/profilingGroups/svc/configureAgent", http.StatusOK, nil
				}
				req := httptest.NewRequest("POST", path, bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				sign(req, "codeguru-profiler", "us-east-1")
				recorder := httptest.NewRecorder()
				h.engine.ServeHTTP(recorder, req)
				if recorder.Code != code && recorder.Code != http.StatusNotFound {
					select {
					case failures <- fmt.Sprint(path, " ", recorder.Code, " ", recorder.Body.String()):
					default:
					}
				}
			}
		}()
	}
	for i := range 20 {
		expect(t, h.cgpCall("us-east-1", "POST", "/tags/"+arn, nil, []byte(fmt.Sprintf(`{"tags":{"k%d":"v"}}`, i))), 204, "")
		expect(t, h.cgpCall("us-east-1", "PUT", "/profilingGroups/svc", nil, update), 200, "")
	}
	expect(t, h.cgpCall("us-east-1", "DELETE", "/profilingGroups/svc", nil, nil), 204, "")
	close(stop)
	agents.Wait()
	close(failures)
	for failure := range failures {
		t.Fatal(failure)
	}
	var left int
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_codeguru_agent_status)+(SELECT count(*) FROM aws_codeguru_aggregates)").Scan(&left); err != nil || left != 0 {
		t.Fatalf("rows left after delete %d %v", left, err)
	}
}
