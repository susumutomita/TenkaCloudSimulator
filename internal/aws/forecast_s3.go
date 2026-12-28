package aws

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// LocalForecastS3 lets Amazon Forecast dataset imports assume a local IAM
// role and read one object of the local S3 store, inside the caller's
// SQLite transaction. The role must trust forecast.amazonaws.com; what it
// may read is decided by its identity policy.
var LocalForecastS3 = &catalog.ForecastObjects{
	Role: func(ctx context.Context, tx *sql.Tx, roleARN string) (func(string, string) bool, error) {
		name, ok := strings.CutPrefix(roleARN, "arn:aws:iam::000000000000:role/")
		if !ok || !iamRoleName.MatchString(name) {
			return nil, catalog.ErrForecastRoleUnusable
		}
		role, err := iamReadRole(ctx, tx, name, false)
		var missing ssmFailure
		if errors.As(err, &missing) {
			return nil, catalog.ErrForecastRoleUnusable
		}
		if err != nil {
			return nil, err
		}
		trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, "forecast.amazonaws.com")
		if err != nil || !trusted {
			return nil, catalog.ErrForecastRoleUnusable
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
		policy, err := core.ParseRolePolicy([]byte(document))
		if err != nil {
			return nil, err
		}
		return func(action, resource string) bool { return core.Evaluate(policy, action, resource) == "allowed" }, nil
	},
	Read: func(ctx context.Context, tx *sql.Tx, bucket, key string, maxBytes int) ([]byte, bool, error) {
		var data []byte
		err := tx.QueryRowContext(ctx, "SELECT data FROM objects WHERE bucket=? AND key=? AND length(data)<=?", bucket, key, maxBytes).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return data, err == nil, err
	},
}
