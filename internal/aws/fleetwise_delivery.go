package aws

import (
	"context"
	"database/sql"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// LocalFleetWise lets AWS IoT FleetWise campaigns assume their execution role
// and write to the native S3 store, both in the caller's transaction. The
// native store has no bucket policies, so none is evaluated.
var LocalFleetWise = &catalog.FleetWiseDestinations{
	Role: func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error) {
		return serviceRoleDecision(ctx, tx, roleARN, "iotfleetwise.amazonaws.com",
			&catalog.ObjectRefusal{Message: "The campaign's execution role must exist in this account and trust iotfleetwise.amazonaws.com without a condition."})
	},
	Write: writeRegionObject,
}
