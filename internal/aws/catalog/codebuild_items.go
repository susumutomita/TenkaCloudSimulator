package catalog

import (
	"context"
	"database/sql"
	"time"
)

// The server selects the operation and authenticates the caller. The guest
// cannot supply a build ID, IAM identity, backend, or AWS session.
type PrepareBuildRead func(context.Context, *sql.Tx, string, string) BuildRead
type BuildRead func([]byte) (int, []byte)

func (q *request) cbBuildRead(ctx context.Context, id string) BuildRead {
	if q.e.cfg.PrepareBuildRead == nil {
		return nil
	}
	return func(input []byte) (int, []byte) {
		denied := []byte(`{"__type":"AccessDeniedException","message":"No active build."}`)
		check, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer cancel()
		tx, err := q.e.store.db.BeginTx(check, nil)
		if err != nil {
			return 403, denied
		}
		defer tx.Rollback()
		now := q.now().UnixMilli()
		current, err := cbFind(tx, q.region, id, now)
		if err != nil || current.view(now).complete {
			return 403, denied
		}
		perform := q.e.cfg.PrepareBuildRead(check, tx, q.region, dataText(current.snapshot["serviceRole"]))
		// No database snapshot is held open across an SDK operation.
		if tx.Rollback() != nil || perform == nil {
			return 403, denied
		}
		return perform(input)
	}
}
