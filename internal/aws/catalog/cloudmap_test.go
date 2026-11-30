package catalog

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"
)

func cloudMapTestPolicy(h *harness) {
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		h.policy.mu.Lock()
		defer h.policy.mu.Unlock()
		if h.policy.err != nil {
			return nil, h.policy.err
		}
		deny := maps.Clone(h.policy.deny)
		return func(action, resource string) string {
			if deny[action] || deny[action+" "+resource] {
				return "explicit-deny"
			}
			return "allowed"
		}, nil
	}
}
func TestCloudMapIndependentInstanceLifecycle(t *testing.T) {
	h := newHarness(t, cloudMap)
	cloudMapTestPolicy(h)
	call := func(op string, in map[string]any) reply { return h.json1("servicediscovery", op, in) }
	created := call("CreateHttpNamespace", map[string]any{"Name": "orchard", "CreatorRequestId": "n"})
	expect(t, created, 200, "")
	nsOp := call("GetOperation", map[string]any{"OperationId": created.body["OperationId"]})
	expect(t, nsOp, 200, "")
	ns := nsOp.body["Operation"].(map[string]any)["Targets"].(map[string]any)["NAMESPACE"].(string)
	create := map[string]any{"NamespaceId": ns, "Name": "fruits", "HealthCheckCustomConfig": map[string]any{"FailureThreshold": 1}, "CreatorRequestId": "service"}
	nr := "arn:aws:servicediscovery:us-east-1:000000000000:namespace/" + ns
	h.policy.deny["servicediscovery:CreateService "+nr] = true
	expect(t, call("CreateService", create), 403, "AccessDeniedException")
	delete(h.policy.deny, "servicediscovery:CreateService "+nr)
	service := call("CreateService", create)
	expect(t, service, 200, "")
	svc := service.body["Service"].(map[string]any)
	id, arn := svc["Id"], svc["Arn"].(string)
	expect(t, call("CreateService", create), 200, "")
	discover := map[string]any{"NamespaceName": "orchard", "ServiceName": "fruits"}
	register := map[string]any{"ServiceId": id, "InstanceId": "one", "CreatorRequestId": "r", "Attributes": map[string]any{"fruit": "apple", "AWS_INSTANCE_IPV4": "192.0.2.1"}}
	old := call("DiscoverInstances", discover)
	expect(t, old, 200, "")
	// Succeed with the instance row, then fault before the outcome becomes visible.
	if _, e := h.db.Exec("CREATE TRIGGER cloudmap_abort BEFORE INSERT ON aws_cloudmap_operations WHEN NEW.kind='REGISTER_INSTANCE' BEGIN SELECT RAISE(ABORT,'injected failure'); END"); e != nil {
		t.Fatal(e)
	}
	if failure := call("RegisterInstance", register); failure.status < 500 || failure.body["OperationId"] != nil {
		t.Fatalf("partial write %v", failure)
	}
	if _, e := h.db.Exec("DROP TRIGGER cloudmap_abort"); e != nil {
		t.Fatal(e)
	}
	after := call("DiscoverInstances", discover)
	expect(t, after, 200, "")
	if len(after.body["Instances"].([]any)) != 0 || old.body["InstancesRevision"] != after.body["InstancesRevision"] {
		t.Fatal(after.body)
	}
	reg := call("RegisterInstance", register)
	expect(t, reg, 200, "")
	if again := call("RegisterInstance", register); again.body["OperationId"] != reg.body["OperationId"] {
		t.Fatal(again.body)
	}
	for _, resource := range []string{nr, arn} {
		key := "servicediscovery:DiscoverInstances " + resource
		h.policy.deny[key] = true
		expect(t, call("DiscoverInstances", discover), 403, "AccessDeniedException")
		delete(h.policy.deny, key)
	}
	hit := call("DiscoverInstances", discover)
	expect(t, hit, 200, "")
	items := hit.body["Instances"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["InstanceId"] != "one" {
		t.Fatal(hit.body)
	}
	expect(t, call("UpdateInstanceCustomHealthStatus", map[string]any{"ServiceId": id, "InstanceId": "one", "Status": "UNHEALTHY"}), 200, "")
	h.now = h.now.Add(29 * time.Second)
	if len(call("DiscoverInstances", discover).body["Instances"].([]any)) != 1 {
		t.Fatal("premature update")
	}
	h.now = h.now.Add(time.Second)
	if len(call("DiscoverInstances", discover).body["Instances"].([]any)) != 0 {
		t.Fatal("health did not advance")
	}
	failopen := maps.Clone(discover)
	failopen["HealthStatus"] = "HEALTHY_OR_ELSE_ALL"
	if len(call("DiscoverInstances", failopen).body["Instances"].([]any)) != 1 {
		t.Fatal("no fail-open result")
	}
	if hit.body["InstancesRevision"] != call("DiscoverInstancesRevision", discover).body["InstancesRevision"] {
		t.Fatal("health changed revision")
	}
	expect(t, call("DeleteService", map[string]any{"Id": id}), 400, "ResourceInUse")
	expect(t, call("DeregisterInstance", map[string]any{"ServiceId": id, "InstanceId": "one"}), 200, "")
	expect(t, call("DeleteService", map[string]any{"Id": id}), 200, "")
	end := call("DeleteNamespace", map[string]any{"Id": ns})
	expect(t, end, 200, "")
	expect(t, call("GetOperation", map[string]any{"OperationId": end.body["OperationId"]}), 200, "")
	h.policy.err = errors.New("policy snapshot unavailable")
	if failed := call("GetOperation", map[string]any{"OperationId": end.body["OperationId"]}); failed.status != 500 {
		t.Fatal(failed)
	}
}

func TestCloudMapDiscoveryFiltersPagingAndBoundaries(t *testing.T) {
	h := newHarness(t, cloudMap)
	cloudMapTestPolicy(h)
	call := func(op string, in map[string]any) reply { return h.json1("servicediscovery", op, in) }
	op := call("CreateHttpNamespace", map[string]any{"Name": "search"})
	expect(t, op, 200, "")
	ns := call("GetOperation", map[string]any{"OperationId": op.body["OperationId"]}).body["Operation"].(map[string]any)["Targets"].(map[string]any)["NAMESPACE"]
	s := call("CreateService", map[string]any{"Name": "items", "NamespaceId": ns, "Type": "HTTP"})
	expect(t, s, 200, "")
	id := s.body["Service"].(map[string]any)["Id"]
	create := func(idValue string, attrs map[string]any) reply {
		return call("RegisterInstance", map[string]any{"ServiceId": id, "InstanceId": idValue, "Attributes": attrs})
	}
	for _, v := range []map[string]any{{"AWS_EC2_INSTANCE_ID": "i-0123456789abcdef0"}, {"AWS_INSTANCE_IPV4": "2001:db8::1"}, {"AWS_INSTANCE_IPV6": "127.0.0.1"}, {"AWS_INSTANCE_PORT": "65536"}, {"AWS_INIT_HEALTH_STATUS": "UNHEALTHY"}} {
		expect(t, create("bad", v), 400, "InvalidInput")
	}
	expect(t, create("apple", map[string]any{"class": "fruit", "color": "red"}), 200, "")
	expect(t, create("pear", map[string]any{"class": "fruit", "color": "green"}), 200, "")
	expect(t, create("peat", map[string]any{"class": "soil", "color": "red"}), 200, "")
	for _, test := range []struct {
		optional string
		count    int
	}{{"green", 1}, {"purple", 2}} {
		result := call("DiscoverInstances", map[string]any{"NamespaceName": "search", "ServiceName": "items", "HealthStatus": "UNHEALTHY", "QueryParameters": map[string]any{"class": "fruit"}, "OptionalParameters": map[string]any{"color": test.optional}})
		expect(t, result, 200, "")
		items := result.body["Instances"].([]any)
		if len(items) != test.count || test.count == 1 && items[0].(map[string]any)["InstanceId"] != "pear" {
			t.Fatal(result.body)
		}
	}
	first := call("ListInstances", map[string]any{"ServiceId": id, "MaxResults": 2})
	expect(t, first, 200, "")
	token := first.body["NextToken"]
	last := call("ListInstances", map[string]any{"ServiceId": id, "NextToken": token})
	expect(t, last, 200, "")
	if len(last.body["Instances"].([]any)) != 1 || last.body["NextToken"] != nil {
		t.Fatal(last.body)
	}
	expect(t, call("GetInstancesHealthStatus", map[string]any{"ServiceId": id, "NextToken": token}), 400, "InvalidInput")
	expect(t, call("GetInstance", map[string]any{"ServiceId": id, "InstanceId": "absent"}), 400, "InstanceNotFound")
	expect(t, call("UpdateInstanceCustomHealthStatus", map[string]any{"ServiceId": id, "InstanceId": "pear", "Status": "UNHEALTHY"}), 400, "CustomHealthNotFound")
	expect(t, call("GetInstancesHealthStatus", map[string]any{"ServiceId": id, "Instances": []any{"pear", "absent"}}), 400, "InstanceNotFound")
	stale := call("DeregisterInstance", map[string]any{"ServiceId": id, "InstanceId": "apple"})
	expect(t, stale, 200, "")
	expect(t, call("ListInstances", map[string]any{"ServiceId": id, "NextToken": token}), 400, "InvalidInput")
	expect(t, call("DiscoverInstances", map[string]any{"NamespaceName": "search", "ServiceName": "items", "OwnerAccount": "111111111111"}), 400, "InvalidInput")
	expect(t, call("CreateService", map[string]any{"Name": "dns", "NamespaceId": ns, "DnsConfig": map[string]any{"DnsRecords": []any{map[string]any{"Type": "A", "TTL": 10}}}}), 400, "InvalidInput")
}
