package aws

import (
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// The Data Pipeline bridge gives the catalog service two trusted, bounded
// capabilities: resolving a native IAM role that trusts the Data Pipeline
// service, and copying one local S3 object under that role's permissions in
// the caller's transaction. It never calls anything outside the SQLite store.

const dataPipelineService = "datapipeline.amazonaws.com"

func dataPipelineProblem(format string, args ...any) error {
	return &catalog.DataPipelineProblem{Message: fmt.Sprintf(format, args...)}
}

func dataPipelineRole(ctx context.Context, tx *sql.Tx, name string) (catalog.DataPipelineRole, error) {
	if !iamRoleName.MatchString(name) {
		return catalog.DataPipelineRole{}, dataPipelineProblem("Role %q is not a local IAM role name.", name)
	}
	role, err := iamReadRole(ctx, tx, name, false)
	var missing ssmFailure
	if errors.As(err, &missing) && missing.code == "NoSuchEntity" {
		return catalog.DataPipelineRole{}, dataPipelineProblem("Role %q does not exist.", name)
	}
	if err != nil {
		return catalog.DataPipelineRole{}, err
	}
	trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, dataPipelineService)
	if err != nil || !trusted {
		return catalog.DataPipelineRole{}, dataPipelineProblem("Role %q does not trust %s.", name, dataPipelineService)
	}
	return catalog.DataPipelineRole{Name: role.RoleName, ARN: role.Arn, ID: role.RoleID}, nil
}

// DataPipelineRole resolves a pipeline role by name.
func DataPipelineRole(ctx context.Context, tx *sql.Tx, name string) (catalog.DataPipelineRole, error) {
	return dataPipelineRole(ctx, tx, name)
}

// DataPipelineCopy copies the current version of one S3 object to another key
// with the permissions of the pipeline role. A refusal is reported as a
// *catalog.DataPipelineProblem and writes nothing.
func DataPipelineCopy(ctx context.Context, tx *sql.Tx, req catalog.DataPipelineCopyRequest) (catalog.DataPipelineCopyResult, error) {
	var none catalog.DataPipelineCopyResult
	role, err := dataPipelineRole(ctx, tx, req.Role)
	if err != nil {
		return none, err
	}
	if role.ID != req.RoleID {
		return none, dataPipelineProblem("Role %q was replaced after the pipeline was activated.", req.Role)
	}
	var document string
	err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.Name).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return none, dataPipelineProblem("Role %q has no permissions.", req.Role)
	}
	if err != nil {
		return none, err
	}
	policy, err := core.ParseRolePolicy([]byte(document))
	if err != nil {
		return none, dataPipelineProblem("Role %q has an unreadable policy.", req.Role)
	}
	if core.Evaluate(policy, "s3:GetObject", "arn:aws:s3:::"+req.InputBucket+"/"+req.InputKey) != "allowed" {
		return none, dataPipelineProblem("Role %q is not allowed s3:GetObject on the input object.", req.Role)
	}
	if core.Evaluate(policy, "s3:PutObject", "arn:aws:s3:::"+req.OutputBucket+"/"+req.OutputKey) != "allowed" {
		return none, dataPipelineProblem("Role %q is not allowed s3:PutObject on the output object.", req.Role)
	}
	for _, bucket := range []string{req.InputBucket, req.OutputBucket} {
		var region string
		err = tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", bucket).Scan(&region)
		if errors.Is(err, sql.ErrNoRows) {
			return none, dataPipelineProblem("Bucket %q does not exist.", bucket)
		}
		if err != nil {
			return none, err
		}
		if region != req.Region {
			return none, dataPipelineProblem("Bucket %q is not in Region %s.", bucket, req.Region)
		}
	}
	q := &s3RequestTx{Tx: tx, context: ctx}
	if err = s3Import(q, req.InputBucket, req.InputKey); err != nil {
		return none, err
	}
	source, err := s3Latest(q, req.InputBucket, req.InputKey)
	if errors.Is(err, sql.ErrNoRows) || err == nil && source.Marker {
		return none, dataPipelineProblem("The input object does not exist.")
	}
	if err != nil {
		return none, err
	}
	switch {
	case strings.Contains(strings.Trim(source.ETag, `"`), "-"):
		return none, dataPipelineProblem("The input object was uploaded in several parts; only single-part objects are copied.")
	case len(source.Data) > req.MaxBytes:
		return none, dataPipelineProblem("The input object is larger than %d bytes.", req.MaxBytes)
	case bytes.IndexByte(source.Data, 0) >= 0:
		return none, dataPipelineProblem("The input object contains NUL bytes; only text files are copied.")
	case !utf8.Valid(source.Data):
		return none, dataPipelineProblem("The input object is not valid UTF-8.")
	case bytes.IndexByte(source.Data, '\r') >= 0:
		return none, dataPipelineProblem("The input object has CR bytes; only LF line endings are copied unchanged.")
	}
	sum := md5.Sum(source.Data)
	written, err := s3PutTx(q, req.OutputBucket, req.OutputKey, source.ContentType, source.Data, "", "", `"`+hex.EncodeToString(sum[:])+`"`)
	var failure *core.Error
	if errors.As(err, &failure) {
		return none, dataPipelineProblem("The output object could not be written: %s", failure.Message)
	}
	if err != nil {
		return none, err
	}
	return catalog.DataPipelineCopyResult{InputVersion: source.ID, OutputVersion: written.ID, Bytes: len(source.Data)}, nil
}
