package aws

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// M2Network resolves the networking of one AWS Mainframe Modernization
// runtime environment in the native EC2 store, in the transaction that
// creates the environment: every subnet and every security group must exist
// in the Region and lie in one VPC, whose identifier is returned.
//
// It does not check Availability Zones, IPv6 addressing for the dual network
// type, free addresses in a subnet or the rules of the security groups.
func M2Network(ctx context.Context, tx *sql.Tx, region string, subnets, groups []string) (string, error) {
	vpc := ""
	check := func(kind, label, id string) error {
		found, err := networkRead(ctx, tx, region, id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && found.Kind != kind {
			return catalog.Failure("ValidationException", fmt.Sprintf("The %s %s does not exist in Region %s.", label, id, region))
		}
		if err != nil {
			return err
		}
		if vpc == "" {
			vpc = found.VPCID
		}
		if found.VPCID != vpc {
			return catalog.Failure("ValidationException", fmt.Sprintf("The %s %s is not in the VPC %s of the other subnets and security groups.", label, id, vpc))
		}
		return nil
	}
	for _, id := range subnets {
		if err := check("AWS::EC2::Subnet", "subnet", id); err != nil {
			return "", err
		}
	}
	for _, id := range groups {
		if err := check("AWS::EC2::SecurityGroup", "security group", id); err != nil {
			return "", err
		}
	}
	return vpc, ctx.Err()
}
