package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"strings"
	"time"
)

// PipelineEvent is one state change of a pipeline execution, of a stage in it or
// of an action, as "Monitoring CodePipeline events" describes it.
type PipelineEvent struct {
	ID, Region, Pipeline string // Pipeline is an ARN.
	Time                 time.Time
	DetailType, State    string
	// Category is the category of the action that changed, or "".
	Category string
	Detail   map[string]any
}

// PipelineEvents delivers an event. An error means that nothing could be
// delivered at this time, so the event comes again.
type PipelineEvents func(ctx context.Context, event PipelineEvent) error

const (
	cpEventsWork = "events"
	// EventBridge gives up an event after 24 hours.
	cpEventLife  = 24 * time.Hour
	cpEventBatch = 100
)

// The database notes each change of a status in the transaction that makes it. So
// no event is lost, and an event tells of nothing that did not happen. It does not
// depend on the execution, which can leave the history before the delivery.
const cpEventSchema = `CREATE TABLE IF NOT EXISTS aws_codepipeline_events(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL,
 execution TEXT NOT NULL, pipeline TEXT NOT NULL, version INTEGER NOT NULL, trigger_type TEXT NOT NULL, trigger_detail TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('Pipeline','Stage','Action')), status TEXT NOT NULL,
 stage TEXT NOT NULL DEFAULT '', action TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL DEFAULT '{}',
 start_ms INTEGER, at_ms INTEGER NOT NULL)`

// cpEventTriggers returns the statements that let the database note changes, or
// that end it if nobody reads them.
func cpEventTriggers(wanted bool) []string {
	statements := []string{cpEventSchema}
	for _, one := range []struct{ kind, table, execution, columns, values string }{
		{"Pipeline", "aws_codepipeline_executions", "new.seq", "start_ms", "new.start_ms"},
		{"Stage", "aws_codepipeline_stage_runs", "new.execution", "stage", "new.stage"},
		{"Action", "aws_codepipeline_actions", "new.execution", "stage,action,detail,start_ms", "new.stage,new.action,new.detail,new.start_ms"},
	} {
		note := func(status, only string) string {
			return "INSERT INTO aws_codepipeline_events(execution,pipeline,version,trigger_type,trigger_detail,id,kind,status,at_ms," + one.columns +
				") SELECT x.id,x.pipeline,x.version,x.trigger_type,x.trigger_detail,lower(hex(randomblob(16))),'" + one.kind + "'," + status + ",CAST(unixepoch('subsec')*1000 AS INTEGER)," + one.values + " FROM aws_codepipeline_executions x WHERE x.seq=" + one.execution + only
		}
		statements = append(statements, "DROP TRIGGER IF EXISTS "+one.table+"_started", "DROP TRIGGER IF EXISTS "+one.table+"_changed")
		if wanted {
			// An action can end in the statement that stores it. SQLite states no order
			// for two triggers, so one of them notes both changes.
			statements = append(statements,
				"CREATE TRIGGER "+one.table+"_started AFTER INSERT ON "+one.table+" BEGIN "+note("'InProgress'", "")+"; "+note("new.status", " AND new.status<>'InProgress'")+"; END",
				"CREATE TRIGGER "+one.table+"_changed AFTER UPDATE OF status ON "+one.table+" WHEN new.status<>old.status BEGIN "+note("new.status", "")+"; END")
		}
	}
	if !wanted {
		statements = append(statements, "DELETE FROM aws_codepipeline_events")
	}
	return statements
}

func cpEventState(status string) string {
	switch status {
	case "InProgress":
		return "STARTED"
	case "Cancelled":
		return "CANCELED"
	}
	return strings.ToUpper(status)
}

// cpSend delivers the noted events beside the requests.
func (e *Engine) cpSend() {
	if e.cfg.PipelineEvents == nil {
		return
	}
	ctx, ok := e.fetches.begin(cpEventsWork)
	if !ok {
		return
	}
	go func() {
		defer e.fetches.end(cpEventsWork)
		for {
			more, err := e.cpSendSome(ctx)
			if err != nil && ctx.Err() == nil {
				slog.Warn("Events of pipelines wait for their delivery", "error", err)
			}
			if err != nil || !more {
				return
			}
		}
	}()
}

// cpSendSome delivers the oldest events in their order.
func (e *Engine) cpSendSome(ctx context.Context) (more bool, err error) {
	rows, err := e.store.db.QueryContext(ctx, `SELECT v.seq,v.id,v.kind,v.status,v.stage,v.action,v.detail,v.start_ms,v.at_ms,v.execution,v.pipeline,v.version,v.trigger_type,v.trigger_detail
 FROM aws_codepipeline_events v ORDER BY v.seq LIMIT ?`, cpEventBatch)
	if err != nil {
		return false, err
	}
	type noted struct {
		seq   int64
		event PipelineEvent
	}
	var found []noted
	for rows.Next() {
		var n noted
		var kind, status, stage, action, text, execution, trigger, cause string
		var start sql.NullInt64
		var at, version int64
		err := rows.Scan(&n.seq, &n.event.ID, &kind, &status, &stage, &action, &text, &start, &at, &execution, &n.event.Pipeline, &version, &trigger, &cause)
		var stored map[string]any
		if err == nil {
			stored, err = cpDetail(text)
		}
		if err != nil {
			rows.Close()
			return false, err
		}
		parts := strings.SplitN(n.event.Pipeline, ":", 6)
		n.event.Region, n.event.State, n.event.Time = parts[3], cpEventState(status), time.UnixMilli(at).UTC()
		n.event.DetailType = "CodePipeline " + kind + " Execution State Change"
		detail := map[string]any{"pipeline": parts[5], "execution-id": execution, "state": n.event.State, "version": version, "pipeline-execution-attempt": 1}
		if start.Valid {
			detail["start-time"] = time.UnixMilli(start.Int64).UTC().Format("2006-01-02T15:04:05.000Z")
		}
		switch kind {
		case "Pipeline":
			detail["execution-trigger"] = map[string]any{"trigger-type": trigger, "trigger-detail": cause}
		case "Action":
			input, output := cpObject(stored["input"]), cpObject(stored["output"])
			kind := cpObject(input["actionTypeId"])
			n.event.Category = cpText(kind["category"])
			detail["action"], detail["region"], detail["type"] = action, input["region"], kind
			detail["input-artifacts"] = cpEventArtifacts(input["inputArtifacts"])
			if status != "InProgress" {
				detail["output-artifacts"] = cpEventArtifacts(output["outputArtifacts"])
				if result := cpEventResult(cpObject(output["executionResult"])); len(result) != 0 {
					detail["execution-result"] = result
				}
			}
		}
		if stage != "" {
			detail["stage"] = stage
		}
		n.event.Detail = detail
		found = append(found, n)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, n := range found {
		if err := e.cfg.PipelineEvents(ctx, n.event); err != nil {
			if time.Since(n.event.Time) < cpEventLife || ctx.Err() != nil {
				return false, err
			}
			slog.Warn("An event of a pipeline was given up", "pipeline", n.event.Pipeline, "state", n.event.State, "error", err)
		}
		if _, err := e.store.db.ExecContext(ctx, "DELETE FROM aws_codepipeline_events WHERE seq=?", n.seq); err != nil {
			return false, err
		}
	}
	return len(found) == cpEventBatch, nil
}

// cpEventArtifacts turns artifacts of the API into those of an event.
func cpEventArtifacts(stored any) []any {
	list, _ := stored.([]any)
	artifacts := []any{}
	for _, one := range list {
		artifact, place := cpObject(one), map[string]any{}
		if bucket := cpObject(artifact["s3location"]); len(bucket) != 0 {
			place["bucket"], place["key"] = bucket["bucket"], bucket["key"]
		}
		artifacts = append(artifacts, map[string]any{"name": artifact["name"], "s3location": place})
	}
	return artifacts
}

func cpEventResult(stored map[string]any) map[string]any {
	result := map[string]any{}
	for name, field := range map[string]string{"external-execution-id": "externalExecutionId", "external-execution-url": "externalExecutionUrl", "external-execution-summary": "externalExecutionSummary"} {
		if value := cpText(stored[field]); value != "" {
			result[name] = value
		}
	}
	if failure := cpObject(stored["errorDetails"]); len(failure) != 0 {
		result["error-code"] = failure["code"]
		if result["external-execution-summary"] == nil {
			result["external-execution-summary"] = failure["message"]
		}
	}
	return result
}

// JSON returns the event as EventBridge gives it to a target.
func (v PipelineEvent) JSON(account string) (string, error) {
	body, err := json.Marshal(map[string]any{"version": "0", "id": v.uuid(), "detail-type": v.DetailType, "source": "aws.codepipeline", "account": account,
		"time": v.Time.Format(time.RFC3339), "region": v.Region, "resources": []string{v.Pipeline}, "detail": v.Detail})
	return string(body), err
}

func (v PipelineEvent) uuid() string {
	if len(v.ID) != 32 {
		return v.ID
	}
	return v.ID[:8] + "-" + v.ID[8:12] + "-" + v.ID[12:16] + "-" + v.ID[16:20] + "-" + v.ID[20:]
}
