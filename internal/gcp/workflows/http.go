// Package workflows serves Workflows and Workflow Executions of one project. It
// builds the source of a workflow and runs it in the simulator process.
package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/regional"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	Prefix           = "/workflows/v1/"
	ExecutionsPrefix = "/workflowexecutions/v1/"

	maxVariables   = 20 // of the environment of a workflow
	maxVariable    = 4 << 10
	maxDescription = 1000 // characters

	// A JSON text in a JSON text can take six bytes for one.
	workflowBody  = 1 << 20
	executionBody = 6*maxData + 64<<10
)

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Locations      []string
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
	Number         string // of the project
}

// Engine holds the workflows of a project and runs their executions.
type Engine struct {
	region            regional.Service
	config            Config
	deploy, executing rest.API

	wake    chan struct{}
	compute chan struct{}
	mu      sync.Mutex
	running map[int64]context.CancelFunc // by the seq of the execution
	most    time.Duration                // that a run computes between two waits
}

func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil || config.Number == "" {
		return nil, errors.New("Workflows requires a database and a project number")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	host := rest.Config{Project: config.Project, Owner: config.Owner, Locations: config.Locations, Subject: config.Subject, Now: config.Now}
	e := &Engine{region: regional.Service{DB: db, Config: host, Name: "workflows", Metadata: "google.cloud.workflows.v1.OperationMetadata"}, config: config, wake: make(chan struct{}, 1), compute: make(chan struct{}, maxComputing), running: map[int64]context.CancelFunc{}, most: maxCompute}
	const workflow, execution = "locations/*/workflows/*", "locations/*/workflows/*/executions/*"
	e.deploy = rest.API{Name: "Workflows", Prefix: Prefix, Config: host, ValidID: validID, Unserved: map[string]string{
		"DELETE locations/*/operations/*": "The simulator removes old operations itself.",
	}, Methods: e.region.Methods(map[string]rest.Method{
		"POST locations/*/workflows":         {ID: "projects.locations.workflows.create", Permission: "workflows.workflows.create", Query: []string{"workflowId"}, Body: workflowBody, Serve: e.createWorkflow},
		"GET locations/*/workflows":          {ID: "projects.locations.workflows.list", Permission: "workflows.workflows.list", Query: []string{"pageSize", "pageToken"}, Serve: e.listWorkflows},
		"GET " + workflow:                    {ID: "projects.locations.workflows.get", Permission: "workflows.workflows.get", Query: []string{"revisionId"}, Serve: e.getWorkflow},
		"PATCH " + workflow:                  {ID: "projects.locations.workflows.patch", Permission: "workflows.workflows.update", Query: []string{"updateMask"}, Body: workflowBody, Serve: e.patchWorkflow},
		"DELETE " + workflow:                 {ID: "projects.locations.workflows.delete", Permission: "workflows.workflows.delete", Serve: e.deleteWorkflow},
		"GET " + workflow + ":listRevisions": {ID: "projects.locations.workflows.listRevisions", Permission: "workflows.workflows.listRevision", Query: []string{"pageSize", "pageToken"}, Serve: e.listRevisions},
	})}
	e.executing = rest.API{Name: "Workflow Executions", Prefix: ExecutionsPrefix, Config: host, ValidID: validID, Unserved: map[string]string{
		"GET " + execution + ":exportData":             "The simulator does not export the data of an execution. Read the execution and its step entries.",
		"GET " + execution + "/callbacks":              "The simulator has no callback endpoints for a workflow.",
		"POST " + workflow + ":triggerPubsubExecution": "Only Eventarc calls this method.",
	}, Methods: map[string]rest.Method{
		"POST " + workflow + "/executions":              {ID: "projects.locations.workflows.executions.create", Permission: "workflows.executions.create", Body: executionBody, Serve: e.createExecution},
		"GET " + workflow + "/executions":               {ID: "projects.locations.workflows.executions.list", Permission: "workflows.executions.list", Query: []string{"pageSize", "pageToken", "view"}, Serve: e.listExecutions},
		"GET " + execution:                              {ID: "projects.locations.workflows.executions.get", Permission: "workflows.executions.get", Query: []string{"view"}, Serve: e.getExecution},
		"POST " + execution + ":cancel":                 {ID: "projects.locations.workflows.executions.cancel", Permission: "workflows.executions.cancel", Body: 1 << 10, Serve: e.cancelExecution},
		"POST " + execution + ":deleteExecutionHistory": {ID: "projects.locations.workflows.executions.deleteExecutionHistory", Permission: "workflows.executions.cancel", Body: 1 << 10, Serve: e.deleteHistory},
		"GET " + execution + "/stepEntries":             {ID: "projects.locations.workflows.executions.stepEntries.list", Permission: "workflows.stepEntries.list", Query: []string{"pageSize", "pageToken"}, Serve: e.listSteps},
		"GET " + execution + "/stepEntries/*":           {ID: "projects.locations.workflows.executions.stepEntries.get", Permission: "workflows.stepEntries.get", Serve: e.getStep},
	}}
	if err := errors.Join(e.deploy.Check(), e.executing.Check()); err != nil {
		return nil, err
	}
	return e, e.region.Prepare(schema)
}

// Handler returns the API of a path, nil when it is not one of these.
func (e *Engine) Handler(path string) http.Handler {
	switch {
	case strings.HasPrefix(path, Prefix):
		return &e.deploy
	case strings.HasPrefix(path, ExecutionsPrefix):
		return &e.executing
	}
	return nil
}

// Methods lists the served methods of both APIs.
func (e *Engine) Methods() (workflows, executions []string) {
	return e.deploy.IDs(), e.executing.IDs()
}

var (
	workflowID  = regexp.MustCompile(`^[A-Za-z]([A-Za-z0-9_-]{0,62}[A-Za-z0-9])?$`)
	executionID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	entryID     = regexp.MustCompile(`^[1-9][0-9]{0,9}$`)
	revisionID  = regexp.MustCompile(`^[0-9]{6}-[0-9a-f]{3}$`)
)

func validID(collection, id string) bool {
	if collection == "operations" {
		return regional.ValidOperation(id)
	}
	rule := map[string]*regexp.Regexp{"workflows": workflowID, "executions": executionID, "stepEntries": entryID}[collection]
	return len(id) <= 100 && rule != nil && rule.MatchString(id)
}

const unknownWorkflow = "The simulator has no service accounts, encryption keys or tags for a workflow."

// fields are what a patch can change.
var fields = []string{"description", "labels", "sourceContents", "callLogLevel", "executionHistoryLevel", "userEnvVars"}

type (
	logLevel     string
	historyLevel string
	state        string
)

func (l *logLevel) UnmarshalJSON(raw []byte) error {
	name, err := regional.Enum(raw, "callLogLevel", "CALL_LOG_LEVEL_UNSPECIFIED", "LOG_ALL_CALLS", "LOG_ERRORS_ONLY", "LOG_NONE")
	*l = logLevel(name)
	return err
}

func (l *historyLevel) UnmarshalJSON(raw []byte) error {
	name, err := regional.Enum(raw, "executionHistoryLevel", "EXECUTION_HISTORY_LEVEL_UNSPECIFIED", "EXECUTION_HISTORY_BASIC", "EXECUTION_HISTORY_DETAILED")
	*l = historyLevel(name)
	return err
}

func (s *state) UnmarshalJSON(raw []byte) error {
	name, err := regional.Enum(raw, "state", "STATE_UNSPECIFIED", "ACTIVE", "UNAVAILABLE")
	*s = state(name)
	return err
}

func checkLevels(log logLevel, history historyLevel) error {
	if log != "" && log != "LOG_NONE" {
		return rest.Invalid("The simulator has no Cloud Logging for workflows, so callLogLevel can only be LOG_NONE.")
	}
	if history == "EXECUTION_HISTORY_DETAILED" {
		return rest.Invalid("The simulator does not keep the variables of each step, so executionHistoryLevel can only be EXECUTION_HISTORY_BASIC.")
	}
	return nil
}

// check refuses a workflow that the simulator cannot store or build.
func (w *workflow) check() error {
	if len(w.Description) > 4*maxDescription || utf8.RuneCountInString(w.Description) > maxDescription {
		return rest.Invalid("The description has more than %d characters.", maxDescription)
	}
	if err := checkLevels(w.CallLogLevel, w.ExecutionHistoryLevel); err != nil {
		return err
	}
	if len(w.UserEnvVars) > maxVariables {
		return rest.Invalid("A workflow has at most %d environment variables.", maxVariables)
	}
	for name, v := range w.UserEnvVars {
		if name == "" || strings.HasPrefix(name, "GOOGLE") || strings.HasPrefix(name, "WORKFLOWS") {
			return rest.Invalid("The name of an environment variable must not be empty and must not begin with GOOGLE or WORKFLOWS.")
		}
		if len(name)+1+len(v) > maxVariable {
			return rest.Invalid("An environment variable takes at most %d bytes with its name.", maxVariable)
		}
	}
	return nil
}

func compile(source string) error {
	if source == "" {
		return rest.Invalid("sourceContents is required.")
	}
	if _, err := build(source); err != nil {
		var refused *buildError
		if errors.As(err, &refused) {
			return rest.Invalid("%s", refused.Error())
		}
		return err
	}
	return nil
}

func (e *Engine) createWorkflow(q *rest.Request) (any, error) {
	location, id := q.IDs[0], q.Query.Get("workflowId")
	if !validID("workflows", id) {
		return nil, rest.Invalid("workflowId must have 1 to 64 letters, digits, underscores and hyphens. It begins with a letter and ends with a letter or a digit.")
	}
	var w workflow
	if err := q.Decode("Workflow", unknownWorkflow, &w); err != nil {
		return nil, err
	}
	if err := w.check(); err != nil {
		return nil, err
	}
	if err := compile(w.SourceContents); err != nil {
		return nil, err
	}
	var reply json.RawMessage
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		var exists bool
		var count int
		if err := tx.QueryRow("SELECT COUNT(*), TOTAL(location=? AND id=?)>0 FROM gcp_workflows WHERE project=?", location, id, e.config.Project).Scan(&count, &exists); err != nil {
			return err
		}
		if exists {
			return rest.Exists("The workflow %s already exists.", e.region.Resource(location, "workflows", id))
		}
		if count >= maxWorkflows {
			return rest.Exhausted("The simulator holds at most %d workflows.", maxWorkflows)
		}
		w.id, w.Name, w.State = id, e.region.Resource(location, "workflows", id), "ACTIVE"
		w.CreateTime = rest.Stamp(q.Now)
		w.UpdateTime = w.CreateTime
		if _, err := tx.Exec("INSERT INTO gcp_workflows(project,location,id,description,labels,log_level,history_level,revision,created,updated) VALUES(?,?,?,?,?,?,?,0,?,?)",
			e.config.Project, location, id, w.Description, toJSON(w.Labels), w.CallLogLevel, w.ExecutionHistoryLevel, w.CreateTime, w.UpdateTime); err != nil {
			return err
		}
		if err := e.revise(tx, location, &w, 1); err != nil {
			return err
		}
		var err error
		reply, err = e.report(tx, location, "create", w.Name, "google.cloud.workflows.v1.Workflow", w)
		return err
	})
	return reply, err
}

func (e *Engine) patchWorkflow(q *rest.Request) (any, error) {
	location, id := q.IDs[0], q.IDs[1]
	var given workflow
	if err := q.Decode("Workflow", unknownWorkflow, &given); err != nil {
		return nil, err
	}
	// Building takes the most time, so it comes before the transaction.
	if given.SourceContents != "" {
		if err := compile(given.SourceContents); err != nil {
			return nil, err
		}
	}
	mask := q.Query.Get("updateMask")
	if mask == "" {
		mask = strings.Join(fields, ",")
	}
	var reply json.RawMessage
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		stored, err := e.workflow(tx, location, id)
		if err != nil {
			return err
		}
		var w workflow
		if err := rest.Merge(mask, fields, stored, given, &w); err != nil {
			return err
		}
		if w.SourceContents == "" {
			return rest.Invalid("sourceContents is required.")
		}
		if err := w.check(); err != nil {
			return err
		}
		w.id, w.revision, w.UpdateTime = id, stored.revision, rest.Stamp(q.Now)
		if err := exactlyOne(tx.Exec("UPDATE gcp_workflows SET description=?, labels=?, log_level=?, history_level=?, updated=? WHERE project=? AND location=? AND id=?",
			w.Description, toJSON(w.Labels), w.CallLogLevel, w.ExecutionHistoryLevel, w.UpdateTime, e.config.Project, location, id)); err != nil {
			return err
		}
		if w.SourceContents != stored.SourceContents || toJSON(w.UserEnvVars) != toJSON(stored.UserEnvVars) {
			var ordinal int
			if _, err := fmt.Sscanf(stored.RevisionID, "%06d-", &ordinal); err != nil {
				return err
			}
			if err := e.revise(tx, location, &w, ordinal+1); err != nil {
				return err
			}
		}
		reply, err = e.report(tx, location, "update", w.Name, "google.cloud.workflows.v1.Workflow", w)
		return err
	})
	return reply, err
}

func (e *Engine) deleteWorkflow(q *rest.Request) (any, error) {
	location, id := q.IDs[0], q.IDs[1]
	var reply json.RawMessage
	var stopped []int64
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		left, err := e.executions(tx, location, id, false, "ended=''")
		if err != nil {
			return err
		}
		for _, x := range left {
			stopped = append(stopped, x.seq)
		}
		err = exactlyOne(tx.Exec("DELETE FROM gcp_workflows WHERE project=? AND location=? AND id=?", e.config.Project, location, id))
		if errors.Is(err, errEnded) {
			return rest.NotFound("The workflow %s does not exist.", e.region.Resource(location, "workflows", id))
		}
		if err != nil {
			return err
		}
		reply, err = e.report(tx, location, "delete", e.region.Resource(location, "workflows", id), "google.protobuf.Empty", struct{}{})
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, seq := range stopped {
		e.halt(seq)
	}
	return reply, nil
}

func (e *Engine) read(ctx context.Context, work func(*sql.Tx) error) error {
	return e.region.Transact(ctx, work)
}

func (e *Engine) listWorkflows(q *rest.Request) (any, error) {
	var all []workflow
	err := e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		all, err = e.workflows(tx, q.IDs[0], "r.seq=w.revision ORDER BY w.id")
		return err
	})
	if err != nil {
		return nil, err
	}
	return rest.List(q, "workflows", maxWorkflows, all, func(w workflow) string { return w.id })
}

func (e *Engine) getWorkflow(q *rest.Request) (any, error) {
	revision, asked := q.Query["revisionId"]
	if asked && (len(revision[0]) > 16 || !revisionID.MatchString(revision[0])) {
		return nil, rest.Invalid("revisionId must be the ID of a revision, such as 000001-a4d.")
	}
	var w workflow
	err := e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		if w, err = e.workflow(tx, q.IDs[0], q.IDs[1]); err != nil || !asked {
			return err
		}
		found, err := e.workflows(tx, q.IDs[0], "w.id=? AND r.id=?", q.IDs[1], revision[0])
		if err == nil && len(found) == 0 {
			err = rest.NotFound("The revision %s of the workflow %s does not exist.", revision[0], w.Name)
		}
		if err == nil {
			w = found[0]
		}
		return err
	})
	return w, err
}

func (e *Engine) listRevisions(q *rest.Request) (any, error) {
	var all []workflow
	err := e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		if _, err := e.workflow(tx, q.IDs[0], q.IDs[1]); err != nil {
			return err
		}
		all, err = e.workflows(tx, q.IDs[0], "w.id=? ORDER BY r.seq DESC", q.IDs[1])
		return err
	})
	if err != nil {
		return nil, err
	}
	return rest.List(q, "workflows", 100, all, func(w workflow) string { return regional.NewestFirst(w.revision) })
}

func (e *Engine) createExecution(q *rest.Request) (any, error) {
	var x Execution
	if err := q.Decode("Execution", "It is not a member of an execution, or the simulator does not have it.", &x); err != nil {
		return nil, err
	}
	// What the service sets itself is not read.
	x = Execution{Argument: x.Argument, Labels: x.Labels, CallLogLevel: x.CallLogLevel, ExecutionHistoryLevel: x.ExecutionHistoryLevel, Unbuffered: x.Unbuffered}
	if err := checkLevels(x.CallLogLevel, x.ExecutionHistoryLevel); err != nil {
		return nil, err
	}
	if err := CheckArgument(x.Argument); err != nil {
		return nil, err
	}
	err := e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		x, err = e.Start(tx, q.IDs[0], q.IDs[1], x)
		return err
	})
	if err != nil {
		return nil, err
	}
	e.Notify()
	return x, nil
}

// fullView reads the view of a request. standard is the one without it.
func fullView(q *rest.Request, standard bool) (bool, error) {
	text := q.Query.Get("view")
	if text != "" && (text[0] < '0' || text[0] > '9') {
		text = strconv.Quote(text)
	}
	name, err := rest.Enum(json.RawMessage(text), "view", []string{"EXECUTION_VIEW_UNSPECIFIED", "BASIC", "FULL"})
	return name == "FULL" || standard && name != "BASIC", err
}

func (e *Engine) listExecutions(q *rest.Request) (any, error) {
	full, err := fullView(q, false)
	if err != nil {
		return nil, err
	}
	var all []Execution
	err = e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		if _, err := e.workflow(tx, q.IDs[0], q.IDs[1]); err != nil {
			return err
		}
		all, err = e.executions(tx, q.IDs[0], q.IDs[1], full, "1 ORDER BY seq DESC")
		return err
	})
	if err != nil {
		return nil, err
	}
	return rest.List(q, "executions", 100, all, func(x Execution) string { return regional.NewestFirst(x.seq) })
}

func (e *Engine) getExecution(q *rest.Request) (any, error) {
	full, err := fullView(q, true)
	if err != nil {
		return nil, err
	}
	var x Execution
	err = e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		x, err = e.execution(tx, q.IDs[0], q.IDs[1], q.IDs[2], full)
		return err
	})
	return x, err
}

func (e *Engine) cancelExecution(q *rest.Request) (any, error) {
	if err := q.Decode("CancelExecutionRequest", "It has no members.", &struct{}{}); err != nil {
		return nil, err
	}
	var x Execution
	err := e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		if x, err = e.execution(tx, q.IDs[0], q.IDs[1], q.IDs[2], false); err != nil {
			return err
		}
		if x.EndTime != "" {
			return rest.FailedPrecondition("The execution is %s and cannot be cancelled.", x.State)
		}
		if err := e.finish(tx, x.seq, outcome{state: "CANCELLED"}); err != nil {
			return err
		}
		x, err = e.execution(tx, q.IDs[0], q.IDs[1], q.IDs[2], true)
		return err
	})
	if err != nil {
		return nil, err
	}
	e.halt(x.seq)
	e.Notify()
	return x, nil
}

func (e *Engine) deleteHistory(q *rest.Request) (any, error) {
	if err := q.Decode("DeleteExecutionHistoryRequest", "It has no members.", &struct{}{}); err != nil {
		return nil, err
	}
	return struct{}{}, e.region.Transact(q.Context, func(tx *sql.Tx) error {
		x, err := e.execution(tx, q.IDs[0], q.IDs[1], q.IDs[2], false)
		if err != nil {
			return err
		}
		if x.EndTime == "" {
			return rest.FailedPrecondition("The execution is %s. Its history can be deleted when it has ended.", x.State)
		}
		_, err = tx.Exec("DELETE FROM gcp_workflows_steps WHERE execution=?", x.seq)
		return err
	})
}

func (e *Engine) steps(q *rest.Request) (all []stepEntry, err error) {
	err = e.region.Transact(q.Context, func(tx *sql.Tx) error {
		x, err := e.execution(tx, q.IDs[0], q.IDs[1], q.IDs[2], false)
		if err != nil {
			return err
		}
		all, err = e.history(tx, x)
		return err
	})
	return all, err
}

func (e *Engine) listSteps(q *rest.Request) (any, error) {
	all, err := e.steps(q)
	if err != nil {
		return nil, err
	}
	reply, err := rest.List(q, "stepEntries", maxEntries, all, func(s stepEntry) string { return fmt.Sprintf("%010d", s.number) })
	if members, ok := reply.(map[string]any); ok && len(all) > 0 {
		members["totalSize"] = len(all)
	}
	return reply, err
}

func (e *Engine) getStep(q *rest.Request) (any, error) {
	all, err := e.steps(q)
	if err != nil {
		return nil, err
	}
	for _, s := range all {
		if s.EntryID == q.IDs[3] {
			return s, nil
		}
	}
	return nil, rest.NotFound("The execution has no step entry %s in its history.", q.IDs[3])
}
