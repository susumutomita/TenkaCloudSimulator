package core

import (
	"context"
	"database/sql"
)

// ReadObjectSnapshot reads a complete bounded object from the selected region in
// the caller's transaction. A missing, differently scoped or oversized object
// produces sql.ErrNoRows. The caller supplies the authorization decision.
func ReadObjectSnapshot(ctx context.Context, tx *sql.Tx, region, bucket, key string, maxBytes int) ([]byte, error) {
	var data []byte
	err := tx.QueryRowContext(ctx, `SELECT o.data FROM objects o JOIN buckets b ON b.name=o.bucket
		WHERE b.region=? AND b.name=? AND o.key=? AND length(o.data)<=?`, region, bucket, key, maxBytes).Scan(&data)
	return data, err
}
