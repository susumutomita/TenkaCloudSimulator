package aws

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// LocalMacieObjects gives Amazon Macie read-only access to the native S3
// store. Every function runs in the caller's transaction and sees only the
// buckets of the requested Region and the current version of each object.
func LocalMacieObjects() catalog.MacieObjects {
	return catalog.MacieObjects{Buckets: macieBuckets, Objects: macieObjects, Read: core.ReadObjectSnapshot}
}

func macieBuckets(ctx context.Context, tx *sql.Tx, region string) ([]catalog.MacieBucket, error) {
	rows, err := tx.QueryContext(ctx, "SELECT name,created FROM buckets WHERE region=? ORDER BY name", region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var buckets []catalog.MacieBucket
	for rows.Next() {
		var name, created string
		if err := rows.Scan(&name, &created); err != nil {
			return nil, err
		}
		at, err := time.Parse(time.RFC3339Nano, created)
		if err != nil {
			return nil, err
		}
		buckets = append(buckets, catalog.MacieBucket{Name: name, Created: at})
	}
	return buckets, rows.Err()
}

func macieObjects(ctx context.Context, tx *sql.Tx, region, bucket string) ([]catalog.MacieObject, error) {
	var home string
	err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", bucket).Scan(&home)
	if err == nil && home != region {
		err = sql.ErrNoRows
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT key,etag,length(data),modified FROM objects WHERE bucket=? ORDER BY key", bucket)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var objects []catalog.MacieObject
	for rows.Next() {
		var object catalog.MacieObject
		var modified string
		if err := rows.Scan(&object.Key, &object.ETag, &object.Size, &modified); err != nil {
			return nil, err
		}
		if object.Modified, err = time.Parse(time.RFC3339Nano, modified); err != nil {
			return nil, errors.New("the object " + object.Key + " has a damaged modification time")
		}
		objects = append(objects, object)
	}
	return objects, rows.Err()
}
