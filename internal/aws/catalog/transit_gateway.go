package catalog

import (
	"database/sql"
	"errors"
	"maps"
	"net/netip"
	"slices"
)

// AWS Transit Gateway, part of the EC2 API: transit gateways, VPC attachments
// and route tables. All of it is configuration that transit_gateway_routes.go
// evaluates; no packet moves.
//
// An attachment holds its association and the route tables that it propagates
// to, and a route table holds its static routes. A propagated route is never
// stored: transitRoutes derives it from the attached VPCs on every read, so no
// route table can show a route that its attachments do not propagate.
//
// https://docs.aws.amazon.com/vpc/latest/tgw/how-transit-gateways-work.html
const (
	transitGatewayKind    = "transitGateway"
	transitTableKind      = "transitGatewayRouteTable"
	transitAttachmentKind = "transitGatewayAttachment"

	// transitDirectConnect is the resource type of the attachment that an
	// association with a Direct Connect gateway makes and deletes
	// (directconnect_associations.go). Any other attachment is to a VPC.
	transitDirectConnect = "direct-connect-gateway"

	// Quotas of AWS: https://docs.aws.amazon.com/vpc/latest/tgw/transit-gateway-quotas.html
	transitTablesPerGateway = 20
	transitGatewaysPerVPC   = 5
	// transitStaticRoutes bounds the static routes stored with a route table,
	// and transitSubnets the subnets that one request names.
	transitStaticRoutes = 100
	transitSubnets      = 20
)

var (
	transitGatewayOptions = map[string]any{"AmazonSideAsn": int64(64512), "AutoAcceptSharedAttachments": "disable",
		"DefaultRouteTableAssociation": "enable", "DefaultRouteTablePropagation": "enable", "DnsSupport": "enable",
		"VpnEcmpSupport": "enable", "SecurityGroupReferencingSupport": "disable", "MulticastSupport": "disable"}
	transitAttachmentOptions = map[string]any{"DnsSupport": "enable", "SecurityGroupReferencingSupport": "enable",
		"Ipv6Support": "disable", "ApplianceModeSupport": "disable"}
)

var transitGatewayResources = []*Resource{
	{Kind: transitGatewayKind, Shape: "TransitGateway", ID: "hex:17:tgw-", IDMember: "TransitGatewayId", ARNMember: "TransitGatewayArn",
		ARN: "arn:{partition}:ec2:{region}:{account}:transit-gateway/{id}", Missing: "InvalidTransitGatewayID.NotFound",
		Shareable: &Shareable{Type: "ec2:TransitGateway", Action: "ec2:DescribeTransitGateways", AnyResource: true},
		Limit:     5, TagOnCreate: "CreateTags",
		Generate: map[string]any{"State": "available", "OwnerId": "$account", "CreationTime": "$now"}, InitDocument: ec2Options(transitGatewayOptions)},
	{Kind: transitTableKind, Shape: "TransitGatewayRouteTable", ID: "hex:17:tgw-rtb-", IDMember: "TransitGatewayRouteTableId",
		ARN: "arn:{partition}:ec2:{region}:{account}:transit-gateway-route-table/{id}", Missing: "InvalidRouteTableID.NotFound",
		Limit: 100, TagOnCreate: "CreateTags", InUse: "IncorrectState", RefIDs: map[string]string{"TransitGatewayId": transitGatewayKind},
		Generate:    map[string]any{"State": "available", "CreationTime": "$now", "DefaultAssociationRouteTable": false, "DefaultPropagationRouteTable": false},
		CheckCreate: checkTransitTable},
	{Kind: transitAttachmentKind, Shape: "TransitGatewayAttachment", Summary: "TransitGatewayVpcAttachment", ID: "hex:17:tgw-attach-", IDMember: "TransitGatewayAttachmentId",
		ARN: "arn:{partition}:ec2:{region}:{account}:transit-gateway-attachment/{id}", Missing: "InvalidTransitGatewayAttachmentID.NotFound",
		Limit: 100, TagOnCreate: "CreateTags", Beside: []string{"VpcId", "VpcOwnerId", "SubnetIds", "Options"},
		RefIDs: map[string]string{"TransitGatewayId": transitGatewayKind, "Association.TransitGatewayRouteTableId": transitTableKind},
		Generate: map[string]any{"State": "available", "CreationTime": "$now", "ResourceType": "vpc", "TransitGatewayOwnerId": "$account",
			"ResourceOwnerId": "$account", "VpcOwnerId": "$account"},
		InitDocument: initTransitAttachment, CheckCreate: checkTransitAttachment},
}

var transitGatewayOps = []Op{
	{Name: "CreateTransitGateway", Kind: Create, Resource: transitGatewayKind, Check: checkTransitGateway, Record: makeDefaultTransitTable},
	ec2Describe("DescribeTransitGateways", transitGatewayKind, "TransitGatewayIds", map[string]string{
		"options.amazon-side-asn": "Options.AmazonSideAsn", "options.association-default-route-table-id": "Options.AssociationDefaultRouteTableId",
		"options.auto-accept-shared-attachments": "Options.AutoAcceptSharedAttachments", "options.default-route-table-association": "Options.DefaultRouteTableAssociation",
		"options.default-route-table-propagation": "Options.DefaultRouteTablePropagation", "options.dns-support": "Options.DnsSupport",
		"options.propagation-default-route-table-id": "Options.PropagationDefaultRouteTableId", "options.vpn-ecmp-support": "Options.VpnEcmpSupport",
		"owner-id": "OwnerId", "state": "State", "transit-gateway-id": "TransitGatewayId"}),
	{Name: "DeleteTransitGateway", Kind: Delete, Resource: transitGatewayKind, Lookup: "TransitGatewayId", By: "id", Set: transitDeleted,
		CheckDelete: checkTransitGatewayUnused, Record: deleteTransitTables},

	{Name: "CreateTransitGatewayVpcAttachment", Kind: Create, Resource: transitAttachmentKind, Check: checkTransitAttachmentInput, AuthorizeEach: func(q *request) []string {
		return append(q.transitSubnetARNs("SubnetIds"), q.ec2ARNs("transit-gateway/"+dataText(q.input["TransitGatewayId"]), "transit-gateway-attachment/*", "vpc/"+dataText(q.input["VpcId"]))...)
	}, Record: joinDefaultTransitTables},
	ec2Describe("DescribeTransitGatewayAttachments", transitAttachmentKind, "TransitGatewayAttachmentIds", map[string]string{
		"association.state": "Association.State", "association.transit-gateway-route-table-id": "Association.TransitGatewayRouteTableId",
		"resource-id": "ResourceId", "resource-owner-id": "ResourceOwnerId", "resource-type": "ResourceType", "state": "State",
		"transit-gateway-attachment-id": "TransitGatewayAttachmentId", "transit-gateway-id": "TransitGatewayId", "transit-gateway-owner-id": "TransitGatewayOwnerId"}),
	{Name: "DescribeTransitGatewayVpcAttachments", Kind: List, Resource: transitAttachmentKind, Names: "TransitGatewayAttachmentIds", ListRequiresWildcard: true,
		Keep: func(_, document map[string]any) bool { return document["ResourceType"] != transitDirectConnect }, Filters: map[string]string{
			"state": "State", "transit-gateway-attachment-id": "TransitGatewayAttachmentId", "transit-gateway-id": "TransitGatewayId", "vpc-id": "VpcId"}},
	{Name: "ModifyTransitGatewayVpcAttachment", Kind: Update, Resource: transitAttachmentKind, Lookup: "TransitGatewayAttachmentId", By: "id",
		Accept: []string{"AddSubnetIds", "RemoveSubnetIds", "Options"}, Check: checkTransitAttachmentInput, AuthorizeEach: func(q *request) []string {
			return slices.Concat(q.ec2ARNs("transit-gateway-attachment/"+dataText(q.input["TransitGatewayAttachmentId"])), q.transitSubnetARNs("AddSubnetIds"), q.transitSubnetARNs("RemoveSubnetIds"))
		}, Guard: transitVPCOnly, Record: modifyTransitAttachment},
	{Name: "DeleteTransitGatewayVpcAttachment", Kind: Delete, Resource: transitAttachmentKind, Lookup: "TransitGatewayAttachmentId", By: "id", Guard: transitVPCOnly, Set: transitDeleted},

	{Name: "CreateTransitGatewayRouteTable", Kind: Create, Resource: transitTableKind, AuthorizeEach: func(q *request) []string {
		return q.ec2ARNs("transit-gateway/"+dataText(q.input["TransitGatewayId"]), "transit-gateway-route-table/*")
	}},
	ec2Describe("DescribeTransitGatewayRouteTables", transitTableKind, "TransitGatewayRouteTableIds", map[string]string{
		"default-association-route-table": "DefaultAssociationRouteTable", "default-propagation-route-table": "DefaultPropagationRouteTable",
		"state": "State", "transit-gateway-id": "TransitGatewayId", "transit-gateway-route-table-id": "TransitGatewayRouteTableId"}),
	{Name: "DeleteTransitGatewayRouteTable", Kind: Delete, Resource: transitTableKind, Lookup: "TransitGatewayRouteTableId", By: "id", Set: transitDeleted,
		CheckDelete: checkTransitTableNotDefault, Record: stopTransitPropagation},

	transitLink("AssociateTransitGatewayRouteTable", "Association", "associated", associateTransitTable),
	transitLink("DisassociateTransitGatewayRouteTable", "Association", "disassociated", disassociateTransitTable),
	transitLink("EnableTransitGatewayRouteTablePropagation", "Propagation", "enabled", enableTransitPropagation),
	transitLink("DisableTransitGatewayRouteTablePropagation", "Propagation", "disabled", disableTransitPropagation),
	transitLinks("GetTransitGatewayRouteTableAssociations", "TransitGatewayRouteTableAssociation", "associated", "Association.TransitGatewayRouteTableId"),
	transitLinks("GetTransitGatewayRouteTablePropagations", "TransitGatewayRouteTablePropagation", "enabled", "Propagations[]"),
	{Name: "GetTransitGatewayAttachmentPropagations", Kind: List, Resource: transitTableKind, Element: "TransitGatewayAttachmentPropagation", ListRequiresWildcard: true,
		Accept: []string{"TransitGatewayAttachmentId"}, Filters: map[string]string{"transit-gateway-route-table-id": "TransitGatewayRouteTableId"},
		Keep: func(input, document map[string]any) bool {
			return slices.Contains(refValues(input, "TransitGatewayAttachmentId[]"), dataText(document["TransitGatewayRouteTableId"]))
		}, Answer: func(_ *request, r row) map[string]any {
			return map[string]any{"TransitGatewayRouteTableId": r.ID, "State": "enabled"}
		}, Handle: transitAttachmentPropagations},

	transitRouteOp("CreateTransitGatewayRoute", putTransitRoute(false), "TransitGatewayAttachmentId", "Blackhole"),
	transitRouteOp("ReplaceTransitGatewayRoute", putTransitRoute(true), "TransitGatewayAttachmentId", "Blackhole"),
	transitRouteOp("DeleteTransitGatewayRoute", dropTransitRoute),
	{Name: "SearchTransitGatewayRoutes", Kind: Native, Handle: searchTransitRoutes},
}

// transitDeleted is what the answer to a deletion says of the resource, which
// is gone at once.
var transitDeleted = map[string]any{"State": "deleted"}

// transitGatewayBounds states what the operations above leave out.
var transitGatewayBounds = []string{
	"Transit gateways, VPC attachments and transit gateway route tables are configuration: they are available at once and no packet moves. GET " + ec2RoutePath + " answers where the stored route tables send an address; it is a rule of the simulator, not an AWS API.",
	"Attachments are to VPCs that EC2 created. An association in AWS Direct Connect makes and deletes the attachment of a Direct Connect gateway: it stays pending, can be associated with a route table and propagate to it, and brings no route. VPN, Connect and peering attachments, multicast, prefix lists, policy tables and IPv6 are refused. An AWS RAM resource share can hold a transit gateway as a record, but no other account can use it. Options other than the default route table association and propagation are stored and change nothing here.",
	"A route table keeps at most 100 static IPv4 routes. Propagated routes are derived from the attached VPCs on every read; of overlapping VPCs that propagate to one table only the one attached first appears, and a static route wins over a propagated one to the same block.",
}

// transitRow reads one transit gateway, attachment or route table, or reports
// the error of its kind.
func transitRow(db querier, region, kind, id string) (row, error) {
	r, err := findBy(db, ec2Model, region, kind, "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		at := slices.IndexFunc(transitGatewayResources, func(res *Resource) bool { return res.Kind == kind })
		return r, ec2Refusal(transitGatewayResources[at].Missing, "The %s '%s' does not exist.", kind, clip(id))
	}
	return r, err
}

func checkTransitGateway(input map[string]any) error {
	options, _ := input["Options"].(map[string]any)
	if options["MulticastSupport"] == "enable" || options["TransitGatewayCidrBlocks"] != nil {
		return ec2Refusal("UnsupportedOperation", "Options.MulticastSupport=enable and Options.TransitGatewayCidrBlocks are not supported: the simulator has no multicast domain and no Connect peer.")
	}
	if asn, sent := options["AmazonSideAsn"]; sent && !privateASN(asn) {
		return invalid("Options.AmazonSideAsn must be 64512 to 65534 or 4200000000 to 4294967294.")
	}
	return nil
}

// makeDefaultTransitTable stores the route table that a new transit gateway
// uses for the defaults it enables.
func makeDefaultTransitTable(q *request, tx *sql.Tx, r *row) error {
	options, _ := r.Document["Options"].(map[string]any)
	associate, propagate := options["DefaultRouteTableAssociation"] == "enable", options["DefaultRouteTablePropagation"] == "enable"
	if !associate && !propagate {
		return nil
	}
	res := q.b.spec.resource(transitTableKind)
	id := newID(res.ID, "")
	if associate {
		options["AssociationDefaultRouteTableId"] = id
	}
	if propagate {
		options["PropagationDefaultRouteTableId"] = id
	}
	table := row{Service: r.Service, Region: r.Region, Kind: res.Kind, ID: id, Name: id, ARN: q.formatARN(res, id, id, nil), Tags: map[string]string{},
		Document: map[string]any{res.IDMember: id, "TransitGatewayId": r.ID, "State": "available", "CreationTime": r.Document["CreationTime"],
			"DefaultAssociationRouteTable": associate, "DefaultPropagationRouteTable": propagate}}
	return insertNewResource(tx, res, &table, nil)
}

func checkTransitGatewayUnused(tx querier, r row) error {
	attachments, err := listRegion(tx, ec2Model, r.Region, transitAttachmentKind)
	for _, attachment := range attachments {
		if attachment.Document["TransitGatewayId"] == r.ID {
			return ec2Refusal("IncorrectState", "%s has the attachment %s; delete it first.", r.ID, attachment.ID)
		}
	}
	return err
}

func deleteTransitTables(_ *request, tx *sql.Tx, r *row) error {
	tables, err := listRegion(tx, ec2Model, r.Region, transitTableKind)
	if err != nil {
		return err
	}
	for _, table := range tables {
		if table.Document["TransitGatewayId"] == r.ID {
			if err := deleteRow(tx, table); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkTransitTable(tx querier, r row) error {
	tables, err := listRegion(tx, ec2Model, r.Region, transitTableKind)
	if err != nil {
		return err
	}
	tables = slices.DeleteFunc(tables, func(table row) bool {
		return table.Document["TransitGatewayId"] != r.Document["TransitGatewayId"]
	})
	if len(tables) >= transitTablesPerGateway {
		return &fault{kind: "limit", message: "A transit gateway has at most 20 route tables."}
	}
	return nil
}

func checkTransitTableNotDefault(tx querier, r row) error {
	gateway, err := transitRow(tx, r.Region, transitGatewayKind, dataText(r.Document["TransitGatewayId"]))
	if err != nil {
		return err
	}
	options, _ := gateway.Document["Options"].(map[string]any)
	if options["AssociationDefaultRouteTableId"] == r.ID || options["PropagationDefaultRouteTableId"] == r.ID {
		return ec2Refusal("IncorrectState", "%s is the default route table of %s.", r.ID, gateway.ID)
	}
	return nil
}

// stopTransitPropagation ends the propagation to a deleted route table.
func stopTransitPropagation(_ *request, tx *sql.Tx, r *row) error {
	attachments, err := listRegion(tx, ec2Model, r.Region, transitAttachmentKind)
	if err != nil {
		return err
	}
	for _, attachment := range attachments {
		if dropTransitPropagation(attachment, r.ID) {
			if err := updateRow(tx, attachment); err != nil {
				return err
			}
		}
	}
	return nil
}

func dropTransitPropagation(attachment row, table string) bool {
	tables, _ := attachment.Document["Propagations"].([]any)
	at := slices.Index(tables, any(table))
	if at >= 0 {
		attachment.Document["Propagations"] = slices.Delete(slices.Clone(tables), at, at+1)
	}
	return at >= 0
}

func (q *request) transitSubnetARNs(member string) []string {
	arns := []string{}
	for _, subnet := range refValues(q.input, member+"[]") {
		arns = append(arns, q.ec2ARNs("subnet/"+subnet)...)
	}
	return arns
}

func checkTransitAttachmentInput(input map[string]any) error {
	if options, _ := input["Options"].(map[string]any); options["Ipv6Support"] == "enable" {
		return ec2Refusal("UnsupportedOperation", "Options.Ipv6Support=enable is not supported: the simulator evaluates IPv4 routes only.")
	}
	for _, member := range []string{"SubnetIds", "AddSubnetIds", "RemoveSubnetIds"} {
		if len(refValues(input, member+"[]")) > transitSubnets {
			return invalid("%s names at most %d subnets.", member, transitSubnets)
		}
	}
	return nil
}

func initTransitAttachment(document map[string]any) {
	ec2Options(transitAttachmentOptions)(document)
	document["ResourceId"] = document["VpcId"]
}

func checkTransitAttachment(tx querier, r row) error {
	vpc := dataText(r.Document["VpcId"])
	if _, err := ec2Native(tx, r.Region, "VPC", vpc, "InvalidVpcID.NotFound"); err != nil {
		return err
	}
	attachments, err := listRegion(tx, ec2Model, r.Region, transitAttachmentKind)
	if err != nil {
		return err
	}
	gateways := 0
	for _, attachment := range attachments {
		if attachment.Document["VpcId"] != vpc {
			continue
		}
		if attachment.Document["TransitGatewayId"] == r.Document["TransitGatewayId"] {
			return ec2Refusal("DuplicateTransitGatewayAttachment", "%s already attaches this VPC to the transit gateway.", attachment.ID)
		}
		gateways++
	}
	if gateways >= transitGatewaysPerVPC {
		return &fault{kind: "limit", message: "A VPC has attachments to at most 5 transit gateways."}
	}
	return checkTransitSubnets(tx, r)
}

// checkTransitSubnets checks that an attachment has one subnet of its VPC in
// each Availability Zone that it covers.
func checkTransitSubnets(tx querier, r row) error {
	zones := map[string]string{}
	for _, id := range refValues(r.Document, "SubnetIds[]") {
		subnet, err := ec2Native(tx, r.Region, "Subnet", id, "InvalidSubnetID.NotFound")
		if err != nil {
			return err
		}
		if subnet.VPCID != r.Document["VpcId"] {
			return invalid("The subnet %s is not in the VPC of the attachment.", id)
		}
		if other := zones[subnet.AvailabilityZone]; other != "" {
			return ec2Refusal("DuplicateSubnetsInSameZone", "%s and %s are in the same Availability Zone.", other, id)
		}
		zones[subnet.AvailabilityZone] = id
	}
	if len(zones) == 0 {
		return invalid("An attachment needs at least one subnet.")
	}
	return nil
}

// joinDefaultTransitTables gives a new attachment the default association and
// propagation of its transit gateway.
func joinDefaultTransitTables(_ *request, tx *sql.Tx, r *row) error {
	gateway, err := transitRow(tx, r.Region, transitGatewayKind, dataText(r.Document["TransitGatewayId"]))
	if err != nil {
		return err
	}
	options, _ := gateway.Document["Options"].(map[string]any)
	if table := dataText(options["AssociationDefaultRouteTableId"]); table != "" {
		r.Document["Association"] = map[string]any{"TransitGatewayRouteTableId": table, "State": "associated"}
	}
	if table := dataText(options["PropagationDefaultRouteTableId"]); table != "" {
		r.Document["Propagations"] = []any{table}
	}
	return nil
}

// transitVPCOnly keeps the operations on VPC attachments, and static routes,
// away from the attachment of a Direct Connect gateway. AWS documents static
// routes to VPC, VPN and peering attachments only.
// https://docs.aws.amazon.com/vpc/latest/tgw/tgw-create-static-route.html
func transitVPCOnly(_ *request, attachment row, _ *row) error {
	if attachment.Document["ResourceType"] == transitDirectConnect {
		return invalid("%s is the attachment of a Direct Connect gateway, not of a VPC: it takes no static route, and DeleteDirectConnectGatewayAssociation deletes it.", attachment.ID)
	}
	return nil
}

func modifyTransitAttachment(q *request, tx *sql.Tx, r *row) error {
	added, removed := refValues(q.input, "AddSubnetIds[]"), refValues(q.input, "RemoveSubnetIds[]")
	changed, _ := q.input["Options"].(map[string]any)
	if len(added)+len(removed)+len(changed) == 0 {
		return ec2Refusal("MissingParameter", "Send AddSubnetIds, RemoveSubnetIds or Options.")
	}
	subnets, _ := r.Document["SubnetIds"].([]any)
	for _, subnet := range removed {
		at := slices.Index(subnets, any(subnet))
		if at < 0 {
			return invalid("The attachment does not use the subnet %s.", clip(subnet))
		}
		subnets = slices.Delete(slices.Clone(subnets), at, at+1)
	}
	for _, subnet := range added {
		subnets = append(subnets, subnet)
	}
	r.Document["SubnetIds"] = subnets
	options, _ := r.Document["Options"].(map[string]any)
	maps.Copy(options, changed)
	return checkTransitSubnets(tx, *r)
}

// transitLink is an operation that associates an attachment with a route table
// or lets it propagate to one, or ends that. The change is complete at once, so
// the answer gives the state that AWS reaches after a while.
func transitLink(name, member, state string, record func(tx *sql.Tx, r *row, table string) error) Op {
	return Op{Name: name, Kind: Update, Resource: transitAttachmentKind, Lookup: "TransitGatewayAttachmentId", By: "id", Hide: []string{"TransitGatewayRouteTableAnnouncementId"},
		Accept: []string{"TransitGatewayRouteTableId"}, Check: func(input map[string]any) error {
			if input["TransitGatewayAttachmentId"] == nil {
				return ec2Refusal("MissingParameter", "The request must contain the parameter TransitGatewayAttachmentId.")
			}
			return nil
		}, AuthorizeEach: transitAttachmentAndTable,
		Record: func(q *request, tx *sql.Tx, r *row) error {
			table, err := transitRow(tx, q.region, transitTableKind, dataText(q.input["TransitGatewayRouteTableId"]))
			if err != nil {
				return err
			}
			if table.Document["TransitGatewayId"] != r.Document["TransitGatewayId"] {
				return invalid("%s and %s belong to different transit gateways.", r.ID, table.ID)
			}
			return record(tx, r, table.ID)
		}, Answer: func(q *request, r row) map[string]any {
			item := transitAttached(r)
			item["TransitGatewayRouteTableId"], item["State"] = q.input["TransitGatewayRouteTableId"], state
			return map[string]any{member: item}
		}}
}

func transitAttachmentAndTable(q *request) []string {
	arns := q.ec2ARNs("transit-gateway-route-table/" + dataText(q.input["TransitGatewayRouteTableId"]))
	if attachment := dataText(q.input["TransitGatewayAttachmentId"]); attachment != "" {
		arns = append(arns, q.ec2ARNs("transit-gateway-attachment/"+attachment)...)
	}
	return arns
}

// transitAttached names an attachment and its resource, as every association,
// propagation and route does.
func transitAttached(attachment row) map[string]any {
	return map[string]any{"TransitGatewayAttachmentId": attachment.ID, "ResourceId": attachment.Document["ResourceId"], "ResourceType": attachment.Document["ResourceType"]}
}

func associateTransitTable(_ *sql.Tx, r *row, table string) error {
	if associated := refValues(r.Document, "Association.TransitGatewayRouteTableId"); len(associated) > 0 {
		return ec2Refusal("Resource.AlreadyAssociated", "%s is already associated with %s.", r.ID, associated[0])
	}
	r.Document["Association"] = map[string]any{"TransitGatewayRouteTableId": table, "State": "associated"}
	return nil
}

func disassociateTransitTable(_ *sql.Tx, r *row, table string) error {
	if !slices.Contains(refValues(r.Document, "Association.TransitGatewayRouteTableId"), table) {
		return ec2Refusal("InvalidAssociationID.NotFound", "%s is not associated with %s.", r.ID, table)
	}
	delete(r.Document, "Association")
	return nil
}

func enableTransitPropagation(_ *sql.Tx, r *row, table string) error {
	tables, _ := r.Document["Propagations"].([]any)
	if slices.Contains(tables, any(table)) {
		return ec2Refusal("TransitGatewayRouteTablePropagation.Duplicate", "%s already propagates to %s.", r.ID, table)
	}
	r.Document["Propagations"] = append(tables, table)
	return nil
}

func disableTransitPropagation(_ *sql.Tx, r *row, table string) error {
	if !dropTransitPropagation(*r, table) {
		return ec2Refusal("TransitGatewayRouteTablePropagation.NotFound", "%s does not propagate to %s.", r.ID, table)
	}
	return nil
}

// transitLinks lists the attachments whose member at path names the route table
// of the request.
func transitLinks(name, element, state, path string) Op {
	return Op{Name: name, Kind: List, Resource: transitAttachmentKind, Element: element, ListRequiresWildcard: true, Accept: []string{"TransitGatewayRouteTableId"},
		Filters: map[string]string{"resource-id": "ResourceId", "resource-type": "ResourceType", "transit-gateway-attachment-id": "TransitGatewayAttachmentId"},
		Keep: func(input, document map[string]any) bool {
			return slices.Contains(refValues(document, path), dataText(input["TransitGatewayRouteTableId"]))
		},
		Answer: func(_ *request, r row) map[string]any {
			item := transitAttached(r)
			item["State"] = state
			return item
		},
		// An unknown route table is an error, told only to a caller who may list.
		Handle: func(q *request) (map[string]any, error) {
			out, err := q.list()
			if err == nil {
				_, err = transitRow(q.readStore(), q.region, transitTableKind, dataText(q.input["TransitGatewayRouteTableId"]))
			}
			return out, err
		}}
}

// transitAttachmentPropagations lists the route tables that an attachment
// propagates to. The list selects by the tables that the attachment names, and
// authorizes the caller before anything about the attachment is told.
func transitAttachmentPropagations(q *request) (map[string]any, error) {
	attachment, missing := transitRow(q.readStore(), q.region, transitAttachmentKind, dataText(q.input["TransitGatewayAttachmentId"]))
	q.input["TransitGatewayAttachmentId"] = attachment.Document["Propagations"]
	out, err := q.list()
	if err == nil {
		err = missing
	}
	return out, err
}

// transitRouteOp changes a static route of a route table and answers with it.
func transitRouteOp(name string, record func(q *request, tx *sql.Tx, r *row) error, more ...string) Op {
	return Op{Name: name, Kind: Update, Resource: transitTableKind, Lookup: "TransitGatewayRouteTableId", By: "id",
		Accept: append([]string{"DestinationCidrBlock"}, more...), AuthorizeEach: transitAttachmentAndTable, Record: record,
		Answer: func(q *request, r row) map[string]any {
			routes, _ := r.Document["StaticRoutes"].([]any)
			if at := transitStaticRoute(routes, q.input["DestinationCidrBlock"]); at >= 0 {
				return map[string]any{"Route": routes[at]}
			}
			return map[string]any{"Route": map[string]any{"DestinationCidrBlock": q.input["DestinationCidrBlock"], "Type": "static", "State": "deleted"}}
		}}
}

func transitStaticRoute(routes []any, destination any) int {
	return slices.IndexFunc(routes, func(item any) bool {
		route, _ := item.(map[string]any)
		return route["DestinationCidrBlock"] == destination
	})
}

func putTransitRoute(replace bool) func(q *request, tx *sql.Tx, r *row) error {
	return func(q *request, tx *sql.Tx, r *row) error {
		if _, err := ec2CIDR("DestinationCidrBlock", q.input["DestinationCidrBlock"]); err != nil {
			return err
		}
		blackhole, _ := q.input["Blackhole"].(bool)
		if target := dataText(q.input["TransitGatewayAttachmentId"]); blackhole == (target != "") {
			return ec2Refusal("InvalidParameterCombination", "Send either TransitGatewayAttachmentId or Blackhole=true.")
		}
		route := map[string]any{"DestinationCidrBlock": q.input["DestinationCidrBlock"], "Type": "static", "State": "blackhole"}
		if !blackhole {
			attachment, err := transitRow(tx, q.region, transitAttachmentKind, dataText(q.input["TransitGatewayAttachmentId"]))
			if err != nil {
				return err
			}
			if attachment.Document["TransitGatewayId"] != r.Document["TransitGatewayId"] {
				return invalid("%s and %s belong to different transit gateways.", attachment.ID, r.ID)
			}
			if err := transitVPCOnly(q, attachment, nil); err != nil {
				return err
			}
			route["State"], route["TransitGatewayAttachments"] = "active", []any{transitAttached(attachment)}
		}
		routes, _ := r.Document["StaticRoutes"].([]any)
		at := transitStaticRoute(routes, route["DestinationCidrBlock"])
		switch {
		case replace && at < 0:
			return ec2Refusal("InvalidRoute.NotFound", "The route table has no static route to this block.")
		case replace:
			routes[at] = route
		case at >= 0:
			return ec2Refusal("RouteAlreadyExists", "The route table already has a static route to this block.")
		case len(routes) >= transitStaticRoutes:
			return ec2Refusal("RouteLimitExceeded", "A transit gateway route table keeps at most %d static routes.", transitStaticRoutes)
		default:
			routes = append(routes, route)
		}
		r.Document["StaticRoutes"] = routes
		return nil
	}
}

func dropTransitRoute(q *request, _ *sql.Tx, r *row) error {
	routes, _ := r.Document["StaticRoutes"].([]any)
	at := transitStaticRoute(routes, q.input["DestinationCidrBlock"])
	if at < 0 {
		return ec2Refusal("InvalidRoute.NotFound", "The route table has no static route to this block.")
	}
	r.Document["StaticRoutes"] = slices.Delete(slices.Clone(routes), at, at+1)
	return nil
}

// transitVPCAttachment is the attachment of a VPC to a transit gateway, or to
// any one for gateway "", or false.
func transitVPCAttachment(db querier, region, gateway, vpc string) (row, bool, error) {
	attachments, err := listRegion(db, ec2Model, region, transitAttachmentKind)
	for _, attachment := range attachments {
		if attachment.Document["VpcId"] == vpc && (gateway == "" || attachment.Document["TransitGatewayId"] == gateway) {
			return attachment, true, nil
		}
	}
	return row{}, false, err
}

// EC2SubnetAttachment names the transit gateway attachment that uses a subnet,
// or "". The native EC2 store refuses to delete a subnet that has one.
func EC2SubnetAttachment(db querier, region, subnet string) (string, error) {
	attachments, err := listRegion(db, ec2Model, region, transitAttachmentKind)
	for _, attachment := range attachments {
		if slices.Contains(refValues(attachment.Document, "SubnetIds[]"), subnet) {
			return attachment.ID, nil
		}
	}
	return "", err
}

// transitRoute is one route of a transit gateway route table with the official
// document that describes it.
type transitRoute struct {
	prefix   netip.Prefix
	document map[string]any
}

// transitRoutes is the content of a route table, in the order of the blocks: its
// static routes, blackhole once their attachment is gone, and the CIDR blocks of
// the VPCs whose attachments propagate to it. A Direct Connect gateway that
// propagates brings no route, because no BGP session exists.
// https://docs.aws.amazon.com/vpc/latest/tgw/how-transit-gateways-work.html#tgw-route-evaluation-overview
func transitRoutes(db querier, table row) ([]transitRoute, error) {
	attachments, err := listRegion(db, ec2Model, table.Region, transitAttachmentKind)
	if err != nil {
		return nil, err
	}
	routes, static, live := []transitRoute{}, map[netip.Prefix]bool{}, map[string]bool{}
	for _, attachment := range attachments {
		live[attachment.ID] = true
	}
	items, _ := table.Document["StaticRoutes"].([]any)
	for _, item := range items {
		stored, _ := item.(map[string]any)
		prefix, err := ec2CIDR("A stored route", stored["DestinationCidrBlock"])
		if err != nil {
			return nil, err
		}
		route := maps.Clone(stored)
		for _, attachment := range refValues(route, "TransitGatewayAttachments[].TransitGatewayAttachmentId") {
			if !live[attachment] {
				route["State"] = "blackhole"
			}
		}
		static[prefix] = true
		routes = append(routes, transitRoute{prefix, route})
	}
	propagated := []netip.Prefix{}
	for _, attachment := range attachments {
		if !slices.Contains(refValues(attachment.Document, "Propagations[]"), table.ID) {
			continue
		}
		vpc, _, err := cwanReadEC2(db, table.Region, dataText(attachment.Document["VpcId"]))
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(vpc.Blocks, func(prefix netip.Prefix) bool { return slices.ContainsFunc(propagated, prefix.Overlaps) }) {
			continue // No block of a VPC that overlaps an earlier one appears.
		}
		for _, prefix := range vpc.Blocks {
			propagated = append(propagated, prefix)
			if !static[prefix] {
				routes = append(routes, transitRoute{prefix, map[string]any{"DestinationCidrBlock": prefix.String(), "Type": "propagated", "State": "active",
					"TransitGatewayAttachments": []any{transitAttached(attachment)}}})
			}
		}
	}
	slices.SortFunc(routes, func(a, b transitRoute) int { return a.prefix.Compare(b.prefix) })
	return routes, nil
}
