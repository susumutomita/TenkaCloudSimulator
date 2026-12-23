package aws

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// serviceRoleDecision returns what a local IAM role allows once an AWS service
// assumed it: the role must exist in this account and trust the service, else
// the error is unusable, and its identity policy decides every action.
func serviceRoleDecision(ctx context.Context, tx *sql.Tx, roleARN, service string, unusable error) (func(action, resource string) bool, error) {
	name, ok := strings.CutPrefix(roleARN, "arn:aws:iam::000000000000:role/")
	if !ok || !iamRoleName.MatchString(name) {
		return nil, unusable
	}
	role, err := iamReadRole(ctx, tx, name, false)
	var missing ssmFailure
	if errors.As(err, &missing) {
		return nil, unusable
	}
	if err != nil {
		return nil, err
	}
	trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, service)
	if err != nil || !trusted {
		return nil, unusable
	}
	var document string
	err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.RoleName).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		// A role without an identity policy is allowed nothing.
		return func(string, string) bool { return false }, nil
	}
	if err != nil {
		return nil, err
	}
	policy, err := core.ParsePolicy([]byte(document))
	if err != nil {
		return nil, err
	}
	return func(action, resource string) bool { return core.Evaluate(policy, action, resource) == "allowed" }, nil
}
