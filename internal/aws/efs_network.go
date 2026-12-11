package aws

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// EFSNetwork resolves the native EC2 subnet and security groups of one EFS
// mount target write, in the transaction that commits the write:
//
//   - the subnet exists in the Region (SubnetNotFound otherwise);
//   - every security group exists in the Region and in the VPC of the subnet,
//     or of the given VPC when no subnet is named (SecurityGroupNotFound).
//
// It creates no network interface and records nothing in the EC2 store.
func EFSNetwork(ctx context.Context, tx *sql.Tx, req catalog.EFSNetworkRequest) (catalog.EFSSubnet, error) {
	var out catalog.EFSSubnet
	vpc := req.VPCID
	if req.SubnetID != "" {
		subnet, err := networkRead(ctx, tx, req.Region, req.SubnetID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && subnet.Kind != ec2RTSubnet {
			return out, &catalog.EFSNetworkProblem{Code: "SubnetNotFound", Message: fmt.Sprintf("The subnet %s does not exist in Region %s.", req.SubnetID, req.Region)}
		}
		if err != nil {
			return out, err
		}
		out = catalog.EFSSubnet{VPCID: subnet.VPCID, AvailabilityZone: subnet.AvailabilityZone, CIDR: subnet.CIDR}
		vpc = subnet.VPCID
	}
	for _, id := range req.SecurityGroupIDs {
		group, err := networkRead(ctx, tx, req.Region, id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (group.Kind != "AWS::EC2::SecurityGroup" || group.VPCID != vpc) {
			return out, &catalog.EFSNetworkProblem{Code: "SecurityGroupNotFound", Message: fmt.Sprintf("The security group %s does not exist in VPC %s.", id, vpc)}
		}
		if err != nil {
			return out, err
		}
	}
	return out, ctx.Err()
}
