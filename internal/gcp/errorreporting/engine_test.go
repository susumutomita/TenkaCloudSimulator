package errorreporting

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

type subjectKey struct{}

const testProject = "test-project"
const erPrefix = "/clouderrorreporting/v1beta1/projects/" + testProject + "/"

var fixedTime = time.Date(2026, 10, 1, 12, 0, 0, 123, time.UTC)

type harness struct {
	engine  *Engine
	storage *core.Store
}

func openTest(t *testing.T, path, project string) *harness {
	t.Helper()
	db, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Project: project, Owner: "owner", Now: func() time.Time { return fixedTime }, Subject: func(c context.Context) (string, bool) { s, ok := c.Value(subjectKey{}).(string); return s, ok }}
	e, err := New(db.Database(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &harness{e, db}
}
func (h *harness) call(t *testing.T, actor, method, path string, body any, want int) map[string]any {
	t.Helper()
	var wire []byte
	if raw, ok := body.([]byte); ok {
		wire = raw
	} else if body != nil {
		var err error
		wire, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(wire)).WithContext(context.WithValue(t.Context(), subjectKey{}, actor))
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	h.engine.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s %s: got HTTP %d want %d: %s", method, path, w.Code, want, w.Body.String())
	}
	var v map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}
func sample(message string) map[string]any {
	return map[string]any{"message": message, "serviceContext": map[string]string{"service": "batch", "version": "1"}, "context": map[string]any{"user": "operator-a", "reportLocation": map[string]any{"functionName": "prepare", "filePath": "worker.go", "lineNumber": 22}}}
}
func report(t *testing.T, h *harness, e map[string]any) {
	t.Helper()
	if r := h.call(t, "owner", "POST", erPrefix+"events:report", e, 200); len(r) != 0 {
		t.Fatal("Report must return empty response")
	}
}
func groupStats(t *testing.T, h *harness, query string) []any {
	t.Helper()
	return h.call(t, "owner", "GET", erPrefix+"groupStats"+query, nil, 200)["errorGroupStats"].([]any)
}
func logBody(p string) map[string]any {
	return map[string]any{"resourceNames": []string{"projects/" + p}, "filter": `logName="projects/` + p + `/logs/clouderrorreporting.googleapis.com%2Freported_errors"`}
}
func logs(t *testing.T, h *harness) []any {
	t.Helper()
	return h.call(t, "owner", "POST", logsPath, logBody(testProject), 200)["entries"].([]any)
}
func counts(t *testing.T, h *harness) (int, int, int) {
	t.Helper()
	var a, b, c int
	err := h.storage.Database().QueryRow(`SELECT (SELECT COUNT(*) FROM gcp_error_groups),(SELECT COUNT(*) FROM gcp_error_occurrences),(SELECT COUNT(*) FROM gcp_error_source_logs)`).Scan(&a, &b, &c)
	if err != nil {
		t.Fatal(err)
	}
	return a, b, c
}

func TestReportingNativeLogGroupLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "team.sqlite")
	h := openTest(t, path, testProject)
	a := sample("Batch write failed in first worker")
	a["eventTime"] = fixedTime.Add(-time.Hour).Format(stampLayout)
	report(t, h, a)
	report(t, h, sample("Batch write failed in second worker"))
	stats := groupStats(t, h, "")
	if len(stats) != 1 {
		t.Fatalf("%v", stats)
	}
	st := stats[0].(map[string]any)
	g := st["group"].(map[string]any)
	id := g["groupId"].(string)
	if st["count"] != "2" || st["affectedUsersCount"] != "1" || st["firstSeenTime"] != a["eventTime"] || st["lastSeenTime"] != fixedTime.Format(stampLayout) || st["numAffectedServices"] != float64(1) {
		t.Fatalf("wrong aggregates: %v", st)
	}
	l := logs(t, h)
	if len(l) != 2 {
		t.Fatal(l)
	}
	for _, item := range l {
		row := item.(map[string]any)
		payload := row["jsonPayload"].(map[string]any)
		if row["logName"] != h.engine.logName() || row["severity"] != "ERROR" || payload["@type"] != "type.googleapis.com/google.devtools.clouderrorreporting.v1beta1.ReportedErrorEvent" || !strings.HasPrefix(payload["message"].(string), "Batch write failed") || row["resource"].(map[string]any)["type"] != "global" {
			t.Fatal("wrong native log entry")
		}
	}
	ep := erPrefix + "events?groupId=" + id
	events := h.call(t, "owner", "GET", ep, nil, 200)["errorEvents"].([]any)
	if len(events) != 2 || events[1].(map[string]any)["eventTime"] != a["eventTime"] {
		t.Fatal("wrong native events")
	}
	gp := erPrefix + "groups/" + id
	g["resolutionStatus"] = "RESOLVED"
	g["trackingIssues"] = []any{map[string]any{"url": "https://example.org/issues/1"}}
	h.call(t, "owner", "PUT", gp, g, 200)
	report(t, h, sample("Batch write failed again"))
	got := h.call(t, "owner", "GET", gp, nil, 200)
	if got["resolutionStatus"] != "OPEN" || len(got["trackingIssues"].([]any)) != 1 {
		t.Fatal("resolved recurrence lost group metadata")
	}
	got["resolutionStatus"] = "MUTED"
	h.call(t, "owner", "PUT", gp, got, 200)
	report(t, h, sample("Batch write failed muted"))
	if g, e, l := counts(t, h); g != 1 || e != 3 || l != 4 {
		t.Fatal("muted report must only append source log", g, e, l)
	}
	if err := h.storage.Close(); err != nil {
		t.Fatal(err)
	}
	h = openTest(t, path, testProject)
	if h.call(t, "owner", "GET", gp, nil, 200)["resolutionStatus"] != "MUTED" || len(logs(t, h)) != 4 || len(h.call(t, "owner", "GET", ep, nil, 200)["errorEvents"].([]any)) != 3 {
		t.Fatal("restart lost data")
	}
	got["resolutionStatus"] = "RESOLVED"
	h.call(t, "owner", "PUT", gp, got, 200)
	h.call(t, "owner", "DELETE", erPrefix+"events", nil, 200)
	if len(groupStats(t, h, "")) != 0 || h.call(t, "owner", "GET", gp, nil, 200)["resolutionStatus"] != "OPEN" || len(logs(t, h)) != 4 {
		t.Fatal("project purge erased source logs or preserved count")
	}
}
func TestReportingOwnerValidationAndAtomicFailures(t *testing.T) {
	h := openTest(t, "", testProject)
	for _, path := range []string{erPrefix + "events:report", "/clouderrorreporting/v1beta1/projects/other-project/events:report"} {
		h.call(t, "foreign", "POST", path, sample("ordinary sample"), 403)
	}
	h.call(t, "owner", "POST", "/clouderrorreporting/v1beta1/projects/other-project/events:report", sample("ordinary sample"), 403)
	h.call(t, "owner", "POST", "/clouderrorreporting/v1beta1/projects/test-project/locations/us-central1/events:report", sample("ordinary sample"), 501)
	for _, raw := range [][]byte{[]byte(`{}`), []byte(`{"message":"a","message":"b"}`), []byte(`{"unexpected":true}`), []byte(`{"message":null}`), []byte(`{"context":{}}`), []byte(`{"message":"\ud800"}`), []byte("[]")} {
		h.call(t, "owner", "POST", erPrefix+"events:report", raw, 400)
	}
	for _, dt := range []time.Duration{-31 * 24 * time.Hour, 25 * time.Hour} {
		ev := sample("early or late")
		ev["eventTime"] = fixedTime.Add(dt).Format(stampLayout)
		h.call(t, "owner", "POST", erPrefix+"events:report", ev, 400)
	}
	h.call(t, "owner", "POST", logsPath, logBody("other-project"), 403)
	h.call(t, "owner", "GET", erPrefix+"events", nil, 400)
	h.call(t, "owner", "GET", erPrefix+"groupStats?serviceFilter.resourceType=global", nil, 501)
	h.call(t, "owner", "GET", erPrefix+"groups/"+strings.Repeat("A", 22), nil, 404)
	for _, table := range []string{"gcp_error_source_logs", "gcp_error_occurrences"} {
		if _, err := h.storage.Database().Exec("CREATE TRIGGER stop_write BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(IGNORE); END;"); err != nil {
			t.Fatal(err)
		}
		h.call(t, "owner", "POST", erPrefix+"events:report", sample("rollback test"), 500)
		if g, e, l := counts(t, h); g+e+l != 0 {
			t.Fatal("orphaned write", g, e, l)
		}
		if _, err := h.storage.Database().Exec("DROP TRIGGER stop_write"); err != nil {
			t.Fatal(err)
		}
	}
	r := httptest.NewRequest("POST", erPrefix+"events:report", strings.NewReader("{}"))
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), subjectKey{}, "owner"))
	cancel()
	r = r.WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.engine.ServeHTTP(w, r)
	if w.Code == 200 {
		t.Fatal("cancelled mutation succeeded")
	}
	group, events, logs := counts(t, h)
	if group+events+logs != 0 {
		t.Fatal("denial mutated state")
	}
}
func TestReportingListTokensIsolationAndBoundedRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	h := openTest(t, path, testProject)
	peer := openTest(t, "", testProject)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); report(t, h, sample("Concurrent example failure")) }()
	}
	wg.Wait()
	h.call(t, "owner", "POST", erPrefix+"events:report", sample("Other group failure"), 200)
	r := h.call(t, "owner", "GET", erPrefix+"groupStats?pageSize=1", nil, 200)
	token := r["nextPageToken"].(string)
	if len(r["errorGroupStats"].([]any)) != 1 {
		t.Fatal("wrong page size")
	}
	h.call(t, "owner", "GET", erPrefix+"groupStats?pageSize=1&pageToken="+token, nil, 200)
	peer.call(t, "owner", "GET", erPrefix+"groupStats?pageSize=1&pageToken="+token, nil, 400)
	h.call(t, "owner", "GET", erPrefix+"groupStats?pageSize=2&pageToken="+token, nil, 400)
	if len(groupStats(t, peer, "")) != 0 || len(logs(t, peer)) != 0 {
		t.Fatal("peer saw source log")
	}
	filtered := groupStats(t, h, "?serviceFilter.service=absent")
	if len(filtered) != 0 {
		t.Fatal("filter ignored")
	}
	report(t, h, sample("New separate group"))
	h.call(t, "owner", "GET", erPrefix+"groupStats?pageSize=1&pageToken="+token, nil, 400)
	req := logBody(testProject)
	req["pageSize"] = 2
	req["orderBy"] = "timestamp desc"
	first := h.call(t, "owner", "POST", logsPath, req, 200)
	req["pageToken"] = first["nextPageToken"]
	next := h.call(t, "owner", "POST", logsPath, req, 200)
	if len(first["entries"].([]any)) != 2 || len(next["entries"].([]any)) != 2 || first["entries"].([]any)[0].(map[string]any)["insertId"] == next["entries"].([]any)[0].(map[string]any)["insertId"] {
		t.Fatal("unstable page")
	}
	if err := h.storage.Close(); err != nil {
		t.Fatal(err)
	}
	h = openTest(t, path, testProject)
	h.call(t, "owner", "POST", logsPath, req, 400)
	h.engine.cfg.Now = func() time.Time { return fixedTime.Add(31 * 24 * time.Hour) }
	if len(groupStats(t, h, "")) != 0 || len(logs(t, h)) != 0 {
		t.Fatal("expired entries survived")
	}
}
func TestReportingQuotasAndConfiguration(t *testing.T) {
	h := openTest(t, "", testProject)
	cfg := h.engine.cfg
	cfg.Owner = "different"
	if _, err := New(h.storage.Database(), cfg); err == nil {
		t.Fatal("adopted persisted project")
	}
	if _, err := New(nil, Config{}); err == nil {
		t.Fatal("invalid config")
	}
	_, err := h.storage.Database().Exec(`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<?)
		INSERT INTO gcp_error_source_logs(project,insert_id,stamp,document) SELECT ?,printf('seed%d',i),?,'{}' FROM seq`, maxLogs, testProject, fixedTime.Format(stampLayout))
	if err != nil {
		t.Fatal(err)
	}
	h.call(t, "owner", "POST", erPrefix+"events:report", sample("capacity test"), 429)
	if n, g, l := counts(t, h); n != 0 || g != 0 || l != maxLogs {
		t.Fatal(n, g, l)
	}
}
