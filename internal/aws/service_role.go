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

// readFailed reports that err is a failure of the storage rather than an answer
// about the resource, so that nothing is called missing when it wasn't read.
func readFailed(err error) bool {
	var refused ssmFailure
	var coded *core.Error
	if errors.As(err, &coded) {
		return coded.Code == "InternalError"
	}
	return err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.As(err, &refused)
}

// serviceRoleDecision returns what a local IAM role allows once an AWS service
// assumed it: the role must exist in this account and trust the service, else
// the error is unusable, and its identity policy decides every action.
func serviceRoleDecision(ctx context.Context, tx *sql.Tx, roleARN, service string, unusable error) (func(action, resource string) bool, error) {
	policy, err := serviceRolePolicy(ctx, tx, roleARN, service, unusable)
	if err != nil {
		return nil, err
	}
	return func(action, resource string) bool { return core.Evaluate(policy, action, resource) == "allowed" }, nil
}

// serviceRolePolicy returns the identity policy of the role instead. It has no
// statement when the role has none, which allows nothing.
func serviceRolePolicy(ctx context.Context, tx *sql.Tx, roleARN, service string, unusable error) (core.Policy, error) {
	name, ok := strings.CutPrefix(roleARN, "arn:aws:iam::000000000000:role/")
	if !ok || !iamRoleName.MatchString(name) {
		return core.Policy{}, unusable
	}
	role, err := iamReadRole(ctx, tx, name, false)
	var missing ssmFailure
	if errors.As(err, &missing) {
		return core.Policy{}, unusable
	}
	if err != nil {
		return core.Policy{}, err
	}
	trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, service)
	if err != nil || !trusted {
		return core.Policy{}, unusable
	}
	var document string
	err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.RoleName).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return core.Policy{}, nil
	}
	if err != nil {
		return core.Policy{}, err
	}
	return core.ParseRolePolicy([]byte(document))
}

// serviceRoleCode reads a code package from the native S3 store with what the
// role of a service allows. The bucket must be in the Region of the request, and
// the size is checked before the bytes are read. refuse makes the refusal of the
// service from its reason.
func serviceRoleCode(ctx context.Context, tx *sql.Tx, allows func(action, resource string) bool, from catalog.CodePackage, maxBytes int64, refuse func(reason string) error) ([]byte, error) {
	action := "s3:GetObject"
	if from.Version != "" {
		action = "s3:GetObjectVersion"
	}
	if !allows(action, "arn:aws:s3:::"+from.Bucket+"/"+from.Key) {
		return nil, refuse("The execution role does not allow " + action + " on the code package.")
	}
	q := &s3RequestTx{Tx: tx, context: ctx}
	missing := refuse("The code package does not exist in an Amazon S3 bucket of this Region.")
	if err := codePipelineBucket(q, from.Region, from.Bucket); errors.Is(err, catalog.ErrCodePipelineBucketMissing) {
		return nil, missing
	} else if err != nil {
		return nil, err
	}
	if err := s3Import(q, from.Bucket, from.Key); err != nil {
		return nil, err
	}
	var sequence, size int64
	var marker bool
	err := q.QueryRow("SELECT seq,marker,length(data) FROM aws_s3_versions WHERE bucket=? AND key=? AND (?='' OR version=?) ORDER BY seq DESC LIMIT 1",
		from.Bucket, from.Key, from.Version, from.Version).Scan(&sequence, &marker, &size)
	if errors.Is(err, sql.ErrNoRows) || err == nil && marker {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	if size > maxBytes {
		return nil, refuse(fmt.Sprintf("The code package is larger than %d KiB, the simulator's limit.", maxBytes>>10))
	}
	var data []byte
	err = q.QueryRow("SELECT data FROM aws_s3_versions WHERE seq=?", sequence).Scan(&data)
	return data, err
}
