package cloudtasks

import (
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/appengine"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// givenTask is a Task that a caller creates. The members without a use are
// output only: a client may send back what it read.
type givenTask struct {
	Name                 string            `json:"name"`
	AppEngineHTTPRequest *appengine.Target `json:"appEngineHttpRequest"`
	ScheduleTime         *rest.Time        `json:"scheduleTime"`
	DispatchDeadline     *rest.Duration    `json:"dispatchDeadline"`
	CreateTime           json.RawMessage   `json:"createTime"`
	DispatchCount        json.RawMessage   `json:"dispatchCount"`
	ResponseCount        json.RawMessage   `json:"responseCount"`
	FirstAttempt         json.RawMessage   `json:"firstAttempt"`
	LastAttempt          json.RawMessage   `json:"lastAttempt"`
	View                 json.RawMessage   `json:"view"`
}

const whyTask = "a task of the simulator has a name, appEngineHttpRequest, scheduleTime and dispatchDeadline. It is sent only to the App Engine application of the project."

// taskSpec is what a stored task sends. Its body is stored apart.
type taskSpec struct {
	Request  appengine.Target `json:"request"`
	Deadline rest.Duration    `json:"deadline"`
}

// attempt is the last Attempt of a task.
type attempt struct {
	ScheduleTime   string            `json:"scheduleTime,omitempty"`
	DispatchTime   string            `json:"dispatchTime,omitempty"`
	ResponseTime   string            `json:"responseTime,omitempty"`
	ResponseStatus *appengine.Status `json:"responseStatus,omitempty"`
}

type task struct {
	seq, created, due, first int64
	id                       string
	dispatches, responses    int
	previous                 int // the HTTP status of the last response
	last                     attempt
	spec                     taskSpec
}

// views are the names of Task.View in the order of their numbers.
var views = []string{"VIEW_UNSPECIFIED", "BASIC", "FULL"}

const (
	defaultDeadline = 10 * time.Minute
	minDeadline     = 15 * time.Second
	maxDeadline     = 24*time.Hour + 15*time.Second
)

// check returns what a task sends.
func (g *givenTask) check() (spec taskSpec, err error) {
	if g.AppEngineHTTPRequest == nil {
		return spec, rest.Invalid("Task.appEngineHttpRequest is required.")
	}
	spec.Request = *g.AppEngineHTTPRequest
	if err := spec.Request.Check("Task.appEngineHttpRequest"); err != nil {
		return spec, err
	}
	if strings.Contains(spec.Request.RelativeURI, "#") {
		return spec, rest.Invalid("Task.appEngineHttpRequest.relativeUri must not have a fragment.")
	}
	if spec.Deadline = rest.Duration(defaultDeadline); g.DispatchDeadline != nil && *g.DispatchDeadline > 0 {
		spec.Deadline = *g.DispatchDeadline
	}
	if spec.Deadline < rest.Duration(minDeadline) || spec.Deadline > rest.Duration(maxDeadline) {
		return spec, rest.Invalid("Task.dispatchDeadline must be from 15 seconds to 24 hours and 15 seconds.")
	}
	return spec, nil
}

const taskColumns = "SELECT t.seq, t.id, t.created, t.due, t.first, t.dispatches, t.responses, t.previous, t.last, t.spec, t.body FROM gcp_cloudtasks_tasks t WHERE "

func scanTask(scan func(...any) error) (*task, error) {
	t, last, spec, body := &task{}, "", "", []byte{}
	if err := scan(&t.seq, &t.id, &t.created, &t.due, &t.first, &t.dispatches, &t.responses, &t.previous, &last, &spec, &body); err != nil {
		return nil, err
	}
	if errors.Join(json.Unmarshal([]byte(last), &t.last), json.Unmarshal([]byte(spec), &t.spec)) != nil {
		return nil, damaged("task " + t.id)
	}
	t.spec.Request.Body = body
	return t, nil
}

func loadTask(tx *sql.Tx, q *queue, id string) (*task, error) {
	t, err := scanTask(tx.QueryRow(taskColumns+"t.queue=? AND t.id=?", q.seq, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, rest.NotFound("The task does not exist or has ended (task=%.80s).", id)
	}
	return t, err
}

// taskReply writes a task. target is the routing that its next attempt uses.
func (e *Engine) taskReply(q *queue, t *task, view string, target *appengine.Routing) map[string]any {
	request := t.spec.Request
	if request.AppEngineRouting = target; view != "FULL" {
		view, request.Body = "BASIC", nil
	}
	reply := map[string]any{"name": e.queueName(q) + "/tasks/" + t.id, "view": view, "appEngineHttpRequest": request, "createTime": rest.Stamp(time.UnixMilli(t.created).Truncate(time.Second)),
		"scheduleTime": rest.Stamp(time.UnixMilli(t.due)), "dispatchDeadline": t.spec.Deadline}
	if t.dispatches > 0 {
		reply["dispatchCount"], reply["firstAttempt"], reply["lastAttempt"] = t.dispatches, attempt{DispatchTime: rest.Stamp(time.UnixMilli(t.first))}, t.last
	}
	if t.responses > 0 {
		reply["responseCount"] = t.responses
	}
	return reply
}

// routed returns the routing of a task: that of the queue overrides its own.
func (q *queue) routed(t *task) *appengine.Routing {
	if q.spec.AppEngineRoutingOverride != nil {
		return q.spec.AppEngineRoutingOverride
	}
	return t.spec.Request.AppEngineRouting
}

func (e *Engine) createTask(r *rest.Request) (any, error) {
	var given struct {
		Task         *givenTask      `json:"task"`
		ResponseView json.RawMessage `json:"responseView"`
	}
	if err := r.Decode("CreateTaskRequest", whyTask, &given); err != nil {
		return nil, err
	}
	if given.Task == nil {
		return nil, rest.Invalid("CreateTaskRequest.task is required.")
	}
	view, err := rest.Enum(given.ResponseView, "CreateTaskRequest.responseView", views)
	if err != nil {
		return nil, err
	}
	t := &task{created: r.Now.UnixMilli(), due: r.Now.UnixMilli()}
	if t.spec, err = given.Task.check(); err != nil {
		return nil, err
	}
	if at := given.Task.ScheduleTime; at != nil {
		if t.due = max(t.due, at.UnixMilli()); at.After(r.Now.Add(maxAhead)) {
			return nil, rest.Invalid("Task.scheduleTime must be at most 30 days from now.")
		}
	}
	named := given.Task.Name != ""
	if named {
		parent := e.queueName(&queue{location: r.IDs[0], id: r.IDs[1]}) + "/tasks/"
		if t.id = strings.TrimPrefix(given.Task.Name, parent); t.id == given.Task.Name || !taskID.MatchString(t.id) {
			return nil, rest.Invalid("Task.name must be %sTASK_ID. The ID has at most 500 letters, digits, hyphens and underscores.", parent)
		}
	} else {
		var random [8]byte
		_, _ = rand.Read(random[:])
		t.id = strconv.FormatUint(binary.BigEndian.Uint64(random[:]), 10)
	}
	region, _, err := e.config.Route(r.Context, nil)
	if err != nil && !errors.Is(err, appengine.ErrNoApplication) {
		return nil, err
	}
	if err != nil || region != r.IDs[0] {
		return nil, rest.FailedPrecondition("A task needs an App Engine application of the project in the region of its queue, %s. The region of the application is %q.", r.IDs[0], region)
	}
	var q *queue
	if err := e.transact(r.Context, func(tx *sql.Tx) (err error) {
		if q, err = e.loadQueue(tx, r.IDs[0], r.IDs[1]); err != nil {
			return err
		}
		var taken bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_cloudtasks_tasks WHERE queue=?1 AND id=?2) OR EXISTS(SELECT 1 FROM gcp_cloudtasks_names WHERE queue=?1 AND id=?2 AND ended>?3)", q.seq, t.id, r.Now.Add(-nameWindow).UnixMilli()).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return rest.Exists("The task already exists, or a task with this name ended in the last hour (task=%.80s).", t.id)
		}
		stored, body := t.spec, append([]byte{}, t.spec.Request.Body...)
		stored.Request.Body = nil
		spec, err := json.Marshal(stored)
		if err != nil {
			return err
		}
		size := len(spec) + len(body)
		if err := e.room(tx, q, size); err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO gcp_cloudtasks_tasks(queue, id, named, bytes, created, due, spec, body) VALUES(?,?,?,?,?,?,?,?)", q.seq, t.id, named, size, t.created, t.due, string(spec), body)
		return err
	}); err != nil {
		return nil, err
	}
	e.notify()
	target, err := e.target(r.Context, q.routed(t))
	if err != nil {
		return nil, err
	}
	return e.taskReply(q, t, view, target), nil
}

// room refuses a task that does not fit any more.
func (e *Engine) room(tx *sql.Tx, q *queue, size int) error {
	for _, limit := range []struct {
		name, where string
		value       any
		count, size int
	}{{"queue " + q.id, "queue=?", q.seq, queueTasks, queueBytes},
		{"project", "queue IN (SELECT seq FROM gcp_cloudtasks_queues WHERE project=?)", e.config.Project, storedTasks, storedBytes}} {
		var count, bytes int
		if err := tx.QueryRow("SELECT count(*), coalesce(sum(bytes), 0) FROM gcp_cloudtasks_tasks WHERE "+limit.where, limit.value).Scan(&count, &bytes); err != nil {
			return err
		}
		if count >= limit.count || bytes+size > limit.size {
			return rest.Exhausted("The %s would hold more than %d tasks or %d bytes, a limit of the simulator.", limit.name, limit.count, limit.size)
		}
	}
	return nil
}

func (e *Engine) listTasks(r *rest.Request) (any, error) {
	view, err := r.Enum("responseView", views)
	if err != nil {
		return nil, err
	}
	var q *queue
	found := []*task{}
	if err := e.transact(r.Context, func(tx *sql.Tx) (err error) {
		if q, err = e.loadQueue(tx, r.IDs[0], r.IDs[1]); err != nil {
			return err
		}
		rows, err := tx.Query(taskColumns+"t.queue=? ORDER BY t.id", q.seq)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			t, err := scanTask(rows.Scan)
			if err != nil {
				return err
			}
			found = append(found, t)
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	page, next, err := rest.Page(r, "tasks", maxPage, found, func(t *task) string { return t.id })
	if err != nil {
		return nil, err
	}
	reply, all := map[string]any{}, []any{}
	for _, t := range page {
		target, err := e.target(r.Context, q.routed(t))
		if err != nil {
			return nil, err
		}
		all = append(all, e.taskReply(q, t, view, target))
	}
	if len(all) > 0 {
		reply["tasks"] = all
	}
	if next != "" {
		reply["nextPageToken"] = next
	}
	return reply, nil
}

// changeTask runs work on the task in the path and replies with it.
func (e *Engine) changeTask(r *rest.Request, view string, work func(*sql.Tx, *task) error) (any, error) {
	var q *queue
	var t *task
	if err := e.transact(r.Context, func(tx *sql.Tx) (err error) {
		if q, err = e.loadQueue(tx, r.IDs[0], r.IDs[1]); err != nil {
			return err
		}
		if t, err = loadTask(tx, q, r.IDs[2]); err != nil {
			return err
		}
		return work(tx, t)
	}); err != nil {
		return nil, err
	}
	target, err := e.target(r.Context, q.routed(t))
	if err != nil {
		return nil, err
	}
	return e.taskReply(q, t, view, target), nil
}

func (e *Engine) getTask(r *rest.Request) (any, error) {
	view, err := r.Enum("responseView", views)
	if err != nil {
		return nil, err
	}
	return e.changeTask(r, view, func(*sql.Tx, *task) error { return nil })
}

func (e *Engine) deleteTask(r *rest.Request) (any, error) {
	return struct{}{}, e.transact(r.Context, func(tx *sql.Tx) error {
		q, err := e.loadQueue(tx, r.IDs[0], r.IDs[1])
		if err != nil {
			return err
		}
		t, err := loadTask(tx, q, r.IDs[2])
		if err != nil {
			return err
		}
		return endTasks(tx, q, "seq=?", t.seq, r.Now)
	})
}

// runTask puts a task before all others. Neither a pause nor the rate of the
// queue holds it back.
func (e *Engine) runTask(r *rest.Request) (any, error) {
	var given struct {
		ResponseView json.RawMessage `json:"responseView"`
	}
	if err := r.Decode("RunTaskRequest", "it has only responseView.", &given); err != nil {
		return nil, err
	}
	view, err := rest.Enum(given.ResponseView, "RunTaskRequest.responseView", views)
	if err != nil {
		return nil, err
	}
	reply, err := e.changeTask(r, view, func(tx *sql.Tx, t *task) error {
		t.due = r.Now.UnixMilli()
		_, err := tx.Exec("UPDATE gcp_cloudtasks_tasks SET forced=1, due=? WHERE seq=?", t.due, t.seq)
		return err
	})
	if err == nil {
		e.notify()
	}
	return reply, err
}
