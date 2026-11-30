package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// LocalBudgetActionTargets checks owned IAM generations before a proposal can
// enter manual review. It never assumes a role or changes IAM permissions.
func LocalBudgetActionTargets(ctx context.Context, tx *sql.Tx, executionARN, targetName, policyARN string) (catalog.BudgetTargetIdentity, error) {
	var none catalog.BudgetTargetIdentity
	fail := func() error {
		return catalog.Failure("InvalidParameterException", "Select a live local execution role trusted by Budgets, one target role, and a customer-managed policy.")
	}
	name, ok := strings.CutPrefix(executionARN, "arn:aws:iam::000000000000:role/")
	if !ok || !strings.HasPrefix(policyARN, "arn:aws:iam::000000000000:policy/") {
		return none, fail()
	}
	read := func(n string) (IAMRole, error) {
		r, err := iamReadRole(ctx, tx, n, false)
		var missing ssmFailure
		if errors.As(err, &missing) && missing.code == "NoSuchEntity" {
			return r, fail()
		}
		return r, err
	}
	role, err := read(name)
	if err != nil {
		return none, err
	}
	if role.Arn != executionARN {
		return none, fail()
	}
	var trust struct{ Statement iamTrustStatements }
	if err := json.Unmarshal([]byte(role.AssumeRolePolicyDocument), &trust); err != nil {
		return none, err
	}
	allowed := false
	for _, stmt := range trust.Statement {
		for _, service := range stmt.Principal.Service {
			if service != "budgets.amazonaws.com" {
				continue
			}
			if stmt.Effect == "Deny" || len(stmt.Condition) > 0 {
				return none, fail()
			}
			if stmt.Effect == "Allow" {
				allowed = true
			}
		}
	}
	if !allowed {
		return none, fail()
	}
	target, err := read(targetName)
	if err != nil {
		return none, err
	}
	policy, err := iamManagedRead(ctx, tx, policyARN)
	if err != nil {
		var missing ssmFailure
		if errors.As(err, &missing) && missing.code == "NoSuchEntity" {
			return none, fail()
		}
		return none, err
	}
	return catalog.BudgetTargetIdentity{ExecutionRoleID: role.RoleID, TargetRoleID: target.RoleID, PolicyID: policy.PolicyID}, nil
}
