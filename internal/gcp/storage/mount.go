package storage

import (
	"context"
	"database/sql"
	"errors"
)

// WriteProjectObject stores an object with its content type in a bucket of the
// project, as WriteProjectText does, for a trusted same-project provider that
// lets a program write to a bucket (the volumes of Cloud Run).
func WriteProjectObject(ctx context.Context, tx *sql.Tx, environment, project, bucket, object, contentType string, data []byte) error {
	if err := ownedBucket(ctx, tx, environment, project, bucket); err != nil {
		return err
	}
	if !validObject(object) {
		return ErrWriteRefused
	}
	s := &Store{environment: environment, limits: DefaultLimits()}
	old, err := s.storedObject(ctx, tx, bucket, object)
	if err != nil {
		return err
	}
	crc, md := checksums(data)
	_, err = s.writeObject(ctx, tx, old, storedObject{Bucket: bucket, Name: object, Data: data, ContentType: contentType, Metadata: "{}", CRC32C: crc, MD5: md})
	var refusal *apiError
	if errors.As(err, &refusal) {
		return ErrWriteRefused
	}
	return err
}

// RemoveProjectObject deletes an object that such a program deleted. One that
// is gone already is no error.
func RemoveProjectObject(ctx context.Context, tx *sql.Tx, environment, project, bucket, object string) error {
	if err := ownedBucket(ctx, tx, environment, project, bucket); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM gcp_storage_objects WHERE environment=? AND bucket=? AND name=?", environment, bucket, object)
	return err
}
