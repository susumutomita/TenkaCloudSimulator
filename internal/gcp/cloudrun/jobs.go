package cloudrun

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/regional"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

const (
	maxJobs       = 20
	maxExecutions = 20 // of a job
	maxActive     = 20 // executions of the project that have not ended
	maxRetries    = 10
	// maxAttempts bounds the runs of an execution: its tasks with their retries.
	maxAttempts = 40
	maxVolumes  = 2
)

// job is a google.cloud.run.v2.Job.
type job struct {
	Name                   string              `json:"name,omitempty"`
	UID                    string              `json:"uid,omitempty"`
	Generation             jsonwire.Int64      `json:"generation,omitempty"`
	Labels                 rest.Labels         `json:"labels,omitempty"`
	Annotations            rest.Texts          `json:"annotations,omitempty"`
	CreateTime             string              `json:"createTime,omitempty"`
	UpdateTime             string              `json:"updateTime,omitempty"`
	DeleteTime             string              `json:"deleteTime,omitempty"`
	Creator                string              `json:"creator,omitempty"`
	LastModifier           string              `json:"lastModifier,omitempty"`
	Client                 string              `json:"client,omitempty"`
	ClientVersion          string              `json:"clientVersion,omitempty"`
	LaunchStage            launchStage         `json:"launchStage,omitempty"`
	Template               executionTemplate   `json:"template,omitzero"`
	ObservedGeneration     jsonwire.Int64      `json:"observedGeneration,omitempty"`
	TerminalCondition      *condition          `json:"terminalCondition,omitempty"`
	Conditions             []condition         `json:"conditions,omitempty"`
	ExecutionCount         int                 `json:"executionCount,omitempty"`
	LatestCreatedExecution *executionReference `json:"latestCreatedExecution,omitempty"`
	Reconciling            bool                `json:"reconciling,omitempty"`
	ETag                   string              `json:"etag,omitempty"`
}

type executionTemplate struct {
	Labels        rest.Labels  `json:"labels,omitempty"`
	Annotations   rest.Texts   `json:"annotations,omitempty"`
	Parallelism   int          `json:"parallelism,omitempty"`
	TaskCount     int          `json:"taskCount,omitempty"`
	Template      taskTemplate `json:"template,omitzero"`
	Client        string       `json:"client,omitempty"`
	ClientVersion string       `json:"clientVersion,omitempty"`
}

type taskTemplate struct {
	Containers []image       `json:"containers,omitempty"`
	Volumes    []volume      `json:"volumes,omitempty"`
	MaxRetries *int          `json:"maxRetries,omitempty"`
	Timeout    rest.Duration `json:"timeout,omitempty"`
}

type volume struct {
	Name string `json:"name,omitempty"`
	GCS  bucket `json:"gcs,omitzero"`
}

type bucket struct {
	Bucket   string `json:"bucket,omitempty"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

type executionReference struct {
	Name             string     `json:"name,omitempty"`
	CreateTime       string     `json:"createTime,omitempty"`
	CompletionTime   string     `json:"completionTime,omitempty"`
	DeleteTime       string     `json:"deleteTime,omitempty"`
	CompletionStatus completion `json:"completionStatus,omitempty"`
}

// execution is a google.cloud.run.v2.Execution. No request sends one.
type execution struct {
	Name               string         `json:"name"`
	UID                string         `json:"uid"`
	Creator            string         `json:"creator"`
	Generation         jsonwire.Int64 `json:"generation"`
	Labels             rest.Labels    `json:"labels,omitempty"`
	Annotations        rest.Texts     `json:"annotations,omitempty"`
	CreateTime         string         `json:"createTime"`
	StartTime          string         `json:"startTime,omitempty"`
	CompletionTime     string         `json:"completionTime,omitempty"`
	UpdateTime         string         `json:"updateTime"`
	DeleteTime         string         `json:"deleteTime,omitempty"`
	LaunchStage        launchStage    `json:"launchStage"`
	Job                string         `json:"job"`
	Parallelism        int            `json:"parallelism"`
	TaskCount          int            `json:"taskCount"`
	Template           taskTemplate   `json:"template"`
	Reconciling        bool           `json:"reconciling,omitempty"`
	Conditions         []condition    `json:"conditions"`
	ObservedGeneration jsonwire.Int64 `json:"observedGeneration"`
	RunningCount       int            `json:"runningCount,omitempty"`
	SucceededCount     int            `json:"succeededCount,omitempty"`
	FailedCount        int            `json:"failedCount,omitempty"`
	CancelledCount     int            `json:"cancelledCount,omitempty"`
	RetriedCount       int            `json:"retriedCount,omitempty"`
	Client             string         `json:"client,omitempty"`
	ClientVersion      string         `json:"clientVersion,omitempty"`
	ETag               string         `json:"etag"`
}

// settle refuses what the simulator cannot do and fills in the defaults.
func (j *job) settle() error {
	t := &j.Template
	task := &t.Template
	switch {
	case j.LaunchStage != "" && j.LaunchStage != generallyAvailable:
		return rest.Invalid("The simulator has no preview features, so launchStage can only be GA.")
	case len(task.Containers) != 1:
		return rest.Invalid("template.template.containers must have one container. The simulator has no sidecars.")
	}
	for _, all := range []struct {
		labels      rest.Labels
		annotations rest.Texts
		client      []string
	}{{j.Labels, j.Annotations, []string{j.Client, j.ClientVersion}}, {t.Labels, t.Annotations, []string{t.Client, t.ClientVersion}}} {
		if err := texts(all.annotations, all.client...); err != nil {
			return err
		}
		if err := ownLabels(all.labels); err != nil {
			return err
		}
	}
	j.LaunchStage = generallyAvailable
	return t.settle()
}

func (t *executionTemplate) settle() error {
	task := &t.Template
	if task.MaxRetries == nil {
		three := 3
		task.MaxRetries = &three
	}
	t.TaskCount, task.Timeout = cmp.Or(t.TaskCount, 1), cmp.Or(task.Timeout, rest.Duration(maxSeconds*time.Second))
	switch {
	case t.TaskCount < 0 || *task.MaxRetries < 0 || *task.MaxRetries > maxRetries:
		return rest.Invalid("template.taskCount must be at least 1, and template.template.maxRetries from 0 to %d.", maxRetries)
	case t.TaskCount > maxAttempts || t.TaskCount*(*task.MaxRetries+1) > maxAttempts:
		return rest.Invalid("The simulator makes at most %d attempts in an execution. taskCount %d with maxRetries %d can need more.", maxAttempts, t.TaskCount, *task.MaxRetries)
	case t.Parallelism < 0 || t.Parallelism > t.TaskCount:
		return rest.Invalid("template.parallelism must be from 0 to taskCount.")
	case task.Timeout < rest.Duration(time.Second) || task.Timeout > rest.Duration(maxSeconds*time.Second):
		return rest.Invalid("The simulator runs a task for at most %d seconds, so template.template.timeout can be from 1s to %ds.", maxSeconds, maxSeconds)
	}
	const member = "template.template.containers[0]"
	c := &task.Containers[0]
	switch {
	case len(c.Ports) > 0:
		return rest.Invalid("%s.ports: a job serves no requests.", member)
	case c.Image == "scratch":
		return rest.Invalid("%s.image: the base image of source is only for services. Mount a bucket with the source, and run it with the image python:3.12.", member)
	case c.Resources.CPUIdle != nil || c.Resources.StartupCPUBoost:
		return rest.Invalid("%s.resources: cpuIdle and startupCpuBoost are for services.", member)
	}
	if err := c.settle(member, "CLOUD_RUN_JOB", "CLOUD_RUN_EXECUTION", "CLOUD_RUN_TASK_INDEX", "CLOUD_RUN_TASK_ATTEMPT", "CLOUD_RUN_TASK_COUNT"); err != nil {
		return err
	}
	return task.mounts(member)
}

// mounts checks that every volume is mounted once, at a path of its own.
func (t *taskTemplate) mounts(member string) error {
	c := &t.Containers[0]
	if len(t.Volumes) > maxVolumes || len(c.VolumeMounts) != len(t.Volumes) {
		return rest.Invalid("template.template.volumes: the simulator takes at most %d volumes, each mounted once.", maxVolumes)
	}
	taken := []string{"/tmp"}
	for _, v := range t.Volumes {
		if len(v.Name) > 63 || !resourceID.MatchString(v.Name) || v.GCS.Bucket == "" || len(v.GCS.Bucket) > 222 {
			return rest.Invalid("template.template.volumes: a volume needs a name and gcs with a bucket. The simulator mounts only buckets of Cloud Storage.")
		}
		n := slices.IndexFunc(c.VolumeMounts, func(m volumeMount) bool { return m.Name == v.Name })
		if n < 0 {
			return rest.Invalid("%s.volumeMounts does not mount the volume %s.", member, v.Name)
		}
		at := c.VolumeMounts[n].MountPath
		if len(at) > 255 || !pythonruntime.FilesPath(at) || slices.ContainsFunc(taken, func(other string) bool {
			return strings.HasPrefix(at+"/", other+"/") || strings.HasPrefix(other+"/", at+"/")
		}) {
			return rest.Invalid("%s.volumeMounts: %.64q is not an absolute path outside /tmp, the interpreter and the other mounts.", member, at)
		}
		taken = append(taken, at)
	}
	return nil
}

func (e *Engine) loadJob(tx *sql.Tx, location, id string) (job, error) {
	var j job
	var body string
	err := tx.QueryRow("SELECT body FROM gcp_run_jobs WHERE project=? AND location=? AND id=?", e.config.Project, location, id).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return j, rest.NotFound("Resource '%s' was not found.", e.name(location, "jobs", id))
	}
	if err != nil {
		return j, err
	}
	return j, json.Unmarshal([]byte(body), &j)
}

func (e *Engine) saveJob(tx *sql.Tx, location, id string, j *job) error {
	body, err := json.Marshal(j)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO gcp_run_jobs(project,location,id,body) VALUES(?,?,?,?) ON CONFLICT(project,location,id) DO UPDATE SET body=excluded.body", e.config.Project, location, id, string(body))
	return err
}

func (e *Engine) createJob(q *rest.Request) (any, error) {
	id := q.Query.Get("jobId")
	if !validID("jobs", id) {
		return nil, rest.Invalid("jobId is required and has at most 63 lowercase letters, digits and hyphens, begins with a letter and does not end with a hyphen.")
	}
	return e.putJob(q, q.IDs[0], id, false, true)
}

func (e *Engine) patchJob(q *rest.Request) (any, error) {
	allow, _, err := flags(q)
	if err != nil {
		return nil, err
	}
	return e.putJob(q, q.IDs[0], q.IDs[1], true, allow)
}

// putJob writes the job of the body in place of the one that is there, or as a new one.
func (e *Engine) putJob(q *rest.Request, location, id string, replace, create bool) (any, error) {
	var given job
	if err := q.Decode("Job", unknownMember, &given); err != nil {
		return nil, err
	}
	if err := given.settle(); err != nil {
		return nil, err
	}
	var reply json.RawMessage
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		now := rest.Stamp(q.Now)
		before, err := e.loadJob(tx, location, id)
		switch {
		case err == nil && !replace:
			return rest.Exists("Resource '%s' already exists.", e.name(location, "jobs", id))
		case err == nil:
			if err := checkETag(given.ETag, before.ETag); err != nil {
				return err
			}
		case !isNotFound(err) || !create:
			return err
		default:
			var count int
			if err := tx.QueryRow("SELECT COUNT(*) FROM gcp_run_jobs WHERE project=?", e.config.Project).Scan(&count); err != nil {
				return err
			}
			if count >= maxJobs {
				return rest.Exhausted("The simulator holds at most %d jobs.", maxJobs)
			}
			before = job{UID: uid(), CreateTime: now, Creator: e.config.Owner}
		}
		given.Name, given.UID, given.CreateTime, given.Creator = e.name(location, "jobs", id), before.UID, before.CreateTime, before.Creator
		given.Generation = before.Generation + 1
		given.UpdateTime, given.LastModifier, given.DeleteTime, given.Reconciling, given.ETag = now, e.config.Owner, "", false, etag()
		given.ObservedGeneration, given.ExecutionCount, given.LatestCreatedExecution = given.Generation, before.ExecutionCount, before.LatestCreatedExecution
		given.TerminalCondition, given.Conditions = &condition{Type: "Ready", State: succeeded, LastTransitionTime: now}, nil
		if err := e.saveJob(tx, location, id, &given); err != nil {
			return err
		}
		if err := e.settleStore(tx); err != nil {
			return err
		}
		reply, err = e.report(tx, location, jobKind, given, nil)
		return err
	})
	return reply, err
}

func (e *Engine) getJob(q *rest.Request) (any, error) {
	var j job
	err := e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		j, err = e.loadJob(tx, q.IDs[0], q.IDs[1])
		return err
	})
	return j, err
}

func (e *Engine) listJobs(q *rest.Request) (any, error) {
	return listBodies(e, q, "jobs", 100, "SELECT id, body FROM gcp_run_jobs WHERE project=? AND location=? ORDER BY id", e.config.Project, q.IDs[0])
}

func (e *Engine) deleteJob(q *rest.Request) (any, error) {
	location, id := q.IDs[0], q.IDs[1]
	var reply json.RawMessage
	stopped := []int64{}
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		j, err := e.loadJob(tx, location, id)
		if err != nil {
			return err
		}
		if err := checkETag(q.Query.Get("etag"), j.ETag); err != nil {
			return err
		}
		all, err := e.loadExecutions(tx, "location=? AND job=?", location, id)
		if err != nil {
			return err
		}
		for _, x := range all {
			if err := e.dropExecution(tx, &x, q.Now); err != nil {
				return err
			}
			stopped = append(stopped, x.seq)
		}
		if _, err := tx.Exec("DELETE FROM gcp_run_jobs WHERE project=? AND location=? AND id=?", e.config.Project, location, id); err != nil {
			return err
		}
		j.DeleteTime = rest.Stamp(q.Now)
		reply, err = e.report(tx, location, jobKind, j, nil)
		return err
	})
	if err == nil {
		e.stop(stopped...)
	}
	return reply, err
}

// runRequest is a google.cloud.run.v2.RunJobRequest.
type runRequest struct {
	ETag      string    `json:"etag,omitempty"`
	Overrides overrides `json:"overrides,omitzero"`
}

type overrides struct {
	ContainerOverrides []containerOverride `json:"containerOverrides,omitempty"`
	TaskCount          int                 `json:"taskCount,omitempty"`
	Timeout            rest.Duration       `json:"timeout,omitempty"`
}

type containerOverride struct {
	Name      string     `json:"name,omitempty"`
	Args      []string   `json:"args,omitempty"`
	Env       []variable `json:"env,omitempty"`
	ClearArgs bool       `json:"clearArgs,omitempty"`
}

// apply changes the template of one execution.
func (o *overrides) apply(t *executionTemplate) error {
	if len(o.ContainerOverrides) > 1 {
		return rest.Invalid("overrides.containerOverrides: the job has one container.")
	}
	c := &t.Template.Containers[0]
	for _, given := range o.ContainerOverrides {
		if given.Name != "" && given.Name != c.Name {
			return rest.Invalid("overrides.containerOverrides[0].name: the job has no container %.64q.", given.Name)
		}
		if given.ClearArgs || len(given.Args) > 0 {
			c.Args = given.Args
		}
		if len(given.Env) > maxEnvironment {
			return rest.Invalid("overrides.containerOverrides[0].env has more than %d variables, the limit of the simulator.", maxEnvironment)
		}
		c.Env = slices.DeleteFunc(c.Env, func(old variable) bool {
			return slices.ContainsFunc(given.Env, func(v variable) bool { return v.Name == old.Name })
		})
		c.Env = append(c.Env, given.Env...)
	}
	t.TaskCount, t.Template.Timeout = cmp.Or(o.TaskCount, t.TaskCount), cmp.Or(o.Timeout, t.Template.Timeout)
	if o.TaskCount != 0 {
		t.Parallelism = min(t.Parallelism, max(o.TaskCount, 0))
	}
	return t.settle()
}

// runJob begins an execution. The operation is done when the execution has ended.
func (e *Engine) runJob(q *rest.Request) (any, error) {
	location, id := q.IDs[0], q.IDs[1]
	var given runRequest
	if err := q.Decode("RunJobRequest", "The simulator does not have it.", &given); err != nil {
		return nil, err
	}
	var reply json.RawMessage
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		j, err := e.loadJob(tx, location, id)
		if err != nil {
			return err
		}
		if err := checkETag(given.ETag, j.ETag); err != nil {
			return err
		}
		if err := given.Overrides.apply(&j.Template); err != nil {
			return err
		}
		if err := e.room(tx, location, id); err != nil {
			return err
		}
		now, name := rest.Stamp(q.Now), id+"-"+letters(5)
		t := &j.Template
		x := running{location: location, job: id, id: name, state: active, execution: execution{Name: e.name(location, "jobs", id) + "/executions/" + name, UID: uid(), Creator: e.config.Owner, Generation: 1, ObservedGeneration: 1,
			Labels: t.Labels, Annotations: t.Annotations, CreateTime: now, LaunchStage: j.LaunchStage, Job: e.name(location, "jobs", id), Parallelism: cmp.Or(t.Parallelism, t.TaskCount), TaskCount: t.TaskCount,
			Template: t.Template, Client: t.Client, ClientVersion: t.ClientVersion}}
		tasks := make([]task, t.TaskCount)
		for i := range tasks {
			tasks[i] = task{index: i, state: waiting}
		}
		if err := e.saveExecution(tx, &x, tasks, q.Now); err != nil {
			return err
		}
		for i := range tasks {
			if err := e.saveTask(tx, &x, &tasks[i], q.Now); err != nil {
				return err
			}
		}
		loaded, err := e.loadJob(tx, location, id) // without the overrides
		if err != nil {
			return err
		}
		loaded.ExecutionCount++
		loaded.LatestCreatedExecution = &executionReference{Name: x.Name, CreateTime: now, CompletionStatus: "EXECUTION_PENDING"}
		if err := e.saveJob(tx, location, id, &loaded); err != nil {
			return err
		}
		if err := e.settleStore(tx); err != nil {
			return err
		}
		message, err := regional.Message(executionKind, x.execution)
		if err != nil {
			return err
		}
		o := &regional.Operation{Metadata: message}
		if reply, err = e.region.Save(tx, location, o); err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE gcp_run_executions SET operation=? WHERE seq=?", o.ID, x.seq)
		return err
	})
	if err == nil {
		e.signal()
	}
	return reply, err
}

// room makes place for one more execution: the oldest ended ones of the job go.
func (e *Engine) room(tx *sql.Tx, location, id string) error {
	var count int
	if err := tx.QueryRow("SELECT COUNT(*) FROM gcp_run_executions WHERE project=? AND state=?", e.config.Project, active).Scan(&count); err != nil {
		return err
	}
	if count >= maxActive {
		return rest.Exhausted("The simulator has at most %d executions that have not ended.", maxActive)
	}
	_, err := tx.Exec(`DELETE FROM gcp_run_executions WHERE seq IN (SELECT seq FROM gcp_run_executions WHERE project=?1 AND location=?2 AND job=?3 AND state<>?4 ORDER BY seq DESC
 LIMIT -1 OFFSET (SELECT MAX(0, ?5-COUNT(*)) FROM gcp_run_executions WHERE project=?1 AND location=?2 AND job=?3 AND state=?4))`, e.config.Project, location, id, active, maxExecutions-1)
	return err
}

func (e *Engine) listExecutions(q *rest.Request) (any, error) {
	if _, err := e.getJob(q); err != nil {
		return nil, err
	}
	return listBodies(e, q, "executions", 100, "SELECT printf('%019d', 9223372036854775807-seq), body FROM gcp_run_executions WHERE project=? AND location=? AND job=? ORDER BY seq DESC", e.config.Project, q.IDs[0], q.IDs[1])
}

func (e *Engine) oneExecution(tx *sql.Tx, q *rest.Request) (running, error) {
	found, err := e.loadExecutions(tx, "location=? AND job=? AND id=?", q.IDs[0], q.IDs[1], q.IDs[2])
	if err == nil && len(found) == 0 {
		err = rest.NotFound("Resource '%s/executions/%s' was not found.", e.name(q.IDs[0], "jobs", q.IDs[1]), q.IDs[2])
	}
	if err != nil {
		return running{}, err
	}
	return found[0], nil
}

func (e *Engine) getExecution(q *rest.Request) (any, error) {
	var x running
	err := e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		x, err = e.oneExecution(tx, q)
		return err
	})
	return x.execution, err
}

func (e *Engine) cancelExecution(q *rest.Request) (any, error) {
	var given struct {
		ETag string `json:"etag,omitempty"`
	}
	if err := q.Decode("CancelExecutionRequest", "The simulator does not have it.", &given); err != nil {
		return nil, err
	}
	return e.endExecution(q, given.ETag, func(tx *sql.Tx, x *running) error {
		if x.state != active {
			return rest.FailedPrecondition("The execution has ended already.")
		}
		return e.withdraw(tx, x, q.Now)
	})
}

func (e *Engine) deleteExecution(q *rest.Request) (any, error) {
	return e.endExecution(q, q.Query.Get("etag"), func(tx *sql.Tx, x *running) error {
		err := e.dropExecution(tx, x, q.Now)
		x.DeleteTime = rest.Stamp(q.Now)
		return err
	})
}

// endExecution makes a change after which no task of an execution runs.
func (e *Engine) endExecution(q *rest.Request, etag string, change func(*sql.Tx, *running) error) (any, error) {
	var reply json.RawMessage
	var seq int64
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		x, err := e.oneExecution(tx, q)
		if err != nil {
			return err
		}
		if err := checkETag(etag, x.ETag); err != nil {
			return err
		}
		if err := change(tx, &x); err != nil {
			return err
		}
		seq = x.seq
		reply, err = e.report(tx, x.location, executionKind, x.execution, nil)
		return err
	})
	if err == nil {
		e.stop(seq)
	}
	return reply, err
}

func (e *Engine) listTasks(q *rest.Request) (any, error) {
	var seq int64
	if err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		x, err := e.oneExecution(tx, q)
		seq = x.seq
		return err
	}); err != nil {
		return nil, err
	}
	return listBodies(e, q, "tasks", 100, "SELECT printf('%09d', task), body FROM gcp_run_tasks WHERE execution=? ORDER BY task", seq)
}

func (e *Engine) getTask(q *rest.Request) (any, error) {
	missing := rest.NotFound("The execution %s has no task %s.", q.IDs[2], q.IDs[3])
	digits, ours := strings.CutPrefix(q.IDs[3], q.IDs[2]+"-task")
	var n int
	if _, err := fmt.Sscanf(digits, "%d", &n); err != nil || !ours || fmt.Sprint(n) != digits {
		return nil, missing
	}
	var body string
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		x, err := e.oneExecution(tx, q)
		if err != nil {
			return err
		}
		err = tx.QueryRow("SELECT body FROM gcp_run_tasks WHERE execution=? AND task=?", x.seq, n).Scan(&body)
		if errors.Is(err, sql.ErrNoRows) {
			return missing
		}
		return err
	})
	return json.RawMessage(body), err
}
