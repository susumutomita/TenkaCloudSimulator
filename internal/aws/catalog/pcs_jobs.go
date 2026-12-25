package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// The batch jobs of the clusters of AWS PCS. A job is a Python script. It runs
// once, on the first of its nodes as with Slurm, in the interpreter that AWS
// Batch and Amazon ECS share; its nodes are names, no instance starts.
const (
	// pcsTrackedJobs is the documented number of jobs, with recently completed
	// ones, that a SMALL cluster tracks. Here it is the limit of every cluster.
	pcsTrackedJobs    = 256
	pcsTrackedJobsAll = 512
	pcsScriptBytes    = 64 << 10
	pcsArgumentBytes  = 8 << 10
	// The variables of the service, with a list of nodes, need the rest of the
	// 8 KiB that the interpreter takes.
	pcsVariableBytes = 5 << 10
	pcsNameLength    = 64
	pcsCommentLength = 1024
)

// The output of a job is that of its script, stdout and then stderr.
const pcsJobSchema = `CREATE TABLE IF NOT EXISTS aws_pcs_jobs(
	seq INTEGER PRIMARY KEY AUTOINCREMENT, cluster TEXT NOT NULL, id INTEGER NOT NULL, region TEXT NOT NULL, queue TEXT NOT NULL,
	state TEXT NOT NULL, need INTEGER NOT NULL, document TEXT NOT NULL, script TEXT NOT NULL, output TEXT, UNIQUE(cluster,id));
CREATE INDEX IF NOT EXISTS aws_pcs_jobs_unfinished ON aws_pcs_jobs(seq) WHERE state IN ('PENDING','RUNNING');
CREATE TRIGGER IF NOT EXISTS aws_pcs_cluster_removed AFTER DELETE ON aws_catalog_resources WHEN old.service='pcs' AND old.kind='cluster'
BEGIN DELETE FROM aws_pcs_jobs WHERE cluster=old.arn; END;`

// pcsShebang is the first line of a script that the interpreter can run.
var pcsShebang = regexp.MustCompile(`^#![ \t]*(/usr/bin/env[ \t]+|/usr/bin/|/usr/local/bin/)python3(\.12)?[ \t]*\r?(\n|$)`)

// pcsJob is a job. The exported members are its stored document; Need is the
// number of nodes that it asked for and Nodes those that it has.
type pcsJob struct {
	seq, id                       int64
	cluster, region, queue, state string
	need                          int

	Name, Partition, User, Comment, Reason, Note string
	Arguments                                    []string
	Environment                                  map[string]string
	Tasks, CPUs, Minutes                         int64
	Submitted, Started, Ended                    int64
	Nodes                                        []pcsNodes
	Exit                                         *int
}

func pcsJobs(db querier, where string, args ...any) ([]*pcsJob, error) {
	return pcsJobRows(db, "document", where, args...)
}

// pcsJobRows reads jobs with an SQL expression for their document: '{}' leaves
// only the columns.
func pcsJobRows(db querier, document, where string, args ...any) ([]*pcsJob, error) {
	rows, err := db.Query("SELECT seq,id,cluster,region,queue,state,need,"+document+" FROM aws_pcs_jobs WHERE "+where+" ORDER BY seq", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []*pcsJob
	for rows.Next() {
		job, document := &pcsJob{}, []byte(nil)
		if err := rows.Scan(&job.seq, &job.id, &job.cluster, &job.region, &job.queue, &job.state, &job.need, &document); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(document, job); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// save stores the state of a job. A job that ended needs its script no more.
func (j *pcsJob) save(tx *sql.Tx) error {
	document, err := json.Marshal(j)
	if err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE aws_pcs_jobs SET state=?, document=?, script=iif(?,script,'') WHERE seq=?", j.state, string(document), j.unfinished(), j.seq)
	return err
}

func (j *pcsJob) unfinished() bool { return j.state == "PENDING" || j.state == "RUNNING" }

func (j *pcsJob) arn() string { return j.cluster + "/job/" + strconv.FormatInt(j.id, 10) }

// clusterID is the end of the ARN of the cluster.
func (j *pcsJob) clusterID() string { return j.cluster[strings.LastIndex(j.cluster, "/")+1:] }

func (j *pcsJob) finish(now int64, state, reason, note string) {
	j.state, j.Reason, j.Note, j.Ended = state, reason, note, now
}

// slurmCount is a number of a job description: a JSON number, its digits in a
// string, or an object with number, set and infinite.
type slurmCount struct {
	given, infinite bool
	n               int64
}

func (c *slurmCount) UnmarshalJSON(data []byte) error {
	var object struct {
		Set, Infinite *bool
		Number        *int64
	}
	text := string(bytes.Trim(data, `"`))
	if data[0] == '{' {
		if err := json.Unmarshal(data, &object); err != nil {
			return err
		}
		if c.infinite = object.Infinite != nil && *object.Infinite; c.infinite || object.Set != nil && !*object.Set {
			return nil
		}
		if object.Number == nil {
			return errors.New("a number object needs number")
		}
		text = strconv.FormatInt(*object.Number, 10)
	}
	n, err := strconv.ParseInt(text, 10, 32)
	if err != nil {
		return fmt.Errorf("%.40s is not one whole number", text)
	}
	c.given, c.n = true, n
	return nil
}

// slurmSubmission has the members of a job description that have an effect or
// are a record that the job shows. Another member is refused by its name.
type slurmSubmission struct {
	Script *string `json:"script"`
	Job    *struct {
		Name        string     `json:"name"`
		Partition   string     `json:"partition"`
		Comment     string     `json:"comment"`
		Script      string     `json:"script"`
		Environment []string   `json:"environment"`
		Arguments   []string   `json:"argv"`
		Nodes       slurmCount `json:"nodes"`
		Tasks       slurmCount `json:"tasks"`
		CPUs        slurmCount `json:"cpus_per_task"`
		Minutes     slurmCount `json:"time_limit"`
	} `json:"job"`
}

// slurmDescription checks the job description of a request.
func (q *request) slurmDescription(r *http.Request) (job *pcsJob, script string, err error) {
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind != "application/json" {
		return nil, "", slurmFail(http.StatusUnsupportedMediaType, 9204, "MIME type is unknown to any loaded plugins", "Send the job description as application/json.")
	}
	body, err := readBody(q.w, r, 0)
	if err != nil {
		return nil, "", err
	}
	var sent slurmSubmission
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&sent); err == nil && decoder.Decode(&struct{}{}) != io.EOF {
		err = errors.New("something follows the object")
	}
	if err != nil {
		return nil, "", slurmFail(http.StatusBadRequest, 9001, "Failure during parsing", "The request must be one object with job, whose members in the simulator are name, partition, script, environment, argv, comment, nodes, tasks, cpus_per_task and time_limit: %v", err)
	}
	if sent.Job == nil {
		return nil, "", slurmFail(http.StatusBadRequest, 9002, "Jobs description entry not found, empty or not dictionary or list", "The request has no job.")
	}
	in := sent.Job
	// Slurm takes the script beside job when there are two.
	if script = in.Script; sent.Script != nil {
		script = *sent.Script
	}
	// Slurm puts the path of the script in the place of the first argument.
	if len(in.Arguments) > 0 {
		in.Arguments = in.Arguments[1:]
	}
	variables, size := []any{}, 0
	for _, pair := range in.Environment {
		name, value, ok := strings.Cut(pair, "=")
		if !ok {
			return nil, "", slurmFail(http.StatusBadRequest, 9001, "Failure during parsing", "Each entry of environment must be NAME=value.")
		}
		size += len(name) + len(value)
		variables = append(variables, map[string]any{"name": name, "value": value})
	}
	environment, err := containerEnvironment(variables)
	if err != nil {
		return nil, "", err
	}
	invalidJob := func(number int, text, format string, args ...any) error {
		return slurmFail(http.StatusInternalServerError, number, text, format, args...)
	}
	switch {
	case strings.ContainsFunc(in.Name+in.Comment, unicode.IsControl):
		err = invalid("name and comment must have no control characters.")
	case script == "":
		err = invalidJob(2009, "Job script not specified", "Batch job script empty or missing")
	case !pcsShebang.MatchString(script):
		err = slurmUnsupported(http.StatusBadRequest, "The simulator runs only Python scripts, whose first line is #!/usr/bin/env python3. It has no shell and no other program.")
	case len(environment) == 0:
		err = invalidJob(2127, "Environment is missing in job", "The job needs at least one entry in environment.")
	case in.Partition == "":
		err = invalidJob(2001, "No partition specified or system default partition", "Name a queue of the cluster in partition.")
	case in.Nodes.infinite || in.Tasks.infinite || in.CPUs.infinite:
		err = invalid("Only time_limit can be infinite. Send a number in nodes, tasks and cpus_per_task.")
	case in.Nodes.given && in.Nodes.n < 1:
		err = invalidJob(2006, "Node count specification invalid", "nodes must be at least 1.")
	case in.Tasks.given && in.Tasks.n < 1:
		err = invalidJob(2025, "Task count specification invalid", "tasks must be at least 1.")
	case in.CPUs.given && in.CPUs.n < 1:
		err = invalidJob(2069, "CPU count specification invalid", "cpus_per_task must be at least 1.")
	case in.Minutes.given && in.Minutes.n < 1:
		err = invalidJob(2051, "Requested time limit is invalid (missing or exceeds some limit)", "time_limit must be at least 1 minute.")
	case len(script) > pcsScriptBytes || len(strings.Join(in.Arguments, "\x00")) > pcsArgumentBytes || size > pcsVariableBytes || len(in.Name) > pcsNameLength || len(in.Comment) > pcsCommentLength:
		err = invalid("The simulator takes at most %d bytes of script, %d of argv, %d of environment, %d of name and %d of comment.", pcsScriptBytes, pcsArgumentBytes, pcsVariableBytes, pcsNameLength, pcsCommentLength)
	}
	return &pcsJob{state: "PENDING", need: int(max(in.Nodes.n, 1)), Name: in.Name, Partition: in.Partition, User: q.principal, Comment: in.Comment, Arguments: in.Arguments,
		Environment: environment, Tasks: in.Tasks.n, CPUs: in.CPUs.n, Minutes: in.Minutes.n, Submitted: q.now().Unix()}, script, err
}

func (q *request) slurmSubmit(r *http.Request, cluster row) (any, error) {
	job, script, err := q.slurmDescription(r)
	if err != nil {
		return nil, err
	}
	document, err := json.Marshal(job)
	if err != nil {
		return nil, err
	}
	err = q.e.pcsChange(q.ctx, func(tx *sql.Tx) error {
		if _, err := findARN(tx, "pcs", cluster.ARN); err != nil {
			return missingAs(err, slurmUnknown("The cluster was deleted."))
		}
		queues, nodes, err := q.e.pcsPartitions(tx, cluster.Region, cluster.ID)
		if err != nil {
			return err
		}
		for _, queue := range queues {
			if queue.Name == job.Partition {
				job.queue = queue.ID
			}
		}
		if job.queue == "" {
			return slurmFail(http.StatusInternalServerError, 2000, "Invalid partition name specified", "The cluster has no ACTIVE queue %s.", job.Partition)
		}
		if most := pcsNodeCount(nodes[job.queue]); job.need > most {
			return slurmFail(http.StatusInternalServerError, 2014, "Requested node configuration is not available", "The job needs %d nodes, and the compute node groups of the queue scale to %d.", job.need, most)
		}
		var last int64
		var tracked, all int
		if err := tx.QueryRow("SELECT count(*) FILTER (WHERE cluster=?1), COALESCE(max(id) FILTER (WHERE cluster=?1),0), count(*) FROM aws_pcs_jobs", cluster.ARN).Scan(&tracked, &last, &all); err != nil {
			return err
		}
		if tracked >= pcsTrackedJobs || all >= pcsTrackedJobsAll {
			// The newest job of a cluster stays, because its number must not be
			// used again. A cluster that is full makes room from its own jobs.
			removed, err := tx.Exec(`DELETE FROM aws_pcs_jobs WHERE seq=(SELECT min(seq) FROM aws_pcs_jobs AS old WHERE (cluster=? OR ?) AND state NOT IN ('PENDING','RUNNING')
				AND id<(SELECT max(id) FROM aws_pcs_jobs WHERE cluster=old.cluster))`, cluster.ARN, tracked < pcsTrackedJobs)
			if err != nil {
				return err
			}
			if n, err := removed.RowsAffected(); err != nil || n == 0 {
				return errors.Join(err, slurmFail(http.StatusInternalServerError, 11, "Resource temporarily unavailable", "The simulator tracks at most %d jobs of a cluster and %d in all. Wait until a job ends or cancel one.", pcsTrackedJobs, pcsTrackedJobsAll))
			}
		}
		job.id = last + 1
		_, err = tx.Exec("INSERT INTO aws_pcs_jobs(cluster,id,region,queue,state,need,document,script) VALUES(?,?,?,?,?,?,?,?)", cluster.ARN, job.id, cluster.Region, job.queue, job.state, job.need, string(document), script)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"job_id": job.id, "step_id": "batch", "job_submit_user_msg": ""}, nil
}

func slurmJobID(text string) (int64, error) {
	id, err := strconv.ParseInt(text, 10, 32)
	if err != nil || id < 1 {
		return 0, slurmFail(http.StatusNotFound, 2017, "Invalid job id specified", "A job ID is a whole number from 1.")
	}
	return id, nil
}

// slurmFind reads one job of a cluster.
func slurmFind(db querier, cluster row, text string) (*pcsJob, error) {
	id, err := slurmJobID(text)
	if err != nil {
		return nil, err
	}
	jobs, err := pcsJobs(db, "cluster=? AND id=?", cluster.ARN, id)
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, slurmFail(http.StatusNotFound, 2017, "Invalid job id specified", "The cluster tracks no job %d.", id)
	}
	return jobs[0], nil
}

func (q *request) slurmCancel(cluster row, text string) (any, error) {
	answer := map[string]any{}
	var job *pcsJob
	err := q.e.pcsChange(q.ctx, func(tx *sql.Tx) (err error) {
		if job, err = slurmFind(tx, cluster, text); err != nil {
			return err
		}
		outcome := map[string]any{"string": "No error", "code": 0, "message": ""}
		if job.unfinished() {
			job.finish(q.now().Unix(), "CANCELLED", "None", "Cancelled by "+q.principal+".")
			err = job.save(tx)
		} else {
			outcome["string"], outcome["code"] = "Job/step already completing or completed", 2021
			answer["warnings"] = []any{map[string]any{"description": "The job is already " + job.state + ".", "source": "TenkaCloud Simulator"}}
		}
		answer["status"] = []any{map[string]any{"error": outcome, "step_id": strconv.FormatInt(job.id, 10), "job_id": slurmNumber(true, job.id)}}
		return err
	})
	if err != nil {
		return nil, err
	}
	q.e.pcsGuest.stop(func(g *containerGuest) bool { return g.arn == job.arn() })
	return answer, nil
}

// slurmJobs shows the jobs of a cluster, or one of them.
func (q *request) slurmJobs(cluster row, text string) (any, error) {
	var jobs []*pcsJob
	var err error
	if text != "" {
		var job *pcsJob
		job, err = slurmFind(q.e.store.db, cluster, text)
		jobs = []*pcsJob{job}
	} else {
		// Without what a view does not show, which is most of a document.
		jobs, err = pcsJobRows(q.e.store.db, "json_remove(document,'$.Arguments','$.Environment')", "cluster=?", cluster.ARN)
	}
	if err != nil {
		return nil, err
	}
	_, nodes, err := q.e.pcsPartitions(q.e.store.db, cluster.Region, cluster.ID)
	if err != nil {
		return nil, err
	}
	busy := q.e.pcsGuest.current.Load() != nil
	views := make([]any, len(jobs))
	for i, job := range jobs {
		if job.state == "PENDING" {
			switch {
			case job.need > pcsNodeCount(nodes[job.queue]):
				job.Reason, job.Note = "PartitionNodeLimit", "The compute node groups of the queue do not scale to as many nodes any more."
			case busy:
				job.Reason, job.Note = "Resources", "The simulator runs one job at a time."
			}
		}
		views[i] = job.view(cluster)
	}
	now := slurmNumber(true, q.now().Unix())
	return map[string]any{"jobs": views, "last_backfill": now, "last_update": now}, nil
}

func (j *pcsJob) view(cluster row) map[string]any {
	set := func(n int64) map[string]any { return slurmNumber(n != 0, n) }
	view := map[string]any{
		"job_id": j.id, "name": j.Name, "cluster": cluster.Name, "partition": j.Partition, "user_name": j.User, "comment": j.Comment, "batch_flag": true,
		"job_state": []any{j.state}, "state_reason": j.Reason, "state_description": j.Note,
		"submit_time": set(j.Submitted), "start_time": set(j.Started), "end_time": set(j.Ended),
		"node_count": slurmNumber(true, int64(j.need)), "tasks": set(j.Tasks), "cpus_per_task": set(j.CPUs), "time_limit": set(j.Minutes),
	}
	if j.Reason == "" {
		view["state_reason"] = "None"
	}
	if j.Minutes == 0 {
		view["time_limit"] = map[string]any{"set": false, "infinite": true, "number": 0}
	}
	if len(j.Nodes) > 0 {
		view["nodes"], view["batch_host"] = pcsNodeList(j.Nodes), j.Nodes[0].Group+"-1"
	}
	if j.Exit != nil {
		status := "SUCCESS"
		if *j.Exit != 0 {
			status = "ERROR"
		}
		view["exit_code"] = map[string]any{"status": []any{status}, "return_code": slurmNumber(true, int64(*j.Exit))}
	}
	return view
}

// slurmOutput reads the output of a job that ended. The Slurm REST API has no
// such operation: Slurm writes the output to a file on the node.
func (q *request) slurmOutput(cluster row, text string) (any, error) {
	job, err := slurmFind(q.e.store.db, cluster, text)
	if err != nil {
		return nil, err
	}
	var output sql.NullString
	if err := q.e.store.db.QueryRow("SELECT output FROM aws_pcs_jobs WHERE seq=?", job.seq).Scan(&output); err != nil {
		return nil, err
	}
	if !output.Valid {
		return nil, slurmUnknown("The job is %s and has no output. The simulator stores the output when the script ends.", job.state)
	}
	return output.String, nil
}

// pcsChange runs change in a transaction of its own.
func (e *Engine) pcsChange(ctx context.Context, change func(*sql.Tx) error) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := change(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// pcsQueueDeleting cancels the jobs of a queue that is deleted, as documented.
func pcsQueueDeleting(q *request, tx *sql.Tx, queue *row) error {
	jobs, err := pcsJobs(tx, "region=? AND queue=? AND state IN ('PENDING','RUNNING')", queue.Region, queue.ID)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		job.finish(q.now().Unix(), "CANCELLED", "None", "The queue was deleted.")
		if err := job.save(tx); err != nil {
			return err
		}
	}
	q.committed = func() {
		q.e.pcsGuest.stop(func(g *containerGuest) bool { return g.region == queue.Region && g.parent == queue.ID })
	}
	return nil
}

// RunPCSJobs runs the submitted jobs of every cluster, one at a time and oldest
// first, until ctx ends. A job takes turns with the other background runs of
// the process, and no transaction is open while it runs.
func (e *Engine) RunPCSJobs(ctx context.Context) {
	if e == nil || e.cfg.ContainerPython == nil {
		return
	}
	workEverySecond(ctx, "AWS PCS could not run its next job", e.runPCSJob)
}

// runPCSJob runs the next job and reports whether there may be another.
func (e *Engine) runPCSJob(ctx context.Context) (bool, error) {
	job, script, environment, err := e.placePCSJob(ctx)
	if err != nil || job == nil {
		return false, err
	}
	change := func(ctx context.Context, change func(*sql.Tx, *pcsJob) error) error {
		return e.pcsChange(ctx, func(tx *sql.Tx) error {
			stored, err := pcsJobs(tx, "seq=?", job.seq)
			if err != nil {
				return err
			}
			if len(stored) == 0 {
				return errContainerWithdrawn
			}
			if err := change(tx, stored[0]); err != nil {
				return err
			}
			return stored[0].save(tx)
		})
	}
	args, moved := append([]string{"python3", "-c", script}, job.Arguments...), false
	output, end := e.runContainer(ctx, &e.pcsGuest, row{ARN: job.arn(), Region: job.region, Parent: job.queue}, args, environment, func(ctx context.Context) error {
		return change(ctx, func(tx *sql.Tx, stored *pcsJob) error {
			if stored.state != "PENDING" {
				return errContainerWithdrawn
			}
			// The job may have waited for the interpreter while its nodes changed.
			_, nodes, err := e.pcsPartitions(tx, stored.region, stored.clusterID())
			if err != nil {
				return err
			}
			if moved = !slices.Equal(job.Nodes, pcsPlacement(nodes[stored.queue], stored.need)); moved {
				return errContainerWithdrawn
			}
			stored.state, stored.Nodes, stored.Started = "RUNNING", job.Nodes, e.cfg.Now().Unix()
			return nil
		})
	})
	if !end.began && (moved || ctx.Err() != nil) {
		return moved, nil // The next run or start of the simulator places the job again.
	}
	// The end is recorded even while the simulator is stopping.
	err = change(context.WithoutCancel(ctx), func(tx *sql.Tx, stored *pcsJob) error {
		if stored.unfinished() {
			stored.conclude(e.cfg.Now().Unix(), end, ctx.Err() != nil)
		}
		if !end.began {
			return nil
		}
		if len(output) >= pythonruntime.MaxLogBytes {
			stored.Note = strings.TrimSpace(fmt.Sprintf("%s The simulator keeps only the first %d bytes of the output.", stored.Note, pythonruntime.MaxLogBytes))
		}
		_, err := tx.Exec("UPDATE aws_pcs_jobs SET output=? WHERE seq=?", strings.ToValidUTF8(output, "\uFFFD"), stored.seq)
		return err
	})
	if errors.Is(err, errContainerWithdrawn) {
		err = nil // The job was deleted with its cluster.
	}
	return true, err
}

const pcsLost = "The simulator stopped while the job ran."

func (j *pcsJob) conclude(now int64, end containerEnd, stopping bool) {
	j.Exit = end.exit
	switch {
	case end.exit != nil && *end.exit == 0:
		j.finish(now, "COMPLETED", "None", "")
	case end.exit != nil:
		j.finish(now, "FAILED", "NonZeroExitCode", "")
	case stopping:
		j.finish(now, "NODE_FAIL", "NodeDown", pcsLost)
	case !end.began:
		j.finish(now, "FAILED", "JobLaunchFailure", end.reason)
	case end.final:
		j.finish(now, "TIMEOUT", "TimeLimit", end.reason)
	default:
		j.finish(now, "FAILED", "SystemFailure", end.reason)
	}
}

// pcsPlacement is the first of the nodes that a job needs, or nothing when
// there are not enough.
func pcsPlacement(nodes []pcsNodes, need int) (placed []pcsNodes) {
	if need > pcsNodeCount(nodes) {
		return nil
	}
	for _, group := range nodes {
		if need > 0 {
			placed = append(placed, pcsNodes{group.Group, min(need, group.Count)})
			need -= group.Count
		}
	}
	return placed
}

// placePCSJob gives the job that waited longest its nodes. A job that needs
// more nodes than its queue has now keeps waiting and holds up no other job.
func (e *Engine) placePCSJob(ctx context.Context) (next *pcsJob, script string, environment map[string]string, err error) {
	err = e.pcsChange(ctx, func(tx *sql.Tx) error {
		// Without the documents: this runs every second while jobs wait.
		jobs, err := pcsJobRows(tx, "'{}'", "state IN ('PENDING','RUNNING')")
		if err != nil {
			return err
		}
		var placed []pcsNodes
		partitions := map[string]map[string][]pcsNodes{}
		for _, job := range jobs {
			if job.state == "RUNNING" {
				// The worker comes here only between two runs: this one is lost.
				lost, err := pcsJobs(tx, "seq=?", job.seq)
				if err != nil {
					return err
				}
				lost[0].finish(e.cfg.Now().Unix(), "NODE_FAIL", "NodeDown", pcsLost)
				if err := lost[0].save(tx); err != nil {
					return err
				}
				continue
			}
			if next != nil {
				continue
			}
			if partitions[job.cluster] == nil {
				if _, partitions[job.cluster], err = e.pcsPartitions(tx, job.region, job.clusterID()); err != nil {
					return err
				}
			}
			if placed = pcsPlacement(partitions[job.cluster][job.queue], job.need); placed != nil {
				next = job
			}
		}
		if next == nil {
			return nil
		}
		cluster, err := findARN(tx, "pcs", next.cluster)
		if err != nil {
			return err
		}
		if jobs, err = pcsJobs(tx, "seq=?", next.seq); err != nil {
			return err
		}
		next = jobs[0]
		next.Nodes, environment = placed, next.environment(cluster, placed)
		return tx.QueryRow("SELECT script FROM aws_pcs_jobs WHERE seq=?", next.seq).Scan(&script)
	})
	return next, script, environment, err
}

// environment is that of the job and the variables that Slurm sets.
func (j *pcsJob) environment(cluster row, nodes []pcsNodes) map[string]string {
	all, count := map[string]string{}, strconv.Itoa(j.need)
	for name, value := range j.Environment {
		all[name] = value
	}
	for name, value := range map[string]string{
		"SLURM_JOB_ID": strconv.FormatInt(j.id, 10), "SLURM_JOB_NAME": j.Name, "SLURM_JOB_PARTITION": j.Partition, "SLURM_CLUSTER_NAME": cluster.Name,
		"SLURM_JOB_NODELIST": pcsNodeList(nodes), "SLURM_JOB_NUM_NODES": count, "SLURM_NNODES": count, "SLURMD_NODENAME": nodes[0].Group + "-1",
	} {
		all[name] = value
	}
	if j.Tasks > 0 {
		all["SLURM_NTASKS"] = strconv.FormatInt(j.Tasks, 10)
	}
	if j.CPUs > 0 {
		all["SLURM_CPUS_PER_TASK"] = strconv.FormatInt(j.CPUs, 10)
	}
	return all
}
