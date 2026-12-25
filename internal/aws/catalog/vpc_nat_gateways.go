package catalog

import (
	"database/sql"
	"maps"
	"slices"
)

// NAT gateways: a network interface of a subnet that EC2 created, for a public
// gateway with an Elastic IP address, that the routes of the VPC can name. It is
// a record: it translates no address and carries no traffic.
// https://docs.aws.amazon.com/vpc/latest/userguide/vpc-nat-gateway.html
const (
	natGatewayKind = "natGateway"
	natInterface   = "nat_gateway"
	// natGatewaysPerZone is the AWS quota.
	natGatewaysPerZone = 5
)

var natGatewayResources = []*Resource{{
	Kind: natGatewayKind, Shape: "NatGateway", ID: "hex:17:nat-", IDMember: "NatGatewayId",
	ARN: "arn:{partition}:ec2:{region}:{account}:natgateway/{id}", Missing: "NatGatewayNotFound",
	TagOnCreate: "CreateTags",
	Generate:    map[string]any{"CreateTime": "$now", "State": "available", "ConnectivityType": "public", "AvailabilityMode": "zonal"},
}}

var natGatewayOps = []Op{
	{Name: "CreateNatGateway", Kind: Create, Resource: natGatewayKind, Accept: []string{"AllocationId", "PrivateIpAddress"}, Check: natGatewayInput, Record: (*request).natGatewayPlace,
		AuthorizeEach: func(q *request) []string {
			arns := append(q.ec2KindARNs("natgateway", "*"), q.ec2KindARNs("subnet", dataText(q.input["SubnetId"]))...)
			if id := dataText(q.input["AllocationId"]); id != "" {
				arns = append(arns, q.ec2KindARNs("elastic-ip", id)...)
			}
			return arns
		}},
	ec2Describe("DescribeNatGateways", natGatewayKind, "NatGatewayIds", map[string]string{
		"nat-gateway-id": "NatGatewayId", "state": "State", "subnet-id": "SubnetId", "vpc-id": "VpcId"}),
	{Name: "DeleteNatGateway", Kind: Delete, Resource: natGatewayKind, Lookup: "NatGatewayId", By: "id", Record: func(q *request, tx *sql.Tx, r *row) error {
		for _, id := range refValues(r.Document, "NatGatewayAddresses[].NetworkInterfaceId") {
			held, err := eniFind(tx, q.region, id)
			if err != nil {
				return err
			}
			if err := q.eniForget(tx, held); err != nil {
				return err
			}
			if err := deleteRow(tx, held); err != nil {
				return err
			}
		}
		return nil
	}},
}

var natGatewayBounds = []string{
	"A NAT gateway is a record that translates no address and carries no traffic. It has a network interface in a subnet that EC2 created, which only DeleteNatGateway removes, and a public one the Elastic IP address that the request names. It is available at once, or refused at once where AWS makes a gateway with the state failed; a deleted gateway is gone at once, its address stays allocated and its routes are blackhole. An Availability Zone has at most 5, as in AWS. Regional gateways and secondary addresses are refused.",
}

func natGatewayInput(input map[string]any) error {
	if input["AvailabilityMode"] == "regional" {
		return &fault{kind: "unsupported", message: "The simulator has no regional NAT gateway; name a subnet."}
	}
	if err := ec2Accepts(input, "CreateNatGateway", "AllocationId", "AvailabilityMode", "ClientToken", "ConnectivityType", "PrivateIpAddress", "SubnetId", "TagSpecifications"); err != nil {
		return err
	}
	if input["SubnetId"] == nil {
		return ec2Refusal("MissingParameter", "The request must contain the parameter SubnetId.")
	}
	private := input["ConnectivityType"] == "private"
	if _, sent := input["AllocationId"]; sent && private {
		return ec2Refusal("InvalidParameterCombination", "A private NAT gateway cannot have an Elastic IP address.")
	} else if !sent && !private {
		return ec2Refusal("MissingParameter", "The request must contain the parameter AllocationId.")
	}
	return nil
}

// natGatewayPlace gives a new gateway its network interface and address.
func (q *request) natGatewayPlace(tx *sql.Tx, r *row) error {
	res := q.b.spec.resource(eniKind)
	eni := row{Service: ec2Model, Region: q.region, Kind: eniKind, ID: newID(res.ID, ""), Tags: map[string]string{}, Document: map[string]any{}}
	eni.Name, eni.ARN = eni.ID, q.formatARN(res, eni.ID, eni.ID, nil)
	for member, value := range res.Generate {
		eni.Document[member] = q.generated(value, eni, nil)
	}
	maps.Copy(eni.Document, map[string]any{"NetworkInterfaceId": eni.ID, "SubnetId": r.Document["SubnetId"], "Description": "Interface for NAT Gateway " + r.ID,
		"InterfaceType": natInterface, "RequesterManaged": true, "SourceDestCheck": false, "Status": "in-use", "Groups": []any{}})
	if err := q.eniAddress(tx, &eni, eniAddresses{ipv4: []string{dataText(q.input["PrivateIpAddress"])}}); err != nil {
		return err
	}
	others, err := listRegion(tx, ec2Model, q.region, eniKind)
	if err != nil {
		return err
	}
	others = slices.DeleteFunc(others, func(o row) bool {
		return o.Document["InterfaceType"] != natInterface || o.Document["AvailabilityZone"] != eni.Document["AvailabilityZone"]
	})
	if len(others) >= natGatewaysPerZone {
		return &fault{kind: "limit", code: "NatGatewayLimitExceeded", message: "An Availability Zone has at most 5 NAT gateways."}
	}
	if err := insertNewResource(tx, res, &eni, nil); err != nil {
		return err
	}
	network, err := q.ec2Network()
	if err != nil {
		return err
	}
	if err := network.Refer(q.ctx, tx, eni.ARN, q.region, nil, []string{dataText(eni.Document["SubnetId"])}); err != nil {
		return ec2Problem(err)
	}
	address := map[string]any{"NetworkInterfaceId": eni.ID, "PrivateIp": eni.Document["PrivateIpAddress"], "IsPrimary": true, "Status": "succeeded"}
	r.Document["VpcId"], r.Document["NatGatewayAddresses"] = eni.Document["VpcId"], []any{address}
	id := dataText(q.input["AllocationId"])
	if id == "" {
		return nil
	}
	public, err := q.ec2Row(tx, elasticIPKind, id)
	if err != nil {
		return err
	}
	if public.Document["AssociationId"] != nil {
		return ec2Refusal("Resource.AlreadyAssociated", "Elastic IP address %s is already associated.", id)
	}
	if err := q.elasticIPMap(tx, &public, eni); err != nil {
		return err
	}
	address["AllocationId"], address["PublicIp"], address["AssociationId"] = id, public.Document["PublicIp"], public.Document["AssociationId"]
	return updateRow(tx, public)
}
