package aws

import (
	"context"
	"database/sql"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// LocalGrafanaRole lets an Amazon Managed Grafana workspace query its data
// source with the workspace's own IAM role, inside the caller's transaction.
func LocalGrafanaRole(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error) {
	return serviceRoleDecision(ctx, tx, roleARN, "grafana.amazonaws.com",
		catalog.Failure("AccessDeniedException", "The workspace role must exist in this account and trust grafana.amazonaws.com without a condition."))
}
