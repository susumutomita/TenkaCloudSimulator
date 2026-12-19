package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// AWS Deadline Cloud jobs, steps and tasks. A job is compiled from its Open
// Job Description template into steps and tasks stored in the tables below.
// No worker, session or fleet ever runs a task: a task's run status changes
// only through UpdateJob, UpdateStep and UpdateTask, with the effects the
// Deadline Cloud Developer Guide page "Modify a job in Deadline Cloud"
// documents, and through the step dependency rules of the page "Schedule jobs
// in Deadline Cloud".
const dlSchema = `
CREATE TABLE IF NOT EXISTS aws_deadline_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL,
 farm_arn TEXT NOT NULL,
 queue_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 job_id TEXT NOT NULL,
 arn TEXT NOT NULL UNIQUE,
 name TEXT NOT NULL,
 description TEXT NOT NULL DEFAULT '',
 priority INTEGER NOT NULL CHECK(priority BETWEEN 0 AND 100),
 lifecycle TEXT NOT NULL CHECK(lifecycle IN ('CREATE_COMPLETE','CREATE_FAILED','ARCHIVED')),
 lifecycle_message TEXT NOT NULL DEFAULT '',
 target TEXT NOT NULL DEFAULT '',
 template TEXT NOT NULL,
 template_type TEXT NOT NULL CHECK(template_type IN ('JSON','YAML')),
 parameters TEXT NOT NULL DEFAULT '{}',
 max_failed INTEGER,
 max_retries INTEGER,
 max_workers INTEGER NOT NULL DEFAULT -1,
 storage_profile TEXT NOT NULL DEFAULT '',
 source_job TEXT NOT NULL DEFAULT '',
 created_ms INTEGER NOT NULL,
 created_by TEXT NOT NULL,
 updated_ms INTEGER,
 updated_by TEXT NOT NULL DEFAULT '',
 client_token TEXT NOT NULL DEFAULT '',
 fingerprint TEXT NOT NULL DEFAULT '',
 UNIQUE(queue_arn, job_id));
CREATE UNIQUE INDEX IF NOT EXISTS aws_deadline_jobs_token ON aws_deadline_jobs(queue_arn, client_token) WHERE client_token <> '';
CREATE INDEX IF NOT EXISTS aws_deadline_jobs_farm ON aws_deadline_jobs(farm_arn);
CREATE TABLE IF NOT EXISTS aws_deadline_steps(
 job_arn TEXT NOT NULL REFERENCES aws_deadline_jobs(arn) ON DELETE CASCADE,
 step_id TEXT NOT NULL,
 position INTEGER NOT NULL,
 name TEXT NOT NULL,
 description TEXT NOT NULL DEFAULT '',
 depends TEXT NOT NULL DEFAULT '[]',
 parameter_space TEXT NOT NULL DEFAULT '',
 capabilities TEXT NOT NULL DEFAULT '',
 target TEXT NOT NULL DEFAULT '',
 created_ms INTEGER NOT NULL,
 updated_ms INTEGER,
 updated_by TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(job_arn, step_id),
 UNIQUE(job_arn, position));
CREATE TABLE IF NOT EXISTS aws_deadline_tasks(
 job_arn TEXT NOT NULL,
 step_id TEXT NOT NULL,
 position INTEGER NOT NULL,
 parameters TEXT NOT NULL DEFAULT '{}',
 status TEXT NOT NULL CHECK(status IN ('PENDING','READY','SUSPENDED','CANCELED','FAILED','SUCCEEDED')),
 target TEXT NOT NULL DEFAULT '',
 created_ms INTEGER NOT NULL,
 updated_ms INTEGER,
 updated_by TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(job_arn, step_id, position),
 FOREIGN KEY(job_arn, step_id) REFERENCES aws_deadline_steps(job_arn, step_id) ON DELETE CASCADE);`

const (
	dlModel = "deadline"
	// dlRetention: "Deadline Cloud removes jobs 120 days after they were
	// submitted" (User Guide, Processing Deadline Cloud jobs).
	dlRetention = 120 * 24 * time.Hour
	// dlMaxJobsPerFarm is the documented quota "Jobs per farm".
	dlMaxJobsPerFarm = 100000
	// dlMaxStoredTasks bounds the tasks of live jobs per Region. It is the
	// simulator's storage limit, not an AWS quota.
	dlMaxStoredTasks = 200000
	// dlDefaultPage is the simulator's page size when maxResults is omitted.
	dlDefaultPage = 100
)

// dlRunStatuses are the TaskRunStatus values, in the order counts are reported.
var dlRunStatuses = []string{"PENDING", "READY", "ASSIGNED", "STARTING", "SCHEDULED", "INTERRUPTING", "RUNNING", "SUSPENDED", "CANCELED", "FAILED", "SUCCEEDED", "NOT_COMPATIBLE"}

// dlArchivable are the job states the "Modify a job" page allows archiving from.
var dlArchivable = []string{"FAILED", "CANCELED", "SUCCEEDED", "SUSPENDED", "NOT_COMPATIBLE"}

func dlQuota(message, resourceType string) *fault {
	return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: message,
		fields: map[string]any{"reason": "SERVICE_QUOTA_EXCEEDED_EXCEPTION", "resourceType": resourceType, "serviceCode": "deadline"}}
}

func dlNotFound(resourceType, id string) *fault {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf("The %s %s does not exist.", resourceType, id),
		fields: map[string]any{"resourceId": id, "resourceType": resourceType}}
}

func dlConflict(message, resourceType, id string) *fault {
	return &fault{kind: "conflict", code: "ConflictException", message: message,
		fields: map[string]any{"reason": "STATUS_CONFLICT", "resourceId": id, "resourceType": resourceType}}
}

// dlPath holds the path identifiers of a job, step or task request.
type dlPath struct {
	Farm, Queue, Job, Step, Task string
}

func (q *request) dlPath() dlPath {
	text := func(key string) string { s, _ := q.input[key].(string); return s }
	return dlPath{Farm: text("farmId"), Queue: text("queueId"), Job: text("jobId"), Step: text("stepId"), Task: text("taskId")}
}

func (q *request) dlFarmARN(p dlPath) string {
	return fmt.Sprintf("arn:aws:deadline:%s:%s:farm/%s", q.region, q.e.cfg.Account, p.Farm)
}

func (q *request) dlQueueARN(p dlPath) string {
	return q.dlFarmARN(p) + "/queue/" + p.Queue
}

func (q *request) dlJobARN(p dlPath, job string) string {
	return q.dlQueueARN(p) + "/job/" + job
}

func (q *request) dlCutoff() int64 {
	return q.now().Add(-dlRetention).UnixMilli()
}

func dlOutput(q *request, out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, _ := enc.project(q.official.Output, out, 0)
	projected, _ := raw.(map[string]any)
	return projected, nil
}

// dlInt reads an integer input member; the shared input validation has
// already checked its type and range.
func dlInt(value any) (int64, bool) {
	n, ok := Number(value)
	return int64(n), ok
}

func dlTime(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

// dlJob is a stored job row.
type dlJob struct {
	Seq                                                        int64
	ARN, ID, Name, Description, Lifecycle, LifecycleMessage    string
	Target, Template, TemplateType, Parameters, StorageProfile string
	SourceJob, CreatedBy, UpdatedBy                            string
	Priority, MaxWorkers, Created                              int64
	MaxFailed, MaxRetries, Updated                             sql.NullInt64
}

const dlJobColumns = "seq,arn,job_id,name,description,lifecycle,lifecycle_message,target,template,template_type,parameters,storage_profile,source_job,created_by,updated_by,priority,max_workers,created_ms,max_failed,max_retries,updated_ms"

func dlScanJob(s interface{ Scan(...any) error }) (dlJob, error) {
	var j dlJob
	err := s.Scan(&j.Seq, &j.ARN, &j.ID, &j.Name, &j.Description, &j.Lifecycle, &j.LifecycleMessage, &j.Target, &j.Template, &j.TemplateType,
		&j.Parameters, &j.StorageProfile, &j.SourceJob, &j.CreatedBy, &j.UpdatedBy, &j.Priority, &j.MaxWorkers, &j.Created, &j.MaxFailed, &j.MaxRetries, &j.Updated)
	return j, err
}

// dlLoadJob reads a live job of the request's queue.
func (q *request) dlLoadJob(tx querier, p dlPath, id string) (dlJob, error) {
	j, err := dlScanJob(tx.QueryRow("SELECT "+dlJobColumns+" FROM aws_deadline_jobs WHERE queue_arn=? AND job_id=? AND created_ms>?", q.dlQueueARN(p), id, q.dlCutoff()))
	if errors.Is(err, sql.ErrNoRows) {
		return j, dlNotFound("job", id)
	}
	return j, err
}

// dlQueue checks that the queue exists; its ARN names the request's Region.
func (q *request) dlQueue(tx querier, p dlPath) error {
	_, err := findARN(tx, dlModel, q.dlQueueARN(p))
	if errors.Is(err, sql.ErrNoRows) {
		return dlNotFound("queue", p.Queue)
	}
	return err
}

// dlCounts returns the task run status counts of a job, or of one step when step is set.
func dlCounts(tx querier, jobARN, step string) (map[string]int64, error) {
	query := "SELECT status, count(*) FROM aws_deadline_tasks WHERE job_arn=?"
	args := []any{jobARN}
	if step != "" {
		query += " AND step_id=?"
		args = append(args, step)
	}
	rows, err := tx.Query(query+" GROUP BY status", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int64{}
	for rows.Next() {
		var status string
		var n int64
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		counts[status] = n
	}
	return counts, rows.Err()
}

// dlAggregate is the run status the simulator reports for a set of tasks: the
// first status of this list that any task has, SUCCEEDED only when every task
// succeeded. The order is the simulator's choice; no reference states it.
func dlAggregate(counts map[string]int64) string {
	total := int64(0)
	for _, n := range counts {
		total += n
	}
	if total == 0 {
		return ""
	}
	status := "SUCCEEDED"
	for _, candidate := range []string{"CANCELED", "FAILED", "SUSPENDED", "PENDING", "READY"} {
		if counts[candidate] > 0 {
			status = candidate
		}
	}
	return status
}

func dlCountMap(counts map[string]int64) map[string]any {
	out := map[string]any{}
	for _, status := range dlRunStatuses {
		out[status] = counts[status]
	}
	return out
}

func (j dlJob) view(counts map[string]int64) map[string]any {
	out := map[string]any{"jobId": j.ID, "name": j.Name, "lifecycleStatus": j.Lifecycle, "lifecycleStatusMessage": j.LifecycleMessage,
		"priority": j.Priority, "createdAt": dlTime(j.Created), "createdBy": j.CreatedBy, "maxWorkerCount": j.MaxWorkers}
	if j.Lifecycle != "CREATE_FAILED" {
		out["taskRunStatus"] = dlAggregate(counts)
		out["taskRunStatusCounts"] = dlCountMap(counts)
		out["taskFailureRetryCount"] = 0
	}
	if j.Target != "" {
		out["targetTaskRunStatus"] = j.Target
	}
	if j.Updated.Valid {
		out["updatedAt"], out["updatedBy"] = dlTime(j.Updated.Int64), j.UpdatedBy
	}
	if j.MaxFailed.Valid {
		out["maxFailedTasksCount"] = j.MaxFailed.Int64
	}
	if j.MaxRetries.Valid {
		out["maxRetriesPerTask"] = j.MaxRetries.Int64
	}
	if j.Description != "" {
		out["description"] = j.Description
	}
	if j.StorageProfile != "" {
		out["storageProfileId"] = j.StorageProfile
	}
	if j.SourceJob != "" {
		out["sourceJobId"] = j.SourceJob
	}
	var parameters map[string]any
	if json.Unmarshal([]byte(j.Parameters), &parameters) == nil && len(parameters) > 0 {
		out["parameters"] = parameters
	}
	return out
}

// dlFingerprint binds a client token to the request it was first sent with.
func dlFingerprint(input map[string]any) string {
	clone := map[string]any{}
	for k, v := range input {
		if k != "clientToken" {
			clone[k] = v
		}
	}
	data, _ := json.Marshal(clone)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func dlCreateJob(q *request) (map[string]any, error) {
	p := q.dlPath()
	if _, ok := q.input["attachments"]; ok {
		return nil, invalid("Job attachments are not supported by the simulator.")
	}
	template, hasTemplate := q.input["template"].(string)
	templateType, _ := q.input["templateType"].(string)
	source, hasSource := q.input["sourceJobId"].(string)
	switch {
	case hasSource && (hasTemplate || templateType != ""):
		return nil, invalid("Send either template and templateType or sourceJobId, not both.")
	case !hasSource && (!hasTemplate || templateType == ""):
		return nil, invalid("CreateJob needs template and templateType, or sourceJobId.")
	}
	priority, _ := dlInt(q.input["priority"])
	target, _ := q.input["targetTaskRunStatus"].(string)
	if target == "" {
		target = "READY"
	}
	workers := int64(-1)
	if value, ok := q.input["maxWorkerCount"]; ok {
		workers, _ = dlInt(value)
		if workers == 0 {
			return nil, invalid("maxWorkerCount cannot be 0; use -1 for no maximum.")
		}
	}
	supplied, _ := q.input["parameters"].(map[string]any)
	var compiled dlTemplate
	var values map[string]dlValue
	if !hasSource {
		root, err := dlParseTemplate(template, templateType)
		if err != nil {
			return nil, err
		}
		if compiled, values, err = dlCompile(root, supplied); err != nil {
			return nil, err
		}
	}
	id, err := newID("hex:32:job-", "")
	if err != nil {
		return nil, err
	}
	arn := q.dlJobARN(p, id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if hasSource {
		if err := q.authorizeAction("deadline:GetJobTemplate", q.dlJobARN(p, source)); err != nil {
			return nil, err
		}
	}
	token, _ := q.input["clientToken"].(string)
	fingerprint := dlFingerprint(q.input)
	profile, _ := q.input["storageProfileId"].(string)
	created := id
	now := q.now().UnixMilli()
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.dlQueue(tx, p); err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_deadline_jobs WHERE region=? AND created_ms<=?", q.region, q.dlCutoff()); err != nil {
			return err
		}
		if token != "" {
			var existing, stored string
			err := tx.QueryRowContext(q.ctx, "SELECT job_id, fingerprint FROM aws_deadline_jobs WHERE queue_arn=? AND client_token=?", q.dlQueueARN(p), token).Scan(&existing, &stored)
			if err == nil {
				if stored != fingerprint {
					return invalid("The clientToken was already used for a different CreateJob request.")
				}
				created = existing
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if profile != "" {
			_, err := findARN(tx, dlModel, q.dlFarmARN(p)+"/storage-profile/"+profile)
			if errors.Is(err, sql.ErrNoRows) {
				return dlNotFound("storage profile", profile)
			}
			if err != nil {
				return err
			}
		}
		if hasSource {
			original, err := q.dlLoadJob(tx, p, source)
			if err != nil {
				return err
			}
			root, err := dlParseTemplate(original.Template, original.TemplateType)
			if err != nil {
				return err
			}
			if compiled, values, err = dlCompile(root, supplied); err != nil {
				return err
			}
			template, templateType = original.Template, original.TemplateType
		}
		var jobs, tasks int64
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_deadline_jobs WHERE farm_arn=?", q.dlFarmARN(p)).Scan(&jobs); err != nil {
			return err
		}
		if jobs >= dlMaxJobsPerFarm {
			return dlQuota(fmt.Sprintf("A farm can have at most %d jobs.", dlMaxJobsPerFarm), "job")
		}
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_deadline_tasks t JOIN aws_deadline_jobs j ON j.arn=t.job_arn WHERE j.region=?", q.region).Scan(&tasks); err != nil {
			return err
		}
		lifecycle, message := "CREATE_COMPLETE", ""
		if dlCycle(compiled.Steps) {
			lifecycle, message = "CREATE_FAILED", "The job template defines a circular step dependency."
		} else {
			count := int64(0)
			for _, step := range compiled.Steps {
				count += int64(dlTaskCount(step))
			}
			if tasks+count > dlMaxStoredTasks {
				return dlQuota(fmt.Sprintf("The simulator stores at most %d tasks of live jobs per Region.", dlMaxStoredTasks), "task")
			}
		}
		parameters := map[string]any{}
		for name, value := range values {
			parameters[name] = map[string]any{dlUnionKey(value.Type): value.Text}
		}
		encoded, _ := json.Marshal(parameters)
		var maxFailed, maxRetries any
		if value, ok := dlInt(q.input["maxFailedTasksCount"]); ok {
			maxFailed = value
		}
		if value, ok := dlInt(q.input["maxRetriesPerTask"]); ok {
			maxRetries = value
		}
		if _, err := tx.ExecContext(q.ctx, `INSERT INTO aws_deadline_jobs(region,farm_arn,queue_arn,job_id,arn,name,description,priority,lifecycle,lifecycle_message,
template,template_type,parameters,max_failed,max_retries,max_workers,storage_profile,source_job,created_ms,created_by,client_token,fingerprint)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, q.region, q.dlFarmARN(p), q.dlQueueARN(p), id, arn, compiled.Name, compiled.Description, priority, lifecycle, message,
			template, templateType, string(encoded), maxFailed, maxRetries, workers, profile, source, now, q.principal, token, fingerprint); err != nil {
			return err
		}
		if lifecycle == "CREATE_FAILED" {
			return nil
		}
		return q.dlInsertSteps(tx, arn, compiled, target, now)
	})
	if err != nil {
		return nil, err
	}
	return dlOutput(q, map[string]any{"jobId": created})
}

// dlInsertSteps stores the steps and tasks of a new job. A step with
// dependencies starts PENDING; a job created SUSPENDED has every task SUSPENDED.
func (q *request) dlInsertSteps(tx *sql.Tx, jobARN string, t dlTemplate, target string, now int64) error {
	ids := map[string]string{}
	for _, step := range t.Steps {
		id, err := newID("hex:32:step-", "")
		if err != nil {
			return err
		}
		ids[step.Name] = id
	}
	insertTask, err := tx.PrepareContext(q.ctx, "INSERT INTO aws_deadline_tasks(job_arn,step_id,position,parameters,status,created_ms) VALUES(?,?,?,?,?,?)")
	if err != nil {
		return err
	}
	defer insertTask.Close()
	for position, step := range t.Steps {
		depends := []string{}
		for _, name := range step.DependsOn {
			depends = append(depends, ids[name])
		}
		dependsJSON, _ := json.Marshal(depends)
		space, capabilities := "", ""
		if len(step.Parameters) > 0 {
			parameters := []any{}
			for _, p := range step.Parameters {
				parameters = append(parameters, map[string]any{"name": p.Name, "type": p.Type})
			}
			data, _ := json.Marshal(map[string]any{"parameters": parameters})
			space = string(data)
		}
		if step.Capabilities != nil {
			data, _ := json.Marshal(step.Capabilities)
			capabilities = string(data)
		}
		if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_deadline_steps(job_arn,step_id,position,name,description,depends,parameter_space,capabilities,created_ms) VALUES(?,?,?,?,?,?,?,?,?)",
			jobARN, ids[step.Name], position, step.Name, step.Description, string(dependsJSON), space, capabilities, now); err != nil {
			return err
		}
		status := "READY"
		if len(step.DependsOn) > 0 {
			status = "PENDING"
		}
		if target == "SUSPENDED" {
			status = "SUSPENDED"
		}
		for index, parameters := range dlTasks(step) {
			data, _ := json.Marshal(parameters)
			if _, err := insertTask.ExecContext(q.ctx, jobARN, ids[step.Name], index, string(data), status, now); err != nil {
				return err
			}
		}
	}
	return nil
}

func dlGetJob(q *request) (map[string]any, error) {
	p := q.dlPath()
	if err := q.authorize(q.dlJobARN(p, p.Job)); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.dlRead(func(tx *sql.Tx) error {
		j, err := q.dlLoadJob(tx, p, p.Job)
		if err != nil {
			return err
		}
		counts, err := dlCounts(tx, j.ARN, "")
		out = j.view(counts)
		return err
	})
	if err != nil {
		return nil, err
	}
	return dlOutput(q, out)
}

// dlRead runs a read in one transaction, so a job and its tasks are read
// from the same state, and changes nothing.
func (q *request) dlRead(read func(*sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}

// dlPage reads maxResults and nextToken for a list bound to scope.
func (q *request) dlPage(scope string) (int, int64, error) {
	limit := dlDefaultPage
	if value, ok := dlInt(q.input["maxResults"]); ok {
		limit = int(value)
	}
	after := int64(-1)
	if token, ok := q.input["nextToken"].(string); ok {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		prefix, position, found := strings.Cut(string(raw), "|")
		if err != nil || !found || prefix != dlTokenScope(scope) {
			return 0, 0, invalid("nextToken is not valid for this request.")
		}
		if after, err = strconv.ParseInt(position, 10, 64); err != nil || after < 0 {
			return 0, 0, invalid("nextToken is not valid for this request.")
		}
	}
	return limit, after, nil
}

func dlTokenScope(scope string) string {
	sum := sha256.Sum256([]byte("dl1|" + scope))
	return hex.EncodeToString(sum[:12])
}

func dlToken(scope string, position int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(dlTokenScope(scope) + "|" + strconv.FormatInt(position, 10)))
}

func dlListJobs(q *request) (map[string]any, error) {
	p := q.dlPath()
	if _, ok := q.input["principalId"]; ok {
		return nil, invalid("The principalId filter is not supported: the simulator has no job members.")
	}
	if err := q.authorize(q.dlJobARN(p, "*")); err != nil {
		return nil, err
	}
	scope := q.op.Name + "|" + q.dlQueueARN(p)
	limit, after, err := q.dlPage(scope)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	err = q.dlRead(func(tx *sql.Tx) error {
		if err := q.dlQueue(tx, p); err != nil {
			return err
		}
		rows, err := tx.QueryContext(q.ctx, "SELECT "+dlJobColumns+" FROM aws_deadline_jobs WHERE queue_arn=? AND created_ms>? AND seq>? ORDER BY seq LIMIT ?",
			q.dlQueueARN(p), q.dlCutoff(), after, limit+1)
		if err != nil {
			return err
		}
		var jobs []dlJob
		for rows.Next() {
			j, err := dlScanJob(rows)
			if err != nil {
				rows.Close()
				return err
			}
			jobs = append(jobs, j)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(jobs) > limit {
			jobs = jobs[:limit]
			out["nextToken"] = dlToken(scope, jobs[limit-1].Seq)
		}
		summaries := []any{}
		for _, j := range jobs {
			counts, err := dlCounts(tx, j.ARN, "")
			if err != nil {
				return err
			}
			summaries = append(summaries, j.view(counts))
		}
		out["jobs"] = summaries
		return nil
	})
	if err != nil {
		return nil, err
	}
	return dlOutput(q, out)
}

// dlStepRow is a stored step.
type dlStepRow struct {
	ID, Name, Description, Depends, Space, Capabilities, Target, UpdatedBy string
	Position, Created                                                      int64
	Updated                                                                sql.NullInt64
}

const dlStepColumns = "step_id,name,description,depends,parameter_space,capabilities,target,updated_by,position,created_ms,updated_ms"

func dlScanStep(s interface{ Scan(...any) error }) (dlStepRow, error) {
	var r dlStepRow
	err := s.Scan(&r.ID, &r.Name, &r.Description, &r.Depends, &r.Space, &r.Capabilities, &r.Target, &r.UpdatedBy, &r.Position, &r.Created, &r.Updated)
	return r, err
}

func dlSteps(tx querier, jobARN string) ([]dlStepRow, error) {
	rows, err := tx.Query("SELECT "+dlStepColumns+" FROM aws_deadline_steps WHERE job_arn=? ORDER BY position", jobARN)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dlStepRow
	for rows.Next() {
		s, err := dlScanStep(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (s dlStepRow) dependsOn() []string {
	var ids []string
	_ = json.Unmarshal([]byte(s.Depends), &ids)
	return ids
}

// dlStatuses derives the run status of every step of a job.
func dlStatuses(tx querier, jobARN string) (map[string]string, error) {
	rows, err := tx.Query("SELECT step_id, status, count(*) FROM aws_deadline_tasks WHERE job_arn=? GROUP BY step_id, status", jobARN)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]map[string]int64{}
	for rows.Next() {
		var step, status string
		var n int64
		if err := rows.Scan(&step, &status, &n); err != nil {
			return nil, err
		}
		if counts[step] == nil {
			counts[step] = map[string]int64{}
		}
		counts[step][status] = n
	}
	out := map[string]string{}
	for step, c := range counts {
		out[step] = dlAggregate(c)
	}
	return out, rows.Err()
}

func (s dlStepRow) view(job dlJob, counts map[string]int64, statuses map[string]string, steps []dlStepRow) map[string]any {
	out := map[string]any{"stepId": s.ID, "name": s.Name, "lifecycleStatus": "CREATE_COMPLETE", "taskRunStatus": dlAggregate(counts),
		"taskRunStatusCounts": dlCountMap(counts), "taskFailureRetryCount": 0, "createdAt": dlTime(s.Created), "createdBy": job.CreatedBy}
	if s.Target != "" {
		out["targetTaskRunStatus"] = s.Target
	}
	if s.Updated.Valid {
		out["updatedAt"], out["updatedBy"] = dlTime(s.Updated.Int64), s.UpdatedBy
	}
	if s.Description != "" {
		out["description"] = s.Description
	}
	resolved, unresolved := 0, 0
	for _, dependency := range s.dependsOn() {
		if statuses[dependency] == "SUCCEEDED" {
			resolved++
		} else {
			unresolved++
		}
	}
	consumers := 0
	for _, other := range steps {
		if slices.Contains(other.dependsOn(), s.ID) {
			consumers++
		}
	}
	consumersResolved := 0
	if statuses[s.ID] == "SUCCEEDED" {
		consumersResolved = consumers
	}
	out["dependencyCounts"] = map[string]any{"dependenciesResolved": resolved, "dependenciesUnresolved": unresolved,
		"consumersResolved": consumersResolved, "consumersUnresolved": consumers - consumersResolved}
	var space, capabilities map[string]any
	if json.Unmarshal([]byte(s.Space), &space) == nil && space != nil {
		out["parameterSpace"] = space
	}
	if json.Unmarshal([]byte(s.Capabilities), &capabilities) == nil && capabilities != nil {
		out["requiredCapabilities"] = capabilities
	}
	return out
}

// dlLoadStep reads one step of a live job.
func (q *request) dlLoadStep(tx querier, p dlPath) (dlJob, dlStepRow, error) {
	j, err := q.dlLoadJob(tx, p, p.Job)
	if err != nil {
		return j, dlStepRow{}, err
	}
	s, err := dlScanStep(tx.QueryRow("SELECT "+dlStepColumns+" FROM aws_deadline_steps WHERE job_arn=? AND step_id=?", j.ARN, p.Step))
	if errors.Is(err, sql.ErrNoRows) {
		return j, s, dlNotFound("step", p.Step)
	}
	return j, s, err
}

func dlGetStep(q *request) (map[string]any, error) {
	p := q.dlPath()
	if err := q.authorize(q.dlJobARN(p, p.Job)); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.dlRead(func(tx *sql.Tx) error {
		j, s, err := q.dlLoadStep(tx, p)
		if err != nil {
			return err
		}
		counts, err := dlCounts(tx, j.ARN, s.ID)
		if err != nil {
			return err
		}
		statuses, err := dlStatuses(tx, j.ARN)
		if err != nil {
			return err
		}
		steps, err := dlSteps(tx, j.ARN)
		out = s.view(j, counts, statuses, steps)
		return err
	})
	if err != nil {
		return nil, err
	}
	return dlOutput(q, out)
}

func dlListSteps(q *request) (map[string]any, error) {
	p := q.dlPath()
	if err := q.authorize(q.dlJobARN(p, p.Job)); err != nil {
		return nil, err
	}
	scope := q.op.Name + "|" + q.dlJobARN(p, p.Job)
	limit, after, err := q.dlPage(scope)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	err = q.dlRead(func(tx *sql.Tx) error {
		j, err := q.dlLoadJob(tx, p, p.Job)
		if err != nil {
			return err
		}
		steps, err := dlSteps(tx, j.ARN)
		if err != nil {
			return err
		}
		statuses, err := dlStatuses(tx, j.ARN)
		if err != nil {
			return err
		}
		summaries := []any{}
		for _, s := range steps {
			if s.Position <= after {
				continue
			}
			if len(summaries) == limit {
				out["nextToken"] = dlToken(scope, s.Position-1)
				break
			}
			counts, err := dlCounts(tx, j.ARN, s.ID)
			if err != nil {
				return err
			}
			summaries = append(summaries, s.view(j, counts, statuses, steps))
		}
		out["steps"] = summaries
		return nil
	})
	if err != nil {
		return nil, err
	}
	return dlOutput(q, out)
}

// dlTaskRow is a stored task.
type dlTaskRow struct {
	Step, Parameters, Status, Target, UpdatedBy string
	Position, Created                           int64
	Updated                                     sql.NullInt64
}

func (t dlTaskRow) id() string {
	return "task-" + strings.TrimPrefix(t.Step, "step-") + "-" + strconv.FormatInt(t.Position, 10)
}

func (t dlTaskRow) view(job dlJob) map[string]any {
	out := map[string]any{"taskId": t.id(), "createdAt": dlTime(t.Created), "createdBy": job.CreatedBy, "runStatus": t.Status, "failureRetryCount": 0}
	if t.Target != "" {
		out["targetRunStatus"] = t.Target
	}
	if t.Updated.Valid {
		out["updatedAt"], out["updatedBy"] = dlTime(t.Updated.Int64), t.UpdatedBy
	}
	var parameters map[string]any
	if json.Unmarshal([]byte(t.Parameters), &parameters) == nil && len(parameters) > 0 {
		out["parameters"] = parameters
	}
	return out
}

const dlTaskColumns = "step_id,parameters,status,target,updated_by,position,created_ms,updated_ms"

func dlScanTask(s interface{ Scan(...any) error }) (dlTaskRow, error) {
	var t dlTaskRow
	err := s.Scan(&t.Step, &t.Parameters, &t.Status, &t.Target, &t.UpdatedBy, &t.Position, &t.Created, &t.Updated)
	return t, err
}

// dlTaskPosition splits a task ID into its step and position; the task must
// belong to the step in the request path.
func dlTaskPosition(p dlPath) (int64, bool) {
	rest, ok := strings.CutPrefix(p.Task, "task-"+strings.TrimPrefix(p.Step, "step-")+"-")
	if !ok {
		return 0, false
	}
	position, err := strconv.ParseInt(rest, 10, 64)
	return position, err == nil
}

func (q *request) dlLoadTask(tx querier, p dlPath) (dlJob, dlTaskRow, error) {
	j, s, err := q.dlLoadStep(tx, p)
	if err != nil {
		return j, dlTaskRow{}, err
	}
	position, ok := dlTaskPosition(p)
	if !ok {
		return j, dlTaskRow{}, dlNotFound("task", p.Task)
	}
	t, err := dlScanTask(tx.QueryRow("SELECT "+dlTaskColumns+" FROM aws_deadline_tasks WHERE job_arn=? AND step_id=? AND position=?", j.ARN, s.ID, position))
	if errors.Is(err, sql.ErrNoRows) {
		return j, t, dlNotFound("task", p.Task)
	}
	return j, t, err
}

func dlGetTask(q *request) (map[string]any, error) {
	p := q.dlPath()
	if err := q.authorize(q.dlJobARN(p, p.Job)); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.dlRead(func(tx *sql.Tx) error {
		j, t, err := q.dlLoadTask(tx, p)
		out = t.view(j)
		return err
	})
	if err != nil {
		return nil, err
	}
	return dlOutput(q, out)
}

func dlListTasks(q *request) (map[string]any, error) {
	p := q.dlPath()
	if err := q.authorize(q.dlJobARN(p, p.Job)); err != nil {
		return nil, err
	}
	scope := q.op.Name + "|" + q.dlJobARN(p, p.Job) + "|" + p.Step
	limit, after, err := q.dlPage(scope)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	err = q.dlRead(func(tx *sql.Tx) error {
		j, s, err := q.dlLoadStep(tx, p)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(q.ctx, "SELECT "+dlTaskColumns+" FROM aws_deadline_tasks WHERE job_arn=? AND step_id=? AND position>? ORDER BY position LIMIT ?", j.ARN, s.ID, after, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		summaries := []any{}
		for rows.Next() {
			t, err := dlScanTask(rows)
			if err != nil {
				return err
			}
			if len(summaries) == limit {
				out["nextToken"] = dlToken(scope, t.Position-1)
				break
			}
			summaries = append(summaries, t.view(j))
		}
		out["tasks"] = summaries
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return dlOutput(q, out)
}

// dlApply sets the run status of the tasks the where clause selects as the
// "Modify a job" page documents for a job or step target status:
//
//   - READY (requeue): every task switches to READY, or PENDING in a step whose
//     dependencies have not all succeeded. The page's step example requeues
//     with PENDING; the simulator treats PENDING as the same requeue.
//   - CANCELED: tasks that are not SUCCEEDED or FAILED become CANCELED.
//   - FAILED: tasks that are not SUCCEEDED become FAILED.
//   - SUCCEEDED: every task becomes SUCCEEDED.
//   - SUSPENDED: tasks that are not SUCCEEDED, CANCELED or FAILED become SUSPENDED.
func (q *request) dlApply(tx *sql.Tx, jobARN, step, target string) error {
	where, args := "job_arn=?", []any{jobARN}
	if step != "" {
		where += " AND step_id=?"
		args = append(args, step)
	}
	now := q.now().UnixMilli()
	set := func(status, extra string) error {
		values := append([]any{status, now, q.principal}, args...)
		_, err := tx.ExecContext(q.ctx, "UPDATE aws_deadline_tasks SET status=?, updated_ms=?, updated_by=? WHERE "+where+extra, values...)
		return err
	}
	// The model's enumeration admits only these six targets.
	switch target {
	case "READY", "PENDING":
		if err := set("READY", ""); err != nil {
			return err
		}
		return q.dlHoldDependents(tx, jobARN, step)
	case "CANCELED":
		return set("CANCELED", " AND status NOT IN ('SUCCEEDED','FAILED')")
	case "FAILED":
		return set("FAILED", " AND status <> 'SUCCEEDED'")
	case "SUCCEEDED":
		return set("SUCCEEDED", "")
	default:
		return set("SUSPENDED", " AND status NOT IN ('SUCCEEDED','CANCELED','FAILED')")
	}
}

// dlHoldDependents moves the READY tasks of requeued steps whose dependencies
// have not all succeeded back to PENDING.
func (q *request) dlHoldDependents(tx *sql.Tx, jobARN, only string) error {
	steps, err := dlSteps(tx, jobARN)
	if err != nil {
		return err
	}
	statuses, err := dlStatuses(tx, jobARN)
	if err != nil {
		return err
	}
	for _, s := range steps {
		if only != "" && s.ID != only {
			continue
		}
		for _, dependency := range s.dependsOn() {
			if statuses[dependency] != "SUCCEEDED" {
				if _, err := tx.ExecContext(q.ctx, "UPDATE aws_deadline_tasks SET status='PENDING' WHERE job_arn=? AND step_id=? AND status='READY'", jobARN, s.ID); err != nil {
					return err
				}
				break
			}
		}
	}
	return nil
}

// dlPropagate applies the step dependency rules after a change: when every
// dependency of a step has succeeded, its PENDING tasks become READY; when a
// dependency newly fails or is canceled, the step's PENDING, READY and
// SUSPENDED tasks become CANCELED. Changes cascade through consumers.
func (q *request) dlPropagate(tx *sql.Tx, jobARN string, before map[string]string) error {
	steps, err := dlSteps(tx, jobARN)
	if err != nil {
		return err
	}
	// Each round only moves PENDING tasks to READY or unfinished tasks to
	// CANCELED, so the rounds end.
	for {
		after, err := dlStatuses(tx, jobARN)
		if err != nil {
			return err
		}
		changed := false
		for _, s := range steps {
			dependencies := s.dependsOn()
			if len(dependencies) == 0 {
				continue
			}
			released, dead := true, false
			for _, dependency := range dependencies {
				status := after[dependency]
				released = released && status == "SUCCEEDED"
				dead = dead || (status == "FAILED" || status == "CANCELED") && before[dependency] != status
			}
			query := ""
			switch {
			case dead:
				query = "UPDATE aws_deadline_tasks SET status='CANCELED' WHERE job_arn=? AND step_id=? AND status IN ('PENDING','READY','SUSPENDED')"
			case released:
				query = "UPDATE aws_deadline_tasks SET status='READY' WHERE job_arn=? AND step_id=? AND status='PENDING'"
			default:
				continue
			}
			result, err := tx.ExecContext(q.ctx, query, jobARN, s.ID)
			if err != nil {
				return err
			}
			if n, _ := result.RowsAffected(); n > 0 {
				changed = true
			}
		}
		if !changed {
			return nil
		}
		before = after
	}
}

// dlWritable refuses changes to an archived job and status changes to a job
// whose creation failed.
func dlWritable(j dlJob, statusChange bool) error {
	if j.Lifecycle == "ARCHIVED" {
		return dlConflict("An archived job can't be scheduled or modified.", "job", j.ID)
	}
	if statusChange && j.Lifecycle == "CREATE_FAILED" {
		return dlConflict("The job's creation failed; it has no tasks to update.", "job", j.ID)
	}
	return nil
}

func dlUpdateJob(q *request) (map[string]any, error) {
	p := q.dlPath()
	workers, hasWorkers := dlInt(q.input["maxWorkerCount"])
	if hasWorkers && workers == 0 {
		return nil, invalid("maxWorkerCount cannot be 0; use -1 for no maximum.")
	}
	if err := q.authorize(q.dlJobARN(p, p.Job)); err != nil {
		return nil, err
	}
	target, _ := q.input["targetTaskRunStatus"].(string)
	lifecycle, _ := q.input["lifecycleStatus"].(string)
	err := q.commit(func(tx *sql.Tx) error {
		j, err := q.dlLoadJob(tx, p, p.Job)
		if err != nil {
			return err
		}
		if err := dlWritable(j, target != "" || lifecycle != ""); err != nil {
			return err
		}
		if target != "" {
			before, err := dlStatuses(tx, j.ARN)
			if err != nil {
				return err
			}
			if err := q.dlApply(tx, j.ARN, "", target); err != nil {
				return err
			}
			if err := q.dlPropagate(tx, j.ARN, before); err != nil {
				return err
			}
			j.Target = target
		}
		if priority, ok := dlInt(q.input["priority"]); ok {
			j.Priority = priority
		}
		if value, ok := dlInt(q.input["maxFailedTasksCount"]); ok {
			j.MaxFailed = sql.NullInt64{Int64: value, Valid: true}
		}
		if value, ok := dlInt(q.input["maxRetriesPerTask"]); ok {
			j.MaxRetries = sql.NullInt64{Int64: value, Valid: true}
		}
		if hasWorkers {
			j.MaxWorkers = workers
		}
		if lifecycle == "ARCHIVED" {
			counts, err := dlCounts(tx, j.ARN, "")
			if err != nil {
				return err
			}
			if !slices.Contains(dlArchivable, dlAggregate(counts)) {
				return dlConflict("Only a job in the FAILED, CANCELED, SUCCEEDED, SUSPENDED or NOT_COMPATIBLE state can be archived.", "job", j.ID)
			}
			j.Lifecycle = "ARCHIVED"
		}
		return exactlyOne(tx.ExecContext(q.ctx, `UPDATE aws_deadline_jobs SET priority=?, max_failed=?, max_retries=?, max_workers=?, target=?, lifecycle=?,
updated_ms=?, updated_by=? WHERE seq=?`, j.Priority, j.MaxFailed, j.MaxRetries, j.MaxWorkers, j.Target, j.Lifecycle, q.now().UnixMilli(), q.principal, j.Seq))
	})
	if err != nil {
		return nil, err
	}
	return dlOutput(q, map[string]any{})
}

func dlUpdateStep(q *request) (map[string]any, error) {
	p := q.dlPath()
	if err := q.authorize(q.dlJobARN(p, p.Job)); err != nil {
		return nil, err
	}
	target, _ := q.input["targetTaskRunStatus"].(string)
	err := q.commit(func(tx *sql.Tx) error {
		j, s, err := q.dlLoadStep(tx, p)
		if err != nil {
			return err
		}
		if err := dlWritable(j, true); err != nil {
			return err
		}
		before, err := dlStatuses(tx, j.ARN)
		if err != nil {
			return err
		}
		if err := q.dlApply(tx, j.ARN, s.ID, target); err != nil {
			return err
		}
		if err := q.dlPropagate(tx, j.ARN, before); err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_deadline_steps SET target=?, updated_ms=?, updated_by=? WHERE job_arn=? AND step_id=?",
			target, q.now().UnixMilli(), q.principal, j.ARN, s.ID))
	})
	if err != nil {
		return nil, err
	}
	return dlOutput(q, map[string]any{})
}

// dlUpdateTask switches one task to the requested status ("the task switches
// to the specified status", Modify a job in Deadline Cloud).
func dlUpdateTask(q *request) (map[string]any, error) {
	p := q.dlPath()
	if err := q.authorize(q.dlJobARN(p, p.Job)); err != nil {
		return nil, err
	}
	target, _ := q.input["targetRunStatus"].(string)
	err := q.commit(func(tx *sql.Tx) error {
		j, t, err := q.dlLoadTask(tx, p)
		if err != nil {
			return err
		}
		if err := dlWritable(j, true); err != nil {
			return err
		}
		before, err := dlStatuses(tx, j.ARN)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_deadline_tasks SET status=?, target=?, updated_ms=?, updated_by=? WHERE job_arn=? AND step_id=? AND position=?",
			target, target, q.now().UnixMilli(), q.principal, j.ARN, t.Step, t.Position)); err != nil {
			return err
		}
		return q.dlPropagate(tx, j.ARN, before)
	})
	if err != nil {
		return nil, err
	}
	return dlOutput(q, map[string]any{})
}

// dlErrorMembers fills the members the AWS Deadline Cloud exception shapes
// require beside message, where a failure does not carry them: reason on
// ValidationException, ConflictException and ServiceQuotaExceededException
// and serviceCode on the quota error. quotaCode is left out because the
// simulator does not know the Service Quotas codes.
func dlErrorMembers(code string, f *fault, shape *Shape, out map[string]any) map[string]any {
	if _, ok := shape.Members["reason"]; ok && out["reason"] == nil {
		switch code {
		case "ValidationException":
			out["reason"] = "OTHER"
			if f.kind == "validation" {
				out["reason"] = "FIELD_VALIDATION_FAILED"
			}
		case "ConflictException":
			out["reason"] = "CONCURRENT_MODIFICATION"
		case "ServiceQuotaExceededException":
			out["reason"] = "SERVICE_QUOTA_EXCEEDED_EXCEPTION"
		}
	}
	if code == "ServiceQuotaExceededException" && out["serviceCode"] == nil {
		out["serviceCode"] = "deadline"
	}
	return out
}
