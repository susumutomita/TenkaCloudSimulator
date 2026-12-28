package aws

import (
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

// The Database Migration Service bridge reads and writes local S3 objects
// with the permissions of an endpoint's service access role, as DMS does when
// it runs a task: the role must exist, trust dms.amazonaws.com, and its policy
// must allow s3:ListBucket on the source bucket, s3:GetObject on each source
// object and s3:PutObject on the target object. Buckets must be in the task's
// Region. It works in the caller's transaction and never leaves the store.

const dmsService = "dms.amazonaws.com"

// LocalDMS returns the trusted bridge used by the catalog service.
func LocalDMS() *catalog.DMSBridge { return &catalog.DMSBridge{Read: dmsRead, Write: dmsWrite} }

func dmsProblem(format string, args ...any) error {
	return &catalog.DMSProblem{Message: fmt.Sprintf(format, args...)}
}

// dmsPolicy resolves the service access role and its identity policy.
func dmsPolicy(ctx context.Context, tx *sql.Tx, roleARN string) (core.Policy, error) {
	var none core.Policy
	i := strings.Index(roleARN, ":role/")
	name := ""
	if i >= 0 {
		name = roleARN[i+len(":role/"):]
	}
	if !iamRoleName.MatchString(name) {
		return none, dmsProblem("The service access role %s is not a role of this simulator account.", roleARN)
	}
	role, err := iamReadRole(ctx, tx, name, false)
	var missing ssmFailure
	if errors.As(err, &missing) {
		return none, dmsProblem("The service access role %s does not exist.", roleARN)
	}
	if err != nil {
		return none, err
	}
	if role.Arn != roleARN {
		return none, dmsProblem("The service access role %s does not exist.", roleARN)
	}
	if trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, dmsService); err != nil || !trusted {
		return none, dmsProblem("The service access role %s does not trust %s.", roleARN, dmsService)
	}
	var document string
	err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.RoleName).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return none, dmsProblem("The service access role %s has no policy that allows S3 access.", roleARN)
	}
	if err != nil {
		return none, err
	}
	policy, err := core.ParseRolePolicy([]byte(document))
	if err != nil {
		return none, dmsProblem("The policy of the service access role %s cannot be evaluated.", roleARN)
	}
	return policy, nil
}

func dmsBucketIn(ctx context.Context, tx *sql.Tx, bucket, region string) error {
	var actual string
	err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", bucket).Scan(&actual)
	if errors.Is(err, sql.ErrNoRows) || err == nil && actual != region {
		return dmsProblem("Bucket %s does not exist in %s.", bucket, region)
	}
	return err
}

func dmsRead(ctx context.Context, tx *sql.Tx, req catalog.DMSRead) ([]catalog.DMSObject, error) {
	policy, err := dmsPolicy(ctx, tx, req.Role)
	if err != nil {
		return nil, err
	}
	if err := dmsBucketIn(ctx, tx, req.Bucket, req.Region); err != nil {
		return nil, err
	}
	if core.Evaluate(policy, "s3:ListBucket", "arn:aws:s3:::"+req.Bucket) != "allowed" {
		return nil, dmsProblem("Access denied: the service access role may not list bucket %s.", req.Bucket)
	}
	rows, err := tx.QueryContext(ctx, "SELECT key,data FROM objects WHERE bucket=? AND substr(key,1,?)=? ORDER BY key", req.Bucket, utf8.RuneCountInString(req.Prefix), req.Prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []catalog.DMSObject
	total := 0
	for rows.Next() {
		var o catalog.DMSObject
		if err := rows.Scan(&o.Key, &o.Data); err != nil {
			return nil, err
		}
		rest := strings.TrimPrefix(o.Key, req.Prefix)
		if rest == "" || strings.Contains(rest, "/") {
			continue // a folder marker or an object of a nested folder is not a data file of this table
		}
		total += len(o.Data)
		out = append(out, o)
		if len(out) > req.MaxObjects || total > req.MaxBytes {
			return nil, dmsProblem("The source folder holds more than %d objects or the run would read more than %d bytes, the local limits.", req.MaxObjects, req.MaxBytes)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, o := range out {
		if core.Evaluate(policy, "s3:GetObject", "arn:aws:s3:::"+req.Bucket+"/"+o.Key) != "allowed" {
			return nil, dmsProblem("Access denied: the service access role may not read s3://%s/%s.", req.Bucket, o.Key)
		}
	}
	return out, nil
}

func dmsWrite(ctx context.Context, tx *sql.Tx, req catalog.DMSWrite) error {
	policy, err := dmsPolicy(ctx, tx, req.Role)
	if err != nil {
		return err
	}
	if err := dmsBucketIn(ctx, tx, req.Bucket, req.Region); err != nil {
		return err
	}
	if core.Evaluate(policy, "s3:PutObject", "arn:aws:s3:::"+req.Bucket+"/"+req.Key) != "allowed" {
		return dmsProblem("Access denied: the service access role may not write s3://%s/%s.", req.Bucket, req.Key)
	}
	if len(req.Data) > core.MaxObjectBytes {
		return dmsProblem("The target object exceeds the local object size limit.")
	}
	sum := md5.Sum(req.Data)
	_, err = s3PutTx(&s3RequestTx{Tx: tx, context: ctx}, req.Bucket, req.Key, "text/csv", req.Data, "", "", `"`+hex.EncodeToString(sum[:])+`"`)
	var coded *core.Error
	if errors.As(err, &coded) {
		return dmsProblem("Writing s3://%s/%s failed: %s", req.Bucket, req.Key, coded.Message)
	}
	return err
}
