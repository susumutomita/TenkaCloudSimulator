package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/tetratelabs/wazero/sys"

	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

func TestECSTasksRunStopAndEnd(t *testing.T) {
	h, _ := ecsFixture(t)
	program, logs, refusal := &batchProgram{}, []string{}, ""
	h.engine.cfg.ContainerPython = func(context.Context) (ContainerRunner, error) { return program, nil }
	h.engine.cfg.ContainerLog = func(_ context.Context, _ *sql.Tx, to ContainerLog) error {
		if refusal != "" {
			return &EventDeliveryFailure{Reason: refusal}
		}
		logs = append(logs, fmt.Sprint(to.Region, " ", to.Group, " ", to.Stream, " ", to.Role, " ", to.CreateGroup, " ", to.Messages))
		return nil
	}
	definition := revisionInput("job", "python:3.12")
	definition["executionRoleArn"] = "ecs-execution"
	container := definition["containerDefinitions"].([]any)[0].(map[string]any)
	delete(container, "portMappings")
	container["entryPoint"], container["command"] = []any{"python3"}, []any{"-c", "pass", "default"}
	container["logConfiguration"] = map[string]any{"logDriver": "awslogs", "options": map[string]any{
		"awslogs-group": "/jobs", "awslogs-region": "us-east-1", "awslogs-stream-prefix": "run", "awslogs-create-group": "true"}}
	expect(t, h.json1("ecs", "RegisterTaskDefinition", definition), 200, "")
	start := func(extra map[string]any) string {
		t.Helper()
		return str(ecsTask(t, h.json1("ecs", "RunTask", ecsRun(extra)))["taskArn"])
	}
	described := func(arn, status, code, reason string, exit any) map[string]any {
		t.Helper()
		task := ecsTask(t, ecsDescribe(h, arn))
		c := task["containers"].([]any)[0].(map[string]any)
		if task["lastStatus"] != status || str(task["stopCode"]) != code || str(task["stoppedReason"]) != reason || c["exitCode"] != exit {
			t.Fatalf("want %s %s %q %v, got %v", status, code, reason, exit, task)
		}
		return task
	}
	stop := func(arn string) {
		t.Helper()
		expect(t, h.json1("ecs", "StopTask", map[string]any{"cluster": "c1", "task": arn, "reason": "enough"}), 200, "")
	}
	work := func() {
		t.Helper()
		for {
			if worked, err := h.engine.runECSTask(t.Context()); err != nil {
				t.Fatal(err)
			} else if !worked {
				return
			}
		}
	}
	job := map[string]any{"taskDefinition": "job"}

	// The overrides replace the command and add a variable; exit code and output are kept.
	first := start(map[string]any{"taskDefinition": "job", "overrides": map[string]any{"containerOverrides": []any{map[string]any{
		"name": "app", "command": []any{"-c", "work()", "given"}, "environment": []any{map[string]any{"name": "WORD", "value": "x"}}}}}})
	waiting := start(job)
	described(first, "PROVISIONING", "", "", nil)
	stop(waiting)
	described(waiting, "STOPPED", "UserInitiated", "enough", nil)
	program.run = func(_ context.Context, in pythonruntime.Invocation) error {
		described(first, "RUNNING", "", "", nil)
		if in.Environment["MODE"] != "test" || in.Environment["WORD"] != "x" || !in.Background {
			t.Errorf("invocation %v", in)
		}
		clusters := h.json1("ecs", "DescribeClusters", map[string]any{"clusters": []any{"c1"}})
		if c := clusters.body["clusters"].([]any)[0].(map[string]any); c["runningTasksCount"] != json.Number("1") {
			t.Errorf("counts %v", c)
		}
		return sys.NewExitError(3)
	}
	work()
	described(first, "STOPPED", "EssentialContainerExited", "Essential container in task exited", json.Number("3"))
	stream := "us-east-1 /jobs run/app/" + first[len(first)-32:] + " arn:aws:iam::000000000000:role/ecs-execution true "
	if !slices.Equal(logs, []string{stream + "[]", stream + "[first second]"}) {
		t.Fatalf("logs %q", logs)
	}

	// StopTask ends a running program; a request without permission changes nothing.
	running := start(job)
	program.run = func(ctx context.Context, _ pythonruntime.Invocation) error {
		h.policy.deny = map[string]bool{"ecs:StopTask": true}
		expect(t, h.json1("ecs", "StopTask", map[string]any{"cluster": "c1", "task": running}), 403, "AccessDeniedException")
		h.policy.deny = map[string]bool{}
		stop(running)
		if described(running, "RUNNING", "UserInitiated", "enough", nil)["desiredStatus"] != "STOPPED" {
			t.Error("the desired status is not STOPPED")
		}
		<-ctx.Done()
		return ctx.Err()
	}
	work()
	described(running, "STOPPED", "UserInitiated", "enough", nil)

	// A run that a stop of the simulator interrupted ends at the next start.
	lost := start(job)
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=json_set(document,'$._status','RUNNING') WHERE arn=?", lost); err != nil {
		t.Fatal(err)
	}
	work()
	described(lost, "STOPPED", "EssentialContainerExited", "The simulator stopped during the run or could not record its end.", nil)

	// AWS Batch removes old streams with names of this form from its group.
	if _, reserved := ecsTaskLog(map[string]any{"logDriver": "awslogs", "options": map[string]any{"awslogs-group": batchLogGroup, "awslogs-region": "us-east-1",
		"awslogs-stream-prefix": "run"}}, "us-east-1", "role", "default/"+lost[len(lost)-32:]); reserved == "" {
		t.Error("a task may lose its log stream to AWS Batch")
	}

	refusal = "no role"
	refused := start(job)
	work()
	described(refused, "STOPPED", "TaskFailedToStart", "ResourceInitializationError: no role", nil)
}
