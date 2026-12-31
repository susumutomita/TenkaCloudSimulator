package aws

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// LocalFirehoseS3 uses only an existing native IAM role and a local S3 bucket.
// Its caller owns the SQLite transaction for both admission and S3 visibility.
func LocalFirehoseS3(ctx context.Context, tx *sql.Tx, dest catalog.FirehoseDestination, key string, output *catalog.FirehoseOutput) (catalog.FirehoseDestination, error) {
	failure := catalog.Failure("ServiceUnavailableException", "The bound local S3 destination or delivery role is unavailable.")
	if dest.RoleID == "" {
		failure = catalog.Failure("InvalidArgumentException", "Verify the local destination region, Firehose role trust and S3 permissions.")
	}
	const rolePrefix = "arn:aws:iam::000000000000:role/"
	name, ok := strings.CutPrefix(dest.RoleARN, rolePrefix)
	if !ok || !iamRoleName.MatchString(name) || key == "" || !strings.HasPrefix(key, dest.Prefix) {
		return dest, failure
	}
	role, err := iamReadRole(ctx, tx, name, false)
	if readFailed(err) {
		return dest, err
	}
	if err != nil || role.Arn != dest.RoleARN || dest.RoleID != "" && dest.RoleID != role.RoleID {
		return dest, failure
	}
	trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, "firehose.amazonaws.com")
	if err != nil || !trusted {
		return dest, failure
	}
	var region, created, document string
	err = tx.QueryRowContext(ctx, "SELECT region,created FROM buckets WHERE name=?", dest.Bucket).Scan(&region, &created)
	if readFailed(err) {
		return dest, err
	}
	if err != nil || region != dest.Region || dest.BucketCreated != "" && dest.BucketCreated != created {
		return dest, failure
	}
	err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.RoleName).Scan(&document)
	if readFailed(err) {
		return dest, err
	}
	if err != nil {
		return dest, failure
	}
	policy, err := core.ParseRolePolicy([]byte(document))
	if err != nil {
		return dest, err
	}
	bucket := "arn:aws:s3:::" + dest.Bucket
	if core.Evaluate(policy, "s3:GetBucketLocation", bucket) != "allowed" || core.Evaluate(policy, "s3:PutObject", bucket+"/"+key) != "allowed" {
		return dest, failure
	}
	if dest.RoleID == "" {
		generation, err := s3BucketGeneration(ctx, tx, dest.Region, dest.Bucket)
		if err != nil {
			return dest, err
		}
		if generation == "" {
			return dest, failure
		}
		dest.BucketGeneration = generation
	} else {
		var generation string
		err := tx.QueryRowContext(ctx, "SELECT generation FROM aws_s3_bucket_generations WHERE bucket=?", dest.Bucket).Scan(&generation)
		if readFailed(err) {
			return dest, err
		}
		if err != nil || dest.BucketGeneration == "" || generation != dest.BucketGeneration {
			return dest, failure
		}
	}
	dest.RoleID, dest.BucketCreated = role.RoleID, created
	if output == nil {
		return dest, nil
	}
	if key != output.Key || len(output.Data) > core.MaxObjectBytes {
		return dest, errors.New("invalid Firehose S3 publication")
	}
	sum := md5.Sum(output.Data)
	_, err = s3PutTx(&s3RequestTx{Tx: tx, context: ctx}, dest.Bucket, key, "application/octet-stream", output.Data, "", "*", `"`+hex.EncodeToString(sum[:])+`"`)
	if readFailed(err) {
		return dest, err
	}
	if err != nil {
		return dest, failure
	}
	return dest, nil
}
