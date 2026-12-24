package aws

import (
	"context"
	"database/sql"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// LocalDLMRole lets Amazon Data Lifecycle Manager run a policy with its own
// execution role, inside the transaction of the run.
func LocalDLMRole(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error) {
	return serviceRoleDecision(ctx, tx, roleARN, "dlm.amazonaws.com",
		&catalog.DLMRefusal{Message: "The execution role must exist in this account and trust dlm.amazonaws.com without a condition."})
}
