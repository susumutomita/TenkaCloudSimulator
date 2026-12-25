package dataflow

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
)

// A launch that the built-in template cannot do is refused, and a job whose
// input or output is not there fails with its reason.
func TestLaunchesAndJobsAreChecked(t *testing.T) {
	db, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := storage.New(db.Database(), storage.Config{Environment: "local", Projects: []storage.Project{{ID: "demo-project", Number: "1"}},
		AuthorizeTx: func(context.Context, *sql.Tx, storage.Actor, string, storage.Resource) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	e, err := New(db.Database(), Config{Environment: "local", Project: "demo-project", Owner: "owner", Locations: []string{"us-central1", "us-east1"},
		Subject: func(context.Context) (string, bool) { return "owner", true }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Database().Exec("INSERT INTO gcp_storage_buckets(environment,name,project,location,created) VALUES('local','texts','demo-project','US','2026-01-01T00:00:00Z')"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"in/a.txt", "zip/a.gz"} {
		if err := e.transact(t.Context(), func(tx *sql.Tx) error {
			return storage.WriteProjectText(t.Context(), tx, "local", "demo-project", "texts", name, []byte("one two"))
		}); err != nil {
			t.Fatal(err)
		}
	}
	send := func(code int, method, path, body, want string) string {
		t.Helper()
		r, w := httptest.NewRequest(method, path, strings.NewReader(body)), httptest.NewRecorder()
		r.Header.Set("Content-Type", "application/json")
		if e.ServeHTTP(w, r); w.Code != code || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s %s %.300s: %d %s, want %d with %s", method, path, body, w.Code, w.Body, code, want)
		}
		return w.Body.String()
	}
	launch := func(input, output, rest string) string {
		return fmt.Sprintf(`{"jobName":"count","parameters":{"inputFile":%q,"output":%q}%s}`, input, output, rest)
	}
	const in, out, templates = "gs://texts/in/*", "gs://texts/out/n", "gs://dataflow-templates/latest/Word_Count"
	for body, want := range map[string]string{
		`{"jobName":"Count"}`:                                               "jobName must match",
		launch("texts/in", out, ""):                                         "The parameter inputFile must be gs://BUCKET/PATTERN",
		launch("gs://texts/[", out, ""):                                     "The parameter inputFile is not a valid pattern.",
		launch(in, "gs://texts", ""):                                        "The parameter output must be gs://BUCKET/PREFIX.",
		launch(in, out+strings.Repeat("n", maxPath), ""):                    "A gs:// path has at most",
		launch(in, out, `,"environment":{"tempLocation":"tmp"}`):            "tempLocation must be a gs:// path.",
		launch(in, out, `,"environment":{"enableStreamingEngine":true}`):    "environment has a setting that is not supported",
		launch(in, out, `,"environment":{"additionalUserLabels":[]}`):       "Labels must be an object of texts",
		launch(in, out, `,"environment":{"additionalUserLabels":{"A":""}}`): "A label key must match",
		launch(in, out, `,"environment":{"numWorkers":3}`):                  "It has no worker VM",
		launch(in, out, `,"update":true`):                                   "Only a streaming job can be updated",
		launch(in, out, `,"gcsPath":"`+templates+`"`):                       "takes gcsPath from the query",
	} {
		send(400, "POST", launchURL, body, want)
	}
	send(400, "POST", launchURL+"&validateOnly=maybe", launch(in, out, ""), "validateOnly must be true or false.")
	send(400, "POST", launchURL+"&dynamicTemplate.gcsPath=gs://a/b", launch(in, out, ""), "A dynamic template needs a template file")
	send(400, "POST", base+"templates", launch(in, out, `,"update":false`), "has no member update.")
	send(400, "POST", base+"templates", launch(in, out, ""), "gcsPath is required.")
	send(400, "POST", base+"templates", launch(in, out, `,"gcsPath":"`+templates+`","location":"us-central1"`), "differs from that of the path.")

	const project = Prefix + "projects/demo-project/"
	for _, step := range []struct {
		code                     int
		method, path, body, want string
	}{
		{501, "POST", base + "flexTemplates:launch", "{}", "A Flex Template starts a container image"},
		{501, "GET", base + "snapshots", "", "does not serve this Dataflow method."},
		{400, "GET", project + "locations/europe-west1/jobs", "", "The simulator serves Dataflow only in us-central1, us-east1."},
		{400, "GET", base + "jobs?why=1", "", "is not supported by this method"},
		{400, "GET", base + "jobs?name=a&name=b", "", "must appear once."},
		{400, "GET", base + "jobs?filter=SOME", "", "filter must be one of UNKNOWN, ALL, TERMINATED, ACTIVE."},
		{400, "GET", base + "jobs?pageSize=x", "", "pageSize must be a whole number"},
		{400, "GET", base + "jobs?pageToken=x", "", "The page token is not one of this list"},
		{400, "GET", project + "jobs:aggregated?name=count", "", "does not filter by name."},
		{400, "GET", base + "jobs", "{}", "The request body must be empty."},
		{404, "GET", base + "jobs/none", "", "There is no job"},
		{400, "PUT", base + "jobs/none?updateMask=a", "{}", "updateMask changes the settings of a streaming job."},
		{400, "PUT", base + "jobs/none", `{"requestedState":"JOB_STATE_DRAINED"}`, "requestedState must be JOB_STATE_CANCELLED."},
	} {
		send(step.code, step.method, step.path, step.body, step.want)
	}

	// create starts a job in the location of the path and returns its ID.
	create := func(input, output string) string {
		t.Helper()
		reply := send(200, "POST", base+"templates", launch(input, output, `,"gcsPath":"`+templates+`","environment":{"additionalUserLabels":{"team":"a"}}`), `"id":"`)
		_, id, _ := strings.Cut(reply, `"id":"`)
		id, _, _ = strings.Cut(id, `"`)
		return id
	}
	run := func() {
		t.Helper()
		if worked, err := e.runNext(t.Context()); !worked || err != nil {
			t.Fatal(worked, err)
		}
	}
	for _, failing := range [][3]string{
		{"gs://texts/zip/*", out, "does not decompress the input zip/a.gz."},
		{in, "gs://none/n", "The bucket of the output does not exist in this project: none"},
		{in, "gs://texts/" + strings.Repeat("é", 512), "or the name is too long."},
	} {
		id := create(failing[0], failing[1])
		run()
		send(200, "GET", base+"jobs/"+id, "", `"currentState":"JOB_STATE_FAILED"`)
		send(200, "GET", base+"jobs/"+id+"/messages?minimumImportance=JOB_MESSAGE_ERROR", "", failing[2])
		send(400, "GET", base+"jobs/"+id+"/messages?startTime=now", "", "startTime must be an RFC 3339 time.")
	}

	// A running job that is cancelled ends without output.
	id := create(in, out)
	send(200, "GET", project+"jobs:aggregated?filter=ACTIVE", "", id)
	send(200, "GET", base+"jobs?filter=ALL&pageSize=1", "", id)
	if j, err := e.take(t.Context()); err != nil || j.state != running {
		t.Fatal(j, err)
	}
	for range 2 {
		send(200, "PUT", base+"jobs/"+id, `{"requestedState":"JOB_STATE_CANCELLED"}`, `"currentState":"JOB_STATE_CANCELLING"`)
	}
	run()
	send(200, "GET", base+"jobs/"+id+"?view=JOB_VIEW_ALL", "", `"currentState":"JOB_STATE_CANCELLED"`)
	if _, err := storage.ReadProjectObject(t.Context(), db.Database(), "local", "demo-project", "texts", "out/n-00000-of-00001", 1<<20); err == nil {
		t.Error("the cancelled job wrote its output")
	}

	// Run works until its context ends, and a launch wakes it.
	ctx, stop := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { e.Run(ctx); close(stopped) }()
	id = create(in, out)
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(5 * time.Millisecond) {
		if strings.Contains(send(200, "GET", base+"jobs/"+url.PathEscape(id), "", id), "JOB_STATE_DONE") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the job did not end")
		}
	}
	stop()
	<-stopped
}
