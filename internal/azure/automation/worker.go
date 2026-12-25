package automation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/recurrence"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

const (
	// maxRun is the longest run of a runbook. Azure allows three hours.
	maxRun = 30 * time.Second
	// maxStart is a run with the start of the interpreter.
	maxStart = maxRun + 30*time.Second
	// pause follows a failure of the simulator.
	pause = 10 * time.Second
)

// Run creates the jobs of the schedules that are due and runs the jobs, one at
// a time, until the context ends.
func (e *Engine) Run(ctx context.Context) {
	resting := map[string]time.Time{}
	for ctx.Err() == nil {
		scheduled := e.due(ctx, resting)
		worked, err := e.work(ctx)
		if worked && err == nil {
			continue
		}
		wait := time.Second
		if err = errors.Join(scheduled, err); err != nil && ctx.Err() == nil {
			log.Printf("azure automation: %v", err)
			wait = pause
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		case <-e.wake:
		}
	}
}

// due creates the jobs of every schedule whose time has come. A failure with
// one schedule does not stop the others.
func (e *Engine) due(ctx context.Context, resting map[string]time.Time) error {
	keys := []string{}
	failed := e.within(ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT schedule FROM azure_automation_schedules WHERE next BETWEEN 1 AND ? ORDER BY next", e.now().UnixMilli())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				return err
			}
			keys = append(keys, key)
		}
		return rows.Err()
	})
	for _, key := range keys {
		if time.Now().Before(resting[key]) {
			continue
		}
		delete(resting, key)
		if err := e.within(ctx, func(tx *sql.Tx) error { return e.fire(tx, key) }); err != nil {
			resting[key] = time.Now().Add(pause)
			failed = errors.Join(failed, fmt.Errorf("a schedule could not start its jobs: %w", err))
		}
	}
	return failed
}

// fire creates a job for every runbook that is linked to a schedule, and stores
// the next time with them, so that a time leads to one job each.
func (e *Engine) fire(tx *sql.Tx, key string) error {
	document, err := e.cfg.Catalog.Lookup(tx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // The schedule was deleted meanwhile.
	}
	if err != nil {
		return err
	}
	properties, _ := document["properties"].(map[string]any)
	rule, err := recurrence.Parse(properties)
	if err != nil {
		return err
	}
	next := rule.Next(e.now())
	if err := e.cfg.Catalog.Edit(tx, key, func(document map[string]any) { arm.SetNextRun(document, next) }); err != nil {
		return err
	}
	if err := setNext(tx, key, next); err != nil {
		return err
	}
	found, err := links(tx, "WHERE schedule=? ORDER BY id", key)
	if err != nil {
		return err
	}
	for _, l := range found {
		j, err := e.job(tx, l.account, l.Properties)
		if err != nil {
			return err
		}
		j.Name, j.Schedule = j.ID, member(document, "name")
		if err := j.create(tx); errors.Is(err, errFull) {
			log.Printf("azure automation: a schedule left out a job, because too many jobs wait")
		} else if err != nil {
			return err
		}
	}
	return nil
}

// setNext stores the next time of a schedule for the worker.
func setNext(tx *sql.Tx, key string, next time.Time) error {
	at := int64(0)
	if !next.IsZero() {
		at = next.UnixMilli()
	}
	_, err := tx.Exec("INSERT INTO azure_automation_schedules(schedule,next) VALUES(?1,?2) ON CONFLICT(schedule) DO UPDATE SET next=?2", key, at)
	return err
}

var errWithdrawn = errors.New("the job was stopped or deleted before it began")

// work runs the job that has waited longest, and reports whether there was one.
// No transaction is open while a runbook runs.
func (e *Engine) work(ctx context.Context) (bool, error) {
	j, err := e.take(ctx)
	if err != nil || j == nil {
		return false, err
	}
	in, err := pythonruntime.Program{Source: j.Content, Argv: append([]string{pythonruntime.ProgramFile}, j.arguments()...)}.Invocation()
	if err != nil {
		return false, err
	}
	interpreter, err := e.cfg.Python(ctx)
	if err != nil {
		return false, err
	}
	run, stop := context.WithCancel(ctx)
	defer stop()
	e.current.Store(&running{j.seq, stop})
	defer e.current.Store(nil)
	began := false
	in.Timeout, in.Answer, in.Background = maxStart, maxRun, true
	in.Begin = func() error {
		err := e.begin(run, j)
		began = err == nil
		return err
	}
	result, err := interpreter.Run(run, in)
	if !began && (errors.Is(err, errWithdrawn) || run.Err() != nil) {
		return true, nil
	}
	status, problem := outcome(run, err, result.Logs)
	if !began {
		// Another try would keep the jobs behind this one waiting.
		log.Printf("azure automation: a job could not start: %v", err)
		status, problem = "Failed", "The simulator could not start the runbook."
	}
	return true, e.conclude(ctx, j, status, problem, j.split(result.Logs))
}

const interrupted = "The simulator ended while the job ran."

// take finds the next job. Between two runs nothing runs, so a job that is
// still marked as running lost its interpreter when the simulator ended.
func (e *Engine) take(ctx context.Context) (next *job, err error) {
	err = e.within(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE azure_automation_jobs SET problem=CASE status WHEN 'Running' THEN ?1 ELSE '' END,
 status=CASE status WHEN 'Running' THEN 'Failed' ELSE 'Stopped' END, ended=?2, changed=?2 WHERE ended=0 AND status<>'New'`, interrupted, e.now().UnixMilli()); err != nil {
			return err
		}
		found, err := jobs(tx, complete, "WHERE ended=0 ORDER BY seq LIMIT 1")
		if len(found) > 0 {
			next = found[0]
		}
		return err
	})
	return next, err
}

func (e *Engine) begin(ctx context.Context, j *job) error {
	return e.within(ctx, func(tx *sql.Tx) error {
		changed, err := tx.Exec("UPDATE azure_automation_jobs SET status='Running',started=?1,changed=?1 WHERE seq=?2 AND status='New'", e.now().UnixMilli(), j.seq)
		if err != nil {
			return err
		}
		if n, err := changed.RowsAffected(); err != nil || n != 1 {
			return errors.Join(err, errWithdrawn)
		}
		return nil
	})
}

// outcome reads the end of a runbook from the error of its run.
func outcome(run context.Context, err error, logs string) (status, problem string) {
	code, ended := pythonruntime.ExitCode(err)
	switch {
	case err == nil, ended && code == 0:
		return "Completed", ""
	case ended:
		lines := strings.Split(strings.TrimSpace(logs), "\n")
		return "Failed", cut(fmt.Sprintf("The runbook ended with the exit status %d. %s", code, lines[len(lines)-1]))
	case run.Err() != nil:
		return "Failed", interrupted // A job that a request stopped is marked as stopping.
	case errors.Is(err, pythonruntime.ErrAnswer), errors.Is(err, context.DeadlineExceeded):
		return "Failed", fmt.Sprintf("The simulator ends a job after %s.", maxRun)
	}
	return "Failed", cut("The interpreter ended the runbook: " + err.Error())
}

func cut(text string) string {
	if len(text) > 2000 {
		text = text[:2000]
	}
	return strings.TrimSpace(strings.ToValidUTF8(strings.ReplaceAll(text, "\x00", ""), "?"))
}

// conclude stores the end of a job, also while the simulator is stopping.
func (e *Engine) conclude(ctx context.Context, j *job, status, problem string, streams []stream) error {
	return e.within(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
		data := encode(streams)
		if _, err := tx.Exec(`UPDATE azure_automation_jobs SET status=CASE status WHEN 'Stopping' THEN 'Stopped' ELSE ?1 END,
 problem=CASE status WHEN 'Stopping' THEN '' ELSE ?2 END, ended=?3, changed=?3, streams=?4, size=size+?5 WHERE seq=?6 AND ended=0`,
			status, problem, e.now().UnixMilli(), data, len(data)+len(problem), j.seq); err != nil {
			return err
		}
		return trim(tx, j.account)
	})
}
