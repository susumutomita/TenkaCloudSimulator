package catalog

import (
	"context"
	"database/sql"
)

// BuildLogEvent carries only provider-generated metadata. Guest output,
// commands and environment variables never enter the log stream.
type BuildLogEvent struct {
	Region, Role, Group, Stream, Status string
}

type BuildLogWriter func(context.Context, *sql.Tx, BuildLogEvent) (func(context.Context), error)

func (q *request) cbWorkerLog(ctx context.Context, tx *sql.Tx, b *cbBuild, status string) error {
	logs, _ := b.snapshot["logs"].(map[string]any)
	if q.e.cfg.CodeBuildLogs == nil || dataText(logs["streamName"]) == "" {
		return nil
	}
	emit, err := q.e.cfg.CodeBuildLogs(ctx, tx, BuildLogEvent{
		Region: q.region, Role: dataText(b.snapshot["serviceRole"]), Group: dataText(logs["groupName"]),
		Stream: dataText(logs["streamName"]), Status: status,
	})
	if err != nil {
		return err
	}
	if emit == nil && status == "IN_PROGRESS" {
		return cbInvalid("The service role cannot deliver the default build log to local CloudWatch Logs.")
	}
	b.emitLog = emit
	return nil
}

func (b *cbBuild) deliverLog(ctx context.Context) {
	if b.emitLog != nil {
		b.emitLog(ctx)
		b.emitLog = nil
	}
}
