package aws

import (
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func ec2Has(t *testing.T, answer string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(answer, part) {
			t.Fatalf("no %s in %s", part, answer)
		}
	}
}

// A VPN is configured from the customer gateway to the VPC route, its tunnels
// stay DOWN with a reason, no key is shown, and what is in use stays.
func TestSiteToSiteVPNIsConfigurationWithTunnelsDown(t *testing.T) {
	_, call := ec2CatalogGateway(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:AttachVpnGateway","Resource":"arn:aws:ec2:us-east-1:000000000000:vpn-gateway/*"}]}`)
	const admin = core.Administrator
	id := func(member, action string, pairs ...string) string {
		t.Helper()
		return ec2Element(t, call(admin, 200, action, pairs...), member)
	}
	vpc := id("vpcId", "CreateVpc", "CidrBlock", "10.0.0.0/16")
	table := id("routeTableId", "CreateRouteTable", "VpcId", vpc)
	device := []string{"Type", "ipsec.1", "IpAddress", "203.0.113.10", "BgpAsn", "65010"}
	customer := id("customerGatewayId", "CreateCustomerGateway", device...)
	if again := id("customerGatewayId", "CreateCustomerGateway", device...); again != customer {
		t.Fatal("an identical request made a second customer gateway", again)
	}
	same := id("customerGatewayId", "CreateCustomerGateway", "Type", "ipsec.1", "IpAddress", "203.0.113.11", "BgpAsn", "64512")
	gateway := id("vpnGatewayId", "CreateVpnGateway", "Type", "ipsec.1")
	between := func(customer string, more ...string) []string {
		return append([]string{"Type", "ipsec.1", "CustomerGatewayId", customer, "VpnGatewayId", gateway}, more...)
	}

	route := []string{"RouteTableId", table, "DestinationCidrBlock", "192.168.0.0/16", "GatewayId", gateway}
	ec2Has(t, call(admin, 400, "CreateRoute", route...), "belong to different networks")
	ec2Has(t, call(admin, 400, "EnableVgwRoutePropagation", "RouteTableId", table, "GatewayId", gateway), "<Code>Gateway.NotAttached</Code>")
	attach := []string{"VpnGatewayId", gateway, "VpcId", vpc}
	ec2Has(t, call("builder", 403, "AttachVpnGateway", attach...), "<Code>UnauthorizedOperation</Code>") // allowed on the gateway, not on the VPC
	ec2Has(t, call(admin, 200, "AttachVpnGateway", attach...), "<attachment><state>attached</state><vpcId>"+vpc+"</vpcId></attachment>")
	second := id("vpnGatewayId", "CreateVpnGateway", "Type", "ipsec.1")
	ec2Has(t, call(admin, 400, "AttachVpnGateway", "VpnGatewayId", second, "VpcId", vpc), "<Code>InvalidVpcState</Code>")

	ec2Has(t, call(admin, 400, "CreateVpnConnection", between(same)...), "<Code>AsnConflict</Code>")
	secret := "Options.TunnelOptions.1.PreSharedKey"
	if refused := call(admin, 400, "CreateVpnConnection", between(customer, secret, "not.a.real.key")...); strings.Contains(refused, "not.a.real.key") {
		t.Fatal("the refusal repeats the key", refused)
	}
	made := call(admin, 200, "CreateVpnConnection", between(customer, "Options.StaticRoutesOnly", "true")...)
	ec2Has(t, made, "<state>available</state>", "<status>DOWN</status><statusMessage>The simulator negotiates no IPsec tunnel", "<staticRoutesOnly>true</staticRoutesOnly>")
	if strings.Count(made, "<status>DOWN</status>") != 2 || strings.Contains(made, "onfiguration>") || strings.Contains(made, "reSharedKey") {
		t.Fatal("tunnels or keys", made)
	}
	connection := ec2Element(t, made, "vpnConnectionId")
	if again := id("vpnConnectionId", "CreateVpnConnection", between(customer, "Options.StaticRoutesOnly", "true")...); again != connection {
		t.Fatal("an identical request made a second connection", again)
	}
	ec2Has(t, call(admin, 400, "CreateVpnConnection", between(customer)...), "<Code>InvalidOption.Conflict</Code>")
	static := []string{"VpnConnectionId", connection, "DestinationCidrBlock", "192.168.0.0/16"}
	call(admin, 200, "CreateVpnConnectionRoute", static...)
	ec2Has(t, call(admin, 200, "DescribeVpnConnections", "Filter.1.Name", "route.destination-cidr-block", "Filter.1.Value.1", "192.168.*"), connection, "<source>Static</source>")
	call(admin, 200, "DeleteVpnConnectionRoute", static...)
	ec2Has(t, call(admin, 400, "DeleteVpnConnectionRoute", static...), "<Code>InvalidRoute.NotFound</Code>")

	call(admin, 200, "CreateRoute", route...)
	call(admin, 200, "EnableVgwRoutePropagation", "RouteTableId", table, "GatewayId", gateway)
	ec2Has(t, call(admin, 400, "CreateRoute", route...), "<Code>RouteAlreadyExists</Code>")
	inside := append([]string{}, route...)
	inside[3] = "10.0.1.0/24"
	ec2Has(t, call(admin, 400, "CreateRoute", inside...), "<Code>InvalidParameterValue</Code>")
	stored := "<destinationCidrBlock>192.168.0.0/16</destinationCidrBlock><gatewayId>" + gateway + "</gatewayId><origin>CreateRoute</origin><state>"
	ec2Has(t, call(admin, 200, "DescribeRouteTables", "RouteTableId.1", table), stored+"active", "<propagatingVgwSet><item><gatewayId>"+gateway+"</gatewayId></item></propagatingVgwSet>")

	ec2Has(t, call(admin, 400, "DeleteVpc", "VpcId", vpc), "<Code>DependencyViolation</Code>")
	ec2Has(t, call(admin, 400, "DeleteVpnGateway", "VpnGatewayId", gateway), "<Code>IncorrectState</Code>")
	call(admin, 200, "DetachVpnGateway", attach...)
	ec2Has(t, call(admin, 200, "DescribeRouteTables", "RouteTableId.1", table), stored+"blackhole", "<propagatingVgwSet></propagatingVgwSet>")
	ec2Has(t, call(admin, 400, "DeleteCustomerGateway", "CustomerGatewayId", customer), "<Code>IncorrectState</Code>")
	call(admin, 200, "DeleteVpnConnection", "VpnConnectionId", connection)
	call(admin, 200, "DeleteCustomerGateway", "CustomerGatewayId", customer)
	call(admin, 200, "DeleteVpnGateway", "VpnGatewayId", gateway)
	call(admin, 200, "DeleteRouteTable", "RouteTableId", table)
	call(admin, 200, "DeleteVpc", "VpcId", vpc)
}
