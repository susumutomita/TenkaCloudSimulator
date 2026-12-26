package aws

import (
	"context"
	"database/sql"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// LocalSubnet is an EC2-managed subnet with the first IPv4 block of its VPC.
type LocalSubnet struct{ ID, Name, CIDR, Zone, ZoneID, VPC, VPCCIDR string }

// LocalSubnets reads the EC2-managed subnets of a Region in the caller's
// transaction, for a provider whose resources are placed next to them.
func LocalSubnets(ctx context.Context, tx *sql.Tx, region string) ([]LocalSubnet, error) {
	rows, err := nativeSubnetRows(ctx, tx, region)
	if err != nil {
		return nil, err
	}
	subnets := make([]LocalSubnet, len(rows))
	for i, row := range rows {
		vpc, err := networkRead(ctx, tx, region, row.VPC)
		if err != nil {
			return nil, err
		}
		subnets[i] = LocalSubnet{ID: row.ID, Name: ec2TagMap(row.Tags)["Name"], CIDR: row.CIDR, Zone: row.AZ, ZoneID: catalog.EC2ZoneID(region, row.AZ), VPC: row.VPC, VPCCIDR: vpc.CIDR}
	}
	return subnets, nil
}
