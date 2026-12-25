package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero/sys"

	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// One walk through the states of the jobs of a cluster, with a program that
// stands for the interpreter.
func TestPCSJobsOfTheSlurmRestAPI(t *testing.T) {
	h := newPCSHarness(t)
	program, before := &batchProgram{}, func() {}
	tick := func() { h.now = h.now.Add(pcsSettleInterval) }
	call := func(operation string, input map[string]any, status int, code string) map[string]any {
		t.Helper()
		r := h.json1("pcs", operation, input)
		expect(t, r, status, code)
		return r.body
	}
	cluster := map[string]any{"clusterName": "hpc", "scheduler": map[string]any{"type": "SLURM", "version": "25.11"}, "size": "SMALL",
		"networking": map[string]any{"subnetIds": []any{"subnet-0a1b2c3d"}}, "slurmConfiguration": map[string]any{"slurmRest": map[string]any{"mode": "STANDARD"}}}
	id := str(call("CreateCluster", cluster, 200, "")["cluster"].(map[string]any)["id"])
	tick()
	group := str(call("CreateComputeNodeGroup", pcsGroupInput("hpc", "nodes"), 200, "")["computeNodeGroup"].(map[string]any)["id"])
	tick()
	call("CreateQueue", map[string]any{"clusterIdentifier": "hpc", "queueName": "main", "computeNodeGroupConfigurations": []any{map[string]any{"computeNodeGroupId": group}}}, 200, "")
	tick()

	slurm := func(method, path, body string, status int) reply {
		t.Helper()
		r := httptest.NewRequest(method, "/_pcs/us-east-1/"+id+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		got := h.do(r)
		if got.status != status {
			t.Fatalf("%s %s: %d %s", method, path, got.status, got.raw)
		}
		return got
	}
	submit := func(nodes, status int) string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"job": map[string]any{"name": "work", "partition": "main", "nodes": nodes, "script": "#!/usr/bin/env python3\npass", "environment": []any{"A=b"}}})
		return fmt.Sprint(slurm("POST", "/slurm/v0.0.44/job/submit", string(body), status).body["job_id"])
	}
	state := func(job, want, reason string) map[string]any {
		t.Helper()
		view := slurm("GET", "/slurm/v0.0.44/job/"+job, "", 200).body["jobs"].([]any)[0].(map[string]any)
		if fmt.Sprint(view["job_state"]) != "["+want+"]" || view["state_reason"] != reason {
			t.Fatalf("job %s is not %s with %s: %v", job, want, reason, view)
		}
		return view
	}
	work := func() {
		t.Helper()
		// Only here, so the harness can make the storage fail in the requests.
		h.engine.cfg.ContainerPython = func(context.Context) (ContainerRunner, error) { before(); return program, nil }
		defer func() { h.engine.cfg.ContainerPython = nil }()
		if _, err := h.engine.runPCSJob(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	submit(3, 500)
	slurm("POST", "/slurm/v0.0.44/job/submit", `{"job":{}}]`, 400)
	h.policy.deny[pcsSlurmAction] = true
	submit(1, 403)
	delete(h.policy.deny, pcsSlurmAction)

	// The ended jobs of other clusters make room, all but the newest of each.
	if _, err := h.db.Exec(`WITH RECURSIVE n(id) AS (SELECT 1 UNION ALL SELECT id+1 FROM n WHERE id<256)
		INSERT INTO aws_pcs_jobs(cluster,id,region,queue,state,need,document,script) SELECT c.value,n.id,'','','COMPLETED',1,'{}','' FROM n, json_each('["a","b"]') AS c`); err != nil {
		t.Fatal(err)
	}
	wide, second, third := submit(2, 200), submit(1, 200), submit(1, 200)
	scale := func(most int) {
		t.Helper()
		call("UpdateComputeNodeGroup", map[string]any{"clusterIdentifier": "hpc", "computeNodeGroupIdentifier": "nodes", "scalingConfiguration": map[string]any{"minInstanceCount": 0, "maxInstanceCount": most}}, 200, "")
	}
	before = func() { scale(1) }
	program.run = func(context.Context, pythonruntime.Invocation) error {
		t.Error("a job ran on a node that is gone")
		return nil
	}
	work()
	state(wide, "PENDING", "PartitionNodeLimit")
	before = func() {}
	program.run = func(_ context.Context, in pythonruntime.Invocation) error {
		state(second, "RUNNING", "None")
		if in.Environment["SLURM_JOB_NODELIST"] != "nodes-1" || in.Environment["A"] != "b" {
			t.Errorf("environment %v", in.Environment)
		}
		state(third, "PENDING", "Resources")
		return sys.NewExitError(3)
	}
	work() // The wide job waits for nodes and holds up no other.
	if view := state(second, "FAILED", "NonZeroExitCode"); fmt.Sprint(lookupPath(view, "exit_code.return_code.number")) != "3" {
		t.Fatalf("exit code %v", view)
	}
	if output := slurm("GET", "/jobs/"+second+"/output", "", 200).raw; output != "first\n\nsecond\n" {
		t.Fatalf("output %q", output)
	}
	scale(2)

	program.run = func(ctx context.Context, _ pythonruntime.Invocation) error {
		if slurm("DELETE", "/slurm/v0.0.44/job/"+wide, "", 200); ctx.Err() == nil {
			t.Error("the program of the cancelled job runs on")
		}
		return nil
	}
	work()
	state(wide, "CANCELLED", "None")
	program.run = func(context.Context, pythonruntime.Invocation) error { return context.DeadlineExceeded }
	work()
	state(third, "TIMEOUT", "TimeLimit")

	// A job that was running when the process ended is lost with its node.
	lost, waiting := submit(1, 200), submit(1, 200)
	if _, err := h.db.Exec("UPDATE aws_pcs_jobs SET state='RUNNING' WHERE id=?", lost); err != nil {
		t.Fatal(err)
	}
	before = func() {
		call("DeleteQueue", map[string]any{"clusterIdentifier": "hpc", "queueIdentifier": "main"}, 200, "")
	}
	program.run = func(context.Context, pythonruntime.Invocation) error {
		t.Error("the job of a deleted queue ran")
		return nil
	}
	work()
	state(lost, "NODE_FAIL", "NodeDown")
	state(waiting, "CANCELLED", "None")
	call("DeleteComputeNodeGroup", map[string]any{"clusterIdentifier": "hpc", "computeNodeGroupIdentifier": "nodes"}, 200, "")

	// A cluster that an earlier release made with Slurm 24.11 has no such API.
	rest := func(mode string, status int, code string) {
		t.Helper()
		call("UpdateCluster", map[string]any{"clusterIdentifier": "hpc", "slurmConfiguration": map[string]any{"slurmRest": map[string]any{"mode": mode}}}, status, code)
	}
	rest("NONE", 200, "")
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=json_set(document,'$.scheduler.version','24.11') WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	rest("STANDARD", 400, "ValidationException")
	call("DeleteCluster", map[string]any{"clusterIdentifier": "hpc"}, 200, "")
	slurm("GET", "/slurm/v0.0.44/jobs", "", 404)
	var left int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_pcs_jobs WHERE region<>''").Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d jobs outlive their cluster: %v", left, err)
	}
}
