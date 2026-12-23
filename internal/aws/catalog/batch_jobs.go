package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// AWS Batch jobs are rows of the catalog: kind "job", parent = job queue, so a
// queue that is deleted takes its jobs with it. The document is the JobDetail
// that DescribeJobs answers with, and its status is the only record of what is
// left to do: the worker in batch_worker.go finds its work there.
// "_environment" names the compute environment that a job was placed in.
const (
	batchJobsPerQueue = 100
	// batchJobBytes leaves room for the attempts and the reasons of a job in
	// its row, so that the end of a job can always be stored.
	batchJobBytes = 40 << 10
	batchReason   = 1024 // documented characters of a cancellation reason
	batchLogGroup = "/aws/batch/job"
	// batchUnfinished selects the jobs that the worker has to finish.
	batchUnfinished = `CASE WHEN json_valid(document) AND json_valid(tags) THEN json_extract(document,'$.status') NOT IN ('SUCCEEDED','FAILED') ELSE 0 END`
)

var (
	batchStatuses = []string{"SUBMITTED", "PENDING", "RUNNABLE", "STARTING", "RUNNING", "SUCCEEDED", "FAILED"}
	batchJobName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	// batchPythonImage are the names of the official Docker image of the Python
	// release that the simulator's interpreter is.
	batchPythonImage   = regexp.MustCompile(`^((docker\.io/)?library/|public\.ecr\.aws/docker/library/)?python:3\.12(` + regexp.QuoteMeta(strings.TrimPrefix(pythonruntime.Version, "3.12")) + `)?(-(slim|(slim-)?(bookworm|trixie)|alpine))?$`)
	batchPythonCommand = regexp.MustCompile(`^(/usr/local/bin/)?python(3(\.12)?)?$`)
)

// BatchRunner runs the programs of AWS Batch jobs.
type BatchRunner interface {
	Run(context.Context, pythonruntime.Invocation) (pythonruntime.Result, error)
}

// BatchLog is a step in the log stream of one job attempt: the creation of the
// stream or, with Messages, the output of the attempt.
type BatchLog struct {
	Region, Group, Stream, Role string
	Messages                    []string
}

// batchJob is a stored job in the transaction that may change it.
type batchJob struct {
	row
	changed bool
}

func (j *batchJob) text(member string) string { return dataText(j.Document[member]) }
func (j *batchJob) ended() bool {
	return slices.Contains([]string{"SUCCEEDED", "FAILED"}, j.text("status"))
}

// placed reports whether the job holds the interpreter or waits for it.
func (j *batchJob) placed() bool {
	return slices.Contains([]string{"STARTING", "RUNNING"}, j.text("status"))
}

func (j *batchJob) container() map[string]any {
	container, ok := j.Document["container"].(map[string]any)
	if !ok {
		container = map[string]any{}
		j.Document["container"] = container
	}
	return container
}

// enter moves the job to a state, with the reason that AWS Batch shows or none.
func (j *batchJob) enter(status, reason string) {
	j.changed = j.changed || j.text("status") != status || j.text("statusReason") != reason
	j.Document["status"] = status
	delete(j.Document, "statusReason")
	if reason != "" {
		j.Document["statusReason"] = reason
	}
}

// withdraw ends a job at the caller's request; stopped is the member that says
// how. A job that waits for others ends when those have, as documented.
func (j *batchJob) withdraw(stopped, reason string) {
	status := "FAILED"
	if j.placed() || j.text("status") == "PENDING" {
		status = j.text("status")
	}
	j.Document[stopped] = true
	j.enter(status, reason)
	j.changed = true
}

// save stores a changed job. It leaves the aggregate budget to the requests
// that add rows: a job must be able to end when the catalog is full.
func (j *batchJob) save(tx *sql.Tx) error {
	if !j.changed {
		return nil
	}
	if err := updateUnchecked(tx, j.row); err != nil {
		return err
	}
	j.Generation++
	j.changed = false
	return nil
}

// batchJobs reads the jobs that a condition selects, oldest first. A row that
// cannot be read is logged and left out, so it stops no other job.
func batchJobs(q querier, where string, args ...any) ([]*batchJob, error) {
	rows, err := q.Query("SELECT "+columns+" FROM aws_catalog_resources WHERE service='batch' AND kind='job' AND "+where+" ORDER BY seq", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []*batchJob
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			log.Printf("AWS Batch leaves out a stored job: %v", err)
			continue
		}
		jobs = append(jobs, &batchJob{row: r})
	}
	return jobs, rows.Err()
}

func batchCheckSubmit(input map[string]any) error {
	if err := batchOnly("SubmitJob", input, "jobName", "jobQueue", "jobDefinition", "parameters", "containerOverrides", "dependsOn", "retryStrategy", "timeout", "tags"); err != nil {
		return err
	}
	if !batchJobName.MatchString(dataText(input["jobName"])) {
		return invalid("jobName must start with a letter or digit and hold at most 128 letters, digits, hyphens or underscores.")
	}
	overrides, _ := input["containerOverrides"].(map[string]any)
	if err := batchOnly("containerOverrides", overrides, "command", "environment", "resourceRequirements"); err != nil {
		return err
	}
	command, given := overrides["command"].([]any)
	if given && slices.Contains(command, any("")) {
		return invalid("The command of containerOverrides can't contain an empty string.")
	}
	dependencies, _ := input["dependsOn"].([]any)
	if len(dependencies) > 20 {
		return invalid("A job can depend upon a maximum of 20 jobs.")
	}
	for _, item := range dependencies {
		dependency, _ := item.(map[string]any)
		if err := batchOnly("dependsOn, because it has no array jobs", dependency, "jobId"); err != nil {
			return err
		}
	}
	return batchRunRules(input)
}

// batchDefinition finds the revision that a request names, or the latest active
// one of a name. The ARN is what the caller must be allowed to submit; the row
// has no ARN of its own when there is no such revision.
func (q *request) batchDefinition(identifier string) (row, string, error) {
	res := q.b.spec.resource("jobDefinition")
	prefix := q.formatARN(res, "", "", nil)
	name := strings.TrimPrefix(identifier, prefix)
	arn := prefix + name
	if strings.HasPrefix(name, "arn:") {
		return row{}, name, nil
	}
	if batchDefinitionRevision.MatchString(name) {
		found, err := findARN(q.e.store.db, q.b.spec.Model, arn)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		return found, arn, err
	}
	revisions, err := list(q.e.store.db, q.b.spec.Model, q.region, res.Kind, "")
	if err != nil {
		return row{}, "", err
	}
	var latest row
	newest := 0.0
	for _, saved := range revisions {
		revision, _ := Number(saved.Document["revision"])
		if saved.Document["jobDefinitionName"] == name && saved.Document["status"] == "ACTIVE" && revision > newest {
			latest, newest, arn = saved, revision, saved.ARN
		}
	}
	return latest, arn, nil
}

// batchAccepts reports why a queue takes no job.
func batchAccepts(queue map[string]any) error {
	services, _ := queue["serviceEnvironmentOrder"].([]any)
	switch {
	case queue["state"] != "ENABLED":
		return invalid("The job queue is not ENABLED, so it accepts no jobs.")
	case dataText(queue["schedulingPolicyArn"]) != "":
		return invalid("The simulator schedules only FIFO job queues, not one with a scheduling policy.")
	case len(services) != 0 || queue["jobQueueType"] == "SAGEMAKER_TRAINING":
		return invalid("A job queue of service environments takes service jobs, which the simulator does not run.")
	}
	return nil
}

func batchSubmitJob(q *request) (map[string]any, error) {
	res := q.resource()
	queue, err := q.parentRow(res)
	if err != nil {
		return nil, err
	}
	identifier := dataText(q.input["jobDefinition"])
	definition, arn, err := q.batchDefinition(identifier)
	if err != nil {
		return nil, err
	}
	for _, target := range []string{queue.ARN, arn} {
		if err := q.authorize(target); err != nil {
			return nil, err
		}
	}
	if definition.ARN == "" || definition.Document["status"] != "ACTIVE" {
		return nil, invalid("There is no ACTIVE job definition %s.", identifier)
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	name := dataText(q.input["jobName"])
	job := row{Service: q.b.spec.Model, Region: q.region, Kind: res.Kind, Parent: queue.ID, ID: id, Name: name, ARN: q.formatARN(res, id, name, queue), Tags: map[string]string{}}
	if tags, given := q.input["tags"].(map[string]any); given && len(tags) > 0 {
		if err := q.authorizeAction("batch:TagResource", job.ARN); err != nil {
			return nil, err
		}
		member := q.tagMember(q.official.Input)
		job.Tags = q.tagsFrom(q.b.model.shape(q.official.Input).Members[member].Shape, tags)
		if len(job.Tags) > q.tagLimit() {
			return nil, &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", q.tagLimit())}
		}
	}
	job.Document = map[string]any{
		"jobArn": job.ARN, "jobId": id, "jobName": name, "jobQueue": queue.ARN, "jobDefinition": definition.ARN,
		"status": "SUBMITTED", "createdAt": q.now().UnixMilli(), "attempts": []any{}, "dependsOn": []any{},
		"platformCapabilities": definition.Document["platformCapabilities"],
	}
	for _, member := range []string{"retryStrategy", "timeout", "dependsOn"} {
		if value, given := q.input[member]; given {
			job.Document[member] = stored(value)
		} else if value, given := definition.Document[member]; given {
			job.Document[member] = value
		}
	}
	parameters := map[string]any{}
	for _, source := range []any{definition.Document["parameters"], q.input["parameters"]} {
		values, _ := source.(map[string]any)
		maps.Copy(parameters, values)
	}
	job.Document["parameters"] = parameters
	container, err := batchOverridden(definition.Document, q.input["containerOverrides"])
	if err != nil {
		return nil, err
	}
	job.Document["container"] = container
	document, _, err := encodeRow(job)
	if err != nil {
		return nil, err
	}
	if len(document) > batchJobBytes {
		return nil, invalid("The job with its definition and overrides exceeds the simulator's %d bytes.", batchJobBytes)
	}
	if err := q.commit(func(tx *sql.Tx) error {
		current, err := findARN(tx, queue.Service, queue.ARN)
		if errors.Is(err, sql.ErrNoRows) || err == nil && current.Seq != queue.Seq {
			return q.missingResource("jobQueue", queue.ID, "The job queue no longer exists.")
		}
		if err != nil {
			return err
		}
		if err := batchAccepts(current.Document); err != nil {
			return err
		}
		dependencies := refValues(job.Document, "dependsOn[].jobId")
		for _, dependency := range dependencies {
			if _, err := findARN(tx, job.Service, q.formatARN(res, dependency, "", queue)); errors.Is(err, sql.ErrNoRows) {
				return invalid("The job %s of dependsOn does not exist.", dependency)
			} else if err != nil {
				return err
			}
		}
		if err := batchMakeRoom(tx, job.Region, queue.ID, dependencies); err != nil {
			return err
		}
		return insertNewResource(tx, res, &job, queue)
	}); err != nil {
		return nil, err
	}
	return q.output(job, queue), nil
}

// batchOverridden is the container of a definition with the overrides of a job,
// checked like that of a definition.
func batchOverridden(definition map[string]any, overrides any) (map[string]any, error) {
	base, _ := definition["containerProperties"].(map[string]any)
	container := maps.Clone(base)
	values, _ := overrides.(map[string]any)
	if command, given := values["command"]; given {
		container["command"] = stored(command)
	}
	for member, key := range map[string]string{"environment": "name", "resourceRequirements": "type"} {
		given, _ := values[member].([]any)
		if len(given) == 0 {
			continue
		}
		items, _ := container[member].([]any)
		items = slices.Clone(items)
		for _, item := range given {
			override, _ := stored(item).(map[string]any)
			at := slices.IndexFunc(items, func(item any) bool {
				existing, _ := item.(map[string]any)
				return existing[key] == override[key]
			})
			if at < 0 {
				items = append(items, override)
			} else {
				items[at] = override
			}
		}
		container[member] = items
	}
	platforms, _ := definition["platformCapabilities"].([]any)
	return container, batchContainer(container, dataText(append(platforms, "EC2")[0]))
}

// batchMakeRoom removes the oldest finished job of a full queue on which
// neither the new job, with its dependencies, nor an unfinished job depends.
// Without one, the limit of the kind refuses.
func batchMakeRoom(tx *sql.Tx, region, queue string, dependencies []string) error {
	count, err := countKind(tx, "batch", region, "job", queue)
	if err != nil || count < batchJobsPerQueue {
		return err
	}
	jobs, err := batchJobs(tx, "region=? AND parent=?", region, queue)
	if err != nil {
		return err
	}
	unfinished, err := batchJobs(tx, "region=? AND "+batchUnfinished, region)
	if err != nil {
		return err
	}
	for _, job := range unfinished {
		dependencies = append(dependencies, refValues(job.Document, "dependsOn[].jobId")...)
	}
	for _, job := range jobs {
		if job.ended() && !slices.Contains(dependencies, job.ID) {
			return deleteRow(tx, job.row)
		}
	}
	return nil
}

// batchDescribeJobs leaves out an ID that names no job, as AWS Batch does.
func batchDescribeJobs(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	ids, _ := q.input["jobs"].([]any)
	if len(ids) == 0 || len(ids) > 100 {
		return nil, invalid("jobs must hold 1 to 100 job IDs.")
	}
	page, seen := []row{}, map[any]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		found, err := findARN(q.e.store.db, q.b.spec.Model, q.formatARN(q.resource(), dataText(id), "", nil))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		page = append(page, found)
	}
	return q.listOutput(page, nil, "", ""), nil
}

func batchListJobs(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if err := batchOnly("ListJobs", q.input, "jobQueue", "jobStatus", "filters", "maxResults", "nextToken"); err != nil {
		return nil, err
	}
	if dataText(q.input["jobQueue"]) == "" {
		return nil, invalid("jobQueue is required.")
	}
	keep, limit, err := batchJobFilter(q.input)
	if err != nil {
		return nil, err
	}
	if given, ok := q.input["maxResults"].(int64); ok {
		if given < 1 {
			return nil, invalid("maxResults must be at least 1.")
		}
		limit = min(limit, int(min(given, maxListLimit)))
	}
	queue, err := q.parentRow(q.resource())
	if err != nil {
		return nil, err
	}
	scope := fmt.Sprintf("%s %d", fingerprint(q.input, "nextToken", "maxResults"), queue.Seq)
	before := int64(0)
	if token, given := q.input["nextToken"].(string); given {
		var valid bool
		if before, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return nil, invalid("Invalid pagination token for this request.")
		}
	}
	jobs, err := batchJobs(q.e.store.db, "region=? AND parent=?", q.region, queue.ID)
	if err != nil {
		return nil, err
	}
	page, next := []row{}, ""
	for _, job := range slices.Backward(jobs) { // the most recent first, as documented
		if before != 0 && job.Seq >= before || !keep(job) {
			continue
		}
		if len(page) == limit {
			next = pageToken(q.op.Name, q.region, scope, page[limit-1].Seq)
			break
		}
		page = append(page, job.row)
	}
	return q.listOutput(page, queue, "nextToken", next), nil
}

// batchMatches compares with a pattern that may end with an asterisk.
func batchMatches(pattern, text string) bool {
	if prefix, open := strings.CutSuffix(pattern, "*"); open {
		return strings.HasPrefix(text, prefix)
	}
	return pattern == text
}

// batchJobFilter returns what ListJobs selects and its largest page: by the
// status, or by the one filter that takes its place.
func batchJobFilter(input map[string]any) (func(*batchJob) bool, int, error) {
	filters, _ := input["filters"].([]any)
	if len(filters) == 0 {
		status, given := input["jobStatus"].(string)
		if !given {
			status = "RUNNING"
		}
		if !slices.Contains(batchStatuses, status) {
			return nil, 0, invalid("jobStatus must be one of %s.", strings.Join(batchStatuses, ", "))
		}
		return func(j *batchJob) bool { return j.text("status") == status }, maxListLimit, nil
	}
	filter, _ := filters[0].(map[string]any)
	values, _ := filter["values"].([]any)
	if len(filters) != 1 || len(values) != 1 {
		return nil, 0, invalid("ListJobs takes one filter with one value.")
	}
	value, limit := dataText(values[0]), 100
	switch name := dataText(filter["name"]); name {
	case "JOB_NAME":
		return func(j *batchJob) bool { return batchMatches(strings.ToLower(value), strings.ToLower(j.Name)) }, limit, nil
	case "JOB_DEFINITION":
		return func(j *batchJob) bool {
			arn := j.text("jobDefinition")
			family, _, _ := strings.Cut(arn[strings.LastIndex(arn, "/")+1:], ":")
			return arn == value || batchMatches(value, family)
		}, limit, nil
	case "BEFORE_CREATED_AT", "AFTER_CREATED_AT":
		at, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return nil, 0, invalid("%s needs a number of milliseconds since 1970.", name)
		}
		return func(j *batchJob) bool {
			created, _ := Number(j.Document["createdAt"])
			return name == "BEFORE_CREATED_AT" && created < float64(at) || name == "AFTER_CREATED_AT" && created > float64(at)
		}, limit, nil
	}
	return nil, 0, invalid("ListJobs filters by JOB_NAME, JOB_DEFINITION, BEFORE_CREATED_AT or AFTER_CREATED_AT.")
}

// batchCancelJob serves CancelJob, which leaves a placed job alone and still
// succeeds, and TerminateJob, which stops it too.
func batchCancelJob(q *request) (map[string]any, error) {
	id, reason := dataText(q.input["jobId"]), dataText(q.input["reason"])
	arn := q.formatARN(q.b.spec.resource("job"), id, "", nil)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if reason == "" || utf8.RuneCountInString(reason) > batchReason {
		return nil, invalid("reason must hold 1 to %d characters.", batchReason)
	}
	stop := false
	err := q.commit(func(tx *sql.Tx) error {
		found, err := findARN(tx, q.b.spec.Model, arn)
		if errors.Is(err, sql.ErrNoRows) {
			return q.missingResource("job", id, fmt.Sprintf("The job %s does not exist.", id))
		}
		if err != nil {
			return err
		}
		job := &batchJob{row: found}
		stop = job.placed() && q.op.Name == "TerminateJob"
		switch {
		case stop:
			job.withdraw("isTerminated", reason)
		case !job.placed() && !job.ended():
			job.withdraw("isCancelled", reason)
		}
		return job.save(tx)
	})
	if err != nil {
		return nil, err
	}
	if stop {
		q.e.stopBatchGuest(func(g *batchGuest) bool { return g.arn == arn })
	}
	return map[string]any{}, nil
}

// batchQueueDeleting stops the job of a queue that is deleted with its jobs.
func batchQueueDeleting(q *request, _ *sql.Tx, queue *row) error {
	q.e.stopBatchGuest(func(g *batchGuest) bool { return g.region == queue.Region && g.queue == queue.ID })
	return nil
}

// batchEnvironmentAt derives whether jobs can run in a compute environment.
// The simulator has no instance and no cluster, only the interpreter that takes
// the place of Fargate; every other kind stays CREATING and says why.
func batchEnvironmentAt(environment map[string]any, _ time.Time) {
	resources, _ := environment["computeResources"].(map[string]any)
	status, reason := "CREATING", ""
	switch {
	case environment["containerOrchestrationType"] == "EKS":
		reason = "The simulator has no Kubernetes nodes, so no job runs in this compute environment."
	case environment["type"] == "UNMANAGED":
		reason = "The simulator has no container instances that could join this compute environment, so no job runs in it."
	case resources["type"] != "FARGATE" && resources["type"] != "FARGATE_SPOT":
		reason = "The simulator starts no EC2 instances, so no job runs in this compute environment. Use FARGATE."
	default:
		status, reason = "VALID", "ComputeEnvironment Healthy"
		for _, member := range []string{"securityGroupIds", "subnets"} {
			if values, _ := resources[member].([]any); len(values) == 0 {
				status, reason = "INVALID", "CLIENT_ERROR - Fargate resources need at least one entry in "+member+"."
			}
		}
		for _, member := range slices.Sorted(maps.Keys(resources)) {
			if !slices.Contains([]string{"type", "maxvCpus", "subnets", "securityGroupIds"}, member) {
				status, reason = "INVALID", "CLIENT_ERROR - "+member+" isn't applicable to Fargate resources."
			}
		}
	}
	environment["status"], environment["statusReason"] = status, reason
}
