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

// LocalMedicalImagingS3 lets HealthImaging import jobs use a local IAM role
// and the local S3 store in the caller's SQLite transaction, so the image
// sets a job creates and the result files it writes commit together.
var LocalMedicalImagingS3 = &catalog.MedicalImagingObjects{
	Role: func(ctx context.Context, tx *sql.Tx, roleARN string) (func(string, string) bool, error) {
		name, ok := strings.CutPrefix(roleARN, "arn:aws:iam::000000000000:role/")
		if !ok || !iamRoleName.MatchString(name) {
			return nil, catalog.ErrMedicalImagingRole
		}
		role, err := iamReadRole(ctx, tx, name, false)
		var missing ssmFailure
		if errors.As(err, &missing) {
			return nil, catalog.ErrMedicalImagingRole
		}
		if err != nil {
			return nil, err
		}
		trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, "medical-imaging.amazonaws.com")
		if err != nil || !trusted {
			return nil, catalog.ErrMedicalImagingRole
		}
		var document string
		err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", role.RoleName).Scan(&document)
		if errors.Is(err, sql.ErrNoRows) {
			// A role without an identity policy is allowed nothing.
			return func(string, string) bool { return false }, nil
		}
		if err != nil {
			return nil, err
		}
		policy, err := core.ParsePolicy([]byte(document))
		if err != nil {
			return nil, err
		}
		return func(action, resource string) bool { return core.Evaluate(policy, action, resource) == "allowed" }, nil
	},
	Bucket: func(ctx context.Context, tx *sql.Tx, bucket, region string) error {
		var stored string
		err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", bucket).Scan(&stored)
		if errors.Is(err, sql.ErrNoRows) || err == nil && stored != region {
			return catalog.ErrMedicalImagingBucket
		}
		return err
	},
	List: func(ctx context.Context, tx *sql.Tx, bucket, prefix string, limit int) ([]catalog.MedicalImagingObject, error) {
		rows, err := tx.QueryContext(ctx, "SELECT key,data FROM objects WHERE bucket=? AND substr(key,1,?)=? ORDER BY key LIMIT ?", bucket, len(prefix), prefix, limit+1)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []catalog.MedicalImagingObject
		for rows.Next() {
			var o catalog.MedicalImagingObject
			if err := rows.Scan(&o.Key, &o.Data); err != nil {
				return nil, err
			}
			out = append(out, o)
		}
		return out, rows.Err()
	},
	Write: func(ctx context.Context, tx *sql.Tx, bucket, key, contentType string, data []byte) error {
		if !validS3Key(key) {
			return catalog.ErrMedicalImagingStorage
		}
		sum := md5.Sum(data)
		_, err := s3PutTx(&s3RequestTx{Tx: tx, context: ctx}, bucket, key, contentType, data, "", "", `"`+hex.EncodeToString(sum[:])+`"`)
		var domain *core.Error
		if errors.As(err, &domain) {
			return catalog.ErrMedicalImagingStorage
		}
		return err
	},
}
