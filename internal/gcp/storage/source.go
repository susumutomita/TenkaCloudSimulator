package storage

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"time"
)

// Errors of ReadProjectObject.
var (
	ErrObjectNotFound = errors.New("Cloud Storage object not found in the project")
	ErrObjectTooLarge = errors.New("Cloud Storage object exceeds the read limit")
)

// ReadProjectObject reads one object of a bucket that the given synthetic
// project owns, for a trusted same-project provider that copies deployment
// sources (App Engine). It runs in its own transaction, never
// creates, adopts or changes Storage state and is not a JSON API path. A
// bucket of another project reads as not found.
func ReadProjectObject(ctx context.Context, db *sql.DB, environment, project, bucket, object string, limit int64) ([]byte, error) {
	served, err := ServeProjectObject(ctx, db, environment, project, bucket, object, limit)
	return served.Data, err
}

// ServedObject is an object with what the XML API of Cloud Storage says of it.
type ServedObject struct {
	Data        []byte
	ContentType string
	ETag        string // the MD5 of the data in hexadecimal digits
	Updated     time.Time
}

// ServeProjectObject reads an object in the same way for a provider that
// serves the objects of its own project (Media CDN).
func ServeProjectObject(ctx context.Context, db *sql.DB, environment, project, bucket, object string, limit int64) (ServedObject, error) {
	var served ServedObject
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return served, err
	}
	defer tx.Rollback()
	var size int64
	var owner string
	err = tx.QueryRowContext(ctx, `SELECT b.project, length(o.data) FROM gcp_storage_buckets b JOIN gcp_storage_objects o ON o.environment = b.environment AND o.bucket = b.name
 WHERE b.environment = ? AND b.name = ? AND o.name = ?`, environment, bucket, object).Scan(&owner, &size)
	if errors.Is(err, sql.ErrNoRows) || err == nil && owner != project {
		return served, ErrObjectNotFound
	}
	if err != nil {
		return served, err
	}
	if size > limit {
		return served, ErrObjectTooLarge
	}
	var md5, updated string
	if err = tx.QueryRowContext(ctx, "SELECT data, content_type, md5, updated FROM gcp_storage_objects WHERE environment = ? AND bucket = ? AND name = ?", environment, bucket, object).Scan(&served.Data, &served.ContentType, &md5, &updated); err != nil {
		return served, err
	}
	digest, err := base64.StdEncoding.DecodeString(md5)
	if err != nil {
		return served, err
	}
	served.ETag = hex.EncodeToString(digest)
	served.Updated, err = time.Parse(time.RFC3339Nano, updated)
	return served, err
}
