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
	return writeRegionObject(ctx, tx, region, bucket, key, "application/json", data)
}

// writeRegionObject stores one object for a catalog service in a bucket of the
// request's Region, in the caller's transaction and within the limits a native
// PutObject has. Every refusal is a *catalog.ObjectRefusal.
func writeRegionObject(ctx context.Context, tx *sql.Tx, region, bucket, key, contentType string, data []byte) error {
	if err := checkB2BIBucket(ctx, tx, region, bucket); err != nil {
		return err
	}
	if !validS3Key(key) || len(data) > core.MaxObjectBytes {
		return &catalog.ObjectRefusal{Message: "An output object needs a printable UTF-8 key of at most 1024 bytes and holds at most 8 MiB."}
	}
	sum := md5.Sum(data)
	_, err := s3PutTx(&s3RequestTx{Tx: tx, context: ctx}, bucket, key, contentType, data, "", "", `"`+hex.EncodeToString(sum[:])+`"`)
	var refusal *core.Error
	if errors.As(err, &refusal) {
		return &catalog.ObjectRefusal{Message: refusal.Message}
	}
	return err
}
