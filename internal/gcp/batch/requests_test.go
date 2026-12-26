package batch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/test/storagefault"
)

// The checks of a job and of its requests, and the pages of the lists.
func TestJobsAndListsAreChecked(t *testing.T) {
	db := storagefault.Open(t)
	e, err := New(db.DB, Config{Project: "tenkacloud-local", Owner: "owner", Locations: []string{"us-central1"},
		Subject: func(context.Context) (string, bool) { return "owner", true },
		Python: func(context.Context) (Runner, error) {
			return guest(func(environment map[string]string) int { return len(environment["FAIL"]) }), nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	serve := func(w http.ResponseWriter, r *http.Request) { db.Serve(e, w, r) }
	send := func(code int, method, path, body, want string) string {
		t.Helper()
		r, w := httptest.NewRequest(method, path, strings.NewReader(body)), httptest.NewRecorder()
		r.Header.Set("Content-Type", "application/json")
		if serve(w, r); w.Code != code || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s %s %.300s: %d %s, want %d with %s", method, path, body, w.Code, w.Body, code, want)
		}
		return w.Body.String()
	}
	const script = `"runnables":[{"script":{"text":"#!/usr/bin/python3\n"}}]`
	group := func(settings, task string) string {
		return `{"taskGroups":[{` + settings + `"taskSpec":{` + task + `}}]}`
	}
	for body, want := range map[string]string{
		`{"priority":"100","taskGroups":[]}`:                                                    "job.priority must be from 0 to 99.",
		`{"taskGroups":[]}`:                                                                     "must hold exactly one task group.",
		group(`"taskCount":"21",`, script):                                                      "taskCount must be from 1 to 20",
		group(`"parallelism":"5001",`, script):                                                  "parallelism must be from 1 to 5000.",
		group(`"parallelism":2,"schedulingPolicy":"IN_ORDER",`, script):                         "parallelism must be 1 if schedulingPolicy is IN_ORDER.",
		group(`"schedulingPolicy":"LATER",`, script):                                            "schedulingPolicy must be AS_SOON_AS_POSSIBLE or IN_ORDER.",
		group("", `"maxRetryCount":11,`+script):                                                 "maxRetryCount must be from 0 to 10.",
		group("", `"runnables":[]`):                                                             "must hold exactly one script runnable",
		group("", `"maxRunDuration":"60s",`+script):                                             "maxRunDuration must be a duration such as 2.5s",
		group("", `"environment":{"variables":{"BATCH_A":"x"}},`+script):                        "does not begin with BATCH_",
		group("", `"environment":{"variables":{"A":"`+strings.Repeat("x", 4<<10)+`"}},`+script): "4 KiB of them",
	} {
		send(400, "POST", jobsPath, body, want)
	}
	const location = "/batch/v1/projects/tenkacloud-local/locations/us-central1"
	send(200, "POST", jobsPath+"?jobId=a", group(`"schedulingPolicy":"IN_ORDER","taskCount":2,`, `"maxRunDuration":"2.5s",`+script), `"state":"QUEUED"`)
	send(200, "POST", jobsPath+"?job_id=b", group(`"schedulingPolicy":"SCHEDULING_POLICY_UNSPECIFIED",`, `"environment":{"variables":{"FAIL":"x"}},`+script), `"state":"QUEUED"`)
	for _, step := range []struct {
		code                     int
		method, path, body, want string
	}{
		{409, "POST", jobsPath + "?jobId=a", group("", script), "already exists."},
		{400, "POST", jobsPath + "?jobId=A", group("", script), "jobId must have at most 63 lowercase letters"},
		{400, "POST", jobsPath + "?jobId=c&job_id=c", group("", script), "Give the job ID once."},
		{400, "POST", jobsPath + "/a:cancel", `{"requestId":"1"}`, "must be an empty JSON object"},
		{400, "GET", jobsPath + "?why=1", "", "is not supported by this method"},
		{400, "GET", jobsPath + "?pageSize=1&pageSize=2", "", "must appear once."},
		{400, "GET", jobsPath + "?pageSize=x", "", "Invalid pageSize."},
		{400, "GET", jobsPath + "?pageToken=x", "", "Invalid page token for this list."},
		{400, "GET", jobsPath + "?orderBy=state", "", "orderBy must be"},
		{400, "GET", jobsPath, "{}", "The request body must be empty."},
		{404, "GET", strings.Replace(jobsPath, "us-central1", "europe-west1", 1), "", "locations/europe-west1"},
		{404, "GET", jobsPath + "/a/taskGroups/group1/tasks", "", "taskGroups/group1"},
		{404, "GET", jobsPath + "/a/taskGroups/group0/tasks/9", "", "tasks/9"},
		{404, "GET", location + "/operations/none", "", "operations/none"},
		{501, "PATCH", jobsPath + "/a", "{}", "UNIMPLEMENTED"},
	} {
		send(step.code, step.method, step.path, step.body, step.want)
	}
	next := regexp.MustCompile(`"nextPageToken":"([^"]+)"`)
	for path, want := range map[string][2]string{
		jobsPath + "?pageSize=1&orderBy=name%20desc":       {"/jobs/b\"", "/jobs/a\""},
		jobsPath + "?pageSize=1&orderBy=create_time":       {"/jobs/a\"", "/jobs/b\""},
		jobsPath + "/a/taskGroups/group0/tasks?pageSize=1": {"tasks/0\"", "tasks/1\""},
	} {
		token := next.FindStringSubmatch(send(200, "GET", path, "", want[0]))
		if len(token) != 2 {
			t.Fatal("no second page of", path)
		}
		if last := send(200, "GET", path+"&pageToken="+token[1], "", want[1]); next.MatchString(last) {
			t.Error("a third page of", path)
		}
	}

	// Run works until its context ends. Then the jobs are done and can be deleted.
	ctx, stop := context.WithCancel(t.Context())
	stopped, whole := make(chan struct{}), serve
	serve = e.ServeHTTP // no faults while the worker writes
	go func() { e.Run(ctx); close(stopped) }()
	for deadline := time.Now().Add(time.Minute); !strings.Contains(send(200, "GET", jobsPath+"/b", "", "/jobs/b"), `"state":"FAILED"`); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the job did not end")
		}
	}
	stop()
	<-stopped
	serve = whole
	send(200, "GET", jobsPath+"/a", "", `"state":"SUCCEEDED"`)
	send(400, "POST", jobsPath+"/a:cancel", "{}", "Only a job that is QUEUED, SCHEDULED or RUNNING can be cancelled")
	deleted := regexp.MustCompile(`operations/[^"]+`).FindString(send(200, "DELETE", jobsPath+"/a", "", "operations/"))
	send(200, "GET", location+"/"+deleted, "", `"done":true`)
}
