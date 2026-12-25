package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const dlBase = "/2023-10-12/farms"

// dlIn sends a Deadline Cloud REST request signed for region.
func (h *harness) dlIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, h.binding("deadline").signingName(), region)
	return h.do(req)
}

func (h *harness) dl(method, path string, input any) reply {
	h.t.Helper()
	return h.dlIn("us-east-1", method, path, input)
}

// dlScene is a farm and queue to submit jobs to.
type dlScene struct {
	farm, queue, queuePath, jobs string
}

func (h *harness) dlSceneIn(region string) dlScene {
	h.t.Helper()
	farm := h.dlIn(region, "POST", dlBase, map[string]any{"displayName": "studio"})
	expect(h.t, farm, 200, "")
	s := dlScene{farm: str(farm.body["farmId"])}
	queue := h.dlIn(region, "POST", dlBase+"/"+s.farm+"/queues", map[string]any{"displayName": "renders"})
	expect(h.t, queue, 200, "")
	s.queue = str(queue.body["queueId"])
	s.queuePath = dlBase + "/" + s.farm + "/queues/" + s.queue
	s.jobs = s.queuePath + "/jobs"
	return s
}

func (h *harness) dlScene() dlScene { return h.dlSceneIn("us-east-1") }

// dlRender is a two-step template: Render over frames 1-4 and Encode, which depends on Render.
const dlRender = `{
 "specificationVersion": "jobtemplate-2023-09",
 "name": "Shot {{Param.Shot}}",
 "description": "render and encode",
 "parameterDefinitions": [
  {"name": "Shot", "type": "STRING", "default": "010"},
  {"name": "Frames", "type": "STRING", "default": "1-4"}
 ],
 "steps": [
  {"name": "Render",
   "parameterSpace": {"taskParameterDefinitions": [{"name": "Frame", "type": "INT", "range": "{{Param.Frames}}"}]},
   "hostRequirements": {"amounts": [{"name": "amount.worker.vcpu", "min": 4}], "attributes": [{"name": "attr.worker.os.family", "anyOf": ["linux"]}]},
   "script": {"actions": {"onRun": {"command": "render", "args": ["{{Task.Param.Frame}}"]}}}},
  {"name": "Encode", "dependencies": [{"dependsOn": "Render"}],
   "script": {"actions": {"onRun": {"command": "encode"}}}}
 ]
}`

func (h *harness) dlSubmit(s dlScene, extra map[string]any) string {
	h.t.Helper()
	body := map[string]any{"template": dlRender, "templateType": "JSON", "priority": 50}
	for k, v := range extra {
		body[k] = v
	}
	r := h.dl("POST", s.jobs, body)
	expect(h.t, r, 201, "")
	return str(r.body["jobId"])
}

func (h *harness) dlSteps(s dlScene, job string) map[string]map[string]any {
	h.t.Helper()
	r := h.dl("GET", s.jobs+"/"+job+"/steps", nil)
	expect(h.t, r, 200, "")
	out := map[string]map[string]any{}
	for _, item := range r.body["steps"].([]any) {
		step := item.(map[string]any)
		out[str(step["name"])] = step
	}
	return out
}

func (h *harness) dlTasks(s dlScene, job, step string) []map[string]any {
	h.t.Helper()
	r := h.dl("GET", s.jobs+"/"+job+"/steps/"+step+"/tasks", nil)
	expect(h.t, r, 200, "")
	var out []map[string]any
	for _, item := range r.body["tasks"].([]any) {
		out = append(out, item.(map[string]any))
	}
	return out
}

func dlStatusesOf(tasks []map[string]any) string {
	var out []string
	for _, t := range tasks {
		out = append(out, str(t["runStatus"]))
	}
	return strings.Join(out, ",")
}

func (h *harness) dlJob(s dlScene, job string) map[string]any {
	h.t.Helper()
	r := h.dl("GET", s.jobs+"/"+job, nil)
	expect(h.t, r, 200, "")
	return r.body
}

func TestDeadlineJobLifecycleOverHTTP(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	h.now = time.Date(2026, 12, 1, 9, 30, 15, 250_000_000, time.UTC)
	s := h.dlScene()
	job := h.dlSubmit(s, map[string]any{"parameters": map[string]any{"Shot": map[string]any{"string": "020"}}, "maxRetriesPerTask": 3})
	if !strings.HasPrefix(job, "job-") || len(job) != 36 {
		t.Fatalf("job id %q", job)
	}
	got := h.dlJob(s, job)
	if got["name"] != "Shot 020" || got["lifecycleStatus"] != "CREATE_COMPLETE" || got["taskRunStatus"] != "READY" || got["priority"] != json.Number("50") ||
		got["description"] != "render and encode" || got["createdBy"] != "simulator-admin" || got["maxWorkerCount"] != json.Number("-1") || got["maxRetriesPerTask"] != json.Number("3") {
		t.Fatalf("job %v", got)
	}
	if _, ok := got["lifecycleStatusMessage"]; !ok {
		t.Fatalf("lifecycleStatusMessage is required: %v", got)
	}
	// The model gives CreatedAt the iso8601 timestamp format.
	if got["createdAt"] != "2026-12-01T09:30:15.250Z" {
		t.Fatalf("createdAt %v", got["createdAt"])
	}
	counts := got["taskRunStatusCounts"].(map[string]any)
	if counts["READY"] != json.Number("4") || counts["PENDING"] != json.Number("1") || counts["RUNNING"] != json.Number("0") {
		t.Fatalf("counts %v", counts)
	}
	params := got["parameters"].(map[string]any)
	if params["Shot"].(map[string]any)["string"] != "020" || params["Frames"].(map[string]any)["string"] != "1-4" {
		t.Fatalf("parameters %v", params)
	}
	steps := h.dlSteps(s, job)
	render, encode := steps["Render"], steps["Encode"]
	if render["taskRunStatus"] != "READY" || encode["taskRunStatus"] != "PENDING" {
		t.Fatalf("steps %v", steps)
	}
	deps := encode["dependencyCounts"].(map[string]any)
	if deps["dependenciesUnresolved"] != json.Number("1") || deps["dependenciesResolved"] != json.Number("0") {
		t.Fatalf("encode dependencies %v", deps)
	}
	step := h.dl("GET", s.jobs+"/"+job+"/steps/"+str(render["stepId"]), nil)
	expect(t, step, 200, "")
	space := step.body["parameterSpace"].(map[string]any)["parameters"].([]any)[0].(map[string]any)
	if space["name"] != "Frame" || space["type"] != "INT" {
		t.Fatalf("parameterSpace %v", step.body)
	}
	required := step.body["requiredCapabilities"].(map[string]any)
	if required["amounts"].([]any)[0].(map[string]any)["min"] != json.Number("4") {
		t.Fatalf("requiredCapabilities %v", required)
	}
	tasks := h.dlTasks(s, job, str(render["stepId"]))
	if len(tasks) != 4 || dlStatusesOf(tasks) != "READY,READY,READY,READY" {
		t.Fatalf("tasks %v", tasks)
	}
	if v := tasks[2]["parameters"].(map[string]any)["Frame"].(map[string]any)["int"]; v != "3" {
		t.Fatalf("task parameters %v", tasks[2])
	}
	renderHex := strings.TrimPrefix(str(render["stepId"]), "step-")
	if tasks[0]["taskId"] != "task-"+renderHex+"-0" {
		t.Fatalf("task id %v", tasks[0]["taskId"])
	}
	one := h.dl("GET", s.jobs+"/"+job+"/steps/"+str(render["stepId"])+"/tasks/"+str(tasks[1]["taskId"]), nil)
	expect(t, one, 200, "")
	if one.body["runStatus"] != "READY" || one.body["failureRetryCount"] != json.Number("0") {
		t.Fatalf("task %v", one.body)
	}

	// Mark the render step succeeded: the encode step is released.
	h.now = h.now.Add(time.Minute)
	expect(t, h.dl("PATCH", s.jobs+"/"+job+"/steps/"+str(render["stepId"]), map[string]any{"targetTaskRunStatus": "SUCCEEDED"}), 200, "")
	steps = h.dlSteps(s, job)
	if steps["Render"]["taskRunStatus"] != "SUCCEEDED" || steps["Encode"]["taskRunStatus"] != "READY" || steps["Render"]["targetTaskRunStatus"] != "SUCCEEDED" {
		t.Fatalf("after succeeding Render %v", steps)
	}
	if steps["Render"]["updatedBy"] != "simulator-admin" || steps["Render"]["updatedAt"] != "2026-12-01T09:31:15.250Z" {
		t.Fatalf("step update stamp %v", steps["Render"])
	}
	// Cancel the job: SUCCEEDED tasks stay, the encode task is canceled.
	expect(t, h.dl("PATCH", s.jobs+"/"+job, map[string]any{"targetTaskRunStatus": "CANCELED", "priority": 70}), 200, "")
	got = h.dlJob(s, job)
	if got["taskRunStatus"] != "CANCELED" || got["targetTaskRunStatus"] != "CANCELED" || got["priority"] != json.Number("70") {
		t.Fatalf("after cancel %v", got)
	}
	steps = h.dlSteps(s, job)
	if steps["Render"]["taskRunStatus"] != "SUCCEEDED" || steps["Encode"]["taskRunStatus"] != "CANCELED" {
		t.Fatalf("after cancel steps %v", steps)
	}
	// Archive, then every change is refused.
	expect(t, h.dl("PATCH", s.jobs+"/"+job, map[string]any{"lifecycleStatus": "ARCHIVED"}), 200, "")
	if h.dlJob(s, job)["lifecycleStatus"] != "ARCHIVED" {
		t.Fatal("not archived")
	}
	refused := h.dl("PATCH", s.jobs+"/"+job, map[string]any{"targetTaskRunStatus": "READY"})
	expect(t, refused, 409, "ConflictException")
	if refused.body["reason"] != "STATUS_CONFLICT" || refused.body["resourceId"] != job || refused.body["resourceType"] != "job" {
		t.Fatalf("conflict members %v", refused.body)
	}
	expect(t, h.dl("PATCH", s.jobs+"/"+job+"/steps/"+str(render["stepId"]), map[string]any{"targetTaskRunStatus": "READY"}), 409, "ConflictException")
	expect(t, h.dl("PATCH", s.jobs+"/"+job+"/steps/"+str(render["stepId"])+"/tasks/"+str(tasks[0]["taskId"]), map[string]any{"targetRunStatus": "READY"}), 409, "ConflictException")
	expect(t, h.dl("PATCH", s.jobs+"/"+job, map[string]any{"priority": 1}), 409, "ConflictException")

	list := h.dl("GET", s.jobs, nil)
	expect(t, list, 200, "")
	summaries := list.body["jobs"].([]any)
	if len(summaries) != 1 || summaries[0].(map[string]any)["jobId"] != job || summaries[0].(map[string]any)["lifecycleStatus"] != "ARCHIVED" {
		t.Fatalf("jobs %v", summaries)
	}
	if _, leaked := summaries[0].(map[string]any)["parameters"]; leaked {
		t.Fatalf("JobSummary has no parameters member: %v", summaries[0])
	}
}

func TestDeadlineJobStatusTransitionsFollowTheModifyAJobPage(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	for _, c := range []struct {
		name, prepare, target, want string
	}{
		// Render has 4 tasks; the first is set to prepare before the job update.
		{"cancel keeps succeeded and failed", "SUCCEEDED", "CANCELED", "SUCCEEDED,CANCELED,CANCELED,CANCELED"},
		{"cancel keeps failed", "FAILED", "CANCELED", "FAILED,CANCELED,CANCELED,CANCELED"},
		{"fail keeps succeeded", "SUCCEEDED", "FAILED", "SUCCEEDED,FAILED,FAILED,FAILED"},
		{"fail overrides canceled", "CANCELED", "FAILED", "FAILED,FAILED,FAILED,FAILED"},
		{"succeed marks every task", "FAILED", "SUCCEEDED", "SUCCEEDED,SUCCEEDED,SUCCEEDED,SUCCEEDED"},
		{"suspend keeps finished", "CANCELED", "SUSPENDED", "CANCELED,SUSPENDED,SUSPENDED,SUSPENDED"},
		{"suspend keeps succeeded", "SUCCEEDED", "SUSPENDED", "SUCCEEDED,SUSPENDED,SUSPENDED,SUSPENDED"},
		{"suspend keeps failed", "FAILED", "SUSPENDED", "FAILED,SUSPENDED,SUSPENDED,SUSPENDED"},
		{"requeue resets every task", "SUCCEEDED", "READY", "READY,READY,READY,READY"},
		{"pending requeues like ready", "CANCELED", "PENDING", "READY,READY,READY,READY"},
	} {
		t.Run(c.name, func(t *testing.T) {
			job := h.dlSubmit(s, nil)
			render := str(h.dlSteps(s, job)["Render"]["stepId"])
			first := str(h.dlTasks(s, job, render)[0]["taskId"])
			expect(t, h.dl("PATCH", s.jobs+"/"+job+"/steps/"+render+"/tasks/"+first, map[string]any{"targetRunStatus": c.prepare}), 200, "")
			expect(t, h.dl("PATCH", s.jobs+"/"+job+"/steps/"+render, map[string]any{"targetTaskRunStatus": c.target}), 200, "")
			if got := dlStatusesOf(h.dlTasks(s, job, render)); got != c.want {
				t.Fatalf("step update %s: %s, want %s", c.target, got, c.want)
			}
			// The same rule through UpdateJob.
			job = h.dlSubmit(s, nil)
			render = str(h.dlSteps(s, job)["Render"]["stepId"])
			first = str(h.dlTasks(s, job, render)[0]["taskId"])
			expect(t, h.dl("PATCH", s.jobs+"/"+job+"/steps/"+render+"/tasks/"+first, map[string]any{"targetRunStatus": c.prepare}), 200, "")
			expect(t, h.dl("PATCH", s.jobs+"/"+job, map[string]any{"targetTaskRunStatus": c.target}), 200, "")
			if got := dlStatusesOf(h.dlTasks(s, job, render)); got != c.want {
				t.Fatalf("job update %s: %s, want %s", c.target, got, c.want)
			}
		})
	}
}

func TestDeadlineStepDependenciesReleaseAndCancelConsumers(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	chain := `{"specificationVersion":"jobtemplate-2023-09","name":"chain","steps":[
 {"name":"A","script":{"actions":{"onRun":{"command":"a"}}}},
 {"name":"B","dependencies":[{"dependsOn":"A"}],"script":{"actions":{"onRun":{"command":"b"}}}},
 {"name":"C","dependencies":[{"dependsOn":"B"}],"script":{"actions":{"onRun":{"command":"c"}}}},
 {"name":"D","dependencies":[{"dependsOn":"A"},{"dependsOn":"C"}],"script":{"actions":{"onRun":{"command":"d"}}}}]}`
	submit := func() (string, map[string]string) {
		r := h.dl("POST", s.jobs, map[string]any{"template": chain, "templateType": "JSON", "priority": 1})
		expect(t, r, 201, "")
		job := str(r.body["jobId"])
		ids := map[string]string{}
		for name, step := range h.dlSteps(s, job) {
			ids[name] = str(step["stepId"])
		}
		return job, ids
	}
	statuses := func(job string) string {
		steps := h.dlSteps(s, job)
		return fmt.Sprintf("%s %s %s %s", steps["A"]["taskRunStatus"], steps["B"]["taskRunStatus"], steps["C"]["taskRunStatus"], steps["D"]["taskRunStatus"])
	}
	setStep := func(job, step, target string) {
		expect(t, h.dl("PATCH", s.jobs+"/"+job+"/steps/"+step, map[string]any{"targetTaskRunStatus": target}), 200, "")
	}

	job, ids := submit()
	if got := statuses(job); got != "READY PENDING PENDING PENDING" {
		t.Fatalf("new job %s", got)
	}
	setStep(job, ids["A"], "SUCCEEDED")
	if got := statuses(job); got != "SUCCEEDED READY PENDING PENDING" {
		t.Fatalf("after A %s", got)
	}
	setStep(job, ids["B"], "SUCCEEDED")
	setStep(job, ids["C"], "SUCCEEDED")
	if got := statuses(job); got != "SUCCEEDED SUCCEEDED SUCCEEDED READY" {
		t.Fatalf("after C %s", got)
	}
	dependencies := h.dlSteps(s, job)["D"]["dependencyCounts"].(map[string]any)
	if dependencies["dependenciesResolved"] != json.Number("2") || dependencies["dependenciesUnresolved"] != json.Number("0") {
		t.Fatalf("D dependencies %v", dependencies)
	}
	consumers := h.dlSteps(s, job)["A"]["dependencyCounts"].(map[string]any)
	if consumers["consumersResolved"] != json.Number("2") || consumers["consumersUnresolved"] != json.Number("0") {
		t.Fatalf("A consumers %v", consumers)
	}
	// Requeue the job: dependent steps go back to PENDING.
	expect(t, h.dl("PATCH", s.jobs+"/"+job, map[string]any{"targetTaskRunStatus": "READY"}), 200, "")
	if got := statuses(job); got != "READY PENDING PENDING PENDING" {
		t.Fatalf("after requeue %s", got)
	}

	// A failing dependency cancels its consumers, transitively.
	job, ids = submit()
	setStep(job, ids["A"], "FAILED")
	if got := statuses(job); got != "FAILED CANCELED CANCELED CANCELED" {
		t.Fatalf("after A failed %s", got)
	}
	// Requeuing A alone does not revive the canceled consumers.
	setStep(job, ids["A"], "READY")
	if got := statuses(job); got != "READY CANCELED CANCELED CANCELED" {
		t.Fatalf("after A requeued %s", got)
	}
	// Requeuing a consumer whose dependency has not succeeded keeps it PENDING.
	setStep(job, ids["B"], "READY")
	if got := statuses(job); got != "READY PENDING CANCELED CANCELED" {
		t.Fatalf("after B requeued %s", got)
	}
	// Requeuing a consumer while its dependency stays FAILED restores it to PENDING.
	job, ids = submit()
	setStep(job, ids["A"], "FAILED")
	setStep(job, ids["B"], "READY")
	if got := statuses(job); got != "FAILED PENDING CANCELED CANCELED" {
		t.Fatalf("after B requeued behind a failed A %s", got)
	}
	// A canceled dependency cancels consumers too.
	job, ids = submit()
	setStep(job, ids["A"], "SUCCEEDED")
	setStep(job, ids["B"], "CANCELED")
	if got := statuses(job); got != "SUCCEEDED CANCELED CANCELED CANCELED" {
		t.Fatalf("after B canceled %s", got)
	}
}

func TestDeadlineCircularDependencyStoresACreateFailedJob(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	cycle := `{"specificationVersion":"jobtemplate-2023-09","name":"loop","steps":[
 {"name":"A","dependencies":[{"dependsOn":"B"}],"script":{"actions":{"onRun":{"command":"a"}}}},
 {"name":"B","dependencies":[{"dependsOn":"A"}],"script":{"actions":{"onRun":{"command":"b"}}}}]}`
	r := h.dl("POST", s.jobs, map[string]any{"template": cycle, "templateType": "JSON", "priority": 1})
	expect(t, r, 201, "")
	job := str(r.body["jobId"])
	got := h.dlJob(s, job)
	if got["lifecycleStatus"] != "CREATE_FAILED" || !strings.Contains(str(got["lifecycleStatusMessage"]), "circular") {
		t.Fatalf("job %v", got)
	}
	if _, ok := got["taskRunStatus"]; ok {
		t.Fatalf("a failed job has no task status: %v", got)
	}
	if steps := h.dl("GET", s.jobs+"/"+job+"/steps", nil).body["steps"].([]any); len(steps) != 0 {
		t.Fatalf("steps %v", steps)
	}
	expect(t, h.dl("PATCH", s.jobs+"/"+job, map[string]any{"targetTaskRunStatus": "CANCELED"}), 409, "ConflictException")
	expect(t, h.dl("PATCH", s.jobs+"/"+job, map[string]any{"lifecycleStatus": "ARCHIVED"}), 409, "ConflictException")
	// Other members can still change.
	expect(t, h.dl("PATCH", s.jobs+"/"+job, map[string]any{"priority": 9}), 200, "")
}

func TestDeadlineArchiveNeedsAFinishedOrSuspendedJob(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	job := h.dlSubmit(s, nil)
	refused := h.dl("PATCH", s.jobs+"/"+job, map[string]any{"lifecycleStatus": "ARCHIVED"})
	expect(t, refused, 409, "ConflictException")
	if h.dlJob(s, job)["lifecycleStatus"] != "CREATE_COMPLETE" {
		t.Fatal("refused archive changed the job")
	}
	// A suspended job can be archived; a target and the archive in one request apply in order.
	expect(t, h.dl("PATCH", s.jobs+"/"+job, map[string]any{"targetTaskRunStatus": "SUSPENDED", "lifecycleStatus": "ARCHIVED"}), 200, "")
	if got := h.dlJob(s, job); got["lifecycleStatus"] != "ARCHIVED" || got["taskRunStatus"] != "SUSPENDED" {
		t.Fatalf("job %v", got)
	}
	// A job created SUSPENDED starts with every task suspended and can be archived.
	suspended := h.dlSubmit(s, map[string]any{"targetTaskRunStatus": "SUSPENDED"})
	if got := h.dlJob(s, suspended); got["taskRunStatus"] != "SUSPENDED" || got["taskRunStatusCounts"].(map[string]any)["SUSPENDED"] != json.Number("5") {
		t.Fatalf("suspended job %v", got)
	}
	for _, target := range []string{"FAILED", "SUCCEEDED", "CANCELED"} {
		finished := h.dlSubmit(s, nil)
		expect(t, h.dl("PATCH", s.jobs+"/"+finished, map[string]any{"targetTaskRunStatus": target}), 200, "")
		expect(t, h.dl("PATCH", s.jobs+"/"+finished, map[string]any{"lifecycleStatus": "ARCHIVED"}), 200, "")
	}
	// A job with a pending or ready task cannot be archived.
	mixed := h.dlSubmit(s, nil)
	render := str(h.dlSteps(s, mixed)["Render"]["stepId"])
	expect(t, h.dl("PATCH", s.jobs+"/"+mixed+"/steps/"+render, map[string]any{"targetTaskRunStatus": "SUCCEEDED"}), 200, "")
	expect(t, h.dl("PATCH", s.jobs+"/"+mixed, map[string]any{"lifecycleStatus": "ARCHIVED"}), 409, "ConflictException")
}

func TestDeadlineUpdateTaskSetsExactlyTheRequestedStatus(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	job := h.dlSubmit(s, nil)
	steps := h.dlSteps(s, job)
	render, encode := str(steps["Render"]["stepId"]), str(steps["Encode"]["stepId"])
	tasks := h.dlTasks(s, job, render)
	path := func(task string) string { return s.jobs + "/" + job + "/steps/" + render + "/tasks/" + task }
	for _, target := range []string{"SUSPENDED", "CANCELED", "FAILED", "PENDING", "READY", "SUCCEEDED"} {
		expect(t, h.dl("PATCH", path(str(tasks[1]["taskId"])), map[string]any{"targetRunStatus": target}), 200, "")
		task := h.dl("GET", path(str(tasks[1]["taskId"])), nil).body
		if task["runStatus"] != target || task["targetRunStatus"] != target {
			t.Fatalf("task after %s: %v", target, task)
		}
	}
	if got := dlStatusesOf(h.dlTasks(s, job, render)); got != "READY,SUCCEEDED,READY,READY" {
		t.Fatalf("other tasks changed: %s", got)
	}
	// Succeeding the remaining render tasks releases the encode step.
	for _, i := range []int{0, 2, 3} {
		expect(t, h.dl("PATCH", path(str(tasks[i]["taskId"])), map[string]any{"targetRunStatus": "SUCCEEDED"}), 200, "")
	}
	if got := dlStatusesOf(h.dlTasks(s, job, encode)); got != "READY" {
		t.Fatalf("encode %s", got)
	}
	// Task IDs are bound to their step; a task of another step or position is not found.
	missing := h.dl("GET", s.jobs+"/"+job+"/steps/"+encode+"/tasks/"+str(tasks[0]["taskId"]), nil)
	expect(t, missing, 404, "ResourceNotFoundException")
	if missing.body["resourceType"] != "task" || missing.body["resourceId"] != str(tasks[0]["taskId"]) {
		t.Fatalf("not-found members %v", missing.body)
	}
	expect(t, h.dl("GET", path("task-"+strings.TrimPrefix(render, "step-")+"-4"), nil), 404, "ResourceNotFoundException")
	expect(t, h.dl("PATCH", path("task-"+strings.TrimPrefix(render, "step-")+"-9"), map[string]any{"targetRunStatus": "READY"}), 404, "ResourceNotFoundException")
}

func TestDeadlineCreateJobRefusesWhatItWouldIgnore(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	step := `"steps":[{"name":"S","script":{"actions":{"onRun":{"command":"x"}}}}]`
	valid := `{"specificationVersion":"jobtemplate-2023-09","name":"j",` + step + `}`
	for name, body := range map[string]map[string]any{
		"attachments":         {"template": valid, "templateType": "JSON", "priority": 1, "attachments": map[string]any{"manifests": []any{}, "fileSystem": "COPIED"}},
		"no template":         {"priority": 1},
		"template and source": {"template": valid, "templateType": "JSON", "priority": 1, "sourceJobId": "job-" + strings.Repeat("a", 32)},
		"type missing":        {"template": valid, "priority": 1},
		"zero workers":        {"template": valid, "templateType": "JSON", "priority": 1, "maxWorkerCount": 0},
		"undefined parameter": {"template": valid, "templateType": "JSON", "priority": 1, "parameters": map[string]any{"X": map[string]any{"string": "y"}}},
		"wrong json":          {"template": valid + "]", "templateType": "JSON", "priority": 1},
		"yaml as json":        {"template": "name: x", "templateType": "JSON", "priority": 1},
		"two yaml documents":  {"template": "specificationVersion: jobtemplate-2023-09\n---\nname: y\n", "templateType": "YAML", "priority": 1},
	} {
		r := h.dl("POST", s.jobs, body)
		expect(t, r, 400, "ValidationException")
		if r.body["reason"] != "FIELD_VALIDATION_FAILED" {
			t.Fatalf("%s: reason %v", name, r.body)
		}
	}
	for name, template := range map[string]string{
		"version":            `{"specificationVersion":"jobtemplate-2024-01","name":"j",` + step + `}`,
		"extensions":         `{"specificationVersion":"jobtemplate-2023-09","extensions":["TASK_CHUNKING"],"name":"j",` + step + `}`,
		"unknown member":     `{"specificationVersion":"jobtemplate-2023-09","name":"j","color":"red",` + step + `}`,
		"no steps":           `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[]}`,
		"no command":         `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"S","script":{"actions":{"onRun":{}}}}]}`,
		"duplicate step":     `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"S","script":{"actions":{"onRun":{"command":"x"}}}},{"name":"S","script":{"actions":{"onRun":{"command":"y"}}}}]}`,
		"unknown dependency": `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"S","dependencies":[{"dependsOn":"T"}],"script":{"actions":{"onRun":{"command":"x"}}}}]}`,
		"self dependency":    `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"S","dependencies":[{"dependsOn":"S"}],"script":{"actions":{"onRun":{"command":"x"}}}}]}`,
		"combination":        `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"S","parameterSpace":{"taskParameterDefinitions":[{"name":"F","type":"INT","range":"1-2"}],"combination":"F"},"script":{"actions":{"onRun":{"command":"x"}}}}]}`,
		"chunk":              `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"S","parameterSpace":{"taskParameterDefinitions":[{"name":"F","type":"CHUNK[INT]","range":"1-2"}]},"script":{"actions":{"onRun":{"command":"x"}}}}]}`,
		"string range expr":  `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"S","parameterSpace":{"taskParameterDefinitions":[{"name":"F","type":"STRING","range":"1-2"}]},"script":{"actions":{"onRun":{"command":"x"}}}}]}`,
		"bad range":          `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"S","parameterSpace":{"taskParameterDefinitions":[{"name":"F","type":"INT","range":"1-x"}]},"script":{"actions":{"onRun":{"command":"x"}}}}]}`,
		"repeated value":     `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"S","parameterSpace":{"taskParameterDefinitions":[{"name":"F","type":"INT","range":"1-3,2"}]},"script":{"actions":{"onRun":{"command":"x"}}}}]}`,
		"same integer":       `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"S","parameterSpace":{"taskParameterDefinitions":[{"name":"F","type":"INT","range":[1,"1"]}]},"script":{"actions":{"onRun":{"command":"x"}}}}]}`,
		"zero stride":        `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"S","parameterSpace":{"taskParameterDefinitions":[{"name":"F","type":"INT","range":"1-3:0"}]},"script":{"actions":{"onRun":{"command":"x"}}}}]}`,
		"other expression":   `{"specificationVersion":"jobtemplate-2023-09","name":"{{Session.WorkingDirectory}}",` + step + `}`,
		"undefined param":    `{"specificationVersion":"jobtemplate-2023-09","name":"{{Param.Missing}}",` + step + `}`,
		"long name":          `{"specificationVersion":"jobtemplate-2023-09","name":"` + strings.Repeat("n", 129) + `",` + step + `}`,
		"control character":  `{"specificationVersion":"jobtemplate-2023-09","name":"a\u0000b",` + step + `}`,
		"no default":         `{"specificationVersion":"jobtemplate-2023-09","name":"j","parameterDefinitions":[{"name":"P","type":"INT"}],` + step + `}`,
		"bad parameter":      `{"specificationVersion":"jobtemplate-2023-09","name":"j","parameterDefinitions":[{"name":"1P","type":"INT","default":1}],` + step + `}`,
		"bool parameter":     `{"specificationVersion":"jobtemplate-2023-09","name":"j","parameterDefinitions":[{"name":"P","type":"BOOL","default":true}],` + step + `}`,
		"above INT bound":    `{"specificationVersion":"jobtemplate-2023-09","name":"j","parameterDefinitions":[{"name":"P","type":"INT","default":9007199254740993,"maxValue":9007199254740992}],` + step + `}`,
		"below INT bound":    `{"specificationVersion":"jobtemplate-2023-09","name":"j","parameterDefinitions":[{"name":"P","type":"INT","default":9007199254740992,"minValue":9007199254740993}],` + step + `}`,
		"host requirement":   `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"S","hostRequirements":{"amounts":[{"name":"amount.worker.vcpu","min":-1}]},"script":{"actions":{"onRun":{"command":"x"}}}}]}`,
	} {
		r := h.dl("POST", s.jobs, map[string]any{"template": template, "templateType": "JSON", "priority": 1})
		expect(t, r, 400, "ValidationException")
		_ = name
	}
	if n := h.rows("SELECT count(*) FROM aws_deadline_jobs"); n != 0 {
		t.Fatalf("refused creates stored %d jobs", n)
	}
}

func TestDeadlineJobParametersApplyTheirDefinitions(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	template := `
specificationVersion: jobtemplate-2023-09
name: "Frames {{Param.First}} to {{ Param.Last }}"
parameterDefinitions:
- {name: First, type: INT, default: 1, minValue: 1}
- {name: Last, type: INT, default: 3, maxValue: 100}
- {name: Scale, type: FLOAT, default: 0.5}
- {name: Quality, type: STRING, default: high, allowedValues: [low, high]}
- {name: Out, type: PATH, default: /tmp/out, minLength: 2, maxLength: 20}
steps:
- name: Render
  parameterSpace:
    taskParameterDefinitions:
    - {name: Frame, type: INT, range: "{{Param.First}}-{{Param.Last}}"}
    - {name: Pass, type: STRING, range: [beauty, depth]}
  script: {actions: {onRun: {command: render}}}
`
	submit := func(parameters map[string]any) reply {
		return h.dl("POST", s.jobs, map[string]any{"template": template, "templateType": "YAML", "priority": 5, "parameters": parameters})
	}
	r := submit(map[string]any{"Last": map[string]any{"int": "2"}, "Scale": map[string]any{"float": "2.50"}})
	expect(t, r, 201, "")
	job := str(r.body["jobId"])
	got := h.dlJob(s, job)
	if got["name"] != "Frames 1 to 2" {
		t.Fatalf("name %v", got["name"])
	}
	params := got["parameters"].(map[string]any)
	if params["Scale"].(map[string]any)["float"] != "2.5" || params["Quality"].(map[string]any)["string"] != "high" || params["Out"].(map[string]any)["path"] != "/tmp/out" {
		t.Fatalf("parameters %v", params)
	}
	render := str(h.dlSteps(s, job)["Render"]["stepId"])
	tasks := h.dlTasks(s, job, render)
	var combos []string
	for _, task := range tasks {
		p := task["parameters"].(map[string]any)
		combos = append(combos, str(p["Frame"].(map[string]any)["int"])+"/"+str(p["Pass"].(map[string]any)["string"]))
	}
	if strings.Join(combos, " ") != "1/beauty 1/depth 2/beauty 2/depth" {
		t.Fatalf("tasks %v", combos)
	}
	for name, parameters := range map[string]map[string]any{
		"below minValue":      {"First": map[string]any{"int": "0"}},
		"above maxValue":      {"Last": map[string]any{"int": "101"}},
		"not allowed":         {"Quality": map[string]any{"string": "medium"}},
		"too short":           {"Out": map[string]any{"path": "/"}},
		"too long":            {"Out": map[string]any{"path": strings.Repeat("p", 21)}},
		"wrong member":        {"Last": map[string]any{"string": "2"}},
		"not an integer":      {"Last": map[string]any{"int": "2.5"}},
		"two members":         {"Last": map[string]any{"int": "2", "string": "2"}},
		"infinite float":      {"Scale": map[string]any{"float": "inf"}},
		"int overflow":        {"Last": map[string]any{"int": "99999999999999999999"}},
		"float overflow":      {"Scale": map[string]any{"float": "1e999"}},
		"descending reversed": {"First": map[string]any{"int": "5"}, "Last": map[string]any{"int": "5"}},
	} {
		r := submit(parameters)
		if name == "descending reversed" {
			expect(t, r, 201, "")
			continue
		}
		expect(t, r, 400, "ValidationException")
	}
}

func TestDeadlineParameterLengthsCountCharacters(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	template := `{"specificationVersion":"jobtemplate-2023-09","name":"j","parameterDefinitions":[{"name":"Input","type":"PATH"}],
 "steps":[{"name":"S","parameterSpace":{"taskParameterDefinitions":[{"name":"File","type":"STRING","range":["{{Param.Input}}"]}]},"script":{"actions":{"onRun":{"command":"x"}}}}]}`
	submit := func(path string) reply {
		return h.dl("POST", s.jobs, map[string]any{"template": template, "templateType": "JSON", "priority": 1,
			"parameters": map[string]any{"Input": map[string]any{"path": path}}})
	}
	path := strings.Repeat("あ", 1024)
	r := submit(path)
	expect(t, r, 201, "")
	job := str(r.body["jobId"])
	step := str(h.dlSteps(s, job)["S"]["stepId"])
	task := h.dlTasks(s, job, step)[0]
	if got := task["parameters"].(map[string]any)["File"].(map[string]any)["string"]; got != path {
		t.Fatal("the resolved task parameter did not preserve all 1024 characters")
	}
	expect(t, submit(path+"あ"), 400, "ValidationException")
}

func TestDeadlineRangeExpressions(t *testing.T) {
	for expression, want := range map[string]string{
		"1-5":        "1,2,3,4,5",
		"1-10:3":     "1,4,7,10",
		"5-1":        "5,4,3,2,1",
		"10-1:-4":    "10,6,2",
		"-3--1":      "-3,-2,-1",
		"1, 4 - 6,9": "1,4,5,6,9",
		"7":          "7",
	} {
		got, err := dlRangeExpression(expression)
		if err != nil || strings.Join(got, ",") != want {
			t.Fatalf("%q: %v %v, want %s", expression, got, err, want)
		}
	}
	for _, bad := range []string{"", "1-", "a", "1-5:2:3", "1-5:-1", "3:2", "1,,2", "1-2,2", "99999999999"} {
		if _, err := dlRangeExpression(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	if _, err := dlRangeExpression("1-10001"); err == nil {
		t.Fatal("a range of more than 10000 values was accepted")
	}
}

func TestDeadlineTemplateQuotasAreTheDocumentedOnes(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	script := `"script":{"actions":{"onRun":{"command":"x"}}}`
	steps := func(n int) string {
		var list []string
		for i := range n {
			list = append(list, fmt.Sprintf(`{"name":"S%d",%s}`, i, script))
		}
		return `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[` + strings.Join(list, ",") + `]}`
	}
	quota := func(template string, resourceType string) {
		t.Helper()
		r := h.dl("POST", s.jobs, map[string]any{"template": template, "templateType": "JSON", "priority": 1})
		expect(t, r, 402, "ServiceQuotaExceededException")
		if r.body["reason"] != "SERVICE_QUOTA_EXCEEDED_EXCEPTION" || r.body["resourceType"] != resourceType || r.body["serviceCode"] != "deadline" {
			t.Fatalf("quota members %v", r.body)
		}
	}
	expect(t, h.dl("POST", s.jobs, map[string]any{"template": steps(200), "templateType": "JSON", "priority": 1}), 201, "")
	quota(steps(201), "step")
	task := func(spec string) string {
		return `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"S","parameterSpace":{"taskParameterDefinitions":[` + spec + `]},` + script + `}]}`
	}
	expect(t, h.dl("POST", s.jobs, map[string]any{"template": task(`{"name":"F","type":"INT","range":"1-10000"}`), "templateType": "JSON", "priority": 1}), 201, "")
	quota(task(`{"name":"F","type":"INT","range":"1-10001"}`), "task")
	quota(task(`{"name":"F","type":"INT","range":"1-100"},{"name":"G","type":"INT","range":"1-101"}`), "task")
	two := `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"A","parameterSpace":{"taskParameterDefinitions":[{"name":"F","type":"INT","range":"1-5000"}]},` + script +
		`},{"name":"B","parameterSpace":{"taskParameterDefinitions":[{"name":"F","type":"INT","range":"1-5001"}]},` + script + `}]}`
	quota(two, "task")
	var deps []string
	for i := range 129 {
		deps = append(deps, fmt.Sprintf(`{"dependsOn":"S%d"}`, i))
	}
	many := strings.Replace(steps(130), `{"name":"S129",`, `{"name":"S129","dependencies":[`+strings.Join(deps, ",")+`],`, 1)
	quota(many, "step")
	var consumers []string
	for i := range 33 {
		consumers = append(consumers, fmt.Sprintf(`{"name":"C%d","dependencies":[{"dependsOn":"A"}],%s}`, i, script))
	}
	quota(`{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"A",`+script+`},`+strings.Join(consumers, ",")+`]}`, "step")
	consumers = consumers[:32]
	expect(t, h.dl("POST", s.jobs, map[string]any{"template": `{"specificationVersion":"jobtemplate-2023-09","name":"j","steps":[{"name":"A",` + script + `},` + strings.Join(consumers, ",") + `]}`,
		"templateType": "JSON", "priority": 1}), 201, "")
}

func TestDeadlineJobsPerFarmAndStoredTaskLimits(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	job := h.dlSubmit(s, nil)
	farmARN := "arn:aws:deadline:us-east-1:000000000000:farm/" + s.farm
	// Fill the farm to the documented quota with copies of the stored job row.
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 99999)
INSERT INTO aws_deadline_jobs(region,farm_arn,queue_arn,job_id,arn,name,priority,lifecycle,template,template_type,created_ms,created_by)
SELECT region,farm_arn,queue_arn,'job-x'||i,arn||'-'||i,name,priority,'CREATE_FAILED',template,template_type,created_ms,created_by FROM aws_deadline_jobs, n WHERE job_id='%s'`, job))
	r := h.dl("POST", s.jobs, map[string]any{"template": dlRender, "templateType": "JSON", "priority": 1})
	expect(t, r, 402, "ServiceQuotaExceededException")
	if r.body["resourceType"] != "job" {
		t.Fatalf("quota %v", r.body)
	}
	inject(t, h.db, "DELETE FROM aws_deadline_jobs WHERE farm_arn='"+farmARN+"' AND job_id LIKE 'job-x%'")
	// The simulator's stored task limit counts live tasks of the Region.
	render := str(h.dlSteps(s, job)["Render"]["stepId"])
	// 5 tasks are stored; 199990 more leave room for exactly one more job of 5 tasks.
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 10 UNION ALL SELECT i+1 FROM n WHERE i < 199999)
INSERT INTO aws_deadline_tasks(job_arn,step_id,position,status,created_ms) SELECT job_arn,step_id,i,'READY',created_ms FROM aws_deadline_tasks, n WHERE step_id='%s' AND position=0`, render))
	if n := h.rows("SELECT count(*) FROM aws_deadline_tasks"); n != 199995 {
		t.Fatalf("stored tasks %d", n)
	}
	expect(t, h.dl("POST", s.jobs, map[string]any{"template": dlRender, "templateType": "JSON", "priority": 1}), 201, "")
	// 200000 tasks are stored; with four removed, a job of 5 tasks would make 200001.
	inject(t, h.db, fmt.Sprintf("DELETE FROM aws_deadline_tasks WHERE step_id='%s' AND position BETWEEN 10 AND 13", render))
	full := h.dl("POST", s.jobs, map[string]any{"template": dlRender, "templateType": "JSON", "priority": 1})
	expect(t, full, 402, "ServiceQuotaExceededException")
	if full.body["resourceType"] != "task" || !strings.Contains(str(full.body["message"]), "200000") {
		t.Fatalf("task limit %v", full.body)
	}
	// The same template still fits into another Region.
	other := h.dlSceneIn("ap-northeast-1")
	expect(t, h.dlIn("ap-northeast-1", "POST", other.jobs, map[string]any{"template": dlRender, "templateType": "JSON", "priority": 1}), 201, "")
}

func TestDeadlineFarmQueueAndFleetQuotasAreTheDocumentedOnes(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	expect(t, h.dl("POST", dlBase, map[string]any{"displayName": "second"}), 200, "")
	farm := h.dl("POST", dlBase, map[string]any{"displayName": "third"})
	expect(t, farm, 402, "ServiceQuotaExceededException")
	if farm.body["resourceType"] != "farm" || farm.body["reason"] != "SERVICE_QUOTA_EXCEEDED_EXCEPTION" || farm.body["serviceCode"] != "deadline" {
		t.Fatalf("farm quota %v", farm.body)
	}
	for i := 1; i < 20; i++ {
		expect(t, h.dl("POST", dlBase+"/"+s.farm+"/queues", map[string]any{"displayName": fmt.Sprintf("q%d", i)}), 200, "")
	}
	expect(t, h.dl("POST", dlBase+"/"+s.farm+"/queues", map[string]any{"displayName": "q20"}), 402, "ServiceQuotaExceededException")
	fleet := map[string]any{"displayName": "f", "roleArn": "arn:aws:iam::000000000000:role/Fleet", "maxWorkerCount": 1,
		"configuration": map[string]any{"customerManaged": map[string]any{"mode": "NO_SCALING", "workerCapabilities": map[string]any{
			"vCpuCount": map[string]any{"min": 1}, "memoryMiB": map[string]any{"min": 1024}, "osFamily": "LINUX", "cpuArchitectureType": "x86_64"}}}}
	for range 5 {
		expect(t, h.dl("POST", dlBase+"/"+s.farm+"/fleets", fleet), 200, "")
	}
	expect(t, h.dl("POST", dlBase+"/"+s.farm+"/fleets", fleet), 402, "ServiceQuotaExceededException")
}

func TestDeadlineCreateJobClientTokenAndSourceJob(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	body := map[string]any{"template": dlRender, "templateType": "JSON", "priority": 5}
	first := h.dlTokenCreate(s, "retry-1", body)
	expect(t, first, 201, "")
	again := h.dlTokenCreate(s, "retry-1", body)
	expect(t, again, 201, "")
	if again.body["jobId"] != first.body["jobId"] {
		t.Fatalf("replay %v vs %v", again.body, first.body)
	}
	changed := map[string]any{"template": dlRender, "templateType": "JSON", "priority": 6}
	expect(t, h.dlTokenCreate(s, "retry-1", changed), 400, "ValidationException")
	if n := h.rows("SELECT count(*) FROM aws_deadline_jobs"); n != 1 {
		t.Fatalf("jobs %d", n)
	}
	// sourceJobId copies the template of a job of the same queue.
	source := str(first.body["jobId"])
	copied := h.dl("POST", s.jobs, map[string]any{"sourceJobId": source, "priority": 9, "parameters": map[string]any{"Shot": map[string]any{"string": "030"}}})
	expect(t, copied, 201, "")
	got := h.dlJob(s, str(copied.body["jobId"]))
	if got["name"] != "Shot 030" || got["sourceJobId"] != source || got["taskRunStatusCounts"].(map[string]any)["READY"] != json.Number("4") {
		t.Fatalf("copied job %v", got)
	}
	missing := h.dl("POST", s.jobs, map[string]any{"sourceJobId": "job-" + strings.Repeat("0", 32), "priority": 9})
	expect(t, missing, 404, "ResourceNotFoundException")
	if missing.body["resourceType"] != "job" {
		t.Fatalf("missing source %v", missing.body)
	}
	// The source template is checked against the new parameters.
	expect(t, h.dl("POST", s.jobs, map[string]any{"sourceJobId": source, "priority": 9, "parameters": map[string]any{"Shot": map[string]any{"int": "1"}}}), 400, "ValidationException")
	// A storage profile must exist in the farm.
	expect(t, h.dl("POST", s.jobs, map[string]any{"template": dlRender, "templateType": "JSON", "priority": 1, "storageProfileId": "sp-" + strings.Repeat("1", 32)}), 404, "ResourceNotFoundException")
	sp := h.dl("POST", dlBase+"/"+s.farm+"/storage-profiles", map[string]any{"displayName": "sp", "osFamily": "LINUX"})
	expect(t, sp, 200, "")
	withProfile := h.dl("POST", s.jobs, map[string]any{"template": dlRender, "templateType": "JSON", "priority": 1, "storageProfileId": sp.body["storageProfileId"]})
	expect(t, withProfile, 201, "")
	if h.dlJob(s, str(withProfile.body["jobId"]))["storageProfileId"] != sp.body["storageProfileId"] {
		t.Fatal("storageProfileId not stored")
	}
}

func (h *harness) dlTokenCreate(s dlScene, token string, body map[string]any) reply {
	h.t.Helper()
	data, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", s.jobs, bytes.NewReader(data))
	req.Header.Set("X-Amz-Client-Token", token)
	sign(req, h.binding("deadline").signingName(), "us-east-1")
	return h.do(req)
}

func TestDeadlineJobListsPageWithBoundTokens(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	var jobs []string
	for range 5 {
		jobs = append(jobs, h.dlSubmit(s, nil))
	}
	var seen []string
	token := ""
	for page := 0; ; page++ {
		path := s.jobs + "?maxResults=2"
		if token != "" {
			path += "&nextToken=" + url.QueryEscape(token)
		}
		r := h.dl("GET", path, nil)
		expect(t, r, 200, "")
		for _, item := range r.body["jobs"].([]any) {
			seen = append(seen, str(item.(map[string]any)["jobId"]))
		}
		token = str(r.body["nextToken"])
		if token == "" {
			break
		}
		if page > 4 {
			t.Fatal("paging does not end")
		}
		// A token is bound to its queue and operation.
		other := h.dl("POST", dlBase+"/"+s.farm+"/queues", map[string]any{"displayName": "other"})
		expect(t, h.dl("GET", dlBase+"/"+s.farm+"/queues/"+str(other.body["queueId"])+"/jobs?nextToken="+url.QueryEscape(token), nil), 400, "ValidationException")
		expect(t, h.dl("GET", s.jobs+"/"+jobs[0]+"/steps?nextToken="+url.QueryEscape(token), nil), 400, "ValidationException")
		expect(t, h.dl("DELETE", dlBase+"/"+s.farm+"/queues/"+str(other.body["queueId"]), nil), 200, "")
	}
	if !slices.Equal(seen, jobs) {
		t.Fatalf("pages %v, want %v", seen, jobs)
	}
	expect(t, h.dl("GET", s.jobs+"?nextToken=garbage", nil), 400, "ValidationException")
	expect(t, h.dl("GET", s.jobs+"?principalId=12345678-1234-1234-1234-123456789012", nil), 400, "ValidationException")
	// Steps and tasks page the same way.
	steps := h.dl("GET", s.jobs+"/"+jobs[0]+"/steps?maxResults=1", nil)
	expect(t, steps, 200, "")
	if len(steps.body["steps"].([]any)) != 1 || steps.body["steps"].([]any)[0].(map[string]any)["name"] != "Render" {
		t.Fatalf("first step page %v", steps.body)
	}
	next := h.dl("GET", s.jobs+"/"+jobs[0]+"/steps?maxResults=1&nextToken="+url.QueryEscape(str(steps.body["nextToken"])), nil)
	if len(next.body["steps"].([]any)) != 1 || next.body["steps"].([]any)[0].(map[string]any)["name"] != "Encode" || next.body["nextToken"] != nil {
		t.Fatalf("second step page %v", next.body)
	}
	render := str(steps.body["steps"].([]any)[0].(map[string]any)["stepId"])
	var positions []string
	token = ""
	for {
		path := s.jobs + "/" + jobs[0] + "/steps/" + render + "/tasks?maxResults=3"
		if token != "" {
			path += "&nextToken=" + url.QueryEscape(token)
		}
		r := h.dl("GET", path, nil)
		for _, item := range r.body["tasks"].([]any) {
			positions = append(positions, str(item.(map[string]any)["parameters"].(map[string]any)["Frame"].(map[string]any)["int"]))
		}
		if token = str(r.body["nextToken"]); token == "" {
			break
		}
	}
	if strings.Join(positions, ",") != "1,2,3,4" {
		t.Fatalf("task pages %v", positions)
	}
	expect(t, h.dl("GET", s.jobs+"/"+jobs[0]+"/steps/"+render+"/tasks?maxResults=0", nil), 400, "ValidationException")
}

func TestDeadlineJobsAreIsolatedByRegionAndRemovedWithTheirQueue(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	job := h.dlSubmit(s, nil)
	// The same path signed for another Region finds no queue or job.
	missing := h.dlIn("ap-northeast-1", "GET", s.jobs+"/"+job, nil)
	expect(t, missing, 404, "ResourceNotFoundException")
	expect(t, h.dlIn("ap-northeast-1", "GET", s.jobs, nil), 404, "ResourceNotFoundException")
	expect(t, h.dlIn("ap-northeast-1", "POST", s.jobs, map[string]any{"template": dlRender, "templateType": "JSON", "priority": 1}), 404, "ResourceNotFoundException")
	expect(t, h.dlIn("ap-northeast-1", "PATCH", s.jobs+"/"+job, map[string]any{"priority": 1}), 404, "ResourceNotFoundException")
	// A job is found only under its own queue.
	other := h.dl("POST", dlBase+"/"+s.farm+"/queues", map[string]any{"displayName": "other"})
	expect(t, h.dl("GET", dlBase+"/"+s.farm+"/queues/"+str(other.body["queueId"])+"/jobs/"+job, nil), 404, "ResourceNotFoundException")
	// Deleting the queue deletes its jobs, steps and tasks.
	expect(t, h.dl("DELETE", s.queuePath, nil), 200, "")
	for _, table := range []string{"aws_deadline_jobs", "aws_deadline_steps", "aws_deadline_tasks"} {
		if n := h.rows("SELECT count(*) FROM " + table); n != 0 {
			t.Fatalf("%s kept %d rows", table, n)
		}
	}
	queueMissing := h.dl("GET", s.jobs, nil)
	expect(t, queueMissing, 404, "ResourceNotFoundException")
	if queueMissing.body["resourceType"] != "queue" || queueMissing.body["resourceId"] != s.queue {
		t.Fatalf("queue members %v", queueMissing.body)
	}
}

func TestDeadlineJobsExpire120DaysAfterSubmission(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	h.now = time.Date(2026, 12, 1, 0, 0, 0, 500_000_000, time.UTC)
	s := h.dlScene()
	old := h.dlSubmit(s, nil)
	h.now = h.now.Add(119 * 24 * time.Hour)
	young := h.dlSubmit(s, nil)
	h.now = h.now.Add(24*time.Hour - time.Millisecond)
	expect(t, h.dl("GET", s.jobs+"/"+old, nil), 200, "")
	h.now = h.now.Add(time.Millisecond)
	expect(t, h.dl("GET", s.jobs+"/"+old, nil), 404, "ResourceNotFoundException")
	expect(t, h.dl("PATCH", s.jobs+"/"+old, map[string]any{"priority": 1}), 404, "ResourceNotFoundException")
	list := h.dl("GET", s.jobs, nil).body["jobs"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["jobId"] != young {
		t.Fatalf("jobs %v", list)
	}
	// The next CreateJob removes the expired rows.
	h.dlSubmit(s, nil)
	if n := h.rows("SELECT count(*) FROM aws_deadline_jobs WHERE job_id=?", old); n != 0 {
		t.Fatal("expired job kept")
	}
	// A second period later the young job is gone too.
	h.now = h.now.Add(120 * 24 * time.Hour)
	expect(t, h.dl("GET", s.jobs+"/"+young, nil), 404, "ResourceNotFoundException")
}

func TestDeadlineJobsSurviveARestart(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	job := h.dlSubmit(s, nil)
	render := str(h.dlSteps(s, job)["Render"]["stepId"])
	expect(t, h.dl("PATCH", s.jobs+"/"+job+"/steps/"+render, map[string]any{"targetTaskRunStatus": "SUCCEEDED"}), 200, "")
	restarted := dlHarnessOnServices(t, h.db, deadlineCloud)
	restarted.now = h.now
	got := restarted.dlJob(s, job)
	if got["taskRunStatusCounts"].(map[string]any)["SUCCEEDED"] != json.Number("4") || got["taskRunStatusCounts"].(map[string]any)["READY"] != json.Number("1") {
		t.Fatalf("after restart %v", got)
	}
}

// newHarnessOnServices opens a second engine on the same database, as a
// restarted process does.
func dlHarnessOnServices(t *testing.T, db *sql.DB, services ...*Service) *harness {
	t.Helper()
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)}
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, services)
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	return h
}

// dlDecisions answers each authorization from a table, recording every call.
type dlDecisions struct {
	mu        sync.Mutex
	decisions map[string]string
	calls     []string
}

func (d *dlDecisions) authorize(_ context.Context, _, action, resource string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, action+" "+resource)
	if decision, ok := d.decisions[action]; ok {
		return decision, nil
	}
	return "allowed", nil
}

func (h *harness) dlDecide(decisions map[string]string) *dlDecisions {
	d := &dlDecisions{decisions: decisions}
	h.engine.cfg.Authorize = d.authorize
	return d
}

func TestDeadlineJobOperationsAuthorizeTheJobBeforeAnyLookup(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	h.faults = nil // The test counts what its doubles are asked.
	s := h.dlScene()
	job := h.dlSubmit(s, nil)
	steps := h.dlSteps(s, job)
	render := str(steps["Render"]["stepId"])
	task := str(h.dlTasks(s, job, render)[0]["taskId"])
	jobARN := "arn:aws:deadline:us-east-1:000000000000:farm/" + s.farm + "/queue/" + s.queue + "/job/" + job
	missingJob := "job-" + strings.Repeat("e", 32)
	missingARN := strings.TrimSuffix(jobARN, job) + missingJob
	cases := []struct {
		action, method, path, other string
		body                        any
		resource                    string
	}{
		{"GetJob", "GET", s.jobs + "/" + job, s.jobs + "/" + missingJob, nil, jobARN},
		{"UpdateJob", "PATCH", s.jobs + "/" + job, s.jobs + "/" + missingJob, map[string]any{"priority": 3}, jobARN},
		{"ListSteps", "GET", s.jobs + "/" + job + "/steps", s.jobs + "/" + missingJob + "/steps", nil, jobARN},
		{"GetStep", "GET", s.jobs + "/" + job + "/steps/" + render, s.jobs + "/" + missingJob + "/steps/" + render, nil, jobARN},
		{"UpdateStep", "PATCH", s.jobs + "/" + job + "/steps/" + render, s.jobs + "/" + missingJob + "/steps/" + render, map[string]any{"targetTaskRunStatus": "CANCELED"}, jobARN},
		{"ListTasks", "GET", s.jobs + "/" + job + "/steps/" + render + "/tasks", s.jobs + "/" + missingJob + "/steps/" + render + "/tasks", nil, jobARN},
		{"GetTask", "GET", s.jobs + "/" + job + "/steps/" + render + "/tasks/" + task, s.jobs + "/" + missingJob + "/steps/" + render + "/tasks/" + task, nil, jobARN},
		{"UpdateTask", "PATCH", s.jobs + "/" + job + "/steps/" + render + "/tasks/" + task, s.jobs + "/" + missingJob + "/steps/" + render + "/tasks/" + task, map[string]any{"targetRunStatus": "FAILED"}, jobARN},
	}
	before := h.rows("SELECT count(*) FROM aws_deadline_tasks WHERE status='READY'")
	for _, c := range cases {
		for _, decision := range []string{"explicit-deny", "implicit-deny"} {
			d := h.dlDecide(map[string]string{"deadline:" + c.action: decision})
			denied := h.dl(c.method, c.path, c.body)
			expect(t, denied, 403, "AccessDeniedException")
			if !slices.Equal(d.calls, []string{"deadline:" + c.action + " " + c.resource}) {
				t.Fatalf("%s calls %v", c.action, d.calls)
			}
			// A denied caller gets the same answer whether or not the job exists.
			d.calls = nil
			absent := h.dl(c.method, c.other, c.body)
			if absent.status != denied.status || absent.code() != denied.code() || !strings.HasSuffix(d.calls[0], missingARN) {
				t.Fatalf("%s missing job: %d %s %v", c.action, absent.status, absent.code(), d.calls)
			}
		}
		d := h.dlDecide(nil)
		r := h.dl(c.method, c.path, c.body)
		if r.status >= 300 {
			t.Fatalf("%s allowed: %d %s", c.action, r.status, r.raw)
		}
		if !slices.Equal(d.calls, []string{"deadline:" + c.action + " " + c.resource}) {
			t.Fatalf("%s allowed calls %v", c.action, d.calls)
		}
		if c.method == "PATCH" {
			// Restore the job for the next case.
			h.dlDecide(nil)
			expect(t, h.dl("PATCH", s.jobs+"/"+job, map[string]any{"targetTaskRunStatus": "READY"}), 200, "")
		}
	}
	if after := h.rows("SELECT count(*) FROM aws_deadline_tasks WHERE status='READY'"); after != before {
		t.Fatalf("denied updates changed tasks: %d -> %d", before, after)
	}
	// ListJobs is authorized on the queue's jobs, CreateJob on the new job.
	d := h.dlDecide(map[string]string{"deadline:ListJobs": "explicit-deny"})
	expect(t, h.dl("GET", s.jobs, nil), 403, "AccessDeniedException")
	if !slices.Equal(d.calls, []string{"deadline:ListJobs " + strings.TrimSuffix(jobARN, job) + "*"}) {
		t.Fatalf("ListJobs calls %v", d.calls)
	}
	d = h.dlDecide(map[string]string{"deadline:CreateJob": "implicit-deny"})
	expect(t, h.dl("POST", s.jobs, map[string]any{"template": dlRender, "templateType": "JSON", "priority": 1}), 403, "AccessDeniedException")
	if len(d.calls) != 1 || !strings.HasPrefix(d.calls[0], "deadline:CreateJob "+strings.TrimSuffix(jobARN, job)+"job-") {
		t.Fatalf("CreateJob calls %v", d.calls)
	}
	// A denied create for a queue that does not exist answers alike.
	d.calls = nil
	expect(t, h.dl("POST", dlBase+"/"+s.farm+"/queues/queue-"+strings.Repeat("0", 32)+"/jobs", map[string]any{"template": dlRender, "templateType": "JSON", "priority": 1}), 403, "AccessDeniedException")
	d = h.dlDecide(nil)
	expect(t, h.dl("POST", s.jobs, map[string]any{"template": dlRender, "templateType": "JSON", "priority": 1}), 201, "")
	if len(d.calls) != 1 {
		t.Fatalf("CreateJob without sourceJobId checks only CreateJob: %v", d.calls)
	}
	// sourceJobId also needs deadline:GetJobTemplate on the source job.
	for _, decision := range []string{"explicit-deny", "implicit-deny"} {
		d = h.dlDecide(map[string]string{"deadline:GetJobTemplate": decision})
		expect(t, h.dl("POST", s.jobs, map[string]any{"sourceJobId": job, "priority": 1}), 403, "AccessDeniedException")
		if len(d.calls) != 2 || d.calls[1] != "deadline:GetJobTemplate "+jobARN {
			t.Fatalf("GetJobTemplate calls %v", d.calls)
		}
	}
	jobs := h.rows("SELECT count(*) FROM aws_deadline_jobs")
	d = h.dlDecide(nil)
	expect(t, h.dl("POST", s.jobs, map[string]any{"sourceJobId": job, "priority": 1}), 201, "")
	if len(d.calls) != 2 || h.rows("SELECT count(*) FROM aws_deadline_jobs") != jobs+1 {
		t.Fatalf("allowed copy %v", d.calls)
	}
}

func TestDeadlineQueueAndFleetRolesNeedPassRoleAndTagsNeedTagResource(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	role := "arn:aws:iam::000000000000:role/QueueRole"
	fleet := func(extra map[string]any) map[string]any {
		body := map[string]any{"displayName": "f", "roleArn": role, "maxWorkerCount": 1,
			"configuration": map[string]any{"customerManaged": map[string]any{"mode": "NO_SCALING", "workerCapabilities": map[string]any{
				"vCpuCount": map[string]any{"min": 1}, "memoryMiB": map[string]any{"min": 1024}, "osFamily": "LINUX", "cpuArchitectureType": "x86_64"}}}}
		for k, v := range extra {
			body[k] = v
		}
		return body
	}
	queues := dlBase + "/" + s.farm + "/queues"
	fleets := dlBase + "/" + s.farm + "/fleets"
	count := func(kind string) int {
		return h.rows("SELECT count(*) FROM aws_catalog_resources WHERE service='deadline' AND kind=?", kind)
	}
	for _, decision := range []string{"explicit-deny", "implicit-deny"} {
		d := h.dlDecide(map[string]string{"iam:PassRole": decision})
		expect(t, h.dl("POST", queues, map[string]any{"displayName": "q", "roleArn": role}), 403, "AccessDeniedException")
		expect(t, h.dl("POST", fleets, fleet(nil)), 403, "AccessDeniedException")
		if !slices.Contains(d.calls, "iam:PassRole "+role) || count("queue") != 1 || count("fleet") != 0 {
			t.Fatalf("PassRole %s: %v", decision, d.calls)
		}
		d = h.dlDecide(map[string]string{"deadline:TagResource": decision})
		expect(t, h.dl("POST", dlBase, map[string]any{"displayName": "tagged", "tags": map[string]any{"k": "v"}}), 403, "AccessDeniedException")
		expect(t, h.dl("POST", queues, map[string]any{"displayName": "tagged", "tags": map[string]any{"k": "v"}}), 403, "AccessDeniedException")
		expect(t, h.dl("POST", fleets, fleet(map[string]any{"tags": map[string]any{"k": "v"}})), 403, "AccessDeniedException")
		if count("farm") != 1 || count("queue") != 1 || count("fleet") != 0 {
			t.Fatalf("tagged creates stored rows")
		}
	}
	// Without tags, TagResource is not checked; without a role, PassRole is not.
	d := h.dlDecide(map[string]string{"deadline:TagResource": "explicit-deny"})
	expect(t, h.dl("POST", queues, map[string]any{"displayName": "plain"}), 200, "")
	for _, call := range d.calls {
		if strings.HasPrefix(call, "deadline:TagResource") || strings.HasPrefix(call, "iam:PassRole") {
			t.Fatalf("unexpected check %s", call)
		}
	}
	d = h.dlDecide(nil)
	created := h.dl("POST", fleets, fleet(map[string]any{"tags": map[string]any{"k": "v"}}))
	expect(t, created, 200, "")
	var kinds []string
	for _, call := range d.calls {
		kinds = append(kinds, strings.Fields(call)[0])
	}
	if !slices.Contains(kinds, "deadline:CreateFleet") || !slices.Contains(kinds, "iam:PassRole") || !slices.Contains(kinds, "deadline:TagResource") {
		t.Fatalf("allowed fleet create %v", d.calls)
	}
	queue := h.dl("POST", queues, map[string]any{"displayName": "roled", "roleArn": role})
	expect(t, queue, 200, "")
	// Updates check PassRole on the role they send, and only then.
	queuePath := queues + "/" + str(queue.body["queueId"])
	fleetPath := fleets + "/" + str(created.body["fleetId"])
	other := "arn:aws:iam::000000000000:role/Other"
	for _, decision := range []string{"explicit-deny", "implicit-deny"} {
		d = h.dlDecide(map[string]string{"iam:PassRole": decision})
		expect(t, h.dl("PATCH", queuePath, map[string]any{"roleArn": other}), 403, "AccessDeniedException")
		expect(t, h.dl("PATCH", fleetPath, map[string]any{"roleArn": other}), 403, "AccessDeniedException")
		if !slices.Contains(d.calls, "iam:PassRole "+other) {
			t.Fatalf("update PassRole %v", d.calls)
		}
		expect(t, h.dl("PATCH", queuePath, map[string]any{"description": "no role"}), 200, "")
	}
	h.dlDecide(nil)
	if h.dl("GET", queuePath, nil).body["roleArn"] != role {
		t.Fatal("a denied update changed the role")
	}
	expect(t, h.dl("PATCH", queuePath, map[string]any{"roleArn": other}), 200, "")
	if h.dl("GET", queuePath, nil).body["roleArn"] != other {
		t.Fatal("allowed update not stored")
	}
}

func TestDeadlineRefusesReservedTagKeysButStillRemovesThem(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	for _, key := range []string{"aws:team", "AWS:team", "Aws:x"} {
		tags := map[string]any{key: "v"}
		expect(t, h.dl("POST", dlBase, map[string]any{"displayName": "x", "tags": tags}), 400, "ValidationException")
		expect(t, h.dl("POST", dlBase+"/"+s.farm+"/queues", map[string]any{"displayName": "x", "tags": tags}), 400, "ValidationException")
		expect(t, h.dl("POST", dlBase+"/"+s.farm+"/fleets", map[string]any{"displayName": "x", "roleArn": "arn:aws:iam::000000000000:role/F", "maxWorkerCount": 1,
			"configuration": map[string]any{"customerManaged": map[string]any{"mode": "NO_SCALING", "workerCapabilities": map[string]any{
				"vCpuCount": map[string]any{"min": 1}, "memoryMiB": map[string]any{"min": 1024}, "osFamily": "LINUX", "cpuArchitectureType": "x86_64"}}}, "tags": tags}), 400, "ValidationException")
	}
	farmARN := "arn:aws:deadline:us-east-1:000000000000:farm/" + s.farm
	expect(t, h.dl("POST", "/2023-10-12/tags/"+url.PathEscape(farmARN), map[string]any{"tags": map[string]any{"aWs:k": "v"}}), 400, "ValidationException")
	expect(t, h.dl("POST", "/2023-10-12/tags/"+url.PathEscape(farmARN), map[string]any{"tags": map[string]any{"awsome": "v"}}), 204, "")
	// A reserved key stored by an older release can still be removed.
	inject(t, h.db, `UPDATE aws_catalog_resources SET tags='{"aws:old":"v","awsome":"v"}' WHERE arn='`+farmARN+`'`)
	expect(t, h.dl("DELETE", "/2023-10-12/tags/"+url.PathEscape(farmARN)+"?tagKeys=aws%3Aold", nil), 204, "")
	tags := h.dl("GET", "/2023-10-12/tags/"+url.PathEscape(farmARN), nil).body["tags"].(map[string]any)
	if len(tags) != 1 || tags["awsome"] != "v" {
		t.Fatalf("tags %v", tags)
	}
	// Jobs are not taggable resources of the simulator.
	job := h.dlSubmit(s, nil)
	expect(t, h.dl("POST", "/2023-10-12/tags/"+url.PathEscape(farmARN+"/queue/"+s.queue+"/job/"+job), map[string]any{"tags": map[string]any{"k": "v"}}), 400, "ValidationException")
}

func TestDeadlineUnboundOperationsStayUnimplemented(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	fleet := "fleet-" + strings.Repeat("a", 32)
	for _, c := range []struct{ method, path string }{
		{"POST", dlBase + "/" + s.farm + "/fleets/" + fleet + "/workers"},
		{"POST", dlBase + "/" + s.farm + "/search/jobs"},
		{"PUT", dlBase + "/" + s.farm + "/queue-fleet-associations"},
		{"GET", s.jobs + "/job-" + strings.Repeat("b", 32) + "/sessions"},
	} {
		r := h.dl(c.method, c.path, map[string]any{})
		expect(t, r, 501, "UnknownOperationException")
	}
}

func TestDeadlineErrorsCarryTheModeledMembers(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	missing := "queue-" + strings.Repeat("9", 32)
	r := h.dl("GET", dlBase+"/"+s.farm+"/queues/"+missing, nil)
	expect(t, r, 404, "ResourceNotFoundException")
	if r.body["resourceId"] != missing || r.body["resourceType"] != "queue" {
		t.Fatalf("generic not found %v", r.body)
	}
	r = h.dl("POST", s.jobs, map[string]any{"template": "x", "templateType": "JSON"})
	expect(t, r, 400, "ValidationException")
	if r.body["reason"] != "FIELD_VALIDATION_FAILED" {
		t.Fatalf("validation reason %v", r.body)
	}
	if dlErrorMembers("ValidationException", &fault{kind: "internal"}, &Shape{Members: map[string]Member{"reason": {}}}, map[string]any{})["reason"] != "OTHER" {
		t.Fatal("a non-validation fault mapped to ValidationException must report OTHER")
	}
	if dlErrorMembers("ConflictException", &fault{kind: "conflict"}, &Shape{Members: map[string]Member{"reason": {}}}, map[string]any{})["reason"] != "CONCURRENT_MODIFICATION" {
		t.Fatal("a generic conflict reports CONCURRENT_MODIFICATION")
	}
}

func TestDeadlineConcurrentUpdatesNeverFail(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	job := h.dlSubmit(s, nil)
	render := str(h.dlSteps(s, job)["Render"]["stepId"])
	tasks := h.dlTasks(s, job, render)
	var wg sync.WaitGroup
	failures := make(chan string, 64)
	targets := []string{"READY", "CANCELED", "FAILED", "SUCCEEDED", "SUSPENDED", "PENDING"}
	for i := range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var r reply
			switch i % 4 {
			case 0:
				r = h.dl("PATCH", s.jobs+"/"+job, map[string]any{"targetTaskRunStatus": targets[i%len(targets)], "priority": i})
			case 1:
				r = h.dl("PATCH", s.jobs+"/"+job+"/steps/"+render, map[string]any{"targetTaskRunStatus": targets[(i+1)%len(targets)]})
			case 2:
				r = h.dl("PATCH", s.jobs+"/"+job+"/steps/"+render+"/tasks/"+str(tasks[i%4]["taskId"]), map[string]any{"targetRunStatus": targets[(i+2)%len(targets)]})
			default:
				r = h.dl("POST", s.jobs, map[string]any{"template": dlRender, "templateType": "JSON", "priority": 1})
			}
			if r.status >= 500 {
				failures <- r.raw
			}
		}()
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		t.Fatalf("concurrent request failed: %s", failure)
	}
	if got := h.dlJob(s, job); got["taskRunStatusCounts"].(map[string]any) == nil {
		t.Fatal("job unreadable")
	}
}

func TestDeadlineRowsOfThePreviousReleaseStillServeJobs(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	farm, queue := "farm-"+strings.Repeat("1", 32), "queue-"+strings.Repeat("2", 32)
	farmARN := "arn:aws:deadline:us-east-1:000000000000:farm/" + farm
	// Rows exactly as the generic catalog of the previous release stored them.
	inject(t, h.db,
		`INSERT INTO aws_catalog_resources VALUES('deadline','us-east-1','farm','','`+farm+`','old farm','`+farmARN+`','{"farmId":"`+farm+`","displayName":"old farm","createdAt":"2026-11-01T00:00:00Z","createdBy":"000000000000"}','{}',1,1)`,
		`INSERT INTO aws_catalog_resources VALUES('deadline','us-east-1','queue','`+farm+`','`+queue+`','old queue','`+farmARN+`/queue/`+queue+`','{"queueId":"`+queue+`","farmId":"`+farm+`","displayName":"old queue","status":"IDLE","defaultBudgetAction":"NONE","createdAt":"2026-11-01T00:00:00Z","createdBy":"000000000000"}','{"aws:legacy":"x"}',2,1)`,
		`UPDATE aws_catalog_sequence SET next=3`)
	s := dlScene{farm: farm, queue: queue, queuePath: dlBase + "/" + farm + "/queues/" + queue}
	s.jobs = s.queuePath + "/jobs"
	expect(t, h.dl("GET", s.queuePath, nil), 200, "")
	job := h.dlSubmit(s, nil)
	if h.dlJob(s, job)["taskRunStatus"] != "READY" {
		t.Fatal("job on an old queue")
	}
	// The old row's reserved tag key can be removed.
	expect(t, h.dl("DELETE", "/2023-10-12/tags/"+url.PathEscape(farmARN+"/queue/"+queue)+"?tagKeys=aws%3Alegacy", nil), 204, "")
}

// dlEngineCall sends one signed Deadline Cloud request to an engine.
func dlEngineCall(ctx context.Context, e *Engine, method, path string, input any) (int, map[string]any) {
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body)).WithContext(ctx)
	sign(req, "deadline", "us-east-1")
	w := httptest.NewRecorder()
	e.ServeHTTP(w, req)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// dlFaultScene builds a farm, a queue and one job on db and returns the paths
// the fault sweeps use.
func dlFaultScene(t *testing.T, db *sql.DB) (*Engine, string, string, string, string) {
	t.Helper()
	cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Now:       func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) },
		Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
	e, err := New(db, cfg, []*Service{deadlineCloud})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, farm := dlEngineCall(ctx, e, "POST", dlBase, map[string]any{"displayName": "f"})
	_, queue := dlEngineCall(ctx, e, "POST", dlBase+"/"+str(farm["farmId"])+"/queues", map[string]any{"displayName": "q"})
	jobs := dlBase + "/" + str(farm["farmId"]) + "/queues/" + str(queue["queueId"]) + "/jobs"
	code, job := dlEngineCall(ctx, e, "POST", jobs, map[string]any{"template": dlRender, "templateType": "JSON", "priority": 1})
	if code != 201 {
		t.Fatalf("setup job %d %v", code, job)
	}
	jobPath := jobs + "/" + str(job["jobId"])
	_, steps := dlEngineCall(ctx, e, "GET", jobPath+"/steps", nil)
	render := str(steps["steps"].([]any)[0].(map[string]any)["stepId"])
	stepPath := jobPath + "/steps/" + render
	return e, jobs, jobPath, stepPath, stepPath + "/tasks/task-" + strings.TrimPrefix(render, "step-") + "-0"
}

func TestDeadlineJobWritesAreAtomicUnderStorageFaults(t *testing.T) {
	for name, call := range map[string]func(jobs, job, step, task string) (string, string, any, int){
		"CreateJob": func(jobs, _, _, _ string) (string, string, any, int) {
			return "POST", jobs, map[string]any{"template": dlRender, "templateType": "JSON", "priority": 2}, 201
		},
		"UpdateJob": func(_, job, _, _ string) (string, string, any, int) {
			return "PATCH", job, map[string]any{"targetTaskRunStatus": "SUCCEEDED", "priority": 9}, 200
		},
		"UpdateStep": func(_, _, step, _ string) (string, string, any, int) {
			return "PATCH", step, map[string]any{"targetTaskRunStatus": "FAILED"}, 200
		},
		"UpdateTask": func(_, _, _, task string) (string, string, any, int) {
			return "PATCH", task, map[string]any{"targetRunStatus": "CANCELED"}, 200
		},
	} {
		t.Run(name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				e, jobs, job, step, task := dlFaultScene(t, db)
				method, path, body, want := call(jobs, job, step, task)
				return func(ctx context.Context) error {
					if code, out := dlEngineCall(ctx, e, method, path, body); code != want {
						return fmt.Errorf("%d %v", code, out)
					}
					return nil
				}
			}
			sweepFaultsMode(t, faultAtomic, setup)
			sweepFaultsMode(t, faultRecover, setup)
		})
	}
}

func TestDeadlineJobReadsReportStorageFaults(t *testing.T) {
	for name, path := range map[string]func(jobs, job, step, task string) string{
		"GetJob":    func(_, job, _, _ string) string { return job },
		"ListJobs":  func(jobs, _, _, _ string) string { return jobs },
		"GetStep":   func(_, _, step, _ string) string { return step },
		"ListSteps": func(_, job, _, _ string) string { return job + "/steps" },
		"GetTask":   func(_, _, _, task string) string { return task },
		"ListTasks": func(_, _, step, _ string) string { return step + "/tasks" },
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
				e, jobs, job, step, task := dlFaultScene(t, db)
				target := path(jobs, job, step, task)
				return func(ctx context.Context) error {
					if code, out := dlEngineCall(ctx, e, "GET", target, nil); code != 200 {
						return fmt.Errorf("%d %v", code, out)
					}
					return nil
				}
			})
		})
	}
}

func TestDeadlineJobMembersRoundTripAndEdgeRequests(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	// A well-formed attachments member is refused, not ignored.
	attachments := map[string]any{"manifests": []any{map[string]any{"rootPath": "/assets", "rootPathFormat": "posix"}}, "fileSystem": "COPIED"}
	expect(t, h.dl("POST", s.jobs, map[string]any{"template": dlRender, "templateType": "JSON", "priority": 1, "attachments": attachments}), 400, "ValidationException")
	job := h.dlSubmit(s, map[string]any{"maxFailedTasksCount": 7, "maxWorkerCount": 4})
	got := h.dlJob(s, job)
	if got["maxFailedTasksCount"] != json.Number("7") || got["maxWorkerCount"] != json.Number("4") {
		t.Fatalf("job %v", got)
	}
	expect(t, h.dl("PATCH", s.jobs+"/"+job, map[string]any{"maxWorkerCount": 0}), 400, "ValidationException")
	expect(t, h.dl("PATCH", s.jobs+"/"+job, map[string]any{"maxWorkerCount": -1, "maxFailedTasksCount": 2, "maxRetriesPerTask": 5}), 200, "")
	got = h.dlJob(s, job)
	if got["maxFailedTasksCount"] != json.Number("2") || got["maxWorkerCount"] != json.Number("-1") || got["maxRetriesPerTask"] != json.Number("5") || got["updatedBy"] != "simulator-admin" {
		t.Fatalf("updated job %v", got)
	}
	// A step's description is returned by GetStep.
	described := `{"specificationVersion":"jobtemplate-2023-09","name":"d","steps":[{"name":"S","description":"the only step","script":{"actions":{"onRun":{"command":"x"}}}}]}`
	r := h.dl("POST", s.jobs, map[string]any{"template": described, "templateType": "JSON", "priority": 1})
	expect(t, r, 201, "")
	step := h.dlSteps(s, str(r.body["jobId"]))["S"]
	if got := h.dl("GET", s.jobs+"/"+str(r.body["jobId"])+"/steps/"+str(step["stepId"]), nil).body; got["description"] != "the only step" {
		t.Fatalf("step %v", got)
	}
	missingStep := h.dl("GET", s.jobs+"/"+job+"/steps/step-"+strings.Repeat("c", 32), nil)
	expect(t, missingStep, 404, "ResourceNotFoundException")
	if missingStep.body["resourceType"] != "step" {
		t.Fatalf("missing step %v", missingStep.body)
	}
	// A token with the right scope but a negative position is refused.
	scope := dlTokenScope("ListJobs|arn:aws:deadline:us-east-1:000000000000:farm/" + s.farm + "/queue/" + s.queue)
	for _, forged := range []string{scope + "|-1", scope + "|x", scope} {
		token := base64URL(forged)
		expect(t, h.dl("GET", s.jobs+"?nextToken="+url.QueryEscape(token), nil), 400, "ValidationException")
	}
	expect(t, h.dl("GET", s.jobs+"?nextToken="+url.QueryEscape(base64URL(scope+"|0")), nil), 200, "")
}

func base64URL(text string) string { return base64.RawURLEncoding.EncodeToString([]byte(text)) }

func TestDeadlineBudgetLimitReportsTheModeledQuotaMembers(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	s := h.dlScene()
	budget := map[string]any{"displayName": "b", "approximateDollarLimit": 10, "usageTrackingResource": map[string]any{"queueId": s.queue},
		"actions":  []any{map[string]any{"type": "STOP_SCHEDULING_AND_COMPLETE_TASKS", "thresholdPercentage": 90}},
		"schedule": map[string]any{"fixed": map[string]any{"startTime": "2026-12-01T00:00:00Z", "endTime": "2027-01-01T00:00:00Z"}}}
	for range 50 {
		expect(t, h.dl("POST", dlBase+"/"+s.farm+"/budgets", budget), 200, "")
	}
	r := h.dl("POST", dlBase+"/"+s.farm+"/budgets", budget)
	expect(t, r, 402, "ServiceQuotaExceededException")
	if r.body["reason"] != "SERVICE_QUOTA_EXCEEDED_EXCEPTION" || r.body["serviceCode"] != "deadline" {
		t.Fatalf("budget quota %v", r.body)
	}
}

func TestDeadlineReferenceRequiresTheServiceHeaderUnsignedRequestsNeed(t *testing.T) {
	h := newHarness(t, deadlineCloud)
	// An unsigned request without the header is not routed to the catalog.
	unsigned := httptest.NewRequest("GET", dlBase, nil)
	if h.engine.Owns(unsigned) {
		t.Fatal("an unsigned request without X-Simulator-Service was routed")
	}
	unsigned.Header.Set("X-Simulator-Service", "deadline")
	if !h.engine.Owns(unsigned) {
		t.Fatal("the header does not route the request")
	}
	paths := h.engine.OpenAPI()["deadline"]["paths"].(map[string]any)
	for _, path := range []string{"/2023-10-12/farms/{farmId}/queues/{queueId}/jobs", "/2023-10-12/farms/{farmId}/queues/{queueId}/jobs/{jobId}"} {
		for method, operation := range paths[path].(map[string]any) {
			header := operation.(map[string]any)["parameters"].([]any)[0].(map[string]any)
			if header["name"] != "X-Simulator-Service" || header["required"] != true || header["schema"].(map[string]any)["default"] != "deadline" {
				t.Fatalf("%s %s: the reference must require the service header: %v", method, path, header)
			}
		}
	}
}
