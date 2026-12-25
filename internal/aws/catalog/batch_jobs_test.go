package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"

	"github.com/tetratelabs/wazero/sys"

	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// batchProgram stands for the interpreter: run is what a program does.
type batchProgram struct {
	run func(context.Context, pythonruntime.Invocation) error
}

func (p *batchProgram) Run(ctx context.Context, in pythonruntime.Invocation) (pythonruntime.Result, error) {
	if err := in.Begin(); err != nil {
		return pythonruntime.Result{}, err
	}
	return pythonruntime.Result{Logs: "first\n\nsecond\n"}, p.run(ctx, in)
}

func TestBatchJobsRunRetryAndEnd(t *testing.T) {
	h := newHarness(t, batch)
	const role = "arn:aws:iam::000000000000:role/batch-execution"
	program, logs := &batchProgram{}, []string{}
	h.engine.cfg.ContainerPython = func(context.Context) (ContainerRunner, error) { return program, nil }
	h.engine.cfg.ContainerLog = func(_ context.Context, _ *sql.Tx, to ContainerLog) error {
		logs = append(logs, fmt.Sprint(to.Group, " ", to.Role, " ", to.Messages))
		return nil
	}
	call := func(operation string, input map[string]any, status int) map[string]any {
		t.Helper()
		code := map[int]string{200: "", 400: "ClientException", 403: "AccessDeniedException", 500: "ServerException"}[status]
		r := h.rest("batch", "POST", "/v1/"+operation, input)
		expect(t, r, status, code)
		return r.body
	}
	submit := func(definition string, more map[string]any) string {
		t.Helper()
		input := map[string]any{"jobName": "work", "jobQueue": "jobs", "jobDefinition": definition}
		for member, value := range more {
			input[member] = value
		}
		return str(call("submitjob", input, 200)["jobId"])
	}
	described := func(id, status string, attempts int) map[string]any {
		t.Helper()
		jobs := call("describejobs", map[string]any{"jobs": []any{id, "missing"}}, 200)["jobs"].([]any)
		job := jobs[0].(map[string]any)
		if len(jobs) != 1 || job["status"] != status || len(job["attempts"].([]any)) != attempts {
			t.Fatalf("job is not %s after %d attempts: %v", status, attempts, jobs)
		}
		return job
	}
	work := func() {
		t.Helper()
		for {
			if worked, err := h.engine.runBatchJob(t.Context()); err != nil {
				t.Fatal(err)
			} else if !worked {
				return
			}
		}
	}
	for name, image := range map[string]string{"python": "python:3.12-slim", "other": "busybox"} {
		call("registerjobdefinition", map[string]any{"jobDefinitionName": name, "type": "container", "platformCapabilities": []any{"FARGATE"},
			"parameters": map[string]any{"word": "default"}, "retryStrategy": map[string]any{"attempts": 2},
			"containerProperties": map[string]any{"image": image, "executionRoleArn": role, "command": []any{"python3", "-c", "pass", "Ref::word"},
				"resourceRequirements": []any{map[string]any{"type": "VCPU", "value": "0.25"}, map[string]any{"type": "MEMORY", "value": "512"}}}}, 200)
	}
	call("createjobqueue", map[string]any{"jobQueueName": "jobs", "priority": 1, "computeEnvironmentOrder": []any{map[string]any{"order": 1, "computeEnvironment": "fargate"}}}, 200)

	// Without a usable environment the job waits and says why.
	first := submit("python", map[string]any{"parameters": map[string]any{"word": "given"}})
	second := submit("python", map[string]any{"dependsOn": []any{map[string]any{"jobId": first}}})
	work()
	if described(first, "RUNNABLE", 0)["statusReason"] == nil || described(second, "PENDING", 0)["startedAt"] != nil {
		t.Fatal("a job without a compute environment gives no reason")
	}
	call("createcomputeenvironment", map[string]any{"computeEnvironmentName": "fargate", "type": "MANAGED",
		"computeResources": map[string]any{"type": "FARGATE", "maxvCpus": 1, "subnets": []any{"subnet-0a1b2c3d"}, "securityGroupIds": []any{"sg-0a1b2c3d"}}}, 200)
	runs := []string{}
	program.run = func(_ context.Context, in pythonruntime.Invocation) error {
		runs = append(runs, fmt.Sprint(string(in.Event), in.Environment["AWS_BATCH_JOB_ATTEMPT"], in.Environment["AWS_BATCH_CE_NAME"], in.Background))
		described(first, "RUNNING", len(runs)-1) // no transaction is open during a run
		if len(runs) == 1 {
			return sys.NewExitError(3)
		}
		program.run = func(context.Context, pythonruntime.Invocation) error { return sys.NewExitError(0) }
		return sys.NewExitError(0)
	}
	work()
	if want := []string{`["-c","given"]1fargatetrue`, `["-c","given"]2fargatetrue`}; !slices.Equal(runs, want) {
		t.Fatalf("runs %v, want %v", runs, want)
	}
	described(first, "SUCCEEDED", 2)
	described(second, "SUCCEEDED", 1)
	if len(logs) != 6 || logs[1] != "/aws/batch/job "+role+" [first second]" {
		t.Fatalf("log steps %q", logs)
	}

	// An image that is not the interpreter never runs; a stopped job ends with
	// the reason of the caller; a run that was lost is not reported as one.
	refused, stopped := submit("other", nil), submit("python", nil)
	program.run = func(ctx context.Context, _ pythonruntime.Invocation) error {
		call("canceljob", map[string]any{"jobId": stopped, "reason": "ignored"}, 200)
		call("terminatejob", map[string]any{"jobId": stopped, "reason": "enough"}, 200)
		return ctx.Err()
	}
	work()
	described(refused, "FAILED", 0)
	if job := described(stopped, "FAILED", 1); job["statusReason"] != "enough" || job["isTerminated"] != true || job["isCancelled"] == true {
		t.Fatalf("terminated job: %v", job)
	}
	lost := submit("python", map[string]any{"retryStrategy": map[string]any{"attempts": 1}})
	if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET document=json_set(document,'$.status','RUNNING','$.startedAt',1) WHERE id=?`, lost); err != nil {
		t.Fatal(err)
	}
	work()
	described(lost, "FAILED", 1)

	// "*" also matches a reason that is not there.
	exits := submit("python", map[string]any{"retryStrategy": map[string]any{"attempts": 3, "evaluateOnExit": []any{map[string]any{"onReason": "*", "action": "EXIT"}}}})
	program.run = func(context.Context, pythonruntime.Invocation) error { return sys.NewExitError(1) }
	work()
	described(exits, "FAILED", 1)

	// A full queue gives up its oldest ended job, but not one that is needed.
	for range batchJobsPerQueue - 6 {
		submit("python", nil)
	}
	submit("python", map[string]any{"dependsOn": []any{map[string]any{"jobId": first}}})
	if left := call("describejobs", map[string]any{"jobs": []any{first, second}}, 200)["jobs"].([]any); len(left) != 1 || left[0].(map[string]any)["jobId"] != first {
		t.Fatalf("jobs left %v", left)
	}

	if listed := call("listjobs", map[string]any{"jobQueue": "jobs", "jobStatus": "FAILED", "maxResults": 2}, 200); len(listed["jobSummaryList"].([]any)) != 2 || listed["nextToken"] == nil {
		t.Fatalf("list %v", listed)
	}
	call("submitjob", map[string]any{"jobName": "array", "jobQueue": "jobs", "jobDefinition": "python", "arrayProperties": map[string]any{"size": 2}}, 400)
	h.policy.deny["batch:SubmitJob arn:aws:batch:us-east-1:000000000000:job-definition/python:1"] = true
	call("submitjob", map[string]any{"jobName": "denied", "jobQueue": "jobs", "jobDefinition": "python"}, 403)

	// Deleting the queue stops its job, but only once the deletion is stored.
	program.run = func(ctx context.Context, _ pythonruntime.Invocation) error {
		call("updatejobqueue", map[string]any{"jobQueue": "jobs", "state": "DISABLED"}, 200)
		inject(t, h.db, "CREATE TRIGGER full BEFORE DELETE ON aws_catalog_resources WHEN OLD.kind='jobQueue' BEGIN SELECT RAISE(ABORT,'disk'); END")
		call("deletejobqueue", map[string]any{"jobQueue": "jobs"}, 500)
		kept := ctx.Err()
		inject(t, h.db, "DROP TRIGGER full")
		call("deletejobqueue", map[string]any{"jobQueue": "jobs"}, 200)
		if kept != nil || ctx.Err() == nil {
			t.Errorf("the job ended with %v while its queue stayed, and with %v after the deletion", kept, ctx.Err())
		}
		return ctx.Err()
	}
	work()
}
