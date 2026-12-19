package aws

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"errors"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// LocalB2BIObjects connects B2B Data Interchange transformer jobs to the
// native S3 store. Both functions run in the caller's transaction.
func LocalB2BIObjects() catalog.B2BIObjects {
	return catalog.B2BIObjects{Read: core.ReadObjectSnapshot, Bucket: checkB2BIBucket, Write: writeB2BIObject}
}

func checkB2BIBucket(ctx context.Context, tx *sql.Tx, region, bucket string) error {
	var home string
	err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", bucket).Scan(&home)
	if errors.Is(err, sql.ErrNoRows) || err == nil && home != region {
		return &catalog.ObjectRefusal{Message: "The output bucket must exist in this Region."}
	}
	return err
}

func writeB2BIObject(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error {
	if err := checkB2BIBucket(ctx, tx, region, bucket); err != nil {
		return err
	}
	sum := md5.Sum(data)
	_, err := s3PutTx(&s3RequestTx{Tx: tx, context: ctx}, bucket, key, "application/json", data, "", "", `"`+hex.EncodeToString(sum[:])+`"`)
	var refusal *core.Error
	if errors.As(err, &refusal) {
		return &catalog.ObjectRefusal{Message: refusal.Message}
	}
	return err
}
