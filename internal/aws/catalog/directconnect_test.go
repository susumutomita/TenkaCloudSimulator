package catalog

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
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
