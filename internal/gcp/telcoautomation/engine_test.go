package telcoautomation

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest/resttest"
)

const (
	root       = Prefix + "projects/local-project/"
	collection = root + "locations/us-central1/orchestrationClusters/lab/blueprints"
	item       = collection + "/training"
	createBody = `{"sourceBlueprint":"local-example"}`
)

func environment(t *testing.T) *Engine {
	t.Helper()
	s, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	cfg := Config{Project: "local-project", Number: "100000000001", Owner: "admin", Enable: true, Subject: func(ctx context.Context) (string, bool) { return "admin", true }}
	e, err := New(s.Database(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *Engine) send(method, path, body string) (int, string) {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	e.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func (e *Engine) expect(t *testing.T, method, path, body string, status int) string {
	t.Helper()
	code, result := e.send(method, path, body)
	if code != status || !json.Valid([]byte(result)) {
		t.Fatalf("%s %s got %d, want %d: %.400s", method, path, code, status, result)
	}
	return result
}

func TestConstrainedLibraryAndScope(t *testing.T) {
	e := environment(t)
	cfg := Config{Project: e.api.Config.Project, Number: "100000000001", Owner: "outsider", Subject: e.api.Config.Subject}
	disabled, err := New(e.db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	disabled.expect(t, "GET", collection, "", 403)
	cfg.Enable = true
	if _, err = New(e.db, cfg); err == nil {
		t.Fatal("changed the owner of a bound project")
	}
	cfg.Owner = "admin"
	cfg.Enable = false
	disabled, err = New(e.db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	disabled.expect(t, "POST", collection+"?blueprintId=training", createBody, 501)
	e.expect(t, "POST", collection+"?blueprintId=training", `{"sourceBlueprint":"unknown"}`, 404)
	e.expect(t, "POST", strings.Replace(collection, "local-project/", "/", 1)+"?blueprintId=training", createBody, 501)
	e.expect(t, "POST", collection+"?blueprintId=training", createBody, 200)
	e.expect(t, "POST", collection+"?blueprintId=training", createBody, 409)
	e.expect(t, "POST", item+":approve", "{}", 400)
	e.expect(t, "GET", strings.Replace(item, "/lab/", "/other/", 1), "", 404)
	e.expect(t, "GET", strings.Replace(item, "us-central1", "global", 1), "", 400)
	e.expect(t, "POST", strings.Replace(collection, "blueprints", "deployments", 1), "{}", 501)
	e.expect(t, "POST", item+":propose", `{"force":true}`, 400)
	e.expect(t, "POST", item+":propose", "null", 400)
	before := e.expect(t, "GET", item+"?view=2", "", 200)
	for _, bad := range []string{
		`{"displayName":"a","displayName":"b"}`, `{"displayname":"x"}`, `{"name":"elsewhere","displayName":"x"}`,
		`{"displayName":"x","approvalState":"APPROVED"}`, `{"displayName":"x","labels":{"site":"a"}}`, `{"displayName":"\ud800"}`,
	} {
		e.expect(t, "PATCH", item+"?updateMask=displayName", bad, 400)
	}
	for _, bad := range []string{
		`{"path":"../config.yaml","content":"x"}`, `{"path":"config.yaml","deleted":true}`, `{"path":"config.yaml","content":"` + strings.Repeat("x", 16385) + `"}`,
	} {
		e.expect(t, "PATCH", item+"?updateMask=files", `{"files":[`+bad+`]}`, 400)
	}
	if before != e.expect(t, "GET", item+"?view=2", "", 200) {
		t.Fatal("rejected input changed a draft")
	}
	resttest.EveryMethod(t, e.api, map[string]string{"locations": "us-central1", "orchestrationClusters": Cluster, "blueprints": "training", "publicBlueprints": Source}, func(method, path, body string) (int, string) {
		return e.send(method, root+path, body)
	})
}

func TestReviewIsAtomicAndHistoryIsBounded(t *testing.T) {
	e := environment(t)
	e.expect(t, "POST", collection+"?blueprintId=training", createBody, 200)
	e.expect(t, "POST", item+":propose", "{}", 200)
	e.expect(t, "PATCH", item+"?updateMask=displayName", `{"displayName":"late edit"}`, 400)
	if _, err := e.db.Exec("CREATE TRIGGER stop_approval BEFORE INSERT ON gcp_telco_revisions BEGIN SELECT RAISE(ABORT,'interrupted'); END"); err != nil {
		t.Fatal(err)
	}
	before := e.expect(t, "GET", item, "", 200)
	e.expect(t, "POST", item+":approve", "{}", 500)
	if e.expect(t, "GET", item, "", 200) != before {
		t.Fatal("a failed commit published a revision")
	}
	if _, err := e.db.Exec("DROP TRIGGER stop_approval"); err != nil {
		t.Fatal(err)
	}
	outcomes := make(chan int, 2)
	for range 2 {
		go func() { status, _ := e.send("POST", item+":approve", "{}"); outcomes <- status }()
	}
	a, b := <-outcomes, <-outcomes
	if !(a == 200 && b == 400 || a == 400 && b == 200) {
		t.Fatalf("two concurrent approvals returned %d and %d", a, b)
	}
	snapshot := e.expect(t, "GET", item+"%401?view=2", "", 200)
	e.expect(t, "DELETE", item+"@1", "", 400)
	for n := 2; n <= maxRevisions+1; n++ {
		e.expect(t, "PATCH", item+"?updateMask=displayName,labels", fmt.Sprintf(`{"displayName":"revision %d","labels":{"site":"local"}}`, n), 200)
		e.expect(t, "POST", item+":propose", "{}", 200)
		if n <= maxRevisions {
			e.expect(t, "POST", item+":approve", "{}", 200)
		}
	}
	e.expect(t, "POST", item+":approve", "{}", 429)
	if !strings.Contains(e.expect(t, "GET", item, "", 200), proposed) || snapshot != e.expect(t, "GET", item+"@1?view=2", "", 200) {
		t.Fatal("changed proposal or saved revision at limit")
	}
	var result struct {
		Next  string      `json:"nextPageToken"`
		Items []blueprint `json:"blueprints"`
	}
	if err := json.Unmarshal([]byte(e.expect(t, "GET", item+":listRevisions?pageSize=9", "", 200)), &result); err != nil || result.Next == "" {
		t.Fatal(err)
	}
	token := url.QueryEscape(result.Next)
	e.expect(t, "GET", collection+"?pageToken="+token, "", 400)
	if err := json.Unmarshal([]byte(e.expect(t, "GET", item+":listRevisions?pageToken="+token, "", 200)), &result); err != nil || len(result.Items) != maxRevisions-9 || result.Items[0].Revision != "10" || len(result.Items[0].Files) != 0 {
		t.Fatalf("revision page: %v %v", result, err)
	}
	e.expect(t, "DELETE", item, "", 200)
	var count int
	if err := e.db.QueryRow("SELECT count(*) FROM gcp_telco_revisions").Scan(&count); err != nil || count != 0 {
		t.Fatal("orphaned revisions", count, err)
	}
	e.expect(t, "POST", collection+"?blueprintId=training", createBody, 200)
	e.expect(t, "GET", item+"@1", "", 404)
}

func TestRegionalQuotaAndScopedPages(t *testing.T) {
	e := environment(t)
	for i := range maxBlueprints {
		e.expect(t, "POST", fmt.Sprintf("%s?blueprintId=site-%02d", collection, i), createBody, 200)
	}
	e.expect(t, "POST", collection+"?blueprintId=overflow", createBody, 429)
	europe := strings.Replace(collection, "us-central1", "europe-west1", 1)
	e.expect(t, "POST", europe+"?blueprintId=overflow", createBody, 200)
	e.expect(t, "POST", collection+"/site-00:propose", "{}", 200)
	var one struct {
		Next  string      `json:"nextPageToken"`
		Items []blueprint `json:"blueprints"`
	}
	first := e.expect(t, "GET", collection+"?pageSize=1&filter=state%20%3D%20DRAFT", "", 200)
	if err := json.Unmarshal([]byte(first), &one); err != nil || len(one.Items) != 1 || one.Next == "" || one.Items[0].State != draft || len(one.Items[0].Files) != 0 {
		t.Fatal(first, err)
	}
	token := url.QueryEscape(one.Next)
	e.expect(t, "GET", europe+"?filter=state%20%3D%20DRAFT&pageToken="+token, "", 400)
	e.expect(t, "GET", collection+"?pageToken="+token, "", 400)
	e.expect(t, "DELETE", Prefix+one.Items[0].Name, "", 200)
	next := e.expect(t, "GET", collection+"?pageSize=1&filter=state%20%3D%20DRAFT&pageToken="+token, "", 200)
	if !strings.Contains(next, "site-02") {
		t.Fatal("cursor did not survive removal of previous result", next)
	}
	e.expect(t, "POST", collection+"?blueprintId=overflow", createBody, 200)
}
