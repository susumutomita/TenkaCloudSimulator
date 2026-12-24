package batch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
	"github.com/tetratelabs/wazero/sys"
)

const jobsPath = "/batch/v1/projects/tenkacloud-local/locations/us-central1/jobs"

// guest stands for the interpreter: it returns the exit status of the script
// with the environment, or -1 to run until it is stopped.
type guest func(environment map[string]string) int

func (g guest) Run(ctx context.Context, in pythonruntime.Invocation) (pythonruntime.Result, error) {
	if _, err := pythonruntime.ValidateCode(in.Code, in.Handler); err != nil {
		return pythonruntime.Result{}, err
	}
	if err := in.Begin(); err != nil {
		return pythonruntime.Result{}, err
	}
	status := g(in.Environment)
	if status < 0 {
		<-ctx.Done()
		return pythonruntime.Result{}, ctx.Err()
	}
	return pythonruntime.Result{}, sys.NewExitError(uint32(status))
}

const jobBody = `{"taskGroups":[{"taskCount":"2","taskSpec":{"maxRetryCount":1,"environment":{"variables":{"NAME":"value"}},
	"runnables":[{"script":{"text":"#!/usr/bin/env python3\nprint('hello')"}}]}}]}`

func TestJobsRunTheirScripts(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var python guest
	subject := "owner"
	open := func() *Engine {
		engine, err := New(store.Database(), Config{Project: "tenkacloud-local", Owner: "owner", Locations: []string{"us-central1"},
			Subject: func(context.Context) (string, bool) { return subject, true },
			Python:  func(context.Context) (Runner, error) { return python, nil }})
		if err != nil {
			t.Fatal(err)
		}
		return engine
	}
	engine := open()
	// call returns the reply as compact JSON, whose members are in a fixed order.
	call := func(method, path, body string, code int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	contains := func(reply string, parts ...string) {
		t.Helper()
		for _, part := range parts {
			if !strings.Contains(reply, part) {
				t.Fatalf("no %s in %s", part, reply)
			}
		}
	}
	work := func() {
		t.Helper()
		for again := true; again; {
			var err error
			if again, err = engine.runNext(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Task 1 fails once with the exit code of the script and then succeeds.
	python = func(environment map[string]string) int {
		if environment["NAME"] == "value" && environment["BATCH_TASK_INDEX"] == "1" && environment["BATCH_TASK_RETRY_ATTEMPT"] == "0" {
			return 7
		}
		return 0
	}
	contains(call("POST", jobsPath+"?jobId=retried", jobBody, 200), `"state":"QUEUED"`, `"counts":{"PENDING":"2"}`)
	work()
	contains(call("GET", jobsPath+"/retried", "", 200), `"state":"SUCCEEDED"`, `"counts":{"SUCCEEDED":"2"}`, "from QUEUED to SCHEDULED", `"runDuration":"`)
	contains(call("GET", jobsPath+"/retried/taskGroups/group0/tasks/1", "", 200), `"taskExecution":{"exitCode":7},"taskState":"FAILED"`, "retry 1 of 1", `"state":"SUCCEEDED"`)

	// The process stops while a task runs: the next one records it and goes on.
	call("POST", jobsPath+"?jobId=interrupted", jobBody, 200)
	lost, err := engine.take(t.Context())
	if err != nil || engine.begin(t.Context(), lost) != nil {
		t.Fatal(lost, err)
	}
	engine = open()
	work()
	contains(call("GET", jobsPath+"/interrupted/taskGroups/group0/tasks", "", 200), `"exitCode":50003`, `"state":"SUCCEEDED"`)

	// Cancelling a running job stops its guest, and the next task never runs.
	running := make(chan struct{})
	python = func(map[string]string) int { close(running); return -1 }
	call("POST", jobsPath+"?jobId=endless", jobBody, 200)
	done := make(chan error)
	go func() { _, err := engine.runNext(t.Context()); done <- err }()
	<-running
	contains(call("POST", jobsPath+"/endless:cancel", "{}", 200), `"done":false`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	contains(call("GET", jobsPath+"/endless", "", 200), `"state":"CANCELLED"`, `"counts":{"FAILED":"1","UNEXECUTED":"1"}`)
	contains(call("DELETE", jobsPath+"/endless", "", 200), `"done":true`, "google.protobuf.Empty")
	call("GET", jobsPath+"/endless", "", http.StatusNotFound)

	container := strings.Replace(jobBody, `"script":{`, `"container":{"imageUri":"busybox"},"script":{`, 1)
	contains(call("POST", jobsPath, container, 400), "job.taskGroups[0].taskSpec.runnables[0].container is not supported")
	contains(call("POST", jobsPath, strings.Replace(jobBody, "/usr/bin/env python3", "/bin/sh", 1), 400), "no shell")
	contains(call("POST", jobsPath, strings.Replace(jobBody, `"taskCount":"2"`, `"taskCount":"x"`, 1), 400), "job.taskGroups[0].taskCount must be a 64-bit integer.")
	subject = "somebody"
	contains(call("GET", jobsPath+"/retried", "", 403), "PERMISSION_DENIED", "batch.jobs.get")
}
