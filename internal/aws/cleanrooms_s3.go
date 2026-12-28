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

// LocalCleanRoomsS3 gives an AWS Clean Rooms protected query the Glue and S3
// access of the role a member named: the configured table association's role
// to read the table, or the membership's result role to write the result. The
// role must exist, trust cleanrooms.amazonaws.com and its identity policy must
// allow glue:GetTable on the table, s3:ListBucket on the bucket, s3:GetObject
// on each object read or s3:PutObject on the result. A "put" without a role
// writes for a caller the Clean Rooms handler already authorized. The bucket
// must live in the query's Region. Missing roles, buckets, objects, denied
// access and writes the store refuses are *catalog.CleanRoomsS3Error; any other
// error is a fault of the store. The caller owns the transaction.
func LocalCleanRoomsS3(ctx context.Context, tx *sql.Tx, req catalog.CleanRoomsS3Request) ([]catalog.CleanRoomsS3Object, error) {
	fail := func(code, format string, args ...any) ([]catalog.CleanRoomsS3Object, error) {
		return nil, &catalog.CleanRoomsS3Error{Code: code, Message: fmt.Sprintf(format, args...)}
	}
	var policy core.Policy
	name := ""
	if req.Role != "" || req.Op != "put" {
		const rolePrefix = "arn:aws:iam::000000000000:role/"
		name = strings.TrimPrefix(req.Role, rolePrefix)
		if !strings.HasPrefix(req.Role, rolePrefix) || !iamRoleName.MatchString(name) {
			return fail("RESOURCE_ACCESS_DENIED", "The role %q is not a role of this simulator account.", req.Role)
		}
		role, err := iamReadRole(ctx, tx, name, false)
		var missing ssmFailure
		if errors.As(err, &missing) {
			return fail("RESOURCE_ACCESS_DENIED", "The role %s does not exist.", name)
		}
		if err != nil {
			return nil, err
		}
		if trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, "cleanrooms.amazonaws.com"); err != nil || !trusted {
			return fail("RESOURCE_ACCESS_DENIED", "The role %s does not trust cleanrooms.amazonaws.com.", name)
		}
		var document string
		err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.RoleName).Scan(&document)
		if errors.Is(err, sql.ErrNoRows) {
			return fail("RESOURCE_ACCESS_DENIED", "The role %s has no policy.", name)
		}
		if err != nil {
			return nil, err
		}
		if policy, err = core.ParseRolePolicy([]byte(document)); err != nil {
			return fail("RESOURCE_ACCESS_DENIED", "The policy of role %s cannot be evaluated.", name)
		}
	}
	allowed := func(action, resource string) bool {
		return name == "" || core.Evaluate(policy, action, resource) == "allowed"
	}
	if req.Op == "table" {
		if !allowed("glue:GetTable", req.GlueTable) {
			return fail("RESOURCE_ACCESS_DENIED", "Access denied: role %s may not call glue:GetTable on %s.", name, req.GlueTable)
		}
		return nil, nil
	}
	var region string
	if err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", req.Bucket).Scan(&region); errors.Is(err, sql.ErrNoRows) || err == nil && region != req.Region {
		return fail("RESOURCE_NOT_FOUND", "Bucket %s does not exist in %s.", req.Bucket, req.Region)
	} else if err != nil {
		return nil, err
	}
	resource := "arn:aws:s3:::" + req.Bucket + "/" + req.Key
	switch req.Op {
	case "list":
		if !allowed("s3:ListBucket", "arn:aws:s3:::"+req.Bucket) {
			return fail("RESOURCE_ACCESS_DENIED", "Access denied: role %s may not list bucket %s.", name, req.Bucket)
		}
		pattern := strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(req.Key) + "%"
		rows, err := tx.QueryContext(ctx, `SELECT key FROM objects WHERE bucket=? AND key LIKE ? ESCAPE '\' ORDER BY key LIMIT ?`, req.Bucket, pattern, req.Max+1)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []catalog.CleanRoomsS3Object
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				return nil, err
			}
			out = append(out, catalog.CleanRoomsS3Object{Key: key})
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(out) > req.Max {
			return fail("INSUFFICIENT_COMPUTE", "The table location holds more than %d objects, the simulator's limit.", req.Max)
		}
		return out, nil
	case "get":
		if !allowed("s3:GetObject", resource) {
			return fail("RESOURCE_ACCESS_DENIED", "Access denied: role %s may not read %s.", name, resource)
		}
		data, err := core.ReadObjectSnapshot(ctx, tx, req.Region, req.Bucket, req.Key, req.Max)
		if errors.Is(err, sql.ErrNoRows) {
			return fail("INSUFFICIENT_COMPUTE", "The object %s does not exist or the table data exceeds %d bytes, the simulator's limit.", resource, req.Max)
		}
		if err != nil {
			return nil, err
		}
		return []catalog.CleanRoomsS3Object{{Key: req.Key, Data: data}}, nil
	case "put":
		if !allowed("s3:PutObject", resource) {
			return fail("RESOURCE_ACCESS_DENIED", "Access denied: role %s may not write %s.", name, resource)
		}
		if !validS3Key(req.Key) {
			return fail("INVALID_RESOURCE", "The result key of %d bytes cannot be written: an S3 object key is printable UTF-8 of at most 1024 bytes.", len(req.Key))
		}
		if len(req.Data) > core.MaxObjectBytes {
			return fail("INSUFFICIENT_COMPUTE", "The result exceeds the object size limit.")
		}
		sum := md5.Sum(req.Data)
		if _, err := s3PutTx(&s3RequestTx{Tx: tx, context: ctx}, req.Bucket, req.Key, "text/csv", req.Data, "", "*", `"`+hex.EncodeToString(sum[:])+`"`); err != nil {
			var refused *core.Error
			if errors.As(err, &refused) && refused.Code != "InternalError" {
				return fail("INVALID_RESOURCE", "Writing %s failed: %s", resource, refused.Message)
			}
			return nil, err
		}
		return nil, nil
	}
	return nil, fmt.Errorf("unknown Clean Rooms S3 operation %q", req.Op)
}
