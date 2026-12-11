package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type memDBLab struct {
	*harness
}

func newMemDBLab(t *testing.T) *memDBLab {
	h := newHarness(t, memoryDB)
	// A clock with milliseconds, so a transition bound compared in seconds fails.
	h.now = h.now.Add(123 * time.Millisecond)
	return &memDBLab{h}
}

func (l *memDBLab) in(region, op string, input map[string]any) reply {
	l.t.Helper()
	b := l.binding("memorydb")
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-"+b.model.Metadata.JSONVersion)
	sign(req, b.signingName(), region)
	return l.do(req)
}

func (l *memDBLab) call(op string, input map[string]any) reply {
	l.t.Helper()
	return l.in("us-east-1", op, input)
}

func (l *memDBLab) ok(op string, input map[string]any) map[string]any {
	l.t.Helper()
	r := l.call(op, input)
	expect(l.t, r, 200, "")
	return r.body
}

func (l *memDBLab) settle() { l.now = l.now.Add(memDBTransitionMS * time.Millisecond) }

func (l *memDBLab) user(name string) {
	l.t.Helper()
	l.ok("CreateUser", map[string]any{"UserName": name, "AccessString": "on ~app:* +@read", "AuthenticationMode": map[string]any{"Type": "iam"}})
}

func (l *memDBLab) acl(name string, users ...string) {
	l.t.Helper()
	in := map[string]any{"ACLName": name}
	if len(users) > 0 {
		in["UserNames"] = users
	}
	l.ok("CreateACL", in)
}

func (l *memDBLab) cluster(name string, extra map[string]any) map[string]any {
	l.t.Helper()
	in := map[string]any{"ClusterName": name, "NodeType": "db.t4g.small", "ACLName": "open-access"}
	for k, v := range extra {
		if v == nil {
			delete(in, k)
			continue
		}
		in[k] = v
	}
	return l.ok("CreateCluster", in)["Cluster"].(map[string]any)
}

func (l *memDBLab) describe(name string) map[string]any {
	l.t.Helper()
	return l.ok("DescribeClusters", map[string]any{"ClusterName": name})["Clusters"].([]any)[0].(map[string]any)
}

func (l *memDBLab) aclView(name string) map[string]any {
	l.t.Helper()
	return l.ok("DescribeACLs", map[string]any{"ACLName": name})["ACLs"].([]any)[0].(map[string]any)
}

func (l *memDBLab) userView(name string) map[string]any {
	l.t.Helper()
	return l.ok("DescribeUsers", map[string]any{"UserName": name})["Users"].([]any)[0].(map[string]any)
}

// snapshot renders every MemoryDB row so a refused call can be shown to change nothing.
func (l *memDBLab) snapshot() string {
	l.t.Helper()
	rows, err := l.db.Query("SELECT kind, name, document, tags, generation FROM aws_catalog_resources WHERE service='memorydb' ORDER BY seq")
	if err != nil {
		l.t.Fatal(err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var kind, name, doc, tags string
		var gen int64
		if err := rows.Scan(&kind, &name, &doc, &tags, &gen); err != nil {
			l.t.Fatal(err)
		}
		fmt.Fprintf(&out, "%s %s %s %s %d\n", kind, name, doc, tags, gen)
	}
	return out.String()
}

func (l *memDBLab) refused(op string, input map[string]any, status int, code string) {
	l.t.Helper()
	before := l.snapshot()
	expect(l.t, l.call(op, input), status, code)
	if after := l.snapshot(); after != before {
		l.t.Fatalf("%s refused with %s changed the store:\n%s\n%s", op, code, before, after)
	}
}

func names(list any, member string) []string {
	var out []string
	for _, item := range list.([]any) {
		out = append(out, item.(map[string]any)[member].(string))
	}
	return out
}

func TestMemoryDBClusterLifecycleIsEvaluatedAgainstTheClock(t *testing.T) {
	l := newMemDBLab(t)
	l.ok("CreateSubnetGroup", map[string]any{"SubnetGroupName": "net", "SubnetIds": []any{"subnet-1", "subnet-2"}})
	l.ok("CreateParameterGroup", map[string]any{"ParameterGroupName": "params", "Family": "memorydb_valkey7"})
	l.user("reader")
	l.acl("readers", "reader")
	if got := l.aclView("readers"); got["Status"] != "creating" {
		t.Fatalf("new ACL %v", got)
	}
	in := map[string]any{"ClusterName": "Orders", "ACLName": "readers", "SubnetGroupName": "net", "ParameterGroupName": "params",
		"Description": "orders", "SecurityGroupIds": []any{"sg-1"}, "MaintenanceWindow": "sun:23:00-mon:01:30", "Tags": []any{map[string]any{"Key": "team", "Value": "a"}}}
	// A creating ACL cannot be associated yet.
	l.refused("CreateCluster", map[string]any{"ClusterName": "orders", "NodeType": "db.t4g.small", "ACLName": "readers"}, 400, "InvalidACLStateFault")
	l.now = l.now.Add((memDBTransitionMS - 1) * time.Millisecond)
	if got := l.aclView("readers")["Status"]; got != "creating" {
		t.Fatalf("ACL settled early: %v", got)
	}
	l.now = l.now.Add(time.Millisecond)
	if got := l.aclView("readers")["Status"]; got != "active" {
		t.Fatalf("ACL did not settle: %v", got)
	}
	c := l.cluster("Orders", in)
	if c["Name"] != "orders" || c["ARN"] != "arn:aws:memorydb:us-east-1:000000000000:cluster/orders" || c["Status"] != "creating" ||
		c["Engine"] != "valkey" || c["EngineVersion"] != "7.2" || fmt.Sprint(c["NumberOfShards"]) != "1" || c["TLSEnabled"] != true ||
		c["DataTiering"] != "false" || c["NetworkType"] != "ipv4" || c["SubnetGroupName"] != "net" || c["ParameterGroupName"] != "params" ||
		c["ClusterEndpoint"] != nil || c["Shards"] != nil {
		t.Fatalf("created cluster %v", c)
	}
	if groups := c["SecurityGroups"].([]any); len(groups) != 1 || groups[0].(map[string]any)["SecurityGroupId"] != "sg-1" {
		t.Fatalf("security groups %v", c["SecurityGroups"])
	}
	l.refused("CreateCluster", map[string]any{"ClusterName": "ORDERS", "NodeType": "db.t4g.small", "ACLName": "open-access"}, 400, "ClusterAlreadyExistsFault")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "orders", "Description": "x"}, 400, "InvalidClusterStateFault")
	if got := l.aclView("readers")["Clusters"]; !slices.Equal(names2(got), []string{"orders"}) {
		t.Fatalf("ACL clusters %v", got)
	}
	l.now = l.now.Add((memDBTransitionMS - 1) * time.Millisecond)
	if got := l.describe("ORDERS")["Status"]; got != "creating" {
		t.Fatalf("cluster settled early: %v", got)
	}
	l.now = l.now.Add(time.Millisecond)
	if got := l.describe("orders")["Status"]; got != "available" {
		t.Fatalf("cluster did not settle: %v", got)
	}
	l.now = l.now.Add(24 * 365 * time.Hour)
	if got := l.describe("orders")["Status"]; got != "available" {
		t.Fatal("an available cluster must stay available")
	}
	// A request that changes nothing leaves the cluster available.
	if got := l.ok("UpdateCluster", map[string]any{"ClusterName": "orders", "Description": "orders"})["Cluster"].(map[string]any)["Status"]; got != "available" {
		t.Fatalf("no-op update %v", got)
	}
	up := l.ok("UpdateCluster", map[string]any{"ClusterName": "orders", "NodeType": "db.r7g.large", "ReplicaConfiguration": map[string]any{"ReplicaCount": 2},
		"ShardConfiguration": map[string]any{"ShardCount": 3}, "SecurityGroupIds": []any{"sg-2", "sg-3"}})["Cluster"].(map[string]any)
	if up["Status"] != "updating" || up["NodeType"] != "db.r7g.large" || fmt.Sprint(up["NumberOfShards"]) != "3" || len(up["SecurityGroups"].([]any)) != 2 {
		t.Fatalf("updated cluster %v", up)
	}
	l.refused("UpdateCluster", map[string]any{"ClusterName": "orders", "Description": "y"}, 400, "InvalidClusterStateFault")
	l.settle()
	// Resources a cluster names cannot be deleted under it.
	l.refused("DeleteSubnetGroup", map[string]any{"SubnetGroupName": "net"}, 400, "SubnetGroupInUseFault")
	l.refused("DeleteParameterGroup", map[string]any{"ParameterGroupName": "params"}, 400, "InvalidParameterGroupStateFault")
	l.refused("DeleteACL", map[string]any{"ACLName": "readers"}, 400, "InvalidACLStateFault")
	// A second period: an update after the first one settled also settles.
	expect(t, l.call("UpdateCluster", map[string]any{"ClusterName": "orders", "Description": "second"}), 200, "")
	l.settle()
	if got := l.describe("orders"); got["Status"] != "available" || got["Description"] != "second" {
		t.Fatalf("second update %v", got)
	}
	gone := l.ok("DeleteCluster", map[string]any{"ClusterName": "orders"})["Cluster"].(map[string]any)
	if gone["Status"] != "deleting" || gone["Name"] != "orders" {
		t.Fatalf("deleted cluster %v", gone)
	}
	expect(t, l.call("DescribeClusters", map[string]any{"ClusterName": "orders"}), 400, "ClusterNotFoundFault")
	expect(t, l.call("DeleteCluster", map[string]any{"ClusterName": "orders"}), 400, "ClusterNotFoundFault")
	// The cluster row and its tags are gone; the names it used are free again.
	var left int
	_ = l.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='memorydb' AND kind='cluster'").Scan(&left)
	if left != 0 {
		t.Fatal("a deleted cluster must leave no row")
	}
	expect(t, l.call("DeleteACL", map[string]any{"ACLName": "readers"}), 200, "")
	expect(t, l.call("DeleteSubnetGroup", map[string]any{"SubnetGroupName": "net"}), 200, "")
	expect(t, l.call("DeleteParameterGroup", map[string]any{"ParameterGroupName": "params"}), 200, "")
}

func names2(v any) []string {
	var out []string
	for _, s := range v.([]any) {
		out = append(out, s.(string))
	}
	return out
}

func TestMemoryDBBuiltInOpenAccessACLAndDefaultUser(t *testing.T) {
	l := newMemDBLab(t)
	acls := l.ok("DescribeACLs", map[string]any{})["ACLs"].([]any)
	open := acls[0].(map[string]any)
	if len(acls) != 1 || open["Name"] != "open-access" || open["Status"] != "active" || !slices.Equal(names2(open["UserNames"]), []string{"default"}) ||
		open["ARN"] != "arn:aws:memorydb:us-east-1:000000000000:acl/open-access" {
		t.Fatalf("built-in ACLs %v", acls)
	}
	user := l.userView("default")
	if user["AccessString"] != memDBDefaultAccess || user["Authentication"].(map[string]any)["Type"] != "no-password" || !slices.Equal(names2(user["ACLNames"]), []string{"open-access"}) {
		t.Fatalf("default user %v", user)
	}
	// Nothing is stored for the built-ins.
	if got := l.snapshot(); got != "" {
		t.Fatalf("built-ins were stored: %s", got)
	}
	l.user("app")
	l.refused("CreateACL", map[string]any{"ACLName": "open-access"}, 400, "ACLAlreadyExistsFault")
	l.refused("CreateACL", map[string]any{"ACLName": "mine", "UserNames": []any{"default"}}, 400, "InvalidParameterValueException")
	l.refused("UpdateACL", map[string]any{"ACLName": "open-access", "UserNamesToAdd": []any{"app"}}, 400, "InvalidParameterValueException")
	l.refused("DeleteACL", map[string]any{"ACLName": "open-access"}, 400, "InvalidParameterValueException")
	l.refused("UpdateUser", map[string]any{"UserName": "default", "AccessString": "off"}, 400, "InvalidParameterValueException")
	l.refused("DeleteUser", map[string]any{"UserName": "default"}, 400, "InvalidParameterValueException")
	l.refused("CreateUser", map[string]any{"UserName": "default", "AccessString": "on", "AuthenticationMode": map[string]any{"Type": "iam"}}, 400, "InvalidParameterValueException")
	for _, arn := range []string{"arn:aws:memorydb:us-east-1:000000000000:acl/open-access", "arn:aws:memorydb:us-east-1:000000000000:user/default"} {
		l.refused("TagResource", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}, 400, "InvalidParameterValueException")
		l.refused("UntagResource", map[string]any{"ResourceArn": arn, "TagKeys": []any{"k"}}, 400, "InvalidParameterValueException")
		if got := l.ok("ListTags", map[string]any{"ResourceArn": arn})["TagList"].([]any); len(got) != 0 {
			t.Fatalf("built-in tags %v", got)
		}
		l.policy.deny = map[string]bool{"memorydb:ListTags " + arn: true}
		expect(t, l.call("ListTags", map[string]any{"ResourceArn": arn}), 403, "AccessDeniedException")
		l.policy.deny = map[string]bool{}
	}
	// A cluster without TLS must use open-access; an empty ACL needs TLS.
	l.acl("empty")
	l.settle()
	l.refused("CreateCluster", map[string]any{"ClusterName": "plain", "NodeType": "db.t4g.small", "ACLName": "empty", "TLSEnabled": false}, 400, "InvalidParameterCombinationException")
	plain := l.cluster("plain", map[string]any{"TLSEnabled": false})
	if plain["TLSEnabled"] != false || plain["ACLName"] != "open-access" {
		t.Fatalf("plain cluster %v", plain)
	}
	l.cluster("secure", map[string]any{"ACLName": "empty"})
	l.settle()
	l.refused("UpdateCluster", map[string]any{"ClusterName": "plain", "ACLName": "empty"}, 400, "InvalidParameterCombinationException")
	if got := l.aclView("open-access")["Clusters"]; !slices.Equal(names2(got), []string{"plain"}) {
		t.Fatalf("open-access clusters %v", got)
	}
	// A TLS cluster can move between ACLs; the ACL's cluster list follows.
	up := l.ok("UpdateCluster", map[string]any{"ClusterName": "secure", "ACLName": "open-access"})["Cluster"].(map[string]any)
	if up["ACLName"] != "open-access" || len(l.aclView("empty")["Clusters"].([]any)) != 0 {
		t.Fatalf("moved cluster %v", up)
	}
	l.settle()
	l.refused("UpdateCluster", map[string]any{"ClusterName": "secure", "ACLName": "missing"}, 400, "ACLNotFoundFault")
}

func TestMemoryDBACLMembershipFollowsUsersAndACLs(t *testing.T) {
	l := newMemDBLab(t)
	for _, u := range []string{"ann", "bob", "cy"} {
		l.user(u)
	}
	l.refused("CreateACL", map[string]any{"ACLName": "team", "UserNames": []any{"ann", "missing"}}, 400, "UserNotFoundFault")
	l.refused("CreateACL", map[string]any{"ACLName": "team", "UserNames": []any{"ann", "ann"}}, 400, "DuplicateUserNameFault")
	l.acl("team", "ann", "bob")
	l.refused("CreateACL", map[string]any{"ACLName": "team"}, 400, "ACLAlreadyExistsFault")
	l.acl("ops", "ann")
	if got := l.userView("ann")["ACLNames"]; !slices.Equal(names2(got), []string{"team", "ops"}) {
		t.Fatalf("ann ACLs %v", got)
	}
	l.refused("UpdateACL", map[string]any{"ACLName": "team", "UserNamesToAdd": []any{"cy"}}, 400, "InvalidACLStateFault")
	l.settle()
	l.refused("UpdateACL", map[string]any{"ACLName": "team", "UserNamesToAdd": []any{"ann"}}, 400, "DuplicateUserNameFault")
	l.refused("UpdateACL", map[string]any{"ACLName": "team", "UserNamesToAdd": []any{"cy", "cy"}}, 400, "DuplicateUserNameFault")
	l.refused("UpdateACL", map[string]any{"ACLName": "team", "UserNamesToRemove": []any{"default"}}, 400, "InvalidParameterValueException")
	l.refused("UpdateACL", map[string]any{"ACLName": "team", "UserNamesToAdd": []any{"cy"}, "UserNamesToRemove": []any{"cy"}}, 400, "InvalidParameterCombinationException")
	l.refused("UpdateACL", map[string]any{"ACLName": "team", "UserNamesToRemove": []any{"cy"}}, 400, "InvalidParameterValueException")
	l.refused("UpdateACL", map[string]any{"ACLName": "team", "UserNamesToAdd": []any{"cy", "zed"}}, 400, "UserNotFoundFault")
	l.refused("UpdateACL", map[string]any{"ACLName": "nope", "UserNamesToAdd": []any{"cy"}}, 400, "ACLNotFoundFault")
	acl := l.ok("UpdateACL", map[string]any{"ACLName": "team", "UserNamesToAdd": []any{"cy"}, "UserNamesToRemove": []any{"bob"}})["ACL"].(map[string]any)
	if acl["Status"] != "modifying" || !slices.Equal(names2(acl["UserNames"]), []string{"ann", "cy"}) {
		t.Fatalf("updated ACL %v", acl)
	}
	if len(l.userView("bob")["ACLNames"].([]any)) != 0 || !slices.Equal(names2(l.userView("cy")["ACLNames"]), []string{"team"}) {
		t.Fatal("user ACL names did not follow the update")
	}
	l.settle()
	// Deleting a user removes it from every ACL.
	deleted := l.ok("DeleteUser", map[string]any{"UserName": "ann"})["User"].(map[string]any)
	if deleted["Status"] != "deleting" || !slices.Equal(names2(deleted["ACLNames"]), []string{"team", "ops"}) {
		t.Fatalf("deleted user %v", deleted)
	}
	if !slices.Equal(names2(l.aclView("team")["UserNames"]), []string{"cy"}) || len(l.aclView("ops")["UserNames"].([]any)) != 0 {
		t.Fatal("a deleted user stayed in an ACL")
	}
	expect(t, l.call("DeleteUser", map[string]any{"UserName": "ann"}), 400, "UserNotFoundFault")
	// Deleting an ACL removes it from its users.
	expect(t, l.call("DeleteACL", map[string]any{"ACLName": "team"}), 200, "")
	if len(l.userView("cy")["ACLNames"].([]any)) != 0 {
		t.Fatal("a deleted ACL stayed on a user")
	}
	expect(t, l.call("DescribeACLs", map[string]any{"ACLName": "team"}), 400, "ACLNotFoundFault")
	expect(t, l.call("DeleteACL", map[string]any{"ACLName": "team"}), 400, "ACLNotFoundFault")
	expect(t, l.call("DescribeUsers", map[string]any{"UserName": "ann"}), 400, "UserNotFoundFault")
}

func TestMemoryDBNamesFollowTheDocumentedConstraints(t *testing.T) {
	l := newMemDBLab(t)
	long := "a" + strings.Repeat("b", 39)
	for _, bad := range []string{"a--b", "a-", "1a", long + "c", "a_b", ""} {
		l.refused("CreateCluster", map[string]any{"ClusterName": bad, "NodeType": "db.t4g.small", "ACLName": "open-access"}, 400, "InvalidParameterValueException")
		l.refused("CreateACL", map[string]any{"ACLName": bad}, 400, "")
		l.refused("CreateUser", map[string]any{"UserName": bad, "AccessString": "on", "AuthenticationMode": map[string]any{"Type": "iam"}}, 400, "")
	}
	l.cluster(long, nil)
	l.acl("a-b1")
	l.user(long)
}

func TestMemoryDBClusterSettingsFollowTheDocumentation(t *testing.T) {
	l := newMemDBLab(t)
	base := func(extra map[string]any) map[string]any {
		in := map[string]any{"ClusterName": "c", "NodeType": "db.t4g.small", "ACLName": "open-access"}
		for k, v := range extra {
			in[k] = v
		}
		return in
	}
	cases := []struct {
		extra map[string]any
		code  string
	}{
		{map[string]any{"NodeType": "db.m5.large"}, "InvalidParameterValueException"},
		{map[string]any{"EngineVersion": "6.2.6"}, "InvalidParameterValueException"},
		{map[string]any{"Engine": "valkey", "EngineVersion": "7.3"}, "InvalidParameterValueException"},
		{map[string]any{"Engine": "redis", "EngineVersion": "7.2"}, "InvalidParameterValueException"},
		{map[string]any{"Engine": "memcached"}, "InvalidParameterValueException"},
		{map[string]any{"NodeType": "db.r6gd.xlarge"}, "InvalidParameterCombinationException"},
		{map[string]any{"NodeType": "db.r6gd.xlarge", "DataTiering": false}, "InvalidParameterCombinationException"},
		{map[string]any{"DataTiering": true}, "InvalidParameterCombinationException"},
		{map[string]any{"NumReplicasPerShard": 6}, "InvalidParameterValueException"},
		{map[string]any{"NumReplicasPerShard": -1}, "InvalidParameterValueException"},
		{map[string]any{"NumShards": 0}, "InvalidParameterValueException"},
		{map[string]any{"NumShards": 46}, "NodeQuotaForClusterExceededFault"},
		{map[string]any{"NumShards": 16, "NumReplicasPerShard": 5}, "NodeQuotaForClusterExceededFault"},
		{map[string]any{"NetworkType": "ipv4", "IpDiscovery": "ipv6"}, "InvalidParameterCombinationException"},
		{map[string]any{"NetworkType": "ipv6", "IpDiscovery": "ipv4"}, "InvalidParameterCombinationException"},
		{map[string]any{"MaintenanceWindow": "sun:23:00-sun:23:59"}, "InvalidParameterValueException"},
		{map[string]any{"MaintenanceWindow": "sunday:23:00-mon:01:00"}, "InvalidParameterValueException"},
		{map[string]any{"MaintenanceWindow": "sun:24:00-mon:01:00"}, "InvalidParameterValueException"},
		{map[string]any{"SecurityGroupIds": []any{""}}, "InvalidParameterValueException"},
		{map[string]any{"Port": 6380}, "InvalidParameterValueException"},
		{map[string]any{"KmsKeyId": "k"}, "InvalidParameterValueException"},
		{map[string]any{"SnsTopicArn": "arn:aws:sns:us-east-1:000000000000:t"}, "InvalidParameterValueException"},
		{map[string]any{"SnapshotName": "s"}, "InvalidParameterValueException"},
		{map[string]any{"SnapshotArns": []any{"arn:aws:s3:::b/k"}}, "InvalidParameterValueException"},
		{map[string]any{"SnapshotWindow": "05:00-09:00"}, "InvalidParameterValueException"},
		{map[string]any{"SnapshotRetentionLimit": 1}, "InvalidParameterValueException"},
		{map[string]any{"MultiRegionClusterName": "m"}, "InvalidParameterValueException"},
		{map[string]any{"ACLName": "missing"}, "ACLNotFoundFault"},
		{map[string]any{"SubnetGroupName": "missing"}, "SubnetGroupNotFoundFault"},
		{map[string]any{"ParameterGroupName": "missing"}, "ParameterGroupNotFoundFault"},
	}
	for _, c := range cases {
		l.refused("CreateCluster", base(c.extra), 400, c.code)
	}
	// Documented defaults and inferences.
	if c := l.cluster("v", map[string]any{"EngineVersion": "7.1"}); c["Engine"] != "redis" || c["EngineVersion"] != "7.1" {
		t.Fatalf("version implies the engine: %v", c)
	}
	if c := l.cluster("r", map[string]any{"Engine": "redis"}); c["EngineVersion"] != "6.2" {
		t.Fatalf("redis default version: %v", c)
	}
	tiered := l.cluster("t", map[string]any{"NodeType": "db.r6gd.xlarge", "DataTiering": true, "NetworkType": "dual_stack", "IpDiscovery": "ipv6",
		"MaintenanceWindow": "sat:23:30-sun:00:30", "SnapshotRetentionLimit": 0, "AutoMinorVersionUpgrade": false})
	if tiered["DataTiering"] != "true" || tiered["IpDiscovery"] != "ipv6" || fmt.Sprint(tiered["SnapshotRetentionLimit"]) != "0" || tiered["AutoMinorVersionUpgrade"] != false {
		t.Fatalf("tiered cluster %v", tiered)
	}
	// A week-wrapping window of exactly 60 minutes is accepted.
	l.cluster("w", map[string]any{"MaintenanceWindow": "sat:23:30-sun:00:30"})
	// A custom parameter group must belong to the documented family.
	l.ok("CreateParameterGroup", map[string]any{"ParameterGroupName": "r6", "Family": "memorydb_redis6"})
	l.refused("CreateCluster", base(map[string]any{"ParameterGroupName": "r6"}), 400, "InvalidParameterCombinationException")
	l.cluster("p", map[string]any{"Engine": "redis", "EngineVersion": "6.2", "ParameterGroupName": "r6"})
	expect(t, l.call("DescribeClusters", map[string]any{"ShowShardDetails": true}), 400, "InvalidParameterValueException")
	expect(t, l.call("DescribeClusters", map[string]any{"ShowShardDetails": false}), 200, "")
	expect(t, l.call("DeleteCluster", map[string]any{"ClusterName": "p", "FinalSnapshotName": "f"}), 400, "InvalidParameterValueException")
	l.refused("CreateSubnetGroup", map[string]any{"SubnetGroupName": "big", "SubnetIds": func() []any {
		var ids []any
		for i := 0; i < 21; i++ {
			ids = append(ids, fmt.Sprintf("subnet-%d", i))
		}
		return ids
	}()}, 400, "SubnetQuotaExceededFault")
}

func TestMemoryDBEngineUpgradesFollowTheDocumentedPaths(t *testing.T) {
	l := newMemDBLab(t)
	l.cluster("r", map[string]any{"Engine": "redis", "EngineVersion": "7.0"})
	l.cluster("v", nil)
	l.cluster("t", map[string]any{"NodeType": "db.r6gd.xlarge", "DataTiering": true})
	l.settle()
	l.refused("UpdateCluster", map[string]any{"ClusterName": "r", "EngineVersion": "6.2"}, 400, "InvalidParameterValueException")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "v", "Engine": "redis", "EngineVersion": "7.1"}, 400, "InvalidParameterValueException")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "v", "EngineVersion": "7.3"}, 400, "InvalidParameterValueException")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "r", "Engine": "valkey"}, 400, "InvalidParameterValueException")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "t", "NodeType": "db.r7g.large"}, 400, "InvalidParameterCombinationException")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "v", "NodeType": "db.r6gd.xlarge"}, 400, "InvalidParameterCombinationException")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "v", "NodeType": "db.x"}, 400, "InvalidParameterValueException")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "v", "MaintenanceWindow": "mon:00:00-mon:00:30"}, 400, "InvalidParameterValueException")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "v", "SecurityGroupIds": []any{""}}, 400, "InvalidParameterValueException")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "v", "IpDiscovery": "ipv6"}, 400, "InvalidParameterCombinationException")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "v", "ReplicaConfiguration": map[string]any{"ReplicaCount": 6}}, 400, "InvalidParameterValueException")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "v", "ShardConfiguration": map[string]any{"ShardCount": 0}}, 400, "InvalidParameterValueException")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "v", "SnsTopicArn": "arn:aws:sns:us-east-1:000000000000:t"}, 400, "InvalidParameterValueException")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "v", "SnapshotRetentionLimit": 3}, 400, "InvalidParameterValueException")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "v", "ParameterGroupName": "missing"}, 400, "ParameterGroupNotFoundFault")
	l.refused("UpdateCluster", map[string]any{"ClusterName": "missing", "Description": "d"}, 400, "ClusterNotFoundFault")
	up := l.ok("UpdateCluster", map[string]any{"ClusterName": "r", "EngineVersion": "7.1"})["Cluster"].(map[string]any)
	if up["EngineVersion"] != "7.1" || up["Engine"] != "redis" {
		t.Fatalf("minor upgrade %v", up)
	}
	l.settle()
	up = l.ok("UpdateCluster", map[string]any{"ClusterName": "r", "Engine": "valkey", "EngineVersion": "7.2"})["Cluster"].(map[string]any)
	if up["EngineVersion"] != "7.2" || up["Engine"] != "valkey" {
		t.Fatalf("cross-engine upgrade %v", up)
	}
	l.settle()
	// A custom group of the wrong family is refused on update too.
	l.ok("CreateParameterGroup", map[string]any{"ParameterGroupName": "r6", "Family": "memorydb_redis6"})
	l.refused("UpdateCluster", map[string]any{"ClusterName": "v", "ParameterGroupName": "r6"}, 400, "InvalidParameterCombinationException")
	if got := l.ok("UpdateCluster", map[string]any{"ClusterName": "v", "IpDiscovery": "ipv4", "MaintenanceWindow": "mon:00:00-mon:01:00", "SnapshotRetentionLimit": 0})["Cluster"].(map[string]any); got["MaintenanceWindow"] != "mon:00:00-mon:01:00" {
		t.Fatalf("settings update %v", got)
	}
}

func TestMemoryDBNodeQuotasCountLiveClustersOfTheRegion(t *testing.T) {
	l := newMemDBLab(t)
	// 3 clusters of 90 nodes and one of 30 fill the Region's 300 nodes.
	for i := 0; i < 3; i++ {
		l.cluster(fmt.Sprintf("big%d", i), map[string]any{"NumShards": 15, "NumReplicasPerShard": 5})
	}
	l.cluster("mid", map[string]any{"NumShards": 15, "NumReplicasPerShard": 1})
	l.refused("CreateCluster", map[string]any{"ClusterName": "one", "NodeType": "db.t4g.small", "ACLName": "open-access", "NumReplicasPerShard": 0}, 400, "NodeQuotaForCustomerExceededFault")
	// Another Region has its own quota.
	expect(t, l.in("ap-northeast-1", "CreateCluster", map[string]any{"ClusterName": "one", "NodeType": "db.t4g.small", "ACLName": "open-access"}), 200, "")
	l.settle()
	l.refused("UpdateCluster", map[string]any{"ClusterName": "mid", "ReplicaConfiguration": map[string]any{"ReplicaCount": 2}}, 400, "NodeQuotaForCustomerExceededFault")
	// Scaling in is always allowed, and frees nodes.
	expect(t, l.call("UpdateCluster", map[string]any{"ClusterName": "mid", "ReplicaConfiguration": map[string]any{"ReplicaCount": 0}}), 200, "")
	l.cluster("one", map[string]any{"NumShards": 15, "NumReplicasPerShard": 0})
	expect(t, l.call("DeleteCluster", map[string]any{"ClusterName": "big0"}), 200, "")
	l.cluster("again", map[string]any{"NumShards": 15, "NumReplicasPerShard": 5})
}

func TestMemoryDBDescribePagesWithTokensAndBuiltInsFirst(t *testing.T) {
	l := newMemDBLab(t)
	for _, n := range []string{"a", "b", "c"} {
		l.cluster(n, nil)
		l.acl("acl-" + n)
		l.user("user-" + n)
	}
	page := func(op, list string, first map[string]any) []string {
		var all []string
		in := first
		for i := 0; i < 10; i++ {
			body := l.ok(op, in)
			all = append(all, names(body[list], "Name")...)
			token, ok := body["NextToken"].(string)
			if !ok {
				return all
			}
			if len(body[list].([]any)) != 2 {
				t.Fatalf("%s page %v", op, body)
			}
			in = map[string]any{"MaxResults": 2, "NextToken": token}
		}
		t.Fatalf("%s did not end", op)
		return nil
	}
	if got := page("DescribeClusters", "Clusters", map[string]any{"MaxResults": 2}); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("clusters %v", got)
	}
	if got := page("DescribeACLs", "ACLs", map[string]any{"MaxResults": 2}); !slices.Equal(got, []string{"open-access", "acl-a", "acl-b", "acl-c"}) {
		t.Fatalf("ACLs %v", got)
	}
	if got := page("DescribeUsers", "Users", map[string]any{"MaxResults": 2}); !slices.Equal(got, []string{"default", "user-a", "user-b", "user-c"}) {
		t.Fatalf("users %v", got)
	}
	if got := names(l.ok("DescribeClusters", map[string]any{})["Clusters"], "Name"); len(got) != 3 {
		t.Fatalf("unpaged clusters %v", got)
	}
	first := l.ok("DescribeACLs", map[string]any{"MaxResults": 1})
	token := first["NextToken"].(string)
	expect(t, l.call("DescribeUsers", map[string]any{"NextToken": token}), 400, "InvalidParameterCombinationException")
	expect(t, l.call("DescribeACLs", map[string]any{"NextToken": "junk"}), 400, "InvalidParameterCombinationException")
	expect(t, l.in("ap-northeast-1", "DescribeACLs", map[string]any{"NextToken": token}), 400, "InvalidParameterCombinationException")
	expect(t, l.call("DescribeClusters", map[string]any{"MaxResults": 0}), 400, "InvalidParameterValueException")
	expect(t, l.call("DescribeUsers", map[string]any{"Filters": []any{map[string]any{"Name": "n", "Values": []any{"v"}}}}), 400, "InvalidParameterCombinationException")
	expect(t, l.call("DescribeClusters", map[string]any{"ClusterName": "missing"}), 400, "ClusterNotFoundFault")
}

func TestMemoryDBRegionsAreIsolated(t *testing.T) {
	l := newMemDBLab(t)
	l.cluster("shared", nil)
	l.acl("team")
	l.user("u")
	if got := l.in("ap-northeast-1", "DescribeClusters", map[string]any{}).body["Clusters"].([]any); len(got) != 0 {
		t.Fatalf("clusters leaked across Regions: %v", got)
	}
	expect(t, l.in("ap-northeast-1", "DescribeClusters", map[string]any{"ClusterName": "shared"}), 400, "ClusterNotFoundFault")
	expect(t, l.in("ap-northeast-1", "DescribeACLs", map[string]any{"ACLName": "team"}), 400, "ACLNotFoundFault")
	expect(t, l.in("ap-northeast-1", "CreateACL", map[string]any{"ACLName": "x", "UserNames": []any{"u"}}), 400, "UserNotFoundFault")
	expect(t, l.in("ap-northeast-1", "DeleteCluster", map[string]any{"ClusterName": "shared"}), 400, "ClusterNotFoundFault")
	created := l.in("ap-northeast-1", "CreateCluster", map[string]any{"ClusterName": "shared", "NodeType": "db.t4g.small", "ACLName": "open-access"})
	expect(t, created, 200, "")
	if arn := created.body["Cluster"].(map[string]any)["ARN"]; arn != "arn:aws:memorydb:ap-northeast-1:000000000000:cluster/shared" {
		t.Fatalf("ARN %v", arn)
	}
	acls := l.in("ap-northeast-1", "DescribeACLs", map[string]any{}).body["ACLs"].([]any)
	if len(acls) != 1 || len(acls[0].(map[string]any)["Clusters"].([]any)) != 1 {
		t.Fatalf("open-access of the other Region %v", acls)
	}
	if got := l.aclView("open-access")["Clusters"]; !slices.Equal(names2(got), []string{"shared"}) {
		t.Fatalf("open-access clusters %v", got)
	}
}

func TestMemoryDBStateSurvivesARestart(t *testing.T) {
	l := newMemDBLab(t)
	l.user("u")
	l.acl("team", "u")
	l.settle()
	l.cluster("keep", map[string]any{"ACLName": "team", "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})
	engine, err := New(l.db, l.engine.cfg, []*Service{memoryDB})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = engine
	l.settle()
	if c := l.describe("keep"); c["Status"] != "available" || c["ACLName"] != "team" {
		t.Fatalf("cluster after restart %v", c)
	}
	if got := l.ok("ListTags", map[string]any{"ResourceArn": "arn:aws:memorydb:us-east-1:000000000000:cluster/keep"})["TagList"].([]any); len(got) != 1 {
		t.Fatalf("tags after restart %v", got)
	}
	if !slices.Equal(names2(l.aclView("team")["Clusters"]), []string{"keep"}) || !slices.Equal(names2(l.userView("u")["ACLNames"]), []string{"team"}) {
		t.Fatal("ACL relations after restart")
	}
}

func TestMemoryDBRowsOfThePreviousReleaseStillWork(t *testing.T) {
	l := newMemDBLab(t)
	// Documents exactly as the generic catalog of the previous release stored them.
	inject(t, l.db,
		`INSERT INTO aws_catalog_resources VALUES('memorydb','us-east-1','user','','old','old','arn:aws:memorydb:us-east-1:000000000000:user/old','{"ACLNames":[],"ARN":"arn:aws:memorydb:us-east-1:000000000000:user/old","AccessString":"on ~* +@all","Authentication":{"Type":"iam"},"Name":"old","Status":"active"}','{}',1,1)`,
		`INSERT INTO aws_catalog_resources VALUES('memorydb','us-east-1','subnetGroup','','net','net','arn:aws:memorydb:us-east-1:000000000000:subnetgroup/net','{"ARN":"arn:aws:memorydb:us-east-1:000000000000:subnetgroup/net","Name":"net","Subnets":[{"Identifier":"subnet-a"}]}','{}',2,1)`,
		`INSERT INTO aws_catalog_resources VALUES('memorydb','us-east-1','parameterGroup','','pg','pg','arn:aws:memorydb:us-east-1:000000000000:parametergroup/pg','{"ARN":"arn:aws:memorydb:us-east-1:000000000000:parametergroup/pg","Family":"memorydb_valkey7","Name":"pg"}','{}',3,1)`,
		`UPDATE aws_catalog_sequence SET next=4`)
	if users := names(l.ok("DescribeUsers", map[string]any{})["Users"], "Name"); !slices.Equal(users, []string{"default", "old"}) {
		t.Fatalf("users %v", users)
	}
	l.acl("team", "old")
	l.settle()
	if got := l.userView("old"); !slices.Equal(names2(got["ACLNames"]), []string{"team"}) || got["AccessString"] != "on ~* +@all" {
		t.Fatalf("old user %v", got)
	}
	l.cluster("c", map[string]any{"ACLName": "team", "SubnetGroupName": "net", "ParameterGroupName": "pg"})
	expect(t, l.call("DeleteSubnetGroup", map[string]any{"SubnetGroupName": "net"}), 400, "SubnetGroupInUseFault")
	expect(t, l.call("UpdateUser", map[string]any{"UserName": "old", "AccessString": "on ~a:* +@read"}), 200, "")
	if got := l.userView("old"); got["AccessString"] != "on ~a:* +@read" || !slices.Equal(names2(got["ACLNames"]), []string{"team"}) {
		t.Fatalf("updated old user %v", got)
	}
	expect(t, l.call("DeleteUser", map[string]any{"UserName": "old"}), 200, "")
	if len(l.aclView("team")["UserNames"].([]any)) != 0 {
		t.Fatal("old user stayed in the ACL")
	}
}

func TestMemoryDBDamagedRowsAreReportedAndKept(t *testing.T) {
	l := newMemDBLab(t)
	l.user("u")
	l.cluster("c", nil)
	l.acl("a", "u")
	type call struct {
		op string
		in map[string]any
	}
	check := func(calls []call) {
		t.Helper()
		before := l.snapshot()
		for _, c := range calls {
			if r := l.call(c.op, c.in); r.status != 500 {
				t.Fatalf("%s on a damaged row: %d %s", c.op, r.status, r.raw)
			}
		}
		if l.snapshot() != before {
			t.Fatal("a damaged row was changed")
		}
	}
	// A damaged ACL.
	inject(t, l.db, `UPDATE aws_catalog_resources SET document='{"Phase":""}' WHERE kind='acl'`)
	check([]call{
		{"DescribeACLs", map[string]any{}},
		{"DescribeACLs", map[string]any{"ACLName": "a"}},
		{"UpdateACL", map[string]any{"ACLName": "a"}},
		{"DeleteACL", map[string]any{"ACLName": "a"}},
		{"DeleteUser", map[string]any{"UserName": "u"}},
		{"CreateCluster", map[string]any{"ClusterName": "d", "NodeType": "db.t4g.small", "ACLName": "a"}},
	})
	// A damaged cluster.
	inject(t, l.db, `UPDATE aws_catalog_resources SET document='{"Phase":""}' WHERE kind='cluster'`)
	check([]call{
		{"DescribeClusters", map[string]any{}},
		{"DescribeClusters", map[string]any{"ClusterName": "c"}},
		{"UpdateCluster", map[string]any{"ClusterName": "c", "Description": "d"}},
		{"DeleteCluster", map[string]any{"ClusterName": "c"}},
		{"CreateCluster", map[string]any{"ClusterName": "d", "NodeType": "db.t4g.small", "ACLName": "open-access"}},
		{"DescribeACLs", map[string]any{"ACLName": "open-access"}},
	})
}

func TestMemoryDBUserNamingAMissingACLIsStillDeletable(t *testing.T) {
	l := newMemDBLab(t)
	l.user("u")
	// A user row whose ACL list names an ACL that no longer exists.
	inject(t, l.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.ACLNames',json('["gone"]')) WHERE kind='user'`)
	if got := l.userView("u")["ACLNames"]; !slices.Equal(names2(got), []string{"gone"}) {
		t.Fatalf("user %v", got)
	}
	expect(t, l.call("DeleteUser", map[string]any{"UserName": "u"}), 200, "")
}

func TestMemoryDBACLQuotaIsCountedPerRegion(t *testing.T) {
	l := newMemDBLab(t)
	for i := 0; i < memDBMaxACLs; i++ {
		l.acl(fmt.Sprintf("acl%d", i))
	}
	l.refused("CreateACL", map[string]any{"ACLName": "extra"}, 400, "ACLQuotaExceededFault")
	expect(t, l.in("ap-northeast-1", "CreateACL", map[string]any{"ACLName": "extra"}), 200, "")
	expect(t, l.call("DeleteACL", map[string]any{"ACLName": "acl0"}), 200, "")
	l.acl("extra")
}

func TestMemoryDBClustersAndACLsUseTheSharedTagOperations(t *testing.T) {
	l := newMemDBLab(t)
	arn := l.cluster("c", nil)["ARN"].(string)
	expect(t, l.call("TagResource", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "a", "Value": "1"}, map[string]any{"Key": "b", "Value": "2"}}}), 200, "")
	expect(t, l.call("UntagResource", map[string]any{"ResourceArn": arn, "TagKeys": []any{"a"}}), 200, "")
	got := l.ok("ListTags", map[string]any{"ResourceArn": arn})["TagList"].([]any)
	if len(got) != 1 || got[0].(map[string]any)["Key"] != "b" {
		t.Fatalf("cluster tags %v", got)
	}
	// Tags of another Region's built-in ARN are not served from this Region.
	expect(t, l.call("ListTags", map[string]any{"ResourceArn": "arn:aws:memorydb:ap-northeast-1:000000000000:acl/open-access"}), 400, "")
}

func TestMemoryDBAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	l := newMemDBLab(t)
	l.user("u")
	l.acl("team", "u")
	l.settle()
	l.ok("CreateSubnetGroup", map[string]any{"SubnetGroupName": "net", "SubnetIds": []any{"subnet-1"}})
	l.cluster("c", map[string]any{"ACLName": "team"})
	l.settle()
	arn := func(kind, name string) string { return "arn:aws:memorydb:us-east-1:000000000000:" + kind + "/" + name }
	cases := []struct {
		op, action, resource string
		in                   map[string]any
	}{
		{"CreateCluster", "memorydb:CreateCluster", arn("acl", "team"), map[string]any{"ClusterName": "n", "NodeType": "db.t4g.small", "ACLName": "team"}},
		{"CreateCluster", "memorydb:CreateCluster", arn("subnetgroup", "net"), map[string]any{"ClusterName": "n", "NodeType": "db.t4g.small", "ACLName": "team", "SubnetGroupName": "net"}},
		{"CreateCluster", "memorydb:CreateCluster", arn("parametergroup", "nope"), map[string]any{"ClusterName": "n", "NodeType": "db.t4g.small", "ACLName": "team", "ParameterGroupName": "nope"}},
		{"DescribeClusters", "memorydb:DescribeClusters", arn("cluster", "c"), map[string]any{"ClusterName": "c"}},
		{"DescribeClusters", "memorydb:DescribeClusters", arn("cluster", "missing"), map[string]any{"ClusterName": "missing"}},
		{"DescribeClusters", "memorydb:DescribeClusters", arn("cluster", "*"), map[string]any{}},
		{"UpdateCluster", "memorydb:UpdateCluster", arn("cluster", "c"), map[string]any{"ClusterName": "c", "Description": "d"}},
		{"UpdateCluster", "memorydb:UpdateCluster", arn("acl", "open-access"), map[string]any{"ClusterName": "c", "ACLName": "open-access"}},
		{"UpdateCluster", "memorydb:UpdateCluster", arn("cluster", "missing"), map[string]any{"ClusterName": "missing"}},
		{"DeleteCluster", "memorydb:DeleteCluster", arn("cluster", "c"), map[string]any{"ClusterName": "c"}},
		{"CreateACL", "memorydb:CreateAcl", arn("user", "u"), map[string]any{"ACLName": "n", "UserNames": []any{"u"}}},
		{"CreateACL", "memorydb:CreateAcl", "*", map[string]any{"ACLName": "n"}},
		{"DescribeACLs", "memorydb:DescribeAcls", arn("acl", "team"), map[string]any{"ACLName": "team"}},
		{"DescribeACLs", "memorydb:DescribeAcls", arn("acl", "*"), map[string]any{}},
		{"UpdateACL", "memorydb:UpdateAcl", arn("acl", "team"), map[string]any{"ACLName": "team", "UserNamesToRemove": []any{"u"}}},
		{"UpdateACL", "memorydb:UpdateAcl", arn("user", "u"), map[string]any{"ACLName": "team", "UserNamesToRemove": []any{"u"}}},
		{"UpdateACL", "memorydb:UpdateAcl", arn("acl", "missing"), map[string]any{"ACLName": "missing"}},
		{"DeleteACL", "memorydb:DeleteAcl", arn("acl", "team"), map[string]any{"ACLName": "team"}},
		{"DescribeUsers", "memorydb:DescribeUsers", arn("user", "u"), map[string]any{"UserName": "u"}},
		{"DescribeUsers", "memorydb:DescribeUsers", arn("user", "*"), map[string]any{}},
		{"DeleteUser", "memorydb:DeleteUser", arn("user", "u"), map[string]any{"UserName": "u"}},
		{"DeleteUser", "memorydb:DeleteUser", arn("user", "missing"), map[string]any{"UserName": "missing"}},
		{"DeleteSubnetGroup", "memorydb:DeleteSubnetGroup", arn("subnetgroup", "net"), map[string]any{"SubnetGroupName": "net"}},
	}
	for _, c := range cases {
		key := c.action + " " + c.resource
		// Explicit deny.
		l.policy.deny = map[string]bool{key: true}
		before := l.snapshot()
		r := l.call(c.op, c.in)
		if r.status != 403 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || l.snapshot() != before {
			t.Fatalf("%s with a deny on %s: %d %s", c.op, key, r.status, r.raw)
		}
		// Implicit deny: an authorizer that allows nothing for this pair.
		l.policy.deny = map[string]bool{}
		l.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
			if action+" "+resource == key {
				return "implicit-deny", nil
			}
			return l.policy.authorize(ctx, principal, action, resource)
		}
		r = l.call(c.op, c.in)
		l.engine.cfg.Authorize = l.policy.authorize
		if r.status != 403 || r.header.Get("X-Simulator-IAM-Decision") != "implicit-deny" || l.snapshot() != before {
			t.Fatalf("%s with an implicit deny on %s: %d %s", c.op, key, r.status, r.raw)
		}
	}
	// Allowed calls check exactly the documented actions.
	l.policy.calls = nil
	l.ok("UpdateACL", map[string]any{"ACLName": "team", "UserNamesToRemove": []any{"u"}})
	want := []string{"simulator-admin memorydb:UpdateAcl " + arn("acl", "team"), "simulator-admin memorydb:UpdateAcl " + arn("user", "u")}
	if !slices.Equal(l.policy.calls, want) {
		t.Fatalf("UpdateACL calls %v", l.policy.calls)
	}
	l.policy.calls = nil
	l.ok("DeleteCluster", map[string]any{"ClusterName": "c"})
	if !slices.Equal(l.policy.calls, []string{"simulator-admin memorydb:DeleteCluster " + arn("cluster", "c")}) {
		t.Fatalf("DeleteCluster calls %v", l.policy.calls)
	}
}

func TestMemoryDBCreateWithTagsAuthorizesTagResource(t *testing.T) {
	l := newMemDBLab(t)
	tags := []any{map[string]any{"Key": "team", "Value": "a"}}
	arn := func(kind, name string) string { return "arn:aws:memorydb:us-east-1:000000000000:" + kind + "/" + name }
	cases := []struct {
		op, resource string
		in           map[string]any
	}{
		{"CreateCluster", arn("cluster", "c"), map[string]any{"ClusterName": "c", "NodeType": "db.t4g.small", "ACLName": "open-access"}},
		{"CreateACL", arn("acl", "a"), map[string]any{"ACLName": "a"}},
		{"CreateUser", arn("user", "u"), map[string]any{"UserName": "u", "AccessString": "on", "AuthenticationMode": map[string]any{"Type": "iam"}}},
		{"CreateSubnetGroup", arn("subnetgroup", "s"), map[string]any{"SubnetGroupName": "s", "SubnetIds": []any{"subnet-1"}}},
		{"CreateParameterGroup", arn("parametergroup", "p"), map[string]any{"ParameterGroupName": "p", "Family": "memorydb_valkey7"}},
	}
	for _, c := range cases {
		tagged := map[string]any{"Tags": tags}
		for k, v := range c.in {
			tagged[k] = v
		}
		l.policy.deny = map[string]bool{"memorydb:TagResource " + c.resource: true}
		before := l.snapshot()
		if r := l.call(c.op, tagged); r.status != 403 || l.snapshot() != before {
			t.Fatalf("%s with tags under a TagResource deny: %d %s", c.op, r.status, r.raw)
		}
		l.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
			if action == "memorydb:TagResource" {
				return "implicit-deny", nil
			}
			return l.policy.authorize(ctx, principal, action, resource)
		}
		if r := l.call(c.op, tagged); r.status != 403 || l.snapshot() != before {
			t.Fatalf("%s with tags under an implicit TagResource deny: %d %s", c.op, r.status, r.raw)
		}
		l.engine.cfg.Authorize = l.policy.authorize
		// Without tags TagResource is not evaluated.
		l.policy.calls = nil
		expect(t, l.call(c.op, c.in), 200, "")
		for _, call := range l.policy.calls {
			if strings.Contains(call, "TagResource") {
				t.Fatalf("%s without tags evaluated %s", c.op, call)
			}
		}
		l.policy.deny = map[string]bool{}
	}
	// With tags allowed, the tags are stored.
	l.ok("CreateACL", map[string]any{"ACLName": "tagged", "Tags": tags})
	if got := l.ok("ListTags", map[string]any{"ResourceArn": arn("acl", "tagged")})["TagList"].([]any); len(got) != 1 {
		t.Fatalf("ACL tags %v", got)
	}
	many := []any{}
	for i := 0; i <= maxTagsPerResource; i++ {
		many = append(many, map[string]any{"Key": fmt.Sprint(i), "Value": "v"})
	}
	l.refused("CreateACL", map[string]any{"ACLName": "many", "Tags": many}, 400, "TagQuotaPerResourceExceeded")
	l.refused("CreateCluster", map[string]any{"ClusterName": "many", "NodeType": "db.t4g.small", "ACLName": "open-access", "Tags": many}, 400, "TagQuotaPerResourceExceeded")
}

// ReplicaCount and ShardCount are optional members of their configurations: an
// empty ReplicaConfiguration or ShardConfiguration names no change, so the
// cluster keeps its replicas and shards and stays available.
func TestMemoryDBUpdateClusterEmptyConfigurationsChangeNothing(t *testing.T) {
	l := newMemDBLab(t)
	l.cluster("orders", map[string]any{"NumShards": 2, "NumReplicasPerShard": 2})
	l.settle()
	for _, member := range []string{"ReplicaConfiguration", "ShardConfiguration"} {
		before := l.snapshot()
		got := l.ok("UpdateCluster", map[string]any{"ClusterName": "orders", member: map[string]any{}})["Cluster"].(map[string]any)
		if got["Status"] != "available" || fmt.Sprint(got["NumberOfShards"]) != "2" || l.snapshot() != before {
			t.Fatalf("%s {} changed the cluster: %v\n%s\n%s", member, got, before, l.snapshot())
		}
	}
	// A count that is sent still applies.
	got := l.ok("UpdateCluster", map[string]any{"ClusterName": "orders", "ReplicaConfiguration": map[string]any{"ReplicaCount": 0}})["Cluster"].(map[string]any)
	if got["Status"] != "updating" || !strings.Contains(l.snapshot(), `"NumReplicasPerShard":0`) {
		t.Fatalf("ReplicaCount 0: %v\n%s", got, l.snapshot())
	}
}

// The developer guide page "Tagging your MemoryDB resources" reserves the aws:
// prefix for AWS use. Every MemoryDB write that stores tags refuses such a key
// and, as the simulator's choice, a control character in a key or a value; the
// page says MemoryDB otherwise allows any character in its tags.
func TestMemoryDBTagsRefuseTheReservedPrefixAndControlCharacters(t *testing.T) {
	l := newMemDBLab(t)
	l.user("app")
	l.acl("readers", "app")
	arn := l.cluster("orders", nil)["ARN"].(string)
	bad := []map[string]any{{"Key": "aws:team", "Value": "a"}, {"Key": "k\x00", "Value": "a"}, {"Key": "k", "Value": "line\nbreak"}, {"Key": "k\u0085", "Value": "a"}}
	for _, tag := range bad {
		tags := []any{tag}
		for _, c := range []struct {
			op    string
			input map[string]any
		}{
			{"CreateCluster", map[string]any{"ClusterName": "tagged", "NodeType": "db.t4g.small", "ACLName": "open-access", "Tags": tags}},
			{"CreateACL", map[string]any{"ACLName": "tagged", "Tags": tags}},
			{"CreateUser", map[string]any{"UserName": "tagged", "AccessString": "on ~* +@all", "AuthenticationMode": map[string]any{"Type": "iam"}, "Tags": tags}},
			{"CreateParameterGroup", map[string]any{"ParameterGroupName": "tagged", "Family": "memorydb_redis7", "Tags": tags}},
			{"CreateSubnetGroup", map[string]any{"SubnetGroupName": "tagged", "SubnetIds": []any{"subnet-1"}, "Tags": tags}},
			{"TagResource", map[string]any{"ResourceArn": arn, "Tags": tags}},
		} {
			before := l.snapshot()
			r := l.call(c.op, c.input)
			if r.status != 400 || !strings.Contains(r.raw, "aws:") && !strings.Contains(r.raw, "control characters") || l.snapshot() != before {
				t.Fatalf("%s with %q: %d %s", c.op, tag, r.status, r.raw)
			}
			// CreateSubnetGroup models no InvalidParameterValueException, so it
			// answers the common ValidationException.
			want := "InvalidParameterValueException"
			if c.op == "CreateSubnetGroup" {
				want = "ValidationException"
			}
			if r.code() != want {
				t.Fatalf("%s with %q: %s", c.op, tag, r.raw)
			}
		}
	}
	// A key that only contains aws: elsewhere, and other text, are accepted.
	expect(t, l.call("TagResource", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "team:aws:x", "Value": "Ünïcode @ / + = ."}}}), 200, "")
}

func TestMemoryDBUnboundOperationsAnswer501(t *testing.T) {
	l := newMemDBLab(t)
	for _, op := range []string{"CreateSnapshot", "DescribeEngineVersions", "ListAllowedNodeTypeUpdates", "FailoverShard", "BatchUpdateCluster", "CreateMultiRegionCluster", "DescribeParameters", "DescribeEvents"} {
		expect(t, l.call(op, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestMemoryDBConcurrentWritesNeverFailInternally(t *testing.T) {
	l := newMemDBLab(t)
	for i := 0; i < 4; i++ {
		l.user(fmt.Sprintf("u%d", i))
	}
	l.acl("team")
	l.settle()
	var wg sync.WaitGroup
	statuses := make(chan reply, 64)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 4 {
			case 0:
				statuses <- l.call("CreateCluster", map[string]any{"ClusterName": fmt.Sprintf("c%d", i%3), "NodeType": "db.t4g.small", "ACLName": "team"})
			case 1:
				statuses <- l.call("UpdateACL", map[string]any{"ACLName": "team", "UserNamesToAdd": []any{fmt.Sprintf("u%d", i%4)}})
			case 2:
				statuses <- l.call("DeleteUser", map[string]any{"UserName": fmt.Sprintf("u%d", i%4)})
			default:
				statuses <- l.call("DeleteACL", map[string]any{"ACLName": "team"})
			}
		}(i)
	}
	wg.Wait()
	close(statuses)
	for r := range statuses {
		if r.status >= 500 {
			t.Fatalf("concurrent write failed internally: %d %s", r.status, r.raw)
		}
	}
}
