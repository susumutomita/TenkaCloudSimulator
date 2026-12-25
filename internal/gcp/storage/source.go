package storage

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// Errors of the functions of this file, which serve trusted providers of the
// same project.
var (
	ErrObjectNotFound = errors.New("Cloud Storage object not found in the project")
	ErrObjectTooLarge = errors.New("Cloud Storage object exceeds the read limit")
	ErrBucketNotFound = errors.New("Cloud Storage bucket not found in the project")
	ErrWriteRefused   = errors.New("Cloud Storage has no room for the object, or its name is invalid")
)

// ReadProjectObject reads one object of a bucket that the given synthetic
// project owns, for a trusted same-project provider that copies deployment
// sources (App Engine) or reads its input (Dataflow). It runs in its own
// transaction, never creates, adopts or changes Storage state and is not a
// JSON API path. A bucket of another project reads as not found.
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

// ProjectObject is what a list tells about a stored object.
type ProjectObject struct {
	Name    string
	Size    int64
	Updated time.Time
}

// ownedBucket checks that the project owns the bucket. A bucket of another
// project reads as not found.
func ownedBucket(ctx context.Context, tx *sql.Tx, environment, project, bucket string) error {
	var owned bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM gcp_storage_buckets WHERE environment=? AND name=? AND project=?)", environment, bucket, project).Scan(&owned)
	if err == nil && !owned {
		return ErrBucketNotFound
	}
	return err
}

// ListProjectObjects lists the objects of a bucket of the project whose names
// begin with prefix, in the order of their names.
func ListProjectObjects(ctx context.Context, db *sql.DB, environment, project, bucket, prefix string) ([]ProjectObject, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := ownedBucket(ctx, tx, environment, project, bucket); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT name, length(data), updated FROM gcp_storage_objects WHERE environment=? AND bucket=? AND name>=? ORDER BY name", environment, bucket, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var objects []ProjectObject
	for rows.Next() {
		var o ProjectObject
		var updated string
		if err := rows.Scan(&o.Name, &o.Size, &updated); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(o.Name, prefix) {
			break
		}
		if o.Updated, err = time.Parse(time.RFC3339Nano, updated); err != nil {
			return nil, err
		}
		objects = append(objects, o)
	}
	return objects, rows.Err()
}

// WriteProjectText stores a text object in a bucket of the project, in the
// transaction of the caller and within the budgets of the served Storage. It
// replaces an object of the same name.
func WriteProjectText(ctx context.Context, tx *sql.Tx, environment, project, bucket, object string, text []byte) error {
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
	crc, md := checksums(text)
	_, err = s.writeObject(ctx, tx, old, storedObject{Bucket: bucket, Name: object, Data: text, ContentType: "text/plain", Metadata: "{}", CRC32C: crc, MD5: md})
	var refusal *apiError
	if errors.As(err, &refusal) {
		return ErrWriteRefused
	}
	return err
}

// CopyProjectObject copies an object with its content type and metadata to a
// bucket of the same project, in the transaction of the caller and within the
// budgets of the served Storage. If there is an object of the new name, replace
// decides, knowing whether its content is the same, and copied tells the result.
func CopyProjectObject(ctx context.Context, tx *sql.Tx, environment, project, from, object, to, name string, replace func(same bool) bool) (size int64, copied bool, err error) {
	for _, bucket := range []string{from, to} {
		if err := ownedBucket(ctx, tx, environment, project, bucket); err != nil {
			return 0, false, err
		}
	}
	if !validObject(name) {
		return 0, false, ErrWriteRefused
	}
	s := &Store{environment: environment, limits: DefaultLimits()}
	source, err := s.storedObject(ctx, tx, from, object)
	if err == nil && source == nil {
		err = ErrObjectNotFound
	}
	if err != nil {
		return 0, false, err
	}
	size = int64(len(source.Data))
	old, err := s.storedObject(ctx, tx, to, name)
	if err != nil || old != nil && !replace(old.MD5 == source.MD5 && len(old.Data) == len(source.Data)) {
		return size, false, err
	}
	_, err = s.writeObject(ctx, tx, old, storedObject{Bucket: to, Name: name, Data: source.Data, ContentType: source.ContentType, Metadata: source.Metadata, CRC32C: source.CRC32C, MD5: source.MD5})
	var refusal *apiError
	if errors.As(err, &refusal) {
		return size, false, ErrWriteRefused
	}
	return size, err == nil, err
}

// DeleteProjectObject deletes an object of a bucket of the project in the
// transaction of the caller.
func DeleteProjectObject(ctx context.Context, tx *sql.Tx, environment, project, bucket, object string) error {
	if err := ownedBucket(ctx, tx, environment, project, bucket); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM gcp_storage_objects WHERE environment=? AND bucket=? AND name=?", environment, bucket, object)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 1 {
		return err
	}
	return ErrObjectNotFound
}

// HasProjectBucket reports whether the project has a bucket.
func HasProjectBucket(ctx context.Context, tx *sql.Tx, environment, project, bucket string) (bool, error) {
	err := ownedBucket(ctx, tx, environment, project, bucket)
	if errors.Is(err, ErrBucketNotFound) {
		return false, nil
	}
	return err == nil, err
}
