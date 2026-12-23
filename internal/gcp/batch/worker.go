package batch

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"time"

	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

//go:embed run_script.py
var runScript []byte

// Exit codes that Batch reserves.
const (
	exitUnknown    = 50000 // a failure without a reason of its own
	exitVMRebooted = 50003
	exitTimeout    = 50005
)

// attempt is one run of a task. Nothing of it is recorded before it begins.
type attempt struct {
	job          int64
	index, retry int
	spec         jobSpec
}

// currentRun lets a cancellation stop the guest of its job.
type currentRun struct {
	job  int64
	stop context.CancelFunc
}

var errWithdrawn = errors.New("the job was cancelled or deleted before its task began")

// Run runs the tasks of accepted jobs, one at a time, until ctx ends. It waits
// for a sandbox in line with the Lambda functions of the process and holds at
// most one of the two, so neither can keep the other out.
func (e *Engine) Run(ctx context.Context) {
	for ctx.Err() == nil {
		worked, err := e.runNext(ctx)
		if worked && err == nil {
			continue
		}
		var again <-chan time.Time
		if err != nil {
			again = time.After(time.Second)
		}
		select {
		case <-ctx.Done():
		case <-e.wake:
		case <-again:
		}
	}
}

// runNext runs the next task and reports whether there was one. No transaction
// is open while the guest runs.
func (e *Engine) runNext(ctx context.Context) (bool, error) {
	a, err := e.take(ctx)
	if err != nil || a == nil {
		return false, err
	}
	bundle, err := a.bundle()
	if err != nil {
		return false, err
	}
	interpreter, err := e.config.Python(ctx)
	if err != nil {
		return false, err
	}
	run, stop := context.WithCancel(ctx)
	defer stop()
	e.current.Store(&currentRun{a.job, stop})
	defer e.current.Store(nil)
	began := false
	_, err = interpreter.Run(run, pythonruntime.Invocation{Code: bundle, Handler: "run_script.run", Event: []byte("null"),
		Environment: a.environment(), Timeout: runLimit, Answer: a.spec.limit(),
		Begin: func() error {
			refused := e.begin(run, a)
			began = refused == nil
			return refused
		}})
	if !began {
		if errors.Is(err, errWithdrawn) || run.Err() != nil {
			err = nil
		}
		return true, err
	}
	code, why := outcome(ctx, run, a.spec.limit(), err)
	// The end of a run is recorded even while the simulator is stopping.
	return true, e.transact(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
		return e.conclude(tx, a.job, a.index, code, why)
	})
}

// take selects the next task: of the job that has started, else of the queued
// job with the highest priority and then the longest wait.
func (e *Engine) take(ctx context.Context) (*attempt, error) {
	var next *attempt
	err := e.transact(ctx, func(tx *sql.Tx) error {
		if err := e.recoverRuns(tx); err != nil {
			return err
		}
		var a attempt
		err := tx.QueryRow(`SELECT t.job, t.task, t.retry FROM gcp_batch_tasks t JOIN gcp_batch_jobs j ON j.seq=t.job
 WHERE j.project=? AND t.state='PENDING' AND j.state IN ('QUEUED','SCHEDULED','RUNNING')
 ORDER BY j.state='QUEUED', j.priority DESC, j.seq, t.task LIMIT 1`, e.config.Project).Scan(&a.job, &a.index, &a.retry)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // What recoverRuns did still counts.
		}
		if err != nil {
			return err
		}
		j, _, err := loadAttempt(tx, a.job, a.index, pending)
		if err != nil {
			return err
		}
		a.spec, next = j.spec, &a
		if j.state == queued {
			return e.setJob(tx, &j, scheduled)
		}
		return nil
	})
	return next, err
}

// recoverRuns ends the runs that nothing runs any more. The worker calls it
// only between two runs, so every task that is still RUNNING lost its guest.
func (e *Engine) recoverRuns(tx *sql.Tx) error {
	type key struct {
		job   int64
		index int
	}
	rows, err := tx.Query("SELECT t.job, t.task FROM gcp_batch_tasks t JOIN gcp_batch_jobs j ON j.seq=t.job WHERE j.project=? AND t.state='RUNNING'", e.config.Project)
	lost, err := collect(rows, err, func(row scanner) (key, error) {
		var k key
		return k, row.Scan(&k.job, &k.index)
	})
	if err != nil {
		return err
	}
	for _, k := range lost {
		if err := e.conclude(tx, k.job, k.index, exitVMRebooted, "the simulator stopped during the run or could not record its end,"); err != nil {
			return err
		}
	}
	return nil
}

// loadAttempt reads a job and one of its tasks, which must be in the state.
func loadAttempt(tx *sql.Tx, seq int64, index int, state string) (job, task, error) {
	j, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM gcp_batch_jobs WHERE seq=?", seq))
	if errors.Is(err, sql.ErrNoRows) {
		return j, task{}, errWithdrawn
	}
	if err != nil {
		return j, task{}, err
	}
	found, err := tasksOf(tx, seq, "task=? AND state=?", index, state)
	if err == nil && len(found) == 0 {
		err = errWithdrawn
	}
	if err != nil {
		return j, task{}, err
	}
	return j, found[0], nil
}

// begin records that a sandbox starts the task, unless the job was withdrawn.
func (e *Engine) begin(ctx context.Context, a *attempt) error {
	return e.transact(ctx, func(tx *sql.Tx) error {
		j, t, err := loadAttempt(tx, a.job, a.index, pending)
		if err != nil {
			return err
		}
		if j.state == scheduled {
			if err := e.setJob(tx, &j, running); err != nil {
				return err
			}
		}
		if j.state != running {
			return errWithdrawn
		}
		return e.setTask(tx, &j, &t, running, fmt.Sprintf("attempt %d began", t.retry+1), nil)
	})
}

// conclude records the end of a run and what follows from it: a retry, the
// next task or the end of the job.
func (e *Engine) conclude(tx *sql.Tx, seq int64, index, code int, why string) error {
	j, t, err := loadAttempt(tx, seq, index, running)
	if err != nil {
		return err
	}
	why = fmt.Sprintf("%s with exit code %d", why, code)
	if code == 0 {
		err = e.setTask(tx, &j, &t, succeeded, why, nil)
	} else {
		err = e.setTask(tx, &j, &t, failed, why, &taskExecution{code})
		if retries := j.spec.TaskGroups[0].TaskSpec.MaxRetryCount; err == nil && t.retry < retries && j.state == running {
			t.retry++
			err = e.setTask(tx, &j, &t, pending, fmt.Sprintf("retry %d of %d", t.retry, retries), nil)
		}
	}
	if err != nil {
		return err
	}
	return e.settle(tx, &j)
}

// outcome is the exit status of the interpreter, or why it was stopped. The
// glue always ends the interpreter itself, so a run that returned has failed.
func outcome(ctx, run context.Context, limit time.Duration, err error) (int, string) {
	if status, exited := pythonruntime.ExitCode(err); exited {
		return status & 0xff, "the script ended"
	}
	switch {
	case errors.Is(err, pythonruntime.ErrAnswer), errors.Is(err, context.DeadlineExceeded):
		return exitTimeout, fmt.Sprintf("the task ran over its maximum run time of %s", limit)
	case ctx.Err() != nil:
		return exitVMRebooted, "the simulator was stopped during the run"
	case run.Err() != nil:
		return exitUnknown, "the job was cancelled or deleted during the run"
	}
	return exitUnknown, "the sandbox stopped the run, which has at most 128 MiB of memory and 256 KiB of output,"
}

func (a *attempt) bundle() ([]byte, error) {
	var out bytes.Buffer
	archive := zip.NewWriter(&out)
	for name, source := range map[string][]byte{"run_script.py": runScript, "script.py": []byte(a.spec.TaskGroups[0].TaskSpec.Runnables[0].Script.Text)} {
		file, err := archive.Create(name)
		if err != nil {
			return nil, err
		}
		if _, err := file.Write(source); err != nil {
			return nil, err
		}
	}
	err := archive.Close()
	return out.Bytes(), err
}

// environment is the environment of the task, then that of the runnable, then
// the variables that Batch predefines.
func (a *attempt) environment() map[string]string {
	group := a.spec.TaskGroups[0]
	all := map[string]string{}
	maps.Copy(all, group.TaskSpec.Environment.Variables)
	maps.Copy(all, group.TaskSpec.Runnables[0].Environment.Variables)
	all["BATCH_TASK_INDEX"] = strconv.Itoa(a.index)
	all["BATCH_TASK_COUNT"] = strconv.Itoa(int(group.TaskCount))
	all["BATCH_TASK_RETRY_ATTEMPT"] = strconv.Itoa(a.retry)
	return all
}
