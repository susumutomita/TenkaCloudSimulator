package catalog

import (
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

func odbIn(h *harness, region, op string, in map[string]any) reply {
	h.t.Helper()
	data, _ := json.Marshal(in)
	req := newJSONRequest(h, odbModel, op, data, region)
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	return h.do(req)
}

func odbCall(h *harness, op string, in map[string]any) reply {
	h.t.Helper()
	return odbIn(h, "us-east-1", op, in)
}

func odbNetworkID(h *harness, name, zone string) string {
	h.t.Helper()
	r := odbCall(h, "CreateOdbNetwork", map[string]any{"displayName": name, "availabilityZoneId": zone, "clientSubnetCidr": "10.0.0.0/24", "backupSubnetCidr": "10.0.1.0/24"})
	expect(h.t, r, 200, "")
	return str(r.body["odbNetworkId"])
}

func odbInfraID(h *harness, name, zone string) string {
	h.t.Helper()
	r := odbCall(h, "CreateCloudExadataInfrastructure", map[string]any{"displayName": name, "shape": "Exadata.X9M", "availabilityZoneId": zone, "computeCount": 2, "storageCount": 3})
	expect(h.t, r, 200, "")
	return str(r.body["cloudExadataInfrastructureId"])
}

func odbVMInput(infra, network, hostname string) map[string]any {
	return map[string]any{"cloudExadataInfrastructureId": infra, "odbNetworkId": network, "displayName": "vm_" + hostname, "hostname": hostname,
		"cpuCoreCount": 4, "giVersion": "19.0.0.0", "sshPublicKeys": []any{"ssh-ed25519 AAAAexample"}}
}

func odbAVMInput(infra, network string) map[string]any {
	return map[string]any{"cloudExadataInfrastructureId": infra, "odbNetworkId": network, "displayName": "avm", "autonomousDataStorageSizeInTBs": 5,
		"cpuCoreCountPerNode": 4, "memoryPerOracleComputeUnitInGBs": 2, "totalContainerDatabases": 2}
}

type odbFixture struct {
	h                    *harness
	network, infra       string
	networkARN, infraARN string
}

func newODB(t *testing.T) *odbFixture {
	t.Helper()
	h := newHarness(t, oracleDatabaseAtAWS)
	f := &odbFixture{h: h, network: odbNetworkID(h, "net", "use1-az4"), infra: odbInfraID(h, "exa", "use1-az4")}
	f.networkARN = "arn:aws:odb:us-east-1:000000000000:odb-network/" + f.network
	f.infraARN = "arn:aws:odb:us-east-1:000000000000:cloud-exadata-infrastructure/" + f.infra
	return f
}

func (f *odbFixture) rows(kind string) int {
	f.h.t.Helper()
	var n int
	if err := f.h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='odb' AND kind=?", kind).Scan(&n); err != nil {
		f.h.t.Fatal(err)
	}
	return n
}

func TestODBClusterLifecycleOverTheWire(t *testing.T) {
	f := newODB(t)
	h := f.h
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 250_000_000, time.UTC)
	created := odbCall(h, "CreateCloudVmCluster", odbVMInput(f.infra, f.network, "db1"))
	expect(t, created, 200, "")
	id := str(created.body["cloudVmClusterId"])
	if !strings.HasPrefix(id, "vmc_") || created.body["status"] != "FAILED" || created.body["statusReason"] != odbNotProvisioned || created.body["displayName"] != "vm_db1" {
		t.Fatalf("create %s", created.raw)
	}
	got := odbCall(h, "GetCloudVmCluster", map[string]any{"cloudVmClusterId": id})
	expect(t, got, 200, "")
	vm := got.body["cloudVmCluster"].(map[string]any)
	if vm["cloudVmClusterArn"] != "arn:aws:odb:us-east-1:000000000000:cloud-vm-cluster/"+id || vm["cloudExadataInfrastructureId"] != f.infra ||
		vm["odbNetworkId"] != f.network || vm["licenseModel"] != "LICENSE_INCLUDED" || vm["timeZone"] != "UTC" || vm["listenerPort"] != json.Number("1521") ||
		vm["status"] != "FAILED" || vm["hostname"] != "db1" || vm["cpuCoreCount"] != json.Number("4") {
		t.Fatalf("get %s", got.raw)
	}
	// The model gives createdAt the iso8601 timestamp format, with milliseconds.
	if vm["createdAt"] != "2026-11-06T12:00:00.250Z" {
		t.Fatalf("createdAt %v", vm["createdAt"])
	}
	for _, member := range []string{"ocid", "ociUrl", "scanDnsName", "nodeCount", "dbServers", "clientToken", "tags"} {
		if _, ok := vm[member]; ok {
			t.Fatalf("%s reported: %s", member, got.raw)
		}
	}
	port := odbVMInput(f.infra, f.network, "db2")
	port["scanListenerPortTcp"] = 1600
	port["licenseModel"] = "BRING_YOUR_OWN_LICENSE"
	second := odbCall(h, "CreateCloudVmCluster", port)
	expect(t, second, 200, "")
	g2 := odbCall(h, "GetCloudVmCluster", map[string]any{"cloudVmClusterId": str(second.body["cloudVmClusterId"])}).body["cloudVmCluster"].(map[string]any)
	if g2["listenerPort"] != json.Number("1600") || g2["licenseModel"] != "BRING_YOUR_OWN_LICENSE" {
		t.Fatalf("second %v", g2)
	}
	avm := odbCall(h, "CreateCloudAutonomousVmCluster", odbAVMInput(f.infraARN, f.networkARN))
	expect(t, avm, 200, "")
	avmID := str(avm.body["cloudAutonomousVmClusterId"])
	if !strings.HasPrefix(avmID, "avmc_") || avm.body["status"] != "FAILED" {
		t.Fatalf("avm %s", avm.raw)
	}
	a := odbCall(h, "GetCloudAutonomousVmCluster", map[string]any{"cloudAutonomousVmClusterId": avmID}).body["cloudAutonomousVmCluster"].(map[string]any)
	if a["cloudExadataInfrastructureId"] != f.infra || a["odbNetworkId"] != f.network || a["totalContainerDatabases"] != json.Number("2") {
		t.Fatalf("avm get %v", a)
	}
	if r := odbCall(h, "ListCloudVmClusters", map[string]any{}); len(r.body["cloudVmClusters"].([]any)) != 2 || r.body["nextToken"] != nil {
		t.Fatalf("list %s", r.raw)
	}
	if r := odbCall(h, "ListCloudAutonomousVmClusters", map[string]any{"cloudExadataInfrastructureId": f.infraARN}); len(r.body["cloudAutonomousVmClusters"].([]any)) != 1 {
		t.Fatalf("avm list %s", r.raw)
	}
	// Networks and infrastructures are FAILED too.
	if r := odbCall(h, "GetOdbNetwork", map[string]any{"odbNetworkId": f.network}); r.body["odbNetwork"].(map[string]any)["status"] != "FAILED" ||
		r.body["odbNetwork"].(map[string]any)["statusReason"] != odbNotProvisioned {
		t.Fatalf("network %s", r.raw)
	}
	// Tags reach the clusters through the generic tag operations.
	arn := str(vm["cloudVmClusterArn"])
	expect(t, odbCall(h, "TagResource", map[string]any{"resourceArn": arn, "tags": map[string]any{"env": "dev"}}), 200, "")
	if r := odbCall(h, "ListTagsForResource", map[string]any{"resourceArn": arn}); !strings.Contains(r.raw, `"env":"dev"`) {
		t.Fatalf("tags %s", r.raw)
	}
	deleted := odbCall(h, "DeleteCloudVmCluster", map[string]any{"cloudVmClusterId": id})
	expect(t, deleted, 200, "")
	r := odbCall(h, "GetCloudVmCluster", map[string]any{"cloudVmClusterId": id})
	expect(t, r, 400, "ResourceNotFoundException")
	if r.body["resourceId"] != id || r.body["resourceType"] != "cloudVmCluster" {
		t.Fatalf("not found body %s", r.raw)
	}
	expect(t, odbCall(h, "DeleteCloudVmCluster", map[string]any{"cloudVmClusterId": id}), 400, "ResourceNotFoundException")
	expect(t, odbCall(h, "DeleteCloudAutonomousVmCluster", map[string]any{"cloudAutonomousVmClusterId": avmID}), 200, "")
	expect(t, odbCall(h, "GetCloudAutonomousVmCluster", map[string]any{"cloudAutonomousVmClusterId": avmID}), 400, "ResourceNotFoundException")
}

func TestODBClusterRefusalsChangeNothing(t *testing.T) {
	f := newODB(t)
	h := f.h
	other := odbNetworkID(h, "far", "use1-az6")
	missing := "exa_missing0001"
	cases := []struct {
		name, code string
		mutate     func(map[string]any)
		reason     string
	}{
		{"double hyphen", "ValidationException", func(m map[string]any) { m["displayName"] = "a--b" }, "fieldValidationFailed"},
		{"digit first", "ValidationException", func(m map[string]any) { m["displayName"] = "1abc" }, "fieldValidationFailed"},
		{"localhost", "ValidationException", func(m map[string]any) { m["hostname"] = "LocalHost" }, "fieldValidationFailed"},
		{"hostname word", "ValidationException", func(m map[string]any) { m["hostname"] = "hostname" }, "fieldValidationFailed"},
		{"version", "ValidationException", func(m map[string]any) { m["hostname"] = "db-version1" }, "fieldValidationFailed"},
		{"reserved port", "ValidationException", func(m map[string]any) { m["scanListenerPortTcp"] = 7085 }, "fieldValidationFailed"},
		{"db servers", "ValidationException", func(m map[string]any) { m["dbServers"] = []any{"dbs_1"} }, "fieldValidationFailed"},
		{"control character", "ValidationException", func(m map[string]any) { m["sshPublicKeys"] = []any{"ssh-ed25519 A\x00B"} }, "fieldValidationFailed"},
		{"control in map", "ValidationException", func(m map[string]any) { m["tags"] = map[string]any{"k": "v\x01"} }, "fieldValidationFailed"},
		{"other zone", "ValidationException", func(m map[string]any) { m["odbNetworkId"] = other }, "fieldValidationFailed"},
		{"missing infrastructure", "ResourceNotFoundException", func(m map[string]any) { m["cloudExadataInfrastructureId"] = missing }, ""},
		{"missing network", "ResourceNotFoundException", func(m map[string]any) { m["odbNetworkId"] = "odbnet_missing01" }, ""},
		{"network as infrastructure", "ResourceNotFoundException", func(m map[string]any) { m["cloudExadataInfrastructureId"] = f.network }, ""},
		{"other Region ARN", "ResourceNotFoundException", func(m map[string]any) {
			m["odbNetworkId"] = strings.Replace(f.networkARN, "us-east-1", "ap-northeast-1", 1)
		}, ""},
	}
	for _, c := range cases {
		in := odbVMInput(f.infra, f.network, "db1")
		c.mutate(in)
		r := odbCall(h, "CreateCloudVmCluster", in)
		expect(t, r, 400, c.code)
		if c.reason != "" && r.body["reason"] != c.reason {
			t.Fatalf("%s: body %s", c.name, r.raw)
		}
		if c.code == "ResourceNotFoundException" && (str(r.body["resourceId"]) == "" || str(r.body["resourceType"]) == "") {
			t.Fatalf("%s: body %s", c.name, r.raw)
		}
	}
	avm := odbAVMInput(f.infra, f.network)
	avm["displayName"] = "x--y"
	expect(t, odbCall(h, "CreateCloudAutonomousVmCluster", avm), 400, "ValidationException")
	avm = odbAVMInput(f.infra, other)
	expect(t, odbCall(h, "CreateCloudAutonomousVmCluster", avm), 400, "ValidationException")
	// An Autonomous VM cluster takes no hostname rules or excluded SCAN ports.
	avm = odbAVMInput(f.infra, f.network)
	avm["scanListenerPortTls"] = 2484
	expect(t, odbCall(h, "CreateCloudAutonomousVmCluster", avm), 200, "")
	if f.rows("cloudVmCluster") != 0 || f.rows("cloudAutonomousVmCluster") != 1 {
		t.Fatal("refused creates stored a cluster")
	}
	// A refusal of the model's decoder also carries reason.
	r := odbCall(h, "CreateCloudVmCluster", map[string]any{"displayName": "x"})
	expect(t, r, 400, "ValidationException")
	if r.body["reason"] != "fieldValidationFailed" {
		t.Fatalf("decoder body %s", r.raw)
	}
	// A zone name and a zone ID cannot be compared, so they are accepted.
	named := odbCall(h, "CreateOdbNetwork", map[string]any{"displayName": "named", "availabilityZone": "us-east-1a", "clientSubnetCidr": "10.2.0.0/24"})
	expect(t, odbCall(h, "CreateCloudVmCluster", odbVMInput(f.infra, str(named.body["odbNetworkId"]), "db9")), 200, "")
}

func TestODBHostnamesAreUniquePerNetworkWithoutCase(t *testing.T) {
	f := newODB(t)
	h := f.h
	expect(t, odbCall(h, "CreateCloudVmCluster", odbVMInput(f.infra, f.network, "dbhost")), 200, "")
	r := odbCall(h, "CreateCloudVmCluster", odbVMInput(f.infra, f.network, "DBHost"))
	expect(t, r, 400, "ConflictException")
	if r.body["resourceType"] != "cloudVmCluster" || str(r.body["resourceId"]) == "" {
		t.Fatalf("conflict body %s", r.raw)
	}
	second := odbNetworkID(h, "net2", "use1-az4")
	expect(t, odbCall(h, "CreateCloudVmCluster", odbVMInput(f.infra, second, "dbhost")), 200, "")
	if f.rows("cloudVmCluster") != 2 {
		t.Fatalf("clusters %d", f.rows("cloudVmCluster"))
	}
}

func TestODBClusterAuthorization(t *testing.T) {
	f := newODB(t)
	h := f.h
	h.policy.calls = nil
	tagged := odbVMInput(f.infra, f.network, "db1")
	tagged["tags"] = map[string]any{"team": "a"}
	created := odbCall(h, "CreateCloudVmCluster", tagged)
	expect(t, created, 200, "")
	id := str(created.body["cloudVmClusterId"])
	arn := "arn:aws:odb:us-east-1:000000000000:cloud-vm-cluster/" + id
	dbNodes := "arn:aws:odb:us-east-1:000000000000:db-node/*"
	want := []string{"simulator-admin odb:CreateCloudVmCluster " + f.infraARN, "simulator-admin odb:CreateCloudVmCluster " + f.networkARN,
		"simulator-admin odb:CreateDbNode " + dbNodes, "simulator-admin odb:TagResource " + arn}
	if fmt.Sprint(h.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("calls %v", h.policy.calls)
	}
	// Without tags, TagResource is not evaluated; an Autonomous VM cluster needs no CreateDbNode.
	h.policy.calls = nil
	avm := odbCall(h, "CreateCloudAutonomousVmCluster", odbAVMInput(f.infra, f.network))
	expect(t, avm, 200, "")
	avmID := str(avm.body["cloudAutonomousVmClusterId"])
	want = []string{"simulator-admin odb:CreateCloudAutonomousVmCluster " + f.infraARN, "simulator-admin odb:CreateCloudAutonomousVmCluster " + f.networkARN}
	if fmt.Sprint(h.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("avm calls %v", h.policy.calls)
	}
	h.policy.calls = nil
	expect(t, odbCall(h, "ListCloudVmClusters", map[string]any{}), 200, "")
	expect(t, odbCall(h, "ListCloudVmClusters", map[string]any{"cloudExadataInfrastructureId": f.infra}), 200, "")
	expect(t, odbCall(h, "GetCloudVmCluster", map[string]any{"cloudVmClusterId": id}), 200, "")
	want = []string{"simulator-admin odb:ListCloudVmClusters *", "simulator-admin odb:ListCloudVmClusters " + f.infraARN, "simulator-admin odb:GetCloudVmCluster " + arn}
	if fmt.Sprint(h.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("read calls %v", h.policy.calls)
	}
	before := f.rows("cloudVmCluster")
	refusals := []struct {
		action, resource string
		call             func() reply
	}{
		{"odb:CreateCloudVmCluster", f.infraARN, func() reply { return odbCall(h, "CreateCloudVmCluster", odbVMInput(f.infra, f.network, "db2")) }},
		{"odb:CreateCloudVmCluster", f.networkARN, func() reply { return odbCall(h, "CreateCloudVmCluster", odbVMInput(f.infra, f.network, "db2")) }},
		{"odb:CreateDbNode", dbNodes, func() reply { return odbCall(h, "CreateCloudVmCluster", odbVMInput(f.infra, f.network, "db2")) }},
		{"odb:TagResource", "", func() reply {
			in := odbVMInput(f.infra, f.network, "db2")
			in["tags"] = map[string]any{"k": "v"}
			return odbCall(h, "CreateCloudVmCluster", in)
		}},
		{"odb:CreateCloudAutonomousVmCluster", f.networkARN, func() reply { return odbCall(h, "CreateCloudAutonomousVmCluster", odbAVMInput(f.infra, f.network)) }},
		{"odb:GetCloudVmCluster", arn, func() reply { return odbCall(h, "GetCloudVmCluster", map[string]any{"cloudVmClusterId": id}) }},
		{"odb:ListCloudVmClusters", f.infraARN, func() reply {
			return odbCall(h, "ListCloudVmClusters", map[string]any{"cloudExadataInfrastructureId": f.infra})
		}},
		{"odb:ListCloudAutonomousVmClusters", "*", func() reply { return odbCall(h, "ListCloudAutonomousVmClusters", map[string]any{}) }},
		{"odb:DeleteCloudVmCluster", arn, func() reply { return odbCall(h, "DeleteCloudVmCluster", map[string]any{"cloudVmClusterId": id}) }},
		{"odb:DeleteDbNode", dbNodes, func() reply { return odbCall(h, "DeleteCloudVmCluster", map[string]any{"cloudVmClusterId": id}) }},
		{"odb:DeleteCloudAutonomousVmCluster", "", func() reply {
			return odbCall(h, "DeleteCloudAutonomousVmCluster", map[string]any{"cloudAutonomousVmClusterId": avmID})
		}},
	}
	for _, c := range refusals {
		key := c.action
		if c.resource != "" {
			key += " " + c.resource
		}
		h.policy.deny[key] = true
		expect(t, c.call(), 400, "AccessDeniedException")
		delete(h.policy.deny, key)
		h.engine.cfg.Authorize = func(ctx context.Context, principal, a, resource string) (string, error) {
			if a == c.action {
				return "implicit-deny", nil
			}
			return h.policy.authorize(ctx, principal, a, resource)
		}
		expect(t, c.call(), 400, "AccessDeniedException")
		h.engine.cfg.Authorize = h.policy.authorize
	}
	if f.rows("cloudVmCluster") != before || f.rows("cloudAutonomousVmCluster") != 1 {
		t.Fatal("a denied request changed state")
	}
	// A denied caller learns nothing about a missing cluster.
	h.policy.deny["odb:GetCloudVmCluster"] = true
	expect(t, odbCall(h, "GetCloudVmCluster", map[string]any{"cloudVmClusterId": "vmc_missing0001"}), 400, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	expect(t, odbCall(h, "DeleteCloudVmCluster", map[string]any{"cloudVmClusterId": id}), 200, "")
}

func TestODBGenericCreatesCheckTagResourceOnlyWithTags(t *testing.T) {
	h := newHarness(t, oracleDatabaseAtAWS)
	in := map[string]any{"displayName": "n", "availabilityZoneId": "use1-az4", "clientSubnetCidr": "10.0.0.0/24", "tags": map[string]any{"a": "b"}}
	h.policy.deny["odb:TagResource"] = true
	expect(t, odbCall(h, "CreateOdbNetwork", in), 400, "AccessDeniedException")
	expect(t, odbCall(h, "CreateCloudExadataInfrastructure", map[string]any{"displayName": "e", "shape": "Exadata.X9M", "availabilityZoneId": "use1-az4",
		"computeCount": 2, "storageCount": 3, "tags": map[string]any{"a": "b"}}), 400, "AccessDeniedException")
	delete(in, "tags")
	expect(t, odbCall(h, "CreateOdbNetwork", in), 200, "")
}

func TestODBNetworkAndInfrastructureValidation(t *testing.T) {
	h := newHarness(t, oracleDatabaseAtAWS)
	base := func(extra map[string]any) map[string]any {
		in := map[string]any{"displayName": "n", "availabilityZoneId": "use1-az4", "clientSubnetCidr": "10.0.0.0/24"}
		for k, v := range extra {
			in[k] = v
		}
		return in
	}
	for _, bad := range []map[string]any{
		{"clientSubnetCidr": "10.0.0.0/28"}, {"clientSubnetCidr": "10.0.0.0/15"}, {"backupSubnetCidr": "10.1.0.0/29"},
		{"backupSubnetCidr": "10.1.0.0/15"}, {"displayName": "a--b"}, {"displayName": "-a"}, {"clientSubnetCidr": "fd00::/64"},
	} {
		r := odbCall(h, "CreateOdbNetwork", base(bad))
		expect(t, r, 400, "ValidationException")
		if r.body["reason"] != "fieldValidationFailed" {
			t.Fatalf("%v: %s", bad, r.raw)
		}
	}
	expect(t, odbCall(h, "CreateOdbNetwork", base(map[string]any{"clientSubnetCidr": "10.0.0.0/27", "backupSubnetCidr": "10.1.0.0/28"})), 200, "")
	expect(t, odbCall(h, "CreateOdbNetwork", base(map[string]any{"clientSubnetCidr": "10.0.0.0/16", "backupSubnetCidr": "10.1.0.0/16", "displayName": "_a-b_c"})), 200, "")
	net := str(odbCall(h, "ListOdbNetworks", map[string]any{}).body["odbNetworks"].([]any)[0].(map[string]any)["odbNetworkId"])
	expect(t, odbCall(h, "UpdateOdbNetwork", map[string]any{"odbNetworkId": net, "displayName": "x--y"}), 400, "ValidationException")
	expect(t, odbCall(h, "CreateCloudExadataInfrastructure", map[string]any{"displayName": "e--x", "shape": "Exadata.X9M", "availabilityZoneId": "use1-az4",
		"computeCount": 2, "storageCount": 3}), 400, "ValidationException")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind='cloudExadataInfrastructure'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("infrastructures %d %v", n, err)
	}
}

func TestODBDeletesRefuseResourcesInUse(t *testing.T) {
	f := newODB(t)
	h := f.h
	vm := str(odbCall(h, "CreateCloudVmCluster", odbVMInput(f.infra, f.network, "db1")).body["cloudVmClusterId"])
	r := odbCall(h, "DeleteOdbNetwork", map[string]any{"odbNetworkId": f.network, "deleteAssociatedResources": false})
	expect(t, r, 400, "ValidationException")
	if r.body["reason"] != "other" {
		t.Fatalf("network body %s", r.raw)
	}
	r = odbCall(h, "DeleteCloudExadataInfrastructure", map[string]any{"cloudExadataInfrastructureId": f.infra})
	expect(t, r, 400, "ConflictException")
	if r.body["resourceId"] != f.infra || r.body["resourceType"] != "cloudExadataInfrastructure" {
		t.Fatalf("infra body %s", r.raw)
	}
	expect(t, odbCall(h, "DeleteCloudVmCluster", map[string]any{"cloudVmClusterId": vm}), 200, "")
	avm := str(odbCall(h, "CreateCloudAutonomousVmCluster", odbAVMInput(f.infra, f.network)).body["cloudAutonomousVmClusterId"])
	expect(t, odbCall(h, "DeleteOdbNetwork", map[string]any{"odbNetworkId": f.network, "deleteAssociatedResources": true}), 400, "ValidationException")
	expect(t, odbCall(h, "DeleteCloudExadataInfrastructure", map[string]any{"cloudExadataInfrastructureId": f.infra}), 400, "ConflictException")
	expect(t, odbCall(h, "DeleteCloudAutonomousVmCluster", map[string]any{"cloudAutonomousVmClusterId": avm}), 200, "")
	expect(t, odbCall(h, "DeleteOdbNetwork", map[string]any{"odbNetworkId": f.network, "deleteAssociatedResources": true}), 200, "")
	expect(t, odbCall(h, "DeleteCloudExadataInfrastructure", map[string]any{"cloudExadataInfrastructureId": f.infra}), 200, "")
	// A cluster of another Region does not keep this Region's network in use.
	f2 := newODB(t)
	far := odbIn(f2.h, "ap-northeast-1", "CreateOdbNetwork", map[string]any{"displayName": "n", "availabilityZoneId": "apne1-az1", "clientSubnetCidr": "10.0.0.0/24"})
	farInfra := odbIn(f2.h, "ap-northeast-1", "CreateCloudExadataInfrastructure", map[string]any{"displayName": "e", "shape": "Exadata.X9M", "availabilityZoneId": "apne1-az1", "computeCount": 2, "storageCount": 3})
	in := odbVMInput(str(farInfra.body["cloudExadataInfrastructureId"]), str(far.body["odbNetworkId"]), "db1")
	expect(t, odbIn(f2.h, "ap-northeast-1", "CreateCloudVmCluster", in), 200, "")
	expect(t, odbCall(f2.h, "DeleteOdbNetwork", map[string]any{"odbNetworkId": f2.network, "deleteAssociatedResources": true}), 200, "")
}

func TestODBClientTokensReplayOrConflict(t *testing.T) {
	f := newODB(t)
	h := f.h
	in := odbVMInput(f.infra, f.network, "db1")
	in["clientToken"] = "token-0001"
	first := odbCall(h, "CreateCloudVmCluster", in)
	expect(t, first, 200, "")
	again := odbCall(h, "CreateCloudVmCluster", in)
	expect(t, again, 200, "")
	if again.body["cloudVmClusterId"] != first.body["cloudVmClusterId"] || f.rows("cloudVmCluster") != 1 {
		t.Fatalf("replay %s %s", first.raw, again.raw)
	}
	changed := odbVMInput(f.infra, f.network, "db2")
	changed["clientToken"] = "token-0001"
	expect(t, odbCall(h, "CreateCloudVmCluster", changed), 400, "ConflictException")
	// The token is forgotten after 24 hours, twice over.
	h.now = h.now.Add(25 * time.Hour)
	expect(t, odbCall(h, "CreateCloudVmCluster", changed), 200, "")
	h.now = h.now.Add(49 * time.Hour)
	changed["hostname"], changed["displayName"] = "db3", "vm_db3"
	expect(t, odbCall(h, "CreateCloudVmCluster", changed), 200, "")
	// A token whose cluster was deleted is refused rather than reused.
	avm := odbAVMInput(f.infra, f.network)
	avm["clientToken"] = "token-avm01"
	id := str(odbCall(h, "CreateCloudAutonomousVmCluster", avm).body["cloudAutonomousVmClusterId"])
	expect(t, odbCall(h, "DeleteCloudAutonomousVmCluster", map[string]any{"cloudAutonomousVmClusterId": id}), 200, "")
	expect(t, odbCall(h, "CreateCloudAutonomousVmCluster", avm), 400, "ConflictException")
}

func TestODBClusterPagesAndRegions(t *testing.T) {
	f := newODB(t)
	h := f.h
	exa2 := odbInfraID(h, "exa2", "use1-az4")
	for i := 0; i < 3; i++ {
		expect(t, odbCall(h, "CreateCloudVmCluster", odbVMInput(f.infra, f.network, fmt.Sprintf("a%d", i))), 200, "")
	}
	expect(t, odbCall(h, "CreateCloudVmCluster", odbVMInput(exa2, f.network, "b0")), 200, "")
	var hosts []string
	token := ""
	pages := 0
	for {
		in := map[string]any{"maxResults": 1, "cloudExadataInfrastructureId": f.infra}
		if token != "" {
			in["nextToken"] = token
		}
		r := odbCall(h, "ListCloudVmClusters", in)
		expect(t, r, 200, "")
		for _, item := range r.body["cloudVmClusters"].([]any) {
			hosts = append(hosts, str(item.(map[string]any)["hostname"]))
		}
		pages++
		token = str(r.body["nextToken"])
		if token == "" {
			break
		}
		// A token is bound to its filter.
		expect(t, odbCall(h, "ListCloudVmClusters", map[string]any{"nextToken": token}), 400, "ValidationException")
	}
	if fmt.Sprint(hosts) != "[a0 a1 a2]" || pages != 3 {
		t.Fatalf("pages %d hosts %v", pages, hosts)
	}
	if r := odbCall(h, "ListCloudVmClusters", map[string]any{}); len(r.body["cloudVmClusters"].([]any)) != 4 {
		t.Fatalf("all %s", r.raw)
	}
	expect(t, odbCall(h, "ListCloudVmClusters", map[string]any{"cloudExadataInfrastructureId": "exa_missing0001"}), 400, "ResourceNotFoundException")
	// Another Region sees nothing and cannot reach this Region's clusters.
	if r := odbIn(h, "ap-northeast-1", "ListCloudVmClusters", map[string]any{}); len(r.body["cloudVmClusters"].([]any)) != 0 {
		t.Fatalf("other Region %s", r.raw)
	}
	id := str(odbCall(h, "ListCloudVmClusters", map[string]any{}).body["cloudVmClusters"].([]any)[0].(map[string]any)["cloudVmClusterId"])
	expect(t, odbIn(h, "ap-northeast-1", "GetCloudVmCluster", map[string]any{"cloudVmClusterId": id}), 400, "ResourceNotFoundException")
	expect(t, odbIn(h, "ap-northeast-1", "DeleteCloudVmCluster", map[string]any{"cloudVmClusterId": id}), 400, "ResourceNotFoundException")
	expect(t, odbIn(h, "ap-northeast-1", "ListCloudVmClusters", map[string]any{"cloudExadataInfrastructureId": f.infraARN}), 400, "ResourceNotFoundException")
	expect(t, odbCall(h, "GetCloudVmCluster", map[string]any{"cloudVmClusterId": id}), 200, "")
}

func TestODBClusterLimitPerRegion(t *testing.T) {
	f := newODB(t)
	h := f.h
	for i := 0; i < odbClustersPerRegion; i++ {
		expect(t, odbCall(h, "CreateCloudVmCluster", odbVMInput(f.infra, f.network, fmt.Sprintf("h%d", i))), 200, "")
	}
	r := odbCall(h, "CreateCloudVmCluster", odbVMInput(f.infra, f.network, "over"))
	expect(t, r, 400, "ServiceQuotaExceededException")
	if r.body["quotaCode"] != "simulator-limit" || r.body["resourceType"] != "cloudVmCluster" {
		t.Fatalf("quota body %s", r.raw)
	}
	if f.rows("cloudVmCluster") != odbClustersPerRegion {
		t.Fatal("over-limit create stored a cluster")
	}
	expect(t, odbCall(h, "CreateCloudAutonomousVmCluster", odbAVMInput(f.infra, f.network)), 200, "")
}

func TestODBStateSurvivesRestartAndOldRowsLoad(t *testing.T) {
	f := newODB(t)
	h := f.h
	id := str(odbCall(h, "CreateCloudVmCluster", odbVMInput(f.infra, f.network, "db1")).body["cloudVmClusterId"])
	// A network stored by the previous release as PROVISIONING.
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('odb','us-east-1','odbNetwork','','odbnet_old0000001','old',
		'arn:aws:odb:us-east-1:000000000000:odb-network/odbnet_old0000001','{"availabilityZoneId":"use1-az4","clientSubnetCidr":"10.9.0.0/24","createdAt":"2026-11-01T09:30:00.25Z","displayName":"old","odbNetworkArn":"arn:aws:odb:us-east-1:000000000000:odb-network/odbnet_old0000001","odbNetworkId":"odbnet_old0000001","status":"PROVISIONING"}','{}',900,1)`)
	engine, err := New(h.db, h.engine.cfg, []*Service{oracleDatabaseAtAWS})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if r := odbCall(h, "GetCloudVmCluster", map[string]any{"cloudVmClusterId": id}); r.status != 200 || r.body["cloudVmCluster"].(map[string]any)["hostname"] != "db1" {
		t.Fatalf("after restart %s", r.raw)
	}
	old := odbCall(h, "GetOdbNetwork", map[string]any{"odbNetworkId": "odbnet_old0000001"})
	expect(t, old, 200, "")
	n := old.body["odbNetwork"].(map[string]any)
	if n["status"] != "FAILED" || n["statusReason"] != odbNotProvisioned || n["createdAt"] != "2026-11-01T09:30:00.250Z" {
		t.Fatalf("old row %s", old.raw)
	}
	if r := odbCall(h, "ListOdbNetworks", map[string]any{}); !strings.Contains(r.raw, `"status":"FAILED"`) || strings.Contains(r.raw, "PROVISIONING") {
		t.Fatalf("list %s", r.raw)
	}
	var stored string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE id='odbnet_old0000001'").Scan(&stored); err != nil || !strings.Contains(stored, "PROVISIONING") {
		t.Fatalf("old row rewritten: %s %v", stored, err)
	}
	expect(t, odbCall(h, "CreateCloudVmCluster", odbVMInput(f.infra, "odbnet_old0000001", "db2")), 200, "")
	expect(t, odbCall(h, "DeleteOdbNetwork", map[string]any{"odbNetworkId": "odbnet_old0000001", "deleteAssociatedResources": true}), 400, "ValidationException")
}

func TestODBConcurrentCreatesNeverFail(t *testing.T) {
	f := newODB(t)
	h := f.h
	var wg sync.WaitGroup
	statuses := make(chan int, 30)
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses <- odbCall(h, "CreateCloudVmCluster", odbVMInput(f.infra, f.network, fmt.Sprintf("c%d", i%15))).status
		}(i)
	}
	wg.Wait()
	close(statuses)
	ok := 0
	for s := range statuses {
		switch s {
		case 200:
			ok++
		case 400:
		default:
			t.Fatalf("status %d", s)
		}
	}
	if ok != odbClustersPerRegion || f.rows("cloudVmCluster") != odbClustersPerRegion {
		t.Fatalf("created %d stored %d", ok, f.rows("cloudVmCluster"))
	}
}

func TestODBUnboundOperationsAnswer501(t *testing.T) {
	h := newHarness(t, oracleDatabaseAtAWS)
	for _, op := range []string{"ListDbServers", "GetDbNode", "StartDbNode", "CreateOdbPeeringConnection", "ListGiVersions", "GetOciOnboardingStatus",
		"InitializeService", "AcceptMarketplaceRegistration", "AssociateIamRoleToResource", "ListAutonomousVirtualMachines"} {
		expect(t, odbCall(h, op, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestODBClusterStorageFaultsAreAtomic(t *testing.T) {
	cases := []struct {
		name, op string
		in       func(infra, network, vm string) map[string]any
	}{
		{"create", "CreateCloudVmCluster", func(infra, network, _ string) map[string]any {
			in := odbVMInput(infra, network, "db2")
			in["clientToken"] = "token-fault1"
			return in
		}},
		{"create autonomous", "CreateCloudAutonomousVmCluster", func(infra, network, _ string) map[string]any { return odbAVMInput(infra, network) }},
		{"delete", "DeleteCloudVmCluster", func(_, _, vm string) map[string]any { return map[string]any{"cloudVmClusterId": vm} }},
		{"list", "ListCloudVmClusters", func(infra, _, _ string) map[string]any { return map[string]any{"cloudExadataInfrastructureId": infra} }},
		{"get", "GetCloudVmCluster", func(_, _, vm string) map[string]any { return map[string]any{"cloudVmClusterId": vm} }},
		{"delete network in use", "DeleteOdbNetwork", func(_, network, _ string) map[string]any {
			return map[string]any{"odbNetworkId": network, "deleteAssociatedResources": true}
		}},
	}
	for _, c := range cases {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
			cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
				Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
			e, err := New(db, cfg, []*Service{oracleDatabaseAtAWS})
			if err != nil {
				t.Fatal(err)
			}
			b := e.bindings[0]
			call := func(name string, input map[string]any) (map[string]any, error) {
				return (&request{e: e, b: b, op: b.ops[name], official: b.model.Operations[name], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: "us-east-1", input: input}).execute()
			}
			n, err := call("CreateOdbNetwork", map[string]any{"displayName": "n", "availabilityZoneId": "use1-az4", "clientSubnetCidr": "10.0.0.0/24"})
			if err != nil {
				t.Fatal(err)
			}
			x, err := call("CreateCloudExadataInfrastructure", map[string]any{"displayName": "e", "shape": "Exadata.X9M", "availabilityZoneId": "use1-az4", "computeCount": int64(2), "storageCount": int64(3)})
			if err != nil {
				t.Fatal(err)
			}
			network, infra := n["odbNetworkId"].(string), x["cloudExadataInfrastructureId"].(string)
			v, err := call("CreateCloudVmCluster", odbVMInput(infra, network, "db1"))
			if err != nil {
				t.Fatal(err)
			}
			vm := v["cloudVmClusterId"].(string)
			return func(context.Context) error {
				_, err := call(c.op, c.in(infra, network, vm))
				if c.op == "DeleteOdbNetwork" && err != nil && strings.Contains(err.Error(), "delete the cluster first") {
					return nil
				}
				return err
			}
		}
		t.Run(c.name, func(t *testing.T) {
			t.Run("all writes survive failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
		})
	}
}

// Refusals from the generic network, infrastructure and tag operations carry
// the members their modeled exceptions require.
func TestODBGenericRefusalsCarryModeledMembers(t *testing.T) {
	h := newHarness(t, oracleDatabaseAtAWS)
	r := odbCall(h, "GetOdbNetwork", map[string]any{"odbNetworkId": "odbnet_missing01"})
	expect(t, r, 400, "ResourceNotFoundException")
	if r.body["resourceId"] != "odbnet_missing01" || r.body["resourceType"] != "odbNetwork" {
		t.Fatalf("network body %s", r.raw)
	}
	missingARN := "arn:aws:odb:us-east-1:000000000000:cloud-vm-cluster/vmc_missing0001"
	r = odbCall(h, "TagResource", map[string]any{"resourceArn": missingARN, "tags": map[string]any{"a": "b"}})
	expect(t, r, 400, "ResourceNotFoundException")
	if r.body["resourceId"] != missingARN || r.body["resourceType"] != "resource" {
		t.Fatalf("tag body %s", r.raw)
	}
	for i := 0; i < 10; i++ {
		odbNetworkID(h, fmt.Sprintf("n%d", i), "use1-az4")
	}
	r = odbCall(h, "CreateOdbNetwork", map[string]any{"displayName": "over", "availabilityZoneId": "use1-az4", "clientSubnetCidr": "10.0.0.0/24"})
	expect(t, r, 400, "ServiceQuotaExceededException")
	if r.body["quotaCode"] != "simulator-limit" || r.body["resourceType"] != "odbNetwork" {
		t.Fatalf("quota body %s", r.raw)
	}
	f := newODB(t)
	in := odbVMInput(f.infra, f.network, "db1")
	in["tags"] = map[string]any{"k\x02": "v"}
	expect(t, odbCall(f.h, "CreateCloudVmCluster", in), 400, "ValidationException")
}
