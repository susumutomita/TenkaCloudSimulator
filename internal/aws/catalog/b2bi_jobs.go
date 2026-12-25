package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"path"
	"strings"
	"time"
)

// ObjectRefusal is an S3 write the native store refused for a reason the
// caller can correct (missing bucket, wrong Region, size or quota).
type ObjectRefusal struct{ Message string }

func (r *ObjectRefusal) Error() string { return r.Message }

// B2BIObjects is trusted composition supplied by the AWS provider. Both
// functions run inside the job's transaction, so the job row, the output
// object and its version commit or roll back together.
type B2BIObjects struct {
	// Read returns a complete same-Region object of at most max bytes, or
	// sql.ErrNoRows.
	Read func(ctx context.Context, tx *sql.Tx, region, bucket, key string, max int) ([]byte, error)
	// Bucket checks, before any parsing, that the output bucket exists in the
	// Region. A missing bucket is an *ObjectRefusal.
	Bucket func(ctx context.Context, tx *sql.Tx, region, bucket string) error
	// Write stores one JSON object in a same-Region bucket. A correctable refusal is
	// an *ObjectRefusal.
	Write func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error
}

// store writes one object, or reports why the native store refused it. A
// refusal leaves nothing of the write behind, so the caller can record it in
// the same transaction.
func (o B2BIObjects) store(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) (refusal string, err error) {
	if o.Write == nil {
		return "This simulator has no local Amazon S3 store to write to.", nil
	}
	return refusable(ctx, tx, func() error { return o.Write(ctx, tx, region, bucket, key, data) })
}

// refusable makes a change of the native store that a refusal takes back.
func refusable(ctx context.Context, tx *sql.Tx, change func() error) (refusal string, err error) {
	if _, err := tx.ExecContext(ctx, "SAVEPOINT object_store"); err != nil {
		return "", err
	}
	var refused *ObjectRefusal
	if err := change(); errors.As(err, &refused) {
		refusal = refused.Message
		if _, err := tx.ExecContext(ctx, "ROLLBACK TO object_store"); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, "RELEASE object_store")
	return refusal, err
}

const (
	b2biJobSchema = `CREATE TABLE IF NOT EXISTS aws_b2bi_jobs(
		region TEXT NOT NULL, job_id TEXT NOT NULL, transformer_id TEXT NOT NULL,
		status TEXT NOT NULL CHECK(status IN ('running','succeeded','failed')),
		message TEXT NOT NULL, created_ms INTEGER NOT NULL,
		output_bucket TEXT, output_key TEXT,
		PRIMARY KEY(region, job_id))`
	b2biRetention = 30 * 24 * time.Hour // documented transformer job retention
	b2biMaxJobs   = 500                 // simulator limit per Region, not an AWS quota
)

func b2biTransformerARN(q *request, id string) string {
	return q.formatARN(q.b.spec.resource("transformer"), id, id, nil)
}

func b2biJobID() (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	raw := make([]byte, 22)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	for i := range raw {
		raw[i] = alphabet[int(raw[i])%len(alphabet)]
	}
	return "tj-" + string(raw), nil
}

// b2biEligible reports why a stored transformer cannot be run, or "".
func b2biEligible(doc map[string]any) string {
	x12, _ := lookupPath(doc, "ediType.x12Details").(map[string]any)
	if x12 == nil || x12["transactionSet"] != "X12_850" || x12["version"] != "VERSION_4010" {
		return "This simulator runs only transformers whose ediType is X12 transaction set 850 version 4010."
	}
	if doc["fileFormat"] != "JSON" {
		return "This simulator runs only transformers whose fileFormat is JSON."
	}
	return ""
}

func (q *request) b2biTransformer(tx *sql.Tx, id string) (row, error) {
	rows, err := tx.QueryContext(q.ctx, "SELECT "+columns+" FROM aws_catalog_resources WHERE service='b2bi' AND region=? AND kind='transformer' AND id=?", q.region, id)
	if err != nil {
		return row{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return row{}, err
		}
		return row{}, &fault{kind: "notfound", message: "The transformer does not exist in this Region."}
	}
	return scanRow(rows)
}

func b2biJobs(q *request) (map[string]any, error) {
	id, _ := q.input["transformerId"].(string)
	if err := q.authorize(b2biTransformerARN(q, id)); err != nil {
		return nil, err
	}
	if q.op.Name == "GetTransformerJob" {
		return q.getTransformerJob(id)
	}
	return q.startTransformerJob(id)
}

func (q *request) getTransformerJob(transformerID string) (map[string]any, error) {
	jobID, _ := q.input["transformerJobId"].(string)
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := q.b2biTransformer(tx, transformerID); err != nil {
		return nil, err
	}
	var status, message string
	var created int64
	var bucket, key sql.NullString
	err = tx.QueryRowContext(q.ctx, `SELECT status,message,created_ms,output_bucket,output_key FROM aws_b2bi_jobs
		WHERE region=? AND job_id=? AND transformer_id=?`, q.region, jobID, transformerID).Scan(&status, &message, &created, &bucket, &key)
	// A job is gone 30 days after it started, whether or not it was pruned.
	if errors.Is(err, sql.ErrNoRows) || err == nil && !q.now().Before(time.UnixMilli(created).Add(b2biRetention)) {
		return nil, &fault{kind: "notfound", message: "The transformer job does not exist or was deleted after 30 days."}
	}
	if err != nil {
		return nil, err
	}
	out := map[string]any{"status": status, "message": message}
	if bucket.Valid {
		out["outputFiles"] = []any{map[string]any{"bucketName": bucket.String, "key": key.String}}
	}
	return out, nil
}

func (q *request) startTransformerJob(transformerID string) (map[string]any, error) {
	in, _ := q.input["inputFile"].(map[string]any)
	outLoc, _ := q.input["outputLocation"].(map[string]any)
	inBucket, inKey := gitString(in["bucketName"]), gitString(in["key"])
	outBucket, outPrefix := gitString(outLoc["bucketName"]), gitString(outLoc["key"])
	if outPrefix != "" && !strings.HasSuffix(outPrefix, "/") {
		return nil, invalid("The output location key must be empty or end with / because the service names the output file.")
	}
	if inKey == "" || strings.HasSuffix(inKey, "/") {
		return nil, invalid("The input file key must name an object.")
	}
	if q.e.cfg.B2BI.Read == nil || q.e.cfg.B2BI.Write == nil || q.e.cfg.B2BI.Bucket == nil {
		return nil, invalid("This provider has no S3 source for transformer jobs.")
	}
	now := q.now()
	outKey := outPrefix + path.Base(inKey) + "." + now.Format("2006-01-02T15:04:05.000Z") + ".json"
	if len(outKey) > 1024 {
		return nil, invalid("The resulting output key exceeds 1024 bytes.")
	}
	// The transformer is the only IAM resource the official reference lists.
	// The simulator also requires the caller's own S3 rights, so a job cannot
	// read or write objects its caller could not reach directly.
	if err := q.authorizeAction("s3:GetObject", "arn:aws:s3:::"+inBucket+"/"+inKey); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("s3:PutObject", "arn:aws:s3:::"+outBucket+"/"+outKey); err != nil {
		return nil, err
	}
	var result map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		t, err := q.b2biTransformer(tx, transformerID)
		if err != nil {
			return err
		}
		if reason := b2biEligible(t.Document); reason != "" {
			return invalid("%s", reason)
		}
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_b2bi_jobs WHERE region=? AND created_ms<=?", q.region, now.Add(-b2biRetention).UnixMilli()); err != nil {
			return err
		}
		var jobs int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_b2bi_jobs WHERE region=?", q.region).Scan(&jobs); err != nil {
			return err
		}
		if jobs >= b2biMaxJobs {
			return &fault{kind: "limit", message: "This Region already holds the simulator limit of 500 retained transformer jobs."}
		}
		source, err := q.e.cfg.B2BI.Read(q.ctx, tx, q.region, inBucket, inKey, b2biMaxInput)
		if errors.Is(err, sql.ErrNoRows) {
			return invalid("The input file must be an existing object of up to %d bytes in a bucket of this Region.", b2biMaxInput)
		}
		if err != nil {
			return err
		}
		// The output bucket is checked for every file, valid or not, so a job
		// never reports a result for a destination that cannot take output.
		if err := q.e.cfg.B2BI.Bucket(q.ctx, tx, q.region, outBucket); err != nil {
			var refused *ObjectRefusal
			if errors.As(err, &refused) {
				return invalid("%s", refused)
			}
			return err
		}
		jobID, err := b2biJobID()
		if err != nil {
			return err
		}
		status, message := "succeeded", "Transformed with the simulator's built-in X12 850 004010 purchase-order mapping; the stored mapping template was not evaluated."
		var bucket, key any
		document, perr := b2biTransform(source)
		if perr != nil {
			status, message = "failed", perr.Error()
		} else {
			if err := q.e.cfg.B2BI.Write(q.ctx, tx, q.region, outBucket, outKey, document); err != nil {
				var refused *ObjectRefusal
				if errors.As(err, &refused) {
					return invalid("%s", refused.Message)
				}
				return err
			}
			bucket, key = outBucket, outKey
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_b2bi_jobs(region,job_id,transformer_id,status,message,created_ms,output_bucket,output_key)
			VALUES(?,?,?,?,?,?,?,?)`, q.region, jobID, transformerID, status, message, now.UnixMilli(), bucket, key)); err != nil {
			return err
		}
		result = map[string]any{"transformerJobId": jobID}
		return nil
	})
	return result, err
}
