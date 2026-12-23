package aws

import (
	"context"
	"database/sql"
	"errors"
)

// LocalGameLiftStreamsContent reports whether a bucket of the Region exists
// in the local S3 store and holds the object, reading the shared
// current-object view inside the caller's transaction. It reads no object
// data.
func LocalGameLiftStreamsContent(ctx context.Context, tx *sql.Tx, region, bucket, key string) (bool, bool, error) {
	var home string
	err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", bucket).Scan(&home)
	if errors.Is(err, sql.ErrNoRows) || err == nil && home != region {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	var found int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM objects WHERE bucket=? AND key=?", bucket, key).Scan(&found); err != nil {
		return true, false, err
	}
	return true, found > 0, nil
}
