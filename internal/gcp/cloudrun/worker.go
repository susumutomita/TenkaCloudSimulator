package cloudrun

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"mime"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/container"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/regional"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// The states of an execution and of a task. Both end in one of the others.
const (
	active    = "ACTIVE"
	waiting   = "PENDING"
	busy      = "RUNNING"
	done      = "SUCCEEDED"
	broken    = "FAILED"
	withdrawn = "CANCELLED"
)

const (
	maxObjects = 200     // of a volume
	maxVolume  = 4 << 20 // bytes of a volume with its objects
)

// taskMessage is a google.cloud.run.v2.Task. No request sends one.
type taskMessage struct {
	Name               string         `json:"name"`
	UID                string         `json:"uid"`
	Generation         jsonwire.Int64 `json:"generation"`
	Labels             rest.Labels    `json:"labels,omitempty"`
	CreateTime         string         `json:"createTime"`
	ScheduledTime      string         `json:"scheduledTime,omitempty"`
	StartTime          string         `json:"startTime,omitempty"`
	CompletionTime     string         `json:"completionTime,omitempty"`
	UpdateTime         string         `json:"updateTime"`
	Job                string         `json:"job"`
	Execution          string         `json:"execution"`
	MaxRetries         int            `json:"maxRetries"`
	Timeout            rest.Duration  `json:"timeout"`
	Conditions         []condition    `json:"conditions"`
	ObservedGeneration jsonwire.Int64 `json:"observedGeneration"`
	Index              int            `json:"index"`
	Retried            int            `json:"retried,omitempty"`
	LastAttemptResult  *attemptResult `json:"lastAttemptResult,omitempty"`
	ETag               string         `json:"etag"`
}

type attemptResult struct {
	Status   *rpcStatus `json:"status,omitempty"`
	ExitCode int        `json:"exitCode,omitempty"`
}

type rpcStatus struct {
	Code    int    `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

type task struct {
	taskMessage
	index int
	state string
}

// running is an execution with what is not in its message.
type running struct {
	execution
	seq               int64
	location, job, id string
	state, operation  string
}

func (e *Engine) loadExecutions(tx *sql.Tx, where string, args ...any) ([]running, error) {
	rows, err := tx.Query("SELECT seq, location, job, id, state, operation, body FROM gcp_run_executions WHERE project=? AND "+where+" ORDER BY seq", append([]any{e.config.Project}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []running{}
	for rows.Next() {
		var x running
		var body string
		if err := rows.Scan(&x.seq, &x.location, &x.job, &x.id, &x.state, &x.operation, &body); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(body), &x.execution); err != nil {
			return nil, err
		}
		all = append(all, x)
	}
	return all, rows.Err()
}

func loadTasks(tx *sql.Tx, seq int64) ([]task, error) {
	rows, err := tx.Query("SELECT task, state, body FROM gcp_run_tasks WHERE execution=? ORDER BY task", seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []task{}
	for rows.Next() {
		var t task
		var body string
		if err := rows.Scan(&t.index, &t.state, &body); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(body), &t.taskMessage); err != nil {
			return nil, err
		}
		all = append(all, t)
	}
	return all, rows.Err()
}

// saveTask writes a task in its state.
func (e *Engine) saveTask(tx *sql.Tx, x *running, t *task, now time.Time) error {
	at, m := rest.Stamp(now), &t.taskMessage
	if m.Name == "" {
		m.Name, m.UID, m.CreateTime, m.ScheduledTime = fmt.Sprintf("%s/tasks/%s-task%d", x.Name, x.id, t.index), uid(), at, at
		m.Generation, m.ObservedGeneration, m.Labels, m.Job, m.Execution, m.Index = 1, 1, x.Labels, x.Job, x.Name, t.index
		m.MaxRetries, m.Timeout = *x.Template.MaxRetries, x.Template.Timeout
	}
	completed := condition{Type: "Completed", LastTransitionTime: at}
	switch t.state {
	case waiting:
		completed.State = pending
	case busy:
		completed.State = reconciling
	case done:
		completed.State = succeeded
	case broken:
		completed.State, completed.Severity, completed.ExecutionReason, completed.Message = failed, "ERROR", "NON_ZERO_EXIT_CODE", m.LastAttemptResult.Status.Message
	case withdrawn:
		completed.State, completed.Severity, completed.ExecutionReason, completed.Message = failed, "ERROR", "CANCELLED", "The execution was cancelled."
	}
	m.Conditions, m.UpdateTime, m.ETag = []condition{completed}, at, etag()
	if t.state == done || t.state == broken || t.state == withdrawn {
		m.CompletionTime = at
	}
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO gcp_run_tasks(execution,task,state,body) VALUES(?,?,?,?) ON CONFLICT(execution,task) DO UPDATE SET state=excluded.state, body=excluded.body", x.seq, t.index, t.state, string(body))
	return err
}

// saveExecution writes an execution as its tasks say. It ends with the last of
// them, and so do the job's reference to it and the operation that began it.
func (e *Engine) saveExecution(tx *sql.Tx, x *running, tasks []task, now time.Time) error {
	at, count := rest.Stamp(now), map[string]int{}
	x.RetriedCount = 0
	problem := ""
	for _, t := range tasks {
		count[t.state]++
		x.RetriedCount += t.Retried
		if t.state == broken && problem == "" {
			problem = fmt.Sprintf("Task %s failed with message: %s", short(t.Name), t.LastAttemptResult.Status.Message)
		}
	}
	x.RunningCount, x.SucceededCount, x.FailedCount, x.CancelledCount = count[busy], count[done], count[broken], count[withdrawn]
	completed, status := condition{Type: "Completed", State: reconciling, LastTransitionTime: at}, completion("EXECUTION_RUNNING")
	switch {
	case count[waiting]+count[busy] > 0:
		x.state = active
		if x.StartTime == "" && len(tasks) > count[waiting] {
			x.StartTime = at
		}
		if x.StartTime == "" {
			completed.State, status = pending, "EXECUTION_PENDING"
		}
	case count[withdrawn] > 0:
		x.state, status, problem = withdrawn, "EXECUTION_CANCELLED", "The execution was cancelled."
		completed.State, completed.Severity, completed.ExecutionReason, completed.Message = failed, "ERROR", "CANCELLED", problem
	case count[broken] > 0:
		x.state, status = broken, "EXECUTION_FAILED"
		completed.State, completed.Severity, completed.ExecutionReason, completed.Message = failed, "ERROR", "NON_ZERO_EXIT_CODE", problem
	default:
		x.state, status, completed.State = done, "EXECUTION_SUCCEEDED", succeeded
	}
	x.Reconciling = x.state == active
	if !x.Reconciling {
		x.CompletionTime = at
	}
	x.Conditions, x.UpdateTime, x.ETag = []condition{completed}, at, etag()
	body, err := json.Marshal(x.execution)
	if err != nil {
		return err
	}
	if x.seq == 0 {
		result, err := tx.Exec("INSERT INTO gcp_run_executions(project,location,job,id,state,operation,body) VALUES(?,?,?,?,?,'',?)", e.config.Project, x.location, x.job, x.id, x.state, string(body))
		if err != nil {
			return err
		}
		x.seq, err = result.LastInsertId()
		return err
	}
	if _, err := tx.Exec("UPDATE gcp_run_executions SET state=?, body=? WHERE seq=?", x.state, string(body), x.seq); err != nil {
		return err
	}
	j, err := e.loadJob(tx, x.location, x.job)
	if err != nil {
		return err
	}
	if latest := j.LatestCreatedExecution; latest != nil && latest.Name == x.Name {
		latest.CompletionStatus, latest.CompletionTime = status, x.CompletionTime
		if err := e.saveJob(tx, x.location, x.job, &j); err != nil {
			return err
		}
	}
	return e.saveOperation(tx, x, problem)
}

// saveOperation reports the execution in the operation of jobs.run.
func (e *Engine) saveOperation(tx *sql.Tx, x *running, problem string) error {
	if x.operation == "" {
		return nil
	}
	message, err := regional.Message(executionKind, x.execution)
	if err != nil {
		return err
	}
	o := &regional.Operation{ID: x.operation, Metadata: message}
	switch x.state {
	case active:
	case done:
		o.Response = message
	case withdrawn:
		o.Error = &rest.Error{Status: "CANCELLED", Message: problem}
	default:
		o.Error = &rest.Error{Status: "UNKNOWN", Message: problem}
	}
	_, err = e.region.Save(tx, x.location, o)
	return err
}

// withdraw cancels the tasks that have not ended.
func (e *Engine) withdraw(tx *sql.Tx, x *running, now time.Time) error {
	tasks, err := loadTasks(tx, x.seq)
	if err != nil {
		return err
	}
	for i := range tasks {
		if t := &tasks[i]; t.state == waiting || t.state == busy {
			t.state = withdrawn
			if err := e.saveTask(tx, x, t, now); err != nil {
				return err
			}
		}
	}
	return e.saveExecution(tx, x, tasks, now)
}

// dropExecution deletes an execution, which it cancels first if it has not ended.
func (e *Engine) dropExecution(tx *sql.Tx, x *running, now time.Time) error {
	if x.state == active {
		if err := e.withdraw(tx, x, now); err != nil {
			return err
		}
	}
	_, err := tx.Exec("DELETE FROM gcp_run_executions WHERE seq=?", x.seq)
	return err
}

// currentRun lets a cancellation stop the guest of its execution.
type currentRun struct {
	execution int64
	stop      context.CancelFunc
}

func (e *Engine) stop(executions ...int64) {
	if run := e.current.Load(); run != nil && slices.Contains(executions, run.execution) {
		run.stop()
	}
}

func (e *Engine) signal() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// Run runs the tasks of the executions, one at a time and the oldest first,
// until ctx ends. A task takes turns with the other background runs of the process.
func (e *Engine) Run(ctx context.Context) {
	for ctx.Err() == nil {
		worked, err := e.runNext(ctx)
		if worked && err == nil {
			continue
		}
		var again <-chan time.Time
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("A task of a Cloud Run job could not be run", "error", err)
			}
			again = time.After(time.Second)
		}
		select {
		case <-ctx.Done():
		case <-e.wake:
		case <-again:
		}
	}
}

var errWithdrawn = errors.New("the execution was cancelled or deleted before its task began")

// attempt is one run of a task.
type attempt struct {
	x       running
	index   int
	retried int
}

// take selects the next task. A task that is still RUNNING lost its guest,
// because the worker comes here only between two runs: that attempt failed.
func (e *Engine) take(ctx context.Context) (*attempt, error) {
	var next *attempt
	err := e.region.Transact(ctx, func(tx *sql.Tx) error {
		for {
			var seq int64
			err := tx.QueryRow("SELECT seq FROM gcp_run_executions WHERE project=? AND state=? ORDER BY seq LIMIT 1", e.config.Project, active).Scan(&seq)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			found, err := e.loadExecutions(tx, "seq=?", seq)
			var tasks []task
			if err == nil {
				tasks, err = loadTasks(tx, seq)
			}
			if err != nil { // One that cannot be read must not hold back the others.
				slog.Error("A Cloud Run execution cannot be read and does not run", "execution", seq, "error", err)
				if _, err := tx.Exec("UPDATE gcp_run_executions SET state=? WHERE seq=?", broken, seq); err != nil {
					return err
				}
				continue
			}
			x := found[0]
			for i := range tasks {
				if tasks[i].state == busy {
					if err := e.conclude(tx, &x, tasks, i, ending{problem: "The simulator stopped during the attempt."}); err != nil {
						return err
					}
				}
			}
			if i := slices.IndexFunc(tasks, func(t task) bool { return t.state == waiting }); i >= 0 {
				next = &attempt{x: x, index: i, retried: tasks[i].Retried}
				return nil
			}
			if x.state == active {
				return fmt.Errorf("execution %d has no task to run and has not ended", seq)
			}
		}
	})
	return next, err
}

// ending is how an attempt ended: well, without a problem.
type ending struct {
	exit    int
	problem string
}

// conclude writes the end of the attempt of a task, which a retry may follow.
func (e *Engine) conclude(tx *sql.Tx, x *running, tasks []task, index int, end ending) error {
	t, now := &tasks[index], e.config.Now()
	t.LastAttemptResult = &attemptResult{Status: &rpcStatus{}, ExitCode: end.exit}
	switch {
	case end.problem == "":
		t.state = done
	case t.Retried < t.MaxRetries:
		t.state = waiting
		t.Retried++
		t.LastAttemptResult.Status = &rpcStatus{2, end.problem}
	default:
		t.state = broken
		t.LastAttemptResult.Status = &rpcStatus{2, end.problem}
	}
	if err := e.saveTask(tx, x, t, now); err != nil {
		return err
	}
	return e.saveExecution(tx, x, tasks, now)
}

// reread reads an execution and a task that must be in the state.
func (e *Engine) reread(tx *sql.Tx, a *attempt, state string) (running, []task, error) {
	found, err := e.loadExecutions(tx, "seq=? AND state=?", a.x.seq, active)
	if err != nil {
		return running{}, nil, err
	}
	if len(found) == 0 {
		return running{}, nil, errWithdrawn
	}
	tasks, err := loadTasks(tx, a.x.seq)
	if err == nil && (a.index >= len(tasks) || tasks[a.index].state != state) {
		err = errWithdrawn
	}
	return found[0], tasks, err
}

// runNext runs the next task and reports whether there was one. No transaction
// is open while the guest runs.
func (e *Engine) runNext(ctx context.Context) (bool, error) {
	a, err := e.take(ctx)
	if err != nil || a == nil {
		return false, err
	}
	run, stop := context.WithCancel(ctx)
	defer stop()
	e.current.Store(&currentRun{a.x.seq, stop})
	defer e.current.Store(nil)
	began := false
	begin := func() error {
		err := e.region.Transact(run, func(tx *sql.Tx) error {
			x, tasks, err := e.reread(tx, a, waiting)
			if err != nil {
				return err
			}
			tasks[a.index].state, tasks[a.index].StartTime = busy, rest.Stamp(e.config.Now())
			if err := e.saveTask(tx, &x, &tasks[a.index], e.config.Now()); err != nil {
				return err
			}
			return e.saveExecution(tx, &x, tasks, e.config.Now())
		})
		began = err == nil
		return err
	}
	volumes, problem, err := e.mount(run, &a.x.Template)
	var end ending
	switch {
	case err != nil:
	case problem != "": // The attempt fails without a run.
		err, end = begin(), ending{problem: problem}
	default:
		end, err = e.execute(ctx, run, a, volumes, begin)
	}
	if !began {
		var absent *noInterpreter
		if errors.Is(err, errWithdrawn) || run.Err() != nil {
			return true, nil
		}
		if err == nil || errors.As(err, &absent) {
			return true, err
		}
		// An attempt that cannot begin must not hold back the others.
		slog.Error("An attempt of a Cloud Run task could not begin", "task", a.x.id, "index", a.index, "error", err)
		if err := begin(); err != nil {
			return true, err
		}
		end = ending{problem: "The simulator could not start the container."}
	}
	// The end of a run is recorded even while the simulator is stopping.
	err = e.finish(context.WithoutCancel(ctx), a, volumes, end)
	if errors.Is(err, errWithdrawn) {
		err = nil
	}
	return true, err
}

// noInterpreter is a reason to try again, not one of the task.
type noInterpreter struct{ error }

func (n *noInterpreter) Unwrap() error { return n.error }

func (e *Engine) execute(ctx, run context.Context, a *attempt, volumes []mounted, begin func() error) (ending, error) {
	c := &a.x.Template.Containers[0]
	program, err := c.program("template.template.containers[0]")
	if err != nil {
		return ending{}, err
	}
	in, err := program.Runs("/tmp").Invocation()
	if err != nil {
		return ending{}, err
	}
	python, err := e.config.Python(run)
	if err != nil {
		return ending{}, &noInterpreter{err}
	}
	in.Files = container.Files(pythonruntime.NewFiles(container.MaxFiles))
	for _, v := range volumes {
		in.Files[v.path] = v.files
	}
	limit := time.Duration(a.x.Template.Timeout)
	in.Environment = c.environment(map[string]string{"CLOUD_RUN_JOB": a.x.job, "CLOUD_RUN_EXECUTION": a.x.id, "CLOUD_RUN_TASK_INDEX": strconv.Itoa(a.index),
		"CLOUD_RUN_TASK_ATTEMPT": strconv.Itoa(a.retried), "CLOUD_RUN_TASK_COUNT": strconv.Itoa(a.x.TaskCount)})
	in.Timeout, in.Answer, in.Background, in.Begin = maxRun, limit, true, begin
	result, err := python.Run(run, in)
	var end ending
	if status, exited := pythonruntime.ExitCode(err); exited {
		if end.exit = status & 0xff; end.exit != 0 {
			end.problem = fmt.Sprintf("The container exited with an error: exit code %d.", end.exit)
		}
	} else {
		switch {
		case errors.Is(err, pythonruntime.ErrAnswer), errors.Is(err, context.DeadlineExceeded):
			end.problem = fmt.Sprintf("The attempt ran over the task timeout of %s.", limit)
		case ctx.Err() != nil:
			end.problem = "The simulator stopped during the attempt."
		case run.Err() != nil || errors.Is(err, errWithdrawn):
			return end, err
		default:
			end.problem = "The sandbox stopped the container, which has 128 MiB of memory and 256 KiB for its output."
		}
	}
	if end.problem != "" {
		if logs := tail(result.Logs); logs != "" {
			end.problem += " The end of its output: " + logs
		}
		return end, err
	}
	return end, nil
}

// finish writes what the task changed in its volumes, and then its end.
func (e *Engine) finish(ctx context.Context, a *attempt, volumes []mounted, end ending) error {
	var refused error
	write := func(tx *sql.Tx) error {
		if _, _, err := e.reread(tx, a, busy); err != nil {
			return err
		}
		for _, v := range volumes {
			if err := v.write(ctx, tx, e); err != nil {
				if errors.Is(err, storage.ErrWriteRefused) || errors.Is(err, storage.ErrBucketNotFound) {
					refused = err
				}
				return err
			}
		}
		return nil
	}
	if err := e.region.Transact(ctx, write); refused != nil {
		end.problem = strings.TrimSpace(fmt.Sprintf("%s The files of the attempt could not be written to a bucket, so none of them is there: %v.", end.problem, refused))
	} else if err != nil {
		return err
	}
	return e.region.Transact(ctx, func(tx *sql.Tx) error {
		x, tasks, err := e.reread(tx, a, busy)
		if err != nil {
			return err
		}
		return e.conclude(tx, &x, tasks, a.index, end)
	})
}

// mounted is a bucket as a directory in memory.
type mounted struct {
	bucket, path string
	files        *pythonruntime.Files
	before       []string // the objects that were there
	readOnly     bool
}

// mount reads the buckets of a task. The text says why one cannot be mounted.
func (e *Engine) mount(ctx context.Context, t *taskTemplate) ([]mounted, string, error) {
	all := []mounted{}
	for _, v := range t.Volumes {
		at := slices.IndexFunc(t.Containers[0].VolumeMounts, func(m volumeMount) bool { return m.Name == v.Name })
		m := mounted{bucket: v.GCS.Bucket, path: t.Containers[0].VolumeMounts[at].MountPath, files: pythonruntime.NewFiles(maxVolume), readOnly: v.GCS.ReadOnly}
		objects, err := storage.ListProjectObjects(ctx, e.region.DB, e.config.Environment, e.config.Project, m.bucket, "")
		if errors.Is(err, storage.ErrBucketNotFound) {
			return nil, fmt.Sprintf("The volume %s cannot be mounted: the project has no bucket %s.", v.Name, m.bucket), nil
		}
		if err != nil {
			return nil, "", err
		}
		if len(objects) > maxObjects {
			return nil, fmt.Sprintf("The volume %s cannot be mounted: the bucket has more than %d objects, the limit of the simulator.", v.Name, maxObjects), nil
		}
		for _, o := range objects {
			if strings.HasSuffix(o.Name, "/") && o.Size == 0 {
				continue // It only shows a folder.
			}
			data, err := storage.ReadProjectObject(ctx, e.region.DB, e.config.Environment, e.config.Project, m.bucket, o.Name, maxVolume)
			if errors.Is(err, storage.ErrObjectNotFound) {
				continue // It was deleted since.
			}
			if err != nil && !errors.Is(err, storage.ErrObjectTooLarge) {
				return nil, "", err
			}
			if err == nil {
				err = m.files.Put(o.Name, data)
			}
			if err != nil {
				return nil, fmt.Sprintf("The volume %s cannot be mounted: the object %.200q does not fit into it. It holds %d bytes, of objects whose names are paths of files.", v.Name, o.Name, maxVolume), nil
			}
			m.before = append(m.before, o.Name)
		}
		if m.readOnly {
			m.files.Protect()
		}
		all = append(all, m)
	}
	return all, "", nil
}

// write makes the changes of the files in the bucket.
func (m *mounted) write(ctx context.Context, tx *sql.Tx, e *Engine) error {
	if m.readOnly {
		return nil
	}
	now := maps.Collect(m.files.All())
	for _, name := range m.before {
		if _, there := now[name]; !there {
			if err := storage.RemoveProjectObject(ctx, tx, e.config.Environment, e.config.Project, m.bucket, name); err != nil {
				return err
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(now)) {
		if file := now[name]; file.Written {
			kind := mime.TypeByExtension(path.Ext(name))
			if kind == "" {
				kind = "application/octet-stream"
			}
			if err := storage.WriteProjectObject(ctx, tx, e.config.Environment, e.config.Project, m.bucket, name, kind, file.Data); err != nil {
				return err
			}
		}
	}
	return nil
}
