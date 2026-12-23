package aws

import (
	"context"
	"database/sql"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// flinkServicePrincipal is the service that the Developer Guide lets assume the
// execution role of an application ("Cross-service confused deputy prevention").
const flinkServicePrincipal = "kinesisanalytics.amazonaws.com"

// LocalFlinkAccess gives Managed Service for Apache Flink the execution role of
// an application and the application code that the role may read.
var LocalFlinkAccess = &catalog.FlinkAccess{
	Role: func(ctx context.Context, tx *sql.Tx, role string) error {
		_, err := flinkRole(ctx, tx, role)
		return err
	},
	Code: func(ctx context.Context, tx *sql.Tx, from catalog.CodePackage) ([]byte, error) {
		allows, err := flinkRole(ctx, tx, from.Role)
		if err != nil {
			return nil, err
		}
		return serviceRoleCode(ctx, tx, allows, from, core.MaxObjectBytes, flinkRefusal)
	},
}

func flinkRole(ctx context.Context, tx *sql.Tx, role string) (func(action, resource string) bool, error) {
	return serviceRoleDecision(ctx, tx, role, flinkServicePrincipal,
		flinkRefusal("The execution role does not exist in this account or does not trust "+flinkServicePrincipal+" without a condition."))
}

func flinkRefusal(reason string) error { return &catalog.ObjectRefusal{Message: reason} }
