package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The control plane of a dedicated connection with a private and a transit
// interface: nothing leaves the state that needs hardware, relations are kept,
// and each kind lives in its documented scope.
func TestDirectConnectInterfacesNeverLeaveThePreCircuitStates(t *testing.T) {
	h := newHarness(t, directConnect)
	call := func(op string, in map[string]any) map[string]any {
		t.Helper()
		r := h.json1("directconnect", op, in)
		expect(t, r, 200, "")
		return r.body
	}
	refuse := func(op string, in map[string]any, why string) {
		t.Helper()
		r := h.json1("directconnect", op, in)
		expect(t, r, 400, "DirectConnectClientException")
		if !strings.Contains(r.raw, why) {
			t.Fatalf("%s: refusal %s does not say %q", op, r.raw, why)
		}
	}
	first := func(body map[string]any, list string, count int) map[string]any {
		t.Helper()
		items := body[list].([]any)
		if len(items) != count {
			t.Fatalf("want %d %s, got %v", count, list, items)
		}
		return items[0].(map[string]any)
	}
	order := func(location string) string {
		connection := call("CreateConnection", map[string]any{"location": location, "bandwidth": "1Gbps", "connectionName": "c", "requestMACSec": false})
		if connection["connectionState"] != "requested" || connection["region"] != "us-east-1" {
			t.Fatalf("connection %v", connection)
		}
		return str(connection["connectionId"])
	}
	a, b := order("EqDC2"), order("EqSV5")
	refuse("CreateConnection", map[string]any{"location": "EqDC2", "bandwidth": "1Gbps", "connectionName": "c", "lagId": "dxlag-a"}, "lagId")
	gateway := str(call("CreateDirectConnectGateway", map[string]any{"directConnectGatewayName": "g"})["directConnectGateway"].(map[string]any)["directConnectGatewayId"])

	vif := func(member, connection string, vlan int, extra map[string]any) map[string]any {
		in := map[string]any{"virtualInterfaceName": "v", "vlan": vlan, "asnLong": 4200000001, "directConnectGatewayId": gateway}
		maps.Copy(in, extra)
		return map[string]any{"connectionId": connection, member: in}
	}
	const private, transit = "newPrivateVirtualInterface", "newTransitVirtualInterface"
	peers := map[string]any{"amazonAddress": "192.168.0.1/30", "customerAddress": "192.168.0.2/30", "tags": []any{map[string]any{"key": "team", "value": "net"}}}
	created := call("CreatePrivateVirtualInterface", vif(private, a, 101, peers))
	id := str(created["virtualInterfaceId"])
	if created["virtualInterfaceState"] != "pending" || created["location"] != "EqDC2" || created["amazonSideAsn"] != json.Number("64512") || created["asn"] != json.Number("0") ||
		first(created, "tags", 1)["key"] != "team" {
		t.Fatalf("interface %v", created)
	}
	for why, extra := range map[string]map[string]any{"already in use": nil, "BGP keys": {"authKey": "synthetic"}, "virtual private gateway": {"virtualGatewayId": "vgw-1"},
		"gateway missing": {"directConnectGatewayId": "missing"}, "must differ": {"asnLong": 64512, "vlan": 9}, "conflict with": {"vlan": 9, "amazonAddress": "192.168.0.2/29", "customerAddress": "192.168.0.3/29"}} {
		refuse("CreatePrivateVirtualInterface", vif(private, a, 101, extra), why)
	}
	call("CreateTransitVirtualInterface", vif(transit, b, 101, nil))

	// Moving an interface keeps VLAN IDs unique on the target connection.
	refuse("AssociateVirtualInterface", map[string]any{"virtualInterfaceId": id, "connectionId": b}, "already in use")
	c := order("EqLD5")
	if moved := call("AssociateVirtualInterface", map[string]any{"virtualInterfaceId": id, "connectionId": c}); moved["location"] != "EqLD5" {
		t.Fatalf("moved %v", moved)
	}
	if found := first(call("DescribeVirtualInterfaces", map[string]any{"connectionId": c}), "virtualInterfaces", 1); found["virtualInterfaceId"] != id {
		t.Fatalf("found %v", found)
	}
	call("DeleteConnection", map[string]any{"connectionId": a})
	refuse("DeleteConnection", map[string]any{"connectionId": c}, "still referenced")
	refuse("DeleteDirectConnectGateway", map[string]any{"directConnectGatewayId": gateway}, "still referenced")

	// The gateway and its attachments are visible from another Region; the
	// connections and interfaces, and their tags, are not.
	tokyo := func(op string, in map[string]any) reply { return h.jsonIn("ap-northeast-1", "directconnect", op, in) }
	first(tokyo("DescribeDirectConnectGateways", map[string]any{}).body, "directConnectGateways", 1)
	attached := first(tokyo("DescribeDirectConnectGatewayAttachments", map[string]any{"directConnectGatewayId": gateway}).body, "directConnectGatewayAttachments", 2)
	if attached["attachmentState"] != "attaching" || attached["attachmentType"] != "PrivateVirtualInterface" || attached["virtualInterfaceRegion"] != "us-east-1" {
		t.Fatalf("attachment %v", attached)
	}
	if left := tokyo("DescribeConnections", map[string]any{}).body["connections"].([]any); len(left) != 0 {
		t.Fatalf("connections of another Region %v", left)
	}
	tag := map[string]any{"resourceArn": "arn:aws:directconnect:us-east-1:000000000000:dxvif/" + id, "tags": []any{map[string]any{"key": "env", "value": "lab"}}}
	expect(t, tokyo("TagResource", tag), 400, "DirectConnectClientException")
	call("TagResource", tag)

	// AssociateVirtualInterface needs both resources of the reference.
	h.policy.deny["directconnect:AssociateVirtualInterface arn:aws:directconnect:us-east-1:000000000000:dxcon/"+b] = true
	expect(t, h.json1("directconnect", "AssociateVirtualInterface", map[string]any{"virtualInterfaceId": id, "connectionId": b}), 403, "AccessDeniedException")
	if gone := call("DeleteVirtualInterface", map[string]any{"virtualInterfaceId": id}); gone["virtualInterfaceState"] != "deleted" {
		t.Fatalf("deleted %v", gone)
	}
	call("DeleteConnection", map[string]any{"connectionId": c})
}

// An association joins one kind of EC2 gateway by the documented rules, never
// claims a path, and leaves with either side. A proposal makes one, too.
func TestDirectConnectGatewayAssociationsForwardNothing(t *testing.T) {
	h := newHarness(t, directConnect, ec2Networking)
	inject(t, h.db, `CREATE TABLE IF NOT EXISTS aws_ec2_network_resources(region TEXT NOT NULL,id TEXT NOT NULL,stack_id TEXT NOT NULL,kind TEXT NOT NULL,document TEXT NOT NULL,revision INTEGER NOT NULL,PRIMARY KEY(region,id))`)
	for id, more := range map[string]string{"vpc-a": `VPC","CIDR":"10.1.0.0/16`, "vpc-b": `VPC","CIDR":"10.1.128.0/17`, "vpc-c": `VPC","CIDR":"10.9.0.0/16`, "subnet-a": `Subnet","VPCID":"vpc-a","AvailabilityZone":"us-east-1a","CIDR":"10.1.0.0/24`} {
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_ec2_network_resources VALUES('us-east-1','%s','native','','{"StackID":"ec2:native","Kind":"AWS::EC2::%s"}',1)`, id, more))
	}
	ec2 := func(status int, action, member string, pairs ...string) string {
		t.Helper()
		form := url.Values{"Action": {action}, "Version": {"2016-11-15"}}
		for i := 0; i < len(pairs); i += 2 {
			form.Set(pairs[i], pairs[i+1])
		}
		request := httptest.NewRequest("POST", "/", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		sign(request, "ec2", "us-east-1")
		r := h.send(request)
		found := regexp.MustCompile("(?s)<" + member + ">(.*?)</" + member + ">").FindStringSubmatch(r.raw)
		if r.status != status || found == nil {
			t.Fatalf("%s: %d %s", action, r.status, r.raw)
		}
		return found[1]
	}
	call := func(op string, in map[string]any) map[string]any {
		t.Helper()
		r := h.json1("directconnect", op, in)
		expect(t, r, 200, "")
		for _, item := range r.body {
			if document, ok := item.(map[string]any); ok {
				return document
			}
		}
		return r.body
	}
	refuse := func(why, op string, in map[string]any) {
		t.Helper()
		r := h.json1("directconnect", op, in)
		expect(t, r, 400, "DirectConnectClientException")
		if !strings.Contains(r.raw, why) {
			t.Fatalf("%s: refusal %s does not say %q", op, r.raw, why)
		}
	}
	const create, propose, accept = "CreateDirectConnectGatewayAssociation", "CreateDirectConnectGatewayAssociationProposal", "AcceptDirectConnectGatewayAssociationProposal"
	gateway := func(asn int) string {
		return str(call("CreateDirectConnectGateway", map[string]any{"directConnectGatewayName": "g", "amazonSideAsn": asn})["directConnectGatewayId"])
	}
	prefix := func(cidr string) []any { return []any{map[string]any{"cidr": cidr}} }
	dx, other := gateway(64600), gateway(64512)
	pair := func(dx, id, cidr string) map[string]any {
		return map[string]any{"directConnectGatewayId": dx, "gatewayId": id, "addAllowedPrefixesToDirectConnectGateway": prefix(cidr)}
	}
	vpn := func() string { return ec2(200, "CreateVpnGateway", "vpnGatewayId", "Type", "ipsec.1") }
	a, b, hub := vpn(), vpn(), ec2(200, "CreateTransitGateway", "transitGatewayId")

	refuse("attached to a VPC", create, pair(dx, a, "10.1.0.0/16"))
	ec2(200, "AttachVpnGateway", "state", "VpnGatewayId", a, "VpcId", "vpc-a")
	ec2(200, "AttachVpnGateway", "state", "VpnGatewayId", b, "VpcId", "vpc-b")
	made := call(create, map[string]any{"directConnectGatewayId": dx, "virtualGatewayId": a})
	if made["associationState"] != "associating" || !strings.Contains(str(made["stateChangeError"]), "forwards nothing") || made["virtualGatewayRegion"] != "us-east-1" ||
		fmt.Sprint(made["allowedPrefixesToDirectConnectGateway"]) != "[map[cidr:10.1.0.0/16]]" {
		t.Fatalf("association %v", made)
	}
	refuse("already associated with the", create, pair(dx, a, "10.1.0.0/16"))
	refuse("another Direct Connect gateway", create, pair(other, a, "10.1.0.0/16"))
	refuse("overlap", create, pair(dx, b, "10.1.0.0/16"))
	refuse("either virtual private gateways or", create, pair(dx, hub, "10.0.0.0/8"))
	refuse("different ASNs", create, pair(other, hub, "10.0.0.0/8"))
	changed := call("UpdateDirectConnectGatewayAssociation", map[string]any{"associationId": made["associationId"], "addAllowedPrefixesToDirectConnectGateway": prefix("2001:DB8::/32"), "removeAllowedPrefixesToDirectConnectGateway": prefix("10.1.0.0/16")})
	if fmt.Sprint(changed["allowedPrefixesToDirectConnectGateway"]) != "[map[cidr:2001:db8::/32]]" {
		t.Fatalf("changed %v", changed)
	}
	refuse("still referenced", "DeleteDirectConnectGateway", map[string]any{"directConnectGatewayId": dx})
	refuse("cannot be tagged", "TagResource", map[string]any{"resourceArn": "arn:aws:directconnect::000000000000:dx-gateway/" + dx + "/association/" + str(made["associationId"]), "tags": []any{map[string]any{"key": "a"}}})
	ec2(200, "DetachVpnGateway", "requestId", "VpnGatewayId", a, "VpcId", "vpc-a")
	if left := call("DescribeDirectConnectGatewayAssociations", map[string]any{"directConnectGatewayId": dx}); len(left["directConnectGatewayAssociations"].([]any)) != 0 {
		t.Fatalf("a detached gateway stays associated: %v", left)
	}

	// Two VPCs that do not overlap stay apart when one gets another block.
	ec2(200, "AttachVpnGateway", "state", "VpnGatewayId", a, "VpcId", "vpc-c")
	for _, id := range []string{a, b} {
		call(create, map[string]any{"directConnectGatewayId": dx, "virtualGatewayId": id})
	}
	if why := ec2(400, "AssociateVpcCidrBlock", "Message", "VpcId", "vpc-c", "CidrBlock", "10.1.192.0/20"); !strings.Contains(why, "of "+b+" overlap") {
		t.Fatal(why)
	}
	ec2(200, "AssociateVpcCidrBlock", "associationId", "VpcId", "vpc-c", "CidrBlock", "10.1.0.0/17")
	ec2(200, "DetachVpnGateway", "requestId", "VpnGatewayId", a, "VpcId", "vpc-c")
	ec2(200, "AssociateVpcCidrBlock", "associationId", "VpcId", "vpc-c", "CidrBlock", "10.1.192.0/20")
	ec2(200, "DetachVpnGateway", "requestId", "VpnGatewayId", b, "VpcId", "vpc-b")

	// The transit gateway, by a proposal of this account.
	asked := pair(dx, hub, "10.0.0.0/8")
	asked["directConnectGatewayOwnerAccount"] = "111111111111"
	refuse("simulator account", propose, asked)
	asked["directConnectGatewayOwnerAccount"] = "000000000000"
	answer := map[string]any{"directConnectGatewayId": dx, "proposalId": call(propose, asked)["proposalId"], "associatedGatewayOwnerAccount": "000000000000"}
	h.policy.deny["directconnect:"+accept+" arn:aws:directconnect::000000000000:dx-gateway/"+dx] = true
	expect(t, h.json1("directconnect", accept, answer), 403, "AccessDeniedException")
	clear(h.policy.deny)
	joined := call(accept, answer)
	if joined["associationState"] != "associating" || fmt.Sprint(joined["allowedPrefixesToDirectConnectGateway"]) != "[map[cidr:10.0.0.0/8]]" {
		t.Fatalf("accepted %v", joined)
	}
	refuse("accepted", accept, answer)
	call("DeleteDirectConnectGatewayAssociation", map[string]any{"associationId": joined["associationId"]})

	// A proposal may leave the prefixes to the acceptance, which must send some.
	delete(asked, "addAllowedPrefixesToDirectConnectGateway")
	answer["proposalId"] = call(propose, asked)["proposalId"]
	refuse("at least one allowed prefix", accept, answer)
	answer["overrideAllowedPrefixesToDirectConnectGateway"] = prefix("10.0.0.0/8")
	joined = call(accept, answer)
	refuse("delete the association", "DeleteDirectConnectGatewayAssociationProposal", map[string]any{"proposalId": answer["proposalId"]})
	refuse("overlaps", create, pair(dx, ec2(200, "CreateTransitGateway", "transitGatewayId"), "10.9.0.0/16"))
	connection := call("CreateConnection", map[string]any{"location": "EqDC2", "bandwidth": "1Gbps", "connectionName": "c"})["connectionId"]
	refuse("no private virtual interface", "CreatePrivateVirtualInterface", map[string]any{"connectionId": connection, "newPrivateVirtualInterface": map[string]any{"virtualInterfaceName": "v", "vlan": 1, "asn": 65001, "directConnectGatewayId": dx}})

	// EC2 shows the attachment, which brings no route and no traffic.
	seen := ec2(200, "DescribeTransitGatewayAttachments", "transitGatewayAttachments", "Filter.1.Name", "resource-type", "Filter.1.Value.1", "direct-connect-gateway")
	table := regexp.MustCompile("tgw-rtb-[0-9a-f]+").FindString(seen)
	attachment := regexp.MustCompile("tgw-attach-[0-9a-f]+").FindString(seen)
	if !strings.Contains(seen, dx) || !strings.Contains(seen, "<state>pending</state>") || table == "" {
		t.Fatalf("attachment %s", seen)
	}
	ec2(400, "DeleteTransitGatewayVpcAttachment", "Code", "TransitGatewayAttachmentId", attachment)
	ec2(400, "CreateTransitGatewayRoute", "Code", "TransitGatewayRouteTableId", table, "TransitGatewayAttachmentId", attachment, "DestinationCidrBlock", "192.168.0.0/16")
	ec2(200, "CreateTransitGatewayVpcAttachment", "state", "TransitGatewayId", hub, "VpcId", "vpc-a", "SubnetIds.1", "subnet-a")
	h.engine.cfg.EC2RouteTables = func(context.Context, *sql.Tx, string, string) ([]EC2RouteTable, error) {
		return []EC2RouteTable{{ID: "rtb-a", Main: true, Routes: []EC2Route{{netip.MustParsePrefix("0.0.0.0/0"), hub, "active"}}}}, nil
	}
	question := httptest.NewRequest("GET", "/_ec2/route?"+url.Values{"subnet": {"subnet-a"}, "destination": {"192.168.0.1"}}.Encode(), nil)
	question.Header.Set("X-Simulator-Service", "ec2")
	question.Header.Set("X-Simulator-Region", "us-east-1")
	if route := h.do(question); route.body["result"] != "NONE" || !strings.Contains(route.raw, "nothing is forwarded over Direct Connect") {
		t.Fatalf("route %s", route.raw)
	}

	call("DeleteDirectConnectGatewayAssociation", map[string]any{"associationId": joined["associationId"]})
	if left := ec2(200, "DescribeTransitGatewayAttachments", "transitGatewayAttachments"); strings.Contains(left, attachment) {
		t.Fatalf("the attachment outlives the association: %s", left)
	}
	call("CreateDirectConnectGatewayAssociationProposal", asked)
	h.now = h.now.Add(7 * 24 * time.Hour)
	if left := call("DescribeDirectConnectGatewayAssociationProposals", map[string]any{}); len(left["directConnectGatewayAssociationProposals"].([]any)) != 0 {
		t.Fatalf("proposals outlive their time: %v", left)
	}
}
