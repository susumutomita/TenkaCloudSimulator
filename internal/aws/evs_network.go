package aws

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// EVSNetwork keeps the VLAN subnets of Amazon EVS environments in the native EC2
// store, where they are ordinary subnets of the VPC: their CIDR blocks are taken
// and they can be associated with a route table.
type EVSNetwork struct{}

// evsProblem tells what EC2 refused about one VLAN subnet.
func evsProblem(what string, err error) error {
	var refused *ec2Failure
	if errors.As(err, &refused) {
		return &catalog.EC2NetworkProblem{Code: refused.code, Message: what + ": " + refused.message}
	}
	return err
}

func (EVSNetwork) Provide(ctx context.Context, tx *sql.Tx, region, owner, vpc, service string, groups, cidrs []string) (string, []string, error) {
	placed, err := ec2EndpointPlace(ctx, tx, region, vpc, []string{service}, groups)
	if err != nil {
		return "", nil, err
	}
	zone := placed.Zones[service]
	var subnets []string
	for _, cidr := range cidrs {
		subnet, err := addNativeSubnet(ctx, tx, newNativeSubnet(region, vpc, cidr, zone))
		if err != nil {
			return "", nil, evsProblem("The VLAN subnet "+cidr+" can't be created", err)
		}
		zone, subnets = subnet.AZ, append(subnets, subnet.ID) // the zone it really has
	}
	uses := append(append([]string{service}, groups...), subnets...)
	return zone, subnets, ec2EndpointRefer(ctx, tx, owner, region, nil, uses)
}

// Release also ends the route table associations of the VLAN subnets: the AWS
// guide deletes the environment first and the route tables afterwards.
func (EVSNetwork) Release(ctx context.Context, tx *sql.Tx, region, owner string, subnets []string) error {
	if err := ec2EndpointRefer(ctx, tx, owner, region, nil, nil); err != nil {
		return err
	}
	associations, err := listNativeRouteAssociations(ctx, tx, region)
	if err != nil {
		return err
	}
	for _, association := range associations {
		if slices.Contains(subnets, association.SubnetID) {
			if err := removeNativeRouteAssociation(ctx, tx, association); err != nil {
				return err
			}
		}
	}
	for _, id := range subnets {
		if err := removeNativeSubnet(ctx, tx, region, id); err != nil {
			return evsProblem("The VLAN subnet "+id+" can't be deleted", err)
		}
	}
	return nil
}
