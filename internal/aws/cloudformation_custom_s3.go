package aws

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cfncallback"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A bucket name can be reused. Keep its original generation until the stack
// goes away. A version's sequence, including that of a replaceable "null"
// version, belongs to exactly one native S3 row and disappears with that row.
func initStackS3History(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS aws_cfn_custom_buckets(
		stack_id TEXT NOT NULL REFERENCES aws_cfn_stacks(id) ON DELETE CASCADE,
		bucket TEXT NOT NULL, generation TEXT NOT NULL,
		PRIMARY KEY(stack_id,bucket));
	CREATE TABLE IF NOT EXISTS aws_cfn_custom_versions(
		seq INTEGER PRIMARY KEY REFERENCES aws_s3_versions(seq) ON DELETE CASCADE,
		stack_id TEXT NOT NULL REFERENCES aws_cfn_stacks(id) ON DELETE RESTRICT,
		logical_id TEXT NOT NULL, request_id TEXT NOT NULL,
		confirmed INTEGER NOT NULL DEFAULT 0 CHECK(confirmed IN (0,1)));
	CREATE INDEX IF NOT EXISTS aws_cfn_custom_write ON aws_cfn_custom_versions(stack_id,logical_id,request_id)`)
	return err
}

func bindStackBucket(ctx context.Context, tx *sql.Tx, record StackRecord, bucket string) error {
	generation, err := s3BucketGeneration(ctx, tx, record.Region, bucket)
	if err != nil {
		return err
	}
	if generation == "" {
		return errors.New("missing generation for new stack bucket")
	}
	return changedOneRow(tx.ExecContext(ctx, `INSERT INTO aws_cfn_custom_buckets(stack_id,bucket,generation) VALUES(?,?,?)`, record.ID, bucket, generation))
}

// Do not attach old stacks or an external bucket used by the function to the
// cleanup path. No operation after creation is allowed to capture a generation.
func stackBucketBound(tx s3Query, stack, bucket string) (bool, error) {
	var same bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM aws_s3_bucket_generations g
		JOIN aws_cfn_ownership o ON o.physical_id=g.bucket AND o.namespace='' AND o.kind='AWS::S3::Bucket'
		WHERE g.bucket=b.bucket AND g.generation=b.generation AND o.stack_id=b.stack_id)
		FROM aws_cfn_custom_buckets b WHERE b.stack_id=? AND b.bucket=?`, stack, bucket).Scan(&same)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err == nil && !same {
		return false, core.Fail("AccessDenied", "The stack no longer owns this bucket generation.")
	}
	return same, err
}

// Called inside the native S3 write transaction, after checking IAM. Only the
// host can bind a direct SDK call to a live invocation. An explicit version
// removal, a delete marker, or a replacement of a null version must not
// remove or hide another writer's object during cleanup.
func stackS3Writer(tx *s3RequestTx, bucket, key, version string, deleting bool) (*cfncallback.Request, error) {
	request, ok := stackS3Request(tx.context)
	if !ok {
		return nil, nil
	}
	var pending bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM aws_cfn_custom_callbacks
		WHERE stack_id=? AND logical_id=? AND request_id=? AND invocation_id=?
		AND request_type=? AND state=? AND deadline>?)`, request.StackID, request.LogicalID,
		request.RequestID, request.InvocationID, request.Type, cfncallback.Pending, time.Now().UnixNano()).Scan(&pending)
	if err != nil {
		return nil, err
	}
	if !pending {
		return nil, core.Fail("AccessDenied", "The custom resource request is no longer pending.")
	}
	bound, err := stackBucketBound(tx, request.StackID, bucket)
	if err != nil || !bound {
		return nil, err
	}
	state, err := s3State(tx, bucket)
	if err != nil {
		return nil, err
	}
	if !deleting && state == "Enabled" {
		return &request, nil // A new immutable version cannot replace an old one.
	}
	if deleting && state == "" && version == "" {
		return &request, nil // Without versioning nothing is hidden: a function can empty its bucket.
	}
	if err = s3Import(tx, bucket, key); err != nil {
		return nil, err
	}
	// A suspended bucket can have both a current version and an older null
	// version. An unqualified delete affects both. An explicit delete only
	// affects the named version.
	latest := deleting && version == ""
	if version == "" && state != "Enabled" {
		version = "null"
	}
	// In an unversioned bucket a stack can pass an object from one resource
	// to the next through ordinary PUTs. The replacement gets its own claim.
	allowStackPut := !deleting && state == ""
	var foreign bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM aws_s3_versions v
		LEFT JOIN aws_cfn_custom_versions c ON c.seq=v.seq
		WHERE v.bucket=? AND v.key=?
		AND (v.version=? OR (? AND v.seq=(SELECT max(seq) FROM aws_s3_versions WHERE bucket=v.bucket AND key=v.key)))
		AND (c.stack_id IS NULL OR c.stack_id<>? OR (NOT ? AND c.logical_id<>?)))`,
		bucket, key, version, latest, request.StackID, allowStackPut, request.LogicalID).Scan(&foreign)
	if err != nil {
		return nil, err
	}
	if foreign {
		return nil, core.Fail("AccessDenied", "The custom resource does not own this object version.")
	}
	return &request, nil
}

func claimStackS3Version(tx s3Query, writer *cfncallback.Request, bucket, key string, version S3Version) error {
	if writer == nil {
		return nil
	}
	id := version.ID
	if id == "" {
		id = "null" // unversioned PUT
	}
	return changedOneRow(tx.Exec(`INSERT INTO aws_cfn_custom_versions(seq,stack_id,logical_id,request_id)
		SELECT seq,?,?,? FROM aws_s3_versions WHERE bucket=? AND key=? AND version=? AND marker=?`,
		writer.StackID, writer.LogicalID, writer.RequestID, bucket, key, id, version.Marker))
}

// A marker is evidence of removal only when the exact Delete invocation
// succeeded. An interrupted attempt cannot stand in for a successful retry.
func confirmStackS3Delete(tx *sql.Tx, request cfncallback.Request) error {
	_, err := tx.Exec(`UPDATE aws_cfn_custom_versions SET confirmed=1
		WHERE stack_id=? AND logical_id=? AND request_id=?`, request.StackID, request.LogicalID, request.RequestID)
	return err
}

// The stack's native removal savepoint covers both the hidden history and
// deletion of the bucket itself. For every key AND logical resource its last
// remaining write must be a marker acknowledged by its Delete callback. A
// single unclaimed version, live object or upload keeps the entire history.
func removeStackBucket(tx *sql.Tx, stack, bucket string) error {
	bound, err := stackBucketBound(tx, stack, bucket)
	if err != nil {
		if core.Code(err) == "AccessDenied" {
			if err := s3BucketExists(tx, bucket); err != nil {
				return err
			}
			return ssmFailure{"ValidationError", "The S3 bucket was replaced. Stack deletion refused."}
		}
		return err
	}
	if bound {
		_, err = tx.Exec(`DELETE FROM aws_s3_versions WHERE bucket=? AND NOT EXISTS (
			SELECT 1 FROM aws_s3_versions v
			LEFT JOIN aws_cfn_custom_versions c ON c.seq=v.seq AND c.stack_id=?
			WHERE v.bucket=? GROUP BY v.key,c.logical_id
			HAVING max(v.seq) <> max(CASE WHEN v.marker=1 AND c.confirmed=1 THEN v.seq ELSE 0 END)
		)`, bucket, stack, bucket)
		if err != nil {
			return err
		}
	}
	return s3DeleteBucket(tx, bucket)
}
