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

// LocalComprehendS3, LocalComprehendMedicalS3, LocalSageMakerS3 and
// LocalQBusinessS3 give Amazon Comprehend, Amazon Comprehend Medical, Amazon
// SageMaker AI and Amazon Q Business the S3 access of the role that the request
// names, not the caller's.
var (
	LocalComprehendS3        = serviceRoleS3("comprehend.amazonaws.com", "data access role")
	LocalComprehendMedicalS3 = serviceRoleS3("comprehendmedical.amazonaws.com", "data access role")
	LocalSageMakerS3         = serviceRoleS3("sagemaker.amazonaws.com", "execution role")
	LocalQBusinessS3         = serviceRoleS3("qbusiness.amazonaws.com", "role")
)

// serviceRoleS3 binds that access to one service. The role must be a role of
// the simulator account that trusts the service, and its identity policy must
// allow s3:ListBucket on the bucket and s3:GetObject on each object read, or
// s3:PutObject on the object written; one Exact object needs no listing. The
// bucket must be in the request's Region. A read returns every object whose
// key starts with the request key, in key order, skipping empty folder markers
// that end in "/". The caller owns the transaction. Refusals are
// *catalog.ComprehendS3Error.
func serviceRoleS3(service, noun string) func(context.Context, *sql.Tx, catalog.ComprehendS3Request) ([]catalog.ComprehendS3Object, error) {
	return func(ctx context.Context, tx *sql.Tx, req catalog.ComprehendS3Request) ([]catalog.ComprehendS3Object, error) {
		return roleObjects(ctx, tx, service, noun, req)
	}
}

func roleObjects(ctx context.Context, tx *sql.Tx, service, noun string, req catalog.ComprehendS3Request) ([]catalog.ComprehendS3Object, error) {
	deny := func(format string, args ...any) ([]catalog.ComprehendS3Object, error) {
		return nil, &catalog.ComprehendS3Error{Message: fmt.Sprintf(format, args...)}
	}
	const rolePrefix = "arn:aws:iam::000000000000:role/"
	name, ok := strings.CutPrefix(req.Role, rolePrefix)
	if !ok || !iamRoleName.MatchString(name) {
		return deny("The %s %q is not a role of this simulator account.", noun, req.Role)
	}
	role, err := iamReadRole(ctx, tx, name, false)
	var missing ssmFailure
	if errors.As(err, &missing) {
		return deny("The %s %s does not exist.", noun, name)
	}
	if err != nil {
		return nil, err
	}
	trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, service)
	if err != nil || !trusted {
		return deny("The %s %s does not trust %s.", noun, name, service)
	}
	var region, document string
	if err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", req.Bucket).Scan(&region); errors.Is(err, sql.ErrNoRows) || err == nil && region != req.Region {
		return deny("Bucket %s does not exist in %s.", req.Bucket, req.Region)
	} else if err != nil {
		return nil, err
	}
	err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.RoleName).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return deny("The %s %s has no policy that allows S3 access.", noun, name)
	}
	if err != nil {
		return nil, err
	}
	policy, err := core.ParseRolePolicy([]byte(document))
	if err != nil {
		return deny("The policy of %s %s cannot be evaluated.", noun, name)
	}
	for _, need := range req.Needs {
		if core.Evaluate(policy, need[0], need[1]) != "allowed" {
			return deny("Access denied: role %s may not call %s on %s.", name, need[0], need[1])
		}
	}
	if req.Write {
		resource := "arn:aws:s3:::" + req.Bucket + "/" + req.Key
		if core.Evaluate(policy, "s3:PutObject", resource) != "allowed" {
			return deny("Access denied: role %s may not write %s.", name, resource)
		}
		if !validS3Key(req.Key) {
			return deny("The output key is not a valid S3 key of 1 to 1024 bytes. Shorten the output location.")
		}
		if len(req.Data) > core.MaxObjectBytes {
			return deny("The output exceeds the object size limit.")
		}
		sum, contentType := md5.Sum(req.Data), "application/gzip"
		if req.ContentType != "" {
			contentType = req.ContentType
		}
		if _, err := s3PutTx(&s3RequestTx{Tx: tx, context: ctx}, req.Bucket, req.Key, contentType, req.Data, "", "", `"`+hex.EncodeToString(sum[:])+`"`); readFailed(err) {
			return nil, err
		} else if err != nil {
			return deny("Writing %s failed: the object cannot be stored.", resource)
		}
		return nil, nil
	}
	selected := "substr(key, 1, length(?1))=?1"
	if req.Exact {
		selected = "key=?1"
	} else if core.Evaluate(policy, "s3:ListBucket", "arn:aws:s3:::"+req.Bucket) != "allowed" {
		return deny("Access denied: role %s may not list bucket %s.", name, req.Bucket)
	}
	rows, err := tx.QueryContext(ctx, "SELECT key, length(data) FROM objects WHERE bucket=?2 AND "+selected+" ORDER BY key", req.Key, req.Bucket)
	if err != nil {
		return nil, err
	}
	type entry struct {
		key  string
		size int
	}
	var keys []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.key, &e.size); err != nil {
			rows.Close()
			return nil, err
		}
		if e.size == 0 && strings.HasSuffix(e.key, "/") || req.Select != nil && !req.Select(e.key, e.size) {
			continue
		}
		keys = append(keys, e)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if len(keys) == 0 && req.Select == nil {
		return deny("No object of bucket %s has a key that starts with %q.", req.Bucket, req.Key)
	}
	if len(keys) > req.MaxObjects {
		return deny("More than %d objects start with s3://%s/%s.", req.MaxObjects, req.Bucket, req.Key)
	}
	total := 0
	for _, e := range keys {
		total += e.size
	}
	if total > req.MaxBytes {
		return deny("The objects under s3://%s/%s hold more than %d bytes.", req.Bucket, req.Key, req.MaxBytes)
	}
	out := make([]catalog.ComprehendS3Object, 0, len(keys))
	for _, e := range keys {
		resource := "arn:aws:s3:::" + req.Bucket + "/" + e.key
		if core.Evaluate(policy, "s3:GetObject", resource) != "allowed" {
			return deny("Access denied: role %s may not read %s.", name, resource)
		}
		data, err := core.ReadObjectSnapshot(ctx, tx, req.Region, req.Bucket, e.key, req.MaxBytes)
		if err != nil {
			return nil, err
		}
		out = append(out, catalog.ComprehendS3Object{Key: e.key, Data: data})
	}
	return out, nil
}
