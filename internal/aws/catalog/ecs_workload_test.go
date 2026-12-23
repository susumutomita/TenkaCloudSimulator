package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// ecsFixture creates a Fargate cluster and one task definition revision.
func ecsFixture(t *testing.T) (*harness, string) {
	t.Helper()
	h := newHarness(t, ecs)
	h.now = h.now.Add(123 * time.Millisecond)
	expect(t, h.json1("ecs", "CreateCluster", map[string]any{"clusterName": "c1", "capacityProviders": []any{"FARGATE", "FARGATE_SPOT"}}), 200, "")
	r := h.json1("ecs", "RegisterTaskDefinition", revisionInput("web", "example/app:1"))
	expect(t, r, 200, "")
	return h, r.body["taskDefinition"].(map[string]any)["taskDefinitionArn"].(string)
}

var ecsNet = map[string]any{"awsvpcConfiguration": map[string]any{"subnets": []any{"subnet-0123"}}}

func ecsRun(extra map[string]any) map[string]any {
	in := map[string]any{"cluster": "c1", "taskDefinition": "web", "launchType": "FARGATE", "networkConfiguration": ecsNet}
	for k, v := range extra {
		in[k] = v
	}
	return in
}

func ecsTask(t *testing.T, r reply) map[string]any {
	t.Helper()
	expect(t, r, 200, "")
	tasks := r.body["tasks"].([]any)
	if len(tasks) != 1 {
		t.Fatalf("want one task: %s", r.raw)
	}
	return tasks[0].(map[string]any)
}

func ecsDescribe(h *harness, arns ...string) reply {
	return h.json1("ecs", "DescribeTasks", map[string]any{"cluster": "c1", "tasks": arns, "include": []any{"TAGS"}})
}

func TestECSRunTaskFailsToStartAfterProvisioningWindow(t *testing.T) {
	h, tdArn := ecsFixture(t)
	created := h.now
	task := ecsTask(t, h.json1("ecs", "RunTask", ecsRun(map[string]any{"startedBy": "job/1", "tags": []any{map[string]any{"key": "team", "value": "a"}}})))
	arn := task["taskArn"].(string)
	if !strings.HasPrefix(arn, "arn:aws:ecs:us-east-1:000000000000:task/c1/") || task["lastStatus"] != "PROVISIONING" || task["desiredStatus"] != "RUNNING" ||
		task["taskDefinitionArn"] != tdArn || task["launchType"] != "FARGATE" || task["group"] != "family:web" || task["cpu"] != "256" {
		t.Fatalf("unexpected task %v", task)
	}
	if _, ok := task["createdAt"].(json.Number); !ok || task["createdAt"] != json.Number(fmt.Sprintf("%.3f", float64(created.UnixMilli())/1000)) {
		t.Fatalf("createdAt must be epoch seconds with milliseconds: %v", task["createdAt"])
	}
	if c := task["containers"].([]any)[0].(map[string]any); c["name"] != "app" || c["lastStatus"] != "PENDING" || c["image"] != "example/app:1" {
		t.Fatalf("unexpected container %v", c)
	}
	h.now = created.Add(1999 * time.Millisecond)
	if got := ecsTask(t, ecsDescribe(h, arn)); got["lastStatus"] != "PROVISIONING" {
		t.Fatalf("still provisioning before the window ends: %v", got)
	}
	h.now = created.Add(2 * time.Second)
	got := ecsTask(t, ecsDescribe(h, arn))
	reason := containerRefusal("example/app:1", nil)
	if got["lastStatus"] != "STOPPED" || got["desiredStatus"] != "STOPPED" || got["stopCode"] != "TaskFailedToStart" || got["stoppedReason"] != reason ||
		got["stoppedAt"] != json.Number(fmt.Sprintf("%.3f", float64(created.Add(2*time.Second).UnixMilli())/1000)) || got["version"] != json.Number("2") {
		t.Fatalf("want a TaskFailedToStart stop, got %v", got)
	}
	if tags := got["tags"].([]any); len(tags) != 1 {
		t.Fatalf("a failed start keeps tags: %v", got)
	}
	if c := got["containers"].([]any)[0].(map[string]any); c["lastStatus"] != "STOPPED" || c["reason"] != reason {
		t.Fatalf("container must report the failed start: %v", c)
	}
	// Retention: visible for exactly one hour after it stopped, well past one period it is gone.
	h.now = created.Add(2*time.Second + time.Hour - time.Millisecond)
	ecsTask(t, ecsDescribe(h, arn))
	for _, later := range []time.Duration{time.Hour, 3 * time.Hour} {
		h.now = created.Add(2*time.Second + later)
		r := ecsDescribe(h, arn)
		expect(t, r, 200, "")
		if len(r.body["tasks"].([]any)) != 0 || r.body["failures"].([]any)[0].(map[string]any)["reason"] != "MISSING" {
			t.Fatalf("an expired task is MISSING: %s", r.raw)
		}
		expect(t, h.json1("ecs", "ListTagsForResource", map[string]any{"resourceArn": arn}), 400, "")
	}
}

func TestECSStopTaskIsUserInitiatedAndDeletesTags(t *testing.T) {
	h, _ := ecsFixture(t)
	arn := ecsTask(t, h.json1("ecs", "RunTask", ecsRun(map[string]any{"tags": []any{map[string]any{"key": "k", "value": "v"}}})))["taskArn"].(string)
	h.now = h.now.Add(500 * time.Millisecond)
	r := h.json1("ecs", "StopTask", map[string]any{"cluster": "c1", "task": arn, "reason": "done"})
	expect(t, r, 200, "")
	task := r.body["task"].(map[string]any)
	if task["stopCode"] != "UserInitiated" || task["stoppedReason"] != "done" || task["lastStatus"] != "STOPPED" {
		t.Fatalf("want UserInitiated stop: %v", task)
	}
	// The failure window passing later does not rewrite the user stop.
	h.now = h.now.Add(10 * time.Second)
	got := ecsTask(t, ecsDescribe(h, arn))
	if got["stopCode"] != "UserInitiated" || len(got["tags"].([]any)) != 0 {
		t.Fatalf("user stop must win and tags must be deleted: %v", got)
	}
	// Stopping again is a no-op and keeps the first reason.
	r = h.json1("ecs", "StopTask", map[string]any{"cluster": "c1", "task": arn, "reason": "again"})
	expect(t, r, 200, "")
	if r.body["task"].(map[string]any)["stoppedReason"] != "done" {
		t.Fatalf("second StopTask must not change the task: %s", r.raw)
	}
	id := arn[strings.LastIndex(arn, "/")+1:]
	expect(t, h.json1("ecs", "StopTask", map[string]any{"cluster": "c1", "task": id}), 200, "")
	expect(t, h.json1("ecs", "StopTask", map[string]any{"cluster": "c1", "task": strings.Repeat("a", 32)}), 400, "InvalidParameterException")
	expect(t, h.json1("ecs", "StopTask", map[string]any{"cluster": "nope", "task": id}), 400, "ClusterNotFoundException")
}

func TestECSListTasksFiltersAndPages(t *testing.T) {
	h, _ := ecsFixture(t)
	r := h.json1("ecs", "RunTask", ecsRun(map[string]any{"count": 3, "startedBy": "batch"}))
	expect(t, r, 200, "")
	if n := len(r.body["tasks"].([]any)); n != 3 {
		t.Fatalf("count 3 must start 3 tasks: %d", n)
	}
	other := ecsTask(t, h.json1("ecs", "RunTask", ecsRun(nil)))["taskArn"].(string)
	h.json1("ecs", "StopTask", map[string]any{"cluster": "c1", "task": other})
	list := func(in map[string]any) reply {
		in["cluster"] = "c1"
		return h.json1("ecs", "ListTasks", in)
	}
	all := []string{}
	in := map[string]any{"maxResults": 1}
	for i := 0; i < 5; i++ {
		r := list(in)
		expect(t, r, 200, "")
		for _, a := range r.body["taskArns"].([]any) {
			all = append(all, a.(string))
		}
		next, ok := r.body["nextToken"].(string)
		if !ok {
			break
		}
		in = map[string]any{"maxResults": 1, "nextToken": next}
	}
	if len(all) != 3 || slices.Contains(all, other) {
		t.Fatalf("default RUNNING listing pages through the 3 provisioning tasks: %v", all)
	}
	if r := list(map[string]any{"desiredStatus": "STOPPED"}); len(r.body["taskArns"].([]any)) != 1 {
		t.Fatalf("STOPPED filter: %s", r.raw)
	}
	if r := list(map[string]any{"desiredStatus": "PENDING"}); len(r.body["taskArns"].([]any)) != 0 {
		t.Fatalf("PENDING never matches: %s", r.raw)
	}
	if r := list(map[string]any{"startedBy": "batch"}); len(r.body["taskArns"].([]any)) != 3 {
		t.Fatalf("startedBy filter: %s", r.raw)
	}
	if r := list(map[string]any{"family": "other"}); len(r.body["taskArns"].([]any)) != 0 {
		t.Fatalf("family filter: %s", r.raw)
	}
	if r := list(map[string]any{"launchType": "EC2"}); len(r.body["taskArns"].([]any)) != 0 {
		t.Fatalf("launchType filter: %s", r.raw)
	}
	if r := list(map[string]any{"containerInstance": "x"}); len(r.body["taskArns"].([]any)) != 0 {
		t.Fatalf("no task runs on a container instance: %s", r.raw)
	}
	expect(t, list(map[string]any{"startedBy": "batch", "family": "web"}), 400, "InvalidParameterException")
	expect(t, list(map[string]any{"maxResults": 101}), 400, "InvalidParameterException")
	expect(t, list(map[string]any{"maxResults": 0}), 400, "InvalidParameterException")
	expect(t, list(map[string]any{"nextToken": "bogus"}), 400, "InvalidParameterException")
	expect(t, list(map[string]any{"serviceName": "none"}), 400, "ServiceNotFoundException")
	first := list(map[string]any{"maxResults": 1})
	expect(t, list(map[string]any{"maxResults": 1, "desiredStatus": "STOPPED", "nextToken": first.body["nextToken"]}), 400, "InvalidParameterException")
}

func TestECSRunTaskRefusalsChangeNothing(t *testing.T) {
	h, _ := ecsFixture(t)
	expect(t, h.json1("ecs", "RegisterTaskDefinition", map[string]any{"family": "ec2only", "containerDefinitions": []any{map[string]any{"name": "a", "image": "i", "memory": 128}}}), 200, "")
	h.json1("ecs", "RegisterTaskDefinition", revisionInput("old", "i"))
	expect(t, h.json1("ecs", "DeregisterTaskDefinition", map[string]any{"taskDefinition": "old:1"}), 200, "")
	before := ecsRowCount(t, h)
	cases := []struct {
		in   map[string]any
		code string
	}{
		{map[string]any{"count": 0}, "InvalidParameterException"},
		{map[string]any{"count": 11}, "InvalidParameterException"},
		{map[string]any{"launchType": "EC2"}, "InvalidParameterException"},
		{map[string]any{"launchType": "EXTERNAL"}, "InvalidParameterException"},
		{map[string]any{"launchType": "MANAGED_INSTANCES"}, "InvalidParameterException"},
		{map[string]any{"launchType": nil}, "InvalidParameterException"},
		{map[string]any{"launchType": "FARGATE", "capacityProviderStrategy": []any{map[string]any{"capacityProvider": "FARGATE"}}}, "InvalidParameterException"},
		{map[string]any{"networkConfiguration": map[string]any{}}, "InvalidParameterException"},
		{map[string]any{"networkConfiguration": map[string]any{"awsvpcConfiguration": map[string]any{"subnets": []any{}}}}, "InvalidParameterException"},
		{map[string]any{"cluster": "missing"}, "ClusterNotFoundException"},
		{map[string]any{"cluster": "arn:aws:ecs:ap-northeast-1:000000000000:cluster/c1"}, "ClusterNotFoundException"},
		{map[string]any{"taskDefinition": "nope"}, "ClientException"},
		{map[string]any{"taskDefinition": "web:9"}, "ClientException"},
		{map[string]any{"taskDefinition": "old:1"}, "ClientException"},
		{map[string]any{"taskDefinition": "ec2only"}, "ClientException"},
		{map[string]any{"platformVersion": "1.3.0"}, "PlatformUnknownException"},
		{map[string]any{"propagateTags": "SERVICE"}, "InvalidParameterException"},
		{map[string]any{"startedBy": "has space"}, "InvalidParameterException"},
		{map[string]any{"startedBy": strings.Repeat("a", 129)}, "InvalidParameterException"},
		{map[string]any{"enableExecuteCommand": true}, "InvalidParameterException"},
		{map[string]any{"enableECSManagedTags": true}, "InvalidParameterException"},
		{map[string]any{"referenceId": "x"}, "InvalidParameterException"},
		{map[string]any{"placementStrategy": []any{map[string]any{"type": "random"}}}, "InvalidParameterException"},
		{map[string]any{"clientToken": strings.Repeat("t", 65)}, "InvalidParameterException"},
		{map[string]any{"clientToken": "has space"}, "InvalidParameterException"},
		{map[string]any{"group": "a\x00b"}, "InvalidParameterException"},
		{map[string]any{"tags": []any{map[string]any{"key": "aws:x", "value": "v"}}}, "InvalidParameterException"},
		{map[string]any{"tags": []any{map[string]any{"key": "k", "value": "AWS:v"}}}, "InvalidParameterException"},
		{map[string]any{"tags": []any{map[string]any{"key": "k", "value": "1"}, map[string]any{"key": "k", "value": "2"}}}, "InvalidParameterException"},
		{map[string]any{"overrides": map[string]any{"containerOverrides": []any{map[string]any{"name": "other"}}}}, "InvalidParameterException"},
		{map[string]any{"overrides": map[string]any{"containerOverrides": []any{map[string]any{"name": "app", "command": []any{strings.Repeat("x", 8200)}}}}}, "InvalidParameterException"},
		{map[string]any{"overrides": map[string]any{"containerOverrides": []any{map[string]any{"name": "app", "environmentFiles": []any{map[string]any{"value": "arn:aws:s3:::b/k", "type": "s3"}}}}}}, "InvalidParameterException"},
	}
	for i, c := range cases {
		in := ecsRun(c.in)
		for k, v := range c.in {
			if v == nil {
				delete(in, k)
			}
		}
		r := h.json1("ecs", "RunTask", in)
		if r.status != 400 || r.code() != c.code {
			t.Fatalf("case %d %v: want 400 %s, got %d %s", i, c.in, c.code, r.status, r.raw)
		}
	}
	if after := ecsRowCount(t, h); after != before {
		t.Fatalf("refused RunTask wrote rows: %d -> %d", before, after)
	}
}

func ecsRowCount(t *testing.T, h *harness) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='ecs' AND kind IN ('task','service')").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestECSRunTaskCapacityProviderStrategy(t *testing.T) {
	h, _ := ecsFixture(t)
	in := ecsRun(map[string]any{"count": 4, "capacityProviderStrategy": []any{
		map[string]any{"capacityProvider": "FARGATE", "base": 1, "weight": 1}, map[string]any{"capacityProvider": "FARGATE_SPOT", "weight": 1}}})
	delete(in, "launchType")
	r := h.json1("ecs", "RunTask", in)
	expect(t, r, 200, "")
	got := map[string]int{}
	for _, item := range r.body["tasks"].([]any) {
		task := item.(map[string]any)
		if _, ok := task["launchType"]; ok {
			t.Fatalf("a capacity provider task has no launchType: %v", task)
		}
		got[task["capacityProviderName"].(string)]++
	}
	if got["FARGATE"] != 2 || got["FARGATE_SPOT"] != 2 {
		t.Fatalf("base 1 then equal weights split 4 tasks 2/2: %v", got)
	}
	for _, strategy := range [][]any{
		{map[string]any{"capacityProvider": "FARGATE", "base": 1, "weight": 1}, map[string]any{"capacityProvider": "FARGATE_SPOT", "base": 1, "weight": 1}},
		{map[string]any{"capacityProvider": "FARGATE"}, map[string]any{"capacityProvider": "FARGATE_SPOT"}},
		{map[string]any{"capacityProvider": "FARGATE"}, map[string]any{"capacityProvider": "FARGATE"}},
		{map[string]any{"capacityProvider": "OTHER", "weight": 1}},
	} {
		in["capacityProviderStrategy"] = strategy
		expect(t, h.json1("ecs", "RunTask", in), 400, "InvalidParameterException")
	}
	// The cluster's default strategy applies when neither is given.
	expect(t, h.json1("ecs", "PutClusterCapacityProviders", map[string]any{"cluster": "c1", "capacityProviders": []any{"FARGATE_SPOT"},
		"defaultCapacityProviderStrategy": []any{map[string]any{"capacityProvider": "FARGATE_SPOT", "weight": 1}}}), 200, "")
	delete(in, "capacityProviderStrategy")
	in["count"] = 1
	if task := ecsTask(t, h.json1("ecs", "RunTask", in)); task["capacityProviderName"] != "FARGATE_SPOT" {
		t.Fatalf("default strategy: %v", task)
	}
}

func TestECSRunTaskClientTokenReplaysAndConflicts(t *testing.T) {
	h, _ := ecsFixture(t)
	in := ecsRun(map[string]any{"clientToken": "tok-1", "count": 2})
	first := h.json1("ecs", "RunTask", in)
	expect(t, first, 200, "")
	again := h.json1("ecs", "RunTask", in)
	expect(t, again, 200, "")
	if first.body["tasks"].([]any)[0].(map[string]any)["taskArn"] != again.body["tasks"].([]any)[0].(map[string]any)["taskArn"] || ecsRowCount(t, h) != 2 {
		t.Fatalf("a replay returns the same tasks: %s %s", first.raw, again.raw)
	}
	in["count"] = 1
	r := h.json1("ecs", "RunTask", in)
	expect(t, r, 400, "ConflictException")
	if ids, _ := r.body["resourceIds"].([]any); len(ids) != 2 {
		t.Fatalf("ConflictException names the existing tasks: %s", r.raw)
	}
	// The token lives as long as its tasks: after retention it is free again.
	h.now = h.now.Add(2*time.Second + time.Hour)
	expect(t, h.json1("ecs", "RunTask", in), 200, "")
}

func TestECSRunTaskAuthorization(t *testing.T) {
	h, tdArn := ecsFixture(t)
	role := "arn:aws:iam::000000000000:role/task"
	in := ecsRun(map[string]any{"tags": []any{map[string]any{"key": "k", "value": "v"}}, "overrides": map[string]any{"taskRoleArn": role}})
	for _, deny := range []string{"ecs:RunTask", "ecs:RunTask " + tdArn, "iam:PassRole " + role, "ecs:TagResource"} {
		h.policy.deny = map[string]bool{deny: true}
		r := h.json1("ecs", "RunTask", in)
		if r.status != http.StatusBadRequest || r.code() != "AccessDeniedException" {
			t.Fatalf("deny %s: want 400 AccessDeniedException, got %s", deny, r.raw)
		}
	}
	if ecsRowCount(t, h) != 0 {
		t.Fatal("a denied RunTask wrote rows")
	}
	h.policy.deny = map[string]bool{}
	h.policy.calls = nil
	expect(t, h.json1("ecs", "RunTask", in), 200, "")
	want := []string{"ecs:RunTask " + tdArn, "iam:PassRole " + role, "ecs:TagResource arn:aws:ecs:us-east-1:000000000000:task/c1/"}
	for _, w := range want {
		if !slices.ContainsFunc(h.policy.calls, func(c string) bool { return strings.Contains(c, w) }) {
			t.Fatalf("missing authorization %s in %v", w, h.policy.calls)
		}
	}
	// Without tags or role overrides only ecs:RunTask is evaluated.
	h.policy.calls = nil
	expect(t, h.json1("ecs", "RunTask", ecsRun(nil)), 200, "")
	if len(h.policy.calls) != 1 {
		t.Fatalf("want only ecs:RunTask, got %v", h.policy.calls)
	}
	// A denied describe of a task that does not exist answers like one that does (403, the common error).
	h.policy.deny = map[string]bool{"ecs:DescribeTasks": true, "ecs:StopTask": true, "ecs:ListTasks": true}
	expect(t, ecsDescribe(h, strings.Repeat("b", 32)), 403, "AccessDeniedException")
	expect(t, h.json1("ecs", "StopTask", map[string]any{"cluster": "missing", "task": strings.Repeat("b", 32)}), 403, "AccessDeniedException")
	expect(t, h.json1("ecs", "ListTasks", map[string]any{"cluster": "missing"}), 403, "AccessDeniedException")
}

func TestECSServiceLifecycle(t *testing.T) {
	h, tdArn := ecsFixture(t)
	create := map[string]any{"cluster": "c1", "serviceName": "api", "taskDefinition": "web", "desiredCount": 0, "launchType": "FARGATE",
		"networkConfiguration": ecsNet, "tags": []any{map[string]any{"key": "k", "value": "v"}}}
	r := h.json1("ecs", "CreateService", create)
	expect(t, r, 200, "")
	svc := r.body["service"].(map[string]any)
	arn := svc["serviceArn"].(string)
	if arn != "arn:aws:ecs:us-east-1:000000000000:service/c1/api" || svc["status"] != "ACTIVE" || svc["taskDefinition"] != tdArn || svc["desiredCount"] != json.Number("0") {
		t.Fatalf("unexpected service %v", svc)
	}
	deployments := svc["deployments"].([]any)
	first := deployments[0].(map[string]any)
	if len(deployments) != 1 || first["status"] != "PRIMARY" || first["rolloutState"] != "COMPLETED" || !strings.HasPrefix(first["id"].(string), "ecs-svc/") || len(first["id"].(string)) != 27 {
		t.Fatalf("unexpected deployments %v", deployments)
	}
	if cfg := svc["deploymentConfiguration"].(map[string]any); cfg["maximumPercent"] != json.Number("200") || cfg["minimumHealthyPercent"] != json.Number("100") {
		t.Fatalf("documented defaults: %v", cfg)
	}
	expect(t, h.json1("ecs", "CreateService", create), 400, "InvalidParameterException")
	// DescribeClusters counts the ACTIVE service.
	c := h.json1("ecs", "DescribeClusters", map[string]any{"clusters": []any{"c1"}})
	if c.body["clusters"].([]any)[0].(map[string]any)["activeServicesCount"] != json.Number("1") {
		t.Fatalf("activeServicesCount: %s", c.raw)
	}
	expect(t, h.json1("ecs", "DeleteCluster", map[string]any{"cluster": "c1"}), 400, "ClusterContainsServicesException")
	// UpdateService: desiredCount 0 keeps the deployment; a new revision starts a new one.
	h.json1("ecs", "RegisterTaskDefinition", revisionInput("web", "example/app:2"))
	u := h.json1("ecs", "UpdateService", map[string]any{"cluster": "c1", "service": "api", "desiredCount": 0})
	expect(t, u, 200, "")
	if u.body["service"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["id"] != first["id"] {
		t.Fatalf("desiredCount does not trigger a deployment: %s", u.raw)
	}
	u = h.json1("ecs", "UpdateService", map[string]any{"cluster": "c1", "service": arn, "taskDefinition": "web"})
	expect(t, u, 200, "")
	next := u.body["service"].(map[string]any)["deployments"].([]any)[0].(map[string]any)
	if next["id"] == first["id"] || !strings.HasSuffix(next["taskDefinition"].(string), "web:2") {
		t.Fatalf("taskDefinition triggers a deployment: %v", next)
	}
	u = h.json1("ecs", "UpdateService", map[string]any{"cluster": "c1", "service": "api", "forceNewDeployment": true})
	if u.body["service"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["id"] == next["id"] {
		t.Fatalf("forceNewDeployment triggers a deployment: %s", u.raw)
	}
	for _, bad := range []map[string]any{{"desiredCount": 1}, {"healthCheckGracePeriodSeconds": 10}, {"capacityProviderStrategy": []any{map[string]any{"capacityProvider": "FARGATE", "weight": 1}}},
		{"deploymentConfiguration": map[string]any{"strategy": "BLUE_GREEN"}}, {"deploymentConfiguration": map[string]any{"maximumPercent": -1}}, {"deploymentController": map[string]any{"type": "CODE_DEPLOY"}}} {
		bad["cluster"], bad["service"] = "c1", "api"
		expect(t, h.json1("ecs", "UpdateService", bad), 400, "InvalidParameterException")
	}
	d := h.json1("ecs", "DescribeServices", map[string]any{"cluster": "c1", "services": []any{"api", "ghost"}, "include": []any{"TAGS"}})
	expect(t, d, 200, "")
	if len(d.body["services"].([]any)) != 1 || d.body["failures"].([]any)[0].(map[string]any)["arn"] != "arn:aws:ecs:us-east-1:000000000000:service/c1/ghost" ||
		len(d.body["services"].([]any)[0].(map[string]any)["tags"].([]any)) != 1 {
		t.Fatalf("describe: %s", d.raw)
	}
	l := h.json1("ecs", "ListServices", map[string]any{"cluster": "c1"})
	if arns := l.body["serviceArns"].([]any); len(arns) != 1 || arns[0] != arn {
		t.Fatalf("list: %s", l.raw)
	}
	del := h.json1("ecs", "DeleteService", map[string]any{"cluster": "c1", "service": "api"})
	expect(t, del, 200, "")
	if del.body["service"].(map[string]any)["status"] != "INACTIVE" {
		t.Fatalf("no tasks to drain, so INACTIVE: %s", del.raw)
	}
	expect(t, h.json1("ecs", "DeleteService", map[string]any{"cluster": "c1", "service": "api"}), 400, "ServiceNotFoundException")
	expect(t, h.json1("ecs", "UpdateService", map[string]any{"cluster": "c1", "service": "api"}), 400, "ServiceNotActiveException")
	if l := h.json1("ecs", "ListServices", map[string]any{"cluster": "c1"}); len(l.body["serviceArns"].([]any)) != 0 {
		t.Fatalf("INACTIVE services are not listed: %s", l.raw)
	}
	if d := h.json1("ecs", "DescribeServices", map[string]any{"cluster": "c1", "services": []any{"api"}}); d.body["services"].([]any)[0].(map[string]any)["status"] != "INACTIVE" {
		t.Fatalf("INACTIVE stays describable: %s", d.raw)
	}
	// The name can be reused once INACTIVE.
	expect(t, h.json1("ecs", "CreateService", create), 200, "")
	expect(t, h.json1("ecs", "DeleteService", map[string]any{"cluster": "c1", "service": "api", "force": true}), 200, "")
	h.now = h.now.Add(time.Hour)
	if d := h.json1("ecs", "DescribeServices", map[string]any{"cluster": "c1", "services": []any{"api"}}); len(d.body["failures"].([]any)) != 1 {
		t.Fatalf("an INACTIVE service is retained one hour: %s", d.raw)
	}
	expect(t, h.json1("ecs", "DeleteCluster", map[string]any{"cluster": "c1"}), 200, "")
	if ecsRowCount(t, h) != 0 {
		t.Fatal("deleting the cluster removes its retained services and tasks")
	}
}

func TestECSCreateServiceRefusalsAndToken(t *testing.T) {
	h, _ := ecsFixture(t)
	base := func(extra map[string]any) map[string]any {
		in := map[string]any{"cluster": "c1", "serviceName": "s", "taskDefinition": "web", "desiredCount": 0, "launchType": "FARGATE", "networkConfiguration": ecsNet}
		for k, v := range extra {
			if v == nil {
				delete(in, k)
			} else {
				in[k] = v
			}
		}
		return in
	}
	for i, c := range []struct {
		in   map[string]any
		code string
	}{
		{map[string]any{"desiredCount": 1}, "InvalidParameterException"},
		{map[string]any{"desiredCount": nil}, "InvalidParameterException"},
		{map[string]any{"taskDefinition": nil}, "InvalidParameterException"},
		{map[string]any{"serviceName": "bad name"}, "InvalidParameterException"},
		{map[string]any{"schedulingStrategy": "DAEMON"}, "InvalidParameterException"},
		{map[string]any{"role": "r"}, "InvalidParameterException"},
		{map[string]any{"loadBalancers": []any{map[string]any{"containerName": "app"}}}, "InvalidParameterException"},
		{map[string]any{"serviceConnectConfiguration": map[string]any{"enabled": false}}, "InvalidParameterException"},
		{map[string]any{"clientToken": strings.Repeat("t", 37)}, "InvalidParameterException"},
		{map[string]any{"launchType": "EC2"}, "InvalidParameterException"},
		{map[string]any{"cluster": "missing"}, "ClusterNotFoundException"},
		{map[string]any{"taskDefinition": "missing"}, "ClientException"},
		{map[string]any{"platformVersion": "0.9"}, "PlatformUnknownException"},
	} {
		r := h.json1("ecs", "CreateService", base(c.in))
		if r.status != 400 || r.code() != c.code {
			t.Fatalf("case %d: want %s, got %s", i, c.code, r.raw)
		}
	}
	if ecsRowCount(t, h) != 0 {
		t.Fatal("refused CreateService wrote rows")
	}
	tok := base(map[string]any{"clientToken": "abc"})
	first := h.json1("ecs", "CreateService", tok)
	expect(t, first, 200, "")
	again := h.json1("ecs", "CreateService", tok)
	expect(t, again, 200, "")
	if first.raw != again.raw {
		t.Fatalf("same token and parameters replay the service:\n%s\n%s", first.raw, again.raw)
	}
	tok["propagateTags"] = "SERVICE"
	expect(t, h.json1("ecs", "CreateService", tok), 400, "InvalidParameterException")
	h.policy.deny = map[string]bool{"ecs:CreateService": true}
	expect(t, h.json1("ecs", "CreateService", base(map[string]any{"serviceName": "other"})), 400, "AccessDeniedException")
	h.policy.deny = map[string]bool{"ecs:TagResource": true}
	expect(t, h.json1("ecs", "CreateService", base(map[string]any{"serviceName": "other", "tags": []any{map[string]any{"key": "k", "value": "v"}}})), 400, "AccessDeniedException")
	h.policy.deny = map[string]bool{"ecs:DescribeServices": true}
	expect(t, h.json1("ecs", "DescribeServices", map[string]any{"cluster": "missing", "services": []any{"s"}}), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	if ecsRowCount(t, h) != 1 {
		t.Fatal("denied CreateService wrote rows")
	}
}

func TestECSDeleteClusterWithLiveTaskIsRefused(t *testing.T) {
	h, _ := ecsFixture(t)
	ecsTask(t, h.json1("ecs", "RunTask", ecsRun(nil)))
	expect(t, h.json1("ecs", "DeleteCluster", map[string]any{"cluster": "c1"}), 400, "ClusterContainsTasksException")
	h.now = h.now.Add(2 * time.Second)
	expect(t, h.json1("ecs", "DeleteCluster", map[string]any{"cluster": "c1"}), 200, "")
	expect(t, h.json1("ecs", "CreateCluster", map[string]any{"clusterName": "c1"}), 200, "")
	if r := h.json1("ecs", "ListTasks", map[string]any{"cluster": "c1", "desiredStatus": "STOPPED"}); len(r.body["taskArns"].([]any)) != 0 {
		t.Fatalf("a recreated cluster has none of the old tasks: %s", r.raw)
	}
}

func TestECSWorkloadSurvivesRestartAndIsRegional(t *testing.T) {
	h, _ := ecsFixture(t)
	arn := ecsTask(t, h.json1("ecs", "RunTask", ecsRun(nil)))["taskArn"].(string)
	expect(t, h.json1("ecs", "CreateService", map[string]any{"cluster": "c1", "serviceName": "api", "taskDefinition": "web", "desiredCount": 0, "launchType": "FARGATE", "networkConfiguration": ecsNet}), 200, "")
	restarted, err := New(h.db, h.engine.cfg, []*Service{ecs})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	ecsTask(t, ecsDescribe(h, arn))
	if r := h.json1("ecs", "ListServices", map[string]any{"cluster": "c1"}); len(r.body["serviceArns"].([]any)) != 1 {
		t.Fatalf("service survives restart: %s", r.raw)
	}
	// The other Region has no cluster c1 and cannot see the task.
	b := h.binding("ecs")
	data, _ := json.Marshal(map[string]any{"cluster": "c1", "tasks": []any{arn}})
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+".DescribeTasks")
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "ecs", "ap-northeast-1")
	expect(t, h.do(req), 400, "ClusterNotFoundException")
	data, _ = json.Marshal(map[string]any{"resourceArn": arn, "tags": []any{map[string]any{"key": "k", "value": "v"}}})
	req = httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+".TagResource")
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "ecs", "ap-northeast-1")
	if r := h.do(req); r.status == 200 {
		t.Fatalf("a task of another Region cannot be tagged: %s", r.raw)
	}
}

func TestECSConcurrentUpdatesNeverFail500(t *testing.T) {
	h, _ := ecsFixture(t)
	expect(t, h.json1("ecs", "CreateService", map[string]any{"cluster": "c1", "serviceName": "api", "taskDefinition": "web", "desiredCount": 0, "launchType": "FARGATE", "networkConfiguration": ecsNet}), 200, "")
	arn := ecsTask(t, h.json1("ecs", "RunTask", ecsRun(nil)))["taskArn"].(string)
	var wg sync.WaitGroup
	statuses := make(chan int, 48)
	for i := 0; i < 16; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			statuses <- h.json1("ecs", "UpdateService", map[string]any{"cluster": "c1", "service": "api", "forceNewDeployment": true}).status
		}()
		go func() {
			defer wg.Done()
			statuses <- h.json1("ecs", "StopTask", map[string]any{"cluster": "c1", "task": arn}).status
		}()
		go func() {
			defer wg.Done()
			statuses <- h.json1("ecs", "RunTask", ecsRun(map[string]any{"clientToken": "same"})).status
		}()
	}
	wg.Wait()
	close(statuses)
	for s := range statuses {
		if s >= 500 {
			t.Fatalf("concurrent request answered %d", s)
		}
	}
	if r := h.json1("ecs", "ListTasks", map[string]any{"cluster": "c1"}); len(r.body["taskArns"].([]any)) != 1 {
		t.Fatalf("one client token starts its tasks once: %s", r.raw)
	}
}

func TestECSWorkloadOperationsKeepUnboundOperationsAt501(t *testing.T) {
	h, _ := ecsFixture(t)
	for _, op := range []string{"StartTask", "CreateTaskSet", "ListContainerInstances", "ExecuteCommand", "DescribeServiceDeployments"} {
		expect(t, h.json1("ecs", op, map[string]any{}), 501, "UnknownOperationException")
	}
}
