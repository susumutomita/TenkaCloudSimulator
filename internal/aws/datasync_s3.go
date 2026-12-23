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

// LocalDataSyncS3 lets DataSync executions use a local IAM role and the local
// S3 store. The caller owns the SQLite transaction, so object writes and the
// execution state that records them commit together. Objects are read from
// the shared current-object view, which holds the latest non-deleted version.
var LocalDataSyncS3 = &catalog.DataSyncObjects{
	Role: func(ctx context.Context, tx *sql.Tx, roleARN string) (func(string, string) bool, error) {
		return serviceRoleDecision(ctx, tx, roleARN, "datasync.amazonaws.com", catalog.ErrDataSyncRoleUnusable)
	},
	Bucket: dataSyncBucket,
	List: func(ctx context.Context, tx *sql.Tx, bucket, prefix string, limit int) ([]catalog.DataSyncObject, error) {
		if err := dataSyncBucket(ctx, tx, bucket); err != nil {
			return nil, err
		}
		// SQLite counts the characters of a TEXT value but the bytes of a BLOB,
		// and len(prefix) counts bytes, so both sides are compared as bytes.
		rows, err := tx.QueryContext(ctx, "SELECT key,content_type,data FROM objects WHERE bucket=? AND substr(CAST(key AS BLOB),1,?)=CAST(? AS BLOB) ORDER BY key LIMIT ?", bucket, len(prefix), prefix, limit+1)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []catalog.DataSyncObject
		for rows.Next() {
			var o catalog.DataSyncObject
			if err := rows.Scan(&o.Key, &o.ContentType, &o.Data); err != nil {
				return nil, err
			}
			out = append(out, o)
		}
		return out, rows.Err()
	},
	Read: func(ctx context.Context, tx *sql.Tx, bucket, key string) (catalog.DataSyncObject, bool, error) {
		o := catalog.DataSyncObject{Key: key}
		if err := dataSyncBucket(ctx, tx, bucket); err != nil {
			return o, false, err
		}
		err := tx.QueryRowContext(ctx, "SELECT content_type,data FROM objects WHERE bucket=? AND key=?", bucket, key).Scan(&o.ContentType, &o.Data)
		if errors.Is(err, sql.ErrNoRows) {
			return o, false, nil
		}
		return o, err == nil, err
	},
	Write: func(ctx context.Context, tx *sql.Tx, bucket, key, contentType, class string, data []byte) error {
		if err := dataSyncBucket(ctx, tx, bucket); err != nil {
			return err
		}
		// The key is the destination prefix plus the source key's remainder,
		// and s3PutClassTx stores any key, so the rule of the S3 handlers is
		// applied here: an object the S3 API could not read or delete must not
		// be written.
		if !validS3Key(key) {
			return catalog.ErrDataSyncKeyInvalid
		}
		sum := md5.Sum(data)
		_, err := s3PutClassTx(&s3RequestTx{Tx: tx, context: ctx}, bucket, key, contentType, data, "", "", `"`+hex.EncodeToString(sum[:])+`"`, class)
		var domain *core.Error
		if errors.As(err, &domain) {
			return catalog.ErrDataSyncStorageFull
		}
		return err
	},
}

func dataSyncBucket(ctx context.Context, tx *sql.Tx, bucket string) error {
	var found int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM buckets WHERE name=?", bucket).Scan(&found); err != nil {
		return err
	}
	if found == 0 {
		return catalog.ErrDataSyncBucketMissing
	}
	return nil
}
