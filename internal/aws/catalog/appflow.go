package catalog

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Amazon AppFlow on-demand transfers. A flow whose source and destination are
// Amazon S3 locations of this simulator and whose only task is Map_all runs
// synchronously inside StartFlow, as one SQLite transaction: the objects under
// the source prefix are copied byte for byte, an execution record is stored,
// and a failure leaves nothing behind. Nothing runs in the background.

const appFlowSchema = `
CREATE TABLE IF NOT EXISTS aws_appflow_executions(
 flow TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 seq INTEGER NOT NULL CHECK(seq>=1),
 id TEXT NOT NULL UNIQUE,
 token TEXT,
 started TEXT NOT NULL,
 objects INTEGER NOT NULL CHECK(objects>=0),
 bytes INTEGER NOT NULL CHECK(bytes>=0),
 PRIMARY KEY(flow,seq));
CREATE UNIQUE INDEX IF NOT EXISTS aws_appflow_execution_token ON aws_appflow_executions(flow,token) WHERE token IS NOT NULL;
`

const (
	// Simulator limits of one local transfer; AppFlow publishes none for S3 to S3.
	appFlowMaxObjects    = 100
	appFlowMaxBytes      = 16 << 20
	appFlowKeptRecords   = 100
	appFlowDefaultRecord = 20
	// The AWS API reference states that a clientToken is active for 8 hours.
	appFlowTokenLife = 8 * time.Hour
)

// AppFlowCopy asks the provider to copy the current objects whose key starts
// with SourcePrefix. Allow evaluates one IAM action of the caller and returns
// an error unless it is allowed. Everything runs in the caller's transaction.
type AppFlowCopy struct {
	Region, SourceBucket, SourcePrefix, DestBucket, DestPrefix string
	MaxObjects                                                 int
	MaxBytes                                                   int64
	Allow                                                      func(action, resource string) error
}

// AppFlowCopied is the measured outcome of a copy.
type AppFlowCopied struct {
	Objects int
	Bytes   int64
}

func (e *Engine) initAppFlow() error {
	_, err := e.store.db.Exec(appFlowSchema)
	return err
}

type appFlowPlan struct{ source, sourcePrefix, dest, destPrefix string }

func appFlowMap(value any, keys ...string) map[string]any {
	for _, key := range keys {
		m, _ := value.(map[string]any)
		value = m[key]
	}
	m, _ := value.(map[string]any)
	return m
}

func appFlowRefusal(format string, args ...any) error {
	f := invalid(format, args...)
	f.kind = "conflict"
	return f
}

// appFlowRunnable decides, from the stored definition, whether the local
// transfer can honour every member that shapes the run. A member it would
// ignore makes the flow refuse to run rather than run differently.
func appFlowRunnable(doc map[string]any) (appFlowPlan, error) {
	var plan appFlowPlan
	trigger := appFlowMap(doc, "triggerConfig")
	if trigger["triggerType"] != "OnDemand" {
		return plan, appFlowRefusal("StartFlow runs OnDemand flows only: no scheduler exists, so a Scheduled flow cannot be activated.")
	}
	source := appFlowMap(doc, "sourceFlowConfig")
	destinations, _ := doc["destinationFlowConfigList"].([]any)
	if source["connectorType"] != "S3" || len(destinations) != 1 {
		return plan, appFlowRefusal("Only a flow from one Amazon S3 location to another can run.")
	}
	destination, _ := destinations[0].(map[string]any)
	if destination["connectorType"] != "S3" {
		return plan, appFlowRefusal("Only a flow from one Amazon S3 location to another can run.")
	}
	in := appFlowMap(source, "sourceConnectorProperties", "S3")
	out := appFlowMap(destination, "destinationConnectorProperties", "S3")
	plan.source, _ = in["bucketName"].(string)
	plan.sourcePrefix, _ = in["bucketPrefix"].(string)
	plan.dest, _ = out["bucketName"].(string)
	plan.destPrefix, _ = out["bucketPrefix"].(string)
	if plan.source == "" || plan.dest == "" {
		return plan, appFlowRefusal("The flow names no source or destination bucket.")
	}
	if plan.source == plan.dest && (strings.HasPrefix(plan.destPrefix, plan.sourcePrefix) || strings.HasPrefix(plan.sourcePrefix, plan.destPrefix)) {
		return plan, appFlowRefusal("The destination prefix overlaps the source prefix of the same bucket, so a run would read its own output.")
	}
	inType, _ := appFlowMap(in, "s3InputFormatConfig")["s3InputFileType"].(string)
	format := appFlowMap(out, "s3OutputFormatConfig")
	outType, _ := format["fileType"].(string)
	if inType == "" || inType != outType || inType == "PARQUET" {
		return plan, appFlowRefusal("A local transfer copies objects unchanged, so s3InputFileType and fileType must both be stated and equal (CSV or JSON).")
	}
	for key := range format {
		if key != "fileType" {
			return plan, appFlowRefusal("The local transfer does not apply %s of s3OutputFormatConfig.", key)
		}
	}
	if len(in) != len(appFlowKeep(in, "bucketName", "bucketPrefix", "s3InputFormatConfig")) || len(appFlowMap(in, "s3InputFormatConfig")) != 1 {
		return plan, appFlowRefusal("The local transfer applies no source property other than bucketName, bucketPrefix and s3InputFileType.")
	}
	if len(out) != len(appFlowKeep(out, "bucketName", "bucketPrefix", "s3OutputFormatConfig")) {
		return plan, appFlowRefusal("The local transfer applies no destination property other than bucketName, bucketPrefix and fileType.")
	}
	for _, member := range []string{"kmsArn", "metadataCatalogConfig"} {
		if _, ok := doc[member]; ok {
			return plan, appFlowRefusal("The local transfer does not apply %s.", member)
		}
	}
	if _, ok := source["incrementalPullConfig"]; ok {
		return plan, appFlowRefusal("The local transfer does not apply incrementalPullConfig.")
	}
	tasks, _ := doc["tasks"].([]any)
	if len(tasks) != 1 {
		return plan, appFlowRefusal("The local transfer runs exactly one Map_all task.")
	}
	task, _ := tasks[0].(map[string]any)
	fields, _ := task["sourceFields"].([]any)
	operator := appFlowMap(task, "connectorOperator")
	props := appFlowMap(task, "taskProperties")
	if task["taskType"] != "Map_all" || len(fields) > 1 || len(fields) == 1 && fields[0] != "*" ||
		len(operator) > 1 || len(operator) == 1 && operator["S3"] != "NO_OP" || task["destinationField"] != nil ||
		len(props) > 1 || len(props) == 1 && props["EXCLUDE_SOURCE_FIELDS_LIST"] != "[]" {
		return plan, appFlowRefusal("The local transfer runs a Map_all task over all fields without exclusions, operators or a destination field.")
	}
	return plan, nil
}

func appFlowKeep(m map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for _, key := range keys {
		if v, ok := m[key]; ok {
			out[key] = v
		}
	}
	return out
}

func (q *request) appFlowARN(name string) string {
	return q.formatARN(q.b.spec.resource("flow"), name, name, nil)
}

func appFlowMissing() error {
	return &fault{kind: "notfound", message: "The flow does not exist in this Region."}
}

// appFlowStart runs an on-demand flow once.
func appFlowStart(q *request) (map[string]any, error) {
	name, _ := q.input["flowName"].(string)
	arn := q.appFlowARN(name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if q.e.cfg.AppFlowTransfer == nil {
		return nil, appFlowRefusal("This simulator has no local Amazon S3 store to transfer between.")
	}
	token, _ := q.input["clientToken"].(string)
	// The policy snapshot reads the provider database, whose only connection
	// the transaction below holds: take it first.
	if q.e.cfg.AuthorizeSnapshot == nil {
		return nil, errors.New("flow transfer requires a policy snapshot")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		r, err := findARN(tx, "appflow", arn)
		if errors.Is(err, sql.ErrNoRows) || err == nil && r.Region != q.region {
			return appFlowMissing()
		}
		if err != nil {
			return err
		}
		out = map[string]any{"flowArn": arn, "flowStatus": "Active"}
		if token != "" {
			var id, at string
			err := tx.QueryRowContext(q.ctx, "SELECT id,started FROM aws_appflow_executions WHERE flow=? AND token=?", arn, token).Scan(&id, &at)
			if err == nil {
				started, perr := time.Parse(time.RFC3339Nano, at)
				if perr != nil {
					return perr
				}
				if q.now().Sub(started) < appFlowTokenLife {
					out["executionId"] = id
					return nil
				}
				// The token has expired: release it for the new run.
				if _, err := tx.ExecContext(q.ctx, "UPDATE aws_appflow_executions SET token=NULL WHERE flow=? AND token=?", arn, token); err != nil {
					return err
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		plan, err := appFlowRunnable(r.Document)
		if err != nil {
			return err
		}
		copied, err := q.e.cfg.AppFlowTransfer(q.ctx, tx, AppFlowCopy{
			Region: q.region, SourceBucket: plan.source, SourcePrefix: plan.sourcePrefix, DestBucket: plan.dest, DestPrefix: plan.destPrefix,
			MaxObjects: appFlowMaxObjects, MaxBytes: appFlowMaxBytes,
			Allow: func(action, resource string) error { return q.checkDecision(decide(action, resource)) },
		})
		if err != nil {
			return err
		}
		id, err := newID("uuid", "")
		if err != nil {
			return err
		}
		started := q.now().Format(time.RFC3339Nano)
		r.Document["lastRunExecutionDetails"] = map[string]any{
			"mostRecentExecutionStatus": "Successful", "mostRecentExecutionTime": started,
			"mostRecentExecutionMessage": "Copied objects between local Amazon S3 buckets.",
		}
		// The flow row is written first: its generation check rejects a
		// concurrent run, and the next sequence is read afterwards, in the
		// same transaction, so it never comes from an outdated read.
		if err := updateRow(tx, r); err != nil {
			return err
		}
		var next int64
		if err := tx.QueryRowContext(q.ctx, "SELECT COALESCE(max(seq),0)+1 FROM aws_appflow_executions WHERE flow=?", arn).Scan(&next); err != nil {
			return err
		}
		var tok any
		if token != "" {
			tok = token
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_appflow_executions(flow,seq,id,token,started,objects,bytes) VALUES(?,?,?,?,?,?,?)", arn, next, id, tok, started, copied.Objects, copied.Bytes)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_appflow_executions WHERE flow=? AND seq<=?", arn, next-appFlowKeptRecords); err != nil {
			return err
		}
		out["executionId"] = id
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.appFlowProject(out)
}

// appFlowProject renders a native result through the official output shape, so
// timestamps and numbers leave in the wire types of the model.
func (q *request) appFlowProject(out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("cannot encode AppFlow output")
	}
	return raw.(map[string]any), nil
}

// appFlowRecords lists the stored runs of one flow, newest first.
func appFlowRecords(q *request) (map[string]any, error) {
	name, _ := q.input["flowName"].(string)
	arn := q.appFlowARN(name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	limit := appFlowDefaultRecord
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n)
	}
	after := int64(1<<62 - 1)
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, arn); !valid || after < 1 {
			return nil, &fault{kind: "token", message: "The nextToken is not valid for this request."}
		}
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	r, err := findARN(tx, "appflow", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && r.Region != q.region {
		return nil, appFlowMissing()
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT seq,id,started,objects,bytes FROM aws_appflow_executions WHERE flow=? AND seq<? ORDER BY seq DESC LIMIT ?", arn, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	var last int64
	more := false
	for rows.Next() {
		var seq, objects, bytes int64
		var id, started string
		if err := rows.Scan(&seq, &id, &started, &objects, &bytes); err != nil {
			return nil, err
		}
		if len(items) == limit {
			more = true
			break
		}
		last = seq
		at, err := time.Parse(time.RFC3339Nano, started)
		if err != nil {
			return nil, err
		}
		items = append(items, map[string]any{
			"executionId": id, "executionStatus": "Successful", "startedAt": at, "lastUpdatedAt": at,
			"executionResult": map[string]any{"bytesProcessed": bytes, "bytesWritten": bytes},
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"flowExecutions": items}
	if more {
		out["nextToken"] = pageToken(q.op.Name, q.region, arn, last)
	}
	return q.appFlowProject(out)
}

// appFlowUpdateToken makes UpdateFlow and UpdateConnectorProfile idempotent for one clientToken: a retry
// with the same request returns the stored record without writing again, and a
// different request under a used token is refused.
func (q *request) appFlowUpdateToken(tx *sql.Tx, r row) (replay bool, current row, err error) {
	token, _ := q.input["clientToken"].(string)
	if token == "" {
		return false, r, nil
	}
	request := fingerprint(q.input, "clientToken")
	var previous string
	err = tx.QueryRowContext(q.ctx, "SELECT fingerprint FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?", r.Service, r.Region, q.op.Name, token, q.now().Unix()-int64(appFlowTokenLife/time.Second)).Scan(&previous)
	if err == nil {
		if previous != request {
			return false, r, &fault{kind: "mismatch", message: "The client token was already used with different parameters."}
		}
		current, err = findARN(tx, r.Service, r.ARN)
		return true, current, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, r, err
	}
	if _, err = tx.ExecContext(q.ctx, "DELETE FROM aws_catalog_idempotency WHERE created<=? OR service='appflow' AND created<=?", q.now().Unix()-idempotencyLifetime, q.now().Unix()-int64(appFlowTokenLife/time.Second)); err != nil {
		return false, r, err
	}
	var rows int
	if err = tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
		return false, r, err
	}
	if rows >= maxIdempotencyRows {
		return false, r, &fault{kind: "limit", message: "The simulator client-token budget is exhausted."}
	}
	err = exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", r.Service, r.Region, q.op.Name, token, request, r.ARN, q.now().Unix()))
	return false, r, err
}
