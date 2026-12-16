package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"time"
)

// The server selects the operation and authenticates the caller. The guest
// cannot supply a build ID, IAM identity, backend, or AWS session.
type PrepareBuildCall func(context.Context, *sql.Tx, string, string, string) BuildCall
type BuildCall func([]byte) (int, []byte)

func (q *request) cbBuildCall(ctx context.Context, id string) BuildCall {
	if q.e.cfg.PrepareBuildCall == nil {
		return nil
	}
	return func(input []byte) (int, []byte) {
		denied := []byte(`{"__type":"AccessDeniedException","message":"No active build."}`)
		// Only the synchronous start can wait for another isolated worker.
		timeout := 1500 * time.Millisecond
		if bytes.HasPrefix(input, []byte(q.region+"\nCodeBuild_20161006.StartBuild\n")) {
			timeout = 12 * time.Second
		}
		check, cancel := context.WithTimeout(ctx, timeout)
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
		perform := q.e.cfg.PrepareBuildCall(check, tx, q.region, dataText(current.snapshot["serviceRole"]), current.project)
		// No database snapshot is held open across an SDK operation.
		if tx.Rollback() != nil || perform == nil {
			return 403, denied
		}
		return perform(input)
	}
}
