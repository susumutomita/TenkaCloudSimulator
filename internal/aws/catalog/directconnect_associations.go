package catalog

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// Associations of a Direct Connect gateway with a virtual private gateway or a
// transit gateway of EC2, and the proposals that ask for one. Every Region sees
// them, like the Direct Connect gateway. No circuit, router or BGP session
// exists, so an association keeps the documented initial state associating, with
// the reason in stateChangeError: no prefix is announced and nothing is forwarded.
//
// https://docs.aws.amazon.com/directconnect/latest/UserGuide/direct-connect-gateways.html
const (
	directConnectModel       = "directconnect"
	directConnectAssociation = "association"
	directConnectProposal    = "proposal"

	directConnectAllow    = "addAllowedPrefixesToDirectConnectGateway"
	directConnectDisallow = "removeAllowedPrefixesToDirectConnectGateway"
	directConnectOverride = "overrideAllowedPrefixesToDirectConnectGateway"
	directConnectAllowed  = "allowedPrefixesToDirectConnectGateway"
	directConnectExisting = "existingAllowedPrefixesToDirectConnectGateway"
	directConnectWanted   = "requestedAllowedPrefixesToDirectConnectGateway"

	directConnectNoCircuit = "The simulator has no Direct Connect circuit, router or BGP session: it announces no prefix and forwards nothing over Direct Connect."

	// Quotas of "Direct Connect quotas" in the user guide.
	transitDirectConnects = 20  // Direct Connect gateways per transit gateway
	directConnectPrefixes = 200 // prefixes from a transit gateway to on premises; applied to a virtual private gateway too

	// How long the user guide keeps a proposal: until it expires, and once it is
	// accepted. The stored member visibleUntil holds the end.
	directConnectProposalLife = 7 * 24 * time.Hour
	directConnectAcceptedLife = 3 * 24 * time.Hour
)

// directConnectJoins are the gateways that an association joins, by the prefix
// of their ID, with the quota of one Direct Connect gateway.
var directConnectJoins = map[string]struct {
	kind, name string
	quota      int
}{
	"vgw": {vpnGatewayKind, "virtualPrivateGateway", 20},
	"tgw": {transitGatewayKind, "transitGateway", 6},
}

// The service authorization reference has no resource type for associations and
// proposals: their ARNs are storage identities under the dx-gateway, which no
// answer shows and directConnectTaggable keeps out of the tag operations.
var directConnectAssociationResources = []*Resource{
	{Kind: directConnectAssociation, Shape: "DirectConnectGatewayAssociation", ID: "uuid", Global: true, IDMember: "associationId",
		ARN:   "arn:{partition}:directconnect::{account}:dx-gateway/{member:directConnectGatewayId}/association/{id}",
		Limit: 100, RefIDs: map[string]string{"directConnectGatewayId": "gateway"}},
	{Kind: directConnectProposal, Shape: "DirectConnectGatewayAssociationProposal", ID: "uuid", Global: true, IDMember: "proposalId",
		ARN:   "arn:{partition}:directconnect::{account}:dx-gateway/{member:directConnectGatewayId}/proposal/{id}",
		Limit: 100, Generate: map[string]any{"proposalState": "requested", "directConnectGatewayOwnerAccount": "$account"}},
}

var directConnectAssociationOps = []Op{
	{Name: "CreateDirectConnectGatewayAssociation", Kind: Create, Resource: directConnectAssociation, Accept: []string{"gatewayId", "virtualGatewayId", directConnectAllow},
		Check: directConnectOneGateway, AuthorizeEach: directConnectNamed("gateway"), Record: directConnectAssociate},
	{Name: "DescribeDirectConnectGatewayAssociations", Kind: List, Resource: directConnectAssociation, Offer: []string{"directConnectGatewayId"}, Check: directConnectAssociationQuery, AuthorizeEach: directConnectNamed("gateway"),
		// The reference lets virtualGatewayId name a transit gateway here, too.
		Filters: map[string]string{"associationId": "associationId", "directConnectGatewayId": "directConnectGatewayId", "associatedGatewayId": "associatedGateway.id", "virtualGatewayId": "associatedGateway.id"}},
	{Name: "UpdateDirectConnectGatewayAssociation", Kind: Update, Resource: directConnectAssociation, Lookup: "associationId", By: "id", Accept: []string{directConnectAllow, directConnectDisallow},
		Check: directConnectPrefixChange, AuthorizeResource: directConnectAnything, Record: directConnectChange},
	{Name: "DeleteDirectConnectGatewayAssociation", Kind: Delete, Resource: directConnectAssociation, Lookup: "associationId", LookupAlt: []string{"virtualGatewayId"},
		Match: []string{"directConnectGatewayId", "virtualGatewayId"}, Check: directConnectAssociationNamed, Record: directConnectLeave, Set: map[string]any{"associationState": "disassociated"},
		AuthorizeResource: func(_ *request, own string) string {
			gateway, _, _ := strings.Cut(own, "/"+directConnectAssociation+"/")
			return gateway
		}},

	{Name: "CreateDirectConnectGatewayAssociationProposal", Kind: Create, Resource: directConnectProposal, Accept: []string{"gatewayId", directConnectAllow, directConnectDisallow},
		AuthorizeEach: directConnectNamed("gateway"), Record: directConnectPropose},
	{Name: "DescribeDirectConnectGatewayAssociationProposals", Kind: List, Resource: directConnectProposal, AuthorizeEach: directConnectNamed("gateway"),
		Filters: map[string]string{"proposalId": "proposalId", "directConnectGatewayId": "directConnectGatewayId", "associatedGatewayId": "associatedGateway.id"}},
	{Name: "AcceptDirectConnectGatewayAssociationProposal", Kind: Update, Resource: directConnectProposal, Lookup: "proposalId", By: "id", Match: []string{"directConnectGatewayId"},
		AuthorizeEach: directConnectNamed("gateway"), Handle: directConnectAccept},
	{Name: "DeleteDirectConnectGatewayAssociationProposal", Kind: Delete, Resource: directConnectProposal, Lookup: "proposalId", By: "id",
		AuthorizeResource: directConnectAnything, CheckDelete: directConnectPending, Set: map[string]any{"proposalState": "deleted"}},
}

// directConnectAnything is the resource of the actions for which the service
// authorization reference lists none.
func directConnectAnything(*request, string) string { return "*" }

func directConnectRefusal(format string, args ...any) error {
	return Failure(directConnectFault, fmt.Sprintf(format, args...))
}

func directConnectTaggable(in map[string]any) error {
	if _, id, _ := strings.Cut(dataText(in["resourceArn"]), ":dx-gateway/"); strings.Contains(id, "/") {
		return directConnectRefusal("Gateway associations and association proposals have no ARN and cannot be tagged.")
	}
	return nil
}

func directConnectOneGateway(in map[string]any) error {
	gateway, virtual := dataText(in["gatewayId"]), dataText(in["virtualGatewayId"])
	if (gateway == "") == (virtual == "") || virtual != "" && !strings.HasPrefix(virtual, "vgw-") {
		return directConnectRefusal("Specify gatewayId, or virtualGatewayId with the ID of a virtual private gateway.")
	}
	return nil
}

func directConnectAssociationQuery(in map[string]any) error {
	for _, member := range []string{"associationId", "directConnectGatewayId", "associatedGatewayId", "virtualGatewayId"} {
		if dataText(in[member]) != "" {
			return nil
		}
	}
	return directConnectRefusal("Specify associationId, associatedGatewayId, directConnectGatewayId or virtualGatewayId.")
}

func directConnectAssociationNamed(in map[string]any) error {
	if dataText(in["associationId"]) == "" && (dataText(in["virtualGatewayId"]) == "" || dataText(in["directConnectGatewayId"]) == "") {
		return directConnectRefusal("Specify associationId, or virtualGatewayId and directConnectGatewayId.")
	}
	return nil
}

func directConnectPrefixChange(in map[string]any) error {
	if dataText(in["associationId"]) == "" || len(refItems(in, directConnectAllow+"[]"))+len(refItems(in, directConnectDisallow+"[]")) == 0 {
		return directConnectRefusal("Specify associationId and the prefixes to add or remove.")
	}
	return nil
}

func directConnectPending(_ querier, r row) error {
	if r.Document["proposalState"] != "requested" {
		return directConnectRefusal("The proposal is accepted and cannot be deleted; delete the association instead.")
	}
	return nil
}

// directConnectDrop deletes the associations or proposals that are selected.
func directConnectDrop(tx *sql.Tx, kind string, selected func(map[string]any) bool) error {
	rows, err := listKind(tx, directConnectModel, kind)
	for _, r := range rows {
		if selected(r.Document) {
			if err := deleteRow(tx, r); err != nil {
				return err
			}
		}
	}
	return err
}

// directConnectExpire ends the proposals whose time is over before an operation
// on proposals reads them.
func (q *request) directConnectExpire() error {
	if q.op.Resource != directConnectProposal {
		return nil
	}
	return q.commit(func(tx *sql.Tx) error {
		return directConnectDrop(tx, directConnectProposal, func(document map[string]any) bool {
			end, dated := eksTime(document["visibleUntil"])
			return dated && !q.now().Before(end)
		})
	})
}

// directConnectForget deletes the proposals for a deleted Direct Connect gateway.
func directConnectForget(_ *request, tx *sql.Tx, r *row) error {
	return directConnectDrop(tx, directConnectProposal, func(document map[string]any) bool { return document["directConnectGatewayId"] == r.ID })
}

// directConnectGateway reads the Direct Connect gateway of an association or
// proposal.
func directConnectGateway(tx querier, r row) (row, error) {
	id := dataText(r.Document["directConnectGatewayId"])
	gateway, err := findBy(tx, r.Service, r.Region, "gateway", "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return gateway, directConnectRefusal("The Direct Connect gateway %s does not exist.", clip(id))
	}
	return gateway, err
}

// directConnectTarget finds the virtual private gateway or transit gateway with
// an ID in any Region of the account.
func directConnectTarget(tx querier, id string) (row, error) {
	prefix, _, _ := strings.Cut(id, "-")
	found, err := listWhere(tx, "service=? AND kind=? AND id=?", ec2Model, directConnectJoins[prefix].kind, id)
	switch {
	case err != nil:
		return row{}, err
	case len(found) == 0:
		return row{}, directConnectRefusal("This account has no virtual private gateway or transit gateway %s.", clip(id))
	case found[0].Kind == vpnGatewayKind && vpnGatewayVPC(found[0]) == "":
		return row{}, directConnectRefusal("The virtual private gateway %s must be attached to a VPC.", id)
	}
	return found[0], nil
}

func (q *request) directConnectAssociated(target row) map[string]any {
	prefix, _, _ := strings.Cut(target.ID, "-")
	return map[string]any{"id": target.ID, "type": directConnectJoins[prefix].name, "ownerAccount": q.e.cfg.Account, "region": target.Region}
}

// directConnectVPC is the CIDR blocks of the VPC of a virtual private gateway.
func directConnectVPC(tx querier, gateway row) ([]netip.Prefix, error) {
	vpc, _, err := cwanReadEC2(tx, gateway.Region, vpnGatewayVPC(gateway))
	return vpc.Blocks, err
}

// directConnectBlocks reads the CIDR blocks of a list of prefixes.
func directConnectBlocks(in map[string]any, member string) ([]string, error) {
	blocks := []string{}
	for _, item := range refItems(in, member+"[]") {
		prefix, _ := item.(map[string]any)
		block, err := netip.ParsePrefix(dataText(prefix["cidr"]))
		if err != nil || block != block.Masked() || block.Addr().Is4In6() || block.Addr().Is6() && block.Bits() > 64 {
			return nil, directConnectRefusal("%s: each cidr must be one IPv4 CIDR block, or an IPv6 CIDR block of /64 or shorter, without host bits.", member)
		}
		if blocks = append(blocks, block.String()); len(blocks) > directConnectPrefixes {
			break
		}
	}
	return blocks, nil
}

// directConnectList changes a list of allowed prefixes. It can become empty: a
// proposal may leave the prefixes to the acceptance, and directConnectAdmit
// refuses an association that needs some.
func directConnectList(current, add, remove []string) ([]any, error) {
	if len(add) > directConnectPrefixes || len(remove) > directConnectPrefixes || len(current)+len(add)-len(remove) > directConnectPrefixes {
		return nil, &fault{kind: "limit", message: fmt.Sprintf("An association allows at most %d prefixes.", directConnectPrefixes)}
	}
	blocks, err := listedChange("allowed prefix", current, add, remove)
	if err != nil {
		return nil, err
	}
	list := make([]any, len(blocks))
	for i, block := range blocks {
		list[i] = map[string]any{"cidr": block}
	}
	return list, nil
}

// directConnectRequested is the list of allowed prefixes that a request makes of
// the one that an association has. A new association with a virtual private
// gateway allows the CIDR block of its VPC unless the request names prefixes.
func (q *request) directConnectRequested(tx querier, target row, association *row) ([]any, error) {
	add, err := directConnectBlocks(q.input, directConnectAllow)
	if err != nil {
		return nil, err
	}
	remove, err := directConnectBlocks(q.input, directConnectDisallow)
	if err != nil {
		return nil, err
	}
	var current []string
	if association != nil {
		current = refValues(association.Document, directConnectAllowed+"[].cidr")
	} else if len(add) == 0 && target.Kind == vpnGatewayKind {
		blocks, err := directConnectVPC(tx, target)
		if err != nil {
			return nil, err
		}
		for _, block := range blocks {
			add = append(add, block.String())
		}
	}
	return directConnectList(current, add, remove)
}

// directConnectAdmit checks an association against the documented rules and
// against the other associations, in the transaction that writes it.
// https://docs.aws.amazon.com/directconnect/latest/UserGuide/virtualgateways.html
// https://docs.aws.amazon.com/directconnect/latest/UserGuide/direct-connect-transit-gateways.html
func directConnectAdmit(tx querier, r, target row) error {
	gateway, err := directConnectGateway(tx, r)
	if err != nil {
		return err
	}
	associations, err := listKind(tx, r.Service, r.Kind)
	if err != nil {
		return err
	}
	beside, elsewhere := []string{}, 0
	allowed := map[string][]string{}
	for _, other := range associations {
		joined, _ := other.Document["associatedGateway"].(map[string]any)
		id := dataText(joined["id"])
		here := other.Document["directConnectGatewayId"] == gateway.ID
		switch {
		case other.ID == r.ID || !here && id != target.ID:
		case here && id == target.ID:
			return directConnectRefusal("%s is already associated with the Direct Connect gateway by %s.", id, other.ID)
		case id == target.ID && target.Kind == vpnGatewayKind:
			return directConnectRefusal("%s is already associated with another Direct Connect gateway.", id)
		case id == target.ID:
			elsewhere++
		case id[:min(len(id), 3)] != target.ID[:3]:
			return directConnectRefusal("The Direct Connect gateway is associated with %s; it takes either virtual private gateways or transit gateways.", id)
		default:
			beside = append(beside, id)
			allowed[id] = refValues(other.Document, directConnectAllowed+"[].cidr")
		}
	}
	quota := directConnectJoins[target.ID[:3]].quota
	if len(beside) >= quota || elsewhere >= transitDirectConnects {
		return &fault{kind: "limit", message: fmt.Sprintf("A Direct Connect gateway takes at most %d gateways of this type, and a transit gateway %d Direct Connect gateways.", quota, transitDirectConnects)}
	}
	if target.Kind == vpnGatewayKind {
		blocks, err := directConnectVPC(tx, target)
		if err != nil {
			return err
		}
		overlap, err := directConnectOverlap(tx, blocks, beside)
		if err == nil && overlap != "" {
			err = directConnectRefusal("The VPC of %s overlaps another one on the Direct Connect gateway: %s.", target.ID, overlap)
		}
		return err
	}
	// A transit gateway has no other source of prefixes.
	if len(refItems(r.Document, directConnectAllowed+"[]")) == 0 {
		return directConnectRefusal("The association with a transit gateway needs at least one allowed prefix.")
	}
	asn, _ := Number(lookupPath(target.Document, "Options.AmazonSideAsn"))
	if own, _ := Number(gateway.Document["amazonSideAsn"]); own == asn {
		return directConnectRefusal("The Direct Connect gateway and the transit gateway must have different ASNs; both have %.0f.", asn)
	}
	interfaces, err := listKind(tx, r.Service, "virtualInterface")
	if err != nil {
		return err
	}
	for _, vif := range interfaces {
		if vif.Document["directConnectGatewayId"] == gateway.ID && vif.Document["virtualInterfaceType"] == "private" {
			return directConnectRefusal("The private virtual interface %s uses the Direct Connect gateway, so it takes no transit gateway.", vif.ID)
		}
	}
	for _, id := range beside {
		peer, err := directConnectTarget(tx, id)
		if err != nil {
			return err
		}
		if theirs, _ := Number(lookupPath(peer.Document, "Options.AmazonSideAsn")); peer.Region != target.Region && theirs == asn {
			return directConnectRefusal("Transit gateways of different Regions need different ASNs on one Direct Connect gateway; %s also has %.0f.", id, asn)
		}
		for _, text := range refValues(r.Document, directConnectAllowed+"[].cidr") {
			block, _ := netip.ParsePrefix(text)
			if slices.ContainsFunc(allowed[id], func(other string) bool { p, err := netip.ParsePrefix(other); return err == nil && p.Overlaps(block) }) {
				return directConnectRefusal("The allowed route %s overlaps one or more existing allowed routes of %s on the Direct Connect gateway.", text, id)
			}
		}
	}
	return nil
}

// directConnectOverlap says which block overlaps a VPC of the virtual private
// gateways, or "".
func directConnectOverlap(tx querier, blocks []netip.Prefix, gateways []string) (string, error) {
	for _, id := range gateways {
		peer, err := directConnectTarget(tx, id)
		if err != nil {
			return "", err
		}
		others, err := directConnectVPC(tx, peer)
		if err != nil {
			return "", err
		}
		for _, block := range blocks {
			if i := slices.IndexFunc(others, block.Overlaps); i >= 0 {
				return fmt.Sprintf("%s and %s of %s overlap", block, others[i], id), nil
			}
		}
	}
	return "", nil
}

// directConnectNeighbors are the other virtual private gateways on the Direct
// Connect gateway of a VPC, which may be in another Region.
func directConnectNeighbors(tx querier, region, vpc string) ([]string, error) {
	gateway, err := attachedVPNGateway(tx, region, vpc)
	if gateway == "" || err != nil {
		return nil, err
	}
	associations, err := listKind(tx, directConnectModel, directConnectAssociation)
	i := slices.IndexFunc(associations, func(r row) bool { return r.Document["virtualGatewayId"] == gateway })
	if i < 0 {
		return nil, err
	}
	var out []string
	for j, r := range associations {
		if other := dataText(r.Document["virtualGatewayId"]); j != i && other != "" && r.Document["directConnectGatewayId"] == associations[i].Document["directConnectGatewayId"] {
			out = append(out, other)
		}
	}
	return out, nil
}

// directConnectBetween is the association of two gateways, or nil.
func directConnectBetween(tx querier, gateway, target string) (*row, error) {
	associations, err := listKind(tx, directConnectModel, directConnectAssociation)
	for i, r := range associations {
		if r.Document["directConnectGatewayId"] == gateway && lookupPath(r.Document, "associatedGateway.id") == target {
			return &associations[i], nil
		}
	}
	return nil, err
}

// directConnectJoin completes and admits a new association. A transit gateway
// gets the attachment that EC2 shows for it.
func (q *request) directConnectJoin(tx *sql.Tx, r *row, target row, allowed []any) error {
	r.Document["directConnectGatewayOwnerAccount"] = q.e.cfg.Account
	r.Document["associationState"], r.Document["stateChangeError"] = "associating", directConnectNoCircuit
	r.Document["associatedGateway"], r.Document[directConnectAllowed] = q.directConnectAssociated(target), allowed
	if target.Kind == vpnGatewayKind {
		// It has one association at most, which a deletion can name by it.
		r.Name = target.ID
		r.Document["virtualGatewayId"], r.Document["virtualGatewayRegion"], r.Document["virtualGatewayOwnerAccount"] = target.ID, target.Region, q.e.cfg.Account
		return directConnectAdmit(tx, *r, target)
	}
	if err := directConnectAdmit(tx, *r, target); err != nil {
		return err
	}
	res := ec2Networking.resource(transitAttachmentKind)
	id := newID(res.ID, "")
	attachment := row{Service: ec2Model, Region: target.Region, Kind: res.Kind, ID: id, Name: id, Tags: map[string]string{},
		ARN: "arn:aws:ec2:" + target.Region + ":" + q.e.cfg.Account + ":transit-gateway-attachment/" + id,
		Document: map[string]any{res.IDMember: id, "TransitGatewayId": target.ID, "TransitGatewayOwnerId": q.e.cfg.Account, "ResourceOwnerId": q.e.cfg.Account,
			"ResourceType": transitDirectConnect, "ResourceId": r.Document["directConnectGatewayId"], "State": "pending", "CreationTime": q.now().Format(time.RFC3339Nano)}}
	if err := joinDefaultTransitTables(q, tx, &attachment); err != nil {
		return err
	}
	return insertNewResource(tx, res, &attachment, nil)
}

func directConnectAssociate(q *request, tx *sql.Tx, r *row) error {
	target, err := directConnectTarget(tx, cmp.Or(dataText(q.input["gatewayId"]), dataText(q.input["virtualGatewayId"])))
	if err != nil {
		return err
	}
	allowed, err := q.directConnectRequested(tx, target, nil)
	if err != nil {
		return err
	}
	return q.directConnectJoin(tx, r, target, allowed)
}

func directConnectChange(q *request, tx *sql.Tx, r *row) error {
	target, err := directConnectTarget(tx, dataText(lookupPath(r.Document, "associatedGateway.id")))
	if err != nil {
		return err
	}
	if r.Document[directConnectAllowed], err = q.directConnectRequested(tx, target, r); err != nil {
		return err
	}
	return directConnectAdmit(tx, *r, target)
}

// directConnectLeave deletes the transit gateway attachment of a deleted
// association.
func directConnectLeave(_ *request, tx *sql.Tx, r *row) error {
	delete(r.Document, "stateChangeError")
	attachments, err := listRegion(tx, ec2Model, dataText(lookupPath(r.Document, "associatedGateway.region")), transitAttachmentKind)
	for _, attachment := range attachments {
		if attachment.Document["TransitGatewayId"] == lookupPath(r.Document, "associatedGateway.id") && attachment.Document["ResourceId"] == r.Document["directConnectGatewayId"] {
			return deleteRow(tx, attachment)
		}
	}
	return err
}

// directConnectPropose completes a proposal. It asks for an association, or for
// other prefixes of the one that exists; the rules of an association are
// checked when it is accepted, because they depend on what exists then.
func directConnectPropose(q *request, tx *sql.Tx, r *row) error {
	gateway, err := directConnectGateway(tx, *r)
	if err != nil {
		return err
	}
	target, err := directConnectTarget(tx, dataText(q.input["gatewayId"]))
	if err != nil {
		return err
	}
	association, err := directConnectBetween(tx, gateway.ID, target.ID)
	if err != nil {
		return err
	}
	r.Document[directConnectExisting] = []any{}
	if association != nil {
		r.Document[directConnectExisting] = association.Document[directConnectAllowed]
	}
	r.Document["associatedGateway"] = q.directConnectAssociated(target)
	r.Document["visibleUntil"] = q.now().Add(directConnectProposalLife).Format(time.RFC3339Nano)
	r.Document[directConnectWanted], err = q.directConnectRequested(tx, target, association)
	return err
}

// directConnectAccept makes the association that a proposal asks for, or gives
// the existing one the prefixes of the proposal.
func directConnectAccept(q *request) (map[string]any, error) {
	proposal, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	if proposal.Document["proposalState"] != "requested" {
		return nil, directConnectRefusal("The proposal is accepted already.")
	}
	var association *row
	if err := q.commit(func(tx *sql.Tx) error {
		target, err := directConnectTarget(tx, dataText(lookupPath(proposal.Document, "associatedGateway.id")))
		if err != nil {
			return err
		}
		allowed, _ := proposal.Document[directConnectWanted].([]any)
		if _, sent := q.input[directConnectOverride]; sent {
			blocks, err := directConnectBlocks(q.input, directConnectOverride)
			if err != nil {
				return err
			}
			if allowed, err = directConnectList(nil, blocks, nil); err != nil {
				return err
			}
		}
		if association, err = directConnectBetween(tx, dataText(proposal.Document["directConnectGatewayId"]), target.ID); err != nil {
			return err
		}
		if association != nil {
			association.Document[directConnectAllowed] = allowed
			if err := directConnectAdmit(tx, *association, target); err != nil {
				return err
			}
			err = updateRow(tx, *association)
		} else {
			association, err = q.directConnectNew(tx, proposal, target, allowed)
		}
		if err != nil {
			return err
		}
		proposal.Document["proposalState"] = "accepted"
		proposal.Document["visibleUntil"] = q.now().Add(directConnectAcceptedLife).Format(time.RFC3339Nano)
		return updateRow(tx, proposal)
	}); err != nil {
		return nil, err
	}
	return map[string]any{"directConnectGatewayAssociation": association.Document}, nil
}

// directConnectNew stores the association that an accepted proposal asks for.
func (q *request) directConnectNew(tx *sql.Tx, proposal, target row, allowed []any) (*row, error) {
	res := q.b.spec.resource(directConnectAssociation)
	id := newID(res.ID, "")
	r := &row{Service: proposal.Service, Region: proposal.Region, Kind: res.Kind, ID: id, Name: id, ARN: q.formatARN(res, id, id, nil), Tags: map[string]string{},
		Document: map[string]any{res.IDMember: id, "directConnectGatewayId": proposal.Document["directConnectGatewayId"]}}
	if err := q.directConnectJoin(tx, r, target, allowed); err != nil {
		return nil, err
	}
	return r, insertNewResource(tx, res, r, nil)
}
