package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/billingusage"
)

const ceObservationSchema = `CREATE TABLE IF NOT EXISTS aws_ce_observations (
	observed INTEGER PRIMARY KEY,
	rate INTEGER NOT NULL CHECK(rate BETWEEN 1 AND 1000000),
	buckets TEXT NOT NULL CHECK(length(buckets) <= 1048576))`

type ceBucket struct {
	Bucket string
	Region string
	Bytes  int64
	Tags   map[string]string
}

type ceSample struct {
	At      int64
	Rate    int64
	Buckets []ceBucket
}

func (e *Engine) initCostExplorer() error {
	if _, err := rand.Read(e.cePageKey[:]); err != nil {
		return err
	}
	_, err := e.store.db.Exec(ceObservationSchema)
	return err
}

func ceDay(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// The native CUR writer and these measurements share one transaction. A
// missing permission or failed S3 upload rolls back both the input and output.
func (q *request) recordCostObservation(tx *sql.Tx) error {
	d := q.curDelivery
	if err := d.Authorize("s3:ListAllMyBuckets", "*"); err != nil {
		return err
	}
	usage, err := billingusage.Measure(q.ctx, tx, "")
	if err != nil {
		return err
	}
	if len(usage) > 128 {
		return invalid("The local Cost Explorer meter admits 128 measured buckets.")
	}
	buckets := make([]ceBucket, 0, len(usage))
	var total int64
	for _, u := range usage {
		arn := "arn:aws:s3:::" + u.Bucket
		if err := d.Authorize("s3:ListBucket", arn); err != nil {
			return err
		}
		if err := d.Authorize("s3:GetBucketTagging", arn); err != nil {
			return err
		}
		if u.Bytes < 0 || u.Bytes > (64<<30)-total {
			return invalid("The local Cost Explorer sample exceeds 64 GiB.")
		}
		total += u.Bytes
		tags, err := billingusage.BucketTags(q.ctx, tx, u.Bucket)
		if err != nil {
			return err
		}
		buckets = append(buckets, ceBucket{Bucket: u.Bucket, Region: u.Region, Bytes: u.Bytes, Tags: tags})
	}
	payload, err := json.Marshal(buckets)
	if err != nil {
		return err
	}
	if len(payload) > 1<<20 {
		return invalid("The local Cost Explorer sample exceeds its retained metadata bound.")
	}
	at, day := d.At.Unix(), ceDay(d.At)
	var newest sql.NullInt64
	if err = tx.QueryRowContext(q.ctx, "SELECT max(observed) FROM aws_ce_observations").Scan(&newest); err != nil {
		return err
	}
	if newest.Valid && newest.Int64 > at {
		return invalid("The Cost Explorer observation clock regressed.")
	}
	if _, err = tx.ExecContext(q.ctx, `INSERT INTO aws_ce_observations(observed,rate,buckets) VALUES(?,?,?)
	ON CONFLICT(observed) DO UPDATE SET rate=excluded.rate,buckets=excluded.buckets`, at, q.e.cfg.CostExplorerMicrosPerByteDay, string(payload)); err != nil {
		return err
	}
	if len(q.e.bySigning["billingconductor"]) != 0 {
		if err := q.retainConductorObservations(tx, day); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(q.ctx, `DELETE FROM aws_ce_observations WHERE observed<? OR
	(observed>=? AND observed NOT IN (SELECT observed FROM aws_ce_observations WHERE observed>=? ORDER BY observed DESC LIMIT 2))`,
		day.AddDate(0, 0, -30).Unix(), day.Unix(), day.Unix())
	return err
}

func ceSamples(ctx context.Context, tx *sql.Tx, start, end int64) ([]ceSample, error) {
	rows, err := tx.QueryContext(ctx, "SELECT observed,rate,buckets FROM aws_ce_observations WHERE observed>=? AND observed<? ORDER BY observed", start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var samples []ceSample
	for rows.Next() {
		var sample ceSample
		var raw string
		if err = rows.Scan(&sample.At, &sample.Rate, &raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(raw), &sample.Buckets); err != nil {
			return nil, err
		}
		if sample.Buckets == nil || len(sample.Buckets) > 128 {
			return nil, errors.New("invalid stored Cost Explorer observation")
		}
		seen := map[string]bool{}
		var total int64
		for _, bucket := range sample.Buckets {
			if bucket.Bucket == "" || bucket.Region == "" || seen[bucket.Bucket] || bucket.Bytes < 0 || bucket.Bytes > (64<<30)-total || bucket.Tags == nil || len(bucket.Tags) > 50 {
				return nil, errors.New("invalid measured Cost Explorer bucket")
			}
			seen[bucket.Bucket] = true
			total += bucket.Bytes
		}
		samples = append(samples, sample)
	}
	return samples, rows.Err()
}

func ceUnavailable() error {
	return Failure("DataUnavailableException", "The requested local Cost Explorer observations are unavailable.")
}
