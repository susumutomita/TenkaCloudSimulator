package aws

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// LocalGlueObject gives a Glue job run the S3 access of the job's own IAM
// role: the role must exist, trust glue.amazonaws.com and its identity policy
// must allow s3:GetObject on the source or s3:PutObject on the target. The
// bucket must live in the job's Region. It checks the role, not the caller,
// as AWS does when the service runs the job. The caller owns the transaction.
// Missing roles, buckets, objects, denied access, an output key S3 does not
// serve and a write the store refuses are *catalog.GlueObjectError; any other
// error is a fault of the store and is returned as it is.
func LocalGlueObject(ctx context.Context, tx *sql.Tx, req catalog.GlueObjectRequest) ([]byte, error) {
	deny := func(format string, args ...any) ([]byte, error) {
		return nil, &catalog.GlueObjectError{Message: fmt.Sprintf(format, args...)}
	}
	const rolePrefix = "arn:aws:iam::000000000000:role/"
	name := strings.TrimPrefix(req.Role, rolePrefix)
	if !iamRoleName.MatchString(name) {
		return deny("The job role %q is not a role of this simulator account.", req.Role)
	}
	role, err := iamReadRole(ctx, tx, name, false)
	var missing ssmFailure
	if errors.As(err, &missing) {
		return deny("The job role %s does not exist.", name)
	}
	if err != nil {
		return nil, err
	}
	trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, "glue.amazonaws.com")
	if err != nil || !trusted {
		return deny("The job role %s does not trust glue.amazonaws.com.", name)
	}
	var region, document string
	if err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", req.Bucket).Scan(&region); errors.Is(err, sql.ErrNoRows) || err == nil && region != req.Region {
		return deny("Bucket %s does not exist in %s.", req.Bucket, req.Region)
	} else if err != nil {
		return nil, err
	}
	err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.RoleName).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return deny("The job role %s has no policy that allows S3 access.", name)
	}
	if err != nil {
		return nil, err
	}
	policy, err := core.ParseRolePolicy([]byte(document))
	if err != nil {
		return deny("The policy of job role %s cannot be evaluated.", name)
	}
	resource := "arn:aws:s3:::" + req.Bucket + "/" + req.Key
	if req.Write {
		if core.Evaluate(policy, "s3:PutObject", resource) != "allowed" {
			return deny("Access denied: role %s may not write %s.", name, resource)
		}
		// The key is the job's prefix plus the run's object name. s3PutTx stores
		// any key, so the rule of the S3 handlers is applied here: an object the
		// S3 API could not read or delete must not be written.
		if !validS3Key(req.Key) {
			return deny("The output key of %d bytes cannot be written: an S3 object key is printable UTF-8 of at most 1024 bytes.", len(req.Key))
		}
		if len(req.Data) > core.MaxObjectBytes {
			return deny("The output exceeds the object size limit.")
		}
		sum := md5.Sum(req.Data)
		if _, err := s3PutTx(&s3RequestTx{Tx: tx, context: ctx}, req.Bucket, req.Key, "text/csv", req.Data, "", "*", `"`+hex.EncodeToString(sum[:])+`"`); err != nil {
			// Only a refusal of the store (an existing object, the retained
			// storage limit) fails the run. Any other error, and the store's
			// own InternalError, is a storage fault and fails the start.
			var refused *core.Error
			if errors.As(err, &refused) && refused.Code != "InternalError" {
				return deny("Writing %s failed: %s", resource, refused.Message)
			}
			return nil, err
		}
		return nil, nil
	}
	if core.Evaluate(policy, "s3:GetObject", resource) != "allowed" {
		return deny("Access denied: role %s may not read %s.", name, resource)
	}
	data, err := core.ReadObjectSnapshot(ctx, tx, req.Region, req.Bucket, req.Key, req.Max)
	if errors.Is(err, sql.ErrNoRows) {
		return deny("The object %s does not exist or is larger than %d bytes.", resource, req.Max)
	}
	return data, err
}
