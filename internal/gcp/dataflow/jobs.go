package dataflow

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

// A job without an end is what is left to run, so accepted work survives a
// stop. attempts counts the runs that began.
const schema = `CREATE TABLE IF NOT EXISTS gcp_dataflow_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('QUEUED','RUNNING','DONE','FAILED','CANCELLING','CANCELLED')),
 created TEXT NOT NULL, updated TEXT NOT NULL, started TEXT NOT NULL DEFAULT '', ended TEXT NOT NULL DEFAULT '', attempts INTEGER NOT NULL DEFAULT 0,
 spec TEXT NOT NULL, messages TEXT NOT NULL DEFAULT '[]', metrics TEXT NOT NULL DEFAULT '[]', UNIQUE(project, location, id))`

const (
	queued     = "QUEUED"
	running    = "RUNNING"
	done       = "DONE"
	failed     = "FAILED"
	cancelling = "CANCELLING"
	cancelled  = "CANCELLED"

	stampLayout = "2006-01-02T15:04:05.000000Z"
)

// The levels of messages, from the least important.
var importances = []string{"JOB_MESSAGE_IMPORTANCE_UNKNOWN", "JOB_MESSAGE_DEBUG", "JOB_MESSAGE_DETAILED", "JOB_MESSAGE_BASIC", "JOB_MESSAGE_WARNING", "JOB_MESSAGE_ERROR"}

const (
	basic    = "JOB_MESSAGE_BASIC"
	warning  = "JOB_MESSAGE_WARNING"
	errorful = "JOB_MESSAGE_ERROR"
)

// message is a JobMessage.
type message struct {
	ID                string `json:"id"`
	Time              string `json:"time"`
	MessageText       string `json:"messageText"`
	MessageImportance string `json:"messageImportance"`
}

// metric is a MetricUpdate.
type metric struct {
	Name struct {
		Origin  string            `json:"origin"`
		Name    string            `json:"name"`
		Context map[string]string `json:"context,omitempty"`
	} `json:"name"`
	Kind       string `json:"kind"`
	Scalar     int64  `json:"scalar"`
	UpdateTime string `json:"updateTime"`
}

// jobSpec is what a launch configures.
type jobSpec struct {
	Template     string     `json:"templateLocation"`
	InputFile    string     `json:"inputFile"`
	Output       string     `json:"output"`
	TempLocation string     `json:"tempLocation,omitempty"`
	Labels       userLabels `json:"labels,omitempty"`
}

type job struct {
	seq                              int64
	location, id, name, state        string
	created, updated, started, ended string
	attempts                         int
	spec                             jobSpec
	messages                         []message
	metrics                          []metric
}

const summaryColumns = "seq, location, id, name, state, created, updated, started, ended, attempts"

func (j *job) summary() []any {
	return []any{&j.seq, &j.location, &j.id, &j.name, &j.state, &j.created, &j.updated, &j.started, &j.ended, &j.attempts}
}

var errDamaged = errors.New("the stored job is damaged")

// loadJob reads the one job that where selects.
func loadJob(tx *sql.Tx, where string, values ...any) (job, error) {
	var j job
	var spec, messages, metrics string
	if err := tx.QueryRow("SELECT "+summaryColumns+", spec, messages, metrics FROM gcp_dataflow_jobs WHERE "+where, values...).Scan(append(j.summary(), &spec, &messages, &metrics)...); err != nil {
		return j, err
	}
	if err := errors.Join(json.Unmarshal([]byte(spec), &j.spec), json.Unmarshal([]byte(messages), &j.messages), json.Unmarshal([]byte(metrics), &j.metrics)); err != nil {
		return j, errors.Join(errDamaged, err)
	}
	return j, nil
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
		return errors.Join(err, errors.New("a Dataflow job changed unexpectedly"))
	}
	return nil
}

func (e *Engine) stamp() string { return e.config.Now().UTC().Format(stampLayout) }

func (j *job) say(now, importance, text string) {
	j.messages = append(j.messages, message{fmt.Sprintf("m%04d", len(j.messages)+1), now, text, importance})
}

// set is the one way that a stored job changes: its state, with a message.
func (e *Engine) set(tx *sql.Tx, j *job, state, importance, text string) error {
	now := e.stamp()
	j.say(now, importance, text)
	if j.state != state {
		j.state, j.updated = state, now
	}
	switch state {
	case running:
		j.started = cmp.Or(j.started, now)
	case done, failed, cancelled:
		j.ended = now
	}
	if j.metrics == nil {
		j.metrics = []metric{}
	}
	messages, err := json.Marshal(j.messages)
	if err != nil {
		return err
	}
	metrics, err := json.Marshal(j.metrics)
	if err != nil {
		return err
	}
	return exactlyOne(tx.Exec("UPDATE gcp_dataflow_jobs SET state=?, updated=?, started=?, ended=?, attempts=?, messages=?, metrics=? WHERE seq=?",
		j.state, j.updated, j.started, j.ended, j.attempts, string(messages), string(metrics), j.seq))
}

// insertJob stores an accepted job. It refuses the name of an active job in the
// location: a success would claim a run that never starts.
func (e *Engine) insertJob(tx *sql.Tx, location, name string, spec jobSpec) (job, error) {
	var id, state string
	err := tx.QueryRow("SELECT id, state FROM gcp_dataflow_jobs WHERE project=? AND location=? AND name=? AND ended=''", e.config.Project, location, name).Scan(&id, &state)
	if err == nil {
		return job{}, &apiError{409, "ALREADY_EXISTS", fmt.Sprintf("The workflow could not be created. Causes: There is already an active job named %s in %s, with the ID %s and the state JOB_STATE_%s. If you want to submit a second job, try again by setting a different name.", name, location, id, state)}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return job{}, err
	}
	var stored, unfinished int
	if err := tx.QueryRow("SELECT count(*), coalesce(sum(ended=''), 0) FROM gcp_dataflow_jobs WHERE project=?", e.config.Project).Scan(&stored, &unfinished); err != nil {
		return job{}, err
	}
	if unfinished >= maxActive {
		return job{}, &apiError{429, "RESOURCE_EXHAUSTED", fmt.Sprintf("The project already has %d active jobs, the most that can be active at once.", maxActive)}
	}
	if _, err := tx.Exec("DELETE FROM gcp_dataflow_jobs WHERE seq IN (SELECT seq FROM gcp_dataflow_jobs WHERE project=? AND ended<>'' ORDER BY ended, seq LIMIT ?)", e.config.Project, max(stored-maxJobs+1, 0)); err != nil {
		return job{}, err
	}
	now := e.config.Now().UTC()
	random, err := rand.Int(rand.Reader, big.NewInt(1e10))
	if err != nil {
		return job{}, err
	}
	j := job{location: location, name: name, state: queued, spec: spec, created: now.Format(stampLayout), updated: now.Format(stampLayout),
		id: fmt.Sprintf("%s-%09d%010d", now.Format("2006-01-02_15_04_05"), now.Nanosecond(), random)}
	document, err := json.Marshal(spec)
	if err != nil {
		return j, err
	}
	if err := tx.QueryRow("INSERT INTO gcp_dataflow_jobs(project, location, id, name, state, created, updated, spec) VALUES(?,?,?,?,?,?,?,?) RETURNING seq",
		e.config.Project, location, j.id, name, j.state, j.created, j.updated, string(document)).Scan(&j.seq); err != nil {
		return j, err
	}
	return j, e.set(tx, &j, queued, basic, "The job was created from the template Word_Count and waits for its turn. The simulator runs one job at a time.")
}

// userLabels are the labels of a job.
type userLabels map[string]string

func (l *userLabels) UnmarshalJSON(raw []byte) error {
	var given map[string]*string
	if string(raw) == "null" {
		return nil
	}
	if jsonwire.Object(raw, &given) != nil {
		return jsonwire.Refusal("Labels must be an object of texts without repeated keys.")
	}
	*l = userLabels{}
	for key, value := range given {
		if value == nil || !labelKey.MatchString(key) || !labelValue.MatchString(*value) || len(key) > 128 || len(*value) > 128 {
			return jsonwire.Refusal("A label key must match " + labelKey.String() + ", a label value " + labelValue.String() + ", each with at most 128 bytes.")
		}
		(*l)[key] = *value
	}
	if len(given) > 64 {
		return jsonwire.Refusal("A job has at most 64 labels.")
	}
	return nil
}

var (
	labelKey   = regexp.MustCompile(`^[\p{Ll}\p{Lo}][\p{Ll}\p{Lo}\p{N}_-]{0,62}$`)
	labelValue = regexp.MustCompile(`^[\p{Ll}\p{Lo}\p{N}_-]{0,63}$`)
	jobName    = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`) // with at most 1024 bytes
	template   = regexp.MustCompile(`^gs://dataflow-templates(?:-([a-z0-9-]+))?/latest/Word_Count$`)
)

// launch is the body of templates.launch and of templates.create, which share
// all but the last three members.
type launch struct {
	JobName    string `json:"jobName"`
	Parameters struct {
		InputFile string `json:"inputFile"`
		Output    string `json:"output"`
	} `json:"parameters"`
	Environment struct {
		TempLocation         string     `json:"tempLocation"`
		AdditionalUserLabels userLabels `json:"additionalUserLabels"`
		// gcloud sends these without a value.
		EnableStreamingEngine     bool     `json:"enableStreamingEngine"`
		AdditionalExperiments     []string `json:"additionalExperiments"`
		AdditionalPipelineOptions []string `json:"additionalPipelineOptions"`
	} `json:"environment"`
	Update   *bool   `json:"update"`   // of launch
	GCSPath  *string `json:"gcsPath"`  // of create
	Location *string `json:"location"` // of create
}

const whyUnsupported = "a job of the simulator is made of jobName, the parameters inputFile and output, and tempLocation and additionalUserLabels of environment. It has no worker VM, network or service account to configure."

// decode reads a message of the API into target, a pointer to a struct.
func decode(raw []byte, name, why string, target any) error {
	err := jsonwire.ShapeOf(reflect.TypeOf(target).Elem()).Decode(raw, name, why, target)
	var refusal jsonwire.Refusal
	if errors.As(err, &refusal) {
		return invalid(string(refusal))
	}
	return err
}

func (e *Engine) launchTemplate(q *request) (object, error) {
	var given launch
	if err := decode(q.body, "LaunchTemplateParameters", whyUnsupported, &given); err != nil {
		return nil, err
	}
	switch {
	case given.GCSPath != nil || given.Location != nil:
		return nil, invalid("templates.launch takes gcsPath from the query and the location from the path.")
	case given.Update != nil && *given.Update:
		return nil, invalid("Only a streaming job can be updated, and Word_Count is a batch template.")
	case q.query.Has("dynamicTemplate.gcsPath") || q.query.Has("dynamicTemplate.stagingLocation"):
		return nil, invalid("A dynamic template needs a template file with a job graph, which the simulator does not run. Use gcsPath.")
	}
	dry, err := strconv.ParseBool(cmp.Or(q.query.Get("validateOnly"), "false"))
	if err != nil {
		return nil, invalid("validateOnly must be true or false.")
	}
	spec, err := e.spec(q.query.Get("gcsPath"), &given)
	if err != nil || dry {
		return object{}, err
	}
	j, err := e.accept(q, given.JobName, spec)
	return object{"job": j}, err
}

func (e *Engine) createFromTemplate(q *request) (object, error) {
	var given launch
	if err := decode(q.body, "CreateJobFromTemplateRequest", whyUnsupported, &given); err != nil {
		return nil, err
	}
	switch {
	case given.Update != nil:
		return nil, invalid("CreateJobFromTemplateRequest has no member update.")
	case given.GCSPath == nil:
		return nil, invalid("gcsPath is required.")
	case given.Location != nil && *given.Location != "" && *given.Location != q.location:
		return nil, invalid("The location of the body differs from that of the path.")
	}
	spec, err := e.spec(*given.GCSPath, &given)
	if err != nil {
		return nil, err
	}
	return e.accept(q, given.JobName, spec)
}

// spec checks a launch. Whether the input exists shows only when the job runs,
// because the template reads its parameters then.
func (e *Engine) spec(path string, given *launch) (jobSpec, error) {
	environment := given.Environment
	spec := jobSpec{Template: path, InputFile: given.Parameters.InputFile, Output: given.Parameters.Output, TempLocation: environment.TempLocation, Labels: environment.AdditionalUserLabels}
	region := template.FindStringSubmatch(path)
	if region == nil || region[1] != "" && !slices.Contains(e.config.Locations, region[1]) {
		return spec, invalid("gcsPath must be gs://dataflow-templates/latest/Word_Count or gs://dataflow-templates-REGION/latest/Word_Count with a simulated region. The simulator has the pipeline of this template built in and runs no template file.")
	}
	if !jobName.MatchString(given.JobName) || len(given.JobName) > 1024 {
		return spec, invalid("jobName must match [a-z]([-a-z0-9]{0,1022}[a-z0-9])?.")
	}
	input, inputOK := parseLocation(spec.InputFile)
	output, outputOK := parseLocation(spec.Output)
	_, tempOK := parseLocation(spec.TempLocation)
	switch {
	case !inputOK || input.object == "" || strings.Contains(input.object, `\`):
		return spec, invalid("The parameter inputFile must be gs://BUCKET/PATTERN without a backslash.")
	case !outputOK || output.object == "":
		return spec, invalid("The parameter output must be gs://BUCKET/PREFIX.")
	case spec.TempLocation != "" && !tempOK:
		return spec, invalid("environment.tempLocation must be a gs:// path.")
	case max(len(spec.InputFile), len(spec.Output), len(spec.TempLocation)) > maxPath:
		return spec, invalid(fmt.Sprintf("A gs:// path has at most %d bytes in the simulator.", maxPath))
	case environment.EnableStreamingEngine || len(environment.AdditionalExperiments)+len(environment.AdditionalPipelineOptions) > 0:
		return spec, invalid("environment has a setting that is not supported: " + whyUnsupported)
	}
	if _, _, err := input.pattern(); err != nil {
		return spec, invalid("The parameter inputFile is not a valid pattern.")
	}
	return spec, nil
}

// accept stores a job and wakes the worker.
func (e *Engine) accept(q *request, name string, spec jobSpec) (object, error) {
	var j job
	if err := e.transact(q.ctx, func(tx *sql.Tx) (err error) {
		j, err = e.insertJob(tx, q.location, name, spec)
		return err
	}); err != nil {
		return nil, err
	}
	select {
	case e.wake <- struct{}{}:
	default: // The worker is already due to look.
	}
	return e.resource(&j, true), nil
}

// resource is the Job that the API returns.
func (e *Engine) resource(j *job, full bool) object {
	reply := object{"id": j.id, "projectId": e.config.Project, "name": j.name, "type": "JOB_TYPE_BATCH", "currentState": "JOB_STATE_" + j.state,
		"currentStateTime": j.updated, "createTime": j.created, "location": j.location}
	if j.started != "" {
		reply["startTime"] = j.started
	}
	if j.state == cancelling || j.state == cancelled {
		reply["requestedState"] = "JOB_STATE_CANCELLED"
	}
	if full {
		options := object{"templateLocation": j.spec.Template, "inputFile": j.spec.InputFile, "output": j.spec.Output}
		if j.spec.TempLocation != "" {
			options["tempLocation"] = j.spec.TempLocation
		}
		reply["environment"] = object{"sdkPipelineOptions": object{"options": options}}
		if len(j.spec.Labels) > 0 {
			reply["labels"] = j.spec.Labels
		}
	}
	return reply
}

var views = []string{"JOB_VIEW_UNKNOWN", "JOB_VIEW_SUMMARY", "JOB_VIEW_ALL", "JOB_VIEW_DESCRIPTION"}

// listJobs lists summaries, which are all that the list methods return.
func (e *Engine) listJobs(q *request) (object, error) {
	const (
		unknown = iota
		_       // ALL
		terminated
		active
	)
	filter, err := q.choice("filter", "UNKNOWN", "ALL", "TERMINATED", "ACTIVE")
	if err != nil {
		return nil, err
	}
	if _, err := q.choice("view", views...); err != nil {
		return nil, err
	}
	name := q.query.Get("name")
	if name != "" && q.location == "" {
		return nil, invalid("jobs:aggregated does not filter by name.")
	}
	all := []job{}
	if err := e.transact(q.ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT "+summaryColumns+" FROM gcp_dataflow_jobs WHERE project=?", e.config.Project)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var j job
			if err := rows.Scan(j.summary()...); err != nil {
				return err
			}
			unfinished := j.ended == ""
			if (q.location == "" || j.location == q.location) && (name == "" || j.name == name) && (filter != terminated || !unfinished) && (filter != active || unfinished) {
				all = append(all, j)
			}
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	// Without a filter the order is that of the IDs, newest first. With one it
	// is the active jobs by creation, then the others by their end.
	key := func(j job) string {
		switch {
		case filter == unknown:
			return j.id
		case j.ended == "":
			return "1" + j.created + j.id
		}
		return "0" + j.ended + j.id
	}
	order := func(a, b string) int { return strings.Compare(b, a) }
	slices.SortFunc(all, func(a, b job) int { return order(key(a), key(b)) })
	some, token, err := page(q, fmt.Sprintf("jobs %q %d %q", q.location, filter, name), all, order, key)
	if err != nil {
		return nil, err
	}
	reply := object{}
	if token != "" {
		reply["nextPageToken"] = token
	}
	jobs := []object{}
	for _, j := range some {
		jobs = append(jobs, e.resource(&j, false))
	}
	if len(jobs) > 0 {
		reply["jobs"] = jobs
	}
	return reply, nil
}

// withJob runs work on the job of the request in one transaction.
func (e *Engine) withJob(q *request, work func(tx *sql.Tx, j *job) error) (job, error) {
	var j job
	err := e.transact(q.ctx, func(tx *sql.Tx) (err error) {
		j, err = loadJob(tx, "project=? AND location=? AND id=?", e.config.Project, q.location, q.id)
		if errors.Is(err, sql.ErrNoRows) {
			return &apiError{404, "NOT_FOUND", fmt.Sprintf("There is no job %.64q in %s.", q.id, q.location)}
		}
		if err != nil || work == nil {
			return err
		}
		return work(tx, &j)
	})
	return j, err
}

func (e *Engine) getJob(q *request) (object, error) {
	view, err := q.choice("view", views...)
	if err != nil {
		return nil, err
	}
	j, err := e.withJob(q, nil)
	return e.resource(&j, view != 1), err
}

// updateJob cancels a job. A queued job ends at once; the worker ends a
// running one, which then writes nothing.
func (e *Engine) updateJob(q *request) (object, error) {
	if q.query.Has("updateMask") {
		return nil, invalid("updateMask changes the settings of a streaming job. The simulator changes only requestedState, which takes no mask.")
	}
	var given struct {
		RequestedState string `json:"requestedState"`
	}
	if err := decode(q.body, "Job", "jobs.update of the simulator changes only requestedState.", &given); err != nil {
		return nil, err
	}
	if given.RequestedState != "JOB_STATE_CANCELLED" {
		return nil, invalid("requestedState must be JOB_STATE_CANCELLED. Only a streaming job can be drained, and Word_Count is a batch template.")
	}
	j, err := e.withJob(q, func(tx *sql.Tx, j *job) error {
		switch j.state {
		case queued:
			return e.set(tx, j, cancelled, basic, "The job was cancelled before it started.")
		case running:
			return e.set(tx, j, cancelling, basic, "The cancellation of the job was requested.")
		case cancelling:
			return nil
		}
		return &apiError{400, "FAILED_PRECONDITION", "The job has already ended in JOB_STATE_" + j.state + "."}
	})
	if err != nil {
		return nil, err
	}
	if run := e.current.Load(); run != nil && run.job == j.seq {
		run.stop()
	}
	return e.resource(&j, true), nil
}

func (e *Engine) listMessages(q *request) (object, error) {
	least, err := q.choice("minimumImportance", importances...)
	if err != nil {
		return nil, err
	}
	from, err := q.moment("startTime")
	if err != nil {
		return nil, err
	}
	to, err := q.moment("endTime")
	if err != nil {
		return nil, err
	}
	j, err := e.withJob(q, nil)
	if err != nil {
		return nil, err
	}
	all := slices.DeleteFunc(j.messages, func(m message) bool {
		at, _ := time.Parse(stampLayout, m.Time)
		return slices.Index(importances, m.MessageImportance) < least || at.Before(from) || !to.IsZero() && !at.Before(to)
	})
	some, token, err := page(q, fmt.Sprintf("messages %s %d %s %s", j.id, least, from, to), all, strings.Compare, func(m message) string { return m.ID })
	if err != nil {
		return nil, err
	}
	reply := object{"jobMessages": some}
	if token != "" {
		reply["nextPageToken"] = token
	}
	return reply, nil
}

// getMetrics returns the counters of a job that is done. Another job has none.
func (e *Engine) getMetrics(q *request) (object, error) {
	from, err := q.moment("startTime")
	if err != nil {
		return nil, err
	}
	j, err := e.withJob(q, nil)
	if err != nil {
		return nil, err
	}
	all := slices.DeleteFunc(j.metrics, func(m metric) bool {
		at, _ := time.Parse(stampLayout, m.UpdateTime)
		return at.Before(from)
	})
	return object{"metricTime": cmp.Or(j.ended, e.stamp()), "metrics": all}, nil
}
