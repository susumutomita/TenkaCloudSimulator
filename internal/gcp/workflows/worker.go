package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strconv"
	"sync"
	"time"
)

const (
	// A run that a stop interrupts begins again. One that never gets to store
	// anything new may be what stops the simulator.
	maxAttempts = 10
	// A wait takes at least this long, so that a loop of very short ones does
	// not keep the database busy.
	minWait = 100 * time.Millisecond
	// After so many waits, one takes at least longWait.
	manyWaits = 100
	longWait  = time.Second
	// So many runs compute at once. The others wait or sleep.
	maxComputing = 2
)

// Run runs the executions until ctx ends. One that has not ended then goes on
// at the next start.
func (e *Engine) Run(ctx context.Context) {
	var runs sync.WaitGroup
	defer runs.Wait()
	for ctx.Err() == nil {
		x, err := e.take(ctx)
		if err == nil && x != nil {
			run, stop := context.WithCancel(ctx)
			e.mu.Lock()
			e.running[x.seq] = stop
			e.mu.Unlock()
			runs.Go(func() {
				err := e.execute(run, x)
				if err != nil {
					// The state could not be stored. The run begins again.
					slog.Error("a workflow execution was interrupted", "execution", x.id, "error", err)
					select {
					case <-run.Done():
					case <-time.After(time.Second):
					}
				}
				stop()
				e.mu.Lock()
				delete(e.running, x.seq)
				e.mu.Unlock()
				e.Notify()
			})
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

// Notify tells Run that there may be an execution to run.
func (e *Engine) Notify() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// halt stops the run of an execution that ended.
func (e *Engine) halt(seq int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if stop := e.running[seq]; stop != nil {
		stop()
	}
}

// work is an execution to run.
type work struct {
	seq                        int64
	id, location, workflow     string
	argument, source, revision string
	environment, started       string
	seed                       []byte
	saved, attempts            int
	waits                      []time.Time
}

// take returns the next execution to run: an active one that no run has, which
// a stop interrupted, or else the oldest one that waits for its turn.
func (e *Engine) take(ctx context.Context) (*work, error) {
	var next *work
	err := e.region.Transact(ctx, func(tx *sql.Tx) error {
		seq, err := e.pick(tx)
		if err != nil || seq == 0 {
			return err
		}
		x := &work{seq: seq}
		err = tx.QueryRow(`UPDATE gcp_workflows_executions SET attempts=attempts+1 WHERE seq=?
			RETURNING id, location, workflow, argument, revision_id, started, seed, saved, attempts,
			(SELECT source FROM gcp_workflows_revisions r WHERE r.seq=revision), (SELECT environment FROM gcp_workflows_revisions r WHERE r.seq=revision)`, seq).
			Scan(&x.id, &x.location, &x.workflow, &x.argument, &x.revision, &x.started, &x.seed, &x.saved, &x.attempts, &x.source, &x.environment)
		if err != nil {
			return err
		}
		next = x
		if x.attempts > maxAttempts {
			return nil
		}
		rows, err := tx.Query("SELECT ended FROM gcp_workflows_waits WHERE execution=? ORDER BY number", seq)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ended int64
			if err := rows.Scan(&ended); err != nil {
				return err
			}
			x.waits = append(x.waits, time.UnixMicro(ended))
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return next, nil
}

func (e *Engine) pick(tx *sql.Tx) (int64, error) {
	rows, err := tx.Query("SELECT seq FROM gcp_workflows_executions WHERE project=? AND ended='' AND state='ACTIVE' ORDER BY seq", e.config.Project)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	active := 0
	e.mu.Lock()
	defer e.mu.Unlock()
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			return 0, err
		}
		if active++; e.running[seq] == nil {
			return seq, nil
		}
	}
	if err := rows.Err(); err != nil || active >= maxActive {
		return 0, err
	}
	var seq int64
	err = tx.QueryRow(`UPDATE gcp_workflows_executions SET state='ACTIVE', started=? WHERE seq=(
		SELECT seq FROM gcp_workflows_executions WHERE project=? AND ended='' AND state='QUEUED' ORDER BY seq LIMIT 1) RETURNING seq`, e.stamp(), e.config.Project).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return seq, err
}

// execute runs x to its end, or until ctx ends. An error is one of the store.
func (e *Engine) execute(ctx context.Context, x *work) error {
	select {
	case e.compute <- struct{}{}:
	case <-ctx.Done():
		return nil
	}
	m, how, err := e.calculate(ctx, x)
	<-e.compute
	if errors.Is(err, errEnded) || ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return err
	}
	err = e.region.Transact(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
		if m != nil {
			if err := keep(tx, x.seq, m); err != nil {
				return err
			}
		}
		return e.finish(tx, x.seq, how)
	})
	if errors.Is(err, errEnded) {
		return nil
	}
	return err
}

// internal is the end of an execution that the simulator cannot run.
func internal(format string, args ...any) outcome {
	return outcome{state: "FAILED", failure: explain(limitError("SystemError", format, args...).(*raised))}
}

// calculate runs the machine of x. It gives its place back while it waits.
func (e *Engine) calculate(ctx context.Context, x *work) (m *machine, how outcome, err error) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("a workflow execution stopped with a panic", "execution", x.id, "panic", fmt.Sprint(p))
			m, how, err = nil, internal("The simulator could not run this step"), nil
		}
	}()
	if x.attempts > maxAttempts {
		return nil, internal("The simulator stopped, or could not store the state of the execution, in each of %d runs", maxAttempts), nil
	}
	p, err := build(x.source)
	if err != nil {
		return nil, internal("The stored workflow cannot be built: %v", err), nil
	}
	started, err := time.Parse(time.RFC3339Nano, x.started)
	if err != nil {
		return nil, internal("The stored execution is damaged"), nil
	}
	var argument value
	if x.argument != "" {
		if argument, err = decodeJSON([]byte(x.argument)); err != nil {
			return nil, internal("The stored argument is damaged"), nil
		}
	}
	began, computed := time.Now(), time.Duration(0) // the time that it computes since its last wait, and before
	m = &machine{program: p, environment: e.environment(x), seed: x.seed, began: started, now: started, clock: e.config.Now}
	m.interrupted = func() error {
		if computed+time.Since(began) > e.most {
			return m.fail("The execution computed for more than %s, the limit of the simulator", e.most)
		}
		return ctx.Err()
	}
	waits := 0
	m.wait = func(until time.Time) (time.Time, error) {
		computed += time.Since(began)
		defer func() { began = time.Now() }()
		waits++
		// The history of a wait that ended is stored, and so is the one of the
		// wait that the last stop interrupted.
		if waits > x.saved || waits == len(x.waits)+1 {
			if err := e.region.Transact(ctx, func(tx *sql.Tx) error {
				if waits > x.saved {
					if err := keep(tx, x.seq, m); err != nil {
						return err
					}
				}
				return exactlyOne(tx.Exec("UPDATE gcp_workflows_executions SET saved=?, attempts=0 WHERE seq=? AND ended=''", waits, x.seq))
			}); err != nil {
				return time.Time{}, err
			}
			x.saved = waits
		}
		for _, s := range m.entries {
			s.changed = false
		}
		if waits <= len(x.waits) {
			return x.waits[waits-1], nil
		}
		now, err := e.doze(ctx, until, waits)
		if err != nil {
			return time.Time{}, err
		}
		return now, e.region.Transact(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.Exec("INSERT INTO gcp_workflows_waits(execution,number,ended) SELECT seq,?,? FROM gcp_workflows_executions WHERE seq=? AND ended=''", waits, now.UnixMicro(), x.seq))
		})
	}
	result, err := m.run(argument)
	var text string
	if err == nil {
		text, err = encodeJSON(result, "", "")
	}
	var r *raised
	switch {
	case err == nil:
		return m, outcome{state: "SUCCEEDED", result: text}, nil
	case errors.As(err, &r):
		return m, outcome{state: "FAILED", failure: explain(r)}, nil
	}
	return nil, outcome{}, err
}

// doze sleeps until the time has come and lets another run compute meanwhile.
func (e *Engine) doze(ctx context.Context, until time.Time, waits int) (time.Time, error) {
	least := minWait
	if waits > manyWaits {
		least = longWait
	}
	<-e.compute
	defer func() { e.compute <- struct{}{} }()
	for left := max(until.Sub(e.config.Now()), least); left > 0; left = until.Sub(e.config.Now()) {
		timer := time.NewTimer(left)
		select {
		case <-ctx.Done():
			timer.Stop()
			return time.Time{}, ctx.Err()
		case <-timer.C:
		}
	}
	// The machine compares times of a microsecond, which is what is stored.
	return maxTime(e.config.Now(), until).Truncate(time.Microsecond).Add(time.Microsecond), nil
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (e *Engine) environment(x *work) map[string]string {
	var given map[string]string
	_ = json.Unmarshal([]byte(x.environment), &given) // The simulator wrote it, and null for none.
	all := map[string]string{}
	maps.Copy(all, given)
	for name, v := range map[string]string{
		"LOCATION": x.location, "PROJECT_ID": e.config.Project, "PROJECT_NUMBER": e.config.Number,
		"WORKFLOW_EXECUTION_ID": x.id, "WORKFLOW_ID": x.workflow, "WORKFLOW_REVISION_ID": x.revision,
	} {
		all["GOOGLE_CLOUD_"+name] = v
	}
	return all
}

// explain is an error as the execution has it.
func explain(r *raised) *failure {
	payload, err := encodeJSON(r.payload, "", "")
	if err != nil {
		payload = toJSON(r.text)
	}
	f := &failure{Payload: payload, Context: r.context()}
	for _, at := range r.trace {
		one := traceElement{Step: at.step, Routine: at.routine}
		one.Position.Line = strconv.Itoa(at.at.line)
		if at.at.column > 0 {
			one.Position.Column, one.Position.Length = strconv.Itoa(at.at.column), strconv.Itoa(at.at.length)
		}
		if f.StackTrace == nil {
			f.StackTrace = &trace{}
		}
		f.StackTrace.Elements = append(f.StackTrace.Elements, one)
	}
	return f
}
