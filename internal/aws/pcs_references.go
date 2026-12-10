package aws

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func pcsInvalid(format string, args ...any) error {
	return catalog.Failure("ValidationException", fmt.Sprintf(format, args...))
}

// ValidatePCSReferences checks the references of one PCS write in the native
// stores of this provider, in the transaction that commits the write:
//
//   - every subnet exists in the Region and lies in one VPC; the subnets of a
//     compute node group lie in the VPC of its cluster;
//   - every security group exists in the Region and in the VPC of the subnet;
//   - the instance profile exists in native IAM, carries a role, and the role
//     name starts with AWSPCS (the documented rule also allows the path
//     /aws-pcs/; native IAM roles have only the path /).
//
// It does not check launch templates (no native EC2 launch template store
// exists), AMIs, instance types, the permissions of the profile's role, or the
// availability of free addresses in a subnet.
func ValidatePCSReferences(ctx context.Context, tx *sql.Tx, refs catalog.PCSReferences) error {
	vpc := ""
	check := func(kind, id string) (EC2NetworkResource, error) {
		found, err := networkRead(ctx, tx, refs.Region, id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && found.Kind != kind {
			return found, pcsInvalid("The %s %s does not exist in Region %s.", map[string]string{"AWS::EC2::Subnet": "subnet", "AWS::EC2::SecurityGroup": "security group"}[kind], id, refs.Region)
		}
		return found, err
	}
	for _, id := range refs.ClusterSubnetIDs {
		subnet, err := check("AWS::EC2::Subnet", id)
		if err != nil {
			return err
		}
		vpc = subnet.VPCID
	}
	for _, id := range refs.SubnetIDs {
		subnet, err := check("AWS::EC2::Subnet", id)
		if err != nil {
			return err
		}
		if vpc != "" && subnet.VPCID != vpc {
			return pcsInvalid("The subnet %s is not in the VPC %s of the cluster.", id, vpc)
		}
		vpc = subnet.VPCID
	}
	for _, id := range refs.SecurityGroupIDs {
		group, err := check("AWS::EC2::SecurityGroup", id)
		if err != nil {
			return err
		}
		if group.VPCID != vpc {
			return pcsInvalid("The security group %s is not in the VPC %s of the subnet.", id, vpc)
		}
	}
	if refs.InstanceProfileARN == "" {
		return ctx.Err()
	}
	name, ok := strings.CutPrefix(refs.InstanceProfileARN, iamInstanceProfileARN)
	if !ok || !iamInlineName.MatchString(name) {
		return pcsInvalid("The instance profile %s is not a native IAM instance profile of this account.", refs.InstanceProfileARN)
	}
	profile, err := iamProfileRead(ctx, tx, name, false)
	var missing ssmFailure
	if errors.As(err, &missing) && missing.code == "NoSuchEntity" {
		return pcsInvalid("The instance profile %s does not exist.", refs.InstanceProfileARN)
	}
	if err != nil {
		return err
	}
	if len(profile.Roles) != 1 || !strings.HasPrefix(profile.Roles[0].RoleName, "AWSPCS") {
		return pcsInvalid("The role of the instance profile must have a name that starts with AWSPCS.")
	}
	return ctx.Err()
}
