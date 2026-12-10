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
	return catalog.B2BIObjects{Read: core.ReadObjectSnapshot, Write: writeB2BIObject}
}

func writeB2BIObject(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error {
	var home string
	err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", bucket).Scan(&home)
	if errors.Is(err, sql.ErrNoRows) || err == nil && home != region {
		return &catalog.ObjectRefusal{Message: "The output bucket must exist in this Region."}
	}
	if err != nil {
		return err
	}
	sum := md5.Sum(data)
	_, err = s3PutTx(&s3RequestTx{Tx: tx, context: ctx}, bucket, key, "application/json", data, "", "", `"`+hex.EncodeToString(sum[:])+`"`)
	var refusal *core.Error
	if errors.As(err, &refusal) {
		return &catalog.ObjectRefusal{Message: refusal.Message}
	}
	return err
}
