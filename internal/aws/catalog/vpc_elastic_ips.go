package catalog

import (
	"database/sql"
	"net/netip"
	"slices"
)

// Elastic IP addresses. The address keeps its association with a network
// interface, and the listing of the interfaces reads it from here.
// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/elastic-ip-addresses-eip.html
const elasticIPKind = "elasticIp"

// elasticIPPool is a documentation block (RFC 5737), so an address of it is never
// a public address of anybody.
var elasticIPPool = netip.MustParsePrefix("198.51.100.0/24")

var elasticIPResources = []*Resource{{
	Kind: elasticIPKind, Shape: "Address", ID: "hex:17:eipalloc-", IDMember: "AllocationId",
	ARN: "arn:{partition}:ec2:{region}:{account}:elastic-ip/{id}", Missing: "InvalidAllocationID.NotFound",
	// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/elastic-ip-addresses-eip.html#using-instance-addressing-limit
	Limit: 5, LimitCode: "AddressLimitExceeded", TagOnCreate: "CreateTags",
	Generate: map[string]any{"Domain": "vpc", "PublicIpv4Pool": "amazon", "NetworkBorderGroup": "$region"},
}}

var elasticIPOps = []Op{
	{Name: "AllocateAddress", Kind: Create, Resource: elasticIPKind, Accept: []string{"NetworkBorderGroup"}, Record: allocateElasticIP,
		Check: func(input map[string]any) error {
			if input["Domain"] == "standard" || input["PublicIpv4Pool"] != nil && input["PublicIpv4Pool"] != "amazon" {
				return &fault{kind: "unsupported", message: "The simulator allocates only addresses of its own pool, for use in a VPC."}
			}
			return ec2Accepts(input, "AllocateAddress", "Domain", "PublicIpv4Pool", "NetworkBorderGroup", "TagSpecifications")
		}},
	{Name: "DescribeAddresses", Kind: List, Resource: elasticIPKind, ListRequiresWildcard: true, Names: "AllocationIds", Described: true,
		Handle: (*request).elasticIPDescribe, Filters: map[string]string{
			"allocation-id": "AllocationId", "association-id": "AssociationId", "network-border-group": "NetworkBorderGroup",
			"network-interface-id": "NetworkInterfaceId", "network-interface-owner-id": "NetworkInterfaceOwnerId",
			"private-ip-address": "PrivateIpAddress", "public-ip": "PublicIp", "instance-id": "InstanceId"}},
	{Name: "AssociateAddress", Kind: Update, Resource: elasticIPKind, Lookup: "AllocationId", By: "id", Accept: []string{"NetworkInterfaceId", "PrivateIpAddress", "AllowReassociation"},
		AuthorizeEach: func(q *request) []string {
			return append(q.ec2KindARNs("elastic-ip", dataText(q.input["AllocationId"])), q.ec2KindARNs("network-interface", dataText(q.input["NetworkInterfaceId"]))...)
		},
		Check: func(input map[string]any) error {
			if err := refuseMembers(input, "UnsupportedOperation", "no instance of the simulator is in a network that EC2 created; name a network interface.", "InstanceId"); err != nil {
				return err
			}
			if err := ec2Accepts(input, "AssociateAddress", "AllocationId", "NetworkInterfaceId", "PrivateIpAddress", "AllowReassociation"); err != nil {
				return err
			}
			if input["AllocationId"] == nil || input["NetworkInterfaceId"] == nil {
				return ec2Refusal("MissingParameter", "The request must contain the parameters AllocationId and NetworkInterfaceId.")
			}
			return nil
		},
		Record: associateElasticIP,
		Answer: func(_ *request, r row) map[string]any {
			return map[string]any{"AssociationId": r.Document["AssociationId"]}
		}},
	{Name: "DisassociateAddress", Kind: Native, Handle: (*request).elasticIPDisassociate},
	{Name: "ReleaseAddress", Kind: Delete, Resource: elasticIPKind, Lookup: "AllocationId", By: "id", Accept: []string{"NetworkBorderGroup"},
		Check: func(input map[string]any) error {
			if input["AllocationId"] == nil {
				return ec2Refusal("MissingParameter", "The request must contain the parameter AllocationId.")
			}
			return ec2Accepts(input, "ReleaseAddress", "AllocationId", "NetworkBorderGroup")
		},
		Record: func(q *request, _ *sql.Tx, r *row) error {
			if group := q.input["NetworkBorderGroup"]; group != nil && group != q.region {
				return ec2Refusal("InvalidAddress.NotFound", "The address is not in that network border group.")
			}
			if r.Document["AssociationId"] != nil {
				return ec2Refusal("InvalidIPAddress.InUse", "The address %s is in use. Disassociate it before you release it.", dataText(r.Document["PublicIp"]))
			}
			return nil
		}},
}

var elasticIPBounds = []string{
	"AllocateAddress gives the lowest free address of 198.51.100.0/24, a documentation block, so an Elastic IP address is a record that no network routes. It is unique in all Regions of the team, and a Region has at most 5. AssociateAddress maps it to an IPv4 address of a network interface in a VPC with an internet gateway, and DetachInternetGateway answers DependencyViolation while one is mapped. Instances, address pools of your own and recovering a released address are refused.",
}

func allocateElasticIP(q *request, tx *sql.Tx, r *row) error {
	if group := q.input["NetworkBorderGroup"]; group != nil && group != q.region {
		return invalid("The only network border group of the Region is %s.", q.region)
	}
	taken := map[string]bool{}
	for _, region := range q.e.cfg.Regions {
		rows, err := listRegion(tx, ec2Model, region, elasticIPKind)
		if err != nil {
			return err
		}
		for _, other := range rows {
			taken[dataText(other.Document["PublicIp"])] = true
		}
	}
	for address := elasticIPPool.Addr().Next(); elasticIPPool.Contains(address.Next()); address = address.Next() {
		if !taken[address.String()] {
			r.Document["PublicIp"] = address.String()
			return nil
		}
	}
	return ec2Refusal("InsufficientAddressCapacity", "The address block of the simulator has no free address.")
}

func (q *request) elasticIPDescribe() (map[string]any, error) {
	if err := q.authorizeAction("ec2:"+q.op.Name, "*"); err != nil {
		return nil, err
	}
	rows, err := listRegion(q.e.store.db, ec2Model, q.region, elasticIPKind)
	if err != nil {
		return nil, err
	}
	if rows, err = ec2Named(rows, crStrings(q.input["AllocationIds"]), "AllocationId", "InvalidAllocationID.NotFound"); err != nil {
		return nil, err
	}
	if rows, err = ec2Named(rows, crStrings(q.input["PublicIps"]), "PublicIp", "InvalidAddress.NotFound"); err != nil {
		return nil, err
	}
	for _, r := range rows {
		r.Document["Tags"] = q.renderTags("TagList", r.Tags)
	}
	return q.ec2Page("Addresses", rows)
}

// elasticIPsOf lists the addresses that are mapped to a network interface.
func elasticIPsOf(db querier, region, networkInterface string) ([]row, error) {
	rows, err := listRegion(db, ec2Model, region, elasticIPKind)
	return slices.DeleteFunc(rows, func(r row) bool { return r.Document["NetworkInterfaceId"] != networkInterface }), err
}

func associateElasticIP(q *request, tx *sql.Tx, r *row) error {
	target, err := eniFind(tx, q.region, dataText(q.input["NetworkInterfaceId"]))
	if err != nil {
		return err
	}
	if err := eniOwn(target); err != nil {
		return err
	}
	return q.elasticIPMap(tx, r, target)
}

// elasticIPMap maps an address to an interface: to the private address that the
// request names, or else to the primary one. "Reassociation is automatic, but you
// can specify false".
func (q *request) elasticIPMap(tx *sql.Tx, r *row, target row) error {
	private := dataText(q.input["PrivateIpAddress"])
	if private == "" {
		private = dataText(target.Document["PrivateIpAddress"])
	}
	if !slices.Contains(refValues(target.Document, "PrivateIpAddresses[].PrivateIpAddress"), private) {
		return invalid("The interface %s does not have the private IP address %s.", target.ID, clip(private))
	}
	vpc := dataText(target.Document["VpcId"])
	links, err := ec2NativeRows(tx, q.region, "VPCGatewayAttachment")
	if err != nil {
		return err
	}
	attached := false
	for _, link := range links {
		attached = attached || link.VPCID == vpc
	}
	if !attached {
		return ec2Refusal("Gateway.NotAttached", "Network %s is not attached to any internet gateway.", vpc)
	}
	if r.Document["AssociationId"] != nil {
		if r.Document["NetworkInterfaceId"] == target.ID && r.Document["PrivateIpAddress"] == private {
			return nil // "This is an idempotent operation."
		}
		if q.input["AllowReassociation"] == false {
			return ec2Refusal("Resource.AlreadyAssociated", "The address %s is already associated with %s.", dataText(r.Document["PublicIp"]), dataText(r.Document["NetworkInterfaceId"]))
		}
		held, err := eniFind(tx, q.region, dataText(r.Document["NetworkInterfaceId"]))
		if err == nil {
			err = eniOwn(held)
		}
		if err != nil {
			return err
		}
	}
	others, err := elasticIPsOf(tx, q.region, target.ID)
	if err != nil {
		return err
	}
	for _, other := range others {
		if other.ID != r.ID && other.Document["PrivateIpAddress"] == private {
			// "The existing address is disassociated … but remains allocated".
			if err := elasticIPFree(tx, other); err != nil {
				return err
			}
		}
	}
	r.Document["AssociationId"], r.Document["NetworkInterfaceId"] = newID("hex:17:eipassoc-", ""), target.ID
	r.Document["PrivateIpAddress"], r.Document["NetworkInterfaceOwnerId"] = private, q.e.cfg.Account
	return nil
}

// elasticIPFree ends the association of an address, which stays allocated.
func elasticIPFree(tx *sql.Tx, r row) error {
	for _, member := range []string{"AssociationId", "NetworkInterfaceId", "NetworkInterfaceOwnerId", "PrivateIpAddress"} {
		delete(r.Document, member)
	}
	return updateRow(tx, r)
}

func (q *request) elasticIPDisassociate() (map[string]any, error) {
	if err := ec2Accepts(q.input, "DisassociateAddress", "AssociationId"); err != nil {
		return nil, err
	}
	id := dataText(q.input["AssociationId"])
	if id == "" {
		return nil, ec2Refusal("MissingParameter", "The request must contain the parameter AssociationId.")
	}
	find := func(db querier) (row, error) {
		rows, err := listRegion(db, ec2Model, q.region, elasticIPKind)
		if at := slices.IndexFunc(rows, func(r row) bool { return r.Document["AssociationId"] == id }); at >= 0 {
			return rows[at], err
		}
		return row{}, err
	}
	known, err := find(q.e.store.db)
	if err != nil {
		return nil, err
	}
	arns := q.ec2KindARNs("elastic-ip", "*")
	if known.ID != "" {
		arns = append(q.ec2KindARNs("elastic-ip", known.ID), q.ec2KindARNs("network-interface", dataText(known.Document["NetworkInterfaceId"]))...)
	}
	if err := q.plAuthorize(arns); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		r, err := find(tx)
		if err != nil {
			return err
		}
		// An association has one address and one interface for its whole life, so
		// what was authorized is what is found here.
		if r.ID == "" || known.ID == "" {
			return ec2Refusal("InvalidAssociationID.NotFound", "The association ID '%s' does not exist", clip(id))
		}
		held, err := eniFind(tx, q.region, dataText(r.Document["NetworkInterfaceId"]))
		if err != nil {
			return err
		}
		if err := eniOwn(held); err != nil {
			return err
		}
		return elasticIPFree(tx, r)
	})
}

// EC2MappedAddress names an Elastic IP address that is mapped to an interface of
// a VPC, or "". The native EC2 store keeps the internet gateway of such a VPC.
func EC2MappedAddress(db querier, region, vpc string) (string, error) {
	addresses, err := listRegion(db, ec2Model, region, elasticIPKind)
	if err != nil {
		return "", err
	}
	for _, address := range addresses {
		if id := dataText(address.Document["NetworkInterfaceId"]); id != "" {
			held, err := eniFind(db, region, id)
			if err != nil {
				return "", err
			}
			if held.Document["VpcId"] == vpc {
				return dataText(address.Document["PublicIp"]), nil
			}
		}
	}
	return "", nil
}
