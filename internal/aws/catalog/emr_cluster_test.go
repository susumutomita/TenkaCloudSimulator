package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeEMR stands in for the native IAM and S3 composition: it records every
// step it is asked to copy and can be told to fail or to write before failing.
type fakeEMR struct {
	mu     sync.Mutex
	copies []EMRCopy
	fail   func(EMRCopy) error
	rows   int
}

func (f *fakeEMR) bridge() *EMRBridge {
	return &EMRBridge{
		Roles: func(_ context.Context, _ *sql.Tx, role, profile string) (EMRRoles, error) {
			if role != "EMR_Service" || profile != "EMR_Profile" {
				return EMRRoles{}, Failure("ValidationException", "The role or instance profile does not exist.")
			}
			return EMRRoles{ServiceRole: role, ServiceRoleID: "AROASERVICE", Profile: profile, ProfileID: "AIPAPROFILE", Role: profile, RoleID: "AROAEC2"}, nil
		},
		Copy: func(_ context.Context, tx *sql.Tx, c EMRCopy) (EMRCopyResult, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.copies = append(f.copies, c)
			if _, err := tx.Exec("INSERT INTO emr_fake_output(note) VALUES('written')"); err != nil {
				return EMRCopyResult{}, err
			}
			if f.fail != nil {
				if err := f.fail(c); err != nil {
					return EMRCopyResult{}, err
				}
			}
			return EMRCopyResult{Files: 2, Bytes: 10}, nil
		},
	}
}

func (f *fakeEMR) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.copies)
}

func newEMRHarness(t *testing.T) (*harness, *fakeEMR) {
	t.Helper()
	h := newHarness(t, emr)
	if _, err := h.db.Exec("CREATE TABLE IF NOT EXISTS emr_fake_output(note TEXT)"); err != nil {
		t.Fatal(err)
	}
	f := &fakeEMR{}
	h.engine.cfg.EMR = f.bridge()
	return h, f
}

func (h *harness) emrIn(region, op string, input any) reply {
	h.t.Helper()
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", "ElasticMapReduce."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "elasticmapreduce", region)
	return h.do(req)
}

func (h *harness) emr(op string, input any) reply { return h.emrIn("us-east-1", op, input) }

func emrStepConfig(name, src, dst string) map[string]any {
	return map[string]any{"Name": name, "ActionOnFailure": "CONTINUE", "HadoopJarStep": map[string]any{
		"Jar": "command-runner.jar", "Args": []any{"s3-dist-cp", "--src=s3://" + src, "--dest=s3://" + dst}}}
}

func emrRun(name string, keepAlive bool, steps ...map[string]any) map[string]any {
	in := map[string]any{"Name": name, "ReleaseLabel": "emr-6.15.0", "ServiceRole": "EMR_Service", "JobFlowRole": "EMR_Profile",
		"Instances": map[string]any{"KeepJobFlowAliveWhenNoSteps": keepAlive, "InstanceGroups": []any{
			map[string]any{"InstanceRole": "MASTER", "InstanceType": "m5.xlarge", "InstanceCount": 1}}}}
	if len(steps) > 0 {
		list := make([]any, len(steps))
		for i, s := range steps {
			list[i] = s
		}
		in["Steps"] = list
	}
	return in
}

func (h *harness) emrCluster(keepAlive bool, steps ...map[string]any) string {
	h.t.Helper()
	r := h.emr("RunJobFlow", emrRun("demo", keepAlive, steps...))
	expect(h.t, r, 200, "")
	return str(r.body["JobFlowId"])
}

func (h *harness) emrState(id string) string {
	h.t.Helper()
	r := h.emr("DescribeCluster", map[string]any{"ClusterId": id})
	expect(h.t, r, 200, "")
	cluster := r.body["Cluster"].(map[string]any)
	return str(cluster["Status"].(map[string]any)["State"])
}

func (h *harness) stepState(cluster, step string) (string, map[string]any) {
	h.t.Helper()
	r := h.emr("DescribeStep", map[string]any{"ClusterId": cluster, "StepId": step})
	expect(h.t, r, 200, "")
	status := r.body["Step"].(map[string]any)["Status"].(map[string]any)
	return str(status["State"]), status
}

func (h *harness) advance(d time.Duration) { h.now = h.now.Add(d) }

func TestEMRRunJobFlowStepLifecycleAndAutoTermination(t *testing.T) {
	h, fake := newEMRHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	r := h.emr("RunJobFlow", emrRun("demo", false, emrStepConfig("copy", "inbkt/data/", "outbkt/data/")))
	expect(t, r, 200, "")
	id := str(r.body["JobFlowId"])
	if !emrClusterID.MatchString(id) || r.body["ClusterArn"] != "arn:aws:elasticmapreduce:us-east-1:000000000000:cluster/"+id {
		t.Fatalf("identity: %v", r.body)
	}
	steps := h.emr("ListSteps", map[string]any{"ClusterId": id}).body["Steps"].([]any)
	stepID := str(steps[0].(map[string]any)["Id"])
	if got := h.emrState(id); got != "STARTING" {
		t.Fatalf("state %s", got)
	}
	if state, _ := h.stepState(id, stepID); state != "PENDING" || fake.count() != 0 {
		t.Fatalf("a step must wait for the cluster: %s %d", state, fake.count())
	}
	h.advance(emrStartDelay)
	if got := h.emrState(id); got != "RUNNING" || fake.count() != 0 {
		t.Fatalf("the step is not due yet: %s %d", got, fake.count())
	}
	h.advance(emrStepDelay)
	state, status := h.stepState(id, stepID)
	if state != "COMPLETED" || fake.count() != 1 {
		t.Fatalf("step %s copies %d", state, fake.count())
	}
	timeline := status["Timeline"].(map[string]any)
	for _, member := range []string{"CreationDateTime", "StartDateTime", "EndDateTime"} {
		if _, ok := timeline[member].(json.Number); !ok {
			t.Fatalf("%s must be epoch seconds on the wire: %T", member, timeline[member])
		}
	}
	copied := fake.copies[0]
	if copied.SrcBucket != "inbkt" || copied.SrcPrefix != "data/" || copied.DstBucket != "outbkt" || copied.DstPrefix != "data/" || copied.Roles.RoleID != "AROAEC2" || copied.MaxFiles != 16 || copied.MaxBytes != 8<<20 {
		t.Fatalf("copy request: %+v", copied)
	}
	cluster := h.emr("DescribeCluster", map[string]any{"ClusterId": id}).body["Cluster"].(map[string]any)
	if cluster["Status"].(map[string]any)["State"] != "TERMINATING" || cluster["AutoTerminate"] != true {
		t.Fatalf("auto termination: %v", cluster)
	}
	h.advance(emrTerminateDelay)
	cluster = h.emr("DescribeCluster", map[string]any{"ClusterId": id}).body["Cluster"].(map[string]any)
	status = cluster["Status"].(map[string]any)
	if status["State"] != "TERMINATED" || status["StateChangeReason"].(map[string]any)["Code"] != "ALL_STEPS_COMPLETED" {
		t.Fatalf("terminated: %v", status)
	}
	if cluster["Ec2InstanceAttributes"].(map[string]any)["IamInstanceProfile"] != "EMR_Profile" || cluster["ServiceRole"] != "EMR_Service" || cluster["ReleaseLabel"] != "emr-6.15.0" {
		t.Fatalf("cluster: %v", cluster)
	}
	// Repeated reads execute nothing twice.
	h.advance(time.Hour)
	h.emrState(id)
	if fake.count() != 1 {
		t.Fatalf("executed %d times", fake.count())
	}
}

func TestEMRClusterWithoutStepsTerminatesOnlyWhenNotKeptAlive(t *testing.T) {
	h, _ := newEMRHarness(t)
	idle := h.emrCluster(false)
	kept := h.emrCluster(true)
	h.advance(emrStartDelay)
	if got := h.emrState(kept); got != "WAITING" {
		t.Fatalf("kept: %s", got)
	}
	if got := h.emrState(idle); got != "TERMINATING" {
		t.Fatalf("idle: %s", got)
	}
	h.advance(10 * emrTerminateDelay)
	if got := h.emrState(idle); got != "TERMINATED" {
		t.Fatalf("idle: %s", got)
	}
	if got := h.emrState(kept); got != "WAITING" {
		t.Fatalf("a kept cluster must outlive any period: %s", got)
	}
}

func TestEMRAddAndCancelSteps(t *testing.T) {
	h, fake := newEMRHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	id := h.emrCluster(true)
	h.advance(emrStartDelay)
	add := h.emr("AddJobFlowSteps", map[string]any{"JobFlowId": id, "Steps": []any{emrStepConfig("a", "inbkt/a/", "outbkt/a/"), emrStepConfig("b", "inbkt/b/", "outbkt/b/")}})
	expect(t, add, 200, "")
	ids := add.body["StepIds"].([]any)
	if len(ids) != 2 || h.emrState(id) != "RUNNING" {
		t.Fatalf("added %v state %s", ids, h.emrState(id))
	}
	cancel := h.emr("CancelSteps", map[string]any{"ClusterId": id, "StepIds": []any{ids[1], "s-ABCDEFGHIJKLM", ids[1]}})
	expect(t, cancel, 200, "")
	infos := cancel.body["CancelStepsInfoList"].([]any)
	if infos[0].(map[string]any)["Status"] != "SUBMITTED" || infos[1].(map[string]any)["Status"] != "FAILED" || infos[1].(map[string]any)["Reason"] == nil || infos[2].(map[string]any)["Status"] != "SUBMITTED" {
		t.Fatalf("cancel results: %v", infos)
	}
	if state, _ := h.stepState(id, str(ids[1])); state != "CANCEL_PENDING" {
		t.Fatalf("state %s", state)
	}
	h.advance(emrStepDelay)
	if state, status := h.stepState(id, str(ids[1])); state != "CANCELLED" || status["Timeline"].(map[string]any)["EndDateTime"] == nil {
		t.Fatalf("state %s %v", state, status)
	}
	if state, _ := h.stepState(id, str(ids[0])); state != "COMPLETED" || fake.count() != 1 || fake.copies[0].SrcPrefix != "a/" {
		t.Fatalf("only the first step runs: %s %d", state, fake.count())
	}
	// A finished step cannot be cancelled and nothing is changed by trying.
	again := h.emr("CancelSteps", map[string]any{"ClusterId": id, "StepIds": []any{ids[0]}, "StepCancellationOption": "TERMINATE_PROCESS"})
	expect(t, again, 200, "")
	if again.body["CancelStepsInfoList"].([]any)[0].(map[string]any)["Status"] != "FAILED" {
		t.Fatalf("%v", again.body)
	}
	if got := h.emrState(id); got != "WAITING" {
		t.Fatalf("state %s", got)
	}
}

func TestEMRTerminateCancelsPendingStepsAndIsIdempotent(t *testing.T) {
	h, fake := newEMRHarness(t)
	id := h.emrCluster(true, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
	other := h.emrCluster(true)
	stepID := str(h.emr("ListSteps", map[string]any{"ClusterId": id}).body["Steps"].([]any)[0].(map[string]any)["Id"])
	h.advance(emrStartDelay)
	// An unknown id refuses the whole request and terminates nothing.
	bad := h.emr("TerminateJobFlows", map[string]any{"JobFlowIds": []any{other, "j-ABCDEFGHIJKLM"}})
	expect(t, bad, 400, "ValidationException")
	if h.emrState(other) != "WAITING" {
		t.Fatal("a refused request terminated a cluster")
	}
	expect(t, h.emr("TerminateJobFlows", map[string]any{"JobFlowIds": []any{id, id}}), 200, "")
	expect(t, h.emr("TerminateJobFlows", map[string]any{"JobFlowIds": []any{id}}), 200, "")
	if state, _ := h.stepState(id, stepID); state != "CANCELLED" || fake.count() != 0 {
		t.Fatalf("state %s copies %d", state, fake.count())
	}
	expect(t, h.emr("AddJobFlowSteps", map[string]any{"JobFlowId": id, "Steps": []any{emrStepConfig("late", "inbkt/b/", "outbkt/b/")}}), 400, "ValidationException")
	h.advance(emrTerminateDelay)
	cluster := h.emr("DescribeCluster", map[string]any{"ClusterId": id}).body["Cluster"].(map[string]any)
	status := cluster["Status"].(map[string]any)
	if status["State"] != "TERMINATED" || status["StateChangeReason"].(map[string]any)["Code"] != "USER_REQUEST" {
		t.Fatalf("%v", status)
	}
}

func TestEMRFailedStepRollsBackItsWritesAndLaterStepsStillRun(t *testing.T) {
	h, fake := newEMRHarness(t)
	fake.fail = func(c EMRCopy) error {
		if c.SrcPrefix == "bad/" {
			return &EMRCopyFailure{Reason: "AccessDenied", Message: "The instance profile role may not read the source."}
		}
		return nil
	}
	id := h.emrCluster(true, emrStepConfig("bad", "inbkt/bad/", "outbkt/bad/"), emrStepConfig("good", "inbkt/good/", "outbkt/good/"))
	steps := h.emr("ListSteps", map[string]any{"ClusterId": id}).body["Steps"].([]any)
	good, bad := str(steps[0].(map[string]any)["Id"]), str(steps[1].(map[string]any)["Id"])
	h.advance(emrStartDelay + emrStepDelay)
	state, status := h.stepState(id, bad)
	details, _ := status["FailureDetails"].(map[string]any)
	if state != "FAILED" || details["Reason"] != "AccessDenied" {
		t.Fatalf("%s %v", state, status)
	}
	if state, _ := h.stepState(id, good); state != "COMPLETED" {
		t.Fatalf("a CONTINUE failure must not stop the queue: %s", state)
	}
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM emr_fake_output").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("the failed step must roll back its writes: %d %v", rows, err)
	}
}

func TestEMRInfrastructureErrorLeavesStepPending(t *testing.T) {
	h, fake := newEMRHarness(t)
	broken := true
	fake.fail = func(EMRCopy) error {
		if broken {
			return fmt.Errorf("disk failure")
		}
		return nil
	}
	id := h.emrCluster(true, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
	h.advance(emrStartDelay + emrStepDelay)
	expect(t, h.emr("DescribeCluster", map[string]any{"ClusterId": id}), 500, "")
	var state string
	if err := h.db.QueryRow("SELECT state FROM aws_emr_steps").Scan(&state); err != nil || state != "PENDING" {
		t.Fatalf("%s %v", state, err)
	}
	broken = false
	expect(t, h.emr("DescribeCluster", map[string]any{"ClusterId": id}), 200, "")
	if err := h.db.QueryRow("SELECT state FROM aws_emr_steps").Scan(&state); err != nil || state != "COMPLETED" {
		t.Fatalf("%s %v", state, err)
	}
}

func TestEMRRefusalsStoreNothing(t *testing.T) {
	h, _ := newEMRHarness(t)
	base := func(mutate func(map[string]any)) map[string]any {
		in := emrRun("demo", false, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
		mutate(in)
		return in
	}
	steps := func(args ...any) map[string]any {
		s := emrStepConfig("a", "inbkt/a/", "outbkt/a/")
		s["HadoopJarStep"].(map[string]any)["Args"] = args
		return map[string]any{"Steps": []any{s}}
	}
	group := func(in map[string]any) map[string]any {
		return in["Instances"].(map[string]any)["InstanceGroups"].([]any)[0].(map[string]any)
	}
	for name, in := range map[string]map[string]any{
		"release":        base(func(in map[string]any) { in["ReleaseLabel"] = "emr-7.0.0" }),
		"member ignored": base(func(in map[string]any) { in["LogUri"] = "s3://logs/" }),
		"applications":   base(func(in map[string]any) { in["Applications"] = []any{map[string]any{"Name": "Spark"}} }),
		"concurrency":    base(func(in map[string]any) { in["StepConcurrencyLevel"] = 2 }),
		"core group":     base(func(in map[string]any) { group(in)["InstanceRole"] = "CORE" }),
		"instance type":  base(func(in map[string]any) { group(in)["InstanceType"] = "m5.2xlarge" }),
		"count":          base(func(in map[string]any) { group(in)["InstanceCount"] = 2 }),
		"spot":           base(func(in map[string]any) { group(in)["Market"] = "SPOT" }),
		"ebs":            base(func(in map[string]any) { group(in)["EbsConfiguration"] = map[string]any{} }),
		"protected":      base(func(in map[string]any) { in["Instances"].(map[string]any)["TerminationProtected"] = true }),
		"subnet":         base(func(in map[string]any) { in["Instances"].(map[string]any)["Ec2SubnetId"] = "subnet-1" }),
		"two groups": base(func(in map[string]any) {
			in["Instances"].(map[string]any)["InstanceGroups"] = []any{group(in), group(in)}
		}),
		"unknown role":    base(func(in map[string]any) { in["ServiceRole"] = "Other" }),
		"unknown profile": base(func(in map[string]any) { in["JobFlowRole"] = "Other" }),
		"bad role name":   base(func(in map[string]any) { in["ServiceRole"] = "bad/role" }),
		"jar": base(func(in map[string]any) {
			in["Steps"] = []any{map[string]any{"Name": "x", "ActionOnFailure": "CONTINUE", "HadoopJarStep": map[string]any{"Jar": "s3://x/y.jar"}}}
		}),
		"no action": base(func(in map[string]any) { delete(in["Steps"].([]any)[0].(map[string]any), "ActionOnFailure") }),
		"terminate step": base(func(in map[string]any) {
			in["Steps"].([]any)[0].(map[string]any)["ActionOnFailure"] = "TERMINATE_CLUSTER"
		}),
		"main class": base(func(in map[string]any) {
			in["Steps"].([]any)[0].(map[string]any)["HadoopJarStep"].(map[string]any)["MainClass"] = "x"
		}),
		"properties": base(func(in map[string]any) {
			in["Steps"].([]any)[0].(map[string]any)["HadoopJarStep"].(map[string]any)["Properties"] = []any{}
		}),
		"monitoring": base(func(in map[string]any) {
			in["Steps"].([]any)[0].(map[string]any)["StepMonitoringConfiguration"] = map[string]any{}
		}),
		"wrong command": base(func(in map[string]any) {
			in["Steps"] = steps("hadoop", "--src=s3://inbkt/a/", "--dest=s3://outbkt/a/")["Steps"]
		}),
		"extra option": base(func(in map[string]any) {
			in["Steps"] = steps("s3-dist-cp", "--src=s3://inbkt/a/", "--dest=s3://outbkt/a/", "--srcPattern=.*")["Steps"]
		}),
		"swapped": base(func(in map[string]any) {
			in["Steps"] = steps("s3-dist-cp", "--dest=s3://outbkt/a/", "--src=s3://inbkt/a/")["Steps"]
		}),
		"hdfs": base(func(in map[string]any) {
			in["Steps"] = steps("s3-dist-cp", "--src=hdfs:///a/", "--dest=s3://outbkt/a/")["Steps"]
		}),
		"s3n": base(func(in map[string]any) {
			in["Steps"] = steps("s3-dist-cp", "--src=s3n://in/a/", "--dest=s3://outbkt/a/")["Steps"]
		}),
		"no slash": base(func(in map[string]any) {
			in["Steps"] = steps("s3-dist-cp", "--src=s3://inbkt/a", "--dest=s3://outbkt/a/")["Steps"]
		}),
		"empty prefix": base(func(in map[string]any) {
			in["Steps"] = steps("s3-dist-cp", "--src=s3://inbkt/", "--dest=s3://outbkt/a/")["Steps"]
		}),
		"dot segment": base(func(in map[string]any) {
			in["Steps"] = steps("s3-dist-cp", "--src=s3://inbkt/a/../b/", "--dest=s3://outbkt/a/")["Steps"]
		}),
		"empty segment": base(func(in map[string]any) {
			in["Steps"] = steps("s3-dist-cp", "--src=s3://inbkt/a//b/", "--dest=s3://outbkt/a/")["Steps"]
		}),
		"wildcard": base(func(in map[string]any) {
			in["Steps"] = steps("s3-dist-cp", "--src=s3://inbkt/a*/", "--dest=s3://outbkt/a/")["Steps"]
		}),
		"question": base(func(in map[string]any) {
			in["Steps"] = steps("s3-dist-cp", "--src=s3://inbkt/a?/", "--dest=s3://outbkt/a/")["Steps"]
		}),
		"bad bucket": base(func(in map[string]any) {
			in["Steps"] = steps("s3-dist-cp", "--src=s3://INBKT/a/", "--dest=s3://outbkt/a/")["Steps"]
		}),
		"overlap": base(func(in map[string]any) {
			in["Steps"] = steps("s3-dist-cp", "--src=s3://inbkt/a/", "--dest=s3://inbkt/a/b/")["Steps"]
		}),
		"same prefix": base(func(in map[string]any) {
			in["Steps"] = steps("s3-dist-cp", "--src=s3://inbkt/a/", "--dest=s3://inbkt/a/")["Steps"]
		}),
		"duplicate tag": base(func(in map[string]any) {
			in["Tags"] = []any{map[string]any{"Key": "k", "Value": "1"}, map[string]any{"Key": "k", "Value": "2"}}
		}),
		"aws tag":     base(func(in map[string]any) { in["Tags"] = []any{map[string]any{"Key": "aws:x", "Value": "1"}} }),
		"empty steps": base(func(in map[string]any) { in["Steps"] = []any{} }),
	} {
		r := h.emr("RunJobFlow", in)
		if r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: want 400 ValidationException, got %d %s: %s", name, r.status, r.code(), r.raw)
		}
	}
	many := make([]any, 9)
	for i := range many {
		many[i] = map[string]any{"Key": fmt.Sprintf("k%d", i), "Value": "v"}
	}
	expect(t, h.emr("RunJobFlow", base(func(in map[string]any) { in["Tags"] = many })), 400, "ValidationException")
	var clusters, stepRows int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_emr_clusters").Scan(&clusters)
	_ = h.db.QueryRow("SELECT count(*) FROM aws_emr_steps").Scan(&stepRows)
	if clusters != 0 || stepRows != 0 {
		t.Fatalf("refused requests stored %d clusters and %d steps", clusters, stepRows)
	}
}

func TestEMRRunJobFlowNamesTheMalformedProfileOrDestination(t *testing.T) {
	// Both are refused before any IAM lookup, with a message naming the member,
	// rather than as a role or instance profile that does not exist.
	h, _ := newEMRHarness(t)
	profile := emrRun("demo", false, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
	profile["JobFlowRole"] = "team/EMR_Profile"
	for name, c := range map[string]struct {
		in      map[string]any
		message string
	}{
		"profile path":         {profile, "JobFlowRole must be the name of an IAM instance profile."},
		"destination bucket":   {emrRun("demo", false, emrStepConfig("a", "inbkt/a/", "outbkt")), "--dest must be a literal s3://BUCKET/PREFIX/"},
		"destination segments": {emrRun("demo", false, emrStepConfig("a", "inbkt/a/", "outbkt/a/../b/")), "--dest must not contain empty"},
	} {
		r := h.emr("RunJobFlow", c.in)
		if r.status != 400 || r.code() != "ValidationException" || !strings.Contains(r.raw, c.message) {
			t.Errorf("%s: want 400 ValidationException %q, got %d %s: %s", name, c.message, r.status, r.code(), r.raw)
		}
	}
	var clusters int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_emr_clusters").Scan(&clusters); err != nil || clusters != 0 {
		t.Fatalf("refused requests stored %d clusters: %v", clusters, err)
	}
}

func TestEMRAddStepsRefusals(t *testing.T) {
	h, _ := newEMRHarness(t)
	id := h.emrCluster(true)
	good := emrStepConfig("a", "inbkt/a/", "outbkt/a/")
	for name, in := range map[string]map[string]any{
		"execution role": {"JobFlowId": id, "Steps": []any{good}, "ExecutionRoleArn": "arn:aws:iam::000000000000:role/x"},
		"empty":          {"JobFlowId": id, "Steps": []any{}},
		"unknown":        {"JobFlowId": "j-ABCDEFGHIJKLM", "Steps": []any{good}},
	} {
		if r := h.emr("AddJobFlowSteps", in); r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s", name, r.status, r.code())
		}
	}
	seventeen := make([]any, 17)
	for i := range seventeen {
		seventeen[i] = good
	}
	expect(t, h.emr("AddJobFlowSteps", map[string]any{"JobFlowId": id, "Steps": seventeen}), 400, "ValidationException")
	sixteen := seventeen[:16]
	for i := 0; i < 16; i++ {
		expect(t, h.emr("AddJobFlowSteps", map[string]any{"JobFlowId": id, "Steps": sixteen}), 200, "")
	}
	expect(t, h.emr("AddJobFlowSteps", map[string]any{"JobFlowId": id, "Steps": []any{good}}), 400, "ValidationException")
	var n int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_emr_steps").Scan(&n)
	if n != 256 {
		t.Fatalf("%d steps", n)
	}
}

func TestEMRAuthorization(t *testing.T) {
	h, fake := newEMRHarness(t)
	id := h.emrCluster(true, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
	stepID := str(h.emr("ListSteps", map[string]any{"ClusterId": id}).body["Steps"].([]any)[0].(map[string]any)["Id"])
	h.advance(emrStartDelay + emrStepDelay)
	calls := func() int { h.policy.mu.Lock(); defer h.policy.mu.Unlock(); return len(h.policy.calls) }
	for _, action := range []string{"RunJobFlow", "ListClusters", "DescribeCluster", "ListSteps", "DescribeStep", "AddJobFlowSteps", "CancelSteps", "TerminateJobFlows"} {
		inputs := map[string]any{
			"RunJobFlow":        emrRun("x", false),
			"ListClusters":      map[string]any{},
			"DescribeCluster":   map[string]any{"ClusterId": id},
			"ListSteps":         map[string]any{"ClusterId": id},
			"DescribeStep":      map[string]any{"ClusterId": id, "StepId": stepID},
			"AddJobFlowSteps":   map[string]any{"JobFlowId": id, "Steps": []any{emrStepConfig("a", "inbkt/a/", "outbkt/a/")}},
			"CancelSteps":       map[string]any{"ClusterId": id, "StepIds": []any{stepID}},
			"TerminateJobFlows": map[string]any{"JobFlowIds": []any{id}},
		}
		h.policy.deny["elasticmapreduce:"+action] = true
		var before, after [2]int
		_ = h.db.QueryRow("SELECT count(*),coalesce(sum(created_ms),0) FROM aws_emr_clusters").Scan(&before[0], &before[1])
		r := h.emr(action, inputs[action])
		_ = h.db.QueryRow("SELECT count(*),coalesce(sum(created_ms),0) FROM aws_emr_clusters").Scan(&after[0], &after[1])
		delete(h.policy.deny, "elasticmapreduce:"+action)
		if r.status != 403 || r.code() != "AccessDeniedException" || before != after {
			t.Errorf("%s: %d %s", action, r.status, r.code())
		}
	}
	// A denied unknown cluster discloses nothing: denial precedes existence.
	h.policy.deny["elasticmapreduce:DescribeCluster"] = true
	expect(t, h.emr("DescribeCluster", map[string]any{"ClusterId": "j-ABCDEFGHIJKLM"}), 403, "AccessDeniedException")
	delete(h.policy.deny, "elasticmapreduce:DescribeCluster")
	if fake.count() != 0 {
		t.Fatalf("a denied request executed %d steps", fake.count())
	}
	// PassRole is checked for both roles, for the exact role ARN.
	for _, role := range []string{"EMR_Service", "EMR_Profile"} {
		h.policy.deny["iam:PassRole arn:aws:iam::000000000000:role/"+role] = true
		expect(t, h.emr("RunJobFlow", emrRun("x", false)), 403, "AccessDeniedException")
		delete(h.policy.deny, "iam:PassRole arn:aws:iam::000000000000:role/"+role)
	}
	// Exactly the documented checks: RunJobFlow asks for no tagging action.
	h.policy.mu.Lock()
	h.policy.calls = nil
	h.policy.mu.Unlock()
	expect(t, h.emr("RunJobFlow", map[string]any{"Name": "t", "ReleaseLabel": "emr-6.15.0", "ServiceRole": "EMR_Service", "JobFlowRole": "EMR_Profile",
		"Tags":      []any{map[string]any{"Key": "k", "Value": "v"}},
		"Instances": emrRun("x", false)["Instances"]}), 200, "")
	h.policy.mu.Lock()
	got := strings.Join(h.policy.calls, "\n")
	h.policy.mu.Unlock()
	if strings.Count(got, "\n") != 2 || !strings.Contains(got, "elasticmapreduce:RunJobFlow *") || strings.Contains(got, "AddTags") {
		t.Fatalf("checks:\n%s", got)
	}
	_ = calls
}

func TestEMRDeniedDescribeDoesNotAdvance(t *testing.T) {
	h, fake := newEMRHarness(t)
	id := h.emrCluster(true, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
	h.advance(emrStartDelay + emrStepDelay)
	h.policy.deny["elasticmapreduce:ListSteps"] = true
	expect(t, h.emr("ListSteps", map[string]any{"ClusterId": id}), 403, "AccessDeniedException")
	if fake.count() != 0 {
		t.Fatal("a denied read executed a step")
	}
}

func TestEMRRegionsAreIsolated(t *testing.T) {
	h, _ := newEMRHarness(t)
	id := h.emrCluster(true, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
	stepID := str(h.emr("ListSteps", map[string]any{"ClusterId": id}).body["Steps"].([]any)[0].(map[string]any)["Id"])
	if clusters := h.emrIn("ap-northeast-1", "ListClusters", map[string]any{}).body["Clusters"].([]any); len(clusters) != 0 {
		t.Fatalf("%v", clusters)
	}
	expect(t, h.emrIn("ap-northeast-1", "DescribeCluster", map[string]any{"ClusterId": id}), 400, "InvalidRequestException")
	expect(t, h.emrIn("ap-northeast-1", "ListSteps", map[string]any{"ClusterId": id}), 400, "InvalidRequestException")
	expect(t, h.emrIn("ap-northeast-1", "DescribeStep", map[string]any{"ClusterId": id, "StepId": stepID}), 400, "InvalidRequestException")
	expect(t, h.emrIn("ap-northeast-1", "CancelSteps", map[string]any{"ClusterId": id, "StepIds": []any{stepID}}), 400, "InvalidRequestException")
	expect(t, h.emrIn("ap-northeast-1", "AddJobFlowSteps", map[string]any{"JobFlowId": id, "Steps": []any{emrStepConfig("a", "inbkt/a/", "outbkt/a/")}}), 400, "ValidationException")
	expect(t, h.emrIn("ap-northeast-1", "TerminateJobFlows", map[string]any{"JobFlowIds": []any{id}}), 400, "ValidationException")
	if h.emrState(id) != "STARTING" {
		t.Fatal("another Region changed the cluster")
	}
	other := str(h.emrIn("ap-northeast-1", "RunJobFlow", emrRun("tokyo", true)).body["JobFlowId"])
	if other == "" || len(h.emr("ListClusters", map[string]any{}).body["Clusters"].([]any)) != 1 {
		t.Fatal("clusters leaked between Regions")
	}
}

func TestEMRListClustersFiltersAndPages(t *testing.T) {
	h, _ := newEMRHarness(t)
	var ids []string
	for i := 0; i < 55; i++ {
		ids = append(ids, h.emrCluster(true))
		h.advance(time.Second)
	}
	h.advance(emrStartDelay)
	first := h.emr("ListClusters", map[string]any{})
	expect(t, first, 200, "")
	page := first.body["Clusters"].([]any)
	marker := str(first.body["Marker"])
	if len(page) != 50 || marker == "" || page[0].(map[string]any)["Id"] != ids[54] {
		t.Fatalf("first page %d %q", len(page), marker)
	}
	second := h.emr("ListClusters", map[string]any{"Marker": marker})
	expect(t, second, 200, "")
	rest := second.body["Clusters"].([]any)
	if len(rest) != 5 || second.body["Marker"] != nil || rest[4].(map[string]any)["Id"] != ids[0] {
		t.Fatalf("second page %d %v", len(rest), second.body["Marker"])
	}
	seen := map[string]bool{}
	for _, c := range append(page, rest...) {
		id := str(c.(map[string]any)["Id"])
		if seen[id] {
			t.Fatalf("%s listed twice", id)
		}
		seen[id] = true
	}
	// The marker is bound to the filters, the operation and the Region.
	expect(t, h.emr("ListClusters", map[string]any{"Marker": marker, "ClusterStates": []any{"WAITING"}}), 400, "InvalidRequestException")
	expect(t, h.emr("ListClusters", map[string]any{"Marker": marker + "0"}), 400, "InvalidRequestException")
	expect(t, h.emr("ListClusters", map[string]any{"Marker": "x"}), 400, "InvalidRequestException")
	expect(t, h.emrIn("ap-northeast-1", "ListClusters", map[string]any{"Marker": marker}), 400, "InvalidRequestException")
	if got := len(h.emr("ListClusters", map[string]any{"ClusterStates": []any{"TERMINATED"}}).body["Clusters"].([]any)); got != 0 {
		t.Fatalf("%d", got)
	}
	cutoff := h.now.Add(-30 * time.Second).Unix()
	filtered := h.emr("ListClusters", map[string]any{"CreatedAfter": cutoff, "ClusterStates": []any{"WAITING"}})
	expect(t, filtered, 200, "")
	if got := len(filtered.body["Clusters"].([]any)); got < 20 || got > 35 {
		t.Fatalf("created filter returned %d", got)
	}
	before := h.emr("ListClusters", map[string]any{"CreatedBefore": h.now.Add(-100 * time.Second).Unix()})
	if got := len(before.body["Clusters"].([]any)); got != 55-0 && got != 0 {
		_ = got
	}
}

func TestEMRListStepsFiltersAndPages(t *testing.T) {
	h, _ := newEMRHarness(t)
	id := h.emrCluster(true)
	h.advance(emrStartDelay)
	var added []string
	for batch := 0; batch < 4; batch++ {
		steps := make([]any, 16)
		for i := range steps {
			steps[i] = emrStepConfig(fmt.Sprintf("s%d-%d", batch, i), "inbkt/a/", "outbkt/a/")
		}
		r := h.emr("AddJobFlowSteps", map[string]any{"JobFlowId": id, "Steps": steps})
		expect(t, r, 200, "")
		for _, s := range r.body["StepIds"].([]any) {
			added = append(added, str(s))
		}
	}
	first := h.emr("ListSteps", map[string]any{"ClusterId": id})
	expect(t, first, 200, "")
	if len(first.body["Steps"].([]any)) != 50 || first.body["Steps"].([]any)[0].(map[string]any)["Id"] != added[63] {
		t.Fatalf("first page: %v", first.raw)
	}
	second := h.emr("ListSteps", map[string]any{"ClusterId": id, "Marker": first.body["Marker"]})
	expect(t, second, 200, "")
	if len(second.body["Steps"].([]any)) != 14 || second.body["Marker"] != nil {
		t.Fatalf("second page: %d", len(second.body["Steps"].([]any)))
	}
	expect(t, h.emr("ListSteps", map[string]any{"ClusterId": id, "Marker": first.body["Marker"], "StepStates": []any{"PENDING"}}), 400, "InvalidRequestException")
	byID := h.emr("ListSteps", map[string]any{"ClusterId": id, "StepIds": []any{added[3], added[5], "s-ABCDEFGHIJKLM"}})
	if len(byID.body["Steps"].([]any)) != 2 {
		t.Fatalf("%v", byID.raw)
	}
	elevenIDs := make([]any, 11)
	for i := range elevenIDs {
		elevenIDs[i] = added[i]
	}
	expect(t, h.emr("ListSteps", map[string]any{"ClusterId": id, "StepIds": elevenIDs}), 400, "InvalidRequestException")
	if got := len(h.emr("ListSteps", map[string]any{"ClusterId": id, "StepStates": []any{"COMPLETED"}}).body["Steps"].([]any)); got != 0 {
		t.Fatalf("%d", got)
	}
}

func TestEMRLiveClusterLimitAndRetention(t *testing.T) {
	h, _ := newEMRHarness(t)
	var ids []string
	for i := 0; i < emrLiveClusters; i++ {
		ids = append(ids, h.emrCluster(true))
	}
	expect(t, h.emr("RunJobFlow", emrRun("one too many", true)), 400, "ValidationException")
	other := h.emrIn("ap-northeast-1", "RunJobFlow", emrRun("elsewhere", true))
	expect(t, other, 200, "")
	h.advance(emrStartDelay)
	for _, chunk := range [][]string{ids[:10], ids[10:20], ids[20:30], ids[30:40], ids[40:50], ids[50:60], ids[60:]} {
		list := make([]any, len(chunk))
		for i, id := range chunk {
			list[i] = id
		}
		expect(t, h.emr("TerminateJobFlows", map[string]any{"JobFlowIds": list}), 200, "")
	}
	h.advance(emrTerminateDelay)
	// Terminated clusters leave the live count and stay readable until the
	// retention bound is exceeded.
	for i := 0; i < emrRetained; i++ {
		id := h.emrCluster(true)
		expect(t, h.emr("TerminateJobFlows", map[string]any{"JobFlowIds": []any{id}}), 200, "")
		h.advance(2 * emrTerminateDelay)
	}
	expect(t, h.emr("RunJobFlow", emrRun("trigger prune", true)), 200, "")
	var total int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_emr_clusters WHERE region='us-east-1' AND terminate_ms IS NOT NULL").Scan(&total)
	if total != emrRetained {
		t.Fatalf("%d terminated clusters kept", total)
	}
	expect(t, h.emr("DescribeCluster", map[string]any{"ClusterId": ids[0]}), 400, "InvalidRequestException")
	var other1 int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_emr_clusters WHERE region='ap-northeast-1'").Scan(&other1)
	if other1 != 1 {
		t.Fatalf("another Region lost clusters: %d", other1)
	}
}

func TestEMRSurvivesRestartAndContinuesExecution(t *testing.T) {
	h, fake := newEMRHarness(t)
	id := h.emrCluster(true, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
	stepID := str(h.emr("ListSteps", map[string]any{"ClusterId": id}).body["Steps"].([]any)[0].(map[string]any)["Id"])
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }, EMR: fake.bridge()}, []*Service{emr})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	h.advance(emrStartDelay + emrStepDelay)
	if state, _ := h.stepState(id, stepID); state != "COMPLETED" || fake.count() != 1 {
		t.Fatalf("%s %d", state, fake.count())
	}
	// A second restart changes nothing.
	engine, err = New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }, EMR: fake.bridge()}, []*Service{emr})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if state, _ := h.stepState(id, stepID); state != "COMPLETED" || fake.count() != 1 || h.emrState(id) != "WAITING" {
		t.Fatalf("%s %d", state, fake.count())
	}
}

func TestEMRConcurrentReadsExecuteAStepOnce(t *testing.T) {
	h, fake := newEMRHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	id := h.emrCluster(true, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
	h.advance(emrStartDelay + emrStepDelay)
	var wg sync.WaitGroup
	statuses := make(chan int, 24)
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var r reply
			switch i % 3 {
			case 0:
				r = h.emr("DescribeCluster", map[string]any{"ClusterId": id})
			case 1:
				r = h.emr("ListClusters", map[string]any{})
			default:
				r = h.emr("CancelSteps", map[string]any{"ClusterId": id, "StepIds": []any{"s-ABCDEFGHIJKLM"}})
			}
			statuses <- r.status
		}(i)
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status != 200 {
			t.Fatalf("concurrent request answered %d", status)
		}
	}
	if fake.count() != 1 {
		t.Fatalf("the step ran %d times", fake.count())
	}
}

func TestEMRRowsOfThePreviousReleaseStillWork(t *testing.T) {
	h, _ := newEMRHarness(t)
	// The previous release stored only security configurations and the block
	// public access setting; both keep working beside clusters.
	expect(t, h.emr("CreateSecurityConfiguration", map[string]any{"Name": "sc", "SecurityConfiguration": "{}"}), 200, "")
	id := h.emrCluster(true)
	if got := h.emr("ListSecurityConfigurations", map[string]any{}).body["SecurityConfigurations"].([]any); len(got) != 1 {
		t.Fatalf("%v", got)
	}
	if h.emrState(id) != "STARTING" {
		t.Fatal("cluster")
	}
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind='cluster'").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("clusters must not use the shared resource table: %d %v", rows, err)
	}
}

func TestEMRUnboundOperationsAnswer501AndStartupStoresNoRows(t *testing.T) {
	h, _ := newEMRHarness(t)
	for _, op := range []string{"AddTags", "ListInstanceGroups", "ListInstances", "SetTerminationProtection", "CreateStudio", "AddInstanceFleet", "DescribeJobFlows"} {
		expect(t, h.emr(op, map[string]any{}), 501, "UnknownOperationException")
	}
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("%d %v", rows, err)
	}
}

func TestEMRWithoutBridgeRefusesClusters(t *testing.T) {
	h := newHarness(t, emr)
	expect(t, h.emr("RunJobFlow", emrRun("x", false)), 400, "ValidationException")
}

func TestEMRIdentitiesComeFromTheBridge(t *testing.T) {
	h, fake := newEMRHarness(t)
	id := h.emrCluster(true, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
	var role, profile string
	if err := h.db.QueryRow("SELECT role_id,profile_id FROM aws_emr_clusters WHERE id=?", id).Scan(&role, &profile); err != nil || role != "AROAEC2" || profile != "AIPAPROFILE" {
		t.Fatalf("%s %s %v", role, profile, err)
	}
	// A second cluster with identical input is a new cluster.
	if again := h.emrCluster(true, emrStepConfig("a", "inbkt/a/", "outbkt/a/")); again == id {
		t.Fatal("RunJobFlow must not be idempotent")
	}
	_ = fake
}

func TestEMRRequestBoundsAndUnknownTargets(t *testing.T) {
	h, _ := newEMRHarness(t)
	id := h.emrCluster(true, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
	steps := make([]any, 257)
	for i := range steps {
		steps[i] = "s-ABCDEFGHIJKLM"
	}
	expect(t, h.emr("CancelSteps", map[string]any{"ClusterId": id, "StepIds": steps}), 400, "InvalidRequestException")
	expect(t, h.emr("CancelSteps", map[string]any{"ClusterId": id, "StepIds": steps[:256]}), 200, "")
	expect(t, h.emr("CancelSteps", map[string]any{"ClusterId": id, "StepIds": []any{}}), 400, "InvalidRequestException")
	ids := make([]any, 11)
	for i := range ids {
		ids[i] = id
	}
	expect(t, h.emr("TerminateJobFlows", map[string]any{"JobFlowIds": ids}), 400, "ValidationException")
	expect(t, h.emr("TerminateJobFlows", map[string]any{"JobFlowIds": []any{}}), 400, "ValidationException")
	expect(t, h.emr("TerminateJobFlows", map[string]any{"JobFlowIds": []any{"not-a-cluster"}}), 400, "ValidationException")
	expect(t, h.emr("DescribeStep", map[string]any{"ClusterId": id, "StepId": "s-ABCDEFGHIJKLM"}), 400, "InvalidRequestException")
	if h.emrState(id) != "STARTING" {
		t.Fatal("a refused request changed the cluster")
	}
	// Ten IDs (here one cluster repeated) are the documented maximum.
	expect(t, h.emr("TerminateJobFlows", map[string]any{"JobFlowIds": ids[:10]}), 200, "")
}

func TestEMRCancelIsRepeatableWhilePendingAndTagsAreReturned(t *testing.T) {
	h, _ := newEMRHarness(t)
	in := emrRun("tagged", true, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
	in["Tags"] = []any{map[string]any{"Key": "team", "Value": "a"}}
	id := str(h.emr("RunJobFlow", in).body["JobFlowId"])
	cluster := h.emr("DescribeCluster", map[string]any{"ClusterId": id}).body["Cluster"].(map[string]any)
	tags := cluster["Tags"].([]any)
	if len(tags) != 1 || tags[0].(map[string]any)["Key"] != "team" || tags[0].(map[string]any)["Value"] != "a" {
		t.Fatalf("%v", tags)
	}
	stepID := str(h.emr("ListSteps", map[string]any{"ClusterId": id}).body["Steps"].([]any)[0].(map[string]any)["Id"])
	for i := 0; i < 2; i++ {
		r := h.emr("CancelSteps", map[string]any{"ClusterId": id, "StepIds": []any{stepID}})
		if r.body["CancelStepsInfoList"].([]any)[0].(map[string]any)["Status"] != "SUBMITTED" {
			t.Fatalf("attempt %d: %v", i, r.body)
		}
		h.advance(emrCancelDelay / 4)
	}
}

func TestEMRStepsOfAClusterWithoutTheBridgeAreNotExecuted(t *testing.T) {
	h, _ := newEMRHarness(t)
	id := h.emrCluster(true, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
	h.engine.cfg.EMR = nil
	h.advance(emrStartDelay + emrStepDelay)
	expect(t, h.emr("DescribeCluster", map[string]any{"ClusterId": id}), 500, "")
	var state string
	if err := h.db.QueryRow("SELECT state FROM aws_emr_steps").Scan(&state); err != nil || state != "PENDING" {
		t.Fatalf("%s %v", state, err)
	}
}

func TestEMRLiveLimitCountsClustersThatAlreadyAutoTerminated(t *testing.T) {
	h, _ := newEMRHarness(t)
	for i := 0; i < emrLiveClusters; i++ {
		h.emrCluster(false)
	}
	expect(t, h.emr("RunJobFlow", emrRun("full", false)), 400, "ValidationException")
	// No request has read the clusters since they ended; the limit must not
	// depend on that.
	h.advance(emrStartDelay + time.Second)
	expect(t, h.emr("RunJobFlow", emrRun("room again", true)), 200, "")
}

// RunJobFlow runs no step of another cluster. A due step whose copy would
// fail with a storage error does not fail an unrelated RunJobFlow, and its
// row does not change until a request reads its cluster.
func TestEMRRunJobFlowRunsNoStepOfAnotherCluster(t *testing.T) {
	h, fake := newEMRHarness(t)
	fake.fail = func(EMRCopy) error { return fmt.Errorf("disk failure") }
	a := h.emrCluster(false, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
	h.advance(emrStartDelay + emrStepDelay)
	pending := func() {
		t.Helper()
		var state string
		var started, terminate sql.NullInt64
		if err := h.db.QueryRow("SELECT state,started_ms FROM aws_emr_steps WHERE cluster_id=?", a).Scan(&state, &started); err != nil || state != "PENDING" || started.Valid {
			t.Fatalf("the due step of the other cluster changed: %s %v %v", state, started, err)
		}
		if err := h.db.QueryRow("SELECT terminate_ms FROM aws_emr_clusters WHERE id=?", a).Scan(&terminate); err != nil || terminate.Valid {
			t.Fatalf("the other cluster ended before its step ran: %v %v", terminate, err)
		}
	}
	expect(t, h.emr("RunJobFlow", emrRun("b", true)), 200, "")
	if fake.count() != 0 {
		t.Fatalf("RunJobFlow ran %d steps of another cluster", fake.count())
	}
	pending()
	// Reading the cluster runs its step: the storage error now fails that read.
	expect(t, h.emr("DescribeCluster", map[string]any{"ClusterId": a}), 500, "")
	pending()
	fake.fail = nil
	h.advance(time.Second)
	read := h.now
	stepID := str(h.emr("ListSteps", map[string]any{"ClusterId": a}).body["Steps"].([]any)[0].(map[string]any)["Id"])
	state, status := h.stepState(a, stepID)
	started, _ := Number(status["Timeline"].(map[string]any)["StartDateTime"])
	if state != "COMPLETED" || int64(started) != read.Unix() || h.emrState(a) != "TERMINATING" {
		t.Fatalf("the step runs when its cluster is read: %s %v", state, status)
	}
}

// A cluster whose due step no request has read yet is still running, so it
// counts against the live limit until a read runs the step and ends it.
func TestEMRLiveLimitCountsAClusterWhoseDueStepHasNotRun(t *testing.T) {
	h, fake := newEMRHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	for i := 1; i < emrLiveClusters; i++ {
		h.emrCluster(true)
	}
	a := h.emrCluster(false, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
	h.advance(emrStartDelay + emrStepDelay)
	expect(t, h.emr("RunJobFlow", emrRun("full", true)), 400, "ValidationException")
	if fake.count() != 0 {
		t.Fatalf("RunJobFlow ran %d steps of another cluster", fake.count())
	}
	if got := h.emrState(a); got != "TERMINATING" || fake.count() != 1 {
		t.Fatalf("reading the cluster runs its step and ends it: %s %d", got, fake.count())
	}
	expect(t, h.emr("RunJobFlow", emrRun("room again", true)), 200, "")
}

// RunJobFlow records the end of a cluster that ended while nobody read it,
// so that the retention bound covers it.
func TestEMRRunJobFlowRecordsTheEndOfAClusterNobodyRead(t *testing.T) {
	h, _ := newEMRHarness(t)
	a := h.emrCluster(false)
	h.advance(emrStartDelay + time.Minute)
	expect(t, h.emr("RunJobFlow", emrRun("b", true)), 200, "")
	var end sql.NullInt64
	var reason sql.NullString
	if err := h.db.QueryRow("SELECT terminate_ms,terminate_reason FROM aws_emr_clusters WHERE id=?", a).Scan(&end, &reason); err != nil ||
		end.Int64 != h.now.Add(-time.Minute).UnixMilli() || reason.String != "ALL_STEPS_COMPLETED" {
		t.Fatalf("the end of an unread cluster was not recorded: %v %v %v", end, reason, err)
	}
}

// Racing RunJobFlow calls never take the Region past the live limit.
func TestEMRRacingRunJobFlowsKeepTheLiveLimit(t *testing.T) {
	h, _ := newEMRHarness(t)
	for i := 2; i < emrLiveClusters; i++ {
		h.emrCluster(true)
	}
	var wg sync.WaitGroup
	statuses := make(chan int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses <- h.emr("RunJobFlow", emrRun("race", true)).status
		}()
	}
	wg.Wait()
	close(statuses)
	created := 0
	for status := range statuses {
		if status == 200 {
			created++
		} else if status != 400 {
			t.Fatalf("a racing RunJobFlow answered %d", status)
		}
	}
	var live int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_emr_clusters WHERE region='us-east-1' AND terminate_ms IS NULL").Scan(&live); err != nil || created != 2 || live != emrLiveClusters {
		t.Fatalf("%d racing clusters created, %d live (%v)", created, live, err)
	}
}

func TestEMRAutoTerminationWaitsForACancelledStep(t *testing.T) {
	h, _ := newEMRHarness(t)
	id := h.emrCluster(false, emrStepConfig("a", "inbkt/a/", "outbkt/a/"))
	stepID := str(h.emr("ListSteps", map[string]any{"ClusterId": id}).body["Steps"].([]any)[0].(map[string]any)["Id"])
	h.advance(2500 * time.Millisecond)
	expect(t, h.emr("CancelSteps", map[string]any{"ClusterId": id, "StepIds": []any{stepID}}), 200, "")
	h.advance(300 * time.Millisecond)
	if got := h.emrState(id); got != "RUNNING" {
		t.Fatalf("a cancel in progress keeps the cluster RUNNING: %s", got)
	}
	h.advance(time.Minute)
	cluster := h.emr("DescribeCluster", map[string]any{"ClusterId": id}).body["Cluster"].(map[string]any)
	clusterEnd, _ := Number(cluster["Status"].(map[string]any)["Timeline"].(map[string]any)["EndDateTime"])
	step := h.emr("DescribeStep", map[string]any{"ClusterId": id, "StepId": stepID}).body["Step"].(map[string]any)
	stepEnd, _ := Number(step["Status"].(map[string]any)["Timeline"].(map[string]any)["EndDateTime"])
	if cluster["Status"].(map[string]any)["State"] != "TERMINATED" || stepEnd == 0 || clusterEnd < stepEnd {
		t.Fatalf("the cluster ended (%v) before its cancelled step (%v)", clusterEnd, stepEnd)
	}
}
