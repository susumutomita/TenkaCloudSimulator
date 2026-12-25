package workflows

import (
	"cmp"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/regional"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// An execution without an end is what is left to run. Its seed and the times at
// which its waits ended are all that a run needs to repeat itself after a stop,
// up to the wait where it was. saved counts the waits whose history is stored.
const schema = `CREATE TABLE IF NOT EXISTS gcp_workflows(
 project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, description TEXT NOT NULL, labels TEXT NOT NULL,
 log_level TEXT NOT NULL, history_level TEXT NOT NULL, revision INTEGER NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL,
 PRIMARY KEY(project, location, id));
CREATE TABLE IF NOT EXISTS gcp_workflows_revisions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, workflow TEXT NOT NULL, id TEXT NOT NULL,
 source TEXT NOT NULL, environment TEXT NOT NULL, created TEXT NOT NULL,
 FOREIGN KEY(project, location, workflow) REFERENCES gcp_workflows(project, location, id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS gcp_workflows_revisions_of ON gcp_workflows_revisions(project, location, workflow);
CREATE TABLE IF NOT EXISTS gcp_workflows_executions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, workflow TEXT NOT NULL, id TEXT NOT NULL UNIQUE,
 revision INTEGER NOT NULL, revision_id TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('QUEUED','ACTIVE','SUCCEEDED','FAILED','CANCELLED')),
 argument TEXT NOT NULL, labels TEXT NOT NULL, log_level TEXT NOT NULL, history_level TEXT NOT NULL, unbuffered INTEGER NOT NULL,
 created TEXT NOT NULL, started TEXT NOT NULL DEFAULT '', ended TEXT NOT NULL DEFAULT '',
 result TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '',
 seed BLOB NOT NULL, saved INTEGER NOT NULL DEFAULT 0, attempts INTEGER NOT NULL DEFAULT 0, size INTEGER NOT NULL,
 FOREIGN KEY(project, location, workflow) REFERENCES gcp_workflows(project, location, id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS gcp_workflows_executions_of ON gcp_workflows_executions(project, location, workflow);
CREATE INDEX IF NOT EXISTS gcp_workflows_executions_left ON gcp_workflows_executions(project, seq) WHERE ended='';
CREATE TABLE IF NOT EXISTS gcp_workflows_waits(
 execution INTEGER NOT NULL REFERENCES gcp_workflows_executions(seq) ON DELETE CASCADE, number INTEGER NOT NULL, ended INTEGER NOT NULL,
 PRIMARY KEY(execution, number)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS gcp_workflows_steps(
 execution INTEGER NOT NULL REFERENCES gcp_workflows_executions(seq) ON DELETE CASCADE, entry INTEGER NOT NULL,
 parent INTEGER NOT NULL, previous INTEGER NOT NULL, routine TEXT NOT NULL, step TEXT NOT NULL, kind TEXT NOT NULL, state TEXT NOT NULL,
 created TEXT NOT NULL, updated TEXT NOT NULL, thread TEXT NOT NULL, progress TEXT NOT NULL, number INTEGER NOT NULL, exception TEXT NOT NULL,
 PRIMARY KEY(execution, entry)) WITHOUT ROWID`

const (
	maxWorkflows  = 100
	maxRevisions  = 20      // of a workflow
	maxSources    = 4 << 20 // bytes of all revisions with their variables
	maxActive     = 10
	maxQueued     = 100
	maxArguments  = 8 << 20 // bytes of the executions that are left to run
	maxExecutions = 200     // that ended
	maxHistory    = 16 << 20
	stepSize      = 200 // about what a row of the history takes without its texts
)

func (e *Engine) stamp() string { return rest.Stamp(e.config.Now()) }

func toJSON(v any) string {
	raw, _ := json.Marshal(v) // Only maps of texts and structs of them come here.
	return string(raw)
}

func newUUID() string {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	raw[6], raw[8] = raw[6]&0x0F|0x40, raw[8]&0x3F|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:])
}

// Workflow is a google.cloud.workflows.v1.Workflow.
type workflow struct {
	Name                  string       `json:"name,omitempty"`
	Description           string       `json:"description,omitempty"`
	State                 state        `json:"state,omitempty"`
	RevisionID            string       `json:"revisionId,omitempty"`
	CreateTime            string       `json:"createTime,omitempty"`
	UpdateTime            string       `json:"updateTime,omitempty"`
	RevisionCreateTime    string       `json:"revisionCreateTime,omitempty"`
	Labels                rest.Labels  `json:"labels,omitempty"`
	SourceContents        string       `json:"sourceContents,omitempty"`
	CallLogLevel          logLevel     `json:"callLogLevel,omitempty"`
	ExecutionHistoryLevel historyLevel `json:"executionHistoryLevel,omitempty"`
	UserEnvVars           rest.Texts   `json:"userEnvVars,omitempty"`

	id       string
	revision int64
}

const workflowColumns = `w.id, w.description, w.labels, w.log_level, w.history_level, w.created, w.updated, r.seq, r.id, r.source, r.environment, r.created
 FROM gcp_workflows w JOIN gcp_workflows_revisions r ON r.project=w.project AND r.location=w.location AND r.workflow=w.id`

// workflows reads the workflows, or revisions of one, that where selects.
func (e *Engine) workflows(tx *sql.Tx, location, where string, args ...any) ([]workflow, error) {
	rows, err := tx.Query("SELECT "+workflowColumns+" WHERE w.project=? AND w.location=? AND "+where, append([]any{e.config.Project, location}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []workflow{}
	for rows.Next() {
		w := workflow{State: "ACTIVE"}
		var labels, environment string
		if err := rows.Scan(&w.id, &w.Description, &labels, &w.CallLogLevel, &w.ExecutionHistoryLevel, &w.CreateTime, &w.UpdateTime,
			&w.revision, &w.RevisionID, &w.SourceContents, &environment, &w.RevisionCreateTime); err != nil {
			return nil, err
		}
		if err := errors.Join(json.Unmarshal([]byte(labels), &w.Labels), json.Unmarshal([]byte(environment), &w.UserEnvVars)); err != nil {
			return nil, err
		}
		w.Name = e.region.Resource(location, "workflows", w.id)
		all = append(all, w)
	}
	return all, rows.Err()
}

func (e *Engine) workflow(tx *sql.Tx, location, id string) (workflow, error) {
	found, err := e.workflows(tx, location, "w.id=? AND r.seq=w.revision", id)
	if err == nil && len(found) == 0 {
		err = rest.NotFound("The workflow %s does not exist.", e.region.Resource(location, "workflows", id))
	}
	if err != nil {
		return workflow{}, err
	}
	return found[0], nil
}

// Exists reports whether there is a workflow.
func (e *Engine) Exists(tx *sql.Tx, location, id string) (exists bool, err error) {
	err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_workflows WHERE project=? AND location=? AND id=?)", e.config.Project, location, id).Scan(&exists)
	return exists, err
}

// revise stores a new revision of w and makes it the current one. Old revisions
// make room, except the ones that an execution still needs.
func (e *Engine) revise(tx *sql.Tx, location string, w *workflow, ordinal int) error {
	w.RevisionID = fmt.Sprintf("%06d-%s", ordinal, regional.Hex(3))
	w.RevisionCreateTime = w.UpdateTime
	made, err := tx.Exec("INSERT INTO gcp_workflows_revisions(project,location,workflow,id,source,environment,created) VALUES(?,?,?,?,?,?,?)",
		e.config.Project, location, w.id, w.RevisionID, w.SourceContents, toJSON(w.UserEnvVars), w.RevisionCreateTime)
	if err != nil {
		return err
	}
	if w.revision, err = made.LastInsertId(); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE gcp_workflows SET revision=? WHERE project=? AND location=? AND id=?", w.revision, e.config.Project, location, w.id); err != nil {
		return err
	}
	const spare = ` AND seq NOT IN (SELECT revision FROM gcp_workflows WHERE project=?1)
		AND seq NOT IN (SELECT revision FROM gcp_workflows_executions WHERE project=?1 AND ended='')`
	if _, err := tx.Exec(`DELETE FROM gcp_workflows_revisions WHERE project=?1 AND location=?2 AND workflow=?3 AND seq<=(
		SELECT seq FROM gcp_workflows_revisions WHERE project=?1 AND location=?2 AND workflow=?3 ORDER BY seq DESC LIMIT 1 OFFSET ?4)`+spare,
		e.config.Project, location, w.id, maxRevisions); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM gcp_workflows_revisions WHERE seq IN (SELECT seq FROM (
		SELECT seq, SUM(octet_length(source)+octet_length(environment)) OVER (ORDER BY seq DESC) AS total FROM gcp_workflows_revisions WHERE project=?1) WHERE total>?2)`+spare,
		e.config.Project, maxSources); err != nil {
		return err
	}
	var total int64
	if err := tx.QueryRow("SELECT COALESCE(SUM(octet_length(source)+octet_length(environment)),0) FROM gcp_workflows_revisions WHERE project=?", e.config.Project).Scan(&total); err != nil {
		return err
	}
	if total > maxSources {
		return rest.Exhausted("The workflows of the simulator hold at most %d bytes of source and environment variables in all.", maxSources)
	}
	return nil
}

// report records the operation of a change.
func (e *Engine) report(tx *sql.Tx, location, verb, target, kind string, response any) (json.RawMessage, error) {
	return e.region.Done(tx, location, regional.Change{Verb: verb, Target: target, Kind: kind, Response: response, More: map[string]any{"apiVersion": "v1"}})
}

// Execution is a google.cloud.workflows.executions.v1.Execution.
type Execution struct {
	Name                  string       `json:"name,omitempty"`
	CreateTime            string       `json:"createTime,omitempty"`
	StartTime             string       `json:"startTime,omitempty"`
	EndTime               string       `json:"endTime,omitempty"`
	Duration              string       `json:"duration,omitempty"`
	State                 string       `json:"state,omitempty"`
	Argument              string       `json:"argument,omitempty"`
	Result                string       `json:"result,omitempty"`
	Error                 *failure     `json:"error,omitempty"`
	WorkflowRevisionID    string       `json:"workflowRevisionId,omitempty"`
	CallLogLevel          logLevel     `json:"callLogLevel,omitempty"`
	Status                *status      `json:"status,omitempty"`
	Labels                rest.Labels  `json:"labels,omitempty"`
	Unbuffered            bool         `json:"disableConcurrencyQuotaOverflowBuffering,omitempty"`
	ExecutionHistoryLevel historyLevel `json:"executionHistoryLevel,omitempty"`

	seq int64
	id  string
}

// failure is an Error: why an execution failed.
type failure struct {
	Payload    string `json:"payload"`
	Context    string `json:"context,omitempty"`
	StackTrace *trace `json:"stackTrace,omitempty"`
}

type trace struct {
	Elements []traceElement `json:"elements"`
}

type traceElement struct {
	Step     string `json:"step"`
	Routine  string `json:"routine"`
	Position struct {
		Line   string `json:"line,omitempty"`
		Column string `json:"column,omitempty"`
		Length string `json:"length,omitempty"`
	} `json:"position"`
}

type status struct {
	CurrentSteps []stepName `json:"currentSteps"`
}

type stepName struct {
	Routine string `json:"routine"`
	Step    string `json:"step"`
}

// Limited to what the basic view has when full is false.
const (
	basicColumns = "seq, id, created, started, ended, state, revision_id"
	fullColumns  = basicColumns + ", argument, result, error, status, labels, log_level, history_level, unbuffered"
)

func (e *Engine) executions(tx *sql.Tx, location, workflow string, full bool, where string, args ...any) ([]Execution, error) {
	columns := basicColumns
	if full {
		columns = fullColumns
	}
	rows, err := tx.Query("SELECT "+columns+" FROM gcp_workflows_executions WHERE project=? AND location=? AND workflow=? AND "+where,
		append([]any{e.config.Project, location, workflow}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []Execution{}
	for rows.Next() {
		var x Execution
		var failed, current, labels string
		into := []any{&x.seq, &x.id, &x.CreateTime, &x.StartTime, &x.EndTime, &x.State, &x.WorkflowRevisionID}
		if full {
			into = append(into, &x.Argument, &x.Result, &failed, &current, &labels, &x.CallLogLevel, &x.ExecutionHistoryLevel, &x.Unbuffered)
		}
		if err := rows.Scan(into...); err != nil {
			return nil, err
		}
		x.Name = e.region.Resource(location, "workflows", workflow) + "/executions/" + x.id
		if x.EndTime != "" && x.StartTime != "" {
			began, first := time.Parse(time.RFC3339Nano, x.StartTime)
			ended, second := time.Parse(time.RFC3339Nano, x.EndTime)
			if err := errors.Join(first, second); err != nil {
				return nil, err
			}
			raw, err := rest.Duration(max(ended.Sub(began), 0)).MarshalJSON()
			if err != nil {
				return nil, err
			}
			x.Duration, _ = strconv.Unquote(string(raw))
		}
		for text, into := range map[string]any{failed: &x.Error, current: &x.Status, labels: &x.Labels} {
			if text != "" {
				if err := json.Unmarshal([]byte(text), into); err != nil {
					return nil, err
				}
			}
		}
		all = append(all, x)
	}
	return all, rows.Err()
}

func (e *Engine) execution(tx *sql.Tx, location, workflow, id string, full bool) (Execution, error) {
	found, err := e.executions(tx, location, workflow, full, "id=?", id)
	if err == nil && len(found) == 0 {
		err = rest.NotFound("The execution %s/executions/%s does not exist.", e.region.Resource(location, "workflows", workflow), id)
	}
	if err != nil {
		return Execution{}, err
	}
	return found[0], nil
}

// Start creates an execution of a workflow in tx. The caller calls Notify when
// tx is committed. x has the argument, a JSON text that CheckArgument accepted.
func (e *Engine) Start(tx *sql.Tx, location, id string, x Execution) (Execution, error) {
	w, err := e.workflow(tx, location, id)
	if err != nil {
		return x, err
	}
	var active, queued, waiting int64
	if err := tx.QueryRow("SELECT TOTAL(state='ACTIVE'), TOTAL(state='QUEUED'), COALESCE(SUM(length(CAST(argument AS BLOB))),0) FROM gcp_workflows_executions WHERE project=? AND ended=''",
		e.config.Project).Scan(&active, &queued, &waiting); err != nil {
		return x, err
	}
	x.State = "ACTIVE"
	x.CreateTime = e.stamp()
	x.StartTime = x.CreateTime
	if active >= maxActive {
		x.State, x.StartTime = "QUEUED", ""
	}
	switch {
	case x.State == "QUEUED" && x.Unbuffered:
		return x, rest.Exhausted("%d executions are active, as many as the simulator runs at once, and the execution must not wait.", maxActive)
	case queued >= maxQueued:
		return x, rest.Exhausted("%d executions wait, as many as the simulator keeps.", maxQueued)
	case waiting+int64(len(x.Argument)) > maxArguments:
		return x, rest.Exhausted("The arguments of the executions that did not end are larger than the limit of the simulator, %d bytes in all.", maxArguments)
	}
	if x.Labels == nil {
		x.Labels = w.Labels
	}
	x.CallLogLevel, x.ExecutionHistoryLevel = cmp.Or(x.CallLogLevel, w.CallLogLevel), cmp.Or(x.ExecutionHistoryLevel, w.ExecutionHistoryLevel)
	x.WorkflowRevisionID, x.id = w.RevisionID, newUUID()
	x.Name = w.Name + "/executions/" + x.id
	seed := make([]byte, 32)
	_, _ = rand.Read(seed)
	_, err = tx.Exec(`INSERT INTO gcp_workflows_executions(project,location,workflow,id,revision,revision_id,state,argument,labels,log_level,history_level,unbuffered,created,started,seed,size)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, e.config.Project, location, id, x.id, w.revision, w.RevisionID, x.State, x.Argument, toJSON(x.Labels),
		x.CallLogLevel, x.ExecutionHistoryLevel, x.Unbuffered, x.CreateTime, x.StartTime, seed, len(x.Argument)+len(toJSON(x.Labels)))
	return x, err
}

// CheckArgument refuses an argument that no execution can take.
func CheckArgument(text string) error {
	if len(text) > maxData {
		return rest.Invalid("The argument is larger than %d bytes.", maxData)
	}
	if text == "" {
		return nil
	}
	if _, err := decodeJSON([]byte(text)); err != nil {
		return rest.Invalid("The argument must be a JSON text: %v.", err)
	}
	return nil
}

// outcome is how an execution ends.
type outcome struct {
	state, result string
	failure       *failure
}

// errEnded is that an execution is not active any more: it was cancelled, or
// deleted with its workflow.
var errEnded = errors.New("the execution ended")

// finish ends an active execution in tx and makes room in the history.
func (e *Engine) finish(tx *sql.Tx, seq int64, how outcome) error {
	failed := ""
	if how.failure != nil {
		failed = toJSON(how.failure)
	}
	now := e.stamp()
	if err := exactlyOne(tx.Exec(`UPDATE gcp_workflows_executions SET state=?, result=?, error=?, ended=?,
		size=size+?+(SELECT COALESCE(SUM(?+octet_length(routine)+octet_length(step)+octet_length(exception)),0) FROM gcp_workflows_steps WHERE execution=seq) WHERE seq=? AND ended=''`,
		how.state, how.result, failed, now, len(how.result)+len(failed), stepSize, seq)); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE gcp_workflows_steps SET state='STATE_CANCELLED', updated=? WHERE execution=? AND state='STATE_IN_PROGRESS'", now, seq); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM gcp_workflows_waits WHERE execution=?", seq); err != nil {
		return err
	}
	// The ones that ended last stay, however early they were created, and always
	// this one. Without the Z, the texts of the times sort like the times.
	_, err := tx.Exec(`DELETE FROM gcp_workflows_executions WHERE seq<>?1 AND seq IN (SELECT seq FROM (
		SELECT seq, ROW_NUMBER() OVER last AS place, SUM(size) OVER last AS total FROM gcp_workflows_executions WHERE project=?2 AND ended<>''
		WINDOW last AS (ORDER BY rtrim(ended,'Z') DESC, seq DESC)) WHERE place>?3 OR total>?4)`, seq, e.config.Project, maxExecutions, maxHistory)
	return err
}

func exactlyOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, errEnded)
	}
	return nil
}

// keep stores the steps that changed, and where the execution is.
func keep(tx *sql.Tx, seq int64, m *machine) error {
	for _, s := range m.entries {
		if !s.changed {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO gcp_workflows_steps(execution,entry,parent,previous,routine,step,kind,state,created,updated,thread,progress,number,exception)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(execution,entry) DO UPDATE SET state=excluded.state, updated=excluded.updated, exception=excluded.exception`,
			seq, s.id, s.parent, s.previous, s.routine, s.step, s.kind, s.state, rest.Stamp(s.created), rest.Stamp(s.updated), s.thread, s.progress, s.number, s.exception); err != nil {
			return err
		}
	}
	current := toJSON(status{[]stepName{{m.current.routine, m.current.step}}})
	return exactlyOne(tx.Exec("UPDATE gcp_workflows_executions SET status=? WHERE seq=? AND ended=''", current, seq))
}

// stepEntry is a StepEntry.
type stepEntry struct {
	Name           string         `json:"name"`
	CreateTime     string         `json:"createTime"`
	UpdateTime     string         `json:"updateTime"`
	Routine        string         `json:"routine"`
	Step           string         `json:"step"`
	StepType       string         `json:"stepType"`
	State          string         `json:"state"`
	EntryID        string         `json:"entryId"`
	Exception      *exception     `json:"exception,omitempty"`
	NavigationInfo navigation     `json:"navigationInfo"`
	Metadata       *entryMetadata `json:"stepEntryMetadata,omitempty"`

	number int64
}

type exception struct {
	Payload string `json:"payload"`
}

type navigation struct {
	Parent   string   `json:"parent,omitempty"`
	Next     string   `json:"next,omitempty"`
	Previous string   `json:"previous,omitempty"`
	Children []string `json:"children,omitempty"`
}

type entryMetadata struct {
	ThreadID       string `json:"threadId,omitempty"`
	ProgressNumber string `json:"progressNumber,omitempty"`
	ProgressType   string `json:"progressType,omitempty"`
}

// history reads the steps of an execution in their order.
func (e *Engine) history(tx *sql.Tx, x Execution) ([]stepEntry, error) {
	rows, err := tx.Query("SELECT entry,parent,previous,routine,step,kind,state,created,updated,thread,progress,number,exception FROM gcp_workflows_steps WHERE execution=? ORDER BY entry", x.seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all, place := []stepEntry{}, map[int64]int{}
	for rows.Next() {
		var s stepEntry
		var parent, previous, number int64
		var thread, progress, failed string
		if err := rows.Scan(&s.number, &parent, &previous, &s.Routine, &s.Step, &s.StepType, &s.State, &s.CreateTime, &s.UpdateTime, &thread, &progress, &number, &failed); err != nil {
			return nil, err
		}
		s.EntryID = strconv.FormatInt(s.number, 10)
		s.Name = x.Name + "/stepEntries/" + s.EntryID
		if failed != "" {
			s.Exception = &exception{failed}
		}
		if progress != "" {
			s.Metadata = &entryMetadata{ThreadID: thread, ProgressType: progress}
			if number > 0 {
				s.Metadata.ProgressNumber = strconv.FormatInt(number, 10)
			}
		}
		if i, ok := place[parent]; ok {
			s.NavigationInfo.Parent = all[i].EntryID
			all[i].NavigationInfo.Children = append(all[i].NavigationInfo.Children, s.EntryID)
		}
		if i, ok := place[previous]; ok {
			s.NavigationInfo.Previous = all[i].EntryID
			all[i].NavigationInfo.Next = cmp.Or(all[i].NavigationInfo.Next, s.EntryID)
		}
		place[s.number] = len(all)
		all = append(all, s)
	}
	return all, rows.Err()
}
