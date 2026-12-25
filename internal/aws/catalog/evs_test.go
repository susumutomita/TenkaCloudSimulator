package catalog

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type evsTest struct{ *harness }

// evsSubnets stands in for the EC2 store, whose own test is in package aws. It
// writes in the transaction it is given, so that the fault sweeps see it.
type evsSubnets struct{}

const evsSubnetsSchema = "CREATE TABLE IF NOT EXISTS evs_test_subnets(owner TEXT,id TEXT UNIQUE)"

func (evsSubnets) Provide(ctx context.Context, tx *sql.Tx, _, owner, _, service string, _, cidrs []string) (string, []string, error) {
	if service == "subnet-00000000" {
		return "", nil, &EC2NetworkProblem{Code: "InvalidSubnetID.NotFound", Message: "no such subnet"}
	}
	var ids []string
	for _, cidr := range cidrs {
		ids = append(ids, "subnet-"+owner[len(owner)-10:]+cidr)
		if _, err := tx.ExecContext(ctx, "INSERT INTO evs_test_subnets VALUES(?,?)", owner, ids[len(ids)-1]); err != nil {
			return "", nil, err
		}
	}
	return "us-east-1b", ids, nil
}

func (evsSubnets) Release(ctx context.Context, tx *sql.Tx, _, owner string, subnets []string) error {
	for _, id := range subnets {
		if err := exactlyOne(tx.ExecContext(ctx, "DELETE FROM evs_test_subnets WHERE owner=? AND id=?", owner, id)); err != nil {
			return err
		}
	}
	return nil
}

func newEVSTest(t *testing.T) *evsTest {
	t.Helper()
	e := &evsTest{newHarness(t, elasticVMware)}
	e.engine.cfg.EVSNetwork = evsSubnets{}
	if _, err := e.db.Exec(evsSubnetsSchema); err != nil {
		t.Fatal(err)
	}
	// Non-zero milliseconds so a revert to second precision is noticed.
	e.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return e
}

// send performs one JSON 1.0 request signed for a Region. It never calls
// t.Fatal, so it is safe in goroutines.
func (e *evsTest) send(region, op string, input any) reply {
	b := e.binding(evsModel)
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-"+b.model.Metadata.JSONVersion)
	sign(req, b.signingName(), region)
	recorder := httptest.NewRecorder()
	e.engine.ServeHTTP(recorder, req)
	out := reply{status: recorder.Code, header: recorder.Header(), raw: recorder.Body.String()}
	decoder := json.NewDecoder(bytes.NewReader(recorder.Body.Bytes()))
	decoder.UseNumber()
	_ = decoder.Decode(&out.body)
	return out
}

func (e *evsTest) call(op string, input any) reply {
	e.t.Helper()
	return e.send("us-east-1", op, input)
}

// evsKey builds a licence key of the documented form at run time, so no
// literal key sits in the test source.
func evsKey() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ0123456789"
	b := make([]byte, 25)
	_, _ = rand.Read(b)
	var parts []string
	for i := 0; i < 25; i += 5 {
		chunk := make([]byte, 5)
		for j := range chunk {
			chunk[j] = alphabet[int(b[i+j])%len(alphabet)]
		}
		parts = append(parts, string(chunk))
	}
	return strings.Join(parts, "-")
}

// evsInput is a complete CreateEnvironment request; prefix keeps host names
// and the second octet of every CIDR distinct between environments.
func evsInput(prefix string, octet int) map[string]any {
	vlans := map[string]any{}
	for i, member := range evsVlanMembers {
		vlans[member] = map[string]any{"cidr": fmt.Sprintf("10.%d.%d.0/24", octet, i)}
	}
	var hosts []any
	for i := 1; i <= 4; i++ {
		hosts = append(hosts, map[string]any{"hostName": fmt.Sprintf("%s-esx%d", prefix, i), "keyName": "ops-key", "instanceType": "i4i.metal"})
	}
	names := map[string]any{}
	for _, member := range []string{"vCenter", "nsx", "nsxManager1", "nsxManager2", "nsxManager3", "nsxEdge1", "nsxEdge2", "sddcManager", "cloudBuilder"} {
		names[member] = prefix + "-" + strings.ToLower(member)
	}
	return map[string]any{
		"environmentName": prefix, "vpcId": "vpc-0123456789abcdef0", "serviceAccessSubnetId": "subnet-0123456789abcdef0",
		"vcfVersion": "VCF-5.2.1", "termsAccepted": true, "siteId": "site-1",
		"licenseInfo":      []any{map[string]any{"solutionKey": evsKey(), "vsanKey": evsKey()}},
		"initialVlans":     vlans,
		"hosts":            hosts,
		"connectivityInfo": map[string]any{"privateRouteServerPeerings": []any{"rsp-1", "rsp-2"}},
		"vcfHostnames":     names,
	}
}

// evsSelfInput asks for an environment whose VCF the customer installs.
func evsSelfInput(prefix string, octet int) map[string]any {
	input := evsInput(prefix, octet)
	input["vcfVersion"], input["vpcId"] = "SELF_DEPLOYED", fmt.Sprintf("vpc-%017x", octet)
	for _, member := range []string{"licenseInfo", "hosts", "vcfHostnames", "siteId", "connectivityInfo"} {
		delete(input, member)
	}
	return input
}

func (e *evsTest) create(input map[string]any) map[string]any {
	e.t.Helper()
	r := e.call("CreateEnvironment", input)
	expect(e.t, r, 200, "")
	return r.body["environment"].(map[string]any)
}

func (e *evsTest) dump() string {
	e.t.Helper()
	var out strings.Builder
	for _, query := range []string{"SELECT id,region,name,document,hosts,vlans,tags,created_ms,modified_ms,seq FROM aws_evs_environments ORDER BY id", "SELECT * FROM aws_evs_host_names ORDER BY region,host_name", "SELECT * FROM evs_test_subnets ORDER BY id"} {
		rows, err := e.db.Query(query)
		if err != nil {
			e.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				e.t.Fatal(err)
			}
			fmt.Fprintln(&out, values...)
		}
		rows.Close()
	}
	return out.String()
}

func (e *evsTest) restart() {
	e.t.Helper()
	engine, err := New(e.db, e.engine.cfg, []*Service{elasticVMware})
	if err != nil {
		e.t.Fatal(err)
	}
	e.engine = engine
}

func TestEVSEnvironmentLifecycleOverTheWire(t *testing.T) {
	e := newEVSTest(t)
	input := evsInput("lab", 1)
	input["tags"] = map[string]any{"team": "vmware"}
	input["kmsKeyId"] = "alias/evs"
	input["serviceAccessSecurityGroups"] = map[string]any{"securityGroups": []any{"sg-0abc"}}
	input["clientToken"] = "token-1"
	env := e.create(input)
	id := str(env["environmentId"])
	if !evsEnvironmentID.MatchString(id) || env["environmentArn"] != "arn:aws:evs:us-east-1:000000000000:environment/"+id ||
		env["environmentState"] != "CREATING" || env["stateDetails"] != evsStateDetails || env["environmentName"] != "lab" ||
		env["vcfVersion"] != "VCF-5.2.1" || env["termsAccepted"] != true || env["kmsKeyId"] != "alias/evs" || env["siteId"] != "site-1" {
		t.Fatalf("unexpected environment %v", env)
	}
	if fmt.Sprint(env["licenseInfo"]) != fmt.Sprint(input["licenseInfo"]) || fmt.Sprint(env["vcfHostnames"]) != fmt.Sprint(input["vcfHostnames"]) ||
		fmt.Sprint(env["connectivityInfo"]) != fmt.Sprint(input["connectivityInfo"]) || fmt.Sprint(env["serviceAccessSecurityGroups"]) != fmt.Sprint(input["serviceAccessSecurityGroups"]) {
		t.Fatalf("echoed members differ: %v", env)
	}
	for _, member := range []string{"createdAt", "modifiedAt"} {
		if env[member] != json.Number("1793966400.123") {
			t.Fatalf("%s must be epoch seconds with milliseconds on the wire, got %T %v", member, env[member], env[member])
		}
	}
	for _, absent := range []string{"environmentStatus", "checks", "credentials", "hosts", "initialVlans", "tags", "clientToken"} {
		if _, ok := env[absent]; ok {
			t.Fatalf("%s must not be reported: %v", absent, env)
		}
	}
	got := e.call("GetEnvironment", map[string]any{"environmentId": id})
	expect(t, got, 200, "")
	if fmt.Sprint(got.body["environment"]) != fmt.Sprint(env) {
		t.Fatalf("get differs from create:\n%v\n%v", got.body["environment"], env)
	}
	listed := e.call("ListEnvironments", map[string]any{})
	expect(t, listed, 200, "")
	summaries := listed.body["environmentSummaries"].([]any)
	want := map[string]any{"environmentId": id, "environmentArn": env["environmentArn"], "environmentName": "lab", "vcfVersion": "VCF-5.2.1",
		"environmentState": "CREATING", "createdAt": env["createdAt"], "modifiedAt": env["modifiedAt"]}
	if len(summaries) != 1 || fmt.Sprint(summaries[0]) != fmt.Sprint(want) {
		t.Fatalf("summary %v", summaries)
	}
	if _, ok := listed.body["nextToken"]; ok {
		t.Fatal("a single page must not carry a nextToken")
	}
	tags := e.call("ListTagsForResource", map[string]any{"resourceArn": env["environmentArn"]})
	if fmt.Sprint(tags.body["tags"]) != "map[team:vmware]" {
		t.Fatalf("tags %s", tags.raw)
	}
	// Elapsed time never makes an environment CREATED: nothing is deployed.
	e.now = e.now.Add(30 * 24 * time.Hour)
	e.restart()
	if got := e.call("GetEnvironment", map[string]any{"environmentId": id}); got.body["environment"].(map[string]any)["environmentState"] != "CREATING" {
		t.Fatalf("after restart and a month %s", got.raw)
	}
	deleted := e.call("DeleteEnvironment", map[string]any{"environmentId": id, "clientToken": "t"})
	expect(t, deleted, 200, "")
	d := deleted.body["environment"].(map[string]any)
	if d["environmentState"] != "DELETED" || d["environmentId"] != id || d["createdAt"] != env["createdAt"] || d["modifiedAt"] == env["modifiedAt"] {
		t.Fatalf("deleted %v", d)
	}
	expect(t, e.call("GetEnvironment", map[string]any{"environmentId": id}), 400, "ResourceNotFoundException")
	expect(t, e.call("DeleteEnvironment", map[string]any{"environmentId": id}), 400, "ResourceNotFoundException")
	expect(t, e.call("ListTagsForResource", map[string]any{"resourceArn": env["environmentArn"]}), 400, "ResourceNotFoundException")
	if e.dump() != "" {
		t.Fatalf("delete left rows: %s", e.dump())
	}
	// The name and host names are free again.
	e.create(evsInput("lab", 1))
}

func TestEVSHostAndVlanOperationsAnswerTheDocumentedRefusals(t *testing.T) {
	e := newEVSTest(t)
	id := str(e.create(evsInput("lab", 1))["environmentId"])
	missing := "env-ZZZZZZZZZZ"
	for _, op := range []string{"ListEnvironmentHosts", "ListEnvironmentVlans"} {
		r := e.call(op, map[string]any{"environmentId": id, "maxResults": 5})
		expect(t, r, 400, "ValidationException")
		if !strings.Contains(r.raw, "still initializing") {
			t.Fatalf("%s %s", op, r.raw)
		}
		expect(t, e.call(op, map[string]any{"environmentId": missing}), 400, "ResourceNotFoundException")
		expect(t, e.call(op, map[string]any{"environmentId": id, "maxResults": 0}), 400, "ValidationException")
	}
	host := map[string]any{"hostName": "lab-esx5", "keyName": "ops-key", "instanceType": "i4i.metal"}
	r := e.call("CreateEnvironmentHost", map[string]any{"environmentId": id, "host": host})
	expect(t, r, 400, "ValidationException")
	if !strings.Contains(r.raw, "after the environment is deployed") {
		t.Fatal(r.raw)
	}
	// CreateEnvironmentHost models no ResourceNotFoundException.
	expect(t, e.call("CreateEnvironmentHost", map[string]any{"environmentId": missing, "host": host}), 400, "ValidationException")
	both := map[string]any{"hostName": "x", "keyName": "k", "instanceType": "i4i.metal", "dedicatedHostId": "h-0123456789abcdef0", "placementGroupId": "pg-0123456789abcdef0"}
	before := len(e.policy.calls)
	expect(t, e.call("CreateEnvironmentHost", map[string]any{"environmentId": id, "host": both}), 400, "ValidationException")
	if len(e.policy.calls) != before {
		t.Fatal("an invalid host must be refused before authorization")
	}
	expect(t, e.call("DeleteEnvironmentHost", map[string]any{"environmentId": id, "hostName": "lab-esx1"}), 400, "ValidationException")
	expect(t, e.call("DeleteEnvironmentHost", map[string]any{"environmentId": missing, "hostName": "lab-esx1"}), 400, "ResourceNotFoundException")
	for _, op := range []string{"AssociateEipToVlan", "DisassociateEipFromVlan", "GetVersions", "CreateEnvironmentConnector", "CreateEntitlement"} {
		expect(t, e.call(op, map[string]any{}), 501, "UnknownOperationException")
	}
}

// The state of a self-deployed environment comes from what the simulator really
// has: the VLAN subnets, and no host.
func TestEVSSelfDeployedEnvironmentHasVlansAndNoWorkingHost(t *testing.T) {
	e := newEVSTest(t)
	before := e.dump()
	for name, change := range map[string]func(map[string]any){
		"licence":      func(in map[string]any) { in["licenseInfo"] = evsInput("x", 1)["licenseInfo"] },
		"hosts":        func(in map[string]any) { in["hosts"] = evsInput("x", 1)["hosts"] },
		"appliances":   func(in map[string]any) { in["vcfHostnames"] = evsInput("x", 1)["vcfHostnames"] },
		"site":         func(in map[string]any) { in["siteId"] = "site-1" },
		"route server": func(in map[string]any) { in["connectivityInfo"] = evsInput("x", 1)["connectivityInfo"] },
		"other vMotion": func(in map[string]any) {
			in["initialVlans"].(map[string]any)["vMotion"] = map[string]any{"cidr": "10.1.2.0/25"}
		},
		"public HCX":       func(in map[string]any) { in["initialVlans"].(map[string]any)["isHcxPublic"] = true },
		"refusal from EC2": func(in map[string]any) { in["serviceAccessSubnetId"] = "subnet-00000000" },
	} {
		input := evsSelfInput("self", 1)
		change(input)
		if r := e.call("CreateEnvironment", input); r.status != 400 || r.code() != "ValidationException" || e.dump() != before {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}

	// The subnets need the caller's own permission, on the VPC and on the subnet.
	for _, resource := range []string{"vpc/" + str(evsSelfInput("self", 1)["vpcId"]), "subnet/*"} {
		denied := "ec2:CreateSubnet arn:aws:ec2:us-east-1:000000000000:" + resource
		e.policy.deny[denied] = true
		if r := e.call("CreateEnvironment", evsSelfInput("self", 1)); r.status != 403 || e.dump() != before {
			t.Fatalf("without %s: %d %s", denied, r.status, r.raw)
		}
		delete(e.policy.deny, denied)
	}

	env := e.create(evsSelfInput("self", 1))
	id := str(env["environmentId"])
	second := evsSelfInput("second", 3)
	second["vpcId"] = evsSelfInput("self", 1)["vpcId"]
	if r := e.call("CreateEnvironment", second); r.status != 400 || !strings.Contains(r.raw, "already uses this VPC") {
		t.Fatalf("a second environment in the VPC: %d %s", r.status, r.raw)
	}
	named := map[string]any{"environmentId": id}
	if env["environmentState"] != "CREATING" {
		t.Fatalf("a create answers %v", env)
	}
	e.create(evsInput("vcf", 2))
	e.restart()
	got := e.call("GetEnvironment", named).body["environment"].(map[string]any)
	if got["environmentState"] != "CREATED" || got["environmentStatus"] != "UNKNOWN" || got["stateDetails"] != evsSelfDeployedDetails || got["checks"] != nil {
		t.Fatalf("a read answers %v", got)
	}
	for state, want := range map[string]string{"CREATED": "self", "CREATING": "vcf"} {
		listed := e.call("ListEnvironments", map[string]any{"state": []any{state}}).body["environmentSummaries"].([]any)
		if len(listed) != 1 || listed[0].(map[string]any)["environmentName"] != want || listed[0].(map[string]any)["environmentState"] != state {
			t.Fatalf("the filter %s lists %v", state, listed)
		}
	}

	var functions []string
	for input := map[string]any{"environmentId": id, "maxResults": 4}; ; {
		page := e.call("ListEnvironmentVlans", input)
		expect(t, page, 200, "")
		for _, item := range page.body["environmentVlans"].([]any) {
			vlan := item.(map[string]any)
			if vlan["vlanState"] != "CREATED" || vlan["subnetId"] == nil || vlan["availabilityZone"] != "us-east-1b" {
				t.Fatalf("VLAN %v", vlan)
			}
			functions = append(functions, str(vlan["functionName"]))
		}
		if page.body["nextToken"] == nil {
			break
		}
		input["nextToken"] = page.body["nextToken"]
		expect(t, e.call("ListEnvironmentHosts", input), 400, "InvalidToken")
	}
	if fmt.Sprint(functions) != fmt.Sprint(evsVlanMembers) {
		t.Fatalf("VLANs %v", functions)
	}

	host := func(name string) map[string]any {
		return map[string]any{"environmentId": id, "esxVersion": "ESXi-8.0U3", "host": map[string]any{"hostName": name, "keyName": "ops-key", "instanceType": "r7i.metal-24xl"}}
	}
	made := e.call("CreateEnvironmentHost", host("Self-ESX1"))
	expect(t, made, 200, "")
	if h := made.body["host"].(map[string]any); h["hostState"] != "CREATE_FAILED" || h["stateDetails"] != evsHostDetails || h["ec2InstanceId"] != nil || h["ipAddress"] != nil {
		t.Fatalf("host %v", h)
	}
	for _, taken := range []string{"self-esx1", "vcf-esx1"} {
		expect(t, e.call("CreateEnvironmentHost", host(taken)), 400, "ValidationException")
	}
	for i := 2; i <= evsMaxHosts; i++ {
		expect(t, e.call("CreateEnvironmentHost", host(fmt.Sprintf("self-esx%d", i))), 200, "")
	}
	expect(t, e.call("CreateEnvironmentHost", host("self-esx0")), 400, "ValidationException")
	expect(t, e.call("DeleteEnvironment", named), 400, "ValidationException")
	expect(t, e.call("DeleteEnvironmentHost", map[string]any{"environmentId": id, "hostName": "Self-esx0"}), 400, "ResourceNotFoundException")
	// A host that is deleted between two pages moves no other.
	page := e.call("ListEnvironmentHosts", map[string]any{"environmentId": id, "maxResults": 2})
	expect(t, page, 200, "")
	expect(t, e.call("DeleteEnvironmentHost", map[string]any{"environmentId": id, "hostName": "self-esx1"}), 200, "")
	page = e.call("ListEnvironmentHosts", map[string]any{"environmentId": id, "maxResults": 1, "nextToken": page.body["nextToken"]})
	expect(t, page, 200, "")
	if next := page.body["environmentHosts"].([]any)[0].(map[string]any); next["hostName"] != "self-esx3" || next[evsHostNumber] != nil {
		t.Fatalf("the next page starts with %v", next)
	}
	for i := evsMaxHosts; i > 1; i-- {
		if hosts := e.call("ListEnvironmentHosts", named).body["environmentHosts"].([]any); len(hosts) != i-1 {
			t.Fatalf("%d hosts, want %d", len(hosts), i-1)
		}
		gone := e.call("DeleteEnvironmentHost", map[string]any{"environmentId": id, "hostName": fmt.Sprintf("SELF-esx%d", i)})
		expect(t, gone, 200, "")
		if gone.body["host"].(map[string]any)["hostState"] != "DELETED" || gone.body["environmentSummary"].(map[string]any)["environmentId"] != id {
			t.Fatal(gone.raw)
		}
	}
	expect(t, e.call("DeleteEnvironment", named), 200, "")
	expect(t, e.call("ListEnvironmentVlans", named), 400, "ResourceNotFoundException")
	if strings.Contains(e.dump(), id) {
		t.Fatalf("delete left rows: %s", e.dump())
	}
}

// A row as the version without SELF_DEPLOYED wrote it: hosts and vlans hold the
// request, and the environment must not become CREATED.
func TestEVSRowOfAnEarlierVersionStaysCreating(t *testing.T) {
	e := newEVSTest(t)
	input := evsInput("old", 1)
	document := map[string]any{}
	for name, value := range input {
		if name != "hosts" && name != "initialVlans" {
			document[name] = value
		}
	}
	text := func(value any) string { data, _ := json.Marshal(value); return string(data) }
	if _, err := e.db.Exec("INSERT INTO aws_evs_environments(id,region,name,document,hosts,vlans,tags,created_ms,modified_ms,seq) VALUES('env-abcdefghij','us-east-1','old',?,?,?,'{}',1,1,1)",
		text(document), text(input["hosts"]), text(input["initialVlans"])); err != nil {
		t.Fatal(err)
	}
	e.restart()
	id := map[string]any{"environmentId": "env-abcdefghij"}
	env := e.call("GetEnvironment", id).body["environment"].(map[string]any)
	if env["environmentState"] != "CREATING" || env["stateDetails"] != evsStateDetails || env["siteId"] != "site-1" {
		t.Fatalf("the old row answers %v", env)
	}
	expect(t, e.call("ListEnvironmentVlans", id), 400, "ValidationException")
	expect(t, e.call("DeleteEnvironment", id), 200, "")
}

func TestEVSCreateRefusesDocumentedViolationsWithoutSideEffects(t *testing.T) {
	e := newEVSTest(t)
	e.create(evsInput("taken", 9))
	before := e.dump()
	mutate := func(change func(map[string]any)) map[string]any {
		input := evsInput("lab", 1)
		change(input)
		return input
	}
	vlan := func(input map[string]any, member, cidr string) {
		input["initialVlans"].(map[string]any)[member] = map[string]any{"cidr": cidr}
	}
	cases := map[string]map[string]any{
		"cidr too large":   mutate(func(in map[string]any) { vlan(in, "vSan", "10.1.200.0/23") }),
		"cidr too small":   mutate(func(in map[string]any) { vlan(in, "vSan", "10.1.200.0/29") }),
		"overlap":          mutate(func(in map[string]any) { vlan(in, "vTep", "10.1.0.16/28") }),
		"overlap unmasked": mutate(func(in map[string]any) { vlan(in, "hcx", "10.1.1.77/24") }),
		"public hcx without acl": mutate(func(in map[string]any) {
			in["initialVlans"].(map[string]any)["isHcxPublic"] = true
			vlan(in, "hcx", "10.1.7.0/28")
		}),
		"public hcx not /28": mutate(func(in map[string]any) {
			v := in["initialVlans"].(map[string]any)
			v["isHcxPublic"] = true
			v["hcxNetworkAclId"] = "acl-1234"
		}),
		"dedicated and placement": mutate(func(in map[string]any) {
			h := in["hosts"].([]any)[0].(map[string]any)
			h["dedicatedHostId"] = "h-0123456789abcdef0"
			h["placementGroupId"] = "pg-0123456789abcdef0"
		}),
		"duplicate host":    mutate(func(in map[string]any) { in["hosts"].([]any)[1].(map[string]any)["hostName"] = "LAB-esx1" }),
		"host of other env": mutate(func(in map[string]any) { in["hosts"].([]any)[2].(map[string]any)["hostName"] = "Taken-ESX3" }),
		"name taken":        mutate(func(in map[string]any) { in["environmentName"] = "taken" }),
		"three hosts":       mutate(func(in map[string]any) { in["hosts"] = in["hosts"].([]any)[:3] }),
		"version":           mutate(func(in map[string]any) { in["vcfVersion"] = "VCF-9.0" }),
		"instance":          mutate(func(in map[string]any) { in["hosts"].([]any)[0].(map[string]any)["instanceType"] = "r7i.metal-24xl" }),
		"one peer": mutate(func(in map[string]any) {
			in["connectivityInfo"] = map[string]any{"privateRouteServerPeerings": []any{"rsp-1"}}
		}),
		"no site": mutate(func(in map[string]any) { delete(in, "siteId") }),
		"bad key": mutate(func(in map[string]any) {
			in["licenseInfo"] = []any{map[string]any{"solutionKey": "short", "vsanKey": evsKey()}}
		}),
		"bad name":    mutate(func(in map[string]any) { in["environmentName"] = "has space" }),
		"bad tag key": mutate(func(in map[string]any) { in["tags"] = map[string]any{"has space": "x"} }),
		"ipv6 cidr":   mutate(func(in map[string]any) { vlan(in, "vSan", "fd00::/120") }),
		"three security groups": mutate(func(in map[string]any) {
			in["serviceAccessSecurityGroups"] = map[string]any{"securityGroups": []any{"sg-1a", "sg-2a", "sg-3a"}}
		}),
		"not a number cidr prefix": mutate(func(in map[string]any) { vlan(in, "vSan", "10.1.3.0/2x") }),
	}
	for name, input := range cases {
		r := e.call("CreateEnvironment", input)
		if r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%s: want 400 ValidationException, got %d %s", name, r.status, r.raw)
		}
		if e.dump() != before {
			t.Fatalf("%s changed state", name)
		}
		if name == "name taken" && !strings.Contains(r.raw, "named taken already exists") {
			t.Fatalf("a taken name is refused by its own rule: %s", r.raw)
		}
		if name == "host of other env" && !strings.Contains(r.raw, "already used by environment") {
			t.Fatalf("a used host name is refused by its own rule: %s", r.raw)
		}
		if (name == "name taken" || name == "host of other env") && r.body["reason"] != "fieldValidationFailed" {
			t.Fatalf("%s: uniqueness is an input rule, reason fieldValidationFailed as documented: %s", name, r.raw)
		}
		if name == "duplicate host" && !strings.Contains(r.raw, "more than once") {
			t.Fatalf("a repeated host name is refused by its own rule: %s", r.raw)
		}
	}
	// The boundaries themselves are accepted: /24 and /28 blocks, an ACL on a
	// public /28 HCX block, and an ACL without isHcxPublic (only applicable).
	ok := evsInput("edge", 2)
	vlan(ok, "vSan", "10.2.3.0/28")
	v := ok["initialVlans"].(map[string]any)
	v["isHcxPublic"], v["hcxNetworkAclId"] = true, "acl-1234"
	vlan(ok, "hcx", "10.2.7.16/28")
	e.create(ok)
	private := evsInput("private", 3)
	private["initialVlans"].(map[string]any)["hcxNetworkAclId"] = "acl-1234"
	delete(private, "environmentName")
	private["termsAccepted"] = false
	if env := e.create(private); env["environmentName"] != nil || env["termsAccepted"] != false {
		t.Fatalf("an unnamed environment has no name and termsAccepted false is stored as sent: %v", env)
	}
}

func TestEVSEnvironmentQuotaPerRegion(t *testing.T) {
	e := newEVSTest(t)
	for i := 1; i <= 3; i++ {
		input := evsInput(fmt.Sprintf("env%d", i), i)
		delete(input, "environmentName")
		e.create(input)
	}
	before := e.dump()
	r := e.call("CreateEnvironment", evsInput("env4", 4))
	expect(t, r, 400, "ValidationException")
	if !strings.Contains(r.raw, "quota") || e.dump() != before {
		t.Fatalf("quota %s", r.raw)
	}
	// Another Region has its own quota, names and host names.
	other := e.send("ap-northeast-1", "CreateEnvironment", evsInput("env1", 1))
	expect(t, other, 200, "")
	if !strings.Contains(str(other.body["environment"].(map[string]any)["environmentArn"]), ":ap-northeast-1:") {
		t.Fatal(other.raw)
	}
}

func TestEVSRegionIsolation(t *testing.T) {
	e := newEVSTest(t)
	env := e.create(evsInput("lab", 1))
	id, arn := str(env["environmentId"]), env["environmentArn"]
	expect(t, e.send("ap-northeast-1", "GetEnvironment", map[string]any{"environmentId": id}), 400, "ResourceNotFoundException")
	expect(t, e.send("ap-northeast-1", "DeleteEnvironment", map[string]any{"environmentId": id}), 400, "ResourceNotFoundException")
	expect(t, e.send("ap-northeast-1", "ListEnvironmentHosts", map[string]any{"environmentId": id}), 400, "ResourceNotFoundException")
	expect(t, e.send("ap-northeast-1", "TagResource", map[string]any{"resourceArn": arn, "tags": map[string]any{"a": "b"}}), 400, "ResourceNotFoundException")
	if list := e.send("ap-northeast-1", "ListEnvironments", map[string]any{}).body["environmentSummaries"].([]any); len(list) != 0 {
		t.Fatalf("other Region lists %v", list)
	}
	// An ARN of another account never names a stored environment.
	foreign := strings.Replace(str(arn), "000000000000", "111111111111", 1)
	expect(t, e.call("ListTagsForResource", map[string]any{"resourceArn": foreign}), 400, "ResourceNotFoundException")
	expect(t, e.call("GetEnvironment", map[string]any{"environmentId": id}), 200, "")
}

func TestEVSAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	e := newEVSTest(t)
	env := e.create(evsInput("lab", 1))
	id, arn := str(env["environmentId"]), str(env["environmentArn"])
	missingARN := "arn:aws:evs:us-east-1:000000000000:environment/env-ZZZZZZZZZZ"
	before := e.dump()
	cases := []struct {
		op       string
		input    map[string]any
		resource string
	}{
		{"GetEnvironment", map[string]any{"environmentId": id}, arn},
		{"GetEnvironment", map[string]any{"environmentId": "env-ZZZZZZZZZZ"}, missingARN},
		{"DeleteEnvironment", map[string]any{"environmentId": id}, arn},
		{"ListEnvironments", map[string]any{}, "*"},
		{"ListEnvironmentHosts", map[string]any{"environmentId": id}, arn},
		{"ListEnvironmentVlans", map[string]any{"environmentId": "env-ZZZZZZZZZZ"}, missingARN},
		{"CreateEnvironmentHost", map[string]any{"environmentId": id, "host": map[string]any{"hostName": "h", "keyName": "k", "instanceType": "i4i.metal"}}, arn},
		{"TagResource", map[string]any{"resourceArn": arn, "tags": map[string]any{"a": "b"}}, arn},
		{"UntagResource", map[string]any{"resourceArn": arn, "tagKeys": []any{"a"}}, arn},
		{"ListTagsForResource", map[string]any{"resourceArn": missingARN}, missingARN},
		{"CreateEnvironment", evsInput("other", 2), "*"},
	}
	for _, c := range cases {
		action := "evs:" + c.op
		e.policy.deny[action+" "+c.resource] = true
		r := e.call(c.op, c.input)
		expect(t, r, 403, "AccessDeniedException")
		if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || strings.Contains(r.raw, "lab") || strings.Contains(r.raw, "not found") {
			t.Fatalf("%s disclosed or lacked the decision: %s", c.op, r.raw)
		}
		delete(e.policy.deny, action+" "+c.resource)
		if e.dump() != before {
			t.Fatalf("denied %s changed state", c.op)
		}
	}
	// Allowed calls are evaluated on exactly the documented action and resource.
	e.policy.calls = nil
	expect(t, e.call("GetEnvironment", map[string]any{"environmentId": id}), 200, "")
	expect(t, e.call("ListEnvironments", map[string]any{}), 200, "")
	if fmt.Sprint(e.policy.calls) != fmt.Sprint([]string{"simulator-admin evs:GetEnvironment " + arn, "simulator-admin evs:ListEnvironments *"}) {
		t.Fatalf("calls %v", e.policy.calls)
	}
}

func TestEVSCreateWithTagsNeedsTagResource(t *testing.T) {
	e := newEVSTest(t)
	e.policy.calls = nil
	untagged := e.create(evsInput("plain", 1))
	if fmt.Sprint(e.policy.calls) != "[simulator-admin evs:CreateEnvironment *]" {
		t.Fatalf("a create without tags checks only CreateEnvironment: %v", e.policy.calls)
	}
	_ = untagged
	tagged := evsInput("tagged", 2)
	tagged["tags"] = map[string]any{"team": "a"}
	e.policy.calls = nil
	env := e.create(tagged)
	want := []string{"simulator-admin evs:CreateEnvironment *", "simulator-admin evs:TagResource " + str(env["environmentArn"])}
	if fmt.Sprint(e.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("calls %v", e.policy.calls)
	}
	before := e.dump()
	e.policy.deny["evs:TagResource"] = true
	denied := evsInput("denied", 3)
	denied["tags"] = map[string]any{"team": "b"}
	r := e.call("CreateEnvironment", denied)
	expect(t, r, 403, "AccessDeniedException")
	if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || e.dump() != before {
		t.Fatalf("denied tag-on-create %s", r.raw)
	}
	// The deny of TagResource does not affect a create without tags.
	e.create(evsInput("still", 4))
}

// TestEVSImplicitDenyRefuses uses an authorizer that answers implicitDeny.
func TestEVSImplicitDenyRefuses(t *testing.T) {
	e := newEVSTest(t)
	id := str(e.create(evsInput("lab", 1))["environmentId"])
	e.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
	r := e.call("GetEnvironment", map[string]any{"environmentId": id})
	expect(t, r, 403, "AccessDeniedException")
	if r.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" {
		t.Fatal(r.raw)
	}
}

func TestEVSTagsLimitsAndRefusals(t *testing.T) {
	e := newEVSTest(t)
	arn := e.create(evsInput("lab", 1))["environmentArn"]
	tags := map[string]any{}
	for i := 0; i < 200; i++ {
		tags[fmt.Sprintf("k%03d", i)] = "v"
	}
	expect(t, e.call("TagResource", map[string]any{"resourceArn": arn, "tags": tags}), 200, "")
	before := e.dump()
	r := e.call("TagResource", map[string]any{"resourceArn": arn, "tags": map[string]any{"one-more": "v"}})
	expect(t, r, 400, "ServiceQuotaExceededException")
	if e.dump() != before {
		t.Fatal("a refused TagResource changed state")
	}
	// Replacing an existing key keeps 200 tags.
	expect(t, e.call("TagResource", map[string]any{"resourceArn": arn, "tags": map[string]any{"k000": "w"}}), 200, "")
	expect(t, e.call("UntagResource", map[string]any{"resourceArn": arn, "tagKeys": []any{"k000", "absent"}}), 200, "")
	listed := e.call("ListTagsForResource", map[string]any{"resourceArn": arn}).body["tags"].(map[string]any)
	if len(listed) != 199 || listed["k001"] != "v" {
		t.Fatalf("tags after untag %d", len(listed))
	}
	expect(t, e.call("TagResource", map[string]any{"resourceArn": arn, "tags": map[string]any{"bad key": "v"}}), 400, "ValidationException")
	expect(t, e.call("TagResource", map[string]any{"resourceArn": "arn:aws:s3:::bucket", "tags": map[string]any{"a": "b"}}), 400, "ValidationException")
	expect(t, e.call("UntagResource", map[string]any{"resourceArn": "arn:aws:evs:us-east-1:000000000000:environment/not-an-env", "tagKeys": []any{"a"}}), 400, "ResourceNotFoundException")
}

func TestEVSListPaginationFilterAndTokenExpiry(t *testing.T) {
	e := newEVSTest(t)
	var ids []string
	for i := 1; i <= 3; i++ {
		ids = append(ids, str(e.create(evsInput(fmt.Sprintf("env%d", i), i))["environmentId"]))
		e.now = e.now.Add(time.Second)
	}
	page := func(input map[string]any) reply {
		r := e.call("ListEnvironments", input)
		expect(t, r, 200, "")
		return r
	}
	first := page(map[string]any{"maxResults": 2})
	token := str(first.body["nextToken"])
	if len(first.body["environmentSummaries"].([]any)) != 2 || token == "" {
		t.Fatalf("first page %s", first.raw)
	}
	second := page(map[string]any{"maxResults": 2, "nextToken": token})
	list := second.body["environmentSummaries"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["environmentId"] != ids[2] || second.body["nextToken"] != nil {
		t.Fatalf("second page %s", second.raw)
	}
	// A token is bound to the other request members.
	expect(t, e.call("ListEnvironments", map[string]any{"nextToken": token, "state": []any{"CREATING"}}), 400, "InvalidToken")
	expect(t, e.send("ap-northeast-1", "ListEnvironments", map[string]any{"nextToken": token}), 400, "InvalidToken")
	altered := token[:len(token)-1] + "x"
	expect(t, e.call("ListEnvironments", map[string]any{"nextToken": altered}), 400, "InvalidToken")
	expect(t, e.call("ListEnvironments", map[string]any{"nextToken": "short"}), 400, "InvalidToken")
	// A token is bound to the caller.
	data, _ := json.Marshal(map[string]any{"maxResults": 2, "nextToken": token})
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", "AmazonElasticVMwareService.ListEnvironments")
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	req.Header.Set("X-Simulator-Principal", "participant-2")
	sign(req, "evs", "us-east-1")
	if r := e.do(req); r.status != 400 || r.code() != "InvalidToken" {
		t.Fatalf("another caller reused a token: %d %s", r.status, r.raw)
	}
	// Still valid just under 24 hours, expired at 24 hours.
	e.now = e.now.Add(24*time.Hour - time.Millisecond)
	page(map[string]any{"maxResults": 2, "nextToken": token})
	e.now = e.now.Add(time.Millisecond)
	expect(t, e.call("ListEnvironments", map[string]any{"maxResults": 2, "nextToken": token}), 400, "InvalidToken")
	// State filters.
	if got := page(map[string]any{"state": []any{"CREATING", "DELETED"}}).body["environmentSummaries"].([]any); len(got) != 3 {
		t.Fatalf("CREATING filter %v", got)
	}
	if got := page(map[string]any{"state": []any{"CREATED", "DELETED"}}).body["environmentSummaries"].([]any); len(got) != 0 {
		t.Fatalf("CREATED filter %v", got)
	}
	if got := page(map[string]any{"state": []any{}}).body["environmentSummaries"].([]any); len(got) != 3 {
		t.Fatalf("empty filter %v", got)
	}
	expect(t, e.call("ListEnvironments", map[string]any{"state": []any{"RUNNING"}}), 400, "ValidationException")
	expect(t, e.call("ListEnvironments", map[string]any{"maxResults": 101}), 400, "ValidationException")
	// A token issued before the clock moved backwards is refused.
	fresh := str(page(map[string]any{"maxResults": 1}).body["nextToken"])
	e.now = e.now.Add(-time.Hour)
	expect(t, e.call("ListEnvironments", map[string]any{"maxResults": 1, "nextToken": fresh}), 400, "InvalidToken")
}

func TestEVSConcurrentCreatesRespectQuotaAndNames(t *testing.T) {
	e := newEVSTest(t)
	var wg sync.WaitGroup
	results := make([]reply, 8)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			input := evsInput(fmt.Sprintf("c%d", i), i+1)
			if i%2 == 0 {
				input["environmentName"] = "same"
			}
			results[i] = e.send("us-east-1", "CreateEnvironment", input)
		}(i)
	}
	wg.Wait()
	created := 0
	for _, r := range results {
		switch {
		case r.status == 200:
			created++
		case r.status != 400 || r.code() != "ValidationException":
			t.Fatalf("unexpected %d %s", r.status, r.raw)
		}
	}
	var stored, same int
	if err := e.db.QueryRow("SELECT count(*), count(CASE WHEN name='same' THEN 1 END) FROM aws_evs_environments").Scan(&stored, &same); err != nil {
		t.Fatal(err)
	}
	if created != stored || stored > 3 || same > 1 || created == 0 {
		t.Fatalf("created %d stored %d same %d", created, stored, same)
	}
}

func TestEVSDamagedRowIsReportedNotHidden(t *testing.T) {
	e := newEVSTest(t)
	env := e.create(evsInput("lab", 1))
	id := str(env["environmentId"])
	inject(t, e.db, "UPDATE aws_evs_environments SET tags='[' WHERE id='"+id+"'")
	before := e.dump()
	expect(t, e.call("GetEnvironment", map[string]any{"environmentId": id}), 500, "")
	expect(t, e.call("DeleteEnvironment", map[string]any{"environmentId": id}), 500, "")
	if e.dump() != before {
		t.Fatal("a damaged row was changed")
	}
	inject(t, e.db, "UPDATE aws_evs_environments SET tags='{}', document='x' WHERE id='"+id+"'")
	expect(t, e.call("ListEnvironments", map[string]any{}), 500, "")
}

func TestEVSStorageFaultsLeaveStateUnchanged(t *testing.T) {
	steps := []struct {
		name  string
		input func(id, arn, self string) map[string]any
		write bool
	}{
		{"CreateEnvironment", func(_, _, _ string) map[string]any { return evsInput("next", 2) }, true},
		{"CreateEnvironment", func(_, _, _ string) map[string]any { return evsSelfInput("next", 2) }, true},
		{"DeleteEnvironment", func(id, _, _ string) map[string]any { return map[string]any{"environmentId": id} }, true},
		{"DeleteEnvironment", func(_, _, self string) map[string]any { return map[string]any{"environmentId": self} }, true},
		{"CreateEnvironmentHost", func(_, _, self string) map[string]any {
			return map[string]any{"environmentId": self, "host": map[string]any{"hostName": "h1", "keyName": "k", "instanceType": "i4i.metal"}}
		}, true},
		{"TagResource", func(_, arn, _ string) map[string]any {
			return map[string]any{"resourceArn": arn, "tags": map[string]any{"a": "b"}}
		}, true},
		{"UntagResource", func(_, arn, _ string) map[string]any {
			return map[string]any{"resourceArn": arn, "tagKeys": []any{"team"}}
		}, true},
		{"GetEnvironment", func(id, _, _ string) map[string]any { return map[string]any{"environmentId": id} }, false},
		{"ListEnvironments", func(_, _, _ string) map[string]any { return map[string]any{} }, false},
		{"ListTagsForResource", func(_, arn, _ string) map[string]any { return map[string]any{"resourceArn": arn} }, false},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) },
					Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
				cfg.EVSNetwork = evsSubnets{}
				if _, err := db.Exec(evsSubnetsSchema); err != nil {
					t.Fatal(err)
				}
				engine, err := New(db, cfg, []*Service{elasticVMware})
				if err != nil {
					t.Fatal(err)
				}
				send := func(ctx context.Context, op string, input any) (map[string]any, error) {
					data, _ := json.Marshal(input)
					req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
					req.Header.Set("X-Amz-Target", "AmazonElasticVMwareService."+op)
					req.Header.Set("Content-Type", "application/x-amz-json-1.0")
					sign(req, "evs", "us-east-1")
					w := httptest.NewRecorder()
					engine.ServeHTTP(w, req)
					var out map[string]any
					_ = json.Unmarshal(w.Body.Bytes(), &out)
					if w.Code >= 400 {
						return nil, errors.New(w.Body.String())
					}
					return out, nil
				}
				input := evsInput("lab", 1)
				input["tags"] = map[string]any{"team": "x"}
				created, err := send(context.Background(), "CreateEnvironment", input)
				if err != nil {
					t.Fatal(err)
				}
				env := created["environment"].(map[string]any)
				if created, err = send(context.Background(), "CreateEnvironment", evsSelfInput("self", 3)); err != nil {
					t.Fatal(err)
				}
				self := created["environment"].(map[string]any)["environmentId"].(string)
				return func(ctx context.Context) error {
					_, err := send(ctx, s.name, s.input(env["environmentId"].(string), env["environmentArn"].(string), self))
					return err
				}
			}
			mode := faultReported
			if s.write {
				mode = faultAtomic
			}
			sweepFaultsMode(t, mode, setup)
			if s.write {
				sweepFaultsMode(t, faultRecover, setup)
			}
		})
	}
}

func TestEVSACanceledRequestChangesNothing(t *testing.T) {
	e := newEVSTest(t)
	env := e.create(evsInput("lab", 1))
	before := e.dump()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	data, _ := json.Marshal(map[string]any{"environmentId": env["environmentId"]})
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
	req.Header.Set("X-Amz-Target", "AmazonElasticVMwareService.DeleteEnvironment")
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	sign(req, "evs", "us-east-1")
	w := httptest.NewRecorder()
	e.engine.ServeHTTP(w, req)
	if w.Code == 200 || e.dump() != before {
		t.Fatalf("a canceled delete answered %d or changed state", w.Code)
	}
}

// An ARN naming another Region is not this Region's environment, even with
// the same environment ID, and IAM is evaluated on the ARN as given.
func TestEVSTagOperationsRefuseAnARNOfAnotherRegion(t *testing.T) {
	e := newEVSTest(t)
	env := e.create(evsInput("lab", 1))
	own := str(env["environmentArn"])
	foreign := strings.Replace(own, ":us-east-1:", ":ap-northeast-1:", 1)
	if foreign == own {
		t.Fatal("test ARN did not change Region")
	}
	// The caller is denied on this Region's ARN and allowed on the other one.
	for _, op := range []string{"TagResource", "UntagResource", "ListTagsForResource"} {
		e.policy.deny["evs:"+op+" "+own] = true
	}
	before := e.dump()
	cases := []struct {
		op    string
		input map[string]any
	}{
		{"TagResource", map[string]any{"resourceArn": foreign, "tags": map[string]any{"stolen": "yes"}}},
		{"UntagResource", map[string]any{"resourceArn": foreign, "tagKeys": []any{"team"}}},
		{"ListTagsForResource", map[string]any{"resourceArn": foreign}},
	}
	for _, c := range cases {
		e.policy.calls = nil
		r := e.call(c.op, c.input)
		expect(t, r, 400, "ResourceNotFoundException")
		if r.body["resourceId"] != foreign || r.body["resourceType"] != "environment" {
			t.Fatalf("%s error members %s", c.op, r.raw)
		}
		if fmt.Sprint(e.policy.calls) != fmt.Sprint([]string{"simulator-admin evs:" + c.op + " " + foreign}) {
			t.Fatalf("%s authorized %v", c.op, e.policy.calls)
		}
	}
	if e.dump() != before {
		t.Fatal("an ARN of another Region changed this Region's environment")
	}
	// The same ARN reaches the environment from its own Region's request only.
	for _, op := range []string{"TagResource", "UntagResource", "ListTagsForResource"} {
		delete(e.policy.deny, "evs:"+op+" "+own)
	}
	expect(t, e.call("TagResource", map[string]any{"resourceArn": own, "tags": map[string]any{"a": "b"}}), 200, "")
}

func TestEVSErrorsCarryTheMembersTheModelRequires(t *testing.T) {
	e := newEVSTest(t)
	id := str(e.create(evsInput("lab", 1))["environmentId"])
	missing := "env-ZZZZZZZZZZ"
	cases := []struct {
		name, op string
		input    map[string]any
		code     string
		members  map[string]any
	}{
		{"decoder refusal", "ListEnvironments", map[string]any{"maxResults": 0}, "ValidationException", map[string]any{"reason": "fieldValidationFailed"}},
		{"documented rule", "CreateEnvironment", func() map[string]any {
			in := evsInput("dup", 2)
			in["vcfHostnames"].(map[string]any)["nsx"] = "DUP-vcenter"
			return in
		}(), "ValidationException", map[string]any{"reason": "fieldValidationFailed"}},
		{"initializing", "ListEnvironmentHosts", map[string]any{"environmentId": id}, "ValidationException", map[string]any{"reason": "other"}},
		{"not deployed", "CreateEnvironmentHost", map[string]any{"environmentId": id, "host": map[string]any{"hostName": "h", "keyName": "k", "instanceType": "i4i.metal"}}, "ValidationException", map[string]any{"reason": "other"}},
		{"missing without ResourceNotFoundException", "CreateEnvironmentHost", map[string]any{"environmentId": missing, "host": map[string]any{"hostName": "h", "keyName": "k", "instanceType": "i4i.metal"}}, "ValidationException", map[string]any{"reason": "other"}},
		{"missing", "GetEnvironment", map[string]any{"environmentId": missing}, "ResourceNotFoundException", map[string]any{"resourceId": missing, "resourceType": "environment"}},
		{"missing on delete", "DeleteEnvironment", map[string]any{"environmentId": missing}, "ResourceNotFoundException", map[string]any{"resourceId": missing, "resourceType": "environment"}},
	}
	for _, c := range cases {
		r := e.call(c.op, c.input)
		expect(t, r, 400, c.code)
		if _, ok := r.body["message"].(string); !ok {
			t.Fatalf("%s: no message in %s", c.name, r.raw)
		}
		for member, want := range c.members {
			if r.body[member] != want {
				t.Fatalf("%s: %s = %v, want %v in %s", c.name, member, r.body[member], want, r.raw)
			}
		}
		if c.code == "ValidationException" {
			if _, leaked := r.body["resourceId"]; leaked {
				t.Fatalf("%s: ValidationException carries no resourceId: %s", c.name, r.raw)
			}
		}
	}
	// The quota refusal is a state refusal.
	for i := 2; i <= 3; i++ {
		e.create(evsInput(fmt.Sprintf("env%d", i), i))
	}
	r := e.call("CreateEnvironment", evsInput("env4", 4))
	expect(t, r, 400, "ValidationException")
	if r.body["reason"] != "other" {
		t.Fatalf("quota reason %s", r.raw)
	}
}

func TestEVSCreateRefusesRepeatedApplianceHostnamesBadNamesAndReservedTags(t *testing.T) {
	e := newEVSTest(t)
	before := e.dump()
	mutate := func(change func(map[string]any)) map[string]any {
		input := evsInput("lab", 1)
		change(input)
		return input
	}
	cases := map[string]map[string]any{
		"all appliance hostnames equal": mutate(func(in map[string]any) {
			for _, member := range evsAppliances {
				in["vcfHostnames"].(map[string]any)[member] = "same"
			}
		}),
		"two appliance hostnames equal without case": mutate(func(in map[string]any) {
			names := in["vcfHostnames"].(map[string]any)
			names["vCenter"], names["cloudBuilder"] = "Lab-VCenter", "LAB-VCENTER"
		}),
		"leading hyphen":     mutate(func(in map[string]any) { in["environmentName"] = "-bad" }),
		"leading underscore": mutate(func(in map[string]any) { in["environmentName"] = "_bad" }),
		"reserved tag":       mutate(func(in map[string]any) { in["tags"] = map[string]any{"aws:team": "x"} }),
		"reserved tag upper": mutate(func(in map[string]any) { in["tags"] = map[string]any{"AWS:team": "x"} }),
	}
	for name, input := range cases {
		e.policy.calls = nil
		r := e.call("CreateEnvironment", input)
		if r.status != 400 || r.code() != "ValidationException" || r.body["reason"] != "fieldValidationFailed" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
		if len(e.policy.calls) != 0 || e.dump() != before {
			t.Fatalf("%s: refused input was authorized or stored", name)
		}
	}
	// A key that only contains aws: later, and a name starting with a digit, are accepted.
	ok := evsInput("9lab", 2)
	ok["tags"] = map[string]any{"team-aws:x": "v"}
	arn := e.create(ok)["environmentArn"]
	expect(t, e.call("TagResource", map[string]any{"resourceArn": arn, "tags": map[string]any{"aws:cloudformation:stack": "x"}}), 400, "ValidationException")
	expect(t, e.call("TagResource", map[string]any{"resourceArn": arn, "tags": map[string]any{"Aws:x": "x"}}), 400, "ValidationException")
	if tags := e.call("ListTagsForResource", map[string]any{"resourceArn": arn}).body["tags"].(map[string]any); len(tags) != 1 {
		t.Fatalf("tags %v", tags)
	}
}
