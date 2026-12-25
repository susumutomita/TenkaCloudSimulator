package catalog

import (
	"database/sql"
	"strings"
)

// Egress-only internet gateways: the target of the IPv6 routes of a VPC that let
// only the VPC start a connection. It is a record, and no packet leaves through it.
// https://docs.aws.amazon.com/vpc/latest/userguide/egress-only-internet-gateway.html
const egressGatewayKind = "egressOnlyInternetGateway"

var egressGatewayResources = []*Resource{{
	Kind: egressGatewayKind, Shape: "EgressOnlyInternetGateway", ID: "hex:17:eigw-", IDMember: "EgressOnlyInternetGatewayId",
	ARN: "arn:{partition}:ec2:{region}:{account}:egress-only-internet-gateway/{id}", Missing: "InvalidEgressOnlyInternetGatewayId.NotFound",
	Limit: 5, TagOnCreate: "CreateTags",
}}

var egressGatewayOps = []Op{
	{Name: "CreateEgressOnlyInternetGateway", Kind: Create, Resource: egressGatewayKind, Accept: []string{"VpcId"},
		AuthorizeEach: func(q *request) []string {
			return append(q.ec2KindARNs("egress-only-internet-gateway", "*"), q.ec2KindARNs("vpc", dataText(q.input["VpcId"]))...)
		},
		Record: func(q *request, tx *sql.Tx, r *row) error {
			vpc := dataText(q.input["VpcId"])
			if _, err := ec2Native(tx, q.region, "VPC", vpc, "InvalidVpcID.NotFound"); err != nil {
				return err
			}
			if other, err := egressGatewayOf(tx, q.region, vpc); err != nil {
				return err
			} else if other != "" {
				return ec2Refusal("Resource.AlreadyAssociated", "The VPC %s already has the egress-only internet gateway %s.", vpc, other)
			}
			r.Document["Attachments"] = []any{map[string]any{"State": "attached", "VpcId": vpc}}
			return nil
		}},
	ec2Describe("DescribeEgressOnlyInternetGateways", egressGatewayKind, "EgressOnlyInternetGatewayIds", map[string]string{}),
	{Name: "DeleteEgressOnlyInternetGateway", Kind: Delete, Resource: egressGatewayKind, Lookup: "EgressOnlyInternetGatewayId", By: "id", Answer: func(*request, row) map[string]any {
		return map[string]any{"ReturnCode": true}
	}},
}

var egressGatewayBounds = []string{
	"An egress-only internet gateway is a record of one VPC that EC2 created, for IPv6 routes; no packet leaves through it. A VPC has at most one and a Region 5, as in AWS. The VPC cannot be deleted before it, and its routes are blackhole after it is deleted.",
}

func egressGatewayVPC(r row) string {
	return strings.Join(refValues(r.Document, "Attachments[].VpcId"), "")
}

// egressGatewayOf is the egress-only internet gateway of a VPC, or "".
func egressGatewayOf(db querier, region, vpc string) (string, error) {
	rows, err := listRegion(db, ec2Model, region, egressGatewayKind)
	for _, r := range rows {
		if egressGatewayVPC(r) == vpc {
			return r.ID, nil
		}
	}
	return "", err
}
