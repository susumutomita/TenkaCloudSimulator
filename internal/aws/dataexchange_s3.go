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

// LocalDataExchangeS3 reads and writes native S3 objects for AWS Data Exchange
// jobs. The caller owns the SQLite transaction, so an object write and the job
// state recording it share one commit. A bucket in another Region is treated as
// missing, because each Region's buckets are isolated.
var LocalDataExchangeS3 = &catalog.DataExchangeObjects{
	Read: func(ctx context.Context, tx *sql.Tx, region, bucket, key string) ([]byte, error) {
		q := &s3RequestTx{Tx: tx, context: ctx}
		if err := dataExchangeBucket(q, region, bucket); err != nil {
			return nil, err
		}
		v, err := s3Latest(q, bucket, key)
		if errors.Is(err, sql.ErrNoRows) {
			// An object written before version history was kept lives only in
			// the shared current-object view.
			var data []byte
			err = q.QueryRow("SELECT data FROM objects o WHERE bucket=? AND key=? AND NOT EXISTS(SELECT 1 FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key)", bucket, key).Scan(&data)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, catalog.ErrDataExchangeObjectMissing
			}
			return data, err
		}
		if err != nil {
			return nil, err
		}
		if v.Marker {
			return nil, catalog.ErrDataExchangeObjectMissing
		}
		return v.Data, nil
	},
	Write: func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error {
		q := &s3RequestTx{Tx: tx, context: ctx}
		if err := dataExchangeBucket(q, region, bucket); err != nil {
			return err
		}
		sum := md5.Sum(data)
		_, err := s3PutTx(q, bucket, key, "application/octet-stream", data, "", "", `"`+hex.EncodeToString(sum[:])+`"`)
		var domain *core.Error
		if errors.As(err, &domain) {
			return catalog.ErrDataExchangeStorageFull
		}
		return err
	},
}

func dataExchangeBucket(q s3Query, region, bucket string) error {
	var found string
	err := q.QueryRow("SELECT region FROM buckets WHERE name=?", bucket).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) || err == nil && found != region {
		return catalog.ErrDataExchangeObjectMissing
	}
	return err
}
