package catalog

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// AWS Entity Resolution matching jobs, GetMatchId and BatchDeleteUniqueId.
//
// StartMatchingJob runs the whole job inside the request: it reads every
// input source's AWS Glue table (a CSV table whose data lives in the local S3
// store), with the workflow role's S3 access, stores the records in the
// workflow's record store, regroups every record of the workflow and writes
// one CSV object of results under the output path. The job is SUCCEEDED or
// FAILED when StartMatchingJob returns; a failed job leaves the records and
// the S3 store as they were, by a savepoint.

const erJobSQL = `
CREATE TABLE IF NOT EXISTS aws_er_jobs(
	job_id TEXT PRIMARY KEY,
	workflow TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	seq INTEGER NOT NULL, document TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_er_jobs_by_workflow ON aws_er_jobs(workflow, seq);
`

// Simulator limits of a job, not AWS quotas.
const (
	erJobsKept        = 100     // jobs a workflow keeps; the oldest is removed first
	erJobObjects      = 100     // objects read per input source
	erJobObjectBytes  = 1 << 20 // bytes per input object
	erJobPageDefault  = 25      // ListMatchingJobs default page size (the model's maximum)
	erUniqueIDLength  = 38      // documented: a rule-based Unique ID has at most 38 characters
	erJobOutputObject = "part-00000.csv"
)

var erUniqueIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// EntityResolutionObjectRequest is one S3 access made for a matching job with
// the workflow's role: List returns the exact key and its descendants, a read
// returns the object, and Write stores Data under Key.
type EntityResolutionObjectRequest struct {
	Region, Role, Bucket, Key string
	List, Write               bool
	Data                      []byte
	Max                       int
}

// ListPrefix bounds a Glue location to its folder. An empty key covers the bucket.
func (r EntityResolutionObjectRequest) ListPrefix() string {
	if r.Key == "" || strings.HasSuffix(r.Key, "/") {
		return r.Key
	}
	return r.Key + "/"
}

// EntityResolutionObjectResult is the answer of one S3 access.
type EntityResolutionObjectResult struct {
	Data []byte
	Keys []string
}

// EntityResolutionObjectError is a failure the job reports as FAILED (a
// missing role, bucket or object, denied access, a refused write). Any other
// error is a fault of the store.
type EntityResolutionObjectError struct{ Message string }

func (e *EntityResolutionObjectError) Error() string { return e.Message }

func erJobFailure(format string, args ...any) error {
	return &EntityResolutionObjectError{Message: fmt.Sprintf(format, args...)}
}

func (q *request) erWorkflowARN() (string, string) {
	name := erText(q.input["workflowName"])
	return q.formatARN(q.b.spec.resource("matchingWorkflow"), name, name, nil), name
}

func erMissingWorkflow(name string) error {
	return &fault{kind: "notfound", message: fmt.Sprintf("The matching workflow %s does not exist.", name)}
}

// erWorkflow reads the workflow the request names, in the Region.
func (q *request) erWorkflow(db querier, arn, name string) (row, error) {
	workflow, err := findARN(db, erModel, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && workflow.Region != q.region {
		return row{}, erMissingWorkflow(name)
	}
	return workflow, err
}

func (q *request) erProject(out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("invalid entity resolution output")
	}
	return value.(map[string]any), nil
}

func erRules(document map[string]any) []map[string]any {
	techniques, _ := document["resolutionTechniques"].(map[string]any)
	props, _ := techniques["ruleBasedProperties"].(map[string]any)
	return erList(props["rules"])
}

// erRegroup assigns every record of a workflow, in submission order, to the
// group of the records it shares all matching keys of a rule with. Groups are
// the connected components of that relation: a record that matches records
// of several groups joins them. A component keeps the stored match ID of its
// earliest record unless an earlier component already took it; otherwise the
// ID derives from that record. A record's rule is the first rule under which
// it matches an earlier record; the earliest record of a group has none.
func erRegroup(workflow string, sources []erSource, rules []map[string]any, records []erRecord) []erRecord {
	parent := make([]int, len(records))
	for i := range parent {
		parent[i] = i
	}
	var root func(int) int
	root = func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	rule := make([]string, len(records))
	seen := make([]map[string]int, len(rules))
	for r := range rules {
		seen[r] = map[string]int{}
	}
	for i, record := range records {
		index := slices.IndexFunc(sources, func(s erSource) bool { return s.arn == record.source })
		for r, definition := range rules {
			if index < 0 {
				break
			}
			keys, _ := definition["matchingKeys"].([]any)
			values := make([]string, 0, len(keys))
			usable := true
			for _, key := range keys {
				value, ok := erKeyValue(sources[index], record.attrs, erText(key))
				values = append(values, value)
				usable = usable && ok
			}
			if !usable {
				continue
			}
			// The joined values cannot collide: each value is length-prefixed.
			var joined strings.Builder
			for _, value := range values {
				fmt.Fprintf(&joined, "%d:%s|", len(value), value)
			}
			if earlier, ok := seen[r][joined.String()]; ok {
				if rule[i] == "" {
					rule[i] = erText(definition["ruleName"])
				}
				parent[root(i)] = root(earlier)
				continue
			}
			seen[r][joined.String()] = i
		}
	}
	// Records are in submission order, so the first member met is the earliest.
	ids, used := map[int]string{}, map[string]bool{}
	out := make([]erRecord, len(records))
	for i, record := range records {
		top := root(i)
		id, ok := ids[top]
		if !ok {
			id = record.matchID
			if id == "" || used[id] {
				id = erUnusedMatchID(workflow, record.source, record.id, used)
			}
			ids[top], used[id] = id, true
		}
		record.matchID = id
		record.rule = rule[i]
		if top == i {
			record.rule = ""
		}
		out[i] = record
	}
	return out
}

// erStoreGroups writes the group and rule of every record whose assignment
// changed, and returns the records whose match ID changed.
func erStoreGroups(ctx context.Context, tx *sql.Tx, workflow string, before, after []erRecord) ([]erRecord, error) {
	var moved []erRecord
	for i := range after {
		if before[i].matchID == after[i].matchID && before[i].rule == after[i].rule {
			continue
		}
		if before[i].matchID != after[i].matchID && before[i].matchID != "" {
			moved = append(moved, after[i])
		}
		if err := exactlyOne(tx.ExecContext(ctx, "UPDATE aws_er_records SET match_id=?, match_rule=? WHERE workflow=? AND source=? AND unique_id=?",
			after[i].matchID, after[i].rule, workflow, after[i].source, after[i].id)); err != nil {
			return nil, err
		}
	}
	return moved, nil
}

func erNewJobID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// erS3Path splits an s3://bucket/prefix path.
func erS3Path(path string) (string, string, bool) {
	rest, ok := strings.CutPrefix(path, "s3://")
	if !ok {
		return "", "", false
	}
	bucket, key, _ := strings.Cut(rest, "/")
	return bucket, key, bucket != ""
}

// erTable is the readable part of an input source's Glue table.
type erTable struct {
	bucket, prefix string
	columns        []string
	separator      rune
	header         bool
}

// erCSVSerDes are the Glue serialization libraries whose data is delimited text.
var erCSVSerDes = []string{"org.apache.hadoop.hive.serde2.lazy.LazySimpleSerDe", "org.apache.hadoop.hive.serde2.OpenCSVSerde"}

// erReadTable resolves an input source ARN to a CSV Glue table of the
// workflow's Region. Anything the simulator cannot read fails the job.
func (q *request) erReadTable(db querier, arn string) (erTable, error) {
	table, err := findARN(db, "glue", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && table.Region != q.region {
		return erTable{}, erJobFailure("The AWS Glue table %s does not exist in %s.", arn, q.region)
	}
	if err != nil {
		return erTable{}, err
	}
	if keys, _ := table.Document["PartitionKeys"].([]any); len(keys) > 0 {
		return erTable{}, erJobFailure("The AWS Glue table %s is partitioned; the simulator reads unpartitioned CSV tables only.", arn)
	}
	descriptor, _ := table.Document["StorageDescriptor"].(map[string]any)
	serde, _ := descriptor["SerdeInfo"].(map[string]any)
	library := erText(serde["SerializationLibrary"])
	if !slices.Contains(erCSVSerDes, library) {
		return erTable{}, erJobFailure("The AWS Glue table %s uses the SerDe %q; the simulator reads CSV tables (LazySimpleSerDe or OpenCSVSerde) only.", arn, library)
	}
	out := erTable{separator: ','}
	params, _ := serde["Parameters"].(map[string]any)
	for _, member := range []string{"field.delim", "separatorChar"} {
		if text := erText(params[member]); text != "" {
			r, size := utf8.DecodeRuneInString(text)
			if size != len(text) || r == '"' || r == '\r' || r == '\n' || r == utf8.RuneError {
				return erTable{}, erJobFailure("The AWS Glue table %s has the separator %q; one character other than a quote or a line break is required.", arn, text)
			}
			out.separator = r
		}
	}
	parameters, _ := table.Document["Parameters"].(map[string]any)
	switch erText(parameters["skip.header.line.count"]) {
	case "", "0":
	case "1":
		out.header = true
	default:
		return erTable{}, erJobFailure("The AWS Glue table %s skips %q header lines; the simulator reads tables with no header line or one.", arn, erText(parameters["skip.header.line.count"]))
	}
	for _, column := range erList(descriptor["Columns"]) {
		out.columns = append(out.columns, strings.ToLower(erText(column["Name"])))
	}
	if len(out.columns) == 0 {
		return erTable{}, erJobFailure("The AWS Glue table %s has no columns.", arn)
	}
	var ok bool
	if out.bucket, out.prefix, ok = erS3Path(erText(descriptor["Location"])); !ok {
		return erTable{}, erJobFailure("The AWS Glue table %s has no s3:// location.", arn)
	}
	return out, nil
}

// erJobRun is the work of one job.
type erJobRun struct {
	q         *request
	tx        *sql.Tx
	workflow  row
	role      string
	inputs    int64
	skipped   int64
	processed []erRecord
}

func (r *erJobRun) object(req EntityResolutionObjectRequest) (EntityResolutionObjectResult, error) {
	hook := r.q.e.cfg.EntityResolutionObject
	if hook == nil {
		return EntityResolutionObjectResult{}, erJobFailure("This simulator has no local S3 store bound for Entity Resolution jobs.")
	}
	req.Region, req.Role = r.q.region, r.role
	return hook(r.q.ctx, r.tx, req)
}

// readSource reads the rows of one input source as records keyed by the
// schema mapping's field names. A row without a valid unique ID, or with a
// unique ID already read from the same table, is not processed.
func (r *erJobRun) readSource(source erSource, remaining int) ([]erRecord, error) {
	table, err := r.q.erReadTable(r.tx, source.arn)
	if err != nil {
		return nil, err
	}
	column := map[string]int{}
	for i, name := range table.columns {
		column[name] = i
	}
	unique := ""
	for _, field := range source.fields {
		if _, ok := column[strings.ToLower(field.name)]; !ok {
			return nil, erJobFailure("The field %s of the schema mapping %s is not a column of the AWS Glue table %s.", field.name, source.schema, source.arn)
		}
		if field.kind == "UNIQUE_ID" {
			if unique != "" {
				return nil, erJobFailure("The schema mapping %s has more than one UNIQUE_ID field.", source.schema)
			}
			unique = field.name
		}
	}
	if unique == "" {
		return nil, erJobFailure("The schema mapping %s has no UNIQUE_ID field; every input row needs a unique ID.", source.schema)
	}
	listed, err := r.object(EntityResolutionObjectRequest{Bucket: table.bucket, Key: table.prefix, List: true, Max: erJobObjects})
	if err != nil {
		return nil, err
	}
	if len(listed.Keys) > 1 && slices.Contains(listed.Keys, table.prefix) {
		return nil, erJobFailure("The location of %s identifies both an object and a folder. Add a trailing slash to select the folder.", source.arn)
	}
	if len(listed.Keys) > erJobObjects {
		return nil, erJobFailure("The location of %s holds more than %d objects; the simulator reads at most %d per input source.", source.arn, erJobObjects, erJobObjects)
	}
	var out []erRecord
	seen := map[string]bool{}
	for _, key := range listed.Keys {
		data, err := r.object(EntityResolutionObjectRequest{Bucket: table.bucket, Key: key, Max: erJobObjectBytes})
		if err != nil {
			return nil, err
		}
		reader := csv.NewReader(bytes.NewReader(data.Data))
		reader.Comma = table.separator
		reader.FieldsPerRecord = len(table.columns)
		first := true
		for {
			cells, err := reader.Read()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, erJobFailure("The object s3://%s/%s is not CSV with %d columns: %v", table.bucket, key, len(table.columns), err)
			}
			if first && table.header {
				first = false
				continue
			}
			first = false
			r.inputs++
			attrs := map[string]string{}
			for _, field := range source.fields {
				cell := cells[column[strings.ToLower(field.name)]]
				if !utf8.ValidString(cell) || strings.ContainsRune(cell, 0) {
					return nil, erJobFailure("The object s3://%s/%s holds a value that is not valid text.", table.bucket, key)
				}
				attrs[field.name] = cell
			}
			id := attrs[unique]
			if len(id) > erUniqueIDLength || !erUniqueIDPattern.MatchString(id) || seen[id] {
				r.skipped++
				continue
			}
			if len(out) >= remaining {
				return nil, erJobFailure("The job would hold more than %d records in the workflow, the simulator's limit.", erMaxRecords)
			}
			seen[id] = true
			out = append(out, erRecord{source: source.arn, id: id, attrs: attrs})
		}
	}
	return out, nil
}

// run reads, stores, regroups and writes. An *EntityResolutionObjectError is
// the job's failure; the caller rolls the savepoint back.
func (r *erJobRun) run(jobID string) (map[string]any, error) {
	ctx, tx, arn := r.q.ctx, r.tx, r.workflow.ARN
	sources, err := erSources(tx, r.q.region, r.workflow.Document)
	var missing *fault
	if errors.As(err, &missing) {
		return nil, erJobFailure("%s", missing.message)
	} else if err != nil {
		return nil, err
	}
	outputs := erList(r.workflow.Document["outputSourceConfig"])
	output := map[string]any{}
	if len(outputs) > 0 {
		output = outputs[0]
	}
	bucket, prefix, ok := erS3Path(erText(output["outputS3Path"]))
	if !ok {
		return nil, erJobFailure("The output path %q is not an s3:// path.", erText(output["outputS3Path"]))
	}
	for _, attribute := range erList(output["output"]) {
		if hashed, _ := attribute["hashed"].(bool); hashed {
			return nil, erJobFailure("The output attribute %s is hashed; the simulator does not reproduce the service's hashing.", erText(attribute["name"]))
		}
	}
	var read []erRecord
	for _, source := range sources {
		records, err := r.readSource(source, erMaxRecords-len(read))
		if err != nil {
			return nil, err
		}
		read = append(read, records...)
	}
	stored, err := erRecords(tx, arn)
	if err != nil {
		return nil, err
	}
	position := map[[2]string]int{}
	for i, record := range stored {
		position[[2]string{record.source, record.id}] = i
	}
	next := int64(1)
	if len(stored) > 0 {
		next = stored[len(stored)-1].seq + 1
	}
	for _, record := range read {
		raw, err := json.Marshal(record.attrs)
		if err != nil {
			return nil, err
		}
		if i, ok := position[[2]string{record.source, record.id}]; ok {
			// A record read again keeps its place and takes the table's values.
			stored[i].attrs = record.attrs
			if err := exactlyOne(tx.ExecContext(ctx, "UPDATE aws_er_records SET attrs=? WHERE workflow=? AND source=? AND unique_id=?", string(raw), arn, record.source, record.id)); err != nil {
				return nil, err
			}
			continue
		}
		if len(stored) >= erMaxRecords {
			return nil, erJobFailure("The job would hold more than %d records in the workflow, the simulator's limit.", erMaxRecords)
		}
		record.seq = next
		next++
		if err := exactlyOne(tx.ExecContext(ctx, "INSERT INTO aws_er_records(workflow,source,unique_id,seq,attrs,match_id,match_rule) VALUES(?,?,?,?,?,'','')",
			arn, record.source, record.id, record.seq, string(raw))); err != nil {
			return nil, err
		}
		position[[2]string{record.source, record.id}] = len(stored)
		stored = append(stored, record)
	}
	grouped := erRegroup(arn, sources, erRules(r.workflow.Document), stored)
	if _, err := erStoreGroups(ctx, tx, arn, stored, grouped); err != nil {
		return nil, err
	}
	// The results hold the records this job read, in submission order.
	names := []string{}
	for _, attribute := range erList(output["output"]) {
		names = append(names, erText(attribute["name"]))
	}
	normalize, _ := output["applyNormalization"].(bool)
	var body bytes.Buffer
	writer := csv.NewWriter(&body)
	if err := writer.Write(append(slices.Clone(names), "InputSourceARN", "RecordId", "MatchID", "MatchRule")); err != nil {
		return nil, err
	}
	matchIDs := map[string]bool{}
	for _, record := range grouped {
		if _, ok := position[[2]string{record.source, record.id}]; !ok || !erReadBy(read, record) {
			continue
		}
		index := slices.IndexFunc(sources, func(s erSource) bool { return s.arn == record.source })
		line := make([]string, 0, len(names)+4)
		for _, name := range names {
			value := record.attrs[name]
			if field, ok := sources[index].fields[name]; ok && normalize {
				value = erNormalize(field, value)
			}
			line = append(line, value)
		}
		if err := writer.Write(append(line, record.source, record.id, record.matchID, record.rule)); err != nil {
			return nil, err
		}
		matchIDs[record.matchID] = true
		r.processed = append(r.processed, record)
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return nil, err
	}
	key := jobID + "/success/" + erJobOutputObject
	if prefix = strings.TrimSuffix(prefix, "/"); prefix != "" {
		key = prefix + "/" + key
	}
	if _, err := r.object(EntityResolutionObjectRequest{Bucket: bucket, Key: key, Write: true, Data: body.Bytes()}); err != nil {
		return nil, err
	}
	return map[string]any{"inputRecords": r.inputs, "totalRecordsProcessed": int64(len(r.processed)),
		"recordsNotProcessed": r.skipped, "deleteRecordsProcessed": int64(0), "matchIDs": int64(len(matchIDs))}, nil
}

func erReadBy(read []erRecord, record erRecord) bool {
	return slices.ContainsFunc(read, func(r erRecord) bool { return r.source == record.source && r.id == record.id })
}

// erStartMatchingJob runs one matching job to completion.
func erStartMatchingJob(q *request) (map[string]any, error) {
	arn, name := q.erWorkflowARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	// Older workflows predate delegation checks. Authorize outside the write
	// transaction, then verify the role again before using the workflow.
	current, err := q.erWorkflow(q.e.store.db, arn, name)
	if err != nil {
		return nil, err
	}
	role := erText(current.Document["roleArn"])
	if err := q.authorizeAction("iam:PassRole", role); err != nil {
		return nil, err
	}
	jobID, err := erNewJobID()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		workflow, err := q.erWorkflow(tx, arn, name)
		if err != nil {
			return err
		}
		techniques, _ := workflow.Document["resolutionTechniques"].(map[string]any)
		props, _ := techniques["ruleBasedProperties"].(map[string]any)
		if erText(props["matchPurpose"]) == "INDEXING" {
			return erRefuse("The workflow indexes records without generating IDs; the simulator runs matching jobs for IDENTIFIER_GENERATION only.")
		}
		if erText(workflow.Document["roleArn"]) != role {
			return erRefuse("The workflow role changed. Retry the matching job.")
		}
		// Only the newest jobs are kept; the oldest go first.
		if _, err := tx.ExecContext(q.ctx, `DELETE FROM aws_er_jobs WHERE workflow=? AND job_id NOT IN
			(SELECT job_id FROM aws_er_jobs WHERE workflow=? ORDER BY seq DESC LIMIT ?)`, arn, arn, erJobsKept-1); err != nil {
			return err
		}
		now := q.now().UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano)
		outputs := erList(workflow.Document["outputSourceConfig"])
		config := map[string]any{"roleArn": erText(workflow.Document["roleArn"])}
		if len(outputs) > 0 {
			config["outputS3Path"] = outputs[0]["outputS3Path"]
			if kms, ok := outputs[0]["KMSArn"]; ok {
				config["KMSArn"] = kms
			}
		}
		job := map[string]any{"jobId": jobID, "status": "SUCCEEDED", "startTime": now, "endTime": now, "outputSourceConfig": []any{config}}
		if _, err := tx.ExecContext(q.ctx, "SAVEPOINT er_job"); err != nil {
			return err
		}
		run := &erJobRun{q: q, tx: tx, workflow: workflow, role: erText(workflow.Document["roleArn"])}
		metrics, err := run.run(jobID)
		var failed *EntityResolutionObjectError
		switch {
		case errors.As(err, &failed):
			if _, err := tx.ExecContext(q.ctx, "ROLLBACK TO er_job"); err != nil {
				return err
			}
			job["status"], job["errorDetails"] = "FAILED", map[string]any{"errorMessage": failed.Message}
			job["metrics"] = map[string]any{"inputRecords": int64(0), "totalRecordsProcessed": int64(0), "recordsNotProcessed": int64(0), "deleteRecordsProcessed": int64(0), "matchIDs": int64(0)}
		case err != nil:
			return err
		default:
			job["metrics"] = metrics
		}
		if _, err := tx.ExecContext(q.ctx, "RELEASE er_job"); err != nil {
			return err
		}
		document, err := json.Marshal(job)
		if err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_er_jobs(job_id,workflow,seq,document) VALUES(?,?,?,?)", jobID, arn, seq, string(document)))
	})
	if err != nil {
		return nil, err
	}
	return q.erProject(map[string]any{"jobId": jobID})
}

func erJobDocument(raw string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var job map[string]any
	if err := decoder.Decode(&job); err != nil || job == nil {
		return nil, errors.New("stored entity resolution job is corrupt")
	}
	return job, nil
}

// erGetMatchingJob reads one job of the workflow with one query.
func erGetMatchingJob(q *request) (map[string]any, error) {
	arn, name := q.erWorkflowARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	jobID := erText(q.input["jobId"])
	var raw string
	err := q.e.store.db.QueryRowContext(q.ctx, `SELECT j.document FROM aws_er_jobs j JOIN aws_catalog_resources w ON w.arn=j.workflow
		WHERE j.workflow=? AND j.job_id=? AND w.service=? AND w.region=?`, arn, jobID, erModel, q.region).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := q.erWorkflow(q.e.store.db, arn, name); err != nil {
			return nil, err
		}
		return nil, &fault{kind: "notfound", message: fmt.Sprintf("The matching job %s does not exist in the workflow %s.", jobID, name)}
	}
	if err != nil {
		return nil, err
	}
	job, err := erJobDocument(raw)
	if err != nil {
		return nil, err
	}
	return q.erProject(job)
}

// erListMatchingJobs pages the jobs of a workflow, newest first.
func erListMatchingJobs(q *request) (map[string]any, error) {
	arn, name := q.erWorkflowARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	limit := int64(erJobPageDefault)
	if value, ok := q.input["maxResults"].(int64); ok {
		limit = value
	}
	before := int64(1) << 62
	if token, ok := q.input["nextToken"].(string); ok {
		after, valid := pageAfter(token, q.op.Name, q.region, arn)
		if !valid {
			return nil, erRefuse("The nextToken is not a token of this list.")
		}
		before = after
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := q.erWorkflow(tx, arn, name); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT seq, document FROM aws_er_jobs WHERE workflow=? AND seq<? ORDER BY seq DESC LIMIT ?", arn, before, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs := []any{}
	out := map[string]any{}
	for rows.Next() {
		var seq int64
		var raw string
		if err := rows.Scan(&seq, &raw); err != nil {
			return nil, err
		}
		if int64(len(jobs)) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, arn, before)
			break
		}
		job, err := erJobDocument(raw)
		if err != nil {
			return nil, err
		}
		summary := map[string]any{}
		for _, member := range []string{"jobId", "status", "startTime", "endTime"} {
			if value, ok := job[member]; ok {
				summary[member] = value
			}
		}
		jobs = append(jobs, summary)
		before = seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["jobs"] = jobs
	return q.erProject(out)
}

// erProbe reads the matching key values of a GetMatchId record. A key takes
// the value of the field that an input schema mapping names for it; two
// fields that name one key with different values are ambiguous.
func erProbe(sources []erSource, record map[string]string, normalize bool, key string) (string, bool, error) {
	value, found, from := "", false, ""
	for _, source := range sources {
		field, ok, err := erKeyField(source.fields, key)
		if err != nil {
			return "", false, err
		}
		given, present := record[field.name]
		if !ok || !present {
			continue
		}
		if normalize {
			given = erNormalize(field, given)
		}
		if found && given != value {
			return "", false, erRefuse("The fields %s and %s both name the matching key %q with different values.", from, field.name, key)
		}
		value, found, from = given, true, field.name
	}
	return value, found && value != "", nil
}

// erGetMatchID looks a record up in the workflow's records without storing it.
func erGetMatchID(q *request) (map[string]any, error) {
	arn, name := q.erWorkflowARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	record := map[string]string{}
	given, _ := q.input["record"].(map[string]any)
	for key, value := range given {
		record[key] = erText(value)
	}
	normalize, _ := q.input["applyNormalization"].(bool)
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	workflow, err := q.erWorkflow(tx, arn, name)
	if err != nil {
		return nil, err
	}
	sources, err := erSources(tx, q.region, workflow.Document)
	if err != nil {
		return nil, err
	}
	for key := range record {
		if !slices.ContainsFunc(sources, func(s erSource) bool { _, ok := s.fields[key]; return ok }) {
			return nil, erRefuse("The attribute %q is not a field of an input schema mapping of the workflow.", key)
		}
	}
	stored, err := erRecords(tx, arn)
	if err != nil {
		return nil, err
	}
	first := map[string]int64{}
	for _, r := range stored {
		if _, ok := first[r.matchID]; !ok {
			first[r.matchID] = r.seq
		}
	}
	out := map[string]any{}
	best := int64(-1)
	for _, rule := range erRules(workflow.Document) {
		keys, _ := rule["matchingKeys"].([]any)
		values := make([]string, 0, len(keys))
		usable := true
		for _, key := range keys {
			value, ok, err := erProbe(sources, record, normalize, erText(key))
			if err != nil {
				return nil, err
			}
			values = append(values, value)
			usable = usable && ok
		}
		if !usable {
			continue
		}
		for _, other := range stored {
			if !erAgrees(sources, other, keys, values) {
				continue
			}
			if _, ok := out["matchRule"]; !ok {
				out["matchRule"] = erText(rule["ruleName"])
			}
			// The record would join every group it matches; the group holding
			// the earliest record of them survives, as GenerateMatchId merges.
			if best < 0 || first[other.matchID] < best {
				best, out["matchId"] = first[other.matchID], other.matchID
			}
		}
	}
	return q.erProject(out)
}

// erBatchDeleteUniqueID removes records from a workflow and regroups the rest.
func erBatchDeleteUniqueID(q *request) (map[string]any, error) {
	arn, name := q.erWorkflowARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	source := erText(q.input["inputSource"])
	ids, _ := q.input["uniqueIds"].([]any)
	deleted, failures, disconnected := []any{}, []any{}, []any{}
	err := q.commit(func(tx *sql.Tx) error {
		workflow, err := q.erWorkflow(tx, arn, name)
		if err != nil {
			return err
		}
		sources, err := erSources(tx, q.region, workflow.Document)
		if err != nil {
			return err
		}
		if source != "" && !slices.ContainsFunc(sources, func(s erSource) bool { return s.arn == source }) {
			return erRefuse("The input source %s is not an input source of the workflow.", source)
		}
		stored, err := erRecords(tx, arn)
		if err != nil {
			return err
		}
		gone := map[int]bool{}
		for _, item := range ids {
			id := erText(item)
			hit := false
			for i, r := range stored {
				if r.id == id && (source == "" || r.source == source) && !gone[i] {
					gone[i], hit = true, true
				}
			}
			if hit {
				deleted = append(deleted, map[string]any{"uniqueId": id})
			} else if !slices.ContainsFunc(deleted, func(d any) bool { return d.(map[string]any)["uniqueId"] == id }) {
				failures = append(failures, map[string]any{"uniqueId": id, "errorType": "VALIDATION_ERROR"})
			}
		}
		var kept []erRecord
		for i, r := range stored {
			if !gone[i] {
				kept = append(kept, r)
				continue
			}
			if err := exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_er_records WHERE workflow=? AND source=? AND unique_id=?", arn, r.source, r.id)); err != nil {
				return err
			}
		}
		moved, err := erStoreGroups(q.ctx, tx, arn, kept, erRegroup(arn, sources, erRules(workflow.Document), kept))
		if err != nil {
			return err
		}
		for _, r := range moved {
			disconnected = append(disconnected, r.id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.erProject(map[string]any{"status": "COMPLETED", "deleted": deleted, "errors": failures, "disconnectedUniqueIds": disconnected})
}

// erBatchDeleteCheck refuses unique IDs the header cannot carry.
func erBatchDeleteCheck(input map[string]any) error {
	ids, _ := input["uniqueIds"].([]any)
	if len(ids) == 0 {
		return erRefuse("uniqueIds needs at least one unique ID.")
	}
	for _, id := range ids {
		if text := erText(id); text == "" || len(text) > 780 || strings.IndexFunc(text, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return erRefuse("Each unique ID is 1 to 780 printable characters.")
		}
	}
	return nil
}
