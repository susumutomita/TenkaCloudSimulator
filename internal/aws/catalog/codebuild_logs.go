package catalog

import (
	"context"
	"database/sql"
	"time"
)

// BuildLogEvent carries only provider-generated metadata. Guest output,
// commands and environment variables never enter the log stream.
type BuildLogEvent struct {
	Region, Role, Group, Stream, Status string
}

type BuildLogWriter func(context.Context, *sql.Tx, BuildLogEvent) (func(context.Context), error)

func (q *request) cbPrepareLog(ctx context.Context, tx *sql.Tx, b *cbBuild, status string) (func(context.Context), error) {
	logs, _ := b.snapshot["logs"].(map[string]any)
	return q.e.cfg.CodeBuildLogs(ctx, tx, BuildLogEvent{
		Region: q.region, Role: dataText(b.snapshot["serviceRole"]), Group: dataText(logs["groupName"]),
		Stream: dataText(logs["streamName"]), Status: status,
	})
}

// Only the transaction winner reports a terminal event. Recheck permissions
// in a separate snapshot after commit so a log failure cannot undo the result.
func (q *request) cbTerminalLog(parent context.Context, b *cbBuild, status string) {
	logs, _ := b.snapshot["logs"].(map[string]any)
	if q.e.cfg.CodeBuildLogs == nil || dataText(logs["streamName"]) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	tx, err := q.e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	emit, err := q.cbPrepareLog(ctx, tx, b, status)
	if tx.Rollback() == nil && err == nil && emit != nil {
		emit(ctx)
	}
}
