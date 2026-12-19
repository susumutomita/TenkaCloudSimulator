package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Amazon Athena query executions. A workgroup is a row of
// aws_catalog_resources; its executions live in aws_athena_executions and are
// removed with it. An execution's outcome and result rows are computed by the
// local engine just before the StartQueryExecution transaction and stored by
// it; its state is a
// function of the stored submission time, the stored cancellation time and
// the engine clock, so nothing runs in the background and a restart cannot
// finish an execution twice.
const athenaSchema = `
CREATE TABLE IF NOT EXISTS aws_athena_executions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, region TEXT NOT NULL,
 workgroup TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, workgroup_name TEXT NOT NULL,
 query TEXT NOT NULL, context TEXT NOT NULL, reuse TEXT NOT NULL, token TEXT, fingerprint TEXT NOT NULL,
 submitted_ms INTEGER NOT NULL, cancelled_ms INTEGER, failure TEXT NOT NULL, columns TEXT NOT NULL, result TEXT);
CREATE UNIQUE INDEX IF NOT EXISTS aws_athena_executions_token ON aws_athena_executions(region, token) WHERE token IS NOT NULL;
CREATE INDEX IF NOT EXISTS aws_athena_executions_workgroup ON aws_athena_executions(workgroup, seq);
`

const (
	// Simulator choices: an execution is QUEUED for one second and RUNNING
	// for one more before its outcome shows.
	athenaQueueMS = 1000
	athenaRunMS   = 1000
	// "Athena keeps a query history for 45 days" (ListQueryExecutions).
	athenaHistoryMS = 45 * 24 * 3600 * 1000
	// "Query results are available for 24 hours" (Managed query results).
	athenaResultMS = 24 * 3600 * 1000
	// Simulator limit on executions kept per Region within the history.
	athenaMaxExecutions = 1000
	// The model's maximum page sizes, used when the request names none. For
	// GetQueryResults the user guide sample "Start query execution" says an
	// unset MaxResults chooses the maximum page size; for
	// ListQueryExecutions the default is a simulator choice.
	athenaListPage    = 50
	athenaResultsPage = 1000
	// "Provided table or view does not exist" in the Athena error catalog,
	// with error category 2 (USER).
	athenaErrorTableMissing = 1110
	athenaErrorUser         = 2
)

// athenaActiveDML is the "Active DML queries" quota of the Service Quotas
// table in "Amazon Athena endpoints and quotas" for each Region the
// simulator serves (internal/aws.Regions).
var athenaActiveDML = map[string]int{"us-east-1": 200, "us-west-2": 150, "ap-northeast-1": 150, "eu-west-1": 150}

func athenaActiveLimit(region string) int { return athenaActiveDML[region] }

type athenaExecution struct {
	Seq                      int64
	ID, WorkGroup, Name      string
	Query, Context, Reuse    string
	Fingerprint, Failure     string
	Columns                  string
	Result                   sql.NullString
	Submitted                int64
	Cancelled                sql.NullInt64
	contextValue, reuseValue map[string]any
	columnValue              []athenaColumn
}

const athenaExecutionColumns = "seq,id,workgroup,workgroup_name,query,context,reuse,fingerprint,submitted_ms,cancelled_ms,failure,columns,result"

type athenaReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// athenaLoad reads one execution of the Region that is still within the
// query history. Stored JSON is checked here, so a damaged row is reported
// by the request that reads it and by nothing else.
func athenaLoad(ctx context.Context, db athenaReader, region, where string, nowMS int64, args ...any) (athenaExecution, error) {
	var x athenaExecution
	err := db.QueryRowContext(ctx, "SELECT "+athenaExecutionColumns+" FROM aws_athena_executions WHERE region=? AND submitted_ms>? AND "+where,
		append([]any{region, nowMS - athenaHistoryMS}, args...)...).Scan(&x.Seq, &x.ID, &x.WorkGroup, &x.Name, &x.Query, &x.Context, &x.Reuse, &x.Fingerprint, &x.Submitted, &x.Cancelled, &x.Failure, &x.Columns, &x.Result)
	if err != nil {
		return x, err
	}
	for _, stored := range []struct {
		text   string
		target any
	}{{x.Context, &x.contextValue}, {x.Reuse, &x.reuseValue}, {x.Columns, &x.columnValue}} {
		if stored.text != "" && json.Unmarshal([]byte(stored.text), stored.target) != nil {
			return x, errors.New("a stored Athena query execution is corrupt")
		}
	}
	return x, nil
}

func (x athenaExecution) completed() int64 { return x.Submitted + athenaQueueMS + athenaRunMS }

func (x athenaExecution) state(nowMS int64) string {
	switch {
	case x.Cancelled.Valid:
		return "CANCELLED"
	case nowMS < x.Submitted+athenaQueueMS:
		return "QUEUED"
	case nowMS < x.completed():
		return "RUNNING"
	case x.Failure != "":
		return "FAILED"
	}
	return "SUCCEEDED"
}

// athenaCatalogName is the model's CatalogNameString pattern
// [\u0020-\uD7FF\uE000-\uFFFD\uD800\uDC00-\uDBFF\uDFFF\t]*, which RE2 cannot
// compile, so value.go does not apply it. A decoded Go string holds no
// surrogate code point, so only the control characters other than tab and
// U+FFFE and U+FFFF are left to refuse.
func athenaCatalogName(name string) bool {
	for _, r := range name {
		if r != '\t' && (r < 0x20 || r == 0xFFFE || r == 0xFFFF) {
			return false
		}
	}
	return true
}

func athenaWorkGroupName(input map[string]any) string {
	if name, ok := input["WorkGroup"].(string); ok {
		return name
	}
	return "primary"
}

func (q *request) athenaWorkGroupARN(name string) string {
	return q.formatARN(q.b.spec.resource("workGroup"), name, name, nil)
}

// athenaRunnable refuses a workgroup whose stored settings the local engine
// would not honour. Only managed query results without a customer key are
// served; every other setting that changes how a query runs is refused by
// name instead of being ignored.
func athenaRunnable(workgroup row) error {
	switch workgroup.Document["State"] {
	case "ENABLED":
	case "DISABLED":
		return invalid("WorkGroup %s is disabled.", workgroup.Name)
	default:
		return errors.New("a stored Athena workgroup has no valid State")
	}
	configuration, _ := workgroup.Document["Configuration"].(map[string]any)
	managed, _ := configuration["ManagedQueryResultsConfiguration"].(map[string]any)
	results, _ := configuration["ResultConfiguration"].(map[string]any)
	if managed["Enabled"] != true {
		if location, _ := results["OutputLocation"].(string); location != "" {
			return invalid("WorkGroup %s stores query results in Amazon S3, which the simulator does not write. Use a workgroup whose ManagedQueryResultsConfiguration is enabled.", workgroup.Name)
		}
		return invalid("No output location provided. An output location is required either through the Workgroup result configuration setting or as an API input.")
	}
	for name, value := range configuration {
		inert := false
		switch name {
		case "ManagedQueryResultsConfiguration":
			_, encrypted := managed["EncryptionConfiguration"]
			inert = !encrypted
		case "EnforceWorkGroupConfiguration":
			inert = true
		case "PublishCloudWatchMetricsEnabled", "RequesterPaysEnabled":
			inert = value == false
		case "ResultConfiguration":
			inert = len(results) == 0
		}
		if !inert {
			return invalid("WorkGroup %s has the setting Configuration.%s, which the local Athena engine does not apply to a query.", workgroup.Name, name)
		}
	}
	return nil
}

// athenaWorkGroupCheck is the documented rule of ManagedQueryResultsConfiguration:
// a workgroup with managed results cannot name an output location.
func athenaWorkGroupCheck(input map[string]any) error {
	if lookupPath(input, "Configuration.ManagedQueryResultsConfiguration.Enabled") == true {
		if location, _ := lookupPath(input, "Configuration.ResultConfiguration.OutputLocation").(string); location != "" {
			return invalid("A workgroup cannot have ResultConfiguration.OutputLocation when ManagedQueryResultsConfiguration.Enabled is true.")
		}
	}
	return nil
}

// athenaWorkGroupInUse refuses deleting a workgroup that still has query
// executions in its history unless RecursiveDeleteOption is true. The
// executions themselves are removed by the foreign key.
func athenaWorkGroupInUse(q *request, tx querier, workgroup row) error {
	if q.input["RecursiveDeleteOption"] == true {
		return nil
	}
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM aws_athena_executions WHERE workgroup=? AND submitted_ms>?", workgroup.ARN, q.now().UnixMilli()-athenaHistoryMS).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return invalid("WorkGroup %s is not empty: it contains %d query executions. Set RecursiveDeleteOption to delete them with the workgroup.", workgroup.Name, n)
	}
	return nil
}

// athenaWrite runs one write transaction bound to the request context and
// refuses to commit for a caller that has gone away.
func (q *request) athenaWrite(change func(*sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := change(tx); err != nil {
		return err
	}
	if err := q.ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

// athenaID is a random version 4 UUID. crypto/rand.Read does not fail.
func athenaID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// athenaJSON stores decoded request members, strings and column lists, none
// of which json.Marshal can refuse. An absent member is stored as "".
func athenaJSON(value any) string {
	if value == nil {
		return ""
	}
	data, _ := json.Marshal(value)
	return string(data)
}

func (q *request) athenaStart() (map[string]any, error) {
	for _, member := range []string{"ExecutionParameters", "EngineConfiguration"} {
		if _, sent := q.input[member]; sent {
			return nil, invalid("%s is not supported: the local Athena engine runs no parameterized statement and no engine configuration.", member)
		}
	}
	if results, _ := q.input["ResultConfiguration"].(map[string]any); len(results) > 0 {
		return nil, invalid("ResultConfiguration is not supported: the simulator stores query results only in managed storage of the workgroup.")
	}
	if lookupPath(q.input, "ResultReuseConfiguration.ResultReuseByAgeConfiguration.Enabled") == true {
		return nil, invalid("Query result reuse is not supported: managed query results do not support it.")
	}
	catalog, database := athenaDefaultCatalog, athenaDefaultDatabase
	if value, ok := lookupPath(q.input, "QueryExecutionContext.Catalog").(string); ok {
		if !athenaCatalogName(value) {
			return nil, invalid("QueryExecutionContext.Catalog may hold tab and the characters U+0020 to U+D7FF, U+E000 to U+FFFD and U+10000 to U+10FFFF only.")
		}
		catalog = strings.ToLower(value)
	}
	if value, ok := lookupPath(q.input, "QueryExecutionContext.Database").(string); ok {
		database = strings.ToLower(value)
	}
	text := q.input["QueryString"].(string)
	plan, err := athenaParse(text, catalog, database)
	if err != nil {
		return nil, err
	}
	name := athenaWorkGroupName(q.input)
	arn := q.athenaWorkGroupARN(name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	identity := map[string]any{}
	for key, value := range q.input {
		identity[key] = value
	}
	identity["WorkGroup"] = name
	print := fingerprint(identity, "ClientRequestToken")
	contextText, reuseText := athenaJSON(q.input["QueryExecutionContext"]), athenaJSON(q.input["ResultReuseConfiguration"])
	token, _ := q.input["ClientRequestToken"].(string)
	// The outcome is computed before the write transaction opens: it reads
	// only the bundled rows, and the engine never holds the store.
	var records [][]string
	if plan.Missing == "" {
		if records, err = athenaRun(q.ctx, plan); err != nil {
			return nil, err
		}
	}
	nowMS := q.now().UnixMilli()
	var id string
	err = q.athenaWrite(func(tx *sql.Tx) error {
		workgroup, err := findARN(tx, "athena", arn)
		if errors.Is(err, sql.ErrNoRows) {
			return invalid("WorkGroup %s is not found.", name)
		}
		if err != nil {
			return err
		}
		// History and results past their documented lifetime leave the store here.
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_athena_executions WHERE region=? AND submitted_ms<=?", q.region, nowMS-athenaHistoryMS); err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, "UPDATE aws_athena_executions SET result=NULL WHERE region=? AND result IS NOT NULL AND submitted_ms<=?", q.region, nowMS-athenaResultMS-athenaQueueMS-athenaRunMS); err != nil {
			return err
		}
		if token != "" {
			previous, err := athenaLoad(q.ctx, tx, q.region, "token=?", nowMS, token)
			if err == nil {
				if previous.Fingerprint != print {
					return invalid("Idempotent parameters do not match: ClientRequestToken was used with different parameters.")
				}
				id = previous.ID
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if err := athenaRunnable(workgroup); err != nil {
			return err
		}
		var kept, active int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*), coalesce(sum(cancelled_ms IS NULL AND submitted_ms>?),0) FROM aws_athena_executions WHERE region=?", nowMS-athenaQueueMS-athenaRunMS, q.region).Scan(&kept, &active); err != nil {
			return err
		}
		if limit := athenaActiveLimit(q.region); active >= limit {
			return &fault{kind: "limit", code: "TooManyRequestsException", message: fmt.Sprintf("The Region has %d active DML queries, the quota of %s.", active, q.region)}
		}
		if kept >= athenaMaxExecutions {
			return &fault{kind: "limit", code: "TooManyRequestsException", message: fmt.Sprintf("The simulator keeps at most %d query executions per Region for 45 days. Delete a workgroup with RecursiveDeleteOption to remove its executions.", athenaMaxExecutions)}
		}
		var failure string
		var result sql.NullString
		columns := []athenaColumn{}
		if plan.Missing != "" {
			failure = fmt.Sprintf("TABLE_NOT_FOUND: line %d:%d: Table '%s' does not exist", plan.Line, plan.Col, plan.Missing)
		} else {
			for _, i := range plan.Select {
				columns = append(columns, athenaSalesColumns[i])
			}
			result = sql.NullString{String: athenaJSON(records), Valid: true}
		}
		id = athenaID()
		var stored any
		if token != "" {
			stored = token
		}
		_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_athena_executions(id,region,workgroup,workgroup_name,query,context,reuse,token,fingerprint,submitted_ms,failure,columns,result) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
			id, q.region, workgroup.ARN, workgroup.Name, text, contextText, reuseText, stored, print, nowMS, failure, athenaJSON(columns), result)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"QueryExecutionId": id}, nil
}

func athenaNotFound(id string) error {
	return invalid("QueryExecution %s was not found", id)
}

// An unknown ID and an execution outside the caller's workgroup scope
// must have the same response, including the IAM decision header.
func (q *request) athenaAuthorized(nowMS int64) (athenaExecution, error) {
	id := q.input["QueryExecutionId"].(string)
	// Look up only the authorization target. Neither an absent ID nor a
	// denied ID loads query text, stored JSON or result data. Both perform
	// a concrete workgroup check followed by the wildcard error decision.
	var seq int64
	var group string
	db := q.e.store.db
	err := db.QueryRowContext(q.ctx, "SELECT seq, workgroup FROM aws_athena_executions WHERE region=? AND submitted_ms>? AND id=?",
		q.region, nowMS-athenaHistoryMS, id).Scan(&seq, &group)
	if errors.Is(err, sql.ErrNoRows) {
		group = q.athenaWorkGroupARN(id)
	}
	if err == nil || errors.Is(err, sql.ErrNoRows) {
		access := q.authorize(group)
		var refusal *fault
		if access != nil && (!errors.As(access, &refusal) || refusal.kind != "denied") {
			return athenaExecution{}, access
		}
		if err == nil && access == nil {
			x, loadErr := athenaLoad(q.ctx, db, q.region, "seq=? AND workgroup=?", nowMS, seq, group)
			if loadErr == nil {
				return x, nil
			}
			err = loadErr
		} else {
			err = sql.ErrNoRows
		}
	}
	// The wildcard decision only selects the error response. It cannot
	// override a specific deny or grant access to the execution.
	if denied := q.authorize(q.athenaWorkGroupARN("*")); denied != nil {
		return athenaExecution{}, denied
	}
	if errors.Is(err, sql.ErrNoRows) {
		return athenaExecution{}, athenaNotFound(id)
	}
	return athenaExecution{}, err
}

func (x athenaExecution) describe(nowMS int64) map[string]any {
	state := x.state(nowMS)
	status := map[string]any{"State": state, "SubmissionDateTime": time.UnixMilli(x.Submitted).UTC()}
	switch state {
	case "CANCELLED":
		status["CompletionDateTime"] = time.UnixMilli(x.Cancelled.Int64).UTC()
	case "FAILED":
		status["StateChangeReason"] = x.Failure
		status["AthenaError"] = map[string]any{"ErrorCategory": athenaErrorUser, "ErrorType": athenaErrorTableMissing, "Retryable": false, "ErrorMessage": x.Failure}
		fallthrough
	case "SUCCEEDED":
		status["CompletionDateTime"] = time.UnixMilli(x.completed()).UTC()
	}
	out := map[string]any{
		"QueryExecutionId": x.ID, "Query": x.Query, "StatementType": "DML", "WorkGroup": x.Name, "Status": status,
		"ManagedQueryResultsConfiguration": map[string]any{"Enabled": true},
	}
	if x.contextValue != nil {
		out["QueryExecutionContext"] = x.contextValue
	}
	if x.reuseValue != nil {
		out["ResultReuseConfiguration"] = x.reuseValue
	}
	return out
}

func (q *request) athenaGet() (map[string]any, error) {
	nowMS := q.now().UnixMilli()
	x, err := q.athenaAuthorized(nowMS)
	if err != nil {
		return nil, err
	}
	return map[string]any{"QueryExecution": x.describe(nowMS)}, nil
}

func (q *request) athenaStop() (map[string]any, error) {
	authorized, err := q.athenaAuthorized(q.now().UnixMilli())
	if err != nil {
		return nil, err
	}
	err = q.athenaWrite(func(tx *sql.Tx) error {
		nowMS := q.now().UnixMilli()
		// The execution authorized above may have left with its workgroup.
		x, err := athenaLoad(q.ctx, tx, q.region, "seq=?", nowMS, authorized.Seq)
		if errors.Is(err, sql.ErrNoRows) {
			return athenaNotFound(authorized.ID)
		}
		if err != nil {
			return err
		}
		if state := x.state(nowMS); state != "QUEUED" && state != "RUNNING" {
			return nil
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_athena_executions SET cancelled_ms=?, result=NULL WHERE seq=? AND cancelled_ms IS NULL", nowMS, x.Seq))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) athenaResults() (map[string]any, error) {
	if q.input["QueryResultType"] == "DATA_MANIFEST" {
		return nil, invalid("DATA_MANIFEST is available only for CREATE TABLE AS SELECT, UNLOAD and INSERT statements, which the local Athena engine does not run.")
	}
	nowMS := q.now().UnixMilli()
	x, err := q.athenaAuthorized(nowMS)
	if err != nil {
		return nil, err
	}
	switch state := x.state(nowMS); state {
	case "QUEUED", "RUNNING":
		return nil, invalid("Query has not yet finished. Current state: %s", state)
	case "FAILED", "CANCELLED":
		return nil, invalid("Query did not finish successfully. Final query state: %s", state)
	}
	if nowMS >= x.completed()+athenaResultMS {
		return nil, invalid("The results of query execution %s are no longer available: managed query results are kept for 24 hours.", x.ID)
	}
	var records [][]string
	if !x.Result.Valid || json.Unmarshal([]byte(x.Result.String), &records) != nil || records == nil {
		return nil, errors.New("a stored Athena query result is corrupt")
	}
	// A SELECT result starts with a row of column names.
	header := make([]string, len(x.columnValue))
	info := make([]any, len(x.columnValue))
	for i, c := range x.columnValue {
		header[i] = c.Name
		info[i] = map[string]any{"Name": c.Name, "Label": c.Name, "Type": c.Type, "Nullable": "UNKNOWN"}
	}
	records = append([][]string{header}, records...)
	for _, record := range records {
		if len(record) != len(header) {
			return nil, errors.New("a stored Athena query result is corrupt")
		}
	}
	start, size := int64(0), int64(athenaResultsPage)
	if n, ok := q.input["MaxResults"].(int64); ok {
		size = n
	}
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if start, valid = pageAfter(token, q.op.Name, q.region, x.ID); !valid || start < 1 || start >= int64(len(records)) {
			return nil, invalid("The NextToken is not valid for this request.")
		}
	}
	end := min(start+size, int64(len(records)))
	rows := make([]any, 0, end-start)
	for _, record := range records[start:end] {
		data := make([]any, len(record))
		for i, value := range record {
			data[i] = map[string]any{"VarCharValue": value}
		}
		rows = append(rows, map[string]any{"Data": data})
	}
	out := map[string]any{"UpdateCount": int64(0), "ResultSet": map[string]any{"Rows": rows, "ResultSetMetadata": map[string]any{"ColumnInfo": info}}}
	if end < int64(len(records)) {
		out["NextToken"] = pageToken(q.op.Name, q.region, x.ID, end)
	}
	return out, nil
}

func (q *request) athenaList() (map[string]any, error) {
	name := athenaWorkGroupName(q.input)
	arn := q.athenaWorkGroupARN(name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	size := int64(athenaListPage)
	if n, ok := q.input["MaxResults"].(int64); ok && n > 0 {
		size = n
	}
	before := int64(1) << 62
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if before, valid = pageAfter(token, q.op.Name, q.region, arn); !valid {
			return nil, invalid("The NextToken is not valid for this request.")
		}
	}
	// One statement reads the workgroup and its page, so a workgroup deleted
	// meanwhile is reported as missing and never as an empty history.
	rows, err := q.e.store.db.QueryContext(q.ctx, `SELECT 0, '' WHERE EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service='athena' AND arn=?1)
		UNION ALL SELECT * FROM (SELECT seq, id FROM aws_athena_executions WHERE workgroup=?1 AND submitted_ms>?2 AND seq<?3 ORDER BY seq DESC LIMIT ?4)`,
		arn, q.now().UnixMilli()-athenaHistoryMS, before, size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := false
	ids := []any{}
	var last int64
	out := map[string]any{}
	for rows.Next() {
		var seq int64
		var id string
		if err := rows.Scan(&seq, &id); err != nil {
			return nil, err
		}
		switch {
		case seq == 0:
			found = true
		case int64(len(ids)) == size:
			out["NextToken"] = pageToken(q.op.Name, q.region, arn, last)
		default:
			ids, last = append(ids, id), seq
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !found {
		return nil, invalid("WorkGroup %s is not found.", name)
	}
	out["QueryExecutionIds"] = ids
	return out, nil
}

// athenaOperation sends a handler's answer through the protocol projection of
// the official output shape, so only modeled members leave and timestamps
// take the wire form of the JSON protocol.
func athenaOperation(handle func(*request) (map[string]any, error)) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		value, err := handle(q)
		if err != nil {
			return nil, err
		}
		enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
		projected, _ := enc.project(q.official.Output, value, 0)
		out, _ := projected.(map[string]any)
		return out, nil
	}
}
