package aws

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// LocalStorageGatewayFiles lets NFS file shares use a local IAM role and the
// local S3 store. The caller owns the transaction, so what one NFS operation
// changes commits together. Objects are read from the shared current-object
// view, which holds the latest version that is not deleted.
func LocalStorageGatewayFiles() *catalog.StorageGatewayFiles {
	return catalog.NewStorageGatewayFiles(catalog.StorageGatewayObjects{
		Open:   storageGatewayOpen,
		Keys:   storageGatewayKeys,
		Stat:   storageGatewayStat,
		Read:   storageGatewayRead,
		Write:  storageGatewayWrite,
		Delete: storageGatewayDelete,
		Free: func(ctx context.Context, tx *sql.Tx) (int, int, error) {
			stored, versions, err := s3Usage(&s3RequestTx{Tx: tx, context: ctx})
			return core.MaxStoredBytes - stored, core.MaxObjects - versions, err
		},
	})
}

func storageGatewayOpen(ctx context.Context, tx *sql.Tx, roleARN, bucket string) (func(action, resource string) bool, error) {
	allows, err := serviceRoleDecision(ctx, tx, roleARN, "storagegateway.amazonaws.com", catalog.ErrStorageGatewayRole)
	if err != nil {
		return nil, err
	}
	err = s3BucketExists(&s3RequestTx{Tx: tx, context: ctx}, bucket)
	if core.Code(err) == "NoSuchBucket" {
		err = catalog.ErrStorageGatewayBucket
	}
	return allows, err
}

// storageGatewayKeys returns the keys that start with prefix, which is empty
// or ends with a slash, in their order.
func storageGatewayKeys(ctx context.Context, tx *sql.Tx, bucket, prefix string, limit int) ([]string, error) {
	end := "\xff" // after every UTF-8 text
	if prefix != "" {
		end = strings.TrimSuffix(prefix, "/") + "0" // the character after the slash
	}
	rows, err := tx.QueryContext(ctx, "SELECT key FROM objects WHERE bucket=? AND key>=? AND key<? ORDER BY key LIMIT ?", bucket, prefix, end, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// storageGatewayCurrent reads an object without its data. An object that an
// older release stored has no version yet, and so no attributes.
func storageGatewayCurrent(ctx context.Context, tx *sql.Tx, bucket, key string) (size int64, etag, modified, contentType string, attributes s3Attributes, err error) {
	var saved string
	err = tx.QueryRowContext(ctx, `SELECT length(data),etag,modified,content_type,coalesce((SELECT attributes FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key ORDER BY seq DESC LIMIT 1),'{}')
 FROM objects o WHERE bucket=? AND key=?`, bucket, key).Scan(&size, &etag, &modified, &contentType, &saved)
	if err == nil {
		attributes, err = s3LoadAttributes(saved)
	}
	return size, etag, modified, contentType, attributes, err
}

func storageGatewayStat(ctx context.Context, tx *sql.Tx, bucket, key string) (catalog.StorageGatewayObject, bool, error) {
	size, etag, modified, _, attributes, err := storageGatewayCurrent(ctx, tx, bucket, key)
	if errors.Is(err, sql.ErrNoRows) {
		return catalog.StorageGatewayObject{}, false, nil
	}
	o := catalog.StorageGatewayObject{Size: size, ETag: etag, Metadata: attributes.User}
	if err == nil {
		o.Modified, err = time.Parse(time.RFC3339Nano, modified)
	}
	return o, err == nil, err
}

func storageGatewayRead(ctx context.Context, tx *sql.Tx, bucket, key string, offset, count int64) ([]byte, error) {
	var data []byte
	err := tx.QueryRowContext(ctx, "SELECT substr(data,?,?) FROM objects WHERE bucket=? AND key=?", offset+1, count, bucket, key).Scan(&data)
	return data, err
}

func storageGatewayWrite(ctx context.Context, tx *sql.Tx, w catalog.StorageGatewayWrite) error {
	write := s3Write{ContentType: w.ContentType, ETag: s3BodyETag(w.Data), Class: w.Class, Data: w.Data}
	if w.From != "" {
		var err error
		if _, _, _, write.ContentType, write.Attributes, err = storageGatewayCurrent(ctx, tx, w.Bucket, w.From); err != nil {
			return err
		}
		write.Attributes.Checksum = nil // of the data that is replaced
	}
	if write.Attributes.User == nil {
		write.Attributes.User = map[string]string{}
	}
	maps.Copy(write.Attributes.User, w.Metadata)
	metadata := 0
	for name, value := range write.Attributes.User {
		metadata += len(name) + len(value)
	}
	if metadata > s3MetadataBytes {
		return catalog.ErrStorageGatewayObject
	}
	if !validS3Key(w.Key) || len(w.Data) > core.MaxObjectBytes {
		return &catalog.ObjectRefusal{Message: "An object needs a printable UTF-8 key of at most 1024 bytes and holds at most 8 MiB."}
	}
	_, err := s3WriteTx(&s3RequestTx{Tx: tx, context: ctx}, w.Bucket, w.Key, write)
	return storageGatewayRefusal(err)
}

func storageGatewayDelete(ctx context.Context, tx *sql.Tx, bucket, key string) error {
	q := &s3RequestTx{Tx: tx, context: ctx}
	state, err := s3State(q, bucket)
	if err == nil {
		_, err = s3DeleteTx(q, bucket, state, key, "", &s3Rows{})
	}
	return storageGatewayRefusal(err)
}

// storageGatewayRefusal tells a limit of the store from its failure.
func storageGatewayRefusal(err error) error {
	if core.Code(err) == "ServiceUnavailable" {
		return &catalog.ObjectRefusal{Message: err.Error()}
	}
	return err
}
