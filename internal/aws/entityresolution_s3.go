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

// LocalEntityResolutionObject gives an Entity Resolution matching job the S3
// access of the workflow's IAM role: the role must exist, trust
// entityresolution.amazonaws.com, and its identity policy must allow
// s3:ListBucket on the bucket to list, s3:GetObject to read and s3:PutObject
// to write. The bucket must live in the workflow's Region. The role is
// checked, not the caller, as AWS does when the service runs the job. The
// caller owns the transaction. A refusal is *catalog.EntityResolutionObjectError;
// any other error is a fault of the store.
func LocalEntityResolutionObject(ctx context.Context, tx *sql.Tx, req catalog.EntityResolutionObjectRequest) (catalog.EntityResolutionObjectResult, error) {
	var none catalog.EntityResolutionObjectResult
	deny := func(format string, args ...any) (catalog.EntityResolutionObjectResult, error) {
		return none, &catalog.EntityResolutionObjectError{Message: fmt.Sprintf(format, args...)}
	}
	const rolePrefix = "arn:aws:iam::000000000000:role/"
	name, ok := strings.CutPrefix(req.Role, rolePrefix)
	if !ok || !iamRoleName.MatchString(name) {
		return deny("The workflow role %q is not a role of this simulator account.", req.Role)
	}
	role, err := iamReadRole(ctx, tx, name, false)
	var missing ssmFailure
	if errors.As(err, &missing) {
		return deny("The workflow role %s does not exist.", name)
	}
	if err != nil {
		return none, err
	}
	trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, "entityresolution.amazonaws.com")
	if err != nil || !trusted {
		return deny("The workflow role %s does not trust entityresolution.amazonaws.com.", name)
	}
	var region, document string
	if err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", req.Bucket).Scan(&region); errors.Is(err, sql.ErrNoRows) || err == nil && region != req.Region {
		return deny("Bucket %s does not exist in %s.", req.Bucket, req.Region)
	} else if err != nil {
		return none, err
	}
	err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.RoleName).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return deny("The workflow role %s has no policy that allows S3 access.", name)
	}
	if err != nil {
		return none, err
	}
	policy, err := core.ParseRolePolicy([]byte(document))
	if err != nil {
		return deny("The policy of workflow role %s cannot be evaluated.", name)
	}
	if req.List {
		if core.Evaluate(policy, "s3:ListBucket", "arn:aws:s3:::"+req.Bucket) != "allowed" {
			return deny("Access denied: role %s may not list bucket %s.", name, req.Bucket)
		}
		// One key more than Max shows the caller that the prefix holds too many.
		prefix := req.ListPrefix()
		rows, err := tx.QueryContext(ctx, `SELECT key FROM objects
			WHERE bucket=? AND (key=? OR substr(key,1,length(?))=?)
			AND substr(key,-1) <> '/' ORDER BY key LIMIT ?`, req.Bucket, req.Key, prefix, prefix, req.Max+1)
		if err != nil {
			return none, err
		}
		defer rows.Close()
		var out catalog.EntityResolutionObjectResult
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				return none, err
			}
			out.Keys = append(out.Keys, key)
		}
		if err := rows.Err(); err != nil {
			return none, err
		}
		// Markers do not count against the CSV limit, but even an empty folder
		// makes a same-named file ambiguous.
		if len(out.Keys) == 1 && out.Keys[0] == req.Key {
			var folder bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM objects
    WHERE bucket=? AND substr(key,1,length(?))=?)`, req.Bucket, prefix, prefix).Scan(&folder); err != nil {
				return none, err
			}
			if folder {
				return deny("The input location identifies both an object and a folder. Add a trailing slash to select the folder.")
			}
		}
		return out, nil
	}
	resource := "arn:aws:s3:::" + req.Bucket + "/" + req.Key
	if req.Write {
		if core.Evaluate(policy, "s3:PutObject", resource) != "allowed" {
			return deny("Access denied: role %s may not write %s.", name, resource)
		}
		if !validS3Key(req.Key) {
			return deny("The output key of %d bytes cannot be written: an S3 object key is printable UTF-8 of at most 1024 bytes.", len(req.Key))
		}
		if len(req.Data) > core.MaxObjectBytes {
			return deny("The output exceeds the object size limit.")
		}
		sum := md5.Sum(req.Data)
		if _, err := s3PutTx(&s3RequestTx{Tx: tx, context: ctx}, req.Bucket, req.Key, "text/csv", req.Data, "", "*", `"`+hex.EncodeToString(sum[:])+`"`); err != nil {
			var refused *core.Error
			if errors.As(err, &refused) && refused.Code != "InternalError" {
				return deny("Writing %s failed: %s", resource, refused.Message)
			}
			return none, err
		}
		return none, nil
	}
	if core.Evaluate(policy, "s3:GetObject", resource) != "allowed" {
		return deny("Access denied: role %s may not read %s.", name, resource)
	}
	data, err := core.ReadObjectSnapshot(ctx, tx, req.Region, req.Bucket, req.Key, req.Max)
	if errors.Is(err, sql.ErrNoRows) {
		return deny("The object %s does not exist or is larger than %d bytes.", resource, req.Max)
	}
	return catalog.EntityResolutionObjectResult{Data: data}, err
}
