package aws

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func sbInvalid(format string, args ...any) error {
	return catalog.Failure("ValidationException", fmt.Sprintf(format, args...))
}

// ValidateSecureBrowserNetwork checks the references of one WorkSpaces Secure
// Browser network settings write in the native EC2 store, in the transaction
// that commits the write:
//
//   - the VPC exists in the Region;
//   - every subnet exists in the Region, lies in that VPC and is named once,
//     and the subnets span at least two Availability Zones, as the
//     CreateNetworkSettings reference requires;
//   - every security group exists in the Region, lies in that VPC and is
//     named once.
//
// It does not check free addresses, routes or rules: no network interface is
// ever created for a session.
func ValidateSecureBrowserNetwork(ctx context.Context, tx *sql.Tx, refs catalog.SecureBrowserNetwork) error {
	check := func(kind, noun, id string) (EC2NetworkResource, error) {
		found, err := networkRead(ctx, tx, refs.Region, id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && found.Kind != kind {
			return found, sbInvalid("The %s %s does not exist in Region %s.", noun, id, refs.Region)
		}
		return found, err
	}
	if _, err := check("AWS::EC2::VPC", "VPC", refs.VPCID); err != nil {
		return err
	}
	zones := map[string]bool{}
	seen := map[string]bool{}
	for _, id := range refs.SubnetIDs {
		if seen[id] {
			return sbInvalid("The subnet %s is named more than once.", id)
		}
		seen[id] = true
		subnet, err := check("AWS::EC2::Subnet", "subnet", id)
		if err != nil {
			return err
		}
		if subnet.VPCID != refs.VPCID {
			return sbInvalid("The subnet %s is not in the VPC %s.", id, refs.VPCID)
		}
		zones[subnet.AvailabilityZone] = true
	}
	if len(zones) < 2 {
		return sbInvalid("At least two of the subnets must be in different Availability Zones.")
	}
	for _, id := range refs.SecurityGroupIDs {
		if seen[id] {
			return sbInvalid("The security group %s is named more than once.", id)
		}
		seen[id] = true
		group, err := check("AWS::EC2::SecurityGroup", "security group", id)
		if err != nil {
			return err
		}
		if group.VPCID != refs.VPCID {
			return sbInvalid("The security group %s is not in the VPC %s.", id, refs.VPCID)
		}
	}
	return ctx.Err()
}
