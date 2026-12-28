package aws

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// LocalEMR is the trusted native composition behind Amazon EMR clusters. It
// resolves the service role and the EC2 instance profile in the native IAM
// store and runs an S3DistCp step as a copy between two prefixes of the native
// S3 store, authorized by the policy of the instance profile's role.
func LocalEMR() *catalog.EMRBridge {
	return &catalog.EMRBridge{Roles: emrRoles, Copy: emrCopy}
}

func emrInvalid(message string) error { return catalog.Failure("ValidationException", message) }

func emrRoles(ctx context.Context, tx *sql.Tx, serviceRole, profile string) (catalog.EMRRoles, error) {
	var out catalog.EMRRoles
	role, err := iamManagedRole(ctx, tx, serviceRole)
	if readFailed(err) {
		return out, err
	}
	if err != nil || role.RoleName != serviceRole {
		return out, emrInvalid("ServiceRole must name an existing native IAM role.")
	}
	if trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, "elasticmapreduce.amazonaws.com"); err != nil || !trusted {
		return out, emrInvalid("ServiceRole must trust elasticmapreduce.amazonaws.com.")
	}
	member, p, err := emrProfileRole(ctx, tx, profile)
	if readFailed(err) {
		return out, err
	}
	if err != nil {
		return out, emrInvalid("JobFlowRole must name a native IAM instance profile holding one role of the same name that trusts ec2.amazonaws.com.")
	}
	return catalog.EMRRoles{ServiceRole: role.RoleName, ServiceRoleID: role.RoleID, Profile: p.InstanceProfileName,
		ProfileID: p.InstanceProfileID, Role: member.RoleName, RoleID: member.RoleID}, nil
}

// emrProfileRole returns the single role of a live instance profile when the
// role has the profile's name and trusts EC2.
func emrProfileRole(ctx context.Context, tx *sql.Tx, name string) (IAMRole, IAMInstanceProfile, error) {
	p, err := iamProfileRead(ctx, tx, name, false)
	if err != nil {
		return IAMRole{}, p, err
	}
	if p.InstanceProfileName != name || len(p.Roles) != 1 || p.Roles[0].RoleName != name {
		return IAMRole{}, p, ssmFailure{"InvalidInput", "The instance profile must hold one role of the same name."}
	}
	if trusted, err := iamTrustForService(p.Roles[0].AssumeRolePolicyDocument, "ec2.amazonaws.com"); err != nil || !trusted {
		return IAMRole{}, p, ssmFailure{"InvalidInput", "The role of the instance profile must trust EC2."}
	}
	return p.Roles[0], p, nil
}

func emrDenied(message string) error {
	return &catalog.EMRCopyFailure{Reason: "AccessDenied", Message: message}
}

// emrCopy runs one step. Business failures are *EMRCopyFailure; the caller
// rolls back every write of the step.
func emrCopy(ctx context.Context, tx *sql.Tx, c catalog.EMRCopy) (catalog.EMRCopyResult, error) {
	var result catalog.EMRCopyResult
	role, profile, err := emrProfileRole(ctx, tx, c.Roles.Profile)
	if readFailed(err) {
		return result, err
	}
	if err != nil || profile.InstanceProfileID != c.Roles.ProfileID || role.RoleID != c.Roles.RoleID || role.RoleName != c.Roles.Role {
		return result, &catalog.EMRCopyFailure{Reason: "InvalidInstanceProfile", Message: "The cluster's instance profile or its role was replaced, removed or no longer trusts EC2."}
	}
	var document string
	err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.RoleName).Scan(&document)
	var policy core.Policy
	if err == nil {
		policy, err = core.ParseRolePolicy([]byte(document))
	}
	if errors.Is(err, sql.ErrNoRows) {
		return result, emrDenied("The instance profile role has no permissions.")
	} else if err != nil {
		return result, err
	}
	allowed := func(action, resource string) bool { return core.Evaluate(policy, action, resource) == "allowed" }
	for _, bucket := range []string{c.SrcBucket, c.DstBucket} {
		var region string
		err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", bucket).Scan(&region)
		if errors.Is(err, sql.ErrNoRows) || err == nil && region != c.Region {
			return result, &catalog.EMRCopyFailure{Reason: "NoSuchBucket", Message: "Bucket " + bucket + " does not exist in the cluster's Region."}
		}
		if err != nil {
			return result, err
		}
	}
	if !allowed("s3:ListBucket", "arn:aws:s3:::"+c.SrcBucket) {
		return result, emrDenied("The instance profile role may not list the source bucket.")
	}
	rows, err := tx.QueryContext(ctx, "SELECT key,length(data) FROM objects WHERE bucket=? AND substr(key,1,?)=? ORDER BY key", c.SrcBucket, utf8.RuneCountInString(c.SrcPrefix), c.SrcPrefix)
	if err != nil {
		return result, err
	}
	type file struct {
		key  string
		size int64
	}
	var files []file
	for rows.Next() {
		var f file
		if err := rows.Scan(&f.key, &f.size); err != nil {
			rows.Close()
			return result, err
		}
		if f.size == 0 && strings.HasSuffix(f.key, "/") {
			continue // a directory marker is not a file
		}
		files = append(files, f)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return result, err
	}
	if len(files) == 0 {
		return result, &catalog.EMRCopyFailure{Reason: "NoInput", Message: "The source prefix holds no objects."}
	}
	var total int64
	for _, f := range files {
		total += f.size
	}
	if len(files) > c.MaxFiles || total > c.MaxBytes {
		return result, &catalog.EMRCopyFailure{Reason: "LimitExceeded", Message: "The simulator copies at most 16 files and 8 MiB in one step."}
	}
	for _, f := range files {
		dest := c.DstPrefix + strings.TrimPrefix(f.key, c.SrcPrefix)
		if len(dest) > 1024 {
			return result, &catalog.EMRCopyFailure{Reason: "KeyTooLong", Message: "A destination key exceeds 1024 bytes."}
		}
		if !allowed("s3:GetObject", "arn:aws:s3:::"+c.SrcBucket+"/"+f.key) {
			return result, emrDenied("The instance profile role may not read " + f.key + ".")
		}
		if !allowed("s3:PutObject", "arn:aws:s3:::"+c.DstBucket+"/"+dest) {
			return result, emrDenied("The instance profile role may not write " + dest + ".")
		}
	}
	for _, f := range files {
		q := &s3RequestTx{Tx: tx, context: ctx}
		if err := s3Import(q, c.SrcBucket, f.key); err != nil {
			return result, err
		}
		v, err := s3Latest(q, c.SrcBucket, f.key)
		if err != nil {
			return result, err
		}
		sum := md5.Sum(v.Data)
		dest := c.DstPrefix + strings.TrimPrefix(f.key, c.SrcPrefix)
		if _, err := s3PutTx(q, c.DstBucket, dest, v.ContentType, v.Data, "", "", `"`+hex.EncodeToString(sum[:])+`"`); err != nil {
			var coded *core.Error
			if errors.As(err, &coded) {
				return result, &catalog.EMRCopyFailure{Reason: coded.Code, Message: coded.Message}
			}
			return result, err
		}
		result.Files++
		result.Bytes += int64(len(v.Data))
	}
	return result, nil
}
