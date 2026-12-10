package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// mbHarness drives the Managed Blockchain wire protocol in a chosen Region.
type mbHarness struct{ *harness }

func newMB(t *testing.T) mbHarness { return mbHarness{newHarness(t, managedBlockchain)} }

func (h mbHarness) in(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "managedblockchain", region)
	return h.do(req)
}

func (h mbHarness) call(method, path string, input any) reply {
	return h.in("us-east-1", method, path, input)
}

var mbSecret = "Aa1" + strings.Repeat("x", 6) // generated shape, not a credential

// mbPassword builds a rule-breaking password at run time from a repeated
// letter, a prefix and an optional inserted character, so no literal looks
// like a credential.
func mbPassword(letter string, count int, prefix string, insert ...string) string {
	return prefix + strings.Join(insert, "") + strings.Repeat(letter, count)
}

func mbTagPath(arn string) string { return "/tags/" + url.PathEscape(arn) }

func mbNetworkInput(name, edition string) map[string]any {
	return map[string]any{
		"ClientRequestToken": "t-" + name, "Name": name, "Framework": "HYPERLEDGER_FABRIC", "FrameworkVersion": "2.2",
		"FrameworkConfiguration": map[string]any{"Fabric": map[string]any{"Edition": edition}},
		"VotingPolicy":           map[string]any{"ApprovalThresholdPolicy": map[string]any{"ThresholdPercentage": 50, "ProposalDurationInHours": 24, "ThresholdComparator": "GREATER_THAN"}},
		"MemberConfiguration": map[string]any{"Name": "org1", "Description": "first",
			"FrameworkConfiguration": map[string]any{"Fabric": map[string]any{"AdminUsername": "admin", "AdminPassword": mbSecret}}},
	}
}

func (h mbHarness) network(name, edition string) (network, member string) {
	h.t.Helper()
	r := h.call("POST", "/networks", mbNetworkInput(name, edition))
	expect(h.t, r, 200, "")
	return str(r.body["NetworkId"]), str(r.body["MemberId"])
}

func (h mbHarness) node(network, member, instance string) reply {
	return h.call("POST", "/networks/"+network+"/nodes", map[string]any{"ClientRequestToken": fmt.Sprint(time.Now().UnixNano()), "MemberId": member,
		"NodeConfiguration": map[string]any{"InstanceType": instance}})
}

func (h mbHarness) count(table string) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestManagedBlockchainFabricLifecycleOverTheWire(t *testing.T) {
	h := newMB(t)
	n, m := h.network("net", "STARTER")
	if !strings.HasPrefix(n, "n-") || !strings.HasPrefix(m, "m-") || len(n) != 28 {
		t.Fatalf("ids %s %s", n, m)
	}
	net := h.call("GET", "/networks/"+n, nil)
	expect(t, net, 200, "")
	doc := net.body["Network"].(map[string]any)
	if doc["Status"] != "AVAILABLE" || doc["Framework"] != "HYPERLEDGER_FABRIC" || doc["Arn"] != "arn:aws:managedblockchain:us-east-1::networks/"+n ||
		doc["FrameworkAttributes"].(map[string]any)["Fabric"].(map[string]any)["Edition"] != "STARTER" {
		t.Fatalf("network %v", doc)
	}
	for _, absent := range []string{"VpcEndpointServiceName"} {
		if _, ok := doc[absent]; ok {
			t.Fatalf("invented %s", absent)
		}
	}
	if doc["VotingPolicy"].(map[string]any)["ApprovalThresholdPolicy"].(map[string]any)["ThresholdComparator"] != "GREATER_THAN" {
		t.Fatalf("voting policy not echoed: %v", doc)
	}
	member := h.call("GET", "/networks/"+n+"/members/"+m, nil).body["Member"].(map[string]any)
	if member["Name"] != "org1" || member["Arn"] != "arn:aws:managedblockchain:us-east-1:000000000000:members/"+m || member["KmsKeyArn"] != "AWS Owned KMS Key" ||
		member["FrameworkAttributes"].(map[string]any)["Fabric"].(map[string]any)["AdminUsername"] != "admin" {
		t.Fatalf("member %v", member)
	}
	if _, ok := member["FrameworkAttributes"].(map[string]any)["Fabric"].(map[string]any)["CaEndpoint"]; ok {
		t.Fatal("a certificate authority endpoint was invented")
	}
	// The administrator password is validated and never stored.
	var stored int
	for _, table := range []string{"aws_mb_networks", "aws_mb_members"} {
		if err := h.db.QueryRow("SELECT count(*) FROM " + table + " WHERE name LIKE '%" + mbSecret + "%' OR tags LIKE '%" + mbSecret + "%'").Scan(&stored); err != nil || stored != 0 {
			t.Fatalf("password stored in %s", table)
		}
	}
	var dump string
	if err := h.db.QueryRow("SELECT group_concat(voting||tags||name||ifnull(description,''),'|') FROM aws_mb_networks").Scan(&dump); err != nil || strings.Contains(dump, mbSecret) {
		t.Fatal("password stored")
	}
	nd := h.node(n, m, "bc.t3.small")
	expect(t, nd, 200, "")
	id := str(nd.body["NodeId"])
	got := h.call("GET", "/networks/"+n+"/nodes/"+id+"?memberId="+m, nil)
	expect(t, got, 200, "")
	node := got.body["Node"].(map[string]any)
	if node["StateDB"] != "CouchDB" || node["Status"] != "AVAILABLE" || node["InstanceType"] != "bc.t3.small" || node["MemberId"] != m {
		t.Fatalf("node %v", node)
	}
	if _, ok := node["FrameworkAttributes"]; ok {
		t.Fatal("a peer endpoint was invented")
	}
	// Log settings round-trip through Update.
	logs := map[string]any{"Fabric": map[string]any{"PeerLogs": map[string]any{"Cloudwatch": map[string]any{"Enabled": true}}}}
	expect(t, h.call("PATCH", "/networks/"+n+"/nodes/"+id, map[string]any{"MemberId": m, "LogPublishingConfiguration": logs}), 200, "")
	back := h.call("GET", "/networks/"+n+"/nodes/"+id+"?memberId="+m, nil).body["Node"].(map[string]any)["LogPublishingConfiguration"]
	if mbEncode(back) != mbEncode(logs) {
		t.Fatalf("log configuration %v", back)
	}
	memberLogs := map[string]any{"Fabric": map[string]any{"CaLogs": map[string]any{"Cloudwatch": map[string]any{"Enabled": true}}}}
	expect(t, h.call("PATCH", "/networks/"+n+"/members/"+m, map[string]any{"LogPublishingConfiguration": memberLogs}), 200, "")
	if mbEncode(h.call("GET", "/networks/"+n+"/members/"+m, nil).body["Member"].(map[string]any)["LogPublishingConfiguration"]) != mbEncode(memberLogs) {
		t.Fatal("member log configuration lost")
	}
	// Lists.
	expect(t, h.call("GET", "/networks?name=net", nil), 200, "")
	if l := h.call("GET", "/networks?name=other", nil).body["Networks"].([]any); len(l) != 0 {
		t.Fatalf("name filter %v", l)
	}
	if l := h.call("GET", "/networks?framework=ETHEREUM", nil).body["Networks"].([]any); len(l) != 0 {
		t.Fatalf("framework filter %v", l)
	}
	if l := h.call("GET", "/networks?status=DELETED", nil).body["Networks"].([]any); len(l) != 0 {
		t.Fatalf("status filter %v", l)
	}
	if l := h.call("GET", "/networks/"+n+"/members?isOwned=false", nil).body["Members"].([]any); len(l) != 0 {
		t.Fatalf("isOwned filter %v", l)
	}
	if l := h.call("GET", "/networks/"+n+"/members?isOwned=true", nil).body["Members"].([]any); len(l) != 1 || l[0].(map[string]any)["IsOwned"] != true {
		t.Fatalf("members %v", l)
	}
	if l := h.call("GET", "/networks/"+n+"/nodes?memberId="+m, nil).body["Nodes"].([]any); len(l) != 1 {
		t.Fatalf("nodes %v", l)
	}
	// Deleting a node, then the only member, removes the network.
	expect(t, h.call("DELETE", "/networks/"+n+"/nodes/"+id+"?memberId="+m, nil), 200, "")
	expect(t, h.call("GET", "/networks/"+n+"/nodes/"+id+"?memberId="+m, nil), 404, "ResourceNotFoundException")
	h.node(n, m, "bc.t3.medium")
	expect(t, h.call("DELETE", "/networks/"+n+"/members/"+m, nil), 200, "")
	expect(t, h.call("GET", "/networks/"+n, nil), 404, "ResourceNotFoundException")
	for _, table := range []string{"aws_mb_networks", "aws_mb_members", "aws_mb_nodes"} {
		if h.count(table) != 0 {
			t.Fatalf("%s kept rows after the last member was deleted", table)
		}
	}
}

func TestManagedBlockchainRefusalsChangeNothing(t *testing.T) {
	h := newMB(t)
	bad := map[string]func(map[string]any){
		"ethereum":  func(i map[string]any) { i["Framework"] = "ETHEREUM" },
		"version":   func(i map[string]any) { i["FrameworkVersion"] = "9.9" },
		"oldfabric": func(i map[string]any) { i["FrameworkVersion"] = "1.4" },
		"lowercase": func(i map[string]any) {
			i["MemberConfiguration"].(map[string]any)["FrameworkConfiguration"].(map[string]any)["Fabric"].(map[string]any)["AdminPassword"] = mbPassword("a", 7, "1")
		},
		"uppercase": func(i map[string]any) {
			i["MemberConfiguration"].(map[string]any)["FrameworkConfiguration"].(map[string]any)["Fabric"].(map[string]any)["AdminPassword"] = mbPassword("A", 7, "1")
		},
		"nodigit": func(i map[string]any) {
			i["MemberConfiguration"].(map[string]any)["FrameworkConfiguration"].(map[string]any)["Fabric"].(map[string]any)["AdminPassword"] = mbPassword("a", 8, "A")
		},
		"quote": func(i map[string]any) {
			i["MemberConfiguration"].(map[string]any)["FrameworkConfiguration"].(map[string]any)["Fabric"].(map[string]any)["AdminPassword"] = mbPassword("a", 5, "Aa1", `"`)
		},
		"at": func(i map[string]any) {
			i["MemberConfiguration"].(map[string]any)["FrameworkConfiguration"].(map[string]any)["Fabric"].(map[string]any)["AdminPassword"] = mbPassword("a", 5, "Aa1", "@")
		},
		"slash": func(i map[string]any) {
			i["MemberConfiguration"].(map[string]any)["FrameworkConfiguration"].(map[string]any)["Fabric"].(map[string]any)["AdminPassword"] = mbPassword("a", 5, "Aa1", "/")
		},
		"backslash": func(i map[string]any) {
			i["MemberConfiguration"].(map[string]any)["FrameworkConfiguration"].(map[string]any)["Fabric"].(map[string]any)["AdminPassword"] = mbPassword("a", 4, "Aa1", `\`)
		},
		"apostrophe": func(i map[string]any) {
			i["MemberConfiguration"].(map[string]any)["FrameworkConfiguration"].(map[string]any)["Fabric"].(map[string]any)["AdminPassword"] = mbPassword("a", 5, "Aa1", "'")
		},
		"space": func(i map[string]any) {
			i["MemberConfiguration"].(map[string]any)["FrameworkConfiguration"].(map[string]any)["Fabric"].(map[string]any)["AdminPassword"] = mbPassword("a", 5, "Aa1", " ")
		},
		"trailinghyphen": func(i map[string]any) { i["MemberConfiguration"].(map[string]any)["Name"] = "org-" },
		"doublehyphen":   func(i map[string]any) { i["MemberConfiguration"].(map[string]any)["Name"] = "or--g" },
		"digitfirst":     func(i map[string]any) { i["MemberConfiguration"].(map[string]any)["Name"] = "1org" },
		"edition":        func(i map[string]any) { delete(i, "FrameworkConfiguration") },
		"fabric": func(i map[string]any) {
			i["MemberConfiguration"].(map[string]any)["FrameworkConfiguration"] = map[string]any{}
		},
		"kms": func(i map[string]any) {
			i["MemberConfiguration"].(map[string]any)["KmsKeyArn"] = "arn:aws:kms:us-east-1:000000000000:key/k"
		},
		"password": func(i map[string]any) {
			i["MemberConfiguration"].(map[string]any)["FrameworkConfiguration"].(map[string]any)["Fabric"].(map[string]any)["AdminPassword"] = "short"
		},
		"username": func(i map[string]any) {
			i["MemberConfiguration"].(map[string]any)["FrameworkConfiguration"].(map[string]any)["Fabric"].(map[string]any)["AdminUsername"] = "1bad"
		},
		"blankname": func(i map[string]any) { i["Name"] = "   " },
		"member":    func(i map[string]any) { i["MemberConfiguration"].(map[string]any)["Name"] = "-bad" },
	}
	for name, mutate := range bad {
		in := mbNetworkInput("n"+name, "STARTER")
		mutate(in)
		if r := h.call("POST", "/networks", in); r.status != 400 || r.code() != "InvalidRequestException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if h.count("aws_mb_networks")+h.count("aws_mb_members")+h.count("aws_catalog_idempotency") != 0 {
		t.Fatal("a refused create stored state")
	}
	n, m := h.network("net", "STARTER")
	before := h.count("aws_mb_nodes")
	for name, in := range map[string]map[string]any{
		"type":     {"MemberId": m, "NodeConfiguration": map[string]any{"InstanceType": "bc.m5.large"}, "ClientRequestToken": "a"},
		"zone":     {"MemberId": m, "NodeConfiguration": map[string]any{"InstanceType": "bc.t3.small", "AvailabilityZone": "eu-west-1a"}, "ClientRequestToken": "b"},
		"statedb":  {"MemberId": m, "NodeConfiguration": map[string]any{"InstanceType": "bc.t3.small", "StateDB": "Other"}, "ClientRequestToken": "c"},
		"nomember": {"NodeConfiguration": map[string]any{"InstanceType": "bc.t3.small"}, "ClientRequestToken": "d"},
	} {
		if r := h.call("POST", "/networks/"+n+"/nodes", in); r.status != 400 || r.code() != "InvalidRequestException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	expect(t, h.call("POST", "/networks/n-MISSING/nodes", map[string]any{"ClientRequestToken": "e", "MemberId": m, "NodeConfiguration": map[string]any{"InstanceType": "bc.t3.small"}}), 404, "ResourceNotFoundException")
	expect(t, h.call("POST", "/networks/"+n+"/nodes", map[string]any{"ClientRequestToken": "f", "MemberId": "m-OTHER", "NodeConfiguration": map[string]any{"InstanceType": "bc.t3.small"}}), 404, "ResourceNotFoundException")
	if h.count("aws_mb_nodes") != before {
		t.Fatal("a refused node was stored")
	}
	// A member id from another network is not found under this one.
	_, m2 := h.network("second", "STARTER")
	expect(t, h.call("GET", "/networks/"+n+"/members/"+m2, nil), 404, "ResourceNotFoundException")
	expect(t, h.call("DELETE", "/networks/"+n+"/members/"+m2, nil), 404, "ResourceNotFoundException")
	if h.count("aws_mb_members") != 2 {
		t.Fatal("deleting through the wrong network removed a member")
	}
	// Ethereum public networks are not simulated.
	expect(t, h.call("GET", "/networks/n-ethereum-mainnet", nil), 404, "ResourceNotFoundException")
	// Operations with no local meaning stay unimplemented.
	expect(t, h.call("POST", "/networks/"+n+"/members", map[string]any{"ClientRequestToken": "x", "InvitationId": "i", "MemberConfiguration": map[string]any{}}), 501, "UnknownOperationException")
	expect(t, h.call("GET", "/networks/"+n+"/proposals", nil), 501, "UnknownOperationException")
	expect(t, h.call("GET", "/invitations", nil), 501, "UnknownOperationException")
	expect(t, h.call("POST", "/networks/"+n+"/proposals/p-1/votes", map[string]any{"VoterMemberId": m, "Vote": "YES"}), 501, "UnknownOperationException")
}

func TestManagedBlockchainDocumentedLimits(t *testing.T) {
	h := newMB(t)
	for i := range mbNetworksPerEdition {
		h.network(fmt.Sprintf("s%d", i), "STARTER")
	}
	expect(t, h.call("POST", "/networks", mbNetworkInput("overflow", "STARTER")), 429, "ResourceLimitExceededException")
	if h.count("aws_mb_networks") != mbNetworksPerEdition {
		t.Fatal("the refused sixth Starter network was stored")
	}
	// The quota is per edition and per Region.
	n, m := h.network("standard", "STANDARD")
	expect(t, h.in("ap-northeast-1", "POST", "/networks", mbNetworkInput("tokyo", "STARTER")), 200, "")
	for range mbStandardNodes {
		expect(t, h.node(n, m, "bc.c5.xlarge"), 200, "")
	}
	expect(t, h.node(n, m, "bc.t3.small"), 429, "ResourceLimitExceededException")
	for _, bad := range []string{"bc.r5.large", "bc.t3.nano", "bc.m5.24xlarge", "bc.c5.small", "bc.t3", "BC.T3.SMALL"} {
		expect(t, h.node(n, m, bad), 400, "InvalidRequestException")
	}
	if h.count("aws_mb_nodes") != mbStandardNodes {
		t.Fatal("a refused instance type stored a node")
	}
	// Deleting a network frees its quota.
	first := h.call("GET", "/networks?status=AVAILABLE&maxResults=10", nil).body["Networks"].([]any)[0].(map[string]any)["Id"].(string)
	members := h.call("GET", "/networks/"+first+"/members", nil).body["Members"].([]any)
	expect(t, h.call("DELETE", "/networks/"+first+"/members/"+members[0].(map[string]any)["Id"].(string), nil), 200, "")
	expect(t, h.call("POST", "/networks", mbNetworkInput("again", "STARTER")), 200, "")
}

func TestManagedBlockchainStarterNodeLimit(t *testing.T) {
	h := newMB(t)
	n, m := h.network("net", "STARTER")
	expect(t, h.node(n, m, "bc.t3.small"), 200, "")
	expect(t, h.node(n, m, "bc.t3.medium"), 200, "")
	expect(t, h.node(n, m, "bc.t3.small"), 429, "ResourceLimitExceededException")
	if h.count("aws_mb_nodes") != 2 {
		t.Fatal("limit overshoot")
	}
}

func TestManagedBlockchainPersistsAcrossRestartAndIsolatesRegions(t *testing.T) {
	h := newMB(t)
	n, m := h.network("net", "STANDARD")
	id := str(h.node(n, m, "bc.m5.large").body["NodeId"])
	memberARN := "arn:aws:managedblockchain:us-east-1:000000000000:members/" + m
	expect(t, h.call("POST", mbTagPath(memberARN), map[string]any{"Tags": map[string]any{"team": "a"}}), 200, "")
	reopened, err := New(h.db, h.engine.cfg, []*Service{managedBlockchain})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	expect(t, h.call("GET", "/networks/"+n+"/nodes/"+id+"?memberId="+m, nil), 200, "")
	tags := h.call("GET", mbTagPath(memberARN), nil)
	if tags.body["Tags"].(map[string]any)["team"] != "a" {
		t.Fatalf("tags lost %v", tags.body)
	}
	// Another Region sees nothing and cannot touch it.
	for _, path := range []string{"/networks/" + n, "/networks/" + n + "/members/" + m, "/networks/" + n + "/nodes/" + id + "?memberId=" + m} {
		expect(t, h.in("ap-northeast-1", "GET", path, nil), 404, "ResourceNotFoundException")
	}
	if l := h.in("ap-northeast-1", "GET", "/networks", nil).body["Networks"].([]any); len(l) != 0 {
		t.Fatalf("peer Region lists %v", l)
	}
	expect(t, h.in("ap-northeast-1", "DELETE", "/networks/"+n+"/members/"+m, nil), 404, "ResourceNotFoundException")
	expect(t, h.in("ap-northeast-1", "POST", mbTagPath(memberARN), map[string]any{"Tags": map[string]any{"x": "y"}}), 404, "ResourceNotFoundException")
	if h.count("aws_mb_members") != 1 {
		t.Fatal("a peer Region changed state")
	}
	// Opening the database again stores nothing.
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("catalog rows %d", rows)
	}
}

func TestManagedBlockchainAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	h := newMB(t)
	n, m := h.network("net", "STARTER")
	netARN := "arn:aws:managedblockchain:us-east-1::networks/" + n
	memberARN := "arn:aws:managedblockchain:us-east-1:000000000000:members/" + m
	// Denied calls on resources that do not exist answer 403, not 404.
	h.policy.deny["managedblockchain:GetNetwork"] = true
	expect(t, h.call("GET", "/networks/n-MISSING", nil), 403, "AccessDeniedException")
	delete(h.policy.deny, "managedblockchain:GetNetwork")
	h.policy.deny["managedblockchain:CreateNetwork"] = true
	expect(t, h.call("POST", "/networks", mbNetworkInput("denied", "STARTER")), 403, "AccessDeniedException")
	delete(h.policy.deny, "managedblockchain:CreateNetwork")
	// CreateNode is evaluated on the member and on the network; either explicit denial wins.
	for _, arn := range []string{memberARN, netARN} {
		h.policy.deny["managedblockchain:CreateNode "+arn] = true
		h.policy.deny["managedblockchain:ListNodes "+arn] = true
		expect(t, h.node(n, m, "bc.t3.small"), 403, "AccessDeniedException")
		if r := h.call("GET", "/networks/"+n+"/nodes?memberId="+m, nil); r.status != 403 {
			t.Fatalf("ListNodes ignored the denial on %s: %d", arn, r.status)
		}
		delete(h.policy.deny, "managedblockchain:CreateNode "+arn)
		delete(h.policy.deny, "managedblockchain:ListNodes "+arn)
	}
	if h.count("aws_mb_nodes") != 0 {
		t.Fatal("a denied node was stored")
	}
	id := str(h.node(n, m, "bc.t3.small").body["NodeId"])
	nodeARN := "arn:aws:managedblockchain:us-east-1:000000000000:nodes/" + id
	for action, arn := range map[string]string{"DeleteNode": nodeARN, "UpdateNode": nodeARN, "GetNode": nodeARN, "DeleteMember": memberARN, "UpdateMember": memberARN, "GetMember": memberARN, "ListMembers": netARN} {
		h.policy.deny["managedblockchain:"+action+" "+arn] = true
	}
	expect(t, h.call("DELETE", "/networks/"+n+"/nodes/"+id+"?memberId="+m, nil), 403, "AccessDeniedException")
	expect(t, h.call("PATCH", "/networks/"+n+"/nodes/"+id, map[string]any{"LogPublishingConfiguration": map[string]any{}}), 403, "AccessDeniedException")
	expect(t, h.call("GET", "/networks/"+n+"/nodes/"+id+"?memberId="+m, nil), 403, "AccessDeniedException")
	expect(t, h.call("DELETE", "/networks/"+n+"/members/"+m, nil), 403, "AccessDeniedException")
	expect(t, h.call("PATCH", "/networks/"+n+"/members/"+m, map[string]any{}), 403, "AccessDeniedException")
	expect(t, h.call("GET", "/networks/"+n+"/members/"+m, nil), 403, "AccessDeniedException")
	expect(t, h.call("GET", "/networks/"+n+"/members", nil), 403, "AccessDeniedException")
	if h.count("aws_mb_nodes") != 1 || h.count("aws_mb_members") != 1 || h.count("aws_mb_networks") != 1 {
		t.Fatal("a denied call changed state")
	}
	// Tags are authorized on the ARN as given, before the lookup.
	h.policy.deny["managedblockchain:TagResource "+memberARN] = true
	expect(t, h.call("POST", mbTagPath(memberARN), map[string]any{"Tags": map[string]any{"a": "b"}}), 403, "AccessDeniedException")
	h.policy.deny["managedblockchain:ListTagsForResource"] = true
	expect(t, h.call("GET", mbTagPath("arn:aws:managedblockchain:us-east-1:000000000000:nodes/nd-MISSING"), nil), 403, "AccessDeniedException")
	// A create request that carries tags must also be allowed to tag what it
	// creates, and a refusal stores nothing.
	delete(h.policy.deny, "managedblockchain:ListTagsForResource")
	h.policy.deny["managedblockchain:TagResource"] = true
	before := h.count("aws_mb_networks") + h.count("aws_mb_members") + h.count("aws_mb_nodes") + h.count("aws_catalog_idempotency")
	in := mbNetworkInput("tagged", "STARTER")
	in["Tags"] = map[string]any{"k": "v"}
	expect(t, h.call("POST", "/networks", in), 403, "AccessDeniedException")
	memberTagged := mbNetworkInput("member-tagged", "STARTER")
	memberTagged["MemberConfiguration"].(map[string]any)["Tags"] = map[string]any{"k": "v"}
	expect(t, h.call("POST", "/networks", memberTagged), 403, "AccessDeniedException")
	nodeTagged := map[string]any{"ClientRequestToken": "tagged-node", "MemberId": m, "Tags": map[string]any{"k": "v"}, "NodeConfiguration": map[string]any{"InstanceType": "bc.t3.small"}}
	expect(t, h.call("POST", "/networks/"+n+"/nodes", nodeTagged), 403, "AccessDeniedException")
	if after := h.count("aws_mb_networks") + h.count("aws_mb_members") + h.count("aws_mb_nodes") + h.count("aws_catalog_idempotency"); after != before {
		t.Fatalf("a refused tagged create stored state: %d rows became %d", before, after)
	}
	// Untagged creates need no tag permission.
	expect(t, h.call("POST", "/networks", mbNetworkInput("untagged", "STARTER")), 200, "")
	delete(h.policy.deny, "managedblockchain:TagResource")
	expect(t, h.call("POST", "/networks", in), 200, "")
	expect(t, h.call("POST", "/networks/"+n+"/nodes", nodeTagged), 200, "")
}

func TestManagedBlockchainTagLimitsAndAccessorsStayGeneric(t *testing.T) {
	h := newMB(t)
	n, m := h.network("net", "STARTER")
	arn := "arn:aws:managedblockchain:us-east-1:000000000000:members/" + m
	// A network ARN has an empty account segment and is tagged after creation too.
	netARN := "arn:aws:managedblockchain:us-east-1::networks/" + n
	expect(t, h.call("POST", mbTagPath(netARN), map[string]any{"Tags": map[string]any{"a": "b"}}), 200, "")
	if got := h.call("GET", mbTagPath(netARN), nil).body["Tags"].(map[string]any); got["a"] != "b" {
		t.Fatalf("network tags %v", got)
	}
	if h.call("GET", "/networks/"+n, nil).body["Network"].(map[string]any)["Tags"].(map[string]any)["a"] != "b" {
		t.Fatal("network tag not visible on Get")
	}
	expect(t, h.call("DELETE", mbTagPath(netARN)+"?tagKeys=a", nil), 200, "")
	if got := h.call("GET", mbTagPath(netARN), nil).body["Tags"].(map[string]any); len(got) != 0 {
		t.Fatalf("network tags after untag %v", got)
	}
	expect(t, h.call("GET", mbTagPath("arn:aws:managedblockchain:us-east-1::networks/n-MISSING"), nil), 404, "ResourceNotFoundException")
	expect(t, h.in("ap-northeast-1", "GET", mbTagPath(netARN), nil), 404, "ResourceNotFoundException")
	expect(t, h.call("GET", mbTagPath("arn:aws:managedblockchain:us-east-1:111111111111:networks/"+n), nil), 404, "ResourceNotFoundException")
	tags := map[string]any{}
	for i := range 50 {
		tags[fmt.Sprintf("k%d", i)] = "v"
	}
	expect(t, h.call("POST", mbTagPath(arn), map[string]any{"Tags": tags}), 200, "")
	expect(t, h.call("POST", mbTagPath(arn), map[string]any{"Tags": map[string]any{"extra": "v"}}), 400, "TooManyTagsException")
	expect(t, h.call("DELETE", mbTagPath(arn)+"?tagKeys=k0&tagKeys=k1", nil), 200, "")
	if got := h.call("GET", mbTagPath(arn), nil).body["Tags"].(map[string]any); len(got) != 48 {
		t.Fatalf("tags %d", len(got))
	}
	if h.call("GET", "/networks/"+n+"/members/"+m, nil).body["Member"].(map[string]any)["Tags"].(map[string]any)["k5"] != "v" {
		t.Fatal("member tag not visible on Get")
	}
	// A row written by the previous release of this service (an accessor in
	// the shared catalog table) keeps working beside the new tables.
	acc := h.call("POST", "/accessors", map[string]any{"ClientRequestToken": "old", "AccessorType": "BILLING_TOKEN", "Tags": map[string]any{"t": "1"}})
	expect(t, acc, 200, "")
	accARN := "arn:aws:managedblockchain:us-east-1:000000000000:accessors/" + str(acc.body["AccessorId"])
	expect(t, h.call("POST", mbTagPath(accARN), map[string]any{"Tags": map[string]any{"u": "2"}}), 200, "")
	if got := h.call("GET", mbTagPath(accARN), nil).body["Tags"].(map[string]any); len(got) != 2 {
		t.Fatalf("accessor tags %v", got)
	}
	expect(t, h.call("GET", mbTagPath("arn:aws:managedblockchain:us-east-1:000000000000:nodes/nd-MISSING"), nil), 404, "ResourceNotFoundException")
	expect(t, h.call("GET", mbTagPath("arn:aws:managedblockchain:us-east-1:111111111111:members/"+m), nil), 404, "ResourceNotFoundException")
}

func TestManagedBlockchainPaginationTokens(t *testing.T) {
	h := newMB(t)
	want := map[string]bool{}
	for i := range 5 {
		id, _ := h.network(fmt.Sprintf("s%d", i), "STARTER")
		want[id] = true
		id, _ = h.network(fmt.Sprintf("d%d", i), "STANDARD")
		want[id] = true
	}
	seen, token, pages := map[string]bool{}, "", 0
	for {
		path := "/networks?maxResults=4"
		if token != "" {
			path += "&nextToken=" + token
		}
		r := h.call("GET", path, nil)
		expect(t, r, 200, "")
		for _, item := range r.body["Networks"].([]any) {
			id := item.(map[string]any)["Id"].(string)
			if seen[id] {
				t.Fatalf("%s repeated", id)
			}
			seen[id] = true
		}
		pages++
		token, _ = r.body["NextToken"].(string)
		if token == "" {
			break
		}
	}
	if pages != 3 || len(seen) != 10 {
		t.Fatalf("pages %d, networks %d", pages, len(seen))
	}
	first := h.call("GET", "/networks?maxResults=4", nil)
	tok := str(first.body["NextToken"])
	expect(t, h.call("GET", "/networks?maxResults=4&nextToken=bogus", nil), 400, "InvalidRequestException")
	expect(t, h.call("GET", "/networks?maxResults=4&name=s0&nextToken="+tok, nil), 400, "InvalidRequestException")
	expect(t, h.in("ap-northeast-1", "GET", "/networks?maxResults=4&nextToken="+tok, nil), 400, "InvalidRequestException")
	n, _ := h.network("members", "STANDARD")
	expect(t, h.call("GET", "/networks/"+n+"/members?nextToken="+tok, nil), 400, "InvalidRequestException")
	expect(t, h.call("GET", "/networks?maxResults=11", nil), 400, "InvalidRequestException")
	expect(t, h.call("GET", "/networks?maxResults=0", nil), 400, "InvalidRequestException")
	// Missing parents of the child lists are refused as the operations document.
	expect(t, h.call("GET", "/networks/n-MISSING/members", nil), 400, "InvalidRequestException")
	expect(t, h.call("GET", "/networks/n-MISSING/nodes?memberId=m-x", nil), 400, "InvalidRequestException")
}

func TestManagedBlockchainClientRequestTokensAreIdempotent(t *testing.T) {
	h := newMB(t)
	in := mbNetworkInput("net", "STARTER")
	a := h.call("POST", "/networks", in)
	b := h.call("POST", "/networks", in)
	expect(t, a, 200, "")
	if a.raw != b.raw || h.count("aws_mb_networks") != 1 {
		t.Fatalf("replay changed state: %s %s", a.raw, b.raw)
	}
	other := mbNetworkInput("net", "STARTER")
	other["Description"] = "different"
	expect(t, h.call("POST", "/networks", other), 400, "InvalidRequestException")
	n, m := str(a.body["NetworkId"]), str(a.body["MemberId"])
	node := map[string]any{"ClientRequestToken": "same", "MemberId": m, "NodeConfiguration": map[string]any{"InstanceType": "bc.t3.small"}}
	x := h.call("POST", "/networks/"+n+"/nodes", node)
	y := h.call("POST", "/networks/"+n+"/nodes", node)
	if x.raw != y.raw || h.count("aws_mb_nodes") != 1 {
		t.Fatalf("node replay %s %s", x.raw, y.raw)
	}
	node["NodeConfiguration"] = map[string]any{"InstanceType": "bc.t3.medium"}
	expect(t, h.call("POST", "/networks/"+n+"/nodes", node), 400, "InvalidRequestException")
	// After the clock passes the token lifetime the token is free again.
	h.now = h.now.Add(25 * time.Hour)
	expect(t, h.call("POST", "/networks", other), 200, "")
	// A replay whose resource was deleted is a conflict, not a second resource.
	delete(node, "ClientRequestToken")
	node["ClientRequestToken"] = "gone"
	node["NodeConfiguration"] = map[string]any{"InstanceType": "bc.t3.small"}
	gone := h.call("POST", "/networks/"+n+"/nodes", node)
	expect(t, gone, 200, "")
	expect(t, h.call("DELETE", "/networks/"+n+"/nodes/"+str(gone.body["NodeId"])+"?memberId="+m, nil), 200, "")
	expect(t, h.call("POST", "/networks/"+n+"/nodes", node), 409, "ResourceAlreadyExistsException")
}

func TestManagedBlockchainConcurrentNodesRespectTheLimit(t *testing.T) {
	h := newMB(t)
	n, m := h.network("net", "STARTER")
	var wg sync.WaitGroup
	statuses := make(chan int, 12)
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := h.call("POST", "/networks/"+n+"/nodes", map[string]any{"ClientRequestToken": fmt.Sprint("c", i), "MemberId": m, "NodeConfiguration": map[string]any{"InstanceType": "bc.t3.small"}})
			statuses <- r.status
		}()
	}
	wg.Wait()
	close(statuses)
	created := 0
	for s := range statuses {
		switch s {
		case 200:
			created++
		case 429:
		default:
			t.Fatalf("status %d", s)
		}
	}
	if created != 2 || h.count("aws_mb_nodes") != 2 {
		t.Fatalf("created %d nodes", created)
	}
	// Concurrent deletion of the member and creation of nodes never leaves an orphan.
	var group sync.WaitGroup
	for i := range 6 {
		group.Add(1)
		go func() {
			defer group.Done()
			if i == 3 {
				h.call("DELETE", "/networks/"+n+"/members/"+m, nil)
				return
			}
			if r := h.node(n, m, "bc.t3.small"); r.status >= 500 {
				t.Errorf("status %d %s", r.status, r.raw)
			}
		}()
	}
	group.Wait()
	var orphans int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_mb_nodes WHERE member_id NOT IN (SELECT id FROM aws_mb_members)").Scan(&orphans); err != nil || orphans != 0 {
		t.Fatalf("orphans %d %v", orphans, err)
	}
}

func TestManagedBlockchainStaysConsistentUnderStorageFaults(t *testing.T) {
	for _, name := range []string{"CreateNetwork", "CreateNode", "DeleteNode", "DeleteMember"} {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
			cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
				Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
			e, err := New(db, cfg, []*Service{managedBlockchain})
			if err != nil {
				t.Fatal(err)
			}
			b := e.bindings[0]
			call := func(name string, input map[string]any) (map[string]any, error) {
				return (&request{e: e, b: b, op: b.ops[name], official: b.model.Operations[name], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: "us-east-1", input: input}).execute()
			}
			created, err := call("CreateNetwork", mbNetworkInput("net", "STARTER"))
			if err != nil {
				t.Fatal(err)
			}
			network, member := str(created["NetworkId"]), str(created["MemberId"])
			node, err := call("CreateNode", map[string]any{"NetworkId": network, "MemberId": member, "ClientRequestToken": "a", "NodeConfiguration": map[string]any{"InstanceType": "bc.t3.small"}})
			if err != nil {
				t.Fatal(err)
			}
			inputs := map[string]map[string]any{
				"CreateNetwork": mbNetworkInput("second", "STANDARD"),
				"CreateNode":    {"NetworkId": network, "MemberId": member, "ClientRequestToken": "b", "NodeConfiguration": map[string]any{"InstanceType": "bc.t3.small"}},
				"DeleteNode":    {"NetworkId": network, "MemberId": member, "NodeId": node["NodeId"]},
				"DeleteMember":  {"NetworkId": network, "MemberId": member},
			}
			return func(context.Context) error { _, err := call(name, inputs[name]); return err }
		}
		t.Run(name+" is atomic", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
		t.Run(name+" can be retried", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
	}
}

// mbPolicy replaces the harness authorizer with a real IAM policy that allows
// every managedblockchain action and denies the given action on every resource.
func (h mbHarness) mbPolicy(deny string) {
	h.t.Helper()
	statements := []any{map[string]any{"Effect": "Allow", "Action": "managedblockchain:*", "Resource": "*"}}
	if deny != "" {
		statements = append(statements, map[string]any{"Effect": "Deny", "Action": deny, "Resource": "*"})
	}
	document, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": statements})
	policy, err := core.ParsePolicy(document)
	if err != nil {
		h.t.Fatal(err)
	}
	h.engine.cfg.Authorize = func(_ context.Context, _, action, target string) (string, error) {
		return core.Evaluate(policy, action, target), nil
	}
}

// Every create that carries tags also needs managedblockchain:TagResource on
// the new resource (the service authorization reference lists it for
// CreateAccessor, CreateNetwork and CreateNode); an untagged create does not.
func TestManagedBlockchainTaggedCreatesNeedTagResourceUnderARealPolicy(t *testing.T) {
	h := newMB(t)
	n, m := h.network("net", "STARTER")
	h.mbPolicy("managedblockchain:TagResource")
	rows := func() int {
		return h.count("aws_mb_networks") + h.count("aws_mb_members") + h.count("aws_mb_nodes") + h.count("aws_catalog_resources") + h.count("aws_catalog_idempotency")
	}
	before := rows()
	tagged := map[string]any{"k": "v"}
	expect(t, h.call("POST", "/accessors", map[string]any{"ClientRequestToken": "acc-tagged", "AccessorType": "BILLING_TOKEN", "Tags": tagged}), 403, "AccessDeniedException")
	network := mbNetworkInput("tagged", "STARTER")
	network["Tags"] = tagged
	expect(t, h.call("POST", "/networks", network), 403, "AccessDeniedException")
	node := map[string]any{"ClientRequestToken": "node-tagged", "MemberId": m, "Tags": tagged, "NodeConfiguration": map[string]any{"InstanceType": "bc.t3.small"}}
	expect(t, h.call("POST", "/networks/"+n+"/nodes", node), 403, "AccessDeniedException")
	if after := rows(); after != before {
		t.Fatalf("a refused tagged create stored state: %d rows became %d", before, after)
	}
	// Untagged creates need no tag permission.
	expect(t, h.call("POST", "/accessors", map[string]any{"ClientRequestToken": "acc-plain", "AccessorType": "BILLING_TOKEN"}), 200, "")
	expect(t, h.node(n, m, "bc.t3.small"), 200, "")
	expect(t, h.call("POST", "/networks", mbNetworkInput("plain", "STARTER")), 200, "")
	// With TagResource allowed the tagged creates succeed.
	h.mbPolicy("")
	expect(t, h.call("POST", "/accessors", map[string]any{"ClientRequestToken": "acc-tagged", "AccessorType": "BILLING_TOKEN", "Tags": tagged}), 200, "")
	expect(t, h.call("POST", "/networks/"+n+"/nodes", node), 200, "")
}

// The relaxed ArnString pattern only lets an empty account segment through:
// anything that is not an ARN with six segments is still refused.
func TestManagedBlockchainTagOperationsRefuseMalformedARNs(t *testing.T) {
	h := newMB(t)
	for _, bad := range []string{"not-an-arn", "arn:aws:managedblockchain:us-east-1"} {
		expect(t, h.call("POST", mbTagPath(bad), map[string]any{"Tags": map[string]any{"a": "b"}}), 400, "InvalidRequestException")
		expect(t, h.call("GET", mbTagPath(bad), nil), 400, "InvalidRequestException")
	}
}

// The twelve Standard Edition instance types are each accepted; a Starter
// network takes only bc.t3.small and bc.t3.medium.
func TestManagedBlockchainAcceptsEachDocumentedInstanceType(t *testing.T) {
	h := newMB(t)
	n, m := h.network("standard", "STANDARD")
	s, sm := h.network("starter", "STARTER")
	starter := map[string]bool{"bc.t3.small": true, "bc.t3.medium": true}
	for _, instance := range []string{
		"bc.t3.small", "bc.t3.medium", "bc.t3.large", "bc.t3.xlarge",
		"bc.m5.large", "bc.m5.xlarge", "bc.m5.2xlarge", "bc.m5.4xlarge",
		"bc.c5.large", "bc.c5.xlarge", "bc.c5.2xlarge", "bc.c5.4xlarge",
	} {
		created := h.node(n, m, instance)
		expect(t, created, 200, "")
		expect(t, h.call("DELETE", "/networks/"+n+"/nodes/"+str(created.body["NodeId"])+"?memberId="+m, nil), 200, "")
		if starter[instance] {
			created := h.node(s, sm, instance)
			expect(t, created, 200, "")
			expect(t, h.call("DELETE", "/networks/"+s+"/nodes/"+str(created.body["NodeId"])+"?memberId="+sm, nil), 200, "")
		} else {
			expect(t, h.node(s, sm, instance), 400, "InvalidRequestException")
		}
	}
	if h.count("aws_mb_nodes") != 0 {
		t.Fatal("a node survived its deletion or a refused type stored one")
	}
}

// The administrator password is not part of the replay fingerprint: a replay
// with another password returns the first network, and the stored
// fingerprint is the one of the request without the password.
func TestManagedBlockchainReplayFingerprintLeavesThePasswordOut(t *testing.T) {
	h := newMB(t)
	in := mbNetworkInput("net", "STARTER")
	first := h.call("POST", "/networks", in)
	expect(t, first, 200, "")
	other := mbNetworkInput("net", "STARTER")
	other["MemberConfiguration"].(map[string]any)["FrameworkConfiguration"].(map[string]any)["Fabric"].(map[string]any)["AdminPassword"] = "Bb2" + strings.Repeat("y", 7)
	replay := h.call("POST", "/networks", other)
	if replay.status != 200 || replay.raw != first.raw || h.count("aws_mb_networks") != 1 {
		t.Fatalf("a replay with another password must return the first network: %d %s", replay.status, replay.raw)
	}
	var stored string
	if err := h.db.QueryRow("SELECT fingerprint FROM aws_catalog_idempotency WHERE service='managedblockchain' AND operation='CreateNetwork' AND token=?", in["ClientRequestToken"]).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	// Decode the request as the server does, then fingerprint it with and
	// without the password.
	decode := func() map[string]any {
		raw, _ := json.Marshal(in)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}
	with, without := decode(), decode()
	delete(without["MemberConfiguration"].(map[string]any)["FrameworkConfiguration"].(map[string]any)["Fabric"].(map[string]any), "AdminPassword")
	if want := fingerprint(without, "ClientRequestToken"); stored != want {
		t.Fatalf("stored fingerprint %s is not the password-free fingerprint %s", stored, want)
	}
	if stored == fingerprint(with, "ClientRequestToken") {
		t.Fatal("the stored fingerprint covers the administrator password")
	}
}
