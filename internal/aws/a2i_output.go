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

// LocalA2IOutput writes an Augmented AI human loop's output.json to the
// native S3 store with the permissions of the flow definition's role, as
// Augmented AI does with the role it assumes: the role must be a local IAM
// role that trusts sagemaker.amazonaws.com and whose identity policy allows
// s3:PutObject on the key, and the bucket must be in the loop's Region. It
// works in the caller's transaction; refusals are *catalog.A2IProblem.
func LocalA2IOutput(ctx context.Context, tx *sql.Tx, req catalog.A2IOutput) error {
	refuse := func(format string, args ...any) error {
		return &catalog.A2IProblem{Message: fmt.Sprintf(format, args...)}
	}
	const prefix = "arn:aws:iam::000000000000:role/"
	name := strings.TrimPrefix(req.Role, prefix)
	if !strings.HasPrefix(req.Role, prefix) || !iamRoleName.MatchString(name) {
		return refuse("The flow definition role %s is not a role of this simulator account.", req.Role)
	}
	role, err := iamReadRole(ctx, tx, name, false)
	var missing ssmFailure
	if errors.As(err, &missing) {
		return refuse("The flow definition role %s does not exist.", req.Role)
	}
	if err != nil {
		return err
	}
	if trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, "sagemaker.amazonaws.com"); err != nil || !trusted {
		return refuse("The flow definition role %s does not trust sagemaker.amazonaws.com.", req.Role)
	}
	var document string
	err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.RoleName).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return refuse("The flow definition role %s has no policy that allows S3 access.", req.Role)
	}
	if err != nil {
		return err
	}
	policy, err := core.ParseRolePolicy([]byte(document))
	if err != nil {
		return refuse("The policy of the flow definition role %s cannot be evaluated.", req.Role)
	}
	var region string
	err = tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", req.Bucket).Scan(&region)
	if errors.Is(err, sql.ErrNoRows) || err == nil && region != req.Region {
		return refuse("Bucket %s does not exist in %s.", req.Bucket, req.Region)
	}
	if err != nil {
		return err
	}
	if core.Evaluate(policy, "s3:PutObject", "arn:aws:s3:::"+req.Bucket+"/"+req.Key) != "allowed" {
		return refuse("Access denied: the flow definition role may not write s3://%s/%s.", req.Bucket, req.Key)
	}
	if len(req.Data) > core.MaxObjectBytes {
		return refuse("The output exceeds the local object size limit.")
	}
	sum := md5.Sum(req.Data)
	_, err = s3PutTx(&s3RequestTx{Tx: tx, context: ctx}, req.Bucket, req.Key, "application/json", req.Data, "", "", `"`+hex.EncodeToString(sum[:])+`"`)
	var coded *core.Error
	if errors.As(err, &coded) {
		return refuse("Writing s3://%s/%s failed: %s", req.Bucket, req.Key, coded.Message)
	}
	return err
}
