package catalog

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestNetworkFirewallEvaluatesStoredRules asks one connection after another of
// two stored policies, one in action order and one in strict order.
func TestNetworkFirewallEvaluatesStoredRules(t *testing.T) {
	h := newNFHarness(t)
	inject(t, h.db, `CREATE TABLE IF NOT EXISTS aws_ec2_network_resources(region TEXT NOT NULL,id TEXT NOT NULL,stack_id TEXT NOT NULL,kind TEXT NOT NULL,document TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>0),PRIMARY KEY(region,id))`, ec2CIDRSchema)
	inject(t, h.db, `INSERT INTO aws_ec2_network_resources VALUES('us-east-1','vpc-0a1b2c3d','native','AWS::EC2::VPC','{"Kind":"AWS::EC2::VPC","CIDR":"10.0.0.0/16"}',1)`)
	group := func(name, kind, order string, source map[string]any) string {
		body := map[string]any{"RulesSource": source}
		if order != "" {
			body["StatefulRuleOptions"] = map[string]any{"RuleOrder": order}
		}
		r := h.nf("CreateRuleGroup", map[string]any{"RuleGroupName": name, "Type": kind, "Capacity": 10, "RuleGroup": body})
		expect(t, r, 200, "")
		return str(r.body["RuleGroupResponse"].(map[string]any)["RuleGroupArn"])
	}
	domains := func(list, kind string, targets ...any) map[string]any {
		return map[string]any{"RulesSourceList": map[string]any{"GeneratedRulesType": list, "TargetTypes": []any{kind}, "Targets": targets}}
	}
	refs := func(arns ...string) (out []any) {
		for i, arn := range arns {
			out = append(out, map[string]any{"ResourceArn": arn, "Priority": 10 * (i + 1)})
		}
		return out
	}
	firewall := func(name string, policy map[string]any) string {
		created := h.nf("CreateFirewallPolicy", map[string]any{"FirewallPolicyName": name, "FirewallPolicy": nfPolicyBody(policy)})
		expect(t, created, 200, "")
		arn := str(created.body["FirewallPolicyResponse"].(map[string]any)["FirewallPolicyArn"])
		expect(t, h.nf("CreateFirewall", nfFirewallInput(name, arn, nil)), 200, "")
		return arn
	}
	ask := func(name, query string) reply {
		req := httptest.NewRequest("GET", nfwEvaluatePath+"?firewall="+name+"&"+query, nil)
		req.Header.Set("X-Simulator-Service", nfModel)
		return h.do(req)
	}
	stateless := func(priority int, action string, match map[string]any) any {
		return map[string]any{"Priority": priority, "RuleDefinition": map[string]any{"Actions": []any{action}, "MatchAttributes": match}}
	}
	address := func(cidr string) []any { return []any{map[string]any{"AddressDefinition": cidr}} }
	edge := group("edge", "STATELESS", "", map[string]any{"StatelessRulesAndCustomActions": map[string]any{"StatelessRules": []any{
		stateless(20, "aws:drop", map[string]any{"Destinations": address("198.51.100.0/24")}),
		stateless(10, "aws:pass", map[string]any{"Protocols": []any{17}, "Destinations": address("198.51.100.53/32"), "DestinationPorts": []any{map[string]any{"FromPort": 53, "ToPort": 53}}})}}})
	allow := group("allow", "STATEFUL", "", domains("ALLOWLIST", "TLS_SNI", ".example.com"))
	tuples := group("tuples", "STATEFUL", "", map[string]any{"StatefulRules": []any{map[string]any{"Action": "REJECT",
		"Header":      map[string]any{"Protocol": "TCP", "Source": "$HOME_NET", "SourcePort": "ANY", "Direction": "FORWARD", "Destination": "$EXTERNAL_NET", "DestinationPort": "[22,3389]"},
		"RuleOptions": []any{map[string]any{"Keyword": "sid", "Settings": []any{"22"}}}}}})
	watch := group("watch", "STATEFUL", "", map[string]any{"RulesString": "# seen, not stopped\nalert http $HOME_NET any -> any [80, 8080:8090] (msg:\"plain\"; flow:to_server; sid:80;)"})
	policy := firewall("action", map[string]any{"StatelessRuleGroupReferences": refs(edge), "StatefulRuleGroupReferences": refs(watch, tuples, allow)})

	block := group("block", "STATEFUL", "STRICT_ORDER", domains("DENYLIST", "TLS_SNI", "evil.test"))
	early := group("early", "STATEFUL", "STRICT_ORDER", map[string]any{"RulesString": `pass tcp $HOME_NET any -> any 443 (sid:1;)`})
	late := group("late", "STATEFUL", "STRICT_ORDER", map[string]any{"RulesString": `pass tcp $HOME_NET any -> any 8443 (flow:established, to_server; sid:2;)`})
	strict := map[string]any{"StatefulEngineOptions": map[string]any{"RuleOrder": "STRICT_ORDER"}, "StatefulDefaultActions": []any{"aws:drop_established", "aws:alert_established"}}
	strict["StatefulRuleGroupReferences"] = refs(block, early, late)
	firewall("strict", strict)
	// The first two rules are AWS's strict order example "Allow HTTP traffic to
	// specific domains only and deny all other IP traffic". The third would
	// pass a first packet, which the second takes.
	web := group("web", "STATEFUL", "STRICT_ORDER", map[string]any{"RulesString": `pass http $HOME_NET any -> $EXTERNAL_NET 80 (http.host; dotprefix; content:".example.com"; endswith; msg:"Allowed HTTP domain"; sid:892120; rev:1;)
pass tcp $HOME_NET any <> $EXTERNAL_NET 80 (flow:not_established; sid:892191; rev:1;)
pass tcp $HOME_NET any -> any 80 (sid:3;)`})
	firewall("web", map[string]any{"StatefulEngineOptions": strict["StatefulEngineOptions"], "StatefulDefaultActions": []any{"aws:drop_strict"}, "StatefulRuleGroupReferences": refs(web)})

	tcp := "protocol=tcp&source=10.0.0.5:50000&destination=203.0.113.10:"
	for _, c := range []struct{ firewall, query, verdict, rule string }{
		{"action", tcp + "443&sni=www.example.com", "PASS", "ALLOWLIST TLS_SNI .example.com"},
		{"action", tcp + "443&sni=example.com.evil.test", "DROP", "ALLOWLIST TLS_SNI matches no target"},
		{"action", tcp + "22", "REJECT", "sid 22"},
		{"action", tcp + "8085&host=EXAMPLE.org", "ALERT", "no stateful rule decides"},
		{"action", "protocol=tcp&source=192.0.2.1:50000&destination=203.0.113.10:22", "PASS", "no stateful rule decides"},
		{"action", "protocol=udp&source=10.0.0.5:5000&destination=198.51.100.53:54", "DROP", "priority 20"},
		// The pass rule without a flow keyword already takes the SYN, before
		// the deny list can see a name. The one for 8443 leaves the SYN alone.
		{"strict", tcp + "443&sni=evil.test", "PASS", "sid 1"},
		{"strict", tcp + "8443&sni=evil.test", "DROP", "DENYLIST TLS_SNI evil.test"},
		{"strict", tcp + "8443&sni=good.test", "PASS", "sid 2"},
		{"strict", tcp + "80&host=good.test", "DROP", "StatefulDefaultActions"},
		{"web", tcp + "80&host=www.example.com", "PASS", "sid 892120: Allowed HTTP domain"},
		{"web", tcp + "80&host=evil.test", "DROP", "StatefulDefaultActions"},
		{"strict", "protocol=icmp&source=10.0.0.5&destination=203.0.113.10", "DROP", "StatefulDefaultActions"},
	} {
		r := ask(c.firewall, c.query)
		expect(t, r, 200, "")
		if decided := r.body["decidedBy"].(map[string]any); r.body["verdict"] != c.verdict || !strings.HasSuffix(str(decided["rule"]), c.rule) || r.body["trafficMoved"] != false {
			t.Errorf("%s %s: %s", c.firewall, c.query, r.raw)
		}
	}
	// The stateless pass covers the query and not the answer, which the
	// stateful engine would then see alone.
	expect(t, ask("action", "protocol=udp&source=10.0.0.5:5000&destination=198.51.100.53:53"), 400, "UnsupportedOperationException")
	expect(t, ask("action", tcp+"443&sni=a.test&host=a.test"), 400, "InvalidRequestException")
	expect(t, h.nf("CreateFirewallPolicy", map[string]any{"FirewallPolicyName": "loose", "FirewallPolicy": nfPolicyBody(map[string]any{"StatefulDefaultActions": []any{"aws:drop_strict"}})}), 400, "InvalidRequestException")

	// A rule outside the grammar refuses the answer instead of not matching.
	// Only a packet that the stateless engine drops needs no stateful rule.
	token := h.nf("DescribeRuleGroup", map[string]any{"RuleGroupArn": watch}).body["UpdateToken"]
	expect(t, h.nf("UpdateRuleGroup", map[string]any{"RuleGroupArn": watch, "UpdateToken": token, "RuleGroup": map[string]any{"RulesSource": map[string]any{
		"RulesString": `drop tls any any -> any any (tls.sni; content:"x"; pcre:"/x$/"; sid:9;)`}}}), 200, "")
	if r := ask("action", tcp+"443&sni=www.example.com"); r.status != 400 || r.code() != "UnsupportedOperationException" || !strings.Contains(r.raw, "rule 1 of "+watch+" uses the keyword pcre") {
		t.Fatal(r.raw)
	}
	expect(t, ask("action", "protocol=tcp&source=10.0.0.5:5000&destination=198.51.100.9:443"), 200, "")
	for _, denied := range []string{"DescribeFirewall arn:aws:network-firewall:us-east-1:000000000000:firewall/action", "DescribeFirewallPolicy " + policy, "DescribeRuleGroup " + watch} {
		h.policy.deny["network-firewall:"+denied] = true
		expect(t, ask("action", tcp+"22"), 403, "AccessDeniedException")
		delete(h.policy.deny, "network-firewall:"+denied)
	}
}

// TestNetworkFirewallReadsASharedVariableOnce evaluates many rules that name
// one long variable. Reading it for each rule would need gigabytes.
func TestNetworkFirewallReadsASharedVariableOnce(t *testing.T) {
	wide, forward := nfwRuleGroup{}, []string{nfwForward}
	wide.RuleVariables.PortSets = map[string]nfwDefinition{"P": {[]string{strings.Repeat("1,", 32000) + "443"}}}
	wide.RulesSource.RulesString = strings.Repeat("drop tcp any any -> any !$P (sid:7;)\n", 3700)
	evaluation := nfwEvaluation{groups: map[string]nfwRuleGroup{"wide": wide}, policy: nfwPolicy{StatelessDefaultActions: forward, StatelessFragmentDefaultActions: forward, StatefulRuleGroupReferences: []nfwReference{{ResourceArn: "wide"}}}}
	packets, _ := nfwPackets(url.Values{"protocol": {"tcp"}, "source": {"10.0.0.5:5000"}, "destination": {"203.0.113.10:443"}})
	if allocations := testing.AllocsPerRun(1, func() {
		// The server answers to a client port that $P does not hold.
		if answer, err := evaluation.evaluate(packets); err != nil || answer.DecidedBy.Packet != packets[1].name || answer.Verdict != "DROP" {
			t.Error(answer.Verdict, err)
		}
	}); allocations > 300_000 {
		t.Errorf("%.0f allocations", allocations)
	}
}
