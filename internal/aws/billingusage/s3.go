// Package billingusage measures current, visible resources in one team database.
package billingusage

import (
	"context"
	"database/sql"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/s3tags"
)

const UsageType = "LocalS3CurrentBytes"
const Unit = "Bytes"

// BucketUsage is a point-in-time size, not a time-weighted quantity or charge.
type BucketUsage struct {
	Bucket string
	Region string
	Bytes  int64
}

// Measure uses the caller's transaction. A CUR producer may exclude its own
// destination. Other readers pass the empty string to include ordinary data in
// every bucket. Callers authorize each bucket before publishing measurements.
func Measure(ctx context.Context, tx *sql.Tx, excludeBucket string) ([]BucketUsage, error) {
	var reportOwnership bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='aws_cur_artifacts')").Scan(&reportOwnership); err != nil {
		return nil, err
	}
	query := `SELECT b.name,b.region,sum(length(o.data))
FROM buckets b JOIN objects o ON o.bucket=b.name
WHERE b.name<>?`
	if reportOwnership {
		// A direct overwrite or delete marker never acquires report ownership
		// just because its key matches an older delivered report.
		query += ` AND NOT EXISTS (
 SELECT 1 FROM aws_cur_artifacts a
 WHERE a.bucket=o.bucket AND a.key=o.key AND a.version_seq=(
  SELECT max(v.seq) FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key))`
	}
	rows, err := tx.QueryContext(ctx, query+" GROUP BY b.name,b.region ORDER BY b.region,b.name", excludeBucket)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var usage []BucketUsage
	for rows.Next() {
		var b BucketUsage
		if err := rows.Scan(&b.Bucket, &b.Region, &b.Bytes); err != nil {
			return nil, err
		}
		usage = append(usage, b)
	}
	return usage, rows.Err()
}

// BucketTags is an optional read under s3:GetBucketTagging in the same
// transaction as Measure. A missing bucket returns sql.ErrNoRows. An existing
// bucket without tags has an empty set.
func BucketTags(ctx context.Context, tx *sql.Tx, bucket string) (map[string]string, error) {
	var raw sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT t.document FROM buckets b LEFT JOIN aws_s3_tags t ON b.name=t.bucket WHERE b.name=?`, bucket).Scan(&raw); err != nil {
		return nil, err
	}
	tags := map[string]string{}
	if !raw.Valid {
		return tags, nil
	}
	stored, err := s3tags.DecodeStored(raw.String)
	if err != nil {
		return nil, err
	}
	for _, tag := range stored {
		tags[tag.Key] = tag.Value
	}
	return tags, nil
}
