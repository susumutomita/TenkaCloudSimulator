package batch

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/retention"
)

// gcp_batch_tasks holds what is left to run: the worker takes PENDING tasks of
// unfinished jobs, so accepted work survives a stop. retry counts the attempts
// that failed before the current one. An operation without an end is done when
// its job has ended or is gone.
const batchSchema = `CREATE TABLE IF NOT EXISTS gcp_batch_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, uid TEXT NOT NULL,
 priority INTEGER NOT NULL, state TEXT NOT NULL CHECK(state IN ('QUEUED','SCHEDULED','RUNNING','SUCCEEDED','FAILED','DELETION_IN_PROGRESS','CANCELLATION_IN_PROGRESS','CANCELLED')),
 spec TEXT NOT NULL, events TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL,
 started TEXT NOT NULL DEFAULT '', ended TEXT NOT NULL DEFAULT '', UNIQUE(project, location, id));
CREATE TABLE IF NOT EXISTS gcp_batch_tasks(
 job INTEGER NOT NULL REFERENCES gcp_batch_jobs(seq) ON DELETE CASCADE, task INTEGER NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('PENDING','RUNNING','SUCCEEDED','FAILED','UNEXECUTED')),
 retry INTEGER NOT NULL DEFAULT 0, events TEXT NOT NULL, PRIMARY KEY(job, task));
CREATE TABLE IF NOT EXISTS gcp_batch_operations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL UNIQUE,
 job INTEGER NOT NULL, target TEXT NOT NULL, verb TEXT NOT NULL CHECK(verb IN ('cancel','delete')),
 created TEXT NOT NULL, ended TEXT NOT NULL DEFAULT '')`

const (
	queued     = "QUEUED"
	scheduled  = "SCHEDULED"
	running    = "RUNNING" // of a job and of a task
	succeeded  = "SUCCEEDED"
	failed     = "FAILED"
	deleting   = "DELETION_IN_PROGRESS"
	cancelling = "CANCELLATION_IN_PROGRESS"
	cancelled  = "CANCELLED"
	pending    = "PENDING"
	unexecuted = "UNEXECUTED"

	maxOperations = 1000 // kept operations
	stampLayout   = "2006-01-02T15:04:05.000000Z"
)

// event is a StatusEvent.
type event struct {
	Type          string         `json:"type"`
	Description   string         `json:"description"`
	EventTime     string         `json:"eventTime"`
	TaskExecution *taskExecution `json:"taskExecution,omitempty"`
	TaskState     string         `json:"taskState,omitempty"`
}

type taskExecution struct {
	ExitCode int `json:"exitCode"`
}

type job struct {
	seq                              int64
	location, id, uid, state         string
	created, updated, started, ended string
	spec                             jobSpec
	events                           []event
}

type task struct {
	index, retry int
	state        string
	events       []event
}

const jobColumns = "seq, location, id, uid, state, spec, events, created, updated, started, ended"

type scanner interface{ Scan(...any) error }

func scanJob(row scanner) (job, error) {
	var j job
	var spec, events string
	err := row.Scan(&j.seq, &j.location, &j.id, &j.uid, &j.state, &spec, &events, &j.created, &j.updated, &j.started, &j.ended)
	if err != nil {
		return j, err
	}
	return j, errors.Join(json.Unmarshal([]byte(spec), &j.spec), json.Unmarshal([]byte(events), &j.events))
}

func scanTask(row scanner) (task, error) {
	var t task
	var events string
	if err := row.Scan(&t.index, &t.state, &t.retry, &events); err != nil {
		return t, err
	}
	return t, json.Unmarshal([]byte(events), &t.events)
}

// collect reads every row, so that the next statement of the transaction can run.
func collect[T any](rows *sql.Rows, err error, scan func(scanner) (T, error)) ([]T, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []T{}
	for rows.Next() {
		one, err := scan(rows)
		if err != nil {
			return nil, err
		}
		all = append(all, one)
	}
	return all, rows.Err()
}

func tasksOf(tx *sql.Tx, job int64, where string, values ...any) ([]task, error) {
	rows, err := tx.Query("SELECT task, state, retry, events FROM gcp_batch_tasks WHERE job=? AND "+where, append([]any{job}, values...)...)
	return collect(rows, err, scanTask)
}

func (e *Engine) transact(ctx context.Context, work func(*sql.Tx) error) error {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := work(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func exactlyOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, errors.New("a Batch record changed unexpectedly"))
	}
	return nil
}

func (e *Engine) stamp() string { return e.config.Now().UTC().Format(stampLayout) }

func uuid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func (e *Engine) location(location string) string {
	return "projects/" + e.config.Project + "/locations/" + location
}

func (e *Engine) name(j *job) string { return e.location(j.location) + "/jobs/" + j.id }

// setJob is the one way that a job changes its state: with an event that has
// the time of the change.
func (e *Engine) setJob(tx *sql.Tx, j *job, state string) error {
	now := e.stamp()
	j.events = append(j.events, event{Type: "STATUS_CHANGED", EventTime: now,
		Description: fmt.Sprintf("Job state is set from %s to %s for job %s.", j.state, state, e.name(j))})
	j.state, j.updated = state, now
	switch state {
	case running:
		j.started = now
	case succeeded, failed, cancelled:
		j.ended = now
	}
	events, err := json.Marshal(j.events)
	if err != nil {
		return err
	}
	return exactlyOne(tx.Exec("UPDATE gcp_batch_jobs SET state=?, events=?, updated=?, started=?, ended=? WHERE seq=?",
		j.state, string(events), j.updated, j.started, j.ended, j.seq))
}

// setTask is the one way that a task changes its state. exit is the exit code
// of a failed attempt.
func (e *Engine) setTask(tx *sql.Tx, j *job, t *task, state, why string, exit *taskExecution) error {
	t.events = append(t.events, event{Type: "STATUS_CHANGED", EventTime: e.stamp(), TaskState: state, TaskExecution: exit,
		Description: fmt.Sprintf("Task state is updated from %s to %s: %s.", t.state, state, why)})
	t.state = state
	events, err := json.Marshal(t.events)
	if err != nil {
		return err
	}
	return exactlyOne(tx.Exec("UPDATE gcp_batch_tasks SET state=?, retry=?, events=? WHERE job=? AND task=?", t.state, t.retry, string(events), j.seq, t.index))
}

// insertJob stores an accepted job with all of its tasks.
func (e *Engine) insertJob(tx *sql.Tx, location, id string, spec jobSpec) (job, error) {
	now := e.stamp()
	j := job{location: location, id: id, uid: "j-" + uuid(), state: queued, created: now, updated: now, spec: spec, events: []event{}}
	var stored, taken int
	if err := tx.QueryRow("SELECT count(*), coalesce(sum(location=? AND id=?), 0) FROM gcp_batch_jobs WHERE project=?", location, id, e.config.Project).Scan(&stored, &taken); err != nil {
		return j, err
	}
	if taken > 0 {
		return j, &apiError{409, "ALREADY_EXISTS", "Job " + e.name(&j) + " already exists."}
	}
	if stored >= maxJobs {
		return j, &apiError{429, "RESOURCE_EXHAUSTED", "The simulator stores at most 100 jobs. Delete a job first."}
	}
	document, err := json.Marshal(spec)
	if err != nil {
		return j, err
	}
	if err := tx.QueryRow("INSERT INTO gcp_batch_jobs(project, location, id, uid, priority, state, spec, events, created, updated) VALUES(?,?,?,?,?,?,?,'[]',?,?) RETURNING seq",
		e.config.Project, location, id, j.uid, int64(spec.Priority), j.state, string(document), now, now).Scan(&j.seq); err != nil {
		return j, err
	}
	for index := range int(spec.TaskGroups[0].TaskCount) {
		if err := exactlyOne(tx.Exec("INSERT INTO gcp_batch_tasks(job, task, state, events) VALUES(?,?,?,'[]')", j.seq, index, pending)); err != nil {
			return j, err
		}
	}
	return j, nil
}

func (e *Engine) loadJob(tx *sql.Tx, location, id string) (job, error) {
	j, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM gcp_batch_jobs WHERE project=? AND location=? AND id=?", e.config.Project, location, id))
	if errors.Is(err, sql.ErrNoRows) {
		return j, notFound(e.location(location) + "/jobs/" + id)
	}
	return j, err
}

// withdraw starts the cancellation or deletion of a job, which ends at once
// unless a task is running.
func (e *Engine) withdraw(tx *sql.Tx, j *job, verb string) (operation, error) {
	op := operation{location: j.location, id: "operation-" + uuid(), target: e.name(j), verb: verb, created: e.stamp()}
	state := cancelling
	switch {
	case verb == "delete":
		if state = deleting; j.state == deleting {
			return op, failedPrecondition("The job is already being deleted.")
		}
	case j.state != queued && j.state != scheduled && j.state != running:
		return op, failedPrecondition("Only a job that is QUEUED, SCHEDULED or RUNNING can be cancelled; this one is " + j.state + ".")
	}
	if err := e.setJob(tx, j, state); err != nil {
		return op, err
	}
	if err := exactlyOne(tx.Exec("INSERT INTO gcp_batch_operations(project, location, id, job, target, verb, created) VALUES(?,?,?,?,?,?,?)",
		e.config.Project, op.location, op.id, j.seq, op.target, op.verb, op.created)); err != nil {
		return op, err
	}
	if err := retention.Newest(tx, "gcp_batch_operations", e.config.Project, maxOperations, "ended<>''"); err != nil {
		return op, err
	}
	if err := e.settle(tx, j); err != nil {
		return op, err
	}
	return e.loadOperation(tx, op.location, op.id)
}

// settle ends or removes a job when none of its tasks has anything left to do.
// It is the only place where a job ends.
func (e *Engine) settle(tx *sql.Tx, j *job) error {
	all, err := tasksOf(tx, j.seq, "TRUE ORDER BY task")
	if err != nil {
		return err
	}
	has := map[string]bool{}
	for _, t := range all {
		has[t.state] = true
	}
	end := succeeded
	switch {
	case has[running]:
		return nil
	case j.state == deleting:
		end = ""
	case j.state == cancelling:
		end = cancelled
	case has[failed]:
		end = failed
	case has[pending]:
		return nil
	}
	if end == "" {
		err = exactlyOne(tx.Exec("DELETE FROM gcp_batch_jobs WHERE seq=?", j.seq))
	} else {
		for i := range all {
			if all[i].state == pending {
				if err := e.setTask(tx, j, &all[i], unexecuted, "the job ended before the task ran", nil); err != nil {
					return err
				}
			}
		}
		err = e.setJob(tx, j, end)
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE gcp_batch_operations SET ended=? WHERE job=? AND ended=''", e.stamp(), j.seq)
	return err
}

// operation is a long-running operation of a job.
type operation struct{ location, id, target, verb, created, ended string }

func (e *Engine) loadOperation(tx *sql.Tx, location, id string) (operation, error) {
	op := operation{location: location, id: id}
	err := tx.QueryRow("SELECT target, verb, created, ended FROM gcp_batch_operations WHERE project=? AND location=? AND id=?", e.config.Project, location, id).
		Scan(&op.target, &op.verb, &op.created, &op.ended)
	if errors.Is(err, sql.ErrNoRows) {
		return op, notFound(e.location(location) + "/operations/" + id)
	}
	return op, err
}

func (e *Engine) operationResource(op operation) map[string]any {
	metadata := map[string]any{"@type": "type.googleapis.com/google.cloud.batch.v1.OperationMetadata",
		"createTime": op.created, "target": op.target, "verb": op.verb, "apiVersion": "v1"}
	reply := map[string]any{"name": e.location(op.location) + "/operations/" + op.id, "metadata": metadata, "done": op.ended != ""}
	if op.ended != "" {
		metadata["endTime"] = op.ended
		reply["response"] = map[string]any{"@type": map[string]string{
			"cancel": "type.googleapis.com/google.cloud.batch.v1.CancelJobResponse", "delete": "type.googleapis.com/google.protobuf.Empty"}[op.verb]}
	}
	return reply
}

// jobResource is the Job that the API returns.
type jobResource struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
	jobSpec
	Status     jobStatus `json:"status"`
	CreateTime string    `json:"createTime"`
	UpdateTime string    `json:"updateTime"`
}

type jobStatus struct {
	State        string                     `json:"state"`
	StatusEvents []event                    `json:"statusEvents,omitempty"`
	TaskGroups   map[string]taskGroupStatus `json:"taskGroups"`
	RunDuration  string                     `json:"runDuration,omitempty"`
}

type taskGroupStatus struct {
	Counts map[string]integer `json:"counts"`
}

func (e *Engine) jobResource(tx *sql.Tx, j job) (jobResource, error) {
	counts := map[string]integer{}
	all, err := tasksOf(tx, j.seq, "TRUE")
	for _, t := range all {
		counts[t.state]++
	}
	j.spec.TaskGroups[0].Name = e.name(&j) + "/taskGroups/" + groupID
	return jobResource{Name: e.name(&j), UID: j.uid, jobSpec: j.spec, CreateTime: j.created, UpdateTime: j.updated,
		Status: jobStatus{State: j.state, StatusEvents: j.events, RunDuration: e.runDuration(j), TaskGroups: map[string]taskGroupStatus{groupID: {counts}}}}, err
}

// runDuration is the time that the job has spent in the state RUNNING.
func (e *Engine) runDuration(j job) string {
	if j.started == "" {
		return ""
	}
	end := j.ended
	if end == "" {
		end = e.stamp()
	}
	from, errFrom := time.Parse(stampLayout, j.started)
	to, errTo := time.Parse(stampLayout, end)
	if errFrom != nil || errTo != nil {
		return ""
	}
	return strconv.FormatFloat(max(to.Sub(from), 0).Seconds(), 'f', -1, 64) + "s"
}

func (e *Engine) taskResource(j *job, t task) map[string]any {
	return map[string]any{"name": e.name(j) + "/taskGroups/" + groupID + "/tasks/" + strconv.Itoa(t.index),
		"status": map[string]any{"state": t.state, "statusEvents": t.events}}
}
