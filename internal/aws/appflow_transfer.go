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

// AppFlowTransfer copies the current objects under a source prefix to a
// destination prefix of two local buckets in one Region. The caller owns the
// transaction, so a refused or failed copy leaves both buckets unchanged. The
// caller's own S3 permissions are evaluated for every object, and a bucket is
// disclosed only after s3:ListBucket on it was allowed.
func AppFlowTransfer(ctx context.Context, tx *sql.Tx, c catalog.AppFlowCopy) (catalog.AppFlowCopied, error) {
	var copied catalog.AppFlowCopied
	if err := c.Allow("s3:ListBucket", "arn:aws:s3:::"+c.SourceBucket); err != nil {
		return copied, err
	}
	if err := appFlowBucket(ctx, tx, c.SourceBucket, c.Region, "source"); err != nil {
		return copied, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT key,content_type,data FROM objects WHERE bucket=? AND substr(key,1,?)=? ORDER BY key LIMIT ?`,
		c.SourceBucket, utf8.RuneCountInString(c.SourcePrefix), c.SourcePrefix, c.MaxObjects+1)
	if err != nil {
		return copied, err
	}
	type object struct {
		key, contentType string
		data             []byte
	}
	var found []object
	for rows.Next() {
		var o object
		if err := rows.Scan(&o.key, &o.contentType, &o.data); err != nil {
			rows.Close()
			return copied, err
		}
		found = append(found, o)
		copied.Bytes += int64(len(o.data))
		if len(found) > c.MaxObjects || copied.Bytes > c.MaxBytes {
			rows.Close()
			return copied, catalog.Failure("ServiceQuotaExceededException", "The local transfer admits at most 100 objects and 16 MiB per run.")
		}
	}
	if err := rows.Close(); err != nil {
		return copied, err
	}
	if err := rows.Err(); err != nil {
		return copied, err
	}
	type write struct {
		key string
		object
	}
	var plan []write
	for _, o := range found {
		// bucketPrefix values are joined literally: no separator is added.
		target := c.DestPrefix + o.key[len(c.SourcePrefix):]
		if target == "" {
			return catalog.AppFlowCopied{}, catalog.Failure("ConflictException", "A destination object key would be empty.")
		}
		if len(target) > 1024 {
			return catalog.AppFlowCopied{}, catalog.Failure("ConflictException", "A destination object key would exceed 1024 bytes.")
		}
		if err := c.Allow("s3:GetObject", "arn:aws:s3:::"+c.SourceBucket+"/"+o.key); err != nil {
			return catalog.AppFlowCopied{}, err
		}
		if err := c.Allow("s3:PutObject", "arn:aws:s3:::"+c.DestBucket+"/"+target); err != nil {
			return catalog.AppFlowCopied{}, err
		}
		plan = append(plan, write{target, o})
	}
	if err := appFlowBucket(ctx, tx, c.DestBucket, c.Region, "destination"); err != nil {
		return catalog.AppFlowCopied{}, err
	}
	for _, w := range plan {
		sum := md5.Sum(w.data)
		if _, err := s3PutTx(&s3RequestTx{Tx: tx, context: ctx}, c.DestBucket, w.key, w.contentType, w.data, "", "", `"`+hex.EncodeToString(sum[:])+`"`); err != nil {
			if core.Code(err) == "ServiceUnavailable" {
				return catalog.AppFlowCopied{}, catalog.Failure("ServiceQuotaExceededException", "The native S3 store has no room left for the copied objects.")
			}
			return catalog.AppFlowCopied{}, err
		}
	}
	copied.Objects = len(plan)
	return copied, nil
}

func appFlowBucket(ctx context.Context, tx *sql.Tx, bucket, region, role string) error {
	var found string
	err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", bucket).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) || err == nil && found != region {
		return catalog.Failure("ResourceNotFoundException", "The "+role+" bucket does not exist in the Region of the flow.")
	}
	return err
}
