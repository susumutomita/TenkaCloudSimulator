package dataflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
)

const (
	base      = Prefix + "projects/demo-project/locations/us-east1/"
	launchURL = base + "templates:launch?gcsPath=gs://dataflow-templates-us-east1/latest/Word_Count"
)

// A launched job counts the words of the objects of its pattern and writes
// what the counters say; a stopped run starts again and writes once.
func TestWordCountRunsOverCloudStorage(t *testing.T) {
	db, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := storage.New(db.Database(), storage.Config{Environment: "local", Projects: []storage.Project{{ID: "demo-project", Number: "1"}},
		AuthorizeTx: func(context.Context, *sql.Tx, storage.Actor, string, storage.Resource) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	subject := "owner"
	e, err := New(db.Database(), Config{Environment: "local", Project: "demo-project", Owner: "owner", Locations: []string{"us-central1", "us-east1"},
		Subject: func(context.Context) (string, bool) { return subject, true }})
	if err != nil {
		t.Fatal(err)
	}
	call := func(code int, method, path, body string) (reply map[string]any) {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != code {
			t.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, code)
		}
		return reply
	}
	run := func() {
		t.Helper()
		if worked, err := e.runNext(t.Context()); !worked || err != nil {
			t.Fatal(worked, err)
		}
	}
	body := func(name, input string) string {
		return fmt.Sprintf(`{"jobName":%q,"parameters":{"inputFile":%q,"output":"gs://texts/out/counts"},"environment":{"tempLocation":"gs://texts/tmp"}}`, name, input)
	}
	start := func(name, input string) string {
		t.Helper()
		return call(200, "POST", launchURL, body(name, input))["job"].(map[string]any)["id"].(string)
	}
	if _, err := db.Database().Exec("INSERT INTO gcp_storage_buckets(environment,name,project,location,created) VALUES('local','texts','demo-project','US','2026-01-01T00:00:00Z')"); err != nil {
		t.Fatal(err)
	}
	put := func(name, text string) error {
		return e.transact(t.Context(), func(tx *sql.Tx) error {
			return storage.WriteProjectText(t.Context(), tx, "local", "demo-project", "texts", name, []byte(text))
		})
	}
	for name, text := range map[string]string{"in/a.txt": "\ufeffDon't stop, stop\r\n \t\nStop 2x", "in/b.txt": "caf\u00e9 stop\r", "in/deep/c.txt": "hidden", "in/": "folder"} {
		if err := put(name, text); err != nil {
			t.Fatal(err)
		}
	}

	if got := call(200, "POST", launchURL+"&validateOnly=true", body("count", "gs://texts/in/*")); len(got) != 0 {
		t.Fatal("a dry run answered", got)
	}
	id := start("count", "gs://texts/in/*")
	for _, input := range []string{"gs://texts/in/*", "gs://texts/other"} {
		if refused := call(409, "POST", launchURL, body("count", input)); !strings.Contains(fmt.Sprint(refused), id) || !strings.Contains(fmt.Sprint(refused), "ALREADY_EXISTS") {
			t.Fatal("the refusal does not name the active job", refused)
		}
	}
	stopped, stop := context.WithCancel(t.Context())
	if j, err := e.take(stopped); err != nil || j.state != running { // The process stops during this run.
		t.Fatal(j, err)
	}
	stop()
	run()
	data, err := storage.ReadProjectObject(t.Context(), db.Database(), "local", "demo-project", "texts", "out/counts-00000-of-00001", 1<<20)
	if want := "Don't: 1\nStop: 1\ncaf: 1\nstop: 3\nx: 1\n"; err != nil || string(data) != want {
		t.Fatalf("output %q, want %q: %v", data, want, err)
	}
	if got := call(200, "GET", base+"jobs/"+id, ""); got["currentState"] != "JOB_STATE_DONE" || got["startTime"] == nil {
		t.Fatal(got)
	}
	counters := map[string]any{}
	for _, m := range call(200, "GET", base+"jobs/"+id+"/metrics", "")["metrics"].([]any) {
		name := m.(map[string]any)["name"].(map[string]any)
		context, _ := name["context"].(map[string]any)
		output, _ := context["output_user_name"].(string)
		counters[name["name"].(string)+output] = m.(map[string]any)["scalar"]
	}
	if counters["emptyLines"] != 1.0 || counters["ElementCountReadLines/Read.out0"] != 4.0 || counters["ObjectsRead"] != 2.0 || counters["ElementCountMapElements/Map.out0"] != 5.0 {
		t.Fatal(counters)
	}

	// Nine of a word fill the limit of the output. The tenth takes one byte more.
	long := strings.Repeat("a", maxOutput-len(": 9\n"))
	full := wordCount{words: map[string]int64{long: 9}}
	if fits := full.shards(); len(fits) != 1 || len(fits[0]) != maxOutput {
		t.Fatal("an output of exactly the limit was refused")
	}
	if full.words[long]++; full.shards() != nil {
		t.Fatal("an output over the limit was accepted")
	}

	missing := start("missing", "gs://texts/none*")
	run()
	said := call(200, "GET", base+"jobs/"+missing+"/messages?minimumImportance=JOB_MESSAGE_ERROR", "")["jobMessages"].([]any)
	if len(said) != 1 || !strings.Contains(said[0].(map[string]any)["messageText"].(string), "No files matched spec: gs://texts/none*") {
		t.Fatal(said)
	}
	waiting, cancel := start("waiting", "gs://texts/in/*"), `{"requestedState":"JOB_STATE_CANCELLED"}`
	if got := call(200, "PUT", base+"jobs/"+waiting, cancel); got["currentState"] != "JOB_STATE_CANCELLED" {
		t.Fatal(got)
	}
	call(400, "PUT", base+"jobs/"+waiting, cancel)
	seen, token := []string{}, ""
	for range 3 {
		got := call(200, "GET", base+"jobs?filter=TERMINATED&pageSize=1&pageToken="+token, "")
		seen = append(seen, got["jobs"].([]any)[0].(map[string]any)["name"].(string))
		token, _ = got["nextPageToken"].(string)
	}
	if !slices.Equal(seen, []string{"waiting", "missing", "count"}) || token != "" {
		t.Fatal(seen, token)
	}

	call(400, "POST", strings.Replace(launchURL, "Word_Count", "GCS_Text_to_BigQuery", 1), body("other", "gs://texts/in/*"))
	call(501, "POST", base+"jobs", `{"steps":[]}`)
	subject = "someone"
	if denied := call(403, "GET", base+"jobs/none", ""); !strings.Contains(fmt.Sprint(denied), "dataflow.jobs.get") {
		t.Fatal(denied)
	}
}
