package aws

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// LocalBraketResult writes the result file of an Amazon Braket quantum task
// into the local S3 store inside the caller's transaction. Braket writes
// results itself, so no caller or role permission is evaluated here. The
// bucket must exist in the task's Region and the key must be a valid S3
// object key; any other refusal is a *catalog.BraketResultError.
func LocalBraketResult(ctx context.Context, tx *sql.Tx, req catalog.BraketResultRequest) error {
	deny := func(format string, args ...any) error {
		return &catalog.BraketResultError{Message: fmt.Sprintf(format, args...)}
	}
	if !ValidBucket(req.Bucket) {
		return deny("%s is not a valid S3 bucket name.", req.Bucket)
	}
	if !validS3Key(req.Key) {
		return deny("The result key %s is not a valid S3 object key of at most 1024 bytes.", req.Key)
	}
	if len(req.Data) > core.MaxObjectBytes {
		return deny("The result file exceeds the local object size limit.")
	}
	var region string
	if err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", req.Bucket).Scan(&region); errors.Is(err, sql.ErrNoRows) || err == nil && region != req.Region {
		return deny("Bucket %s does not exist in %s.", req.Bucket, req.Region)
	} else if err != nil {
		return err
	}
	sum := md5.Sum(req.Data)
	if _, err := s3PutTx(&s3RequestTx{Tx: tx, context: ctx}, req.Bucket, req.Key, "application/json", req.Data, "", "", `"`+hex.EncodeToString(sum[:])+`"`); err != nil {
		var refused *core.Error
		if errors.As(err, &refused) && refused.Code != "InternalError" {
			return deny("Writing s3://%s/%s failed: %s", req.Bucket, req.Key, refused.Message)
		}
		return err
	}
	return nil
}
