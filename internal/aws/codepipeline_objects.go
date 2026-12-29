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

// LocalCodePipelineS3 gives AWS CodePipeline actions the native IAM role and
// S3 stores. The caller owns the SQLite transaction, so an object written by
// an action and the execution state recording it share one commit. A bucket
// in another Region is treated as missing, because Regions are isolated.
var LocalCodePipelineS3 = &catalog.CodePipelineObjects{
	Role: func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) string, error) {
		name, ok := strings.CutPrefix(roleARN, "arn:aws:iam::000000000000:role/")
		if !ok || !iamRoleName.MatchString(name) {
			return nil, catalog.ErrCodePipelineRole
		}
		role, err := iamReadRole(ctx, tx, name, false)
		if readFailed(err) {
			return nil, err
		}
		if err != nil || role.Arn != roleARN {
			return nil, catalog.ErrCodePipelineRole
		}
		if trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, "codepipeline.amazonaws.com"); err != nil || !trusted {
			return nil, catalog.ErrCodePipelineRole
		}
		var document string
		err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.RoleName).Scan(&document)
		if errors.Is(err, sql.ErrNoRows) {
			// A role without a policy allows nothing.
			return func(string, string) string { return "implicitDeny" }, nil
		}
		if err != nil {
			return nil, err
		}
		policy, err := core.ParseRolePolicy([]byte(document))
		if err != nil {
			return nil, err
		}
		return func(action, resource string) string { return core.Evaluate(policy, action, resource) }, nil
	},
	Versioned: func(ctx context.Context, tx *sql.Tx, region, bucket string) (bool, error) {
		q := &s3RequestTx{Tx: tx, context: ctx}
		if err := codePipelineBucket(q, region, bucket); err != nil {
			return false, err
		}
		state, err := s3State(q, bucket)
		return state == "Enabled", err
	},
	Read: func(ctx context.Context, tx *sql.Tx, region, bucket, key string) (catalog.CodePipelineObject, error) {
		q := &s3RequestTx{Tx: tx, context: ctx}
		if err := codePipelineBucket(q, region, bucket); err != nil {
			return catalog.CodePipelineObject{}, err
		}
		if err := s3Import(q, bucket, key); err != nil {
			return catalog.CodePipelineObject{}, err
		}
		v, err := s3Latest(q, bucket, key)
		if errors.Is(err, sql.ErrNoRows) || err == nil && v.Marker {
			return catalog.CodePipelineObject{}, catalog.ErrCodePipelineObjectMissing
		}
		if err != nil {
			return catalog.CodePipelineObject{}, err
		}
		return catalog.CodePipelineObject{Data: v.Data, VersionID: v.ID, ETag: v.ETag, Modified: v.Modified}, nil
	},
	Write: func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error {
		// The same rule as a native PutObject, so every stored object can be
		// read and deleted through S3.
		if key == "" || len(key) > 1024 || !validText(key) {
			return catalog.ErrCodePipelineKeyInvalid
		}
		q := &s3RequestTx{Tx: tx, context: ctx}
		if err := codePipelineBucket(q, region, bucket); err != nil {
			return err
		}
		sum := md5.Sum(data)
		_, err := s3PutTx(q, bucket, key, "application/octet-stream", data, "", "", `"`+hex.EncodeToString(sum[:])+`"`)
		var refused *core.Error
		if errors.As(err, &refused) {
			return catalog.ErrCodePipelineStoreFull
		}
		return err
	},
}

func codePipelineBucket(q s3Query, region, bucket string) error {
	var found string
	err := q.QueryRow("SELECT region FROM buckets WHERE name=?", bucket).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) || err == nil && found != region {
		return catalog.ErrCodePipelineBucketMissing
	}
	return err
}
