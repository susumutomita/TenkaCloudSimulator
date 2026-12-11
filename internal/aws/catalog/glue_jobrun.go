package catalog

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// glueJobRunSchema keeps the runs of one job definition. A run belongs to the
// job row it was started on (its ARN and creation sequence), so a job that is
// deleted and created again starts with no history. The trigger removes the
// runs in the same transaction that deletes the job.
const glueJobRunSchema = `CREATE TABLE IF NOT EXISTS glue_job_runs(
 run_id TEXT PRIMARY KEY, region TEXT NOT NULL, job_arn TEXT NOT NULL, job_seq INTEGER NOT NULL,
 seq INTEGER NOT NULL UNIQUE, started_ms INTEGER NOT NULL, document TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS glue_job_runs_job ON glue_job_runs(job_arn, job_seq, seq);
CREATE TRIGGER IF NOT EXISTS glue_job_runs_cleanup AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='glue' AND OLD.kind='job'
 BEGIN DELETE FROM glue_job_runs WHERE job_arn=OLD.arn AND job_seq=OLD.seq; END;`

// Limits that are simulator choices, not Glue quotas, except where noted.
const (
	glueRunHistory      = 365 * 24 * time.Hour // documented: job run history is accessible for 365 days
	glueRunsPerJob      = 1000
	glueRunInputBytes   = 1 << 20
	glueRunMaxRows      = 10000
	glueRunMaxColumns   = 50
	glueRunDefaultPage  = 200 // GetJobRuns MaxResults is 1..200 in the model; the default is a simulator choice
	glueRunMaxTimeout   = 10080
	glueRunIDBytes      = 32
	glueRunSeparatorSet = "comma, ctrla, pipe, semicolon, tab"
)

// GlueObjectRequest is one S3 access made on behalf of a job run with the
// job's own role. The hook reads when Data is nil and Write is false.
type GlueObjectRequest struct {
	Region, Role, Bucket, Key string
	Write                     bool
	Data                      []byte
	Max                       int
}

// GlueObjectError is a failure the job run reports as FAILED (missing
// object, access denied, untrusted role). Any other error is an internal fault.
type GlueObjectError struct{ Message string }

func (e *GlueObjectError) Error() string { return e.Message }

type glueColumn struct{ from, to, fromType, toType string }

type glueTransform struct {
	srcBucket, srcKey string
	separator         rune
	columns           []glueColumn
	dstBucket, dstKey string // dstKey is the prefix until the run ID is known
}

var glueSeparators = map[string]rune{"comma": ',', "ctrla": 1, "pipe": '|', "semicolon": ';', "tab": '\t'}

// glueCasts lists the lossless conversions of ApplyMapping the simulator runs.
var glueCasts = map[[2]string]bool{
	{"string", "string"}: true, {"int", "int"}: true, {"long", "long"}: true,
	{"int", "long"}: true, {"int", "string"}: true, {"long", "string"}: true,
}

func glueRefuse(format string, args ...any) error {
	return Failure("InvalidInputException", fmt.Sprintf(format, args...))
}

// glueRunInput refuses StartJobRun members the simulator would ignore.
func glueRunInput(input map[string]any) error {
	for member, value := range input {
		switch member {
		case "JobName", "WorkerType", "NumberOfWorkers":
		case "Timeout":
			if n, ok := value.(int64); ok && n > glueRunMaxTimeout {
				return glueRefuse("Timeout must be at most %d minutes (7 days).", glueRunMaxTimeout)
			}
		case "ExecutionClass":
		case "JobRunQueuingEnabled":
			if value != false {
				return glueRefuse("Job run queuing is not supported by the simulator.")
			}
		default:
			return glueRefuse("%s is not supported by StartJobRun in the simulator: the run is a bounded visual transformation that reads no run arguments, retries nothing and allocates no capacity.", member)
		}
	}
	return nil
}

func glueObject(value any) (map[string]any, bool) {
	m, ok := value.(map[string]any)
	return m, ok
}

// glueOnly refuses any member of a node that the simulator does not execute.
func glueOnly(kind string, node map[string]any, allowed ...string) error {
	for member := range node {
		ok := false
		for _, a := range allowed {
			ok = ok || member == a
		}
		if !ok {
			return glueRefuse("%s.%s is not supported by the simulator.", kind, member)
		}
	}
	return nil
}

func glueText(node map[string]any, member string) string {
	text, _ := node[member].(string)
	return text
}

func glueSingle(kind string, node map[string]any, member string) (string, error) {
	list, _ := node[member].([]any)
	if len(list) != 1 {
		return "", glueRefuse("%s.%s must hold exactly one entry.", kind, member)
	}
	text, ok := list[0].(string)
	if !ok || text == "" {
		return "", glueRefuse("%s.%s must hold a non-empty string.", kind, member)
	}
	return text, nil
}

func glueS3URI(text string, directory bool) (bucket, key string, err error) {
	rest, ok := strings.CutPrefix(text, "s3://")
	bucket, key, found := strings.Cut(rest, "/")
	if !ok || !found || bucket == "" || (!directory && (key == "" || strings.HasSuffix(key, "/"))) {
		if directory {
			return "", "", glueRefuse("%q is not an s3://bucket/prefix path.", text)
		}
		return "", "", glueRefuse("%q is not an s3://bucket/key path of one object.", text)
	}
	if strings.ContainsAny(key, "*?[") || strings.Contains(key, "//") {
		return "", "", glueRefuse("%q must be literal: wildcards and empty path segments are not supported.", text)
	}
	return bucket, key, nil
}

// gluePlan turns the stored job definition into the one transformation the
// simulator runs: S3 CSV source, ApplyMapping, S3 CSV target, as a visual job.
func gluePlan(job map[string]any) (*glueTransform, error) {
	if job["JobMode"] != "VISUAL" {
		return nil, glueRefuse("Only jobs created with JobMode VISUAL can be run: a script job would need a Spark or Python engine the simulator does not have.")
	}
	if command, _ := glueObject(job["Command"]); command["Name"] != "glueetl" {
		return nil, glueRefuse("Only jobs with command name glueetl can be run.")
	}
	for _, member := range []string{"Connections", "SecurityConfiguration", "NonOverridableArguments", "NotificationProperty"} {
		if _, ok := job[member]; ok {
			return nil, glueRefuse("Job member %s is not supported when running a job in the simulator.", member)
		}
	}
	nodes, _ := glueObject(job["CodeGenConfigurationNodes"])
	if len(nodes) != 3 {
		return nil, glueRefuse("A runnable job has exactly three CodeGenConfigurationNodes: S3CsvSource, ApplyMapping and S3DirectTarget.")
	}
	byKind := map[string]map[string]any{}
	for id, raw := range nodes {
		wrapper, ok := glueObject(raw)
		if !ok || len(wrapper) != 1 {
			return nil, glueRefuse("Node %s must hold exactly one node member.", id)
		}
		for kind, body := range wrapper {
			node, ok := glueObject(body)
			if !ok || (kind != "S3CsvSource" && kind != "ApplyMapping" && kind != "S3DirectTarget") {
				return nil, glueRefuse("Node member %s is not supported by the simulator; only S3CsvSource, ApplyMapping and S3DirectTarget run.", kind)
			}
			if byKind[kind] != nil {
				return nil, glueRefuse("Node member %s appears twice.", kind)
			}
			byKind[kind] = node
		}
	}
	source, mapping, target := byKind["S3CsvSource"], byKind["ApplyMapping"], byKind["S3DirectTarget"]
	if source == nil || mapping == nil || target == nil {
		return nil, glueRefuse("A runnable job has one S3CsvSource, one ApplyMapping and one S3DirectTarget.")
	}
	t := &glueTransform{separator: ','}
	if err := glueOnly("S3CsvSource", source, "Name", "Paths", "Separator", "QuoteChar", "WithHeader"); err != nil {
		return nil, err
	}
	if sourceName := glueText(source, "Name"); sourceName == "" || glueText(mapping, "Name") == "" || glueText(target, "Name") == "" || sourceName == glueText(mapping, "Name") || sourceName == glueText(target, "Name") || glueText(mapping, "Name") == glueText(target, "Name") {
		return nil, glueRefuse("The three nodes need distinct non-empty names.")
	}
	path, err := glueSingle("S3CsvSource", source, "Paths")
	if err != nil {
		return nil, err
	}
	if t.srcBucket, t.srcKey, err = glueS3URI(path, false); err != nil {
		return nil, err
	}
	if name, ok := source["Separator"].(string); ok {
		r, known := glueSeparators[name]
		if !known {
			return nil, glueRefuse("Separator must be one of: %s.", glueRunSeparatorSet)
		}
		t.separator = r
	}
	if source["QuoteChar"] != "quote" {
		return nil, glueRefuse("Only QuoteChar quote is supported by the simulator.")
	}
	if source["WithHeader"] != true {
		return nil, glueRefuse("S3CsvSource.WithHeader must be true: the simulator maps columns by header name.")
	}
	if err := glueOnly("ApplyMapping", mapping, "Name", "Inputs", "Mapping"); err != nil {
		return nil, err
	}
	if input, err := glueSingle("ApplyMapping", mapping, "Inputs"); err != nil || input != glueText(source, "Name") {
		return nil, glueRefuse("ApplyMapping.Inputs must name the S3CsvSource node.")
	}
	seen := map[string]bool{}
	targets := map[string]bool{}
	list, _ := mapping["Mapping"].([]any)
	if len(list) == 0 || len(list) > glueRunMaxColumns {
		return nil, glueRefuse("ApplyMapping.Mapping must hold 1 to %d entries.", glueRunMaxColumns)
	}
	for _, raw := range list {
		m, ok := glueObject(raw)
		if !ok {
			return nil, glueRefuse("Mapping entries must be objects.")
		}
		if err := glueOnly("Mapping", m, "FromPath", "FromType", "ToKey", "ToType", "Dropped"); err != nil {
			return nil, err
		}
		from, err := glueSingle("Mapping", m, "FromPath")
		if err != nil {
			return nil, err
		}
		if seen[from] {
			return nil, glueRefuse("Column %q is mapped twice.", from)
		}
		seen[from] = true
		if dropped, _ := m["Dropped"].(bool); dropped {
			continue
		}
		c := glueColumn{from: from, to: glueText(m, "ToKey"), fromType: glueText(m, "FromType"), toType: glueText(m, "ToType")}
		if c.to == "" || targets[c.to] || !glueCasts[[2]string{c.fromType, c.toType}] {
			return nil, glueRefuse("Mapping %q needs a unique ToKey and one of the supported lossless conversions: string to string, int to int or long or string, long to long or string.", from)
		}
		targets[c.to] = true
		t.columns = append(t.columns, c)
	}
	if len(t.columns) == 0 {
		return nil, glueRefuse("ApplyMapping keeps no column.")
	}
	if err := glueOnly("S3DirectTarget", target, "Name", "Inputs", "Path", "Format"); err != nil {
		return nil, err
	}
	if input, err := glueSingle("S3DirectTarget", target, "Inputs"); err != nil || input != glueText(mapping, "Name") {
		return nil, glueRefuse("S3DirectTarget.Inputs must name the ApplyMapping node.")
	}
	if target["Format"] != "csv" {
		return nil, glueRefuse("S3DirectTarget.Format must be csv.")
	}
	if t.dstBucket, t.dstKey, err = glueS3URI(glueText(target, "Path"), true); err != nil {
		return nil, err
	}
	if t.dstKey != "" && !strings.HasSuffix(t.dstKey, "/") {
		t.dstKey += "/"
	}
	return t, nil
}

// glueRun reads the source, applies the mapping and returns the CSV bytes. A
// data problem is a *GlueObjectError, which fails the run and writes nothing.
func (t *glueTransform) run(data []byte) ([]byte, error) {
	if !utf8.Valid(data) {
		return nil, &GlueObjectError{"The CSV source is not valid UTF-8."}
	}
	reader := csv.NewReader(bytes.NewReader(data))
	reader.Comma = t.separator
	reader.FieldsPerRecord = -1
	header, err := reader.Read()
	if err != nil {
		return nil, &GlueObjectError{"The CSV source has no header row."}
	}
	index := map[string]int{}
	for i, name := range header {
		if _, dup := index[name]; dup {
			return nil, &GlueObjectError{fmt.Sprintf("The CSV header repeats column %q.", name)}
		}
		index[name] = i
	}
	positions := make([]int, len(t.columns))
	names := make([]string, len(t.columns))
	for i, c := range t.columns {
		at, ok := index[c.from]
		if !ok {
			return nil, &GlueObjectError{fmt.Sprintf("Column %q is not in the CSV header.", c.from)}
		}
		positions[i], names[i] = at, c.to
	}
	var out bytes.Buffer
	writer := csv.NewWriter(&out)
	if err := writer.Write(names); err != nil {
		return nil, err
	}
	for row := 1; ; row++ {
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, &GlueObjectError{fmt.Sprintf("The CSV source is malformed at row %d.", row)}
		}
		if row > glueRunMaxRows {
			return nil, &GlueObjectError{fmt.Sprintf("The CSV source has more than %d data rows.", glueRunMaxRows)}
		}
		if len(record) != len(header) {
			return nil, &GlueObjectError{fmt.Sprintf("Row %d has %d fields but the header has %d.", row, len(record), len(header))}
		}
		cells := make([]string, len(t.columns))
		for i, c := range t.columns {
			cell := record[positions[i]]
			if strings.ContainsAny(cell, "\r\n") {
				return nil, &GlueObjectError{fmt.Sprintf("Row %d column %q holds a line break; multiline records are not supported.", row, c.from)}
			}
			value, err := glueConvert(cell, c.fromType)
			if err != nil {
				return nil, &GlueObjectError{fmt.Sprintf("Row %d column %q: %v", row, c.from, err)}
			}
			cells[i] = value
		}
		if err := writer.Write(cells); err != nil {
			return nil, err
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// glueConvert parses a cell as the declared source type and prints it again.
// An empty cell is a null and stays empty.
func glueConvert(cell, kind string) (string, error) {
	if cell == "" || kind == "string" {
		return cell, nil
	}
	bits := 32
	if kind == "long" {
		bits = 64
	}
	n, err := strconv.ParseInt(cell, 10, bits)
	if err != nil {
		return "", fmt.Errorf("%q is not a valid %s.", cell, kind)
	}
	return strconv.FormatInt(n, 10), nil
}

// gluePassRole requires iam:PassRole on the role a job is created or updated
// with, as AWS requires of Glue users (Glue developer guide, "Attach a policy
// to users or groups that access AWS Glue"). It runs before any write and
// outside the store transaction.
func (q *request) gluePassRole() error {
	role := dataText(q.input["Role"])
	if q.op.Name == "UpdateJob" {
		update, _ := q.input["JobUpdate"].(map[string]any)
		role = dataText(update["Role"])
	}
	if role == "" {
		return nil
	}
	if !strings.HasPrefix(role, "arn:") {
		role = "arn:aws:iam::" + q.e.cfg.Account + ":role/" + role
	}
	return q.authorizeAction("iam:PassRole", role)
}

func glueNewRunID() (string, error) {
	raw := make([]byte, glueRunIDBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return "jr_" + hex.EncodeToString(raw), nil
}

func (q *request) glueJobARN(name string) string {
	return "arn:aws:glue:" + q.arnRegion() + ":" + q.e.cfg.Account + ":job/" + name
}

// glueJob loads the stored job of this Region, or fails with the modeled
// EntityNotFoundException. Authorization has already happened.
func (q *request) glueJobRow(reader querier, name string) (row, error) {
	r, err := findARN(reader, "glue", q.glueJobARN(name))
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != "job" || r.Region != q.region) {
		return row{}, &fault{kind: "notfound", code: "EntityNotFoundException", message: "Job " + name + " was not found."}
	}
	return r, err
}

func (q *request) glueProject(value map[string]any) (map[string]any, error) {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("invalid Glue job run output")
	}
	return out.(map[string]any), nil
}

func glueStartJobRun(q *request) (map[string]any, error) {
	name := dataText(q.input["JobName"])
	if err := q.authorize(q.glueJobARN(name)); err != nil {
		return nil, err
	}
	var runID string
	err := q.commit(func(tx *sql.Tx) error {
		job, err := q.glueJobRow(tx, name)
		if err != nil {
			return err
		}
		plan, err := gluePlan(job.Document)
		if err != nil {
			return err
		}
		now := q.now()
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM glue_job_runs WHERE job_arn=? AND started_ms<?", job.ARN, now.Add(-glueRunHistory).UnixMilli()); err != nil {
			return err
		}
		var held int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM glue_job_runs WHERE job_arn=? AND job_seq=?", job.ARN, job.Seq).Scan(&held); err != nil {
			return err
		}
		if held >= glueRunsPerJob {
			return &fault{kind: "limit", code: "ResourceNumberLimitExceededException", message: fmt.Sprintf("A job keeps at most %d runs in the simulator; delete the job to clear its history.", glueRunsPerJob)}
		}
		if runID, err = glueNewRunID(); err != nil {
			return err
		}
		failure, err := q.glueExecute(tx, job, plan, runID)
		if err != nil {
			return err
		}
		run := map[string]any{"Id": runID, "Attempt": int64(0), "JobName": name, "JobMode": "VISUAL",
			"StartedOn": now, "LastModifiedOn": now, "CompletedOn": now, "ExecutionTime": int64(0),
			"JobRunState": "SUCCEEDED", "ExecutionClass": "STANDARD", "Timeout": int64(2880)}
		if failure != "" {
			run["JobRunState"], run["ErrorMessage"] = "FAILED", failure
		}
		// A run reports the job's settings unless the request overrides them.
		// MaxCapacity and AllocatedCapacity are not combined with worker settings.
		members := []string{"Timeout", "ExecutionClass", "WorkerType", "NumberOfWorkers", "GlueVersion", "JobRunQueuingEnabled"}
		_, workers := q.input["WorkerType"]
		_, count := q.input["NumberOfWorkers"]
		if !workers && !count {
			members = append(members, "MaxCapacity", "AllocatedCapacity")
		}
		for _, member := range members {
			if value, ok := q.input[member]; ok {
				run[member] = value
			} else if value, ok := job.Document[member]; ok {
				run[member] = value
			}
		}
		document, err := json.Marshal(run)
		if err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO glue_job_runs(run_id,region,job_arn,job_seq,seq,started_ms,document) VALUES(?,?,?,?,?,?,?)",
			runID, q.region, job.ARN, job.Seq, seq, now.UnixMilli(), string(document)))
	})
	if err != nil {
		return nil, err
	}
	return q.glueProject(map[string]any{"JobRunId": runID})
}

// glueExecute performs the S3 reads and writes of one run with the job's
// role. A *GlueObjectError becomes the failure message of the run; the write
// is undone with a savepoint so a failed run leaves no object behind.
func (q *request) glueExecute(tx *sql.Tx, job row, plan *glueTransform, runID string) (string, error) {
	hook := q.e.cfg.GlueObject
	if hook == nil {
		return "", &fault{kind: "unsupported", code: "InvalidInputException", message: "This simulator has no local S3 store bound for Glue job runs."}
	}
	role := dataText(job.Document["Role"])
	input, err := hook(q.ctx, tx, GlueObjectRequest{Region: q.region, Role: role, Bucket: plan.srcBucket, Key: plan.srcKey, Max: glueRunInputBytes})
	if failed := (*GlueObjectError)(nil); errors.As(err, &failed) {
		return failed.Message, nil
	} else if err != nil {
		return "", err
	}
	output, err := plan.run(input)
	if failed := (*GlueObjectError)(nil); errors.As(err, &failed) {
		return failed.Message, nil
	} else if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(q.ctx, "SAVEPOINT glue_run_write"); err != nil {
		return "", err
	}
	_, err = hook(q.ctx, tx, GlueObjectRequest{Region: q.region, Role: role, Bucket: plan.dstBucket, Key: plan.dstKey + "run-" + runID + "-part-r-00000", Write: true, Data: output})
	if failed := (*GlueObjectError)(nil); errors.As(err, &failed) {
		if _, err := tx.ExecContext(q.ctx, "ROLLBACK TO glue_run_write"); err != nil {
			return "", err
		}
		_, err = tx.ExecContext(q.ctx, "RELEASE glue_run_write")
		return failed.Message, err
	} else if err != nil {
		return "", err
	}
	_, err = tx.ExecContext(q.ctx, "RELEASE glue_run_write")
	return "", err
}

type glueStoredRun struct {
	seq      int64
	started  int64
	document map[string]any
}

// glueRunOutput rebuilds the JobRun members; timestamps leave as time values
// so the protocol projection writes them as epoch seconds.
func glueRunOutput(r glueStoredRun) (map[string]any, error) {
	out := map[string]any{}
	for member, value := range r.document {
		out[member] = value
	}
	for _, member := range []string{"StartedOn", "LastModifiedOn", "CompletedOn"} {
		text, _ := out[member].(string)
		at, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			return nil, errors.New("invalid stored Glue job run time")
		}
		out[member] = at
	}
	return out, nil
}

func (q *request) glueLoadRuns(reader querier, job row, runID string, before int64, limit int) ([]glueStoredRun, error) {
	horizon := q.now().Add(-glueRunHistory).UnixMilli()
	query := "SELECT seq,started_ms,document FROM glue_job_runs WHERE job_arn=? AND job_seq=? AND started_ms>=?"
	args := []any{job.ARN, job.Seq, horizon}
	if runID != "" {
		query += " AND run_id=?"
		args = append(args, runID)
	}
	if before > 0 {
		query += " AND seq<?"
		args = append(args, before)
	}
	query += " ORDER BY seq DESC LIMIT ?"
	args = append(args, limit)
	rows, err := reader.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []glueStoredRun
	for rows.Next() {
		var r glueStoredRun
		var document string
		if err := rows.Scan(&r.seq, &r.started, &document); err != nil {
			return nil, err
		}
		decoder := json.NewDecoder(strings.NewReader(document))
		decoder.UseNumber()
		if err := decoder.Decode(&r.document); err != nil || r.document == nil {
			return nil, errors.New("invalid stored Glue job run")
		}
		runs = append(runs, r)
	}
	return runs, rows.Err()
}

func glueGetJobRun(q *request) (map[string]any, error) {
	name := dataText(q.input["JobName"])
	if err := q.authorize(q.glueJobARN(name)); err != nil {
		return nil, err
	}
	job, err := q.glueJobRow(q.readStore(), name)
	if err != nil {
		return nil, err
	}
	runs, err := q.glueLoadRuns(q.readStore(), job, dataText(q.input["RunId"]), 0, 1)
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return nil, &fault{kind: "notfound", code: "EntityNotFoundException", message: "Job run " + dataText(q.input["RunId"]) + " was not found."}
	}
	run, err := glueRunOutput(runs[0])
	if err != nil {
		return nil, err
	}
	return q.glueProject(map[string]any{"JobRun": run})
}

func glueGetJobRuns(q *request) (map[string]any, error) {
	name := dataText(q.input["JobName"])
	if err := q.authorize(q.glueJobARN(name)); err != nil {
		return nil, err
	}
	limit := glueRunDefaultPage
	if n, ok := q.input["MaxResults"].(int64); ok {
		if n < 1 || n > 200 {
			return nil, invalid("MaxResults must be between 1 and 200.")
		}
		limit = int(n)
	}
	job, err := q.glueJobRow(q.readStore(), name)
	if err != nil {
		return nil, err
	}
	scope := job.ARN + "\x00" + strconv.FormatInt(job.Seq, 10)
	var before int64
	if token, ok := q.input["NextToken"].(string); ok && token != "" {
		after, valid := pageAfter(token, "GetJobRuns", q.region, scope)
		if !valid || after < 1 {
			return nil, &fault{kind: "token", code: "InvalidInputException", message: "Invalid pagination token for this request."}
		}
		before = after
	}
	runs, err := q.glueLoadRuns(q.readStore(), job, "", before, limit+1)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if len(runs) > limit {
		runs = runs[:limit]
		out["NextToken"] = pageToken("GetJobRuns", q.region, scope, runs[limit-1].seq)
	}
	items := make([]any, 0, len(runs))
	for _, r := range runs {
		run, err := glueRunOutput(r)
		if err != nil {
			return nil, err
		}
		items = append(items, run)
	}
	out["JobRuns"] = items
	return q.glueProject(out)
}
