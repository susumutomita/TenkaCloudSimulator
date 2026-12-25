package aws

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Two VPCs reach each other only while both route tables on the way carry the
// address: the VPC's and the transit gateway's.
func TestTransitGatewayRoutesBetweenVPCs(t *testing.T) {
	gateway, call := ec2CatalogGateway(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:CreateTransitGatewayVpcAttachment",
		"Resource":["arn:aws:ec2:*:*:transit-gateway/*","arn:aws:ec2:*:*:transit-gateway-attachment/*","arn:aws:ec2:*:*:vpc/*"]},{"Effect":"Allow","Action":"ec2:Describe*","Resource":"*"}]}`)
	const admin = core.Administrator
	id := func(member, action string, pairs ...string) string {
		t.Helper()
		return ec2Element(t, call(admin, 200, action, pairs...), member)
	}
	network := func(cidr, block string) (vpc, subnet string) {
		vpc = id("vpcId", "CreateVpc", "CidrBlock", cidr)
		return vpc, id("subnetId", "CreateSubnet", "VpcId", vpc, "CidrBlock", block, "AvailabilityZone", "us-east-1a")
	}
	here, from := network("10.1.0.0/16", "10.1.0.0/24")
	there, to := network("10.2.0.0/16", "10.2.0.0/24")
	call(admin, 200, "AssociateVpcCidrBlock", "VpcId", here, "AmazonProvidedIpv6CidrBlock", "true") // no IPv4 answer reads its local route
	decide := func(principal string, status int, parts ...string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/_ec2/route?"+url.Values{"subnet": {from}, "destination": {"10.2.0.9"}}.Encode(), nil)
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

	made := call(admin, 200, "CreateTransitGateway", "TagSpecification.1.ResourceType", "transit-gateway", "TagSpecification.1.Tag.1.Key", "Name", "TagSpecification.1.Tag.1.Value", "hub")
	ec2Has(t, made, "<amazonSideAsn>64512</amazonSideAsn>", "<value>hub</value>", ":transit-gateway/tgw-")
	hub, table := ec2Element(t, made, "transitGatewayId"), ec2Element(t, made, "associationDefaultRouteTableId")
	first := []string{"TransitGatewayId", hub, "VpcId", here, "SubnetIds.1", from}
	call("builder", 403, "CreateTransitGatewayVpcAttachment", first...) // not allowed on the subnet
	a := id("transitGatewayAttachmentId", "CreateTransitGatewayVpcAttachment", first...)
	ec2Has(t, call(admin, 400, "CreateTransitGatewayVpcAttachment", first...), "<Code>DuplicateTransitGatewayAttachment</Code>")
	attach := func(gateway, vpc, subnet string) string {
		t.Helper()
		return id("transitGatewayAttachmentId", "CreateTransitGatewayVpcAttachment", "TransitGatewayId", gateway, "VpcId", vpc, "SubnetIds.1", subnet)
	}
	b := attach(hub, there, to)
	ec2Has(t, call(admin, 400, "ModifyTransitGatewayVpcAttachment", "TransitGatewayAttachmentId", b, "Options.Ipv6Support", "enable"), "<Code>UnsupportedOperation</Code>", "Ipv6Support")
	ec2Has(t, call(admin, 200, "DescribeTransitGatewayAttachments", "Filter.1.Name", "resource-id", "Filter.1.Value.1", there), b, "<association><state>associated</state>")

	routes := id("routeTableId", "CreateRouteTable", "VpcId", here)
	call(admin, 200, "AssociateRouteTable", "RouteTableId", routes, "SubnetId", from)
	decide(admin, 200, `"result":"NONE"`, "No route of "+routes)
	toHub := []string{"RouteTableId", routes, "DestinationCidrBlock", "10.0.0.0/8", "TransitGatewayId", hub}
	call(admin, 200, "CreateRoute", toHub...)
	ec2Has(t, call(admin, 200, "DescribeRouteTables", "RouteTableId.1", routes), "<transitGatewayId>"+hub+"</transitGatewayId><origin>CreateRoute</origin><state>active</state>")
	decide(admin, 200, `"result":"REACHED"`, `"destinationSubnet":"`+to+`"`, `"target":"`+b+`","state":"active"`, "no packet was sent")
	decide("builder", 403) // may describe, but not search the transit gateway route table

	// Through a third VPC, whose attachment covers another zone than the source:
	// the address goes on from the zone where it came out.
	middle, zoneA := network("10.3.0.0/16", "10.3.0.0/24")
	zoneB := id("subnetId", "CreateSubnet", "VpcId", middle, "CidrBlock", "10.3.1.0/24", "AvailabilityZone", "us-east-1b")
	m, onward := attach(hub, middle, zoneB), id("transitGatewayRouteTableId", "CreateTransitGatewayRouteTable", "TransitGatewayId", hub)
	call(admin, 200, "DisassociateTransitGatewayRouteTable", "TransitGatewayRouteTableId", table, "TransitGatewayAttachmentId", m)
	call(admin, 200, "AssociateTransitGatewayRouteTable", "TransitGatewayRouteTableId", onward, "TransitGatewayAttachmentId", m)
	detour := []string{"TransitGatewayRouteTableId", table, "DestinationCidrBlock", "10.2.0.0/16"}
	call(admin, 200, "CreateTransitGatewayRoute", append(detour, "TransitGatewayAttachmentId", m)...)
	call(admin, 200, "CreateTransitGatewayRoute", "TransitGatewayRouteTableId", onward, "DestinationCidrBlock", "10.2.0.0/16", "TransitGatewayAttachmentId", b)
	inside := id("routeTableId", "CreateRouteTable", "VpcId", middle)
	call(admin, 200, "AssociateRouteTable", "RouteTableId", inside, "SubnetId", zoneB)
	call(admin, 200, "CreateRoute", "RouteTableId", inside, "DestinationCidrBlock", "10.0.0.0/8", "TransitGatewayId", hub)
	decide(admin, 200, `"result":"REACHED"`, `"routeTable":"`+inside+`"`, `"routeTable":"`+onward+`"`)
	second := id("transitGatewayId", "CreateTransitGateway")
	extra := []string{m, attach(second, middle, zoneA), attach(second, there, to)}
	call(admin, 200, "CreateRoute", "RouteTableId", inside, "DestinationCidrBlock", "10.2.0.0/16", "TransitGatewayId", second)
	decide(admin, 200, `"result":"NONE"`, extra[1]+" has no subnet in us-east-1b")
	for _, attachment := range extra {
		call(admin, 200, "DeleteTransitGatewayVpcAttachment", "TransitGatewayAttachmentId", attachment)
	}
	call(admin, 200, "DeleteTransitGatewayRoute", detour...)

	search := func(name, value string, parts ...string) string {
		t.Helper()
		answer := call(admin, 200, "SearchTransitGatewayRoutes", "TransitGatewayRouteTableId", table, "Filter.1.Name", name, "Filter.1.Value.1", value)
		ec2Has(t, answer, parts...)
		return answer
	}
	search("type", "propagated", "10.1.0.0/16", "10.2.0.0/16", "<additionalRoutesAvailable>false</additionalRoutesAvailable>")
	// No block of a VPC that overlaps the one attached first appears.
	twin, zone := network("10.2.0.0/16", "10.2.9.0/24")
	call(admin, 200, "AssociateVpcCidrBlock", "VpcId", twin, "CidrBlock", "10.4.0.0/16")
	late := attach(hub, twin, zone)
	if all := search("type", "propagated", "10.2.0.0/16"); strings.Contains(all, "10.4.0.0/16") || strings.Contains(all, late) {
		t.Fatal("a route to an overlapping VPC", all)
	}
	call(admin, 200, "DeleteTransitGatewayVpcAttachment", "TransitGatewayAttachmentId", late)
	drop := []string{"TransitGatewayRouteTableId", table, "DestinationCidrBlock", "10.2.0.0/24"}
	ec2Has(t, call(admin, 200, "CreateTransitGatewayRoute", append(drop, "Blackhole", "true")...), "<state>blackhole</state><type>static</type>")
	if best := search("route-search.longest-prefix-match", "10.2.0.9", "10.2.0.0/24"); strings.Contains(best, "10.2.0.0/16") {
		t.Fatal("not the longest prefix", best)
	}
	decide(admin, 200, `"result":"NONE"`, "is a blackhole")
	ec2Has(t, call(admin, 200, "DeleteTransitGatewayRoute", drop...), "<state>deleted</state>")

	link := []string{"TransitGatewayRouteTableId", table, "TransitGatewayAttachmentId", b}
	ec2Has(t, call(admin, 200, "GetTransitGatewayAttachmentPropagations", "TransitGatewayAttachmentId", b), table, "<state>enabled</state>")
	ec2Has(t, call(admin, 200, "DisableTransitGatewayRouteTablePropagation", link...), "<state>disabled</state>")
	if left := call(admin, 200, "GetTransitGatewayRouteTablePropagations", "TransitGatewayRouteTableId", table); !strings.Contains(left, a) || strings.Contains(left, b) {
		t.Fatal("propagations", left)
	}
	decide(admin, 200, `"result":"NONE"`, "No route of "+table)
	decide("builder", 403) // that a table has no route is what a search tells, too
	ec2Has(t, call(admin, 400, "DeleteTransitGatewayRouteTable", "TransitGatewayRouteTableId", table), "<Code>IncorrectState</Code>")
	ec2Has(t, call(admin, 400, "DeleteTransitGateway", "TransitGatewayId", hub), "<Code>IncorrectState</Code>")
	ec2Has(t, call(admin, 400, "DeleteSubnet", "SubnetId", to), "<Code>DependencyViolation</Code>")
	for _, attachment := range []string{a, b} {
		ec2Has(t, call(admin, 200, "DeleteTransitGatewayVpcAttachment", "TransitGatewayAttachmentId", attachment), "<state>deleted</state>")
	}
	ec2Has(t, call(admin, 200, "DescribeRouteTables", "RouteTableId.1", routes), "<state>blackhole</state>")
	call(admin, 200, "DeleteTransitGateway", "TransitGatewayId", hub)
	ec2Has(t, call(admin, 400, "GetTransitGatewayRouteTableAssociations", "TransitGatewayRouteTableId", table), "<Code>InvalidRouteTableID.NotFound</Code>")
	call(admin, 200, "DeleteSubnet", "SubnetId", to)
	call(admin, 200, "DeleteVpc", "VpcId", there)
}
