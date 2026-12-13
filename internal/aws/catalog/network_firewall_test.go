package catalog

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

type nfHarness struct {
	*harness
}

func newNFHarness(t *testing.T) nfHarness {
	h := newHarness(t, networkFirewall)
	h.now = time.Date(2026, 12, 13, 9, 30, 15, 123_000_000, time.UTC)
	return nfHarness{h}
}

func (h nfHarness) nf(op string, input map[string]any) reply {
	h.t.Helper()
	return h.json1(nfModel, op, input)
}

func (h nfHarness) nfIn(region, op string, input map[string]any) reply {
	h.t.Helper()
	return h.jsonIn(region, nfModel, op, input)
}

// policy creates a firewall policy and returns its ARN.
func (h nfHarness) policyARN(region, name string) string {
	h.t.Helper()
	r := h.nfIn(region, "CreateFirewallPolicy", map[string]any{"FirewallPolicyName": name, "FirewallPolicy": nfPolicyBody(nil)})
	expect(h.t, r, 200, "")
	return str(r.body["FirewallPolicyResponse"].(map[string]any)["FirewallPolicyArn"])
}

func nfFirewallInput(name, policy string, extra map[string]any) map[string]any {
	input := map[string]any{"FirewallName": name, "FirewallPolicyArn": policy, "VpcId": "vpc-0a1b2c3d",
		"SubnetMappings": []any{map[string]any{"SubnetId": "subnet-0a1"}}}
	for k, v := range extra {
		input[k] = v
	}
	return input
}

func (h nfHarness) firewallRows() int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='network-firewall' AND kind='firewall'").Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h nfHarness) describeFirewall(name string) reply {
	h.t.Helper()
	return h.nf("DescribeFirewall", map[string]any{"FirewallName": name})
}

func TestNetworkFirewallFirewallLifecycleWireShapes(t *testing.T) {
	h := newNFHarness(t)
	policy := h.policyARN("us-east-1", "edge")
	created := h.nf("CreateFirewall", nfFirewallInput("fw-1", policy, map[string]any{"Description": "first",
		"Tags": []any{map[string]any{"Key": "team", "Value": "a"}}}))
	expect(t, created, 200, "")
	firewall := created.body["Firewall"].(map[string]any)
	arn := "arn:aws:network-firewall:us-east-1:000000000000:firewall/fw-1"
	if firewall["FirewallArn"] != arn || firewall["FirewallName"] != "fw-1" || len(str(firewall["FirewallId"])) != 36 ||
		firewall["FirewallPolicyArn"] != policy || firewall["VpcId"] != "vpc-0a1b2c3d" || firewall["Description"] != "first" {
		t.Fatalf("created %v", created.body)
	}
	// The API reference: the operation initializes each protection to TRUE.
	for _, member := range []string{"DeleteProtection", "SubnetChangeProtection", "FirewallPolicyChangeProtection"} {
		if firewall[member] != true {
			t.Fatalf("%s defaults to %v", member, firewall[member])
		}
	}
	if firewall["EncryptionConfiguration"].(map[string]any)["Type"] != "AWS_OWNED_KMS_KEY" || fmt.Sprint(firewall["NumberOfAssociations"]) != "0" ||
		firewall["Tags"].([]any)[0].(map[string]any)["Value"] != "a" {
		t.Fatalf("created %v", firewall)
	}
	status := created.body["FirewallStatus"].(map[string]any)
	if status["Status"] != "PROVISIONING" || status["ConfigurationSyncStateSummary"] != "PENDING" || status["SyncStates"] != nil {
		t.Fatalf("status %v", status)
	}
	if _, present := created.body["UpdateToken"]; present {
		t.Fatal("CreateFirewall has no UpdateToken output member")
	}
	described := h.nf("DescribeFirewall", map[string]any{"FirewallArn": arn})
	expect(t, described, 200, "")
	token := str(described.body["UpdateToken"])
	if len(token) != 36 || described.body["Firewall"].(map[string]any)["FirewallId"] != firewall["FirewallId"] {
		t.Fatalf("described %v", described.body)
	}
	both := h.nf("DescribeFirewall", map[string]any{"FirewallArn": arn, "FirewallName": "fw-1"})
	expect(t, both, 200, "")
	expect(t, h.nf("DescribeFirewall", map[string]any{"FirewallArn": arn, "FirewallName": "fw-2"}), 400, "InvalidRequestException")
	expect(t, h.nf("DescribeFirewall", map[string]any{}), 400, "InvalidRequestException")
	expect(t, h.nf("DescribeFirewall", map[string]any{"FirewallName": "missing"}), 400, "ResourceNotFoundException")

	// Settings with and without the optimistic token.
	stale := "00000000-0000-4000-8000-000000000000"
	expect(t, h.nf("UpdateFirewallDescription", map[string]any{"FirewallName": "fw-1", "UpdateToken": stale, "Description": "lost"}), 400, "InvalidTokenException")
	if h.describeFirewall("fw-1").body["Firewall"].(map[string]any)["Description"] != "first" {
		t.Fatal("a stale update changed the firewall")
	}
	updated := h.nf("UpdateFirewallDescription", map[string]any{"FirewallName": "fw-1", "UpdateToken": token, "Description": "second"})
	expect(t, updated, 200, "")
	next := str(updated.body["UpdateToken"])
	if next == token || updated.body["Description"] != "second" || updated.body["FirewallArn"] != arn {
		t.Fatalf("updated %v", updated.body)
	}
	cleared := h.nf("UpdateFirewallDescription", map[string]any{"FirewallName": "fw-1"})
	expect(t, cleared, 200, "")
	if _, ok := cleared.body["Description"]; ok {
		t.Fatalf("an omitted description is removed: %v", cleared.body)
	}
	if _, ok := h.describeFirewall("fw-1").body["Firewall"].(map[string]any)["Description"]; ok {
		t.Fatal("the description was kept")
	}
	expect(t, h.nf("UpdateFirewallDescription", map[string]any{"FirewallName": "fw-1", "UpdateToken": next}), 400, "InvalidTokenException")
	expect(t, h.nf("UpdateFirewallDescription", map[string]any{"FirewallName": "fw-1", "Description": "a\u0000b"}), 400, "InvalidRequestException")

	// Protections refuse the changes they guard, and nothing changes.
	other := h.policyARN("us-east-1", "other")
	expect(t, h.nf("AssociateFirewallPolicy", map[string]any{"FirewallName": "fw-1", "FirewallPolicyArn": other}), 400, "InvalidOperationException")
	expect(t, h.nf("AssociateSubnets", map[string]any{"FirewallName": "fw-1", "SubnetMappings": []any{map[string]any{"SubnetId": "subnet-0b2"}}}), 400, "InvalidOperationException")
	expect(t, h.nf("DisassociateSubnets", map[string]any{"FirewallName": "fw-1", "SubnetIds": []any{"subnet-0a1"}}), 400, "InvalidOperationException")
	expect(t, h.nf("DeleteFirewall", map[string]any{"FirewallName": "fw-1"}), 400, "InvalidOperationException")
	fw := h.describeFirewall("fw-1").body["Firewall"].(map[string]any)
	if fw["FirewallPolicyArn"] != policy || len(fw["SubnetMappings"].([]any)) != 1 {
		t.Fatalf("a protected firewall changed: %v", fw)
	}
	for op, member := range map[string]string{"UpdateFirewallPolicyChangeProtection": "FirewallPolicyChangeProtection",
		"UpdateSubnetChangeProtection": "SubnetChangeProtection", "UpdateFirewallDeleteProtection": "DeleteProtection"} {
		r := h.nf(op, map[string]any{"FirewallArn": arn, member: false})
		expect(t, r, 200, "")
		if r.body[member] != false || r.body["FirewallName"] != "fw-1" {
			t.Fatalf("%s %v", op, r.body)
		}
	}

	// Policy association and the policy's NumberOfAssociations evaluated on read.
	associated := h.nf("AssociateFirewallPolicy", map[string]any{"FirewallName": "fw-1", "FirewallPolicyArn": other})
	expect(t, associated, 200, "")
	if associated.body["FirewallPolicyArn"] != other {
		t.Fatalf("associated %v", associated.body)
	}
	expect(t, h.nf("AssociateFirewallPolicy", map[string]any{"FirewallName": "fw-1", "FirewallPolicyArn": policy + "x"}), 400, "ResourceNotFoundException")
	count := func(name string) string {
		r := h.nf("DescribeFirewallPolicy", map[string]any{"FirewallPolicyName": name})
		expect(t, r, 200, "")
		return fmt.Sprint(r.body["FirewallPolicyResponse"].(map[string]any)["NumberOfAssociations"])
	}
	if count("edge") != "0" || count("other") != "1" {
		t.Fatalf("associations edge=%s other=%s", count("edge"), count("other"))
	}
	expect(t, h.nf("DeleteFirewallPolicy", map[string]any{"FirewallPolicyName": "other"}), 400, "InvalidOperationException")
	expect(t, h.nf("DeleteFirewallPolicy", map[string]any{"FirewallPolicyName": "edge"}), 200, "")

	// Subnet associations.
	added := h.nf("AssociateSubnets", map[string]any{"FirewallName": "fw-1", "SubnetMappings": []any{map[string]any{"SubnetId": "subnet-0b2", "IPAddressType": "IPV4"}}})
	expect(t, added, 200, "")
	if len(added.body["SubnetMappings"].([]any)) != 2 {
		t.Fatalf("added %v", added.body)
	}
	expect(t, h.nf("AssociateSubnets", map[string]any{"FirewallName": "fw-1", "SubnetMappings": []any{map[string]any{"SubnetId": "subnet-0b2"}}}), 400, "InvalidRequestException")
	expect(t, h.nf("AssociateSubnets", map[string]any{"FirewallName": "fw-1", "SubnetMappings": []any{map[string]any{"SubnetId": "sn-0b3"}}}), 400, "InvalidRequestException")
	expect(t, h.nf("DisassociateSubnets", map[string]any{"FirewallName": "fw-1", "SubnetIds": []any{"subnet-0c9"}}), 400, "InvalidRequestException")
	expect(t, h.nf("DisassociateSubnets", map[string]any{"FirewallName": "fw-1", "SubnetIds": []any{"subnet-0a1", "subnet-0a1"}}), 400, "InvalidRequestException")
	removed := h.nf("DisassociateSubnets", map[string]any{"FirewallName": "fw-1", "SubnetIds": []any{"subnet-0a1"}})
	expect(t, removed, 200, "")
	if mappings := removed.body["SubnetMappings"].([]any); len(mappings) != 1 || mappings[0].(map[string]any)["SubnetId"] != "subnet-0b2" {
		t.Fatalf("removed %v", removed.body)
	}
	expect(t, h.nf("DisassociateSubnets", map[string]any{"FirewallName": "fw-1", "SubnetIds": []any{"subnet-0b2"}}), 400, "InvalidOperationException")

	// Tags through the generic tag operations.
	expect(t, h.nf("TagResource", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "env", "Value": "lab"}}}), 200, "")
	if tags := h.nf("ListTagsForResource", map[string]any{"ResourceArn": arn}).body["Tags"].([]any); len(tags) != 2 {
		t.Fatalf("tags %v", tags)
	}

	deleted := h.nf("DeleteFirewall", map[string]any{"FirewallArn": arn})
	expect(t, deleted, 200, "")
	if deleted.body["FirewallStatus"].(map[string]any)["Status"] != "DELETING" || deleted.body["Firewall"].(map[string]any)["FirewallName"] != "fw-1" {
		t.Fatalf("deleted %v", deleted.body)
	}
	expect(t, h.describeFirewall("fw-1"), 400, "ResourceNotFoundException")
	if count("other") != "0" {
		t.Fatal("a deleted firewall still counts as an association")
	}
	expect(t, h.nf("DeleteFirewallPolicy", map[string]any{"FirewallPolicyName": "other"}), 200, "")
}

func TestNetworkFirewallCreateRefusalsStoreNothing(t *testing.T) {
	h := newNFHarness(t)
	policy := h.policyARN("us-east-1", "edge")
	foreign := h.policyARN("ap-northeast-1", "edge")
	group := h.nf("CreateRuleGroup", map[string]any{"RuleGroupName": "g", "Type": "STATELESS", "Capacity": 10, "RuleGroup": map[string]any{
		"RulesSource": map[string]any{"StatelessRulesAndCustomActions": map[string]any{"StatelessRules": []any{}}}}})
	expect(t, group, 200, "")
	groupARN := str(group.body["RuleGroupResponse"].(map[string]any)["RuleGroupArn"])
	cases := map[string]map[string]any{
		"missing policy":       nfFirewallInput("fw", policy+"x", nil),
		"policy of a Region":   nfFirewallInput("fw", foreign, nil),
		"rule group as policy": nfFirewallInput("fw", groupARN, nil),
		"no VpcId":             nfFirewallInput("fw", policy, map[string]any{"VpcId": nil}),
		"no subnets":           nfFirewallInput("fw", policy, map[string]any{"SubnetMappings": []any{}}),
		"bad subnet":           nfFirewallInput("fw", policy, map[string]any{"SubnetMappings": []any{map[string]any{"SubnetId": "subnet-XYZ"}}}),
		"duplicate subnet":     nfFirewallInput("fw", policy, map[string]any{"SubnetMappings": []any{map[string]any{"SubnetId": "subnet-1"}, map[string]any{"SubnetId": "subnet-1"}}}),
		"transit gateway":      nfFirewallInput("fw", policy, map[string]any{"TransitGatewayId": "tgw-0a"}),
		"availability zones":   nfFirewallInput("fw", policy, map[string]any{"AvailabilityZoneMappings": []any{map[string]any{"AvailabilityZone": "us-east-1a"}}}),
		"analysis":             nfFirewallInput("fw", policy, map[string]any{"EnabledAnalysisTypes": []any{"TLS_SNI"}}),
		"customer key":         nfFirewallInput("fw", policy, map[string]any{"EncryptionConfiguration": map[string]any{"Type": "CUSTOMER_KMS"}}),
		"control description":  nfFirewallInput("fw", policy, map[string]any{"Description": "a\u0000b"}),
		"control tag":          nfFirewallInput("fw", policy, map[string]any{"Tags": []any{map[string]any{"Key": "k\u0001", "Value": "v"}}}),
		"duplicate tag":        nfFirewallInput("fw", policy, map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "v"}, map[string]any{"Key": "k", "Value": "w"}}}),
	}
	for name, input := range cases {
		for k, v := range input {
			if v == nil {
				delete(input, k)
			}
		}
		expect(t, h.nf("CreateFirewall", input), 400, "InvalidRequestException")
		if h.firewallRows() != 0 {
			t.Fatalf("%s stored a firewall", name)
		}
	}
	expect(t, h.nf("CreateFirewall", nfFirewallInput("fw-tab", policy, map[string]any{"Description": "tab\there"})), 400, "InvalidRequestException")

	// Accepted optional members are echoed.
	created := h.nf("CreateFirewall", nfFirewallInput("fw", policy, map[string]any{"DeleteProtection": false, "AvailabilityZoneChangeProtection": false,
		"EncryptionConfiguration": map[string]any{"Type": "CUSTOMER_KMS", "KeyId": "alias/fw"}}))
	expect(t, created, 200, "")
	firewall := created.body["Firewall"].(map[string]any)
	if firewall["DeleteProtection"] != false || firewall["AvailabilityZoneChangeProtection"] != false || firewall["EncryptionConfiguration"].(map[string]any)["KeyId"] != "alias/fw" {
		t.Fatalf("created %v", firewall)
	}
	expect(t, h.nf("CreateFirewall", nfFirewallInput("fw", policy, nil)), 400, "InvalidRequestException")
	if h.firewallRows() != 1 {
		t.Fatal("a duplicate name stored a firewall")
	}
}

func TestNetworkFirewallQuotaAndRegionIsolation(t *testing.T) {
	h := newNFHarness(t)
	policy := h.policyARN("us-east-1", "edge")
	for i := 0; i < nfFirewallQuota; i++ {
		expect(t, h.nf("CreateFirewall", nfFirewallInput(fmt.Sprintf("fw-%d", i), policy, nil)), 200, "")
	}
	expect(t, h.nf("CreateFirewall", nfFirewallInput("fw-extra", policy, nil)), 400, "LimitExceededException")
	if h.firewallRows() != nfFirewallQuota {
		t.Fatal("the refused firewall was stored")
	}
	// The quota and the names are per Region.
	tokyo := h.policyARN("ap-northeast-1", "edge")
	expect(t, h.nfIn("ap-northeast-1", "CreateFirewall", nfFirewallInput("fw-0", tokyo, nil)), 200, "")
	if n := len(h.nfIn("ap-northeast-1", "ListFirewalls", map[string]any{}).body["Firewalls"].([]any)); n != 1 {
		t.Fatalf("Tokyo lists %d", n)
	}
	// An ARN of another Region names no firewall of this endpoint, for every
	// operation, and nothing is changed.
	tokyoARN := "arn:aws:network-firewall:ap-northeast-1:000000000000:firewall/fw-0"
	expect(t, h.nf("DescribeFirewall", map[string]any{"FirewallArn": tokyoARN}), 400, "ResourceNotFoundException")
	expect(t, h.nf("UpdateFirewallDeleteProtection", map[string]any{"FirewallArn": tokyoARN, "DeleteProtection": false}), 400, "ResourceNotFoundException")
	expect(t, h.nf("DescribeFirewall", map[string]any{"FirewallArn": "arn:aws:network-firewall:us-east-1:111111111111:firewall/fw-0"}), 400, "ResourceNotFoundException")
	if h.nfIn("ap-northeast-1", "DescribeFirewall", map[string]any{"FirewallName": "fw-0"}).body["Firewall"].(map[string]any)["DeleteProtection"] != true {
		t.Fatal("a request to us-east-1 changed a Tokyo firewall")
	}
	// A policy ARN of another Region is not a policy of this Region.
	expect(t, h.nf("UpdateFirewallPolicyChangeProtection", map[string]any{"FirewallName": "fw-0", "FirewallPolicyChangeProtection": false}), 200, "")
	expect(t, h.nf("AssociateFirewallPolicy", map[string]any{"FirewallName": "fw-0", "FirewallPolicyArn": tokyo}), 400, "ResourceNotFoundException")
}

func TestNetworkFirewallListFirewallsPagesAndFilters(t *testing.T) {
	h := newNFHarness(t)
	policy := h.policyARN("us-east-1", "edge")
	for i, vpc := range []string{"vpc-0a", "vpc-0b", "vpc-0a", "vpc-0c"} {
		expect(t, h.nf("CreateFirewall", nfFirewallInput(fmt.Sprintf("fw-%d", i), policy, map[string]any{"VpcId": vpc})), 200, "")
	}
	all := h.nf("ListFirewalls", map[string]any{})
	expect(t, all, 200, "")
	if len(all.body["Firewalls"].([]any)) != 4 || all.body["NextToken"] != nil {
		t.Fatalf("all %v", all.body)
	}
	if item := all.body["Firewalls"].([]any)[0].(map[string]any); item["FirewallName"] != "fw-0" || item["FirewallArn"] != "arn:aws:network-firewall:us-east-1:000000000000:firewall/fw-0" {
		t.Fatalf("item %v", item)
	}
	var names []string
	token := ""
	for pages := 0; ; pages++ {
		input := map[string]any{"MaxResults": 1, "VpcIds": []any{"vpc-0c", "vpc-0a"}}
		if token != "" {
			input["NextToken"] = token
		}
		page := h.nf("ListFirewalls", input)
		expect(t, page, 200, "")
		for _, item := range page.body["Firewalls"].([]any) {
			names = append(names, str(item.(map[string]any)["FirewallName"]))
		}
		token = str(page.body["NextToken"])
		if token == "" {
			break
		}
		if pages > 5 {
			t.Fatal("paging does not end")
		}
	}
	if strings.Join(names, ",") != "fw-0,fw-2,fw-3" {
		t.Fatalf("filtered pages %v", names)
	}
	first := h.nf("ListFirewalls", map[string]any{"MaxResults": 2})
	expect(t, h.nf("ListFirewalls", map[string]any{"MaxResults": 2, "VpcIds": []any{"vpc-0a"}, "NextToken": first.body["NextToken"]}), 400, "InvalidRequestException")
	expect(t, h.nfIn("ap-northeast-1", "ListFirewalls", map[string]any{"NextToken": first.body["NextToken"]}), 400, "InvalidRequestException")
	expect(t, h.nf("ListFirewalls", map[string]any{"NextToken": "garbage"}), 400, "InvalidRequestException")
	second := h.nf("ListFirewalls", map[string]any{"MaxResults": 2, "NextToken": first.body["NextToken"]})
	if len(second.body["Firewalls"].([]any)) != 2 || second.body["NextToken"] != nil {
		t.Fatalf("second %v", second.body)
	}
}

func TestNetworkFirewallAuthorization(t *testing.T) {
	h := newNFHarness(t)
	policy := h.policyARN("us-east-1", "edge")
	arn := "arn:aws:network-firewall:us-east-1:000000000000:firewall/fw"
	// Explicit deny on the firewall, then on the policy, refuses the create.
	h.policy.deny["network-firewall:CreateFirewall "+arn] = true
	expect(t, h.nf("CreateFirewall", nfFirewallInput("fw", policy, nil)), 403, "AccessDeniedException")
	delete(h.policy.deny, "network-firewall:CreateFirewall "+arn)
	h.policy.deny["network-firewall:CreateFirewall "+policy] = true
	expect(t, h.nf("CreateFirewall", nfFirewallInput("fw", policy, nil)), 403, "AccessDeniedException")
	delete(h.policy.deny, "network-firewall:CreateFirewall "+policy)
	if h.firewallRows() != 0 {
		t.Fatal("a denied create stored a firewall")
	}
	h.policy.calls = nil
	expect(t, h.nf("CreateFirewall", nfFirewallInput("fw", policy, nil)), 200, "")
	if strings.Join(h.policy.calls, "|") != "simulator-admin network-firewall:CreateFirewall "+arn+"|simulator-admin network-firewall:CreateFirewall "+policy+
		"|simulator-admin network-firewall:AssociateFirewallPolicy "+policy {
		t.Fatalf("calls %v", h.policy.calls)
	}

	// A denied caller learns nothing about existence and changes nothing.
	for op, input := range map[string]map[string]any{
		"DescribeFirewall":                     {"FirewallName": "fw"},
		"UpdateFirewallDescription":            {"FirewallName": "fw", "Description": "x"},
		"UpdateFirewallDeleteProtection":       {"FirewallName": "fw", "DeleteProtection": false},
		"UpdateSubnetChangeProtection":         {"FirewallName": "fw", "SubnetChangeProtection": false},
		"UpdateFirewallPolicyChangeProtection": {"FirewallName": "fw", "FirewallPolicyChangeProtection": false},
		"AssociateSubnets":                     {"FirewallName": "fw", "SubnetMappings": []any{map[string]any{"SubnetId": "subnet-0f"}}},
		"DisassociateSubnets":                  {"FirewallName": "fw", "SubnetIds": []any{"subnet-0a1"}},
		"AssociateFirewallPolicy":              {"FirewallName": "fw", "FirewallPolicyArn": policy},
		"DeleteFirewall":                       {"FirewallName": "fw"},
		"ListFirewalls":                        {},
	} {
		h.policy.deny["network-firewall:"+op] = true
		expect(t, h.nf(op, input), 403, "AccessDeniedException")
		if name, ok := input["FirewallName"]; ok {
			input["FirewallName"] = "absent"
			expect(t, h.nf(op, input), 403, "AccessDeniedException")
			input["FirewallName"] = name
		}
		delete(h.policy.deny, "network-firewall:"+op)
	}
	// Implicit deny refuses too.
	h.engine.cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if action == "network-firewall:DeleteFirewall" {
			return "implicit-deny", nil
		}
		return "allowed", nil
	}
	expect(t, h.nf("UpdateFirewallDeleteProtection", map[string]any{"FirewallName": "fw", "DeleteProtection": false}), 200, "")
	expect(t, h.nf("DeleteFirewall", map[string]any{"FirewallName": "fw"}), 403, "AccessDeniedException")
	h.engine.cfg.Authorize = h.policy.authorize
	// AssociateFirewallPolicy is authorized on the new policy as well.
	expect(t, h.nf("UpdateFirewallPolicyChangeProtection", map[string]any{"FirewallName": "fw", "FirewallPolicyChangeProtection": false}), 200, "")
	other := h.policyARN("us-east-1", "other")
	h.policy.deny["network-firewall:AssociateFirewallPolicy "+other] = true
	expect(t, h.nf("AssociateFirewallPolicy", map[string]any{"FirewallName": "fw", "FirewallPolicyArn": other}), 403, "AccessDeniedException")
	fw := h.describeFirewall("fw").body["Firewall"].(map[string]any)
	if fw["FirewallPolicyArn"] != policy || fw["DeleteProtection"] != false || len(fw["SubnetMappings"].([]any)) != 1 {
		t.Fatalf("denied requests changed the firewall: %v", fw)
	}
}

// The service authorization reference lists AssociateFirewallPolicy and
// TagResource among the actions CreateFirewall is authorized as.
func TestNetworkFirewallCreateChecksDependentActions(t *testing.T) {
	h := newNFHarness(t)
	policy := h.policyARN("us-east-1", "edge")
	arn := "arn:aws:network-firewall:us-east-1:000000000000:firewall/fw"
	tagged := nfFirewallInput("fw", policy, map[string]any{"Tags": []any{map[string]any{"Key": "team", "Value": "edge"}}})

	// Explicit deny of the dependent actions refuses the create.
	h.policy.deny["network-firewall:AssociateFirewallPolicy "+policy] = true
	expect(t, h.nf("CreateFirewall", nfFirewallInput("fw", policy, nil)), 403, "AccessDeniedException")
	delete(h.policy.deny, "network-firewall:AssociateFirewallPolicy "+policy)
	h.policy.deny["network-firewall:TagResource "+arn] = true
	expect(t, h.nf("CreateFirewall", tagged), 403, "AccessDeniedException")
	if h.firewallRows() != 0 {
		t.Fatal("a create denied a dependent action stored a firewall")
	}
	// Without tags, TagResource is not needed.
	h.policy.calls = nil
	expect(t, h.nf("CreateFirewall", nfFirewallInput("fw", policy, nil)), 200, "")
	for _, call := range h.policy.calls {
		if strings.Contains(call, ":TagResource ") {
			t.Fatalf("an untagged create checked TagResource: %v", h.policy.calls)
		}
	}
	delete(h.policy.deny, "network-firewall:TagResource "+arn)

	// Implicit deny of either dependent action refuses too.
	for _, action := range []string{"network-firewall:AssociateFirewallPolicy", "network-firewall:TagResource"} {
		h.engine.cfg.Authorize = func(_ context.Context, _, requested, _ string) (string, error) {
			if requested == action {
				return "implicit-deny", nil
			}
			return "allowed", nil
		}
		expect(t, h.nf("CreateFirewall", nfFirewallInput("other", policy, map[string]any{"Tags": tagged["Tags"]})), 403, "AccessDeniedException")
	}
	h.engine.cfg.Authorize = h.policy.authorize
	if h.firewallRows() != 1 {
		t.Fatal("an implicitly denied create stored a firewall")
	}

	// Allowed, the tagged create checks TagResource on the new firewall.
	h.policy.calls = nil
	expect(t, h.nf("CreateFirewall", nfFirewallInput("other", policy, map[string]any{"Tags": tagged["Tags"]})), 200, "")
	otherARN := "arn:aws:network-firewall:us-east-1:000000000000:firewall/other"
	if want := "simulator-admin network-firewall:TagResource " + otherARN; h.policy.calls[len(h.policy.calls)-1] != want {
		t.Fatalf("calls %v, want last %s", h.policy.calls, want)
	}
}

// The Developer Guide reserves the aws: tag prefix; the pinned TagKey
// pattern does not exclude it.
func TestNetworkFirewallRefusesReservedTagKeys(t *testing.T) {
	h := newNFHarness(t)
	policy := h.policyARN("us-east-1", "edge")
	for _, key := range []string{"aws:x", "AWS:x", "Aws:cost"} {
		tags := []any{map[string]any{"Key": "team", "Value": "edge"}, map[string]any{"Key": key, "Value": "v"}}
		expect(t, h.nf("CreateFirewall", nfFirewallInput("fw", policy, map[string]any{"Tags": tags})), 400, "InvalidRequestException")
		expect(t, h.nf("CreateFirewallPolicy", map[string]any{"FirewallPolicyName": "p-" + key[4:], "FirewallPolicy": nfPolicyBody(nil), "Tags": tags}), 400, "InvalidRequestException")
		expect(t, h.nf("CreateRuleGroup", map[string]any{"RuleGroupName": "g", "Type": "STATEFUL", "Capacity": 1, "Tags": tags, "RuleGroup": map[string]any{
			"RulesSource": map[string]any{"RulesString": "pass ip any any -> any any (sid:1;)"}}}), 400, "InvalidRequestException")
		expect(t, h.nf("CreateTLSInspectionConfiguration", map[string]any{"TLSInspectionConfigurationName": "t", "Tags": tags,
			"TLSInspectionConfiguration": map[string]any{"ServerCertificateConfigurations": []any{}}}), 400, "InvalidRequestException")
	}
	if h.firewallRows() != 0 {
		t.Fatal("a reserved tag key stored a firewall")
	}
	var others int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='network-firewall' AND kind<>'firewall'").Scan(&others); err != nil || others != 1 {
		t.Fatalf("reserved tag keys stored resources: %d %v", others, err)
	}

	expect(t, h.nf("CreateFirewall", nfFirewallInput("fw", policy, map[string]any{"Tags": []any{map[string]any{"Key": "awsome", "Value": "v"}}})), 200, "")
	arn := "arn:aws:network-firewall:us-east-1:000000000000:firewall/fw"
	for _, resource := range []string{arn, policy} {
		expect(t, h.nf("TagResource", map[string]any{"ResourceArn": resource, "Tags": []any{map[string]any{"Key": "AWS:z", "Value": "v"}}}), 400, "InvalidRequestException")
		listed := h.nf("ListTagsForResource", map[string]any{"ResourceArn": resource})
		expect(t, listed, 200, "")
		for _, tag := range listed.body["Tags"].([]any) {
			if strings.HasPrefix(strings.ToLower(str(tag.(map[string]any)["Key"])), "aws:") {
				t.Fatalf("a reserved tag key was stored on %s: %v", resource, listed.body)
			}
		}
	}
	expect(t, h.nf("TagResource", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "env", "Value": "lab"}}}), 200, "")
}

// Firewall policies, rule groups and TLS inspection configurations check
// TagResource on the new resource when the create carries tags.
func TestNetworkFirewallConfigurationCreatesCheckTagResource(t *testing.T) {
	h := newNFHarness(t)
	tags := []any{map[string]any{"Key": "team", "Value": "edge"}}
	h.policy.deny["network-firewall:TagResource"] = true
	expect(t, h.nf("CreateFirewallPolicy", map[string]any{"FirewallPolicyName": "p", "FirewallPolicy": nfPolicyBody(nil), "Tags": tags}), 403, "AccessDeniedException")
	expect(t, h.nf("CreateRuleGroup", map[string]any{"RuleGroupName": "g", "Type": "STATEFUL", "Capacity": 1, "Tags": tags, "RuleGroup": map[string]any{
		"RulesSource": map[string]any{"RulesString": "pass ip any any -> any any (sid:1;)"}}}), 403, "AccessDeniedException")
	expect(t, h.nf("CreateTLSInspectionConfiguration", map[string]any{"TLSInspectionConfigurationName": "t", "Tags": tags,
		"TLSInspectionConfiguration": map[string]any{"ServerCertificateConfigurations": []any{}}}), 403, "AccessDeniedException")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='network-firewall'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("denied tagged creates stored %d resources (%v)", n, err)
	}
	// Untagged creates do not need TagResource.
	expect(t, h.nf("CreateFirewallPolicy", map[string]any{"FirewallPolicyName": "p", "FirewallPolicy": nfPolicyBody(nil)}), 200, "")
	delete(h.policy.deny, "network-firewall:TagResource")
	expect(t, h.nf("CreateFirewallPolicy", map[string]any{"FirewallPolicyName": "q", "FirewallPolicy": nfPolicyBody(nil), "Tags": tags}), 200, "")
}

func TestNetworkFirewallStateSurvivesRestart(t *testing.T) {
	h := newNFHarness(t)
	policy := h.policyARN("us-east-1", "edge")
	created := h.nf("CreateFirewall", nfFirewallInput("fw", policy, map[string]any{"Description": "kept"}))
	expect(t, created, 200, "")
	token := h.describeFirewall("fw").body["UpdateToken"]
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{networkFirewall})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	described := h.describeFirewall("fw")
	expect(t, described, 200, "")
	if described.body["UpdateToken"] != token || described.body["Firewall"].(map[string]any)["Description"] != "kept" ||
		described.body["Firewall"].(map[string]any)["FirewallId"] != created.body["Firewall"].(map[string]any)["FirewallId"] {
		t.Fatalf("after restart %v", described.body)
	}
	expect(t, h.nf("UpdateFirewallDescription", map[string]any{"FirewallName": "fw", "UpdateToken": token, "Description": "after"}), 200, "")
}

// A firewall policy stored by the previous release (before firewalls
// existed) still loads, reports no association and can be used.
func TestNetworkFirewallPreviousReleasePolicyRow(t *testing.T) {
	h := newNFHarness(t)
	// Identifiers are generated at run time, in the form the previous release wrote.
	id, _ := newID("uuid", "")
	token, _ := newID("uuid", "")
	document := `{"Arn":"arn:aws:network-firewall:us-east-1:000000000000:firewall-policy/legacy","FirewallPolicy":{"StatelessDefaultActions":["aws:forward_to_sfe"],"StatelessFragmentDefaultActions":["aws:drop"]},` +
		`"FirewallPolicyArn":"arn:aws:network-firewall:us-east-1:000000000000:firewall-policy/legacy","FirewallPolicyId":"` + id + `","FirewallPolicyName":"legacy",` +
		`"FirewallPolicyStatus":"ACTIVE","LastModifiedTime":"2026-11-01T00:00:00Z","Name":"legacy","NumberOfAssociations":0,"UpdateToken":"` + token + `"}`
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		VALUES('network-firewall','us-east-1','firewallPolicy','','`+id+`','legacy',
		'arn:aws:network-firewall:us-east-1:000000000000:firewall-policy/legacy','`+document+`','{}',
		(SELECT next FROM aws_catalog_sequence WHERE id=1),1)`)
	inject(t, h.db, `UPDATE aws_catalog_sequence SET next=next+1 WHERE id=1`)
	legacy := "arn:aws:network-firewall:us-east-1:000000000000:firewall-policy/legacy"
	expect(t, h.nf("CreateFirewall", nfFirewallInput("fw", legacy, nil)), 200, "")
	r := h.nf("DescribeFirewallPolicy", map[string]any{"FirewallPolicyArn": legacy})
	expect(t, r, 200, "")
	if fmt.Sprint(r.body["FirewallPolicyResponse"].(map[string]any)["NumberOfAssociations"]) != "1" {
		t.Fatalf("legacy %v", r.body)
	}
	updated := h.nf("UpdateFirewallPolicy", map[string]any{"FirewallPolicyArn": legacy, "UpdateToken": token, "FirewallPolicy": nfPolicyBody(nil)})
	expect(t, updated, 200, "")
	if fmt.Sprint(updated.body["FirewallPolicyResponse"].(map[string]any)["NumberOfAssociations"]) != "1" {
		t.Fatalf("update reports %v", updated.body)
	}
}

func TestNetworkFirewallConcurrentUpdatesNeverFail(t *testing.T) {
	h := newNFHarness(t)
	policy := h.policyARN("us-east-1", "edge")
	expect(t, h.nf("CreateFirewall", nfFirewallInput("fw", policy, map[string]any{"SubnetChangeProtection": false})), 200, "")
	var wg sync.WaitGroup
	statuses := make(chan int, 40)
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			statuses <- h.nf("UpdateFirewallDescription", map[string]any{"FirewallName": "fw", "Description": fmt.Sprint(i)}).status
		}(i)
		go func(i int) {
			defer wg.Done()
			statuses <- h.nf("AssociateSubnets", map[string]any{"FirewallName": "fw", "SubnetMappings": []any{map[string]any{"SubnetId": fmt.Sprintf("subnet-%02x", i+16)}}}).status
		}(i)
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status != 200 {
			t.Fatalf("a concurrent update answered %d", status)
		}
	}
	if n := len(h.describeFirewall("fw").body["Firewall"].(map[string]any)["SubnetMappings"].([]any)); n != 21 {
		t.Fatalf("subnets %d", n)
	}
}

func TestNetworkFirewallUnboundOperationsAnswer501(t *testing.T) {
	h := newNFHarness(t)
	for _, op := range []string{"DescribeFirewallMetadata", "UpdateFirewallEncryptionConfiguration", "UpdateFirewallAnalysisSettings", "AssociateAvailabilityZones",
		"StartFlowCapture", "StartAnalysisReport", "CreateVpcEndpointAssociation", "UpdateLoggingConfiguration", "DescribeLoggingConfiguration"} {
		expect(t, h.nf(op, map[string]any{}), 501, "UnknownOperationException")
	}
}
