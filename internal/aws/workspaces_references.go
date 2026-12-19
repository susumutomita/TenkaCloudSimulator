package aws

import (
	"context"
	"database/sql"
	"errors"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// workSpacesDefaultRole is the role Amazon WorkSpaces requires before a
// directory is registered (RegisterWorkspaceDirectory API reference).
const workSpacesDefaultRole = "workspaces_DefaultRole"

// WorkSpacesReferences reads, in the transaction that registers a WorkSpaces
// directory, whether the native IAM role workspaces_DefaultRole exists and
// which of the named subnets exist in the native EC2 store of the Region. It
// does not read the role's trust or permission policies.
func WorkSpacesReferences(ctx context.Context, tx *sql.Tx, region string, subnetIDs []string) (catalog.WorkSpacesNetwork, error) {
	var network catalog.WorkSpacesNetwork
	role, err := iamReadRole(ctx, tx, workSpacesDefaultRole, false)
	var missing ssmFailure
	switch {
	case err == nil:
		network.DefaultRoleARN = role.Arn
	case !errors.As(err, &missing) || missing.code != "NoSuchEntity":
		return network, err
	}
	for _, id := range subnetIDs {
		found, err := networkRead(ctx, tx, region, id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return network, err
		}
		if found.Kind == "AWS::EC2::Subnet" {
			network.Subnets = append(network.Subnets, catalog.WorkSpacesSubnet{ID: id, VPCID: found.VPCID, AvailabilityZone: found.AvailabilityZone})
		}
	}
	return network, ctx.Err()
}
