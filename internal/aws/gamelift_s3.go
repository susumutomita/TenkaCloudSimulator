package aws

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// LocalGameLiftBuildObject checks that Amazon GameLift Servers, acting with
// the build's storage role, can read the build zip file: the role must exist,
// trust gamelift.amazonaws.com, and its identity policy must allow
// s3:GetObject on the object (s3:GetObjectVersion when a version is named).
// The bucket must be in the build's Region and the object (or the named
// version, which must not be a delete marker) must exist. It checks the role,
// not the caller, as AWS does when the service reads the file. The caller owns
// the transaction. Refusals are *catalog.GameLiftBuildObjectError; any other
// error is a fault of the store.
func LocalGameLiftBuildObject(ctx context.Context, tx *sql.Tx, req catalog.GameLiftBuildObjectRequest) error {
	deny := func(format string, args ...any) error {
		return &catalog.GameLiftBuildObjectError{Message: fmt.Sprintf(format, args...)}
	}
	const rolePrefix = "arn:aws:iam::000000000000:role/"
	name, ok := strings.CutPrefix(req.Role, rolePrefix)
	if !ok || !iamRoleName.MatchString(name) {
		return deny("The role %q is not a role of this simulator account.", req.Role)
	}
	role, err := iamReadRole(ctx, tx, name, false)
	var missing ssmFailure
	if errors.As(err, &missing) {
		return deny("The role %s does not exist.", name)
	}
	if err != nil {
		return err
	}
	trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, "gamelift.amazonaws.com")
	if err != nil || !trusted {
		return deny("The role %s does not trust gamelift.amazonaws.com.", name)
	}
	var region string
	if err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", req.Bucket).Scan(&region); errors.Is(err, sql.ErrNoRows) || err == nil && region != req.Region {
		return deny("Bucket %s does not exist in %s.", req.Bucket, req.Region)
	} else if err != nil {
		return err
	}
	var document string
	err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.RoleName).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return deny("The role %s has no policy that allows S3 access.", name)
	}
	if err != nil {
		return err
	}
	policy, err := core.ParseRolePolicy([]byte(document))
	if err != nil {
		return deny("The policy of role %s cannot be evaluated.", name)
	}
	resource := "arn:aws:s3:::" + req.Bucket + "/" + req.Key
	action, query, args := "s3:GetObject", "SELECT count(*) FROM objects WHERE bucket=? AND key=?", []any{req.Bucket, req.Key}
	if req.Version != "" {
		action, query, args = "s3:GetObjectVersion", "SELECT count(*) FROM aws_s3_versions WHERE bucket=? AND key=? AND version=? AND marker=0", []any{req.Bucket, req.Key, req.Version}
	}
	if core.Evaluate(policy, action, resource) != "allowed" {
		return deny("Access denied: role %s may not perform %s on %s.", name, action, resource)
	}
	var n int
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if req.Version != "" {
			return deny("Version %s of %s does not exist.", req.Version, resource)
		}
		return deny("The object %s does not exist.", resource)
	}
	return nil
}
