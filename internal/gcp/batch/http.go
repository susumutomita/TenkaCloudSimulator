package batch

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// Prefix is the provider-relative path of the API.
const Prefix = "/batch/v1/"

// Methods lists the served methods of batch.v1.
var Methods = []string{"projects.locations.jobs.create", "projects.locations.jobs.get", "projects.locations.jobs.list", "projects.locations.jobs.delete",
	"projects.locations.jobs.cancel", "projects.locations.jobs.taskGroups.tasks.get", "projects.locations.jobs.taskGroups.tasks.list", "projects.locations.operations.get"}

const (
	groupID     = "group0" // the ID that Batch gives to the one task group of a job
	defaultPage = 25
	maxPage     = 50
)

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Locations      []string
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
	// Python waits for the contained interpreter that runs the scripts.
	Python func(context.Context) (Runner, error)
}

// Runner runs Python in a contained sandbox, as pythonruntime.Runtime does.
type Runner interface {
	Run(context.Context, pythonruntime.Invocation) (pythonruntime.Result, error)
}

// Engine serves the API. Run, called once, runs the accepted jobs.
type Engine struct {
	db      *sql.DB
	config  Config
	wake    chan struct{}
	current atomic.Pointer[currentRun]
}

type apiError struct {
	code            int
	status, message string
}

func (e *apiError) Error() string { return e.message }

func invalid(message string) error { return &apiError{400, "INVALID_ARGUMENT", message} }
func failedPrecondition(message string) error {
	return &apiError{400, "FAILED_PRECONDITION", message}
}
func notFound(name string) error {
	return &apiError{404, "NOT_FOUND", "Resource " + name + " was not found."}
}

func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil || config.Project == "" || config.Owner == "" || config.Subject == nil || config.Python == nil || len(config.Locations) == 0 {
		return nil, errors.New("Batch requires a database, project, owner, locations, authenticated subject and interpreter")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	_, err := db.Exec(batchSchema)
	return &Engine{db: db, config: config, wake: make(chan struct{}, 1)}, err
}

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply, err := e.handle(w, r)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err != nil {
		var refusal *apiError
		if !errors.As(err, &refusal) {
			refusal = &apiError{500, "INTERNAL", "The local Batch operation did not complete."}
		}
		w.WriteHeader(refusal.code)
		reply = map[string]any{"error": map[string]any{"code": refusal.code, "status": refusal.status, "message": refusal.message}}
	}
	_ = json.NewEncoder(w).Encode(reply)
}

// request is an authorized request to a served method.
type request struct {
	ctx      context.Context
	location string
	ids      []string // the IDs in the path after the location
	query    url.Values
	body     []byte
}

// method is a served method. The permission is empty where Google names none.
type method struct {
	permission string
	query      []string // the query parameters it reads
	body       bool
	serve      func(*Engine, *request) (any, error)
}

// methods holds the served methods by their HTTP method and the path after the location.
var methods = map[string]method{
	"POST jobs":                       {"batch.jobs.create", []string{"jobId", "job_id"}, true, (*Engine).createJob},
	"GET jobs":                        {"batch.jobs.list", []string{"pageSize", "pageToken", "orderBy"}, false, (*Engine).listJobs},
	"GET jobs/*":                      {"batch.jobs.get", nil, false, (*Engine).getJob},
	"DELETE jobs/*":                   {"batch.jobs.delete", nil, false, (*Engine).deleteJob},
	"POST jobs/*:cancel":              {"", nil, true, (*Engine).cancelJob},
	"GET jobs/*/taskGroups/*/tasks":   {"batch.tasks.list", []string{"pageSize", "pageToken"}, false, (*Engine).listTasks},
	"GET jobs/*/taskGroups/*/tasks/*": {"batch.tasks.get", nil, false, (*Engine).getTask},
	"GET operations/*":                {"batch.operations.get", nil, false, (*Engine).getOperation},
}

func (e *Engine) handle(w http.ResponseWriter, r *http.Request) (any, error) {
	unknown := &apiError{501, "UNIMPLEMENTED", "The simulator does not serve this Batch method."}
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), Prefix), "/")
	if len(parts) < 5 || parts[0] != "projects" || parts[2] != "locations" {
		return nil, unknown
	}
	q := &request{ctx: r.Context(), location: parts[3]}
	key := r.Method + " " + parts[4]
	for i, part := range parts[5:] {
		if i%2 == 1 {
			key += "/" + part
			continue
		}
		id, verb, custom := strings.Cut(part, ":")
		q.ids = append(q.ids, id)
		if key += "/*"; custom {
			key += ":" + verb
		}
	}
	m, served := methods[key]
	if !served {
		return nil, unknown
	}
	// The owner of the configured project holds every permission of it, any
	// other identity none.
	w.Header().Set("X-Simulator-GCP-Permission", m.permission)
	if subject, ok := e.config.Subject(r.Context()); !ok || subject != e.config.Owner || parts[1] != e.config.Project {
		message := "The local project owner is required."
		if m.permission != "" {
			message = "Permission " + m.permission + " denied on the project: " + message
		}
		return nil, &apiError{403, "PERMISSION_DENIED", message}
	}
	if !slices.Contains(e.config.Locations, q.location) {
		return nil, notFound(e.location(q.location))
	}
	var err error
	if q.query, err = readQuery(r, m.query); err != nil {
		return nil, err
	}
	if q.body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody)); err != nil {
		return nil, invalid("The request body is larger than 64 KiB or could not be read.")
	}
	if q.body = bytes.TrimSpace(q.body); len(q.body) > 0 {
		if !m.body {
			return nil, invalid("The request body must be empty.")
		}
		if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || kind != "application/json" {
			return nil, invalid("The request body must be application/json.")
		}
	}
	return m.serve(e, q)
}

func readQuery(r *http.Request, known []string) (url.Values, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, invalid("Malformed query parameters.")
	}
	for name, given := range values {
		common := name == "prettyPrint" || name == "alt" && given[0] == "json"
		if !common && !slices.Contains(known, name) {
			return nil, invalid("Query parameter " + strconv.Quote(name) + " is not supported by this method of the simulator.")
		}
		if len(given) != 1 {
			return nil, invalid("Query parameter " + name + " must appear once.")
		}
	}
	return values, nil
}

var jobID = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (e *Engine) createJob(q *request) (any, error) {
	if q.query.Has("jobId") && q.query.Has("job_id") {
		return nil, invalid("Give the job ID once.")
	}
	id := q.query.Get("jobId") + q.query.Get("job_id")
	if id == "" {
		id = "j-" + uuid()
	}
	if !jobID.MatchString(id) {
		return nil, invalid("jobId must have at most 63 lowercase letters, digits and hyphens, begin with a letter and not end with a hyphen.")
	}
	spec, err := decodeJob(q.body)
	if err != nil {
		return nil, err
	}
	var reply jobResource
	if err := e.transact(q.ctx, func(tx *sql.Tx) error {
		j, err := e.insertJob(tx, q.location, id, spec)
		if err == nil {
			reply, err = e.jobResource(tx, j)
		}
		return err
	}); err != nil {
		return nil, err
	}
	select {
	case e.wake <- struct{}{}:
	default: // The worker is already due to look.
	}
	return reply, nil
}

// withJob runs work on the job of the request in one transaction.
func (e *Engine) withJob(q *request, work func(tx *sql.Tx, j *job) error) error {
	return e.transact(q.ctx, func(tx *sql.Tx) error {
		j, err := e.loadJob(tx, q.location, q.ids[0])
		if err != nil {
			return err
		}
		return work(tx, &j)
	})
}

func (e *Engine) getJob(q *request) (any, error) {
	var reply jobResource
	err := e.withJob(q, func(tx *sql.Tx, j *job) (err error) {
		reply, err = e.jobResource(tx, *j)
		return err
	})
	return reply, err
}

func (e *Engine) cancelJob(q *request) (any, error) {
	if members := map[string]any{}; len(q.body) > 0 && (json.Unmarshal(q.body, &members) != nil || len(members) > 0) {
		return nil, invalid("The cancel request must be an empty JSON object; requestId is not supported by the simulator.")
	}
	return e.withdrawJob(q, "cancel")
}

func (e *Engine) deleteJob(q *request) (any, error) { return e.withdrawJob(q, "delete") }

func (e *Engine) withdrawJob(q *request, verb string) (any, error) {
	var op operation
	var seq int64
	if err := e.withJob(q, func(tx *sql.Tx, j *job) (err error) {
		seq = j.seq
		op, err = e.withdraw(tx, j, verb)
		return err
	}); err != nil {
		return nil, err
	}
	if run := e.current.Load(); run != nil && run.job == seq {
		run.stop()
	}
	return e.operationResource(op), nil
}

func (e *Engine) getOperation(q *request) (any, error) {
	var op operation
	err := e.transact(q.ctx, func(tx *sql.Tx) (err error) {
		op, err = e.loadOperation(tx, q.location, q.ids[0])
		return err
	})
	return e.operationResource(op), err
}

func (e *Engine) getTask(q *request) (any, error) {
	var reply any
	err := e.withTasks(q, "task=?", []any{q.ids[2]}, func(j *job, found []task) error {
		if len(found) == 0 || strconv.Itoa(found[0].index) != q.ids[2] {
			return notFound(e.name(j) + "/taskGroups/" + groupID + "/tasks/" + q.ids[2])
		}
		reply = e.taskResource(j, found[0])
		return nil
	})
	return reply, err
}

func (e *Engine) listTasks(q *request) (any, error) {
	p, err := q.page(strings.Join(q.ids, "/"))
	if err != nil {
		return nil, err
	}
	reply := map[string]any{}
	return reply, e.withTasks(q, "task>? ORDER BY task LIMIT ?", []any{p.after("-1"), p.size + 1}, func(j *job, found []task) error {
		shown := found[:min(len(found), p.size)]
		tasks := make([]any, len(shown))
		for i, t := range shown {
			tasks[i] = e.taskResource(j, t)
		}
		reply["tasks"] = tasks
		if len(found) > p.size {
			reply["nextPageToken"] = p.next(strconv.Itoa(shown[len(shown)-1].index))
		}
		return nil
	})
}

// withTasks reads tasks of the task group in the path.
func (e *Engine) withTasks(q *request, where string, values []any, work func(j *job, found []task) error) error {
	return e.withJob(q, func(tx *sql.Tx, j *job) error {
		if q.ids[1] != groupID {
			return notFound(e.name(j) + "/taskGroups/" + q.ids[1])
		}
		found, err := tasksOf(tx, j.seq, where, values...)
		if err != nil {
			return err
		}
		return work(j, found)
	})
}

// orders holds the documented values of orderBy; without one, the newest job
// comes first.
var orders = map[string]struct{ column, compare, direction string }{
	"name": {"id", ">", "ASC"}, "name desc": {"id", "<", "DESC"},
	"create_time": {"seq", ">", "ASC"}, "create_time desc": {"seq", "<", "DESC"}, "": {"seq", "<", "DESC"},
}

func (e *Engine) listJobs(q *request) (any, error) {
	order, known := orders[q.query.Get("orderBy")]
	if !known {
		return nil, invalid(`orderBy must be "name", "name desc", "create_time" or "create_time desc".`)
	}
	p, err := q.page(order.column + order.compare)
	if err != nil {
		return nil, err
	}
	jobs, reply := []jobResource{}, map[string]any{}
	err = e.transact(q.ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT "+jobColumns+" FROM gcp_batch_jobs WHERE project=? AND location=? AND (?='' OR "+order.column+order.compare+"?) ORDER BY "+order.column+" "+order.direction+" LIMIT ?",
			e.config.Project, q.location, p.after(""), p.after(""), p.size+1)
		found, err := collect(rows, err, scanJob)
		if err != nil {
			return err
		}
		if len(found) > p.size {
			found = found[:p.size]
			last := found[p.size-1]
			reply["nextPageToken"] = p.next(map[string]string{"id": last.id, "seq": strconv.FormatInt(last.seq, 10)}[order.column])
		}
		for _, j := range found {
			one, err := e.jobResource(tx, j)
			if err != nil {
				return err
			}
			jobs = append(jobs, one)
		}
		return nil
	})
	reply["jobs"] = jobs
	return reply, err
}

// page is a position in one list. Its token holds the last returned key; the
// reader is the owner, so a changed token shows nothing new.
type page struct {
	size        int
	list, token string
}

func (q *request) page(list string) (page, error) {
	p := page{size: defaultPage, list: q.location + "/" + list + "/"}
	if text := q.query.Get("pageSize"); text != "" {
		size, err := strconv.ParseInt(text, 10, 32)
		if err != nil || size < 0 {
			return p, invalid("Invalid pageSize.")
		}
		if size > 0 {
			p.size = min(int(size), maxPage)
		}
	}
	if text := q.query.Get("pageToken"); text != "" {
		raw, err := base64.RawURLEncoding.DecodeString(text)
		key, same := strings.CutPrefix(string(raw), p.list)
		if err != nil || !same || key == "" {
			return p, invalid("Invalid page token for this list.")
		}
		p.token = key
	}
	return p, nil
}

func (p page) after(first string) string {
	if p.token == "" {
		return first
	}
	return p.token
}

func (p page) next(key string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(p.list + key))
}
