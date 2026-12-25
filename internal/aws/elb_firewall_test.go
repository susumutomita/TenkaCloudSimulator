package aws

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A request from the internet to a load balancer passes the firewall that the
// route tables of the internet gateway and of the load balancer's subnets name,
// in both Availability Zones, and arrives only when the policy lets it.
func TestNetworkFirewallFiltersRequestsToALoadBalancer(t *testing.T) {
	h := newELBHarness(t)
	h.gateway.Stacks = h.network.stacks
	call := ec2CatalogCaller(t, h.gateway)
	logs, err := NewCloudWatchLogsStore(h.store.Database())
	if err != nil {
		t.Fatal(err)
	}
	engine, err := catalog.New(h.store.Database(), catalog.Config{Regions: Regions, Account: "000000000000", DefaultPrincipal: core.Administrator, Authorize: h.gateway.Identities.DecisionContext,
		EC2RouteTables: LocalEC2RouteTables, EC2: EC2Network(func() *Gateway { return h.gateway }), FirewallLog: LocalFirewallLog(nil, logs)},
		slices.DeleteFunc(catalog.Services(), func(s *catalog.Service) bool { return s.Model != "ec2" && s.Model != "network-firewall" }))
	if err != nil {
		t.Fatal(err)
	}
	h.gateway.Catalog, h.gateway.CatalogOwns = engine, engine.Owns
	caller := ""
	nf := func(status int, operation, input string) string {
		t.Helper()
		r := httptest.NewRequest("POST", "http://127.0.0.1/", strings.NewReader(input))
		r.Header.Set("Content-Type", "application/x-amz-json-1.0")
		r.Header.Set("X-Amz-Target", "NetworkFirewall_20201112."+operation)
		r.Header.Set("X-Simulator-Region", "us-east-1")
		if caller != "" {
			r.Header.Set("X-Simulator-Principal", caller)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: want %d, got %d %s", operation, status, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	reach := func(status int, verdict, source, host string) {
		t.Helper()
		r := httptest.NewRequest("GET", "http://127.0.0.1/_elb/us-east-1/web/80/", nil)
		r.Header.Set(elbSourceHeader, source)
		r.Header.Set(elbHostHeader, host)
		w := httptest.NewRecorder()
		h.gateway.ServeHTTP(w, r)
		if got := w.Header().Get(elbFirewallHeader); w.Code != status || got != verdict || w.Header().Get(elbFirewallHeader+"-Log") != "" {
			t.Fatalf("want %d %q, got %d %q %s %v", status, verdict, w.Code, got, w.Body.String(), w.Header())
		}
	}
	const admin, visitor = core.Administrator, "198.51.100.9:50000"
	id := func(member, action string, pairs ...string) string {
		t.Helper()
		return ec2Element(t, call(admin, 200, action, pairs...), member)
	}
	h.ok("CreateListener", "LoadBalancerArn", h.loadBalancer("web").LoadBalancerArn, "Protocol", "HTTP", "Port", "80", "DefaultActions.member.1.Type", "fixed-response",
		"DefaultActions.member.1.FixedResponseConfig.StatusCode", "200", "DefaultActions.member.1.FixedResponseConfig.MessageBody", "hello")
	internet, vpc := id("internetGatewayId", "CreateInternetGateway"), h.network.vpc
	call(admin, 200, "AttachInternetGateway", "InternetGatewayId", internet, "VpcId", vpc)
	call(admin, 200, "AssociateVpcCidrBlock", "VpcId", vpc, "AmazonProvidedIpv6CidrBlock", "true") // its local routes are on no path below

	nf(200, "CreateRuleGroup", `{"RuleGroupName":"edge","Type":"STATEFUL","Capacity":9,"RuleGroup":{"StatefulRuleOptions":{"RuleOrder":"STRICT_ORDER"},"RulesSource":{"RulesString":"drop ip 203.0.113.0/24 any -> any any (msg:\"blocked client\"; sid:7; rev:2;)\ndrop http any any -> any any (http.host; content:\"bad.example.com\"; sid:8;)"}}}`)
	nf(200, "CreateFirewallPolicy", `{"FirewallPolicyName":"edge","FirewallPolicy":{"StatelessDefaultActions":["aws:forward_to_sfe"],"StatelessFragmentDefaultActions":["aws:drop"],"StatefulEngineOptions":{"RuleOrder":"STRICT_ORDER"},
		"StatefulRuleGroupReferences":[{"Priority":1,"ResourceArn":"arn:aws:network-firewall:us-east-1:000000000000:stateful-rulegroup/edge"}]}}`)
	first := id("subnetId", "CreateSubnet", "VpcId", vpc, "CidrBlock", "10.90.8.0/24", "AvailabilityZone", "us-east-1a")
	second := id("subnetId", "CreateSubnet", "VpcId", vpc, "CidrBlock", "10.90.9.0/24", "AvailabilityZone", "us-east-1b")
	nf(200, "CreateFirewall", `{"FirewallName":"edge","FirewallPolicyArn":"arn:aws:network-firewall:us-east-1:000000000000:firewall-policy/edge","VpcId":"`+vpc+`","SubnetMappings":[{"SubnetId":"`+first+`"},{"SubnetId":"`+second+`"}],"DeleteProtection":false}`)
	var described struct {
		FirewallStatus struct {
			Status     string
			SyncStates map[string]struct {
				Attachment struct{ EndpointId, Status string }
			}
		}
	}
	if err := json.Unmarshal([]byte(nf(200, "DescribeFirewall", `{"FirewallName":"edge"}`)), &described); err != nil || described.FirewallStatus.Status != "READY" || len(described.FirewallStatus.SyncStates) != 2 {
		t.Fatal(err, described)
	}
	reach(200, "", visitor, "www.example.com") // no route names the firewall
	ec2Has(t, call(admin, 400, "DeleteSubnet", "SubnetId", first), "<Code>DependencyViolation</Code>")

	table := func() string { t.Helper(); return id("routeTableId", "CreateRouteTable", "VpcId", vpc) }
	outside, edge, used := table(), table(), []string{}
	call(admin, 200, "CreateRoute", "RouteTableId", outside, "DestinationCidrBlock", "0.0.0.0/0", "GatewayId", internet)
	for i, subnet := range []string{h.network.a, h.network.b} {
		endpoint, own := described.FirewallStatus.SyncStates[[]string{"us-east-1a", "us-east-1b"}[i]].Attachment.EndpointId, table()
		used = append(used, id("associationId", "AssociateRouteTable", "RouteTableId", outside, "SubnetId", []string{first, second}[i]))
		call(admin, 200, "AssociateRouteTable", "RouteTableId", own, "SubnetId", subnet)
		call(admin, 200, "CreateRoute", "RouteTableId", own, "DestinationCidrBlock", "0.0.0.0/0", "VpcEndpointId", endpoint)
		call(admin, 400, "CreateRoute", "RouteTableId", edge, "DestinationCidrBlock", "10.90.1.0/25", "VpcEndpointId", endpoint) // not a whole subnet
		call(admin, 200, "CreateRoute", "RouteTableId", edge, "DestinationCidrBlock", []string{"10.90.1.0/24", "10.90.2.0/24"}[i], "VpcEndpointId", endpoint)
	}
	reach(501, "ASYMMETRIC 10.90.1.4:80", visitor, "www.example.com") // the way in avoids the firewall
	ec2Has(t, call(admin, 400, "AssociateRouteTable", "RouteTableId", outside, "GatewayId", internet), "<Code>InvalidParameterValue</Code>")
	policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:AssociateRouteTable","Resource":"arn:aws:ec2:*:*:route-table/*"}]}`))
	if err != nil || h.gateway.Identities.Set("builder", policy) != nil {
		t.Fatal(err)
	}
	call("builder", 403, "AssociateRouteTable", "RouteTableId", edge, "GatewayId", internet)
	association := id("associationId", "AssociateRouteTable", "RouteTableId", edge, "GatewayId", internet)
	ec2Has(t, call(admin, 200, "DescribeRouteTables", "RouteTableId.1", edge), association, "<gatewayId>"+internet+"</gatewayId>", "<gatewayId>vpce-", "<state>active</state>")

	if err := logs.CreateGroup(t.Context(), "us-east-1", "edge"); err != nil {
		t.Fatal(err)
	}
	logging := `{"FirewallName":"edge","LoggingConfiguration":{"LogDestinationConfigs":[{"LogType":"ALERT","LogDestinationType":"CloudWatchLogs","LogDestination":{"logGroup":"GROUP"}}]}}`
	policy, err = core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["network-firewall:*","logs:*LogDelivery","logs:ListLogDeliveries","logs:*ResourcePolic*"],"Resource":"*"}]}`))
	if err != nil || h.gateway.Identities.Set("firewalls", policy) != nil {
		t.Fatal(err)
	}
	caller = "firewalls" // lacks logs:DescribeLogGroups, so it learns nothing about a log group
	if existing, missing := nf(403, "UpdateLoggingConfiguration", strings.Replace(logging, "GROUP", "edge", 1)), nf(403, "UpdateLoggingConfiguration", strings.Replace(logging, "GROUP", "missing", 1)); existing != missing {
		t.Fatal(existing, missing)
	}
	nf(200, "UpdateLoggingConfiguration", `{"FirewallName":"edge"}`)
	caller = ""
	nf(400, "UpdateLoggingConfiguration", strings.Replace(logging, "GROUP", "missing", 1))
	nf(200, "UpdateLoggingConfiguration", strings.Replace(logging, "GROUP", "edge", 1))
	reach(200, "PASS 10.90.1.4:80", visitor, "www.example.com")
	reach(504, "DROP 10.90.1.4:80", visitor, "bad.example.com")
	reach(504, "DROP 10.90.1.4:80", "203.0.113.7:50000", "www.example.com")
	var alerts int
	var stream string
	if err := h.store.Database().QueryRow(`SELECT count(*), min(stream_name) FROM aws_logs_events WHERE group_name='edge' AND json_extract(message,'$.event.alert.action')='blocked'
		AND json_extract(message,'$.event.dest_ip') LIKE '10.90._.4' AND (json_extract(message,'$.event.alert.signature_id')=8 OR json_extract(message,'$.event.src_ip')='203.0.113.7')`).Scan(&alerts, &stream); err != nil || alerts != 4 || !strings.HasPrefix(stream, "/aws/network-firewall/alert/edge_") {
		t.Fatal("alerts of two requests in two zones", err, alerts, stream)
	}

	call(admin, 400, "DetachInternetGateway", "InternetGatewayId", internet, "VpcId", vpc)
	call(admin, 400, "DeleteRouteTable", "RouteTableId", edge)
	nf(200, "DeleteFirewall", `{"FirewallName":"edge"}`)
	reach(504, "UNREACHABLE 10.90.1.4:80", visitor, "www.example.com")
	ec2Has(t, call(admin, 200, "DescribeRouteTables", "RouteTableId.1", edge), "<state>blackhole</state>")
	call(admin, 200, "DisassociateRouteTable", "AssociationId", association)
	call(admin, 200, "DisassociateRouteTable", "AssociationId", used[0])
	call(admin, 200, "DeleteSubnet", "SubnetId", first)
}
