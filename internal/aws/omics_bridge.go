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

// The HealthOmics bridge reads one local S3 object for a reference import
// with the permissions of the import role, inside the caller's transaction:
// the role must be a native IAM role of this simulator that trusts
// omics.amazonaws.com and whose inline policies allow s3:GetObject on the
// object. It never calls anything outside the SQLite store.

const omicsService = "omics.amazonaws.com"

func omicsProblem(format string, args ...any) error {
	return &catalog.OmicsProblem{Message: fmt.Sprintf(format, args...)}
}

// OmicsObject returns the bytes of the current version of one S3 object. A
// refusal is a *catalog.OmicsProblem.
func OmicsObject(ctx context.Context, tx *sql.Tx, req catalog.OmicsObjectRequest) ([]byte, error) {
	name := req.RoleARN[strings.LastIndex(req.RoleARN, "/")+1:]
	if !iamRoleName.MatchString(name) {
		return nil, omicsProblem("The role %s is not a local IAM role.", req.RoleARN)
	}
	role, err := iamReadRole(ctx, tx, name, false)
	var missing ssmFailure
	if errors.As(err, &missing) && missing.code == "NoSuchEntity" || err == nil && role.Arn != req.RoleARN {
		return nil, omicsProblem("The role %s does not exist.", req.RoleARN)
	}
	if err != nil {
		return nil, err
	}
	if trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, omicsService); err != nil || !trusted {
		return nil, omicsProblem("The role %s does not trust %s.", req.RoleARN, omicsService)
	}
	rows, err := tx.QueryContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.RoleName)
	if err != nil {
		return nil, err
	}
	var documents []string
	for rows.Next() {
		var document string
		if err := rows.Scan(&document); err != nil {
			rows.Close()
			return nil, err
		}
		documents = append(documents, document)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	object := "arn:aws:s3:::" + req.Bucket + "/" + req.Key
	allowed := false
	for _, document := range documents {
		policy, err := core.ParsePolicy([]byte(document))
		if err != nil {
			return nil, omicsProblem("The role %s has an unreadable policy.", req.RoleARN)
		}
		switch core.Evaluate(policy, "s3:GetObject", object) {
		case "explicitDeny":
			return nil, omicsProblem("The role %s is denied s3:GetObject on the source file.", req.RoleARN)
		case "allowed":
			allowed = true
		}
	}
	if !allowed {
		return nil, omicsProblem("The role %s is not allowed s3:GetObject on the source file.", req.RoleARN)
	}
	var region string
	err = tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", req.Bucket).Scan(&region)
	if errors.Is(err, sql.ErrNoRows) || err == nil && region != req.Region {
		return nil, omicsProblem("The bucket %s does not exist in %s.", req.Bucket, req.Region)
	}
	if err != nil {
		return nil, err
	}
	q := &s3RequestTx{Tx: tx, context: ctx}
	if err = s3Import(q, req.Bucket, req.Key); err != nil {
		return nil, err
	}
	source, err := s3Latest(q, req.Bucket, req.Key)
	if errors.Is(err, sql.ErrNoRows) || err == nil && source.Marker {
		return nil, omicsProblem("The source file does not exist.")
	}
	if err != nil {
		return nil, err
	}
	if strings.Contains(strings.Trim(source.ETag, `"`), "-") {
		return nil, omicsProblem("The source file was uploaded in several parts; only single-part objects are read.")
	}
	if len(source.Data) > req.MaxBytes {
		return nil, omicsProblem("The source file is larger than %d bytes.", req.MaxBytes)
	}
	return source.Data, nil
}
