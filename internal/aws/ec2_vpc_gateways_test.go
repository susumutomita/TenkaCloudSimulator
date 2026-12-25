package aws

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A NAT gateway holds its interface and address for as long as it exists, a route
// can be replaced only as a whole, and a route outlives its target as blackhole.
func TestEC2RoutesToNATAndEgressOnlyGateways(t *testing.T) {
	gateway, call := ec2CatalogGateway(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:CreateNatGateway","Resource":["arn:aws:ec2:*:*:natgateway/*","arn:aws:ec2:*:*:subnet/*"]},
		{"Effect":"Allow","Action":["ec2:DescribeSubnets","ec2:DescribeRouteTables","ec2:DescribeTransitGatewayAttachments"],"Resource":"*"}]}`)
	ok := func(action string, pairs ...string) string {
		t.Helper()
		return call(core.Administrator, 200, action, pairs...)
	}
	refused := func(code, action string, pairs ...string) {
		t.Helper()
		ec2Has(t, call(core.Administrator, 400, action, pairs...), "<Code>"+code+"</Code>")
	}
	created := ok("CreateVpc", "CidrBlock", "10.0.0.0/16", "AmazonProvidedIpv6CidrBlock", "true")
	vpc, v6 := ec2Element(t, created, "vpcId"), ec2Element(t, created, "ipv6CidrBlock")
	subnet := ec2Element(t, ok("CreateSubnet", "VpcId", vpc, "CidrBlock", "10.0.0.0/24"), "subnetId")
	inner := ec2Element(t, ok("CreateSubnet", "VpcId", vpc, "CidrBlock", "10.0.1.0/24"), "subnetId")
	table := func(subnet string) string {
		id := ec2Element(t, ok("CreateRouteTable", "VpcId", vpc), "routeTableId")
		ok("AssociateRouteTable", "RouteTableId", id, "SubnetId", subnet)
		return id
	}
	outside, inside := table(subnet), table(inner)
	igw := ec2Element(t, ok("CreateInternetGateway"), "internetGatewayId")
	address := ec2Element(t, ok("AllocateAddress"), "allocationId")
	public := []string{"SubnetId", subnet, "AllocationId", address}

	refused("MissingParameter", "CreateNatGateway", "SubnetId", subnet)
	refused("InvalidParameterCombination", "CreateNatGateway", append(public, "ConnectivityType", "private")...)
	refused("Gateway.NotAttached", "CreateNatGateway", public...)
	if out := ok("DescribeNetworkInterfaces"); strings.Contains(out, "<networkInterfaceId>") {
		t.Fatal("a refused gateway left its interface", out)
	}
	ok("AttachInternetGateway", "InternetGatewayId", igw, "VpcId", vpc)
	call("builder", 403, "CreateNatGateway", public...) // allowed on the subnet, not on the address
	made := ok("CreateNatGateway", public...)
	nat, eni := ec2Element(t, made, "natGatewayId"), ec2Element(t, made, "networkInterfaceId")
	ec2Has(t, made, "<state>available</state>", "<publicIp>198.51.100.1</publicIp>", "<privateIp>10.0.0.4</privateIp>")
	refused("Resource.AlreadyAssociated", "CreateNatGateway", public...)
	refused("OperationNotPermitted", "DeleteNetworkInterface", "NetworkInterfaceId", eni)
	refused("DependencyViolation", "DeleteSubnet", "SubnetId", subnet)
	refused("DependencyViolation", "DetachInternetGateway", "InternetGatewayId", igw, "VpcId", vpc)
	ec2Has(t, ok("DescribeNatGateways", "Filter.1.Name", "vpc-id", "Filter.1.Value.1", vpc), nat)

	to := func(table, destination string, target ...string) []string {
		member := "DestinationCidrBlock"
		if strings.Contains(destination, ":") {
			member = "DestinationIpv6CidrBlock"
		}
		return append([]string{"RouteTableId", table, member, destination}, target...)
	}
	routes := func(table string, parts ...string) {
		t.Helper()
		ec2Has(t, ok("DescribeRouteTables", "RouteTableId.1", table), parts...)
	}
	ok("CreateRoute", to(outside, "0.0.0.0/0", "GatewayId", igw)...)
	refused("InvalidRoute.NotFound", "ReplaceRoute", to(inside, "0.0.0.0/0", "NatGatewayId", nat)...)
	ok("CreateRoute", to(inside, "0.0.0.0/0", "GatewayId", igw)...)
	refused("InvalidNatGatewayID.NotFound", "ReplaceRoute", to(inside, "0.0.0.0/0", "NatGatewayId", "nat-0123456789abcdef0")...)
	routes(inside, "<gatewayId>"+igw+"</gatewayId>") // the refused replacement kept the old target
	ok("ReplaceRoute", to(inside, "0.0.0.0/0", "NatGatewayId", nat)...)
	routes(inside, "<natGatewayId>"+nat+"</natGatewayId><origin>CreateRoute</origin><state>active</state>")
	ask := func(principal string, status int, parts ...string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/_ec2/route?"+url.Values{"subnet": {inner}, "destination": {"192.0.2.1"}}.Encode(), nil)
		r.Header.Set("X-Simulator-Service", "ec2")
		r.Header.Set("X-Simulator-Region", "us-east-1")
		r.Header.Set("X-Simulator-Principal", principal)
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatal(w.Code, w.Body.String())
		}
		ec2Has(t, w.Body.String(), parts...)
	}
	ask(core.Administrator, 200, `"result":"LEAVES"`, `"target":"`+nat+`"`, `"target":"`+igw+`"`)
	ask("builder", 403) // may not describe NAT gateways

	eigw := ec2Element(t, ok("CreateEgressOnlyInternetGateway", "VpcId", vpc), "egressOnlyInternetGatewayId")
	refused("Resource.AlreadyAssociated", "CreateEgressOnlyInternetGateway", "VpcId", vpc)
	refused("InvalidParameterValue", "CreateRoute", to(outside, "192.0.2.0/24", "EgressOnlyInternetGatewayId", eigw)...)
	refused("InvalidParameterValue", "CreateRoute", to(outside, "::/0", "NatGatewayId", nat)...)
	refused("InvalidParameterValue", "CreateRoute", to(outside, v6, "EgressOnlyInternetGatewayId", eigw)...)
	ok("CreateRoute", to(outside, "64:ff9b::/96", "NatGatewayId", nat)...)
	ok("CreateRoute", to(outside, "::/0", "GatewayId", igw)...)
	ok("ReplaceRoute", to(outside, "::/0", "EgressOnlyInternetGatewayId", eigw)...)
	refused("RouteAlreadyExists", "CreateRoute", to(outside, "::/0", "GatewayId", igw)...)
	routes(outside, "<destinationIpv6CidrBlock>::/0</destinationIpv6CidrBlock><egressOnlyInternetGatewayId>"+eigw+"</egressOnlyInternetGatewayId><origin>CreateRoute</origin><state>active</state>")

	ec2Has(t, ok("DeleteEgressOnlyInternetGateway", "EgressOnlyInternetGatewayId", eigw), "<returnCode>true</returnCode>")
	ec2Has(t, ok("DeleteNatGateway", "NatGatewayId", nat), nat)
	refused("NatGatewayNotFound", "DescribeNatGateways", "NatGatewayId.1", nat)
	refused("InvalidNetworkInterfaceID.NotFound", "DescribeNetworkInterfaces", "NetworkInterfaceId.1", eni)
	routes(outside, "</egressOnlyInternetGatewayId><origin>CreateRoute</origin><state>blackhole</state>")
	routes(inside, "</natGatewayId><origin>CreateRoute</origin><state>blackhole</state>")
	ok("DeleteRoute", to(outside, "::/0")...)
	refused("InvalidRoute.NotFound", "DeleteRoute", to(outside, "::/0")...)
	ok("ReleaseAddress", "AllocationId", address)
	private := ok("CreateNatGateway", "SubnetId", subnet, "ConnectivityType", "private", "PrivateIpAddress", "10.0.0.9")
	if ec2Has(t, private, "<privateIp>10.0.0.9</privateIp>"); strings.Contains(private, "<publicIp>") {
		t.Fatal(private)
	}
}
