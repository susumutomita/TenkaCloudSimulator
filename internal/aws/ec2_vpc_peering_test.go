package aws

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A peering connection serves both VPCs only once the accepter agreed, never
// joins overlapping networks, and leaves blackhole routes when it goes.
func TestEC2VPCPeering(t *testing.T) {
	gateway, call := ec2CatalogGateway(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:AcceptVpcPeeringConnection","Resource":"arn:aws:ec2:*:*:vpc-peering-connection/*"}]}`)
	ok := func(action string, pairs ...string) string {
		t.Helper()
		return call(core.Administrator, 200, action, pairs...)
	}
	refused := func(code, action string, pairs ...string) {
		t.Helper()
		ec2Has(t, call(core.Administrator, 400, action, pairs...), "<Code>"+code+"</Code>")
	}
	network := func(cidr string) (string, string) {
		id := ec2Element(t, ok("CreateVpc", "CidrBlock", cidr), "vpcId")
		return id, ec2Element(t, ok("CreateSubnet", "VpcId", id, "CidrBlock", strings.Replace(cidr, "/16", "/24", 1)), "subnetId")
	}
	a, aSubnet := network("10.1.0.0/16")
	b, bSubnet := network("10.2.0.0/16")
	c, _ := network("10.1.0.0/16")
	request := func(from, to string) string {
		t.Helper()
		return ok("CreateVpcPeeringConnection", "VpcId", from, "PeerVpcId", to)
	}
	id := func(answer string) string { return ec2Element(t, answer, "vpcPeeringConnectionId") }

	refused("InvalidParameterValue", "CreateVpcPeeringConnection", "VpcId", a, "PeerVpcId", a)
	refused("UnsupportedOperation", "CreateVpcPeeringConnection", "VpcId", a, "PeerVpcId", b, "PeerRegion", "eu-west-1")
	failed := request(a, c)
	ec2Has(t, failed, "<code>failed</code>")
	refused("InvalidStateTransition", "AcceptVpcPeeringConnection", "VpcPeeringConnectionId", id(failed))
	pending := request(a, b)
	if ec2Has(t, pending, "<code>pending-acceptance</code>", "<expirationTime>"); strings.Contains(pending, "<cidrBlock>") {
		t.Fatal(pending)
	}
	pcx := id(pending)
	refused("VpcPeeringConnectionAlreadyExists", "CreateVpcPeeringConnection", "VpcId", b, "PeerVpcId", a)

	table := ec2Element(t, ok("CreateRouteTable", "VpcId", a), "routeTableId")
	ok("AssociateRouteTable", "RouteTableId", table, "SubnetId", aSubnet)
	route := []string{"RouteTableId", table, "DestinationCidrBlock", "10.2.0.0/16", "VpcPeeringConnectionId"}
	refused("InvalidVpcPeeringConnectionID.NotFound", "CreateRoute", append(route, id(failed))...)
	ok("CreateRoute", append(route, pcx)...)
	state := func(want string) {
		t.Helper()
		ec2Has(t, ok("DescribeRouteTables", "RouteTableId.1", table), "<vpcPeeringConnectionId>"+pcx+"</vpcPeeringConnectionId><origin>CreateRoute</origin><state>"+want+"</state>")
	}
	state("blackhole")
	call("builder", 403, "AcceptVpcPeeringConnection", "VpcPeeringConnectionId", pcx) // allowed on the connection, not on the VPC
	accepted := ok("AcceptVpcPeeringConnection", "VpcPeeringConnectionId", pcx)
	ec2Has(t, accepted, "<code>active</code>", "<cidrBlock>10.1.0.0/16</cidrBlock>", "<cidrBlock>10.2.0.0/16</cidrBlock>")
	state("active")
	refused("InvalidStateTransition", "RejectVpcPeeringConnection", "VpcPeeringConnectionId", pcx)
	ask := func(destination, want string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/_ec2/route?"+url.Values{"subnet": {aSubnet}, "destination": {destination}}.Encode(), nil)
		r.Header.Set("X-Simulator-Service", "ec2")
		r.Header.Set("X-Simulator-Region", "us-east-1")
		r.Header.Set("X-Simulator-Principal", core.Administrator)
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		ec2Has(t, w.Body.String(), want)
	}
	ask("10.2.0.9", `"destinationSubnet":"`+bSubnet+`"`)
	ask("10.2.9.9", `"result":"NONE"`)

	refused("InvalidVpc.Range", "AssociateVpcCidrBlock", "VpcId", a, "CidrBlock", "10.2.0.0/24")
	ok("AssociateVpcCidrBlock", "VpcId", b, "CidrBlock", "10.3.0.0/16")
	ec2Has(t, ok("DescribeVpcPeeringConnections", "Filter.1.Name", "accepter-vpc-info.cidr-block", "Filter.1.Value.1", "10.3.0.0/16"), pcx)

	// The blocks changed after the request.
	late := id(request(b, c))
	ok("AssociateVpcCidrBlock", "VpcId", c, "CidrBlock", "10.3.1.0/24")
	ec2Has(t, ok("AcceptVpcPeeringConnection", "VpcPeeringConnectionId", late), "<code>failed</code>")
	ec2Has(t, ok("DeleteVpcPeeringConnection", "VpcPeeringConnectionId", late), "<return>true</return>")
	refused("InvalidVpcPeeringConnectionID.NotFound", "DescribeVpcPeeringConnections", "VpcPeeringConnectionId.1", late)

	ok("DeleteSubnet", "SubnetId", bSubnet)
	ok("DeleteVpc", "VpcId", b)
	refused("InvalidVpcPeeringConnectionID.NotFound", "DescribeVpcPeeringConnections", "VpcPeeringConnectionId.1", pcx)
	state("blackhole")
}
