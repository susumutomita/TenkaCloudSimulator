package catalog

import (
	"database/sql"
	"net/netip"
	"slices"
	"strings"
)

const subnetReservationKind = "subnetCidrReservation"

var subnetReservationResources = []*Resource{{
	Kind: subnetReservationKind, Shape: "SubnetCidrReservation", ID: "hex:17:scr-", IDMember: "SubnetCidrReservationId",
	ARN: "arn:{partition}:ec2:{region}:{account}:subnet-cidr-reservation/{id}", Missing: "InvalidSubnetCidrReservationId.NotFound",
	Limit: 1000, LimitCode: "ResourceLimitExceeded", TagOnCreate: "CreateTags",
	Generate: map[string]any{"OwnerId": "$account"},
}}

var subnetReservationOps = []Op{
	{Name: "CreateSubnetCidrReservation", Kind: Create, Resource: subnetReservationKind, Record: reserveSubnetCIDR,
		AuthorizeResource: func(q *request, _ string) string { return q.ec2ARNs("subnet/" + dataText(q.input["SubnetId"]))[0] }},
	{Name: "GetSubnetCidrReservations", Kind: Native, Handle: (*request).ec2SubnetReservations},
	{Name: "DeleteSubnetCidrReservation", Kind: Delete, Resource: subnetReservationKind, Lookup: "SubnetCidrReservationId", By: "id",
		AuthorizeResource: func(*request, string) string { return "*" }},
}

var subnetReservationBounds = []string{
	"A subnet CIDR reservation lies in a block of its subnet and overlaps no other reservation of the VPC. CreateNetworkInterface chooses no address in it; a request can still name one. DeleteSubnet and DisassociateSubnetCidrBlock answer DependencyViolation while the subnet has one there, which is a choice of the simulator. A Region has at most 1,000, also a limit of the simulator.",
}

// reserveSubnetCIDR checks a new reservation against the subnet and its other
// reservations.
// https://docs.aws.amazon.com/vpc/latest/userguide/subnet-cidr-reservation.html
func reserveSubnetCIDR(q *request, tx *sql.Tx, r *row) error {
	id := dataText(r.Document["SubnetId"])
	subnet, err := ec2Native(tx, q.region, "Subnet", id, "InvalidSubnetID.NotFound")
	if err != nil {
		return err
	}
	block, err := netip.ParsePrefix(dataText(r.Document["Cidr"]))
	if err != nil || block != block.Masked() {
		return invalid("Cidr must be a CIDR block without host bits.")
	}
	added, err := EC2CIDRBlocks(tx, q.region)
	if err != nil {
		return err
	}
	blocks, err := ec2Prefixes([]string{subnet.CIDR})
	if err != nil {
		return err
	}
	for _, b := range added {
		if b.Subnet == id {
			blocks = append(blocks, b.Block)
		}
	}
	if !slices.ContainsFunc(blocks, func(b netip.Prefix) bool { return b.Bits() <= block.Bits() && b.Contains(block.Addr()) }) {
		return invalid("The CIDR '%s' is not inside the subnet.", block)
	}
	r.Document["Cidr"] = block.String()
	// Subnets of a VPC do not overlap, so only its own reservations can.
	others, err := subnetReservations(tx, q.region, id)
	if err != nil {
		return err
	}
	for _, other := range others {
		taken, err := netip.ParsePrefix(dataText(other.Document["Cidr"]))
		if err != nil {
			return err
		}
		if taken.Overlaps(block) {
			return ec2Refusal("InvalidSubnet.Conflict", "The CIDR '%s' overlaps the reservation %s.", block, other.ID)
		}
	}
	return nil
}

func (q *request) ec2SubnetReservations() (map[string]any, error) {
	if err := q.authorizeAction("ec2:"+q.op.Name, "*"); err != nil {
		return nil, err
	}
	filters, _ := q.input["Filters"].([]any)
	if err := q.ec2ParseFilters(filters, map[string]string{"reservationType": "ReservationType", "subnet-id": "SubnetId"}); err != nil {
		return nil, err
	}
	id := dataText(q.input["SubnetId"])
	if _, err := ec2Native(q.e.store.db, q.region, "Subnet", id, "InvalidSubnetID.NotFound"); err != nil {
		return nil, err
	}
	rows, err := subnetReservations(q.e.store.db, q.region, id)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		r.Document["Tags"] = q.renderTags("TagList", r.Tags)
	}
	return q.ec2Pages([]string{"SubnetIpv4CidrReservations", "SubnetIpv6CidrReservations"}, rows, func(r row) string {
		if strings.Contains(dataText(r.Document["Cidr"]), ":") {
			return "SubnetIpv6CidrReservations"
		}
		return "SubnetIpv4CidrReservations"
	})
}

func subnetReservations(db querier, region, subnet string) ([]row, error) {
	rows, err := listRegion(db, ec2Model, region, subnetReservationKind)
	return slices.DeleteFunc(rows, func(r row) bool { return r.Document["SubnetId"] != subnet }), err
}

// EC2SubnetUnreserved refuses to take away an address range of a subnet, or all
// of them, while it has a CIDR reservation there.
func EC2SubnetUnreserved(db querier, region, subnet string, taken ...netip.Prefix) error {
	rows, err := subnetReservations(db, region, subnet)
	if err != nil {
		return err
	}
	for _, r := range rows {
		block, err := netip.ParsePrefix(dataText(r.Document["Cidr"]))
		if err != nil {
			return err
		}
		if len(taken) == 0 || slices.ContainsFunc(taken, block.Overlaps) {
			return ec2Refusal("DependencyViolation", "The subnet '%s' has the CIDR reservation %s.", subnet, r.ID)
		}
	}
	return nil
}
