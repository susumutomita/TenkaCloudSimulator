package catalog

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"
)

type cloudMapFixture struct {
	*harness
	ns, service string
}

func newCloudMapFixture(t *testing.T) *cloudMapFixture {
	t.Helper()
	c := &cloudMapFixture{harness: newHarness(t, cloudMap)}
	return seedCloudMapFixture(c)
}
func seedCloudMapFixture(c *cloudMapFixture) *cloudMapFixture {
	c.t.Helper()
	cloudMapTestPolicy(c.harness)
	op := c.ok("CreateHttpNamespace", map[string]any{"Name": "orchard", "CreatorRequestId": "namespace"})
	c.ns = c.ok("GetOperation", map[string]any{"OperationId": op["OperationId"]})["Operation"].(map[string]any)["Targets"].(map[string]any)["NAMESPACE"].(string)
	c.service = c.ok("CreateService", map[string]any{"Name": "fruit", "NamespaceId": c.ns, "CreatorRequestId": "service", "HealthCheckCustomConfig": map[string]any{"FailureThreshold": 1}})["Service"].(map[string]any)["Id"].(string)
	return c
}
func (c *cloudMapFixture) call(op string, in map[string]any) reply {
	c.t.Helper()
	if in == nil {
		in = map[string]any{}
	}
	return c.json1("servicediscovery", op, in)
}
func (c *cloudMapFixture) ok(op string, in map[string]any) map[string]any {
	c.t.Helper()
	r := c.call(op, in)
	expect(c.t, r, 200, "")
	return r.body
}
func (c *cloudMapFixture) exec(query string, args ...any) {
	c.t.Helper()
	if _, err := c.db.Exec(query, args...); err != nil {
		c.t.Fatal(err)
	}
}
func (c *cloudMapFixture) operationCount() int {
	c.t.Helper()
	var n int
	if err := c.db.QueryRow("SELECT count(*) FROM aws_cloudmap_operations").Scan(&n); err != nil {
		c.t.Fatal(err)
	}
	return n
}
func (c *cloudMapFixture) register(id, token string) map[string]any {
	return map[string]any{"ServiceId": c.service, "InstanceId": id, "CreatorRequestId": token, "Attributes": map[string]any{"fruit": "pear"}}
}

func TestCloudMapRollbackAndRetry(t *testing.T) {
	for _, op := range []string{"CreateHttpNamespace", "CreateService", "UpdateHttpNamespace", "RegisterInstance", "GetInstance", "ListInstances", "DiscoverInstances", "GetInstancesHealthStatus", "UpdateInstanceCustomHealthStatus", "GetOperation", "ListServices", "DeregisterInstance", "DeleteService", "DeleteNamespace"} {
		t.Run(op, func(t *testing.T) {
			// Use the file-backed SQLite driver to interrupt each actual statement,
			// including BEGIN and COMMIT. Retrying after each failure must preserve
			// all tables and eventually publish the complete native outcome once.
			db := newFaultDB(t)
			h := newHarness(t, cloudMap)
			engine, err := New(db.DB, h.engine.cfg, []*Service{cloudMap})
			if err != nil {
				t.Fatal(err)
			}
			h.db = db.DB
			h.engine = engine
			c := seedCloudMapFixture(&cloudMapFixture{harness: h})
			member := c.register("old", "original")
			out := c.ok("RegisterInstance", member)
			input := map[string]any{"ServiceId": c.service, "InstanceId": "old"}
			switch op {
			case "CreateHttpNamespace":
				input = map[string]any{"Name": "other", "CreatorRequestId": "another"}
			case "CreateService":
				input = map[string]any{"Name": "other", "NamespaceId": c.ns, "CreatorRequestId": "another"}
			case "UpdateHttpNamespace":
				input = map[string]any{"Id": c.ns, "Namespace": map[string]any{"Description": "changed"}, "UpdaterRequestId": "u"}
			case "RegisterInstance":
				input = c.register("old", "replacement")
				input["Attributes"] = map[string]any{"fruit": "plum"}
			case "GetOperation":
				input = map[string]any{"OperationId": out["OperationId"]}
			case "GetInstancesHealthStatus", "ListInstances":
				input = map[string]any{"ServiceId": c.service}
			case "DiscoverInstances":
				input = map[string]any{"NamespaceName": "orchard", "ServiceName": "fruit"}
			case "ListServices":
				input = map[string]any{}
			case "UpdateInstanceCustomHealthStatus":
				input["Status"] = "UNHEALTHY"
			case "DeleteService", "DeleteNamespace":
				c.ok("DeregisterInstance", input)
				input = map[string]any{"Id": c.service}
				if op == "DeleteNamespace" {
					c.ok("DeleteService", input)
					input = map[string]any{"Id": c.ns}
				}
			}
			before := db.dump(t)
			for at := int64(1); ; at++ {
				db.arm(at)
				r := c.call(op, input)
				seen := db.faults.seen.Load()
				db.disarm()
				if seen < at {
					expect(t, r, 200, "")
					break
				}
				if r.status != 500 || r.body["OperationId"] != nil || r.body["Instances"] != nil {
					t.Fatalf("storage interruption %d yielded %v", at, r.raw)
				}
				if after := db.dump(t); after != before {
					t.Fatalf("interruption %d changed durable state", at)
				}
			}
		})
	}
}

func TestCloudMapLegacyReceiptAndRetention(t *testing.T) {
	c := newCloudMapFixture(t)
	req := map[string]any{"Name": "orchard", "CreatorRequestId": "namespace"}
	original := c.ok("CreateHttpNamespace", req)["OperationId"]
	arn := c.ok("GetNamespace", map[string]any{"Id": c.ns})["Namespace"].(map[string]any)["Arn"]
	// Recreate the previous catalog's durable fingerprint and namespace row.
	c.exec("DELETE FROM aws_cloudmap_receipts WHERE action='CreateHttpNamespace'")
	c.exec("DELETE FROM aws_cloudmap_operations WHERE id=?", original)
	c.exec("INSERT INTO aws_catalog_idempotency VALUES('servicediscovery','us-east-1','CreateHttpNamespace','namespace',?,?,?)", fingerprint(req, "CreatorRequestId"), arn, c.now.Unix())
	if got := c.ok("CreateHttpNamespace", req)["OperationId"]; got != original {
		t.Fatalf("legacy receipt changed %v -> %v", original, got)
	}
	expect(t, c.call("GetOperation", map[string]any{"OperationId": original}), 400, "OperationNotFound")
	changed := maps.Clone(req)
	changed["Name"] = "plum"
	expect(t, c.call("CreateHttpNamespace", changed), 400, "InvalidInput")
	c.exec("UPDATE aws_catalog_resources SET tags='null' WHERE arn=?", arn)
	expect(t, c.call("CreateHttpNamespace", req), 500, "")
	c.exec("UPDATE aws_catalog_resources SET tags='{}' WHERE arn=?", arn)
	c.exec("UPDATE aws_catalog_resources SET document=json_remove(document,'$.OperationId') WHERE arn=?", arn)
	expect(t, c.call("CreateHttpNamespace", req), 500, "")
	c.exec("UPDATE aws_catalog_resources SET document=json_set(document,'$.OperationId',?) WHERE arn=?", original, arn)
	c.exec("UPDATE aws_catalog_idempotency SET arn='gone' WHERE token='namespace'")
	expect(t, c.call("CreateHttpNamespace", req), 400, "InvalidInput")
	update := map[string]any{"Id": c.ns, "UpdaterRequestId": "u", "Namespace": map[string]any{"Description": "spring"}}
	u := c.ok("UpdateHttpNamespace", update)
	if again := c.ok("UpdateHttpNamespace", update); !reflect.DeepEqual(u, again) {
		t.Fatal(again)
	}
	r := c.register("ripe", "r")
	saved := c.ok("RegisterInstance", r)
	c.now = c.now.Add(24*time.Hour - time.Millisecond)
	if again := c.ok("RegisterInstance", r); !reflect.DeepEqual(saved, again) {
		t.Fatal(again)
	}
	c.now = c.now.Add(time.Millisecond)
	expect(t, c.call("GetOperation", map[string]any{"OperationId": saved["OperationId"]}), 400, "OperationNotFound")
	next := c.ok("RegisterInstance", r)
	if next["OperationId"] == saved["OperationId"] || c.operationCount() != 1 {
		t.Fatal(next)
	}
	if got := c.ok("GetInstance", map[string]any{"ServiceId": c.service, "InstanceId": "ripe"})["Instance"].(map[string]any)["Attributes"].(map[string]any)["fruit"]; got != "pear" {
		t.Fatal(got)
	}
}

func TestCloudMapGuardedReadsAndAccess(t *testing.T) {
	c := newCloudMapFixture(t)
	svc := map[string]any{"Id": c.service}
	service := c.ok("GetService", svc)["Service"].(map[string]any)
	arn := service["Arn"].(string)
	if v := c.ok("GetService", map[string]any{"Id": arn})["Service"].(map[string]any)["Id"]; v != c.service {
		t.Fatal(v)
	}
	expect(t, c.call("GetService", map[string]any{"Id": strings.Replace(arn, "000000000000", "222222222222", 1)}), 400, "ServiceNotFound")
	req := c.register("old", "r")
	c.ok("RegisterInstance", req)
	// Per-action IAM failures do not expose visible parents or members.
	for _, item := range []struct {
		op string
		in map[string]any
	}{
		{"GetService", svc}, {"ListServices", nil}, {"GetOperation", map[string]any{"OperationId": "unknown"}},
		{"DiscoverInstances", map[string]any{"NamespaceName": "missing", "ServiceName": "fruit"}},
		{"GetInstance", map[string]any{"ServiceId": c.service, "InstanceId": "old"}}, {"DeleteService", svc},
		{"CreateHttpNamespace", map[string]any{"Name": "missing"}},
	} {
		action := "servicediscovery:" + item.op
		c.policy.deny[action] = true
		expect(t, c.call(item.op, item.in), 403, "AccessDeniedException")
		delete(c.policy.deny, action)
	}
	snap := c.engine.cfg.AuthorizeSnapshot
	c.engine.cfg.AuthorizeSnapshot = nil
	expect(t, c.call("ListServices", nil), 500, "")
	c.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) { return nil, nil }
	expect(t, c.call("DeleteService", svc), 500, "")
	c.engine.cfg.AuthorizeSnapshot = snap
	c.policy.deny["servicediscovery:TagResource"] = true
	tagged := map[string]any{"Name": "pears", "NamespaceId": c.ns, "Tags": []any{map[string]any{"Key": "fruit", "Value": "pear"}}}
	expect(t, c.call("CreateService", tagged), 403, "AccessDeniedException")
	delete(c.policy.deny, "servicediscovery:TagResource")
	c.ok("CreateService", tagged)
	tags := tagged["Tags"].([]any)
	tagged["Tags"] = append(tags, tags[0])
	expect(t, c.call("CreateService", tagged), 400, "InvalidInput")
	c.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		return func(_ string, resource string) string {
			if strings.Contains(resource, ":service/") {
				return "explicit-deny"
			}
			return "allowed"
		}, nil
	}
	expect(t, c.call("CreateService", map[string]any{"NamespaceId": c.ns, "Name": "unauthorized"}), 403, "AccessDeniedException")
	c.engine.cfg.AuthorizeSnapshot = snap
	expect(t, c.call("DeleteNamespace", map[string]any{"Id": c.ns}), 400, "ResourceInUse")
	expect(t, c.call("CreateHttpNamespace", map[string]any{"Name": "orchard"}), 400, "NamespaceAlreadyExists")
	expect(t, c.call("CreateService", map[string]any{"Name": "fruit", "NamespaceId": c.ns}), 400, "ServiceAlreadyExists")
	expect(t, c.call("CreateService", map[string]any{"Name": "missing", "NamespaceId": "ns-missing"}), 400, "NamespaceNotFound")
	expect(t, c.call("CreateService", map[string]any{"Name": "too-slow", "NamespaceId": c.ns, "HealthCheckCustomConfig": map[string]any{"FailureThreshold": 2}}), 400, "InvalidInput")
	for _, i := range []map[string]any{{"NamespaceName": "missing", "ServiceName": "fruit"}, {"NamespaceName": "orchard", "ServiceName": "absent"}} {
		code := "NamespaceNotFound"
		if i["NamespaceName"] == "orchard" {
			code = "ServiceNotFound"
		}
		expect(t, c.call("DiscoverInstances", i), 400, code)
	}
	filter := map[string]any{"Name": "NAMESPACE_ID", "Values": []any{c.ns}, "Condition": "EQ"}
	list := map[string]any{"Filters": []any{filter}, "MaxResults": 1}
	first := c.ok("ListServices", list)
	if len(first["Services"].([]any)) != 1 || first["NextToken"] == nil {
		t.Fatal(first)
	}
	list["NextToken"] = first["NextToken"]
	last := c.ok("ListServices", list)
	if len(last["Services"].([]any)) != 1 || last["NextToken"] != nil {
		t.Fatal(last)
	}
	list["Filters"] = []any{filter, filter}
	expect(t, c.call("ListServices", list), 400, "InvalidInput")
	filter["Condition"] = "BEGINS_WITH"
	list["Filters"] = []any{filter}
	expect(t, c.call("ListServices", list), 400, "InvalidInput")
}

func TestCloudMapStoredDataAndReadRecovery(t *testing.T) {
	c := newCloudMapFixture(t)
	c.ok("RegisterInstance", c.register("a", "first"))
	c.ok("RegisterInstance", c.register("b", "second"))
	list := map[string]any{"ServiceId": c.service}
	want := c.ok("ListInstances", list)
	c.exec("UPDATE aws_cloudmap_instances SET attributes='null' WHERE id='b'")
	for _, item := range []struct {
		op string
		in map[string]any
	}{
		{"ListInstances", list}, {"GetInstancesHealthStatus", list}, {"DiscoverInstances", map[string]any{"NamespaceName": "orchard", "ServiceName": "fruit"}},
	} {
		r := c.call(item.op, item.in)
		expect(t, r, 500, "")
		if r.body["Instances"] != nil || r.body["Status"] != nil || r.body["NextToken"] != nil {
			t.Fatal(r.body)
		}
	}
	c.exec(`UPDATE aws_cloudmap_instances SET attributes='{"fruit":"pear"}' WHERE id='b'`)
	if got := c.ok("ListInstances", list); !reflect.DeepEqual(want, got) {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		table, op string
		in        map[string]any
	}{
		{"aws_cloudmap_instances", "ListInstances", list}, {"aws_cloudmap_instances", "DeleteService", map[string]any{"Id": c.service}},
		{"aws_cloudmap_receipts", "RegisterInstance", c.register("b", "second")}, {"aws_cloudmap_operations", "GetOperation", map[string]any{"OperationId": "missing"}},
		{"aws_cloudmap_key", "ListServices", nil}, {"aws_catalog_idempotency", "CreateHttpNamespace", map[string]any{"Name": "new", "CreatorRequestId": "fresh"}},
		{"aws_catalog_resources", "ListServices", nil}, {"aws_catalog_resources", "DiscoverInstances", map[string]any{"NamespaceName": "orchard", "ServiceName": "fruit"}},
	} {
		c.exec("ALTER TABLE " + tc.table + " RENAME TO unavailable_table")
		r := c.call(tc.op, tc.in)
		expect(t, r, 500, "")
		if r.body["OperationId"] != nil || r.body["Services"] != nil {
			t.Fatal(r.body)
		}
		c.exec("ALTER TABLE unavailable_table RENAME TO " + tc.table)
	}
	for _, result := range []string{"{}", "null", "not-json"} {
		c.exec("UPDATE aws_cloudmap_receipts SET result=? WHERE action='RegisterInstance' AND token='first'", result)
		r := c.call("RegisterInstance", c.register("a", "first"))
		expect(t, r, 500, "")
		if r.body["OperationId"] != nil {
			t.Fatal(r.body)
		}
	}
	c.exec("UPDATE aws_cloudmap_receipts SET result='{}' WHERE action='CreateService'")
	expect(t, c.call("CreateService", map[string]any{"Name": "fruit", "NamespaceId": c.ns, "CreatorRequestId": "service", "HealthCheckCustomConfig": map[string]any{"FailureThreshold": 1}}), 500, "")
	if got := c.ok("ListInstances", list); !reflect.DeepEqual(want, got) {
		t.Fatal(got)
	}
}

func TestCloudMapResourceAndStorageBudgets(t *testing.T) {
	c := newCloudMapFixture(t)
	for i := 0; i < 100; i++ {
		c.ok("RegisterInstance", c.register(fmt.Sprintf("tree-%d", i), fmt.Sprintf("r-%d", i)))
	}
	expect(t, c.call("RegisterInstance", c.register("extra", "next")), 400, "ResourceLimitExceeded")
	c.ok("RegisterInstance", c.register("tree-0", "replacement"))
	c.ok("DeregisterInstance", map[string]any{"ServiceId": c.service, "InstanceId": "tree-0"})
	c.ok("RegisterInstance", c.register("extra", "next"))
	for i := 0; i < 49; i++ {
		c.ok("CreateHttpNamespace", map[string]any{"Name": fmt.Sprintf("garden-%d", i)})
	}
	expect(t, c.call("CreateHttpNamespace", map[string]any{"Name": "orchard-full"}), 400, "ResourceLimitExceeded")
	// Reach the per-team receipt limit without requiring ten thousand HTTP requests.
	c.exec(`WITH RECURSIVE n(i) AS(VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<10000-(SELECT count(*) FROM aws_cloudmap_operations)-(SELECT count(*) FROM aws_cloudmap_receipts)) INSERT INTO aws_cloudmap_operations SELECT 'us-east-1',printf('seed-%d',i),?,'','','CREATE_NAMESPACE',? FROM n`, c.ns, c.now.UnixMilli())
	before := c.operationCount()
	req := c.register("tree-2", "full")
	expect(t, c.call("RegisterInstance", req), 400, "ResourceLimitExceeded")
	if c.operationCount() != before {
		t.Fatal("failed update published an operation")
	}
	c.exec("DELETE FROM aws_cloudmap_operations WHERE id LIKE 'seed-%'")
	c.ok("RegisterInstance", req)
}

func TestCloudMapHealthPagingUpdatesAndDiscovery(t *testing.T) {
	c := newCloudMapFixture(t)
	for _, id := range []string{"pear", "plum"} {
		req := c.register(id, id)
		req["Attributes"] = map[string]any{"color": id, "AWS_INIT_HEALTH_STATUS": "UNHEALTHY"}
		o := c.ok("RegisterInstance", req)
		targets := c.ok("GetOperation", map[string]any{"OperationId": o["OperationId"]})["Operation"].(map[string]any)["Targets"].(map[string]any)
		if targets["INSTANCE"] != id || targets["SERVICE"] != c.service || targets["NAMESPACE"] != c.ns {
			t.Fatal(targets)
		}
		action := "servicediscovery:GetOperation arn:aws:servicediscovery:us-east-1:000000000000:namespace/" + c.ns
		c.policy.deny[action] = true
		expect(t, c.call("GetOperation", map[string]any{"OperationId": o["OperationId"]}), 403, "AccessDeniedException")
		delete(c.policy.deny, action)
	}
	health := map[string]any{"ServiceId": c.service, "Instances": []any{"pear"}}
	if got := c.ok("GetInstancesHealthStatus", health)["Status"].(map[string]any)["pear"]; got != "UNHEALTHY" {
		t.Fatal(got)
	}
	health["MaxResults"] = 1
	expect(t, c.call("GetInstancesHealthStatus", health), 400, "InvalidInput")
	delete(health, "Instances")
	first := c.ok("GetInstancesHealthStatus", health)
	health["NextToken"] = first["NextToken"]
	last := c.ok("GetInstancesHealthStatus", health)
	if len(first["Status"].(map[string]any)) != 1 || len(last["Status"].(map[string]any)) != 1 || last["NextToken"] != nil {
		t.Fatal(first, last)
	}
	find := map[string]any{"NamespaceName": "orchard", "ServiceName": "fruit", "HealthStatus": "HEALTHY_OR_ELSE_ALL", "OptionalParameters": map[string]any{"color": "plum"}}
	items := c.ok("DiscoverInstances", find)["Instances"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["InstanceId"] != "plum" {
		t.Fatal(items)
	}
	set := map[string]any{"ServiceId": c.service, "InstanceId": "pear", "Status": "HEALTHY"}
	c.ok("UpdateInstanceCustomHealthStatus", set)
	c.now = c.now.Add(18 * time.Second)
	c.ok("UpdateInstanceCustomHealthStatus", set)
	replace := c.register("pear", "replacement")
	c.ok("RegisterInstance", replace)
	c.now = c.now.Add(12 * time.Second)
	if got := c.ok("GetInstancesHealthStatus", map[string]any{"ServiceId": c.service, "Instances": []any{"pear"}})["Status"].(map[string]any)["pear"]; got != "HEALTHY" {
		t.Fatal("replay or edit postponed health", got)
	}
	replace["Attributes"] = map[string]any{"color": "new"}
	expect(t, c.call("RegisterInstance", replace), 400, "InvalidInput")
	oversized := c.register("new", "too-big")
	attrs := map[string]any{}
	for i := range 12 {
		attrs[fmt.Sprintf("key-%d", i)] = strings.Repeat("x", 736)
	}
	oversized["Attributes"] = attrs
	expect(t, c.call("RegisterInstance", oversized), 400, "InvalidInput")
	attrs = map[string]any{}
	for i := range 31 {
		attrs[fmt.Sprintf("key-%d", i)] = "x"
	}
	oversized["Attributes"] = attrs
	expect(t, c.call("RegisterInstance", oversized), 400, "InvalidInput")
	for _, item := range []struct {
		op string
		in map[string]any
	}{
		{"GetInstance", map[string]any{"ServiceId": "srv-missing", "InstanceId": "old"}}, {"DeleteService", map[string]any{"Id": "srv-missing"}},
	} {
		expect(t, c.call(item.op, item.in), 400, "ServiceNotFound")
	}
}

func TestCloudMapStorageReadScansAndCounters(t *testing.T) {
	c := newCloudMapFixture(t)
	c.ok("RegisterInstance", c.register("a", "one"))
	c.ok("RegisterInstance", c.register("b", "two"))
	saved := c.ok("GetService", map[string]any{"Id": c.service})
	c.exec("UPDATE aws_catalog_resources SET tags='null' WHERE id=?", c.service)
	for _, item := range []struct {
		op string
		in map[string]any
	}{
		{"ListServices", nil}, {"CreateService", map[string]any{"Name": "new", "NamespaceId": c.ns}}, {"DiscoverInstances", map[string]any{"NamespaceName": "orchard", "ServiceName": "fruit"}},
	} {
		r := c.call(item.op, item.in)
		expect(t, r, 500, "")
		if r.body["Services"] != nil || r.body["Instances"] != nil {
			t.Fatal(r.body)
		}
	}
	c.exec("UPDATE aws_catalog_resources SET tags='{}' WHERE id=?", c.service)
	if got := c.ok("GetService", map[string]any{"Id": c.service}); !reflect.DeepEqual(got, saved) {
		t.Fatal(got)
	}
	// A stored row that cannot be scanned must not return the valid first member.
	c.exec("UPDATE aws_cloudmap_instances SET due='invalid timestamp' WHERE id='b'")
	expect(t, c.call("ListInstances", map[string]any{"ServiceId": c.service}), 500, "")
	c.exec("UPDATE aws_cloudmap_instances SET due=0 WHERE id='b'")
	c.exec("UPDATE aws_catalog_resources SET document=json_set(document,'$.InstanceCount',0) WHERE id=?", c.service)
	expect(t, c.call("DeregisterInstance", map[string]any{"ServiceId": c.service, "InstanceId": "b"}), 500, "")
	c.ok("GetInstance", map[string]any{"ServiceId": c.service, "InstanceId": "b"})
	c.exec("UPDATE aws_catalog_resources SET document=json_set(document,'$.InstanceCount',2) WHERE id=?", c.service)
	c.ok("DeregisterInstance", map[string]any{"ServiceId": c.service, "InstanceId": "b"})
}
