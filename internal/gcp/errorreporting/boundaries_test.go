package errorreporting

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestErrorReportingNativeBoundaries(t *testing.T) {
	h := openTest(t, "", testProject)
	for _, check := range []struct {
		path string
		owns bool
	}{{logsPath, true}, {erPrefix + "groupStats", true}, {"/logging/v2/projects/test-project/sinks", false}, {"/clouderrorreportingSuffix", false}} {
		if Owns(httptest.NewRequest("GET", check.path, nil)) != check.owns {
			t.Fatal("routing scope", check.path)
		}
	}
	report(t, h, sample("Service operation failed first"))
	row := groupStats(t, h, "?alt=json&prettyPrint=false")[0].(map[string]any)["group"].(map[string]any)
	id := row["groupId"].(string)
	p := erPrefix + "groups/" + id
	for u, code := range map[string]int{
		"/clouderrorreporting/v2": 501, erPrefix + "groups/bad": 400,
		erPrefix + "groupStats?bad=%zz": 400, erPrefix + "groupStats?pageSize=1&pageSize=2": 400,
		erPrefix + "groupStats?alt=proto": 400, erPrefix + "groupStats?prettyPrint=no": 400,
		p + "?pageSize=1": 400, erPrefix + "groupStats?timeRange.period=garbage": 400,
		erPrefix + "groupStats?groupId=short": 400, erPrefix + "groupStats?pageSize=101": 400,
		erPrefix + "groupStats?order=weird": 400, erPrefix + "events?groupId=" + id + "&order=COUNT_DESC": 400,
		erPrefix + "groupStats?serviceFilter.service=" + strings.Repeat("a", 129): 400,
		erPrefix + "groupStats?pageToken=x":                                       400, erPrefix + "groupStats?pageToken=" + strings.Repeat("x", 4100): 400,
	} {
		h.call(t, "owner", "GET", u, nil, code)
	}
	h.call(t, "owner", "GET", p, map[string]any{}, 400)
	h.call(t, "owner", "POST", erPrefix+"events:report", nil, 400)
	h.call(t, "owner", "POST", erPrefix+"events:report", []byte(strings.Repeat("z", maxWire+1)), 400)
	for _, b := range []any{
		map[string]any{}, map[string]any{"name": "wrong"}, map[string]any{"name": row["name"], "groupId": "mismatch"},
		map[string]any{"name": row["name"], "resolutionStatus": "unknown"}, map[string]any{"name": row["name"], "trackingIssues": []any{map[string]string{"url": "relative"}}},
		map[string]any{"name": row["name"], "trackingIssues": []any{nil, nil, nil, nil, nil, nil}},
	} {
		h.call(t, "owner", "PUT", p, b, 400)
	}
	h.call(t, "owner", "PUT", p, map[string]any{"name": row["name"]}, 200)
	nonexistent := strings.Repeat("q", 22)
	h.call(t, "owner", "PUT", erPrefix+"groups/"+nonexistent, map[string]any{"name": "projects/" + testProject + "/groups/" + nonexistent}, 404)
	for _, spec := range []struct {
		key  string
		val  any
		code int
	}{{"pageSize", 101, 400}, {"pageSize", "1", 400}, {"orderBy", "desc", 501}, {"filter", "logName = \"invalid\"", 501}, {"bogus", true, 400}} {
		body := logBody(testProject)
		body[spec.key] = spec.val
		h.call(t, "owner", "POST", logsPath, body, spec.code)
	}
	for _, test := range []struct {
		msg, service, user string
		when               time.Time
	}{
		{"Other failure occurred", "second", "x", fixedTime.Add(-25 * time.Hour)},
		{"Other failure occurred now", "first", "y", fixedTime.Add(-5 * time.Minute)},
		{"Service operation failed last", "first", "z", fixedTime.Add(-20 * time.Minute)},
	} {
		body := sample(test.msg)
		body["eventTime"] = test.when.Format(stampLayout)
		body["serviceContext"] = map[string]string{"service": test.service, "version": "2"}
		body["context"].(map[string]any)["user"] = test.user
		report(t, h, body)
	}
	for _, order := range []string{"COUNT_DESC", "CREATED_DESC", "LAST_SEEN_DESC", "AFFECTED_USERS_DESC"} {
		items := groupStats(t, h, "?order="+order)
		if len(items) != 2 {
			t.Fatal(order, len(items))
		}
		for _, item := range items {
			if item.(map[string]any)["representative"] == nil {
				t.Fatal("missing sample")
			}
		}
	}
	h.call(t, "owner", "GET", erPrefix+"events?"+url.Values{"groupId": {id}, "timeRange.period": {"PERIOD_1_HOUR"}, "serviceFilter.version": {"2"}}.Encode(), nil, 200)
}
func TestErrorReportingWriteReceipts(t *testing.T) {
	h := openTest(t, "", testProject)
	report(t, h, sample("Already saved group"))
	row := groupStats(t, h, "")[0].(map[string]any)["group"].(map[string]any)
	path := erPrefix + "groups/" + row["groupId"].(string)
	row["resolutionStatus"] = "RESOLVED"
	for _, spec := range []struct {
		name, create, method, path string
		body                       any
	}{
		{"ignored-update", "BEFORE UPDATE ON gcp_error_groups BEGIN SELECT RAISE(IGNORE); END", "PUT", path, row},
		{"rewritten-update", "AFTER UPDATE ON gcp_error_groups BEGIN UPDATE gcp_error_groups SET status='MUTED' WHERE project=NEW.project AND id=NEW.id; END", "PUT", path, row},
		{"ignored-delete", "BEFORE DELETE ON gcp_error_occurrences BEGIN SELECT RAISE(IGNORE); END", "DELETE", erPrefix + "events", nil},
		{"abort-delete", "BEFORE DELETE ON gcp_error_occurrences BEGIN SELECT RAISE(ABORT,'injected'); END", "DELETE", erPrefix + "events", nil},
		{"abort-revision", "BEFORE UPDATE OF revision ON gcp_error_projects BEGIN SELECT RAISE(ABORT,'injected'); END", "POST", erPrefix + "events:report", sample("Another group fails")},
		{"abort-log", "BEFORE INSERT ON gcp_error_source_logs BEGIN SELECT RAISE(ABORT,'injected'); END", "POST", erPrefix + "events:report", sample("Another group fails")},
		{"abort-group", "BEFORE INSERT ON gcp_error_groups BEGIN SELECT RAISE(ABORT,'injected'); END", "POST", erPrefix + "events:report", sample("Another group fails")},
		{"corrupt-log", "AFTER INSERT ON gcp_error_source_logs BEGIN UPDATE gcp_error_source_logs SET document='{}' WHERE project=NEW.project AND insert_id=NEW.insert_id; END", "POST", erPrefix + "events:report", sample("Another group fails")},
	} {
		t.Run(spec.name, func(t *testing.T) {
			if _, err := h.storage.Database().Exec("CREATE TRIGGER receipt_fault " + spec.create); err != nil {
				t.Fatal(err)
			}
			h.call(t, "owner", spec.method, spec.path, spec.body, 500)
			if _, err := h.storage.Database().Exec("DROP TRIGGER receipt_fault"); err != nil {
				t.Fatal(err)
			}
			if g, e, l := counts(t, h); g != 1 || e != 1 || l != 1 {
				t.Fatalf("wrong post-failure state %d/%d/%d", g, e, l)
			}
			if h.call(t, "owner", "GET", path, nil, 200)["resolutionStatus"] != "OPEN" {
				t.Fatal("changed prior group")
			}
		})
	}
	doc, err := json.Marshal([]issue{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.storage.Database().Exec("UPDATE gcp_error_groups SET tracking='broken'"); err != nil {
		t.Fatal(err)
	}
	h.call(t, "owner", "GET", path, nil, 500)
	if _, err = h.storage.Database().Exec("UPDATE gcp_error_groups SET tracking=?", string(doc)); err != nil {
		t.Fatal(err)
	}
	if _, err = h.storage.Database().Exec("UPDATE gcp_error_source_logs SET document='broken'"); err != nil {
		t.Fatal(err)
	}
	h.call(t, "owner", "GET", erPrefix+"groupStats", nil, 500)
	h.call(t, "owner", "POST", logsPath, logBody(testProject), 500)
	if _, err = h.storage.Database().Exec("UPDATE gcp_error_projects SET owner='changed'"); err != nil {
		t.Fatal(err)
	}
	h.call(t, "owner", "GET", path, nil, 403)
}
