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

// The HealthOmics bridge reads one local S3 object for a reference or read set
// import, or writes one for a read set export, with the permissions of the
// job's role and inside the caller's transaction: the role must be a native
// IAM role of this simulator that trusts omics.amazonaws.com and whose inline
// policies allow s3:GetObject or s3:PutObject on the object. It never calls
// anything outside the SQLite store.

const omicsService = "omics.amazonaws.com"

func omicsProblem(format string, args ...any) error {
	return &catalog.OmicsProblem{Message: fmt.Sprintf(format, args...)}
}

// OmicsRole checks that the role exists and trusts the service. A refusal is a
// *catalog.OmicsProblem.
func OmicsRole(ctx context.Context, tx *sql.Tx, roleARN string) error {
	name := omicsRoleName(roleARN)
	if !iamRoleName.MatchString(name) {
		return omicsProblem("The role %s is not a local IAM role.", roleARN)
	}
	role, err := iamReadRole(ctx, tx, name, false)
	var missing ssmFailure
	if errors.As(err, &missing) && missing.code == "NoSuchEntity" || err == nil && role.Arn != roleARN {
		return omicsProblem("The role %s does not exist.", roleARN)
	}
	if err != nil {
		return err
	}
	if trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, omicsService); err != nil || !trusted {
		return omicsProblem("The role %s does not trust %s.", roleARN, omicsService)
	}
	return nil
}

func omicsRoleName(roleARN string) string { return roleARN[strings.LastIndex(roleARN, "/")+1:] }

// omicsRoleAllows checks the role and that its policies allow the action on
// the object. A refusal is a *catalog.OmicsProblem.
func omicsRoleAllows(ctx context.Context, tx *sql.Tx, req catalog.OmicsObjectRequest, action, file string) error {
	if err := OmicsRole(ctx, tx, req.RoleARN); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT document FROM identity_policies WHERE name=?", omicsRoleName(req.RoleARN))
	if err != nil {
		return err
	}
	var documents []string
	for rows.Next() {
		var document string
		if err := rows.Scan(&document); err != nil {
			rows.Close()
			return err
		}
		documents = append(documents, document)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	object := "arn:aws:s3:::" + req.Bucket + "/" + req.Key
	allowed := false
	for _, document := range documents {
		policy, err := core.ParseRolePolicy([]byte(document))
		if err != nil {
			return omicsProblem("The role %s has an unreadable policy.", req.RoleARN)
		}
		switch core.Evaluate(policy, action, object) {
		case "explicitDeny":
			return omicsProblem("The role %s is denied %s on the %s file.", req.RoleARN, action, file)
		case "allowed":
			allowed = true
		}
	}
	if !allowed {
		return omicsProblem("The role %s is not allowed %s on the %s file.", req.RoleARN, action, file)
	}
	return nil
}

// OmicsExport writes one file of a read set export with the permissions of the
// export role, in the caller's transaction. A refusal is a *catalog.ObjectRefusal.
func OmicsExport(ctx context.Context, tx *sql.Tx, req catalog.OmicsObjectRequest, data []byte) error {
	err := omicsRoleAllows(ctx, tx, req, "s3:PutObject", "output")
	var problem *catalog.OmicsProblem
	if errors.As(err, &problem) {
		return &catalog.ObjectRefusal{Message: problem.Message}
	}
	if err != nil {
		return err
	}
	return writeRegionObject(ctx, tx, req.Region, req.Bucket, req.Key, "application/gzip", data)
}

// OmicsObject returns the bytes of the current version of one S3 object. A
// refusal is a *catalog.OmicsProblem.
func OmicsObject(ctx context.Context, tx *sql.Tx, req catalog.OmicsObjectRequest) ([]byte, error) {
	if err := omicsRoleAllows(ctx, tx, req, "s3:GetObject", "source"); err != nil {
		return nil, err
	}
	var region string
	err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", req.Bucket).Scan(&region)
	if errors.Is(err, sql.ErrNoRows) || err == nil && region != req.Region {
		return nil, omicsProblem("The bucket %s does not exist in %s.", req.Bucket, req.Region)
	}
	if err != nil {
		return nil, err
	}
	// A refused object is refused before its bytes are read.
	var etag string
	var size int
	err = tx.QueryRowContext(ctx, "SELECT etag,length(data) FROM objects WHERE bucket=? AND key=?", req.Bucket, req.Key).Scan(&etag, &size)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, omicsProblem("The source file does not exist.")
	}
	if err != nil {
		return nil, err
	}
	if strings.Contains(strings.Trim(etag, `"`), "-") {
		return nil, omicsProblem("The source file was uploaded in several parts; only single-part objects are read.")
	}
	if size > req.MaxBytes {
		return nil, omicsProblem("The source file is larger than %d bytes.", req.MaxBytes)
	}
	var data []byte
	err = tx.QueryRowContext(ctx, "SELECT data FROM objects WHERE bucket=? AND key=?", req.Bucket, req.Key).Scan(&data)
	return data, err
}
