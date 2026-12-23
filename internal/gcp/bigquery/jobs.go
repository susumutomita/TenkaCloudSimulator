package bigquery

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxJobs = 50      // stored jobs of the project; the oldest is removed first
	maxScan = 8 << 20 // stored rows that one query reads
	// The server ends a reply after 30 seconds, which must cover both.
	turnLimit  = 10 * time.Second
	queryLimit = 10 * time.Second
)

var errStopping = &apiError{503, "backendError", "The simulator is stopping. The query has no job."}

// job is a finished query job. The simulator runs a query before it replies,
// so there is no stored job in another state.
type job struct {
	seq           int64
	id, location  string
	Query         string             `json:"query"`
	Default       *tablePath         `json:"defaultDataset,omitempty"`
	Labels        map[string]*string `json:"labels,omitempty"`
	Created       int64              `json:"created"`
	Ended         int64              `json:"ended"`
	Error         *jobError          `json:"error,omitempty"`
	Tables        []tablePath        `json:"tables,omitempty"`
	Schema        []field            `json:"schema,omitempty"`
	Bytes         int64              `json:"bytes"`
	dryRun        bool
	cells         [][]*string // the result as it is stored
	storedResults string
}

type jobError struct {
	Status  int    `json:"status"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type tablePath struct {
	Project string `json:"projectId"`
	Dataset string `json:"datasetId"`
	Table   string `json:"tableId,omitempty"`
}

var jobID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
var dialect = regexp.MustCompile(`(?i)^\s*#(standard|legacy)SQL[ \t]*(\r?\n|$)`)

// readStatement reads the members that jobs.insert and jobs.query share.
func (j *job) readStatement(given map[string]json.RawMessage) error {
	if err := errors.Join(decode(given, "query", &j.Query), decode(given, "useQueryCache", new(bool))); err != nil {
		return err
	}
	if strings.TrimSpace(j.Query) == "" {
		return &apiError{400, "required", "Required parameter is missing: query"}
	}
	var legacy *bool
	if err := decode(given, "useLegacySql", &legacy); err != nil {
		return err
	}
	prefix := dialect.FindStringSubmatch(j.Query)
	standard := prefix != nil && strings.EqualFold(prefix[1], "standard")
	if legacy != nil && *legacy || prefix != nil && !standard || legacy == nil && !standard {
		return invalid("The simulator does not run legacy SQL, which is the default of the API: set useLegacySql to false or begin the query with #standardSQL.")
	}
	raw, ok := given["defaultDataset"]
	if !ok {
		return nil
	}
	inner, err := members(raw, "defaultDataset", "projectId datasetId", "")
	if err != nil {
		return err
	}
	j.Default = &tablePath{}
	if err := errors.Join(decode(inner, "projectId", &j.Default.Project), decode(inner, "datasetId", &j.Default.Dataset)); err != nil {
		return err
	}
	if j.Default.Dataset == "" {
		return &apiError{400, "required", "Required parameter is missing: defaultDataset.datasetId"}
	}
	return nil
}

// readCount reads a number that is not negative, which JSON may hold as text.
func readCount(given map[string]json.RawMessage, name string, absent int64) (int64, error) {
	if given[name] == nil {
		return absent, nil
	}
	var number json.Number
	if err := decode(given, name, &number); err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(number.String(), 10, 64)
	if err != nil || n < 0 {
		return 0, invalid("Invalid value for " + name + ".")
	}
	return n, nil
}

func (e *Engine) insertJob(q *request) (object, error) {
	given, err := members(q.body, "job", "configuration jobReference", "kind etag id selfLink status statistics user_email principal_subject jobCreationReason")
	if err != nil {
		return nil, err
	}
	if given["configuration"] == nil {
		return nil, &apiError{400, "required", "Required parameter is missing: configuration"}
	}
	configuration, err := members(given["configuration"], "configuration", "query labels dryRun", "jobType")
	if err != nil {
		return nil, err
	}
	if configuration["query"] == nil {
		return nil, &apiError{400, "required", "Required parameter is missing: configuration.query"}
	}
	query, err := members(configuration["query"], "configuration.query", "query defaultDataset useLegacySql useQueryCache priority", "")
	if err != nil {
		return nil, err
	}
	j, priority := &job{}, "INTERACTIVE"
	if err := errors.Join(j.readStatement(query), decode(query, "priority", &priority), decode(configuration, "labels", &j.Labels), decode(configuration, "dryRun", &j.dryRun)); err != nil {
		return nil, err
	}
	if priority != "INTERACTIVE" {
		return nil, invalid("The simulator runs only queries with INTERACTIVE priority.")
	}
	if raw := given["jobReference"]; raw != nil {
		reference, err := members(raw, "jobReference", "projectId jobId location", "")
		if err != nil {
			return nil, err
		}
		var project *string
		if err := errors.Join(decode(reference, "projectId", &project), decode(reference, "jobId", &j.id), decode(reference, "location", &j.location)); err != nil {
			return nil, err
		}
		if project != nil && *project != e.config.Project {
			return nil, invalid("jobReference.projectId does not match the path of the request.")
		}
		if j.id != "" && !validID(jobID, j.id) {
			return nil, invalid("Invalid job ID: it has at most 1,024 letters, digits, underscores and dashes.")
		}
	}
	if err := e.run(q.ctx, j); err != nil {
		return nil, err
	}
	return e.jobResource(j, true), nil
}

func (e *Engine) queryJob(q *request) (object, error) {
	given, err := members(q.body, "request", "query defaultDataset useLegacySql useQueryCache labels dryRun location maxResults formatOptions timeoutMs requestId kind jobCreationMode", "")
	if err != nil {
		return nil, err
	}
	j, p, mode := &job{}, &page{entries: []any{}}, ""
	if err := errors.Join(j.readStatement(given), decode(given, "labels", &j.Labels), decode(given, "dryRun", &j.dryRun), decode(given, "location", &j.location),
		decode(given, "requestId", new(string)), decode(given, "jobCreationMode", &mode)); err != nil {
		return nil, err
	}
	if !slices.Contains([]string{"", "JOB_CREATION_MODE_UNSPECIFIED", "JOB_CREATION_REQUIRED", "JOB_CREATION_OPTIONAL"}, mode) {
		return nil, invalid("Invalid value for jobCreationMode.")
	}
	if p.size, err = readCount(given, "maxResults", maxResultRows); err != nil {
		return nil, err
	}
	if _, err := readCount(given, "timeoutMs", 0); err != nil {
		return nil, err
	}
	if raw := given["formatOptions"]; raw != nil {
		options, err := members(raw, "formatOptions", "useInt64Timestamp", "")
		if err != nil {
			return nil, err
		}
		if err := decode(options, "useInt64Timestamp", &p.int64Times); err != nil {
			return nil, err
		}
	}
	if err := e.run(q.ctx, j); err != nil {
		return nil, err
	}
	reply, err := e.results(j, p)
	if err != nil {
		return nil, err
	}
	reply["kind"], reply["location"] = "bigquery#queryResponse", j.location
	reply["creationTime"], reply["startTime"], reply["endTime"] = decimal(j.Created), decimal(j.Created), decimal(j.Ended)
	return reply, nil
}

// run executes the query of a new job and stores the job, unless it is a dry
// run. A refused query is a job that failed; an error is returned only when
// there is no job.
func (e *Engine) run(ctx context.Context, j *job) error {
	err := checkLabels(j.Labels)
	if err == nil && j.location != "" {
		j.location, err = e.place(j.location)
	}
	if err != nil {
		return err
	}
	// A query ends without a job when its caller goes or the process stops.
	running, end := context.WithCancelCause(ctx)
	defer end(nil)
	defer context.AfterFunc(e.config.Stop, func() { end(errStopping) })()
	// Queries run one at a time, which bounds the memory that they use.
	wait := time.NewTimer(e.wait)
	defer wait.Stop()
	select {
	case e.turn <- struct{}{}:
		defer func() { <-e.turn }()
	case <-wait.C:
		return &apiError{503, "backendError", "The simulator runs one query at a time, and this one had no turn within 10 seconds. It has no job. Try again."}
	case <-running.Done():
		return context.Cause(running)
	}
	j.Created = e.now()
	limited, cancel := context.WithTimeout(running, queryLimit)
	defer cancel()
	err = e.query(limited, j)
	if running.Err() != nil {
		return context.Cause(running)
	}
	var refusal *apiError
	if err != nil && limited.Err() == context.DeadlineExceeded {
		refusal = &apiError{400, "timeout", "Job timed out: the simulator stops a query after 10 seconds."}
	} else if err != nil && !errors.As(err, &refusal) {
		return err
	}
	if j.location == "" {
		j.location = "US"
	}
	j.Ended = max(e.now(), j.Created)
	if refusal != nil {
		j.Error = &jobError{refusal.status, refusal.reason, refusal.message}
	}
	if j.dryRun {
		if refusal != nil {
			return refusal
		}
		return nil
	}
	return e.storeJob(ctx, j)
}

func (e *Engine) query(ctx context.Context, j *job) error {
	s, err := parse(j.Query)
	if err != nil {
		return err
	}
	tables, err := e.snapshot(ctx, j, s)
	if err != nil {
		return err
	}
	p, err := analyze(j.Query, s, tables)
	if err != nil {
		return err
	}
	bytes := int64(0)
	for i, t := range tables {
		if slices.Contains(tables[:i], t) {
			continue
		}
		size, err := t.decodeRows()
		if err != nil {
			return err
		}
		bytes += size
	}
	if !j.dryRun {
		rows, err := p.execute(ctx)
		if err != nil {
			return err
		}
		j.cells = make([][]*string, len(rows))
		for i, row := range rows {
			j.cells[i] = make([]*string, len(row))
			for column, v := range row {
				if v.kind != nullKind {
					text := v.text()
					j.cells[i][column] = &text
				}
			}
		}
	}
	j.Schema, j.Bytes = p.schema, bytes
	return nil
}

// snapshot reads the tables of the FROM clause in one short transaction. The
// query runs after it, without one.
func (e *Engine) snapshot(ctx context.Context, j *job, s *statement) ([]*table, error) {
	var tables []*table
	err := e.transact(ctx, func(tx *sql.Tx) error {
		read, scanned := map[int64]*table{}, int64(0)
		for _, from := range s.from {
			path := tablePath{Project: e.config.Project}
			if j.Default != nil {
				path.Dataset = j.Default.Dataset
				if j.Default.Project != "" {
					path.Project = j.Default.Project
				}
			}
			switch parts := from.path; len(parts) {
			case 1:
				path.Table = parts[0]
				if path.Dataset == "" {
					return queryError(j.Query, from.pos, "Table %s must be qualified with a dataset (e.g. dataset.table)", clip(path.Table))
				}
			case 2:
				path = tablePath{e.config.Project, parts[0], parts[1]}
			default:
				path = tablePath{parts[0], parts[1], parts[2]}
			}
			if path.Project != e.config.Project {
				return &apiError{403, "accessDenied", "Access Denied: Table " + clip(path.Project+":"+path.Dataset+"."+path.Table) + ": User does not have bigquery.tables.getData permission, or perhaps the table does not exist."}
			}
			dataset, err := e.loadDataset(tx, path.Dataset)
			if j.location == "" && err == nil {
				j.location = dataset.location
			}
			var missing *apiError
			if errors.As(err, &missing) || err == nil && dataset.location != j.location {
				return notFound(e.datasetName(path.Dataset) + " was not found in location " + cmp.Or(j.location, "US"))
			} else if err != nil {
				return err
			}
			r, err := e.loadTable(tx, path.Dataset, path.Table)
			if errors.As(err, &missing) {
				return notFound(e.tableName(path.Dataset, path.Table) + " was not found in location " + j.location)
			} else if err != nil {
				return err
			}
			if read[r.seq] == nil {
				if scanned += r.stored; scanned > maxScan {
					return exceeded("the tables of the query hold more than 8 MiB, the limit of the simulator.")
				}
				raw, err := readRaw(tx, r)
				if err != nil {
					return err
				}
				read[r.seq] = &table{fields: r.Fields, raw: raw}
				j.Tables = append(j.Tables, path)
			}
			tables = append(tables, read[r.seq])
		}
		return nil
	})
	return tables, err
}

func readRaw(tx *sql.Tx, r *record) ([]string, error) {
	rows, err := tx.Query("SELECT cells FROM gcp_bigquery_rows WHERE table_seq=? ORDER BY seq", r.seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	raw := make([]string, 0, r.rows)
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		raw = append(raw, text)
	}
	return raw, rows.Err()
}

func (e *Engine) storeJob(ctx context.Context, j *job) error {
	if j.id == "" {
		j.id = "job_" + rand.Text()
	}
	body, err := json.Marshal(j)
	if err != nil {
		return err
	}
	results, err := json.Marshal(j.cells)
	if err != nil {
		return err
	}
	return e.transact(ctx, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_bigquery_jobs WHERE project=? AND location=? AND id=?)", e.config.Project, j.location, j.id).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return duplicate(e.jobName(j.location, j.id))
		}
		stored, err := tx.Exec("INSERT INTO gcp_bigquery_jobs(project, location, id, body, rows) VALUES(?,?,?,?,?)", e.config.Project, j.location, j.id, string(body), string(results))
		if err != nil {
			return err
		}
		if j.seq, err = stored.LastInsertId(); err != nil {
			return err
		}
		_, err = tx.Exec("DELETE FROM gcp_bigquery_jobs WHERE project=? AND seq NOT IN (SELECT seq FROM gcp_bigquery_jobs WHERE project=? ORDER BY seq DESC LIMIT ?)", e.config.Project, e.config.Project, maxJobs)
		return err
	})
}

func (e *Engine) jobName(location, id string) string {
	return "Job " + e.config.Project + ":" + location + "." + id
}

func (e *Engine) jobReference(j *job) object {
	reference := object{"projectId": e.config.Project, "location": j.location}
	if !j.dryRun {
		reference["jobId"] = j.id
	}
	return reference
}

// jobResource shows a job; without full, as jobs.list does by default.
func (e *Engine) jobResource(j *job, full bool) object {
	query := object{"cacheHit": false}
	statistics := object{"creationTime": decimal(j.Created), "startTime": decimal(j.Created), "endTime": decimal(j.Ended), "query": query}
	status := object{"state": "DONE"}
	if len(j.Tables) > 0 {
		references := make([]any, len(j.Tables))
		for i, t := range j.Tables {
			references[i] = e.tableReference(t.Dataset, t.Table)
		}
		query["referencedTables"] = references
	}
	if j.Error == nil {
		query["statementType"] = "SELECT"
		statistics["totalBytesProcessed"], query["totalBytesProcessed"] = decimal(j.Bytes), decimal(j.Bytes)
	} else {
		status["errorResult"] = j.Error.object()
		status["errors"] = []any{j.Error.object()}
	}
	reply := object{"kind": "bigquery#job", "jobReference": e.jobReference(j), "statistics": statistics}
	if !j.dryRun {
		reply["id"] = e.config.Project + ":" + j.location + "." + j.id
	} else {
		query["schema"] = object{"fields": j.Schema}
	}
	if !full {
		return reply
	}
	settings := object{"query": j.Query, "useLegacySql": false, "priority": "INTERACTIVE"}
	if j.Default != nil {
		settings["defaultDataset"] = e.datasetReference(j.Default.Dataset)
		if j.Default.Project != "" {
			settings["defaultDataset"].(object)["projectId"] = j.Default.Project
		}
	}
	configuration := object{"jobType": "QUERY", "query": settings}
	if len(j.Labels) > 0 {
		configuration["labels"] = j.Labels
	}
	if j.dryRun {
		configuration["dryRun"] = true
	}
	reply["configuration"], reply["status"] = configuration, status
	return reply
}

func (e *jobError) object() object {
	reply := object{"reason": e.Reason, "message": e.Message}
	if e.Reason == "invalidQuery" {
		reply["location"] = "query"
	}
	return reply
}

// results shows a page of the result of a job. A failed job has none: the
// request fails as the job did.
func (e *Engine) results(j *job, p *page) (object, error) {
	if j.Error != nil {
		return nil, &apiError{j.Error.Status, j.Error.Reason, j.Error.Message}
	}
	p.fields, p.list, p.size = j.Schema, "results/"+decimal(j.seq), min(p.size, maxResultRows)
	for at := p.start; at < int64(len(j.cells)) && !p.full(); at++ {
		if err := p.add(j.cells[at]); err != nil {
			return nil, err
		}
	}
	reply := object{"jobComplete": true, "cacheHit": false, "jobReference": e.jobReference(j), "schema": object{"fields": j.Schema}, "totalBytesProcessed": decimal(j.Bytes)}
	if !j.dryRun {
		p.show(reply, int64(len(j.cells)))
	}
	return reply, nil
}

func scanJob(row scanner) (*job, error) {
	j, body := &job{}, ""
	if err := row.Scan(&j.seq, &j.location, &j.id, &body, &j.storedResults); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(body), j); err != nil {
		return nil, err
	}
	for i := range j.Schema {
		j.Schema[i].kind, _ = kindOf(j.Schema[i].Type)
	}
	return j, nil
}

// findJob finds the job in the path. Without a location, BigQuery looks only
// in the multi-regions US and EU.
func (e *Engine) findJob(q *request, results string) (*job, error) {
	places := []string{"US", "EU"}
	if location := q.query.Get("location"); location != "" {
		known, err := e.place(location)
		if err != nil {
			return nil, err
		}
		places = []string{known, known}
	}
	var j *job
	err := e.transact(q.ctx, func(tx *sql.Tx) (err error) {
		j, err = scanJob(tx.QueryRow("SELECT seq, location, id, body, "+results+" FROM gcp_bigquery_jobs WHERE project=? AND id=? AND location IN (?,?) ORDER BY location DESC LIMIT 1", e.config.Project, q.ids[0], places[0], places[1]))
		if errors.Is(err, sql.ErrNoRows) {
			return notFound(e.jobName(places[0], q.ids[0]))
		}
		return err
	})
	return j, err
}

func (e *Engine) getJob(q *request) (object, error) {
	// The official Python client asks for projection=full, which the reply is.
	if projection := q.query.Get("projection"); projection != "" && projection != "full" {
		return nil, invalid("Invalid value for projection: it must be full.")
	}
	j, err := e.findJob(q, "''")
	if err != nil {
		return nil, err
	}
	return e.jobResource(j, true), nil
}

func (e *Engine) queryResults(q *request) (object, error) {
	if _, err := q.number("timeoutMs", 0); err != nil {
		return nil, err
	}
	j, err := e.findJob(q, "rows")
	if err != nil {
		return nil, err
	}
	p, err := q.readPage("results/"+decimal(j.seq), j.Schema)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(j.storedResults), &j.cells); err != nil {
		return nil, err
	}
	reply, err := e.results(j, p)
	if err != nil {
		return nil, err
	}
	reply["kind"] = "bigquery#getQueryResultsResponse"
	return reply, nil
}

func (e *Engine) listJobs(q *request) (object, error) {
	if _, err := q.flag("allUsers"); err != nil { // The owner is the only user.
		return nil, err
	}
	projection, state := q.query.Get("projection"), q.query.Get("stateFilter")
	if !slices.Contains([]string{"", "minimal", "full"}, projection) || !slices.Contains([]string{"", "done", "pending", "running"}, state) {
		return nil, invalid("projection must be minimal or full, and stateFilter done, pending or running.")
	}
	size, err := q.number("maxResults", defaultPage)
	if err != nil {
		return nil, err
	}
	after, err := q.after("jobs")
	if err != nil {
		return nil, err
	}
	reply, jobs, last := object{"kind": "bigquery#jobList"}, []any{}, int64(0)
	if size == 0 || state == "pending" || state == "running" {
		return reply, nil // Every stored job is done.
	}
	err = e.transact(q.ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT seq, location, id, body, '' FROM gcp_bigquery_jobs WHERE project=? AND (?='' OR seq<CAST(? AS INTEGER)) ORDER BY seq DESC", e.config.Project, after, after)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			j, err := scanJob(rows)
			if err != nil {
				return err
			}
			if int64(len(jobs)) == size {
				reply["nextPageToken"] = pageToken("jobs", decimal(last))
				return nil
			}
			one := e.jobResource(j, projection == "full")
			if one["state"] = "DONE"; j.Error != nil {
				one["errorResult"] = j.Error.object()
			}
			jobs, last = append(jobs, one), j.seq
		}
		return rows.Err()
	})
	if len(jobs) > 0 {
		reply["jobs"] = jobs
	}
	return reply, err
}
