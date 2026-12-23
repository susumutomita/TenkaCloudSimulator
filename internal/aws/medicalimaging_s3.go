package aws

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"errors"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// LocalMedicalImagingS3 and LocalHealthLakeS3 let the jobs of HealthImaging
// and HealthLake use a local IAM role that trusts the service and the local S3
// store in the caller's SQLite transaction, so what a job stores and the files
// it writes commit together.
var (
	LocalMedicalImagingS3 = localJobObjects("medical-imaging.amazonaws.com")
	LocalHealthLakeS3     = localJobObjects("healthlake.amazonaws.com")
)

func localJobObjects(service string) *catalog.MedicalImagingObjects {
	return &catalog.MedicalImagingObjects{
		Role: func(ctx context.Context, tx *sql.Tx, roleARN string) (func(string, string) bool, error) {
			return serviceRoleDecision(ctx, tx, roleARN, service, catalog.ErrMedicalImagingRole)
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
			rows, err := tx.QueryContext(ctx, "SELECT key,data FROM objects WHERE bucket=? AND substr(key,1,?)=? ORDER BY key LIMIT ?", bucket, utf8.RuneCountInString(prefix), prefix, limit+1)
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
}
