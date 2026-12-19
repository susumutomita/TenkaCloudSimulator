package catalog

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func ecsService(extra map[string]any) map[string]any {
	in := map[string]any{"cluster": "c1", "serviceName": "api", "taskDefinition": "web", "desiredCount": 0, "launchType": "FARGATE", "networkConfiguration": ecsNet}
	for k, v := range extra {
		if v == nil {
			delete(in, k)
		} else {
			in[k] = v
		}
	}
	return in
}

func TestECSRunTaskAcceptedMembersAreEchoed(t *testing.T) {
	h, _ := ecsFixture(t)
	tagged := revisionInput("tagged", "i")
	tagged["tags"] = []any{map[string]any{"key": "from", "value": "definition"}}
	expect(t, h.json1("ecs", "RegisterTaskDefinition", tagged), 200, "")
	task := ecsTask(t, h.json1("ecs", "RunTask", ecsRun(map[string]any{"taskDefinition": "tagged:1", "group": "batch:nightly", "platformVersion": "1.4.0",
		"propagateTags": "TASK_DEFINITION", "placementConstraints": []any{}, "tags": []any{map[string]any{"key": "own", "value": "v"}},
		"overrides": map[string]any{"cpu": "512", "memory": "1024", "containerOverrides": []any{map[string]any{"name": "app", "command": []any{"echo"}}}}})))
	if task["group"] != "batch:nightly" || task["platformVersion"] != "1.4.0" || task["cpu"] != "512" || task["memory"] != "1024" {
		t.Fatalf("accepted members are echoed: %v", task)
	}
	if c := task["overrides"].(map[string]any)["containerOverrides"].([]any)[0].(map[string]any); c["name"] != "app" {
		t.Fatalf("overrides are echoed: %v", task)
	}
	got := ecsTask(t, ecsDescribe(h, task["taskArn"].(string)))
	if tags := got["tags"].([]any); len(tags) != 2 {
		t.Fatalf("propagateTags TASK_DEFINITION adds the revision's tags: %v", tags)
	}
	if task := ecsTask(t, h.json1("ecs", "RunTask", ecsRun(nil))); task["platformVersion"] != "LATEST" {
		t.Fatalf("platformVersion defaults to LATEST: %v", task)
	}
	// Propagated and own tags together may not exceed 50.
	many := revisionInput("many", "i")
	list := []any{}
	for i := 0; i < 30; i++ {
		list = append(list, map[string]any{"key": fmt.Sprintf("d%d", i), "value": "v"})
	}
	many["tags"] = list
	expect(t, h.json1("ecs", "RegisterTaskDefinition", many), 200, "")
	own := []any{}
	for i := 0; i < 21; i++ {
		own = append(own, map[string]any{"key": fmt.Sprintf("o%d", i), "value": "v"})
	}
	expect(t, h.json1("ecs", "RunTask", ecsRun(map[string]any{"taskDefinition": "many", "propagateTags": "TASK_DEFINITION", "tags": own})), 400, "InvalidParameterException")
	for _, bad := range []map[string]any{
		{"overrides": map[string]any{"inferenceAcceleratorOverrides": []any{map[string]any{"deviceName": "d"}}}},
		{"networkConfiguration": map[string]any{"awsvpcConfiguration": map[string]any{"subnets": []any{"s"}, "securityGroups": []any{"1", "2", "3", "4", "5", "6"}}}},
		{"networkConfiguration": map[string]any{"awsvpcConfiguration": map[string]any{"subnets": []any{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12", "13", "14", "15", "16", "17"}}}},
		{"launchType": nil, "capacityProviderStrategy": ecsStrategy(21)},
	} {
		in := ecsRun(bad)
		for k, v := range bad {
			if v == nil {
				delete(in, k)
			}
		}
		expect(t, h.json1("ecs", "RunTask", in), 400, "InvalidParameterException")
	}
	// A task definition ARN of another Region, or an ARN without a revision, is unknown.
	for _, id := range []string{"arn:aws:ecs:ap-northeast-1:000000000000:task-definition/web:1", "arn:aws:ecs:us-east-1:000000000000:task-definition/", ""} {
		expect(t, h.json1("ecs", "RunTask", ecsRun(map[string]any{"taskDefinition": id})), 400, "ClientException")
	}
}

func ecsStrategy(n int) []any {
	out := []any{}
	for i := 0; i < n; i++ {
		out = append(out, map[string]any{"capacityProvider": "FARGATE", "weight": 1})
	}
	return out
}

func TestECSZeroWeightProviderTakesOnlyItsBase(t *testing.T) {
	h, _ := ecsFixture(t)
	in := ecsRun(map[string]any{"count": 3, "capacityProviderStrategy": []any{
		map[string]any{"capacityProvider": "FARGATE", "base": 1, "weight": 0}, map[string]any{"capacityProvider": "FARGATE_SPOT", "weight": 1}}})
	delete(in, "launchType")
	r := h.json1("ecs", "RunTask", in)
	expect(t, r, 200, "")
	got := map[string]int{}
	for _, item := range r.body["tasks"].([]any) {
		got[item.(map[string]any)["capacityProviderName"].(string)]++
	}
	if got["FARGATE"] != 1 || got["FARGATE_SPOT"] != 2 {
		t.Fatalf("a weight-0 provider places only its base: %v", got)
	}
}

func TestECSClusterIdentifiers(t *testing.T) {
	h, _ := ecsFixture(t)
	arn := "arn:aws:ecs:us-east-1:000000000000:cluster/c1"
	ecsTask(t, h.json1("ecs", "RunTask", ecsRun(map[string]any{"cluster": arn})))
	expect(t, h.json1("ecs", "RunTask", ecsRun(map[string]any{"cluster": "bad name"})), 400, "ClusterNotFoundException")
	// The default cluster is assumed when cluster is absent.
	in := ecsRun(nil)
	delete(in, "cluster")
	expect(t, h.json1("ecs", "RunTask", in), 400, "ClusterNotFoundException")
	expect(t, h.json1("ecs", "CreateCluster", map[string]any{}), 200, "")
	task := ecsTask(t, h.json1("ecs", "RunTask", in))
	if !strings.Contains(task["taskArn"].(string), ":task/default/") {
		t.Fatalf("default cluster: %v", task)
	}
	if r := h.json1("ecs", "ListTasks", map[string]any{}); len(r.body["taskArns"].([]any)) != 1 {
		t.Fatalf("ListTasks without cluster lists the default cluster: %s", r.raw)
	}
	// Tags on the cluster itself still work alongside the workload rows.
	expect(t, h.json1("ecs", "TagResource", map[string]any{"resourceArn": arn, "tags": []any{map[string]any{"key": "k", "value": "v"}}}), 200, "")
}

func TestECSDescribeTasksIdentifierRules(t *testing.T) {
	h, _ := ecsFixture(t)
	arn := ecsTask(t, h.json1("ecs", "RunTask", ecsRun(nil)))["taskArn"].(string)
	id := arn[strings.LastIndex(arn, "/")+1:]
	expect(t, h.json1("ecs", "CreateCluster", map[string]any{"clusterName": "c2"}), 200, "")
	r := h.json1("ecs", "DescribeTasks", map[string]any{"cluster": "c1", "tasks": []any{id, arn, "not-a-task", strings.Replace(arn, "/c1/", "/c2/", 1)}})
	expect(t, r, 200, "")
	if len(r.body["tasks"].([]any)) != 1 || len(r.body["failures"].([]any)) != 2 {
		t.Fatalf("an ID and its ARN describe one task; invalid and other-cluster ARNs are MISSING: %s", r.raw)
	}
	if _, ok := r.body["tasks"].([]any)[0].(map[string]any)["tags"]; ok {
		t.Fatalf("tags only with include TAGS: %s", r.raw)
	}
	// The same task named through another cluster is not found there.
	if r := h.json1("ecs", "DescribeTasks", map[string]any{"cluster": "c2", "tasks": []any{id}}); len(r.body["failures"].([]any)) != 1 {
		t.Fatalf("a task ID is resolved in the named cluster: %s", r.raw)
	}
	many := []any{}
	for i := 0; i < 101; i++ {
		many = append(many, id)
	}
	expect(t, h.json1("ecs", "DescribeTasks", map[string]any{"cluster": "c1", "tasks": many}), 400, "InvalidParameterException")
	expect(t, h.json1("ecs", "DescribeTasks", map[string]any{"cluster": "c1", "tasks": []any{}}), 400, "InvalidParameterException")
	expect(t, h.json1("ecs", "StopTask", map[string]any{"cluster": "c1", "task": "nope"}), 400, "InvalidParameterException")
	expect(t, h.json1("ecs", "StopTask", map[string]any{"cluster": "c2", "task": arn}), 400, "InvalidParameterException")
}

func TestECSServiceMembersAndListing(t *testing.T) {
	h, _ := ecsFixture(t)
	r := h.json1("ecs", "CreateService", ecsService(map[string]any{"launchType": nil, "availabilityZoneRebalancing": "ENABLED", "propagateTags": "SERVICE",
		"capacityProviderStrategy": []any{map[string]any{"capacityProvider": "FARGATE", "weight": 1}},
		"deploymentConfiguration":  map[string]any{"maximumPercent": 150, "deploymentCircuitBreaker": map[string]any{"enable": true, "rollback": true}, "strategy": "ROLLING"}}))
	expect(t, r, 200, "")
	svc := r.body["service"].(map[string]any)
	cfg := svc["deploymentConfiguration"].(map[string]any)
	if svc["availabilityZoneRebalancing"] != "ENABLED" || svc["propagateTags"] != "SERVICE" || cfg["maximumPercent"] != json.Number("150") ||
		cfg["minimumHealthyPercent"] != json.Number("100") || cfg["deploymentCircuitBreaker"].(map[string]any)["rollback"] != true {
		t.Fatalf("accepted members are echoed: %v", svc)
	}
	if _, ok := svc["launchType"]; ok || svc["deployments"].([]any)[0].(map[string]any)["capacityProviderStrategy"] == nil {
		t.Fatalf("a strategy service has no launchType and its deployment carries the strategy: %v", svc)
	}
	first := svc["deployments"].([]any)[0].(map[string]any)["id"]
	u := h.json1("ecs", "UpdateService", map[string]any{"cluster": "c1", "service": "api", "propagateTags": "NONE", "availabilityZoneRebalancing": "DISABLED",
		"capacityProviderStrategy": []any{map[string]any{"capacityProvider": "FARGATE_SPOT", "weight": 1}}})
	expect(t, u, 200, "")
	svc = u.body["service"].(map[string]any)
	d := svc["deployments"].([]any)[0].(map[string]any)
	if svc["propagateTags"] != "NONE" || svc["availabilityZoneRebalancing"] != "DISABLED" || d["id"] != first ||
		d["capacityProviderStrategy"].([]any)[0].(map[string]any)["capacityProvider"] != "FARGATE_SPOT" {
		t.Fatalf("strategy changes do not trigger a deployment: %v", svc)
	}
	for _, update := range []map[string]any{{"platformVersion": "1.4.0"}, {"networkConfiguration": map[string]any{"awsvpcConfiguration": map[string]any{"subnets": []any{"subnet-9"}}}}} {
		update["cluster"], update["service"] = "c1", "api"
		u := h.json1("ecs", "UpdateService", update)
		expect(t, u, 200, "")
		next := u.body["service"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["id"]
		if next == first {
			t.Fatalf("%v triggers a deployment", update)
		}
		first = next
	}
	for _, bad := range []map[string]any{{"platformVersion": "2.0"}, {"networkConfiguration": map[string]any{}}, {"capacityProviderStrategy": []any{}},
		{"capacityProviderStrategy": []any{map[string]any{"capacityProvider": "OTHER", "weight": 1}}}, {"deploymentConfiguration": map[string]any{"alarms": map[string]any{"alarmNames": []any{}, "enable": false, "rollback": false}}},
		{"service": "bad name"}, {"service": "ghost"}, {"service": "arn:aws:ecs:us-east-1:000000000000:service/c2/api"}, {"taskDefinition": "missing"}} {
		in := map[string]any{"cluster": "c1", "service": "api"}
		for k, v := range bad {
			in[k] = v
		}
		r := h.json1("ecs", "UpdateService", in)
		if r.status != 400 {
			t.Fatalf("%v: want 400, got %s", bad, r.raw)
		}
	}
	// ListServices filters and pages.
	for i := 0; i < 2; i++ {
		expect(t, h.json1("ecs", "CreateService", ecsService(map[string]any{"serviceName": fmt.Sprintf("s%d", i)})), 200, "")
	}
	list := func(in map[string]any) reply {
		in["cluster"] = "c1"
		r := h.json1("ecs", "ListServices", in)
		expect(t, r, 200, "")
		return r
	}
	if n := len(list(map[string]any{"launchType": "FARGATE"}).body["serviceArns"].([]any)); n != 2 {
		t.Fatalf("launchType filter: %d", n)
	}
	if n := len(list(map[string]any{"schedulingStrategy": "DAEMON"}).body["serviceArns"].([]any)); n != 0 {
		t.Fatalf("no DAEMON services: %d", n)
	}
	if n := len(list(map[string]any{"schedulingStrategy": "REPLICA", "resourceManagementType": "CUSTOMER"}).body["serviceArns"].([]any)); n != 3 {
		t.Fatalf("all services are REPLICA and customer managed: %d", n)
	}
	if n := len(list(map[string]any{"resourceManagementType": "ECS"}).body["serviceArns"].([]any)); n != 0 {
		t.Fatalf("no ECS-managed services: %d", n)
	}
	seen, in := []any{}, map[string]any{"maxResults": 1}
	for i := 0; i < 4; i++ {
		r := list(in)
		seen = append(seen, r.body["serviceArns"].([]any)...)
		next, ok := r.body["nextToken"].(string)
		if !ok {
			break
		}
		in = map[string]any{"maxResults": 1, "nextToken": next}
	}
	if len(seen) != 3 {
		t.Fatalf("paging lists every service once: %v", seen)
	}
	if n := len(list(map[string]any{}).body["serviceArns"].([]any)); n != 3 {
		t.Fatalf("the default page of 10 holds all three: %d", n)
	}
	expect(t, h.json1("ecs", "ListServices", map[string]any{"cluster": "c1", "maxResults": 101}), 400, "InvalidParameterException")
	expect(t, h.json1("ecs", "ListServices", map[string]any{"cluster": "c1", "nextToken": strings.Repeat("0", 32)}), 400, "InvalidParameterException")
	names := []any{}
	for i := 0; i < 11; i++ {
		names = append(names, "api")
	}
	expect(t, h.json1("ecs", "DescribeServices", map[string]any{"cluster": "c1", "services": names}), 400, "InvalidParameterException")
	r = h.json1("ecs", "DescribeServices", map[string]any{"cluster": "c1", "services": []any{"api", "arn:aws:ecs:us-east-1:000000000000:service/c1/api", "bad name"}})
	if len(r.body["services"].([]any)) != 1 || len(r.body["failures"].([]any)) != 1 {
		t.Fatalf("a name and its ARN describe one service; an invalid name is MISSING: %s", r.raw)
	}
	expect(t, h.json1("ecs", "DeleteService", map[string]any{"cluster": "c1", "service": "ghost"}), 400, "ServiceNotFoundException")
	if r := h.json1("ecs", "ListTasks", map[string]any{"cluster": "c1", "serviceName": "api"}); r.status != 200 || len(r.body["taskArns"].([]any)) != 0 {
		t.Fatalf("a service starts no task: %s", r.raw)
	}
}

func TestECSServiceQuotaAndInactiveRetention(t *testing.T) {
	h, _ := ecsFixture(t)
	expect(t, h.json1("ecs", "CreateService", ecsService(map[string]any{"serviceName": "old"})), 200, "")
	expect(t, h.json1("ecs", "DeleteService", map[string]any{"cluster": "c1", "service": "old"}), 200, "")
	h.now = h.now.Add(time.Hour)
	// Fill the cluster to the documented quota with ACTIVE services.
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < ecsServicesPerCluster; i++ {
		name := fmt.Sprintf("q%d", i)
		if _, err := tx.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
VALUES('ecs','us-east-1','service','c1',?,?,?,'{"status":"ACTIVE"}','{}',?,1)`, name, name, "arn:aws:ecs:us-east-1:000000000000:service/c1/"+name, 100000+i); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	expect(t, h.json1("ecs", "CreateService", ecsService(map[string]any{"serviceName": "over"})), 400, "InvalidParameterException")
	var old int
	h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE arn LIKE '%service/c1/old'").Scan(&old)
	if old != 1 {
		t.Fatal("a refused CreateService purges nothing")
	}
	if _, err := h.db.Exec("DELETE FROM aws_catalog_resources WHERE arn LIKE '%service/c1/q0'"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.json1("ecs", "CreateService", ecsService(map[string]any{"serviceName": "fits"})), 200, "")
	h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE arn LIKE '%service/c1/old'").Scan(&old)
	if old != 0 {
		t.Fatal("an expired INACTIVE service is deleted by the next CreateService")
	}
}

func TestECSTasksPerClusterLimitAndPurge(t *testing.T) {
	h, _ := ecsFixture(t)
	for i := 0; i < ecsTasksPerCluster/10; i++ {
		expect(t, h.json1("ecs", "RunTask", ecsRun(map[string]any{"count": 10})), 200, "")
	}
	before := ecsRowCount(t, h)
	expect(t, h.json1("ecs", "RunTask", ecsRun(nil)), 400, "InvalidParameterException")
	if ecsRowCount(t, h) != before {
		t.Fatal("a refused RunTask wrote rows")
	}
	h.now = h.now.Add(2*time.Second + time.Hour)
	expect(t, h.json1("ecs", "RunTask", ecsRun(nil)), 200, "")
	if n := ecsRowCount(t, h); n != 1 {
		t.Fatalf("expired tasks are purged by the next RunTask: %d", n)
	}
}

// Rows the previous release stored (a cluster from the generic CreateCluster,
// without capacity providers) are used as they are.
func TestECSPreviousReleaseClusterRowsRunTasks(t *testing.T) {
	h, _ := ecsFixture(t)
	if _, err := h.db.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
VALUES('ecs','us-east-1','cluster','','legacy','legacy','arn:aws:ecs:us-east-1:000000000000:cluster/legacy',
'{"clusterArn":"arn:aws:ecs:us-east-1:000000000000:cluster/legacy","clusterName":"legacy","status":"ACTIVE","registeredContainerInstancesCount":0,"runningTasksCount":0,"pendingTasksCount":0,"activeServicesCount":0}','{}',900,1)`); err != nil {
		t.Fatal(err)
	}
	ecsTask(t, h.json1("ecs", "RunTask", ecsRun(map[string]any{"cluster": "legacy"})))
	in := ecsRun(map[string]any{"cluster": "legacy", "capacityProviderStrategy": []any{map[string]any{"capacityProvider": "FARGATE", "weight": 1}}})
	delete(in, "launchType")
	expect(t, h.json1("ecs", "RunTask", in), 400, "InvalidParameterException")
	c := h.json1("ecs", "DescribeClusters", map[string]any{"clusters": []any{"legacy"}})
	if c.body["clusters"].([]any)[0].(map[string]any)["activeServicesCount"] != json.Number("0") {
		t.Fatalf("counts are derived: %s", c.raw)
	}
	h.now = h.now.Add(3 * time.Second)
	expect(t, h.json1("ecs", "DeleteCluster", map[string]any{"cluster": "legacy"}), 200, "")
}

// A cluster deleted while RunTask or CreateService is in flight never keeps
// an orphaned task or service, and no request answers 500.
func TestECSConcurrentClusterDeletionLeavesNoOrphans(t *testing.T) {
	h, _ := ecsFixture(t)
	h.now = h.now.Add(-time.Hour)
	var wg sync.WaitGroup
	statuses := make(chan int, 120)
	for i := 0; i < 20; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			statuses <- h.json1("ecs", "DeleteCluster", map[string]any{"cluster": "c1"}).status
		}()
		go func() {
			defer wg.Done()
			statuses <- h.json1("ecs", "CreateCluster", map[string]any{"clusterName": "c1"}).status
		}()
		go func(i int) {
			defer wg.Done()
			statuses <- h.json1("ecs", "CreateService", ecsService(map[string]any{"serviceName": fmt.Sprintf("s%d", i)})).status
		}(i)
	}
	wg.Wait()
	close(statuses)
	for s := range statuses {
		if s >= 500 {
			t.Fatalf("a concurrent request answered %d", s)
		}
	}
	var orphans int
	if err := h.db.QueryRow(`SELECT count(*) FROM aws_catalog_resources w WHERE w.service='ecs' AND w.kind IN ('service','task')
AND NOT EXISTS(SELECT 1 FROM aws_catalog_resources c WHERE c.service='ecs' AND c.kind='cluster' AND c.region=w.region AND c.name=w.parent)`).Scan(&orphans); err != nil {
		t.Fatal(err)
	}
	if orphans != 0 {
		t.Fatalf("%d workload rows outlived their cluster", orphans)
	}
}

// A cluster replaced between the read and the write transaction is not the
// cluster the request was checked against.
func TestECSReplacedClusterIsNotFoundInsideTheWrite(t *testing.T) {
	h, _ := ecsFixture(t)
	q := &request{e: h.engine, b: h.binding("ecs"), region: "us-east-1"}
	cluster, err := q.ecsCluster(h.db, "c1")
	if err != nil {
		t.Fatal(err)
	}
	expect(t, h.json1("ecs", "DeleteCluster", map[string]any{"cluster": "c1"}), 200, "")
	expect(t, h.json1("ecs", "CreateCluster", map[string]any{"clusterName": "c1"}), 200, "")
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := q.ecsSameCluster(tx, cluster); err == nil || !strings.Contains(err.Error(), "cluster was not found") {
		t.Fatalf("a recreated cluster must not match the stale row: %v", err)
	}
	current, _ := q.ecsCluster(tx, "c1")
	if err := q.ecsSameCluster(tx, current); err != nil {
		t.Fatal(err)
	}
}

func TestECSServiceTagsFollowRetention(t *testing.T) {
	h, _ := ecsFixture(t)
	arn := h.json1("ecs", "CreateService", ecsService(nil)).body["service"].(map[string]any)["serviceArn"].(string)
	expect(t, h.json1("ecs", "TagResource", map[string]any{"resourceArn": arn, "tags": []any{map[string]any{"key": "k", "value": "v"}}}), 200, "")
	if r := h.json1("ecs", "ListTagsForResource", map[string]any{"resourceArn": arn}); len(r.body["tags"].([]any)) != 1 {
		t.Fatalf("service tags: %s", r.raw)
	}
	expect(t, h.json1("ecs", "DeleteService", map[string]any{"cluster": "c1", "service": "api"}), 200, "")
	expect(t, h.json1("ecs", "ListTagsForResource", map[string]any{"resourceArn": arn}), 200, "")
	h.now = h.now.Add(time.Hour)
	expect(t, h.json1("ecs", "ListTagsForResource", map[string]any{"resourceArn": arn}), 400, "")
}
