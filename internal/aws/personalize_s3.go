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

// LocalPersonalizeObject gives an Amazon Personalize dataset import job the S3
// access of the job's IAM service role: the role must exist, trust
// personalize.amazonaws.com, and its identity policy must allow s3:GetObject
// on the object and s3:ListBucket on the bucket, as the Personalize guide
// requires of the service role. The bucket must live in the job's Region. The
// simulator's S3 has no bucket policies, so the bucket policy the guide also
// requires is not evaluated. The caller owns the transaction. Missing roles,
// buckets, objects and denied access are *catalog.PersonalizeObjectError.
func LocalPersonalizeObject(ctx context.Context, tx *sql.Tx, req catalog.PersonalizeObjectRequest) ([]byte, error) {
	deny := func(format string, args ...any) ([]byte, error) {
		return nil, &catalog.PersonalizeObjectError{Message: fmt.Sprintf(format, args...)}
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
		return nil, err
	}
	trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, "personalize.amazonaws.com")
	if err != nil || !trusted {
		return deny("The role %s does not trust personalize.amazonaws.com.", name)
	}
	var region, document string
	if err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", req.Bucket).Scan(&region); errors.Is(err, sql.ErrNoRows) || err == nil && region != req.Region {
		return deny("Bucket %s does not exist in %s.", req.Bucket, req.Region)
	} else if err != nil {
		return nil, err
	}
	err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.RoleName).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return deny("The role %s has no policy that allows S3 access.", name)
	}
	if err != nil {
		return nil, err
	}
	policy, err := core.ParseRolePolicy([]byte(document))
	if err != nil {
		return deny("The policy of role %s cannot be evaluated.", name)
	}
	object := "arn:aws:s3:::" + req.Bucket + "/" + req.Key
	if core.Evaluate(policy, "s3:ListBucket", "arn:aws:s3:::"+req.Bucket) != "allowed" {
		return deny("Access denied: role %s may not list bucket %s.", name, req.Bucket)
	}
	if core.Evaluate(policy, "s3:GetObject", object) != "allowed" {
		return deny("Access denied: role %s may not read %s.", name, object)
	}
	data, err := core.ReadObjectSnapshot(ctx, tx, req.Region, req.Bucket, req.Key, req.Max)
	if errors.Is(err, sql.ErrNoRows) {
		return deny("The object %s does not exist or is larger than %d bytes.", object, req.Max)
	}
	return data, err
}
