package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

const (
	// batchRunLimit is the most that the interpreter gives one run. AWS Batch
	// allows no timeout under 60 seconds, so this limit always comes first.
	batchRunLimit = 30 * time.Second
	// batchLogLines bounds the events of one attempt. With the number of kept
	// streams (Config.BatchLog) it leaves room in the CloudWatch Logs store,
	// which the whole team shares.
	batchLogLines = 500
)

// batchGuest is the job that the interpreter runs, for the request that stops it.
type batchGuest struct {
	arn, region, queue string
	stop               context.CancelFunc
}

func (e *Engine) stopBatchGuest(match func(*batchGuest) bool) {
	if guest := e.batchGuest.Load(); guest != nil && match(guest) {
		guest.stop()
	}
}

// batchEnd is how an attempt ended.
type batchEnd struct {
	exit   *int   // of the program, if it ended itself
	reason string // of the container, when the program did not end itself
	note   string // about the output, for the reason of the container
	status string // the statusReason of the attempt
	final  bool   // no retry strategy applies
}

var errBatchWithdrawn = errors.New("the job was terminated or deleted before its attempt began")

// batchNotStarted is why the container of an attempt could not start.
type batchNotStarted struct{ reason string }

func (f *batchNotStarted) Error() string { return f.reason }

// RunBatchJobs schedules the submitted jobs of every Region and runs them, one
// at a time, until ctx ends. A job takes turns with the other background runs
// of the process, and no transaction is open while it runs.
func (e *Engine) RunBatchJobs(ctx context.Context) {
	if e == nil || e.cfg.BatchPython == nil {
		return
	}
	// Report the stored jobs that cannot be read once; the ticks leave them out.
	if _, err := batchJobs(e.store.db, "1"); err != nil {
		log.Printf("AWS Batch could not read its stored jobs: %v", err)
	}
	everyTick(ctx, time.Second, func() {
		for ctx.Err() == nil {
			worked, err := e.runBatchJob(ctx)
			if err != nil {
				log.Printf("AWS Batch could not run its next job: %v", err)
			}
			if err != nil || !worked {
				return
			}
		}
	})
}

// runBatchJob runs the next job and reports whether there may be another.
func (e *Engine) runBatchJob(ctx context.Context) (bool, error) {
	job, worked, err := e.placeBatchJob(ctx)
	if err != nil || job == nil {
		return worked, err
	}
	guest, stop := context.WithCancel(ctx)
	defer stop()
	e.batchGuest.Store(&batchGuest{job.ARN, job.Region, job.Parent, stop})
	defer e.batchGuest.Store(nil)
	began := false
	output, err := e.runBatchGuest(guest, job, &began)
	if !began && ctx.Err() != nil {
		return false, nil // The next start of the simulator places the job again.
	}
	// The end of an attempt is recorded even while the simulator is stopping.
	return true, e.changeBatchJob(context.WithoutCancel(ctx), job.ARN, func(ctx context.Context, tx *sql.Tx, job *batchJob) error {
		end := batchOutcome(ctx, guest, began, err)
		if began {
			if err := e.deliverBatchOutput(ctx, tx, job, output, &end); err != nil {
				return err
			}
		}
		job.conclude(e.cfg.Now().UnixMilli(), end)
		return nil
	})
}

func (e *Engine) runBatchGuest(ctx context.Context, job *batchJob, began *bool) (string, error) {
	interpreter, err := e.cfg.BatchPython(ctx)
	if err != nil {
		return "", err
	}
	args, _ := job.arguments()
	in, err := pythonruntime.Program{Source: args[2], Argv: append([]string{"-c"}, args[3:]...)}.Invocation()
	if err != nil {
		return "", err
	}
	in.Environment, in.Timeout, in.Background = job.environment(), batchRunLimit, true
	in.Begin = func() error {
		refused := e.beginBatchJob(ctx, job.ARN)
		*began = refused == nil
		return refused
	}
	result, err := interpreter.Run(ctx, in)
	return result.Logs, err
}

// placeBatchJob moves every unfinished job as far as it can go without its
// program, and returns the one that runs next: of the queue with the highest
// priority, the job that waited longest. A job that no compute environment can
// take blocks its queue, as in AWS Batch.
func (e *Engine) placeBatchJob(ctx context.Context) (next *batchJob, worked bool, err error) {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	jobs, err := batchJobs(tx, batchUnfinished)
	if err != nil {
		return nil, false, err
	}
	now := e.cfg.Now()
	waiting, heads, highest := map[string]bool{}, map[string]bool{}, 0.0
	for _, job := range jobs {
		waiting[job.ID] = true
	}
	// A job is submitted after those it depends on, so they come first here.
	for _, job := range jobs {
		switch {
		case job.placed():
			// The worker comes here only between two runs: this one is lost.
			job.recover(now.UnixMilli())
		case job.text("status") != "RUNNABLE":
			job.resolve(tx, waiting)
		}
		if job.ended() {
			delete(waiting, job.ID)
		}
		if queue := job.Region + "/" + job.Parent; job.text("status") == "RUNNABLE" && !heads[queue] {
			heads[queue] = true
			priority, blocked := job.place(tx, now)
			job.enter("RUNNABLE", blocked)
			if blocked == "" && (next == nil || priority > highest) {
				next, highest = job, priority
			}
		}
		if err := job.save(tx); err != nil {
			return nil, false, err
		}
	}
	if next != nil {
		if _, refusal := next.arguments(); refusal != "" {
			next.enter("FAILED", refusal)
		} else {
			next.enter("STARTING", "")
			for _, member := range []string{"startedAt", "stoppedAt"} {
				delete(next.Document, member)
			}
			for _, member := range []string{"exitCode", "reason", "logStreamName"} {
				delete(next.container(), member)
			}
		}
		if err := next.save(tx); err != nil {
			return nil, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	if next != nil && next.ended() {
		return nil, true, nil
	}
	return next, next != nil, nil
}

// recover ends the attempt of a job whose program nothing runs any more. An
// attempt that had not begun starts again.
func (j *batchJob) recover(now int64) {
	const lost = "The simulator stopped during the attempt or could not record its end."
	if j.text("status") == "RUNNING" || j.Document["isTerminated"] == true {
		j.conclude(now, batchEnd{reason: lost, status: lost})
		return
	}
	j.enter("RUNNABLE", "")
}

// resolve settles a job that waits for the jobs it depends on.
func (j *batchJob) resolve(q querier, waiting map[string]bool) {
	dependencies := refValues(j.Document, "dependsOn[].jobId")
	if slices.ContainsFunc(dependencies, func(id string) bool { return waiting[id] }) {
		j.enter("PENDING", j.text("statusReason"))
		return
	}
	if j.Document["isCancelled"] == true {
		j.enter("FAILED", j.text("statusReason"))
		return
	}
	for _, id := range dependencies {
		found, err := findARN(q, j.Service, strings.TrimSuffix(j.ARN, j.ID)+id)
		if err != nil || found.Document["status"] != "SUCCEEDED" {
			j.enter("FAILED", "The job "+id+", on which this job depends, did not succeed or no longer exists.")
			return
		}
	}
	j.enter("RUNNABLE", "")
}

// place puts the job in the first compute environment of its queue that can
// take it, and returns the priority of the queue, or why the job stays where it
// is. A queue or environment that cannot be read takes no job.
func (j *batchJob) place(q querier, now time.Time) (priority float64, blocked string) {
	queue, err := findIdentity(q, j.Service, j.Region, "jobQueue", "", j.Parent)
	if err != nil {
		return 0, "The job queue cannot be read."
	}
	priority, _ = Number(queue.Document["priority"])
	if platforms, _ := j.Document["platformCapabilities"].([]any); !slices.Contains(platforms, any("FARGATE")) {
		return priority, "The job definition has the platform capability EC2, and the simulator starts no EC2 instances. Register it with FARGATE."
	}
	order, _ := queue.Document["computeEnvironmentOrder"].([]any)
	order = slices.Clone(order)
	position := func(item any) float64 {
		entry, _ := item.(map[string]any)
		n, _ := Number(entry["order"])
		return n
	}
	slices.SortStableFunc(order, func(a, b any) int { return cmp.Compare(position(a), position(b)) })
	var need float64
	for _, item := range refItems(j.Document, "container.resourceRequirements[]") {
		if resource, _ := item.(map[string]any); resource["type"] == "VCPU" {
			need, _ = strconv.ParseFloat(dataText(resource["value"]), 64)
		}
	}
	found, broken, small := 0, 0, 0
	for _, reference := range refValues(map[string]any{"order": order}, "order[].computeEnvironment") {
		environment, err := find(q, j.Service, j.Region, "computeEnvironment", "", reference)
		if err != nil {
			continue // A queue accepts references that do not resolve.
		}
		found++
		batchEnvironmentAt(environment.Document, now)
		most, _ := Number(lookupPath(environment.Document, "computeResources.maxvCpus"))
		switch {
		case environment.Document["status"] == "INVALID":
			broken++
		case environment.Document["status"] != "VALID" || environment.Document["state"] != "ENABLED":
		case need > most:
			small++
		default:
			j.changed = j.changed || j.Document["_environment"] != environment.Name
			j.Document["_environment"] = environment.Name
			return priority, ""
		}
	}
	switch {
	case small > 0:
		return priority, "MISCONFIGURATION:COMPUTE_ENVIRONMENT_MAX_RESOURCE - CE(s) associated with the job queue cannot meet the CPU requirement of the job."
	case found > 0 && broken == found:
		return priority, "ACTION_REQUIRED - CE(s) associated with the job queue are invalid."
	}
	return priority, "The job queue has no compute environment that is ENABLED and VALID."
}

// arguments is the command of the job after parameter substitution, or why the
// simulator cannot run it.
func (j *batchJob) arguments() (args []string, refusal string) {
	parameters, _ := j.Document["parameters"].(map[string]any)
	for _, argument := range refValues(j.Document, "container.command[]") {
		if name, placeholder := strings.CutPrefix(argument, "Ref::"); placeholder {
			if value, given := parameters[name].(string); given {
				argument = value
			}
		}
		args = append(args, argument)
	}
	image := dataText(j.container()["image"])
	switch {
	case !batchPythonImage.MatchString(image):
		return nil, "The simulator has no container runtime and cannot run the image " + image + ". It runs the official image python:3.12 with its own Python " + pythonruntime.Version + "."
	case len(args) < 3 || !batchPythonCommand.MatchString(args[0]) || args[1] != "-c":
		return nil, "The simulator cannot run the command of the container. It runs only [\"python3\", \"-c\", \"<source>\", \"<argument>\"...]."
	}
	return args, ""
}

// environment is that of the container and the variables that AWS Batch sets.
func (j *batchJob) environment() map[string]string {
	all := map[string]string{}
	for _, item := range refItems(j.Document, "container.environment[]") {
		variable, _ := item.(map[string]any)
		all[dataText(variable["name"])] = dataText(variable["value"])
	}
	attempts, _ := j.Document["attempts"].([]any)
	maps.Copy(all, map[string]string{
		"AWS_BATCH_JOB_ID": j.ID, "AWS_BATCH_JQ_NAME": j.Parent, "AWS_BATCH_CE_NAME": j.text("_environment"),
		"AWS_BATCH_JOB_ATTEMPT": fmt.Sprint(len(attempts) + 1),
	})
	return all
}

// changeBatchJob changes one job in its own transaction. A job that was deleted
// with its queue is left out.
func (e *Engine) changeBatchJob(ctx context.Context, arn string, change func(context.Context, *sql.Tx, *batchJob) error) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	found, err := findARN(tx, "batch", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	job := &batchJob{row: found, changed: true}
	if err := change(ctx, tx, job); err != nil {
		return err
	}
	if err := job.save(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// beginBatchJob records that the interpreter starts the job. Its log stream is
// created first, because without one the container of AWS Batch does not start.
func (e *Engine) beginBatchJob(ctx context.Context, arn string) error {
	began := false
	err := e.changeBatchJob(ctx, arn, func(ctx context.Context, tx *sql.Tx, job *batchJob) error {
		if job.Document["isTerminated"] == true {
			return errBatchWithdrawn
		}
		if e.cfg.BatchLog != nil {
			id, err := newID("uuid", "")
			if err != nil {
				return err
			}
			arn := job.text("jobDefinition")
			family, _, _ := strings.Cut(arn[strings.LastIndex(arn, "/")+1:], ":")
			stream := family + "/default/" + strings.ReplaceAll(id, "-", "")
			refused, err := job.log(ctx, tx, e, stream, nil)
			if err != nil {
				return err
			}
			if refused != "" {
				return &batchNotStarted{refused}
			}
			job.container()["logStreamName"] = stream
		}
		job.Document["startedAt"] = e.cfg.Now().UnixMilli()
		job.enter("RUNNING", "")
		began = true
		return nil
	})
	if err == nil && !began {
		return errBatchWithdrawn
	}
	return err
}

func (j *batchJob) log(ctx context.Context, tx *sql.Tx, e *Engine, stream string, messages []string) (string, error) {
	return attemptDelivery(ctx, tx, func() error {
		return e.cfg.BatchLog(ctx, tx, BatchLog{Region: j.Region, Group: batchLogGroup, Stream: stream, Role: dataText(j.container()["executionRoleArn"]), Messages: messages})
	})
}

// deliverBatchOutput puts the output of an attempt in its log stream, one event
// for each line, and notes output that is not there.
func (e *Engine) deliverBatchOutput(ctx context.Context, tx *sql.Tx, job *batchJob, output string, end *batchEnd) error {
	stream := dataText(job.container()["logStreamName"])
	lines := slices.DeleteFunc(strings.Split(strings.ToValidUTF8(output, "\uFFFD"), "\n"), func(line string) bool { return line == "" })
	if stream == "" || len(lines) == 0 {
		return nil
	}
	if len(output) >= pythonruntime.MaxLogBytes || len(lines) > batchLogLines {
		lines, end.note = lines[:min(len(lines), batchLogLines)], fmt.Sprintf("The log stream has at most the first %d bytes and %d lines.", pythonruntime.MaxLogBytes, batchLogLines)
	}
	refused, err := job.log(ctx, tx, e, stream, lines)
	if refused != "" {
		end.note = "The output was not stored: " + refused
	}
	return err
}

// batchOutcome is how the run of an attempt ended, given its error.
func batchOutcome(ctx, guest context.Context, began bool, err error) batchEnd {
	if status, exited := pythonruntime.ExitCode(err); exited && began {
		status &= 0xff
		return batchEnd{exit: &status, status: "Essential container in task exited"}
	}
	var refused *batchNotStarted
	if errors.As(err, &refused) {
		return batchEnd{reason: "ResourceInitializationError: " + refused.reason, status: "Task failed to start"}
	}
	end := batchEnd{reason: "The sandbox stopped the program, which has at most 256 KiB of output."}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		end = batchEnd{reason: fmt.Sprintf("Job attempt duration exceeded the limit of the simulator, %s.", batchRunLimit), final: true}
	case guest.Err() != nil || errors.Is(err, errBatchWithdrawn):
		end.reason = "The program was stopped by a request or with the simulator."
	case !began:
		log.Printf("AWS Batch could not start the interpreter for a job: %v", err)
		end = batchEnd{reason: "The simulator could not start its interpreter for the job.", final: true}
	}
	end.status = end.reason
	return end
}

// conclude records the end of an attempt and what follows from it: another
// attempt or the end of the job.
func (j *batchJob) conclude(now int64, end batchEnd) {
	started, terminated := j.Document["startedAt"], j.Document["isTerminated"] == true
	if started == nil && terminated {
		j.enter("FAILED", j.text("statusReason"))
		return
	}
	container, detail := j.container(), map[string]any{}
	if end.exit != nil {
		container["exitCode"] = *end.exit
	}
	if reason := []rune(strings.TrimSpace(end.reason + " " + end.note)); len(reason) > 0 {
		container["reason"] = string(reason[:min(len(reason), 255)])
	}
	for _, member := range []string{"exitCode", "reason", "logStreamName"} {
		if value, given := container[member]; given {
			detail[member] = value
		}
	}
	attempt := map[string]any{"container": detail, "statusReason": end.status}
	if started != nil {
		attempt["startedAt"], attempt["stoppedAt"], j.Document["stoppedAt"] = started, now, now
	}
	attempts, _ := j.Document["attempts"].([]any)
	j.Document["attempts"] = append(attempts, attempt)
	switch {
	case terminated:
		j.enter("FAILED", j.text("statusReason"))
	case end.exit != nil && *end.exit == 0:
		j.enter("SUCCEEDED", end.status)
	case !end.final && j.retries(end):
		j.enter("RUNNABLE", "")
	default:
		j.enter("FAILED", end.status)
	}
}

// retries applies the retry strategy to the attempt that just failed. When no
// condition matches, the job is retried, as documented.
func (j *batchJob) retries(end batchEnd) bool {
	attempts, _ := j.Document["attempts"].([]any)
	if most, _ := Number(lookupPath(j.Document, "retryStrategy.attempts")); float64(len(attempts)) >= most {
		return false
	}
	observed := map[string]string{"onStatusReason": end.status, "onReason": end.reason}
	if end.exit != nil {
		observed["onExitCode"] = strconv.Itoa(*end.exit)
	}
	for _, item := range refItems(j.Document, "retryStrategy.evaluateOnExit[]") {
		rule, _ := item.(map[string]any)
		if !slices.ContainsFunc([]string{"onStatusReason", "onReason", "onExitCode"}, func(member string) bool {
			pattern, given := rule[member].(string)
			return given && !batchMatches(pattern, observed[member])
		}) {
			return strings.EqualFold(dataText(rule["action"]), "RETRY")
		}
	}
	return true
}
