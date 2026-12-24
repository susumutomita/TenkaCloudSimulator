package catalog

import (
	"database/sql"
	"fmt"
	"maps"
	"net/netip"
	"reflect"
	"slices"
)

// AWS Site-to-Site VPN: customer gateways, virtual private gateways and VPN
// connections of the EC2 API. All of it is configuration. No tunnel is ever
// negotiated, so every tunnel stays DOWN and nothing learns or carries a route.
const (
	customerGatewayKind = "customerGateway"
	vpnGatewayKind      = "vpnGateway"
	vpnConnectionKind   = "vpnConnection"

	// vpnStaticRoutes bounds the static routes stored with one connection.
	vpnStaticRoutes = 100
	// vpnPerGateway is the quota of connections of a virtual private gateway.
	vpnPerGateway = 10

	vpnTunnelDown = "The simulator negotiates no IPsec tunnel: it makes no CustomerGatewayConfiguration for a customer gateway device, contacts none and carries no traffic."
)

var vpnTunnel = map[string]any{"Status": "DOWN", "StatusMessage": vpnTunnelDown, "AcceptedRouteCount": int64(0), "LastStatusChange": "$now"}

var vpnResources = []*Resource{
	{Kind: customerGatewayKind, Shape: "CustomerGateway", ID: "hex:17:cgw-", IDMember: "CustomerGatewayId",
		ARN: "arn:{partition}:ec2:{region}:{account}:customer-gateway/{id}", Missing: "InvalidCustomerGatewayID.NotFound",
		Limit: 50, LimitCode: "CustomerGatewayLimitExceeded", InUse: "IncorrectState", TagOnCreate: "CreateTags",
		Aliases:  map[string]string{"PublicIp": "IpAddress"},
		Generate: map[string]any{"State": "available"}, InitDocument: customerGatewayASN, Same: sameCustomerGateway},
	{Kind: vpnGatewayKind, Shape: "VpnGateway", ID: "hex:17:vgw-", IDMember: "VpnGatewayId",
		ARN: "arn:{partition}:ec2:{region}:{account}:vpn-gateway/{id}", Missing: "InvalidVpnGatewayID.NotFound",
		Limit: 5, LimitCode: "VpnGatewayLimitExceeded", InUse: "IncorrectState", TagOnCreate: "CreateTags",
		Generate: map[string]any{"State": "available", "AmazonSideAsn": int64(64512), "VpcAttachments": []any{}}},
	{Kind: vpnConnectionKind, Shape: "VpnConnection", ID: "hex:17:vpn-", IDMember: "VpnConnectionId",
		ARN: "arn:{partition}:ec2:{region}:{account}:vpn-connection/{id}", Missing: "InvalidVpnConnectionID.NotFound",
		Limit: 50, LimitCode: "VpnConnectionLimitExceeded", TagOnCreate: "CreateTags",
		RefIDs: map[string]string{"CustomerGatewayId": customerGatewayKind, "VpnGatewayId": vpnGatewayKind},
		Generate: map[string]any{"State": "available", "Category": "VPN", "GatewayAssociationState": "associated",
			"Routes": []any{}, "VgwTelemetry": []any{vpnTunnel, vpnTunnel}},
		InitDocument: ec2Options(vpnOptionDefaults), Same: sameVPNConnection, CheckCreate: checkVPNConnection},
}

var vpnOps = []Op{
	{Name: "CreateCustomerGateway", Kind: Create, Resource: customerGatewayKind, Check: checkCustomerGateway},
	ec2Describe("DescribeCustomerGateways", customerGatewayKind, "CustomerGatewayIds", map[string]string{
		"bgp-asn": "BgpAsn", "customer-gateway-id": "CustomerGatewayId", "ip-address": "IpAddress", "state": "State", "type": "Type"}),
	{Name: "DeleteCustomerGateway", Kind: Delete, Resource: customerGatewayKind, Lookup: "CustomerGatewayId", By: "id"},

	{Name: "CreateVpnGateway", Kind: Create, Resource: vpnGatewayKind, Check: checkVPNGateway},
	ec2Describe("DescribeVpnGateways", vpnGatewayKind, "VpnGatewayIds", map[string]string{
		"amazon-side-asn": "AmazonSideAsn", "attachment.state": "VpcAttachments[].State", "attachment.vpc-id": "VpcAttachments[].VpcId",
		"state": "State", "type": "Type", "vpn-gateway-id": "VpnGatewayId"}),
	{Name: "AttachVpnGateway", Kind: Update, Resource: vpnGatewayKind, Lookup: "VpnGatewayId", By: "id", Accept: []string{"VpcId"},
		AuthorizeEach: vpnGatewayAndVPC, Record: attachVPNGateway, Answer: func(_ *request, r row) map[string]any {
			return map[string]any{"VpcAttachment": r.Document["VpcAttachments"].([]any)[0]}
		}},
	{Name: "DetachVpnGateway", Kind: Update, Resource: vpnGatewayKind, Lookup: "VpnGatewayId", By: "id", Accept: []string{"VpcId"},
		AuthorizeEach: vpnGatewayAndVPC, Record: detachVPNGateway},
	{Name: "DeleteVpnGateway", Kind: Delete, Resource: vpnGatewayKind, Lookup: "VpnGatewayId", By: "id", CheckDelete: func(_ querier, r row) error {
		if vpc := vpnGatewayVPC(r); vpc != "" {
			return ec2Refusal("IncorrectState", "The virtual private gateway is attached to %s; detach it first.", vpc)
		}
		return nil
	}},

	{Name: "CreateVpnConnection", Kind: Create, Resource: vpnConnectionKind, Check: checkVPNRequest, AuthorizeEach: func(q *request) []string {
		return q.ec2ARNs("vpn-connection/*", "customer-gateway/"+dataText(q.input["CustomerGatewayId"]), "vpn-gateway/"+dataText(q.input["VpnGatewayId"]))
	}},
	ec2Describe("DescribeVpnConnections", vpnConnectionKind, "VpnConnectionIds", map[string]string{
		"customer-gateway-id": "CustomerGatewayId", "option.static-routes-only": "Options.StaticRoutesOnly", "route.destination-cidr-block": "Routes[].DestinationCidrBlock",
		"state": "State", "type": "Type", "vpn-connection-id": "VpnConnectionId", "vpn-gateway-id": "VpnGatewayId"}),
	{Name: "DeleteVpnConnection", Kind: Delete, Resource: vpnConnectionKind, Lookup: "VpnConnectionId", By: "id"},
	{Name: "CreateVpnConnectionRoute", Kind: Update, Resource: vpnConnectionKind, Lookup: "VpnConnectionId", By: "id", Accept: []string{"DestinationCidrBlock"}, Record: addVPNRoute},
	{Name: "DeleteVpnConnectionRoute", Kind: Update, Resource: vpnConnectionKind, Lookup: "VpnConnectionId", By: "id", Accept: []string{"DestinationCidrBlock"}, Record: dropVPNRoute},

	{Name: "EnableVgwRoutePropagation", Kind: Native, Handle: vgwPropagation("INSERT OR IGNORE INTO aws_ec2_route_propagation VALUES(?,?,?)")},
	{Name: "DisableVgwRoutePropagation", Kind: Native, Handle: vgwPropagation("DELETE FROM aws_ec2_route_propagation WHERE region=? AND route_table=? AND gateway=?")},
}

// vpnBounds states what the operations above leave out.
var vpnBounds = []string{
	"A customer gateway, virtual private gateway and VPN connection are available as control-plane records. No tunnel is negotiated: both VgwTelemetry items stay DOWN with the reason in StatusMessage, no outside address is reported, and no route is learned or propagated.",
	"No pre-shared key is made, accepted or stored, so CustomerGatewayConfiguration, which AWS answers with the keys in it, and TunnelOptions are never returned. Options.TunnelOptions, PreSharedKeyStorage, CertificateArn, accelerated, IPv6 and private-address connections are refused.",
	"A virtual private gateway attaches to one VPC that EC2 created; a VPC of a CloudFormation stack is refused. Static routes need Options.StaticRoutesOnly=true, and a connection keeps at most 100 of them. A deleted resource is gone at once: it is not listed with State deleted.",
}

// ec2Refusal is a refusal with an error code of the EC2 API reference, which
// no exception of the pinned model carries.
func ec2Refusal(code, format string, args ...any) error {
	return &fault{kind: "missing", code: code, message: fmt.Sprintf(format, args...)}
}

// ec2ARNs names resources of the caller's account and Region, each given as
// kind/ID.
func (q *request) ec2ARNs(resources ...string) []string {
	for i, resource := range resources {
		resources[i] = "arn:aws:ec2:" + q.region + ":" + q.e.cfg.Account + ":" + resource
	}
	return resources
}

// ec2CIDR reads an IPv4 CIDR block that has no host bits set.
func ec2CIDR(member string, value any) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(dataText(value))
	if err != nil || !prefix.Addr().Is4() || prefix != prefix.Masked() {
		return prefix, invalid("%s must be an IPv4 CIDR block without host bits.", member)
	}
	return prefix, nil
}

// ec2Native reads a VPC, subnet or route table that the EC2 operations manage.
// What a CloudFormation stack owns is left to its stack, as it is for internet
// gateways: the stack would otherwise meet a dependency it does not know.
func ec2Native(db querier, region, kind, id, missing string) (cwanEC2, error) {
	found, ok, err := cwanReadEC2(db, region, id)
	if err != nil {
		return found, err
	}
	if !ok || found.Kind != "AWS::EC2::"+kind {
		return found, ec2Refusal(missing, "The %s does not exist in this Region.", kind)
	}
	if found.StackID != "ec2:native" {
		return found, ec2Refusal("UnsupportedOperation", "A CloudFormation stack owns this %s; the simulator attaches gateways only to those EC2 created.", kind)
	}
	return found, nil
}

func checkCustomerGateway(input map[string]any) error {
	if err := refuseMembers(input, "InvalidParameterValue", "the simulator holds no private certificate for a VPN tunnel.", "CertificateArn"); err != nil {
		return err
	}
	address, sent := input["IpAddress"]
	if old, both := input["PublicIp"]; both && sent {
		return ec2Refusal("InvalidParameterCombination", "Send IpAddress or the deprecated PublicIp, not both.")
	} else if both {
		address = old
	}
	ip, err := netip.ParseAddr(dataText(address))
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
		return invalid("IpAddress must be the IPv4 address of the customer gateway device.")
	}
	asn, small := Number(input["BgpAsn"])
	extended, large := Number(input["BgpAsnExtended"])
	if small && large || small && (asn < 1 || asn > 1<<31-1) || large && (extended < 1<<31 || extended > 1<<32-1) {
		return invalid("Send BgpAsn from 1 to 2147483647 or BgpAsnExtended from 2147483648 to 4294967295.")
	}
	if len(dataText(input["DeviceName"])) > 255 {
		return invalid("DeviceName has at most 255 characters.")
	}
	return nil
}

// customerGatewayASN stores the ASN as the string the resource reports.
func customerGatewayASN(document map[string]any) {
	for _, member := range []string{"BgpAsn", "BgpAsnExtended"} {
		if asn, ok := Number(document[member]); ok {
			document[member] = fmt.Sprintf("%.0f", asn)
			return
		}
	}
	document["BgpAsn"] = "65000"
}

func sameCustomerGateway(stored, wanted map[string]any) bool {
	return !slices.ContainsFunc([]string{"Type", "IpAddress", "BgpAsn", "BgpAsnExtended", "DeviceName"}, func(member string) bool {
		return dataText(stored[member]) != dataText(wanted[member])
	})
}

func checkVPNGateway(input map[string]any) error {
	if err := refuseMembers(input, "InvalidParameterValue", "the simulator places a virtual private gateway in no Availability Zone.", "AvailabilityZone"); err != nil {
		return err
	}
	if asn, sent := input["AmazonSideAsn"]; sent && !privateASN(asn) {
		return invalid("AmazonSideAsn must be 64512 to 65534 or 4200000000 to 4294967294.")
	}
	return nil
}

func vpnGatewayAndVPC(q *request) []string {
	return q.ec2ARNs("vpn-gateway/"+dataText(q.input["VpnGatewayId"]), "vpc/"+dataText(q.input["VpcId"]))
}

// vpnGatewayVPC is the VPC a virtual private gateway is attached to, or "".
func vpnGatewayVPC(r row) string {
	for _, vpc := range refValues(r.Document, "VpcAttachments[].VpcId") {
		return vpc
	}
	return ""
}

func attachVPNGateway(q *request, tx *sql.Tx, r *row) error {
	vpc := dataText(q.input["VpcId"])
	if _, err := ec2Native(tx, q.region, "VPC", vpc, "InvalidVpcID.NotFound"); err != nil {
		return err
	}
	if attached := vpnGatewayVPC(*r); attached != "" {
		return ec2Refusal("VpnGatewayAttachmentLimitExceeded", "The virtual private gateway is already attached to %s.", attached)
	}
	if gateway, err := attachedVPNGateway(tx, q.region, vpc); err != nil {
		return err
	} else if gateway != "" {
		return ec2Refusal("InvalidVpcState", "The VPC already has a virtual private gateway attached to it.")
	}
	r.Document["VpcAttachments"] = []any{map[string]any{"State": "attached", "VpcId": vpc}}
	return nil
}

// attachedVPNGateway is the virtual private gateway of a VPC, or "".
func attachedVPNGateway(db querier, region, vpc string) (string, error) {
	gateways, err := listRegion(db, ec2Model, region, vpnGatewayKind)
	for _, gateway := range gateways {
		if vpnGatewayVPC(gateway) == vpc {
			return gateway.ID, nil
		}
	}
	return "", err
}

func detachVPNGateway(q *request, tx *sql.Tx, r *row) error {
	if vpnGatewayVPC(*r) != dataText(q.input["VpcId"]) {
		return ec2Refusal("InvalidVpnGatewayAttachment.NotFound", "The virtual private gateway is not attached to this VPC.")
	}
	r.Document["VpcAttachments"] = []any{}
	if _, err := tx.Exec("DELETE FROM aws_ec2_route_propagation WHERE region=? AND gateway=?", q.region, r.ID); err != nil {
		return err
	}
	// "Detaching a virtual private gateway from a VPC also disassociates the
	// virtual private gateway from a Direct Connect gateway."
	// https://docs.aws.amazon.com/directconnect/latest/UserGuide/virtualgateways.html
	return directConnectDrop(tx, directConnectAssociation, func(document map[string]any) bool { return document["virtualGatewayId"] == r.ID })
}

// vpnOptionDefaults are the documented defaults of VPN connection options. The
// members outside vpnChosenOptions are accepted only with that value.
var (
	vpnOptionDefaults = map[string]any{"EnableAcceleration": false, "StaticRoutesOnly": false, "TunnelInsideIpVersion": "ipv4",
		"OutsideIpAddressType": "PublicIpv4", "TunnelBandwidth": "standard", "LocalIpv4NetworkCidr": "0.0.0.0/0", "RemoteIpv4NetworkCidr": "0.0.0.0/0"}
	vpnChosenOptions = []string{"StaticRoutesOnly", "LocalIpv4NetworkCidr", "RemoteIpv4NetworkCidr"}
)

func checkVPNRequest(input map[string]any) error {
	if input["Type"] != "ipsec.1" {
		return invalid("Type must be ipsec.1.")
	}
	if err := refuseMembers(input, "InvalidParameterValue", "the simulator keeps no pre-shared key.", "PreSharedKeyStorage"); err != nil {
		return err
	}
	if err := refuseMembers(input, "UnsupportedOperation", "the simulator connects a customer gateway only to a virtual private gateway.", "TransitGatewayId", "VpnConcentratorId"); err != nil {
		return err
	}
	if input["VpnGatewayId"] == nil {
		return ec2Refusal("MissingParameter", "VpnGatewayId is required: a connection without a virtual private gateway is not supported.")
	}
	options, _ := input["Options"].(map[string]any)
	for member, value := range options {
		if standard, known := vpnOptionDefaults[member]; !known || value != standard && !slices.Contains(vpnChosenOptions, member) {
			return ec2Refusal("UnsupportedOperation", "Options.%s is not supported: no tunnel is negotiated and no key is kept, so only the default can be true.", member)
		}
	}
	for _, member := range []string{"LocalIpv4NetworkCidr", "RemoteIpv4NetworkCidr"} {
		if options[member] != nil {
			if _, err := ec2CIDR("Options."+member, options[member]); err != nil {
				return err
			}
		}
	}
	return nil
}

// ec2Options completes the Options of a new resource with the documented
// defaults.
func ec2Options(defaults map[string]any) func(document map[string]any) {
	return func(document map[string]any) {
		complete := maps.Clone(defaults)
		options, _ := document["Options"].(map[string]any)
		maps.Copy(complete, options)
		document["Options"] = complete
	}
}

// sameVPNConnection is a connection of the same gateways with the same options.
func sameVPNConnection(stored, wanted map[string]any) bool {
	return sameVPNGateways(stored, wanted) && reflect.DeepEqual(stored["Options"], wanted["Options"])
}

func sameVPNGateways(stored, wanted map[string]any) bool {
	return stored["CustomerGatewayId"] == wanted["CustomerGatewayId"] && stored["VpnGatewayId"] == wanted["VpnGatewayId"]
}

// checkVPNConnection applies the rules that need the other connections and both
// gateways, which RefIDs has found.
func checkVPNConnection(tx querier, r row) error {
	connections, err := listRegion(tx, r.Service, r.Region, r.Kind)
	if err != nil {
		return err
	}
	onGateway := 0
	for _, stored := range connections {
		if sameVPNGateways(stored.Document, r.Document) {
			return ec2Refusal("InvalidOption.Conflict", "%s already connects these gateways with other options.", stored.ID)
		}
		if stored.Document["VpnGatewayId"] == r.Document["VpnGatewayId"] {
			onGateway++
		}
	}
	if onGateway >= vpnPerGateway {
		return ec2Refusal("VpnConnectionLimitExceeded", "A virtual private gateway has at most %d VPN connections.", vpnPerGateway)
	}
	customer, err := findBy(tx, r.Service, r.Region, customerGatewayKind, "", dataText(r.Document["CustomerGatewayId"]), "id")
	if err != nil {
		return err
	}
	gateway, err := findBy(tx, r.Service, r.Region, vpnGatewayKind, "", dataText(r.Document["VpnGatewayId"]), "id")
	if err != nil {
		return err
	}
	if asn := fmt.Sprint(gateway.Document["AmazonSideAsn"]); asn == customer.Document["BgpAsn"] || asn == customer.Document["BgpAsnExtended"] {
		return ec2Refusal("AsnConflict", "The customer gateway and the virtual private gateway have the same ASN.")
	}
	return nil
}

func addVPNRoute(q *request, _ *sql.Tx, r *row) error {
	if lookupPath(r.Document, "Options.StaticRoutesOnly") != true {
		return ec2Refusal("InvalidVpnConnection.InvalidType", "The VPN connection does not support static routes: it was created with StaticRoutesOnly=false.")
	}
	prefix, err := ec2CIDR("DestinationCidrBlock", q.input["DestinationCidrBlock"])
	if err != nil {
		return err
	}
	routes, _ := r.Document["Routes"].([]any)
	if slices.Contains(refValues(r.Document, "Routes[].DestinationCidrBlock"), prefix.String()) {
		return ec2Refusal("RouteAlreadyExists", "The VPN connection already has a route for %s.", prefix)
	}
	if len(routes) >= vpnStaticRoutes {
		return ec2Refusal("RouteLimitExceeded", "The simulator keeps at most %d static routes of a VPN connection.", vpnStaticRoutes)
	}
	r.Document["Routes"] = append(routes, map[string]any{"DestinationCidrBlock": prefix.String(), "Source": "Static", "State": "available"})
	return nil
}

func dropVPNRoute(q *request, _ *sql.Tx, r *row) error {
	routes, _ := r.Document["Routes"].([]any)
	i := slices.Index(refValues(r.Document, "Routes[].DestinationCidrBlock"), dataText(q.input["DestinationCidrBlock"]))
	if i < 0 {
		return ec2Refusal("InvalidRoute.NotFound", "The VPN connection has no such static route.")
	}
	r.Document["Routes"] = slices.Delete(routes, i, i+1)
	return nil
}

// vgwPropagation changes whether a virtual private gateway may propagate routes
// to a route table. The setting is stored and reported by DescribeRouteTables;
// AWS propagates a route only while a tunnel is UP, which none ever is here.
func vgwPropagation(change string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		gateway, table := dataText(q.input["GatewayId"]), dataText(q.input["RouteTableId"])
		for _, arn := range q.ec2ARNs("route-table/"+table, "vpn-gateway/"+gateway) {
			if err := q.authorizeAction("ec2:"+q.op.action(), arn); err != nil {
				return nil, err
			}
		}
		return map[string]any{}, q.commit(func(tx *sql.Tx) error {
			routes, err := ec2Native(tx, q.region, "RouteTable", table, "InvalidRouteTableID.NotFound")
			if err != nil {
				return err
			}
			attached, err := attachedVPNGateway(tx, q.region, routes.VPCID)
			if err != nil {
				return err
			}
			if attached != gateway {
				return ec2Refusal("Gateway.NotAttached", "The virtual private gateway is not attached to the VPC of the route table.")
			}
			edges, err := EC2EdgeAssociations(tx, q.region)
			if err != nil {
				return err
			}
			if q.op.Name == "EnableVgwRoutePropagation" && slices.ContainsFunc(edges, func(a EC2EdgeAssociation) bool { return a.RouteTable == table }) {
				return ec2Refusal("InvalidParameterValue", "The route table is associated with an internet gateway, and such a table takes no propagated routes.")
			}
			_, err = tx.Exec(change, q.region, table, gateway)
			return err
		})
	}
}
