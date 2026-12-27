package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cloudwatchmetrics"
)

// The create hook records its result just before the catalog inserts the task.
// Check the parent at commit. A failure of either write rolls both back.
const daInvestigationSchema = `
CREATE TABLE IF NOT EXISTS aws_devops_investigations(
 task TEXT PRIMARY KEY NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 execution TEXT UNIQUE NOT NULL, source TEXT NOT NULL,
 evidence TEXT NOT NULL, finding TEXT NOT NULL);`

const daCommand = "Investigate "
const daDescribeAlarm = "cloudwatch:DescribeAlarms"

func daSource(input map[string]any) string {
	text := dataText(input["description"])
	if !strings.HasPrefix(text, daCommand+"arn:") {
		return ""
	}
	return strings.TrimPrefix(text, daCommand)
}

func (q *request) daAlarmPrefix() string {
	return "arn:aws:cloudwatch:" + q.region + ":" + q.e.cfg.Account + ":alarm:"
}

// Check the exact CloudWatch permission before every create, including a
// client-token replay. Normal task creation also checks the space permission.
func daPreflight(q *request) error {
	if q.op.Name != "CreateBacklogTask" {
		return nil
	}
	source := daSource(q.input)
	if source == "" {
		return nil
	}
	name, ok := strings.CutPrefix(source, q.daAlarmPrefix())
	if !ok || q.input["taskType"] != "INVESTIGATION" || len(name) > 255 || strings.TrimSpace(name) == "" || strings.IndexFunc(name, func(r rune) bool { return r < 32 || r > 126 }) >= 0 {
		return invalid("Use INVESTIGATION with one local CloudWatch alarm ARN in this account and Region.")
	}
	return q.authorizeAction(daDescribeAlarm, source)
}

func daRecordTask(q *request, tx *sql.Tx, r *row) error {
	if err := daRoomForTask(q, tx, r); err != nil {
		return err
	}
	source := daSource(q.input)
	if source == "" {
		return nil
	}
	// Use the task creation instant even if the transaction crosses a minute boundary.
	created, err := time.Parse(time.RFC3339Nano, dataText(r.Document["createdAt"]))
	if err != nil {
		return err
	}
	observed, err := cloudwatchmetrics.ObserveAlarm(q.ctx, tx, r.Region, strings.TrimPrefix(source, q.daAlarmPrefix()), created)
	if errors.Is(err, sql.ErrNoRows) {
		return agentMissing("alarm", source)
	}
	if err != nil {
		return err
	}
	evidence, err := json.Marshal(map[string]any{
		"alarmArn": source, "namespace": observed.Namespace, "metricName": observed.MetricName,
		"statistic": observed.Statistic, "unit": observed.Unit, "start": observed.Start, "end": observed.End,
		"sampleCount": observed.SampleCount, "value": observed.Value,
	})
	if err != nil {
		return err
	}
	finding, err := json.Marshal(map[string]any{
		"state": observed.State, "comparisonOperator": observed.ComparisonOperator, "threshold": observed.Threshold,
	})
	if err != nil {
		return err
	}
	id := newID("uuid", "")
	if err := exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_devops_investigations(task,execution,source,evidence,finding)
   VALUES(?,?,?,?,?)`, r.ARN, id, source, string(evidence), string(finding))); err != nil {
		return err
	}
	r.Document["status"], r.Document["executionId"] = "COMPLETED", id
	return nil
}

func daCancelable(_ querier, previous, _ row) error {
	if previous.Document["status"] == "COMPLETED" {
		return invalid("A completed investigation cannot be canceled.")
	}
	return nil
}

func daExecutions(q *request, tx *sql.Tx, space row) (map[string]any, error) {
	task, err := q.agentFind(tx, daTaskKind, space.ID, dataText(q.input["taskId"]))
	if err != nil {
		return nil, err
	}
	id := dataText(task.Document["executionId"])
	if id == "" {
		return daNothing("executions")(q, tx, space)
	}
	execution := map[string]any{
		"agentSpaceId": space.ID, "executionId": id, "agentSubTask": "CloudWatchAlarm",
		"createdAt": task.Document["createdAt"], "updatedAt": task.Document["updatedAt"], "executionStatus": "STOPPED",
	}
	return agentPage(q, "executions", []any{execution}, func(any) int64 { return 1 }, false, func(item any) any { return item })
}

// Authorize the space before resolving the execution. Fetch only the source
// identity until the caller has also passed the current alarm policy. The
// immutable task and execution IDs bind the second read to the same source.
// Neither auth call holds the team's only SQLite connection.
func (q *request) daJournal() (map[string]any, error) {
	if err := q.agentAuthorize(daSpaceKind, "agentSpaceId"); err != nil {
		return nil, err
	}
	space, id := dataText(q.input["agentSpaceId"]), dataText(q.input["executionId"])
	db := q.e.store.db
	var task, source, created string
	err := db.QueryRowContext(q.ctx, `SELECT i.task,i.source,json_extract(t.document,'$.createdAt')
  FROM aws_devops_investigations i JOIN aws_catalog_resources t ON t.arn=i.task
  WHERE i.execution=? AND t.service=? AND t.kind=? AND t.parent=? AND t.region=?`,
		id, daModel, daTaskKind, space, q.region).Scan(&task, &source, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, agentMissing("execution", id)
	}
	if err != nil {
		return nil, err
	}
	if err := q.authorizeAction(daDescribeAlarm, source); err != nil {
		return nil, err
	}
	var evidence, finding string
	err = db.QueryRowContext(q.ctx, `SELECT evidence,finding FROM aws_devops_investigations
 WHERE task=? AND execution=? AND source=?`, task, id, source).Scan(&evidence, &finding)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, agentMissing("execution", id)
	}
	if err != nil {
		return nil, err
	}
	type entry struct {
		position      int64
		kind, content string
	}
	var records []entry
	for _, item := range []entry{{1, "EVIDENCE", evidence}, {2, "FINDING", finding}} {
		if kind, ok := q.input["recordType"]; !ok || kind == item.kind {
			records = append(records, item)
		}
	}
	return q.agentAnswer(agentPage(q, "records", records, func(e entry) int64 { return e.position }, q.input["order"] != "ASC", func(e entry) any {
		return map[string]any{"agentSpaceId": space, "executionId": id, "createdAt": created, "recordType": e.kind,
			"recordId": id + "-" + e.kind, "content": json.RawMessage(e.content)}
	}))
}
