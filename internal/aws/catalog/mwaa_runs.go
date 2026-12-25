package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// A DAG run is queued until its DAG is unpaused and has room, and then running
// until every task instance has ended. The instances that are due wait as
// queued, and the worker runs them one at a time in the whole team, each in its
// own interpreter.

// mwaaRun is a DAG run. Its document holds the members without a column.
type mwaaRun struct {
	id, env   int64
	dag, name string
	logical   time.Time
	state     string
	Type      string          `json:"type"` // manual or scheduled
	External  bool            `json:"external"`
	Conf      json.RawMessage `json:"conf"` // as it was given: its numbers can have any size
	Note      *string         `json:"note"`
	From      time.Time       `json:"from"` // the data interval
	To        time.Time       `json:"to"`
	Queued    time.Time       `json:"queued"`
	Updated   time.Time       `json:"updated"`
	Decided   *time.Time      `json:"decided"`
	Started   *time.Time      `json:"started"`
	Ended     *time.Time      `json:"ended"`
}

// mwaaInstance is a task instance with the task as it was when its run started.
type mwaaInstance struct {
	run, position int64
	state         string // "" while it waits for the tasks before it
	mwaaTask
	Tries   int        `json:"tries"`
	Queued  *time.Time `json:"queued"`
	Started *time.Time `json:"started"`
	Ended   *time.Time `json:"ended"`
	Again   *time.Time `json:"again"` // of the next try
}

func mwaaEnded(state string) bool {
	return slices.Contains([]string{"success", "failed", "skipped", "upstream_failed"}, state)
}

const mwaaRunColumns = "id,env,dag_id,run_id,logical_us,state,document"

// mwaaRuns reads the runs that a condition selects, the oldest first.
func mwaaRuns(q querier, where string, args ...any) ([]mwaaRun, error) {
	rows, err := q.Query("SELECT "+mwaaRunColumns+" FROM mwaa_runs WHERE "+where+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mwaaRun
	for rows.Next() {
		var run mwaaRun
		var logical int64
		var document string
		if err := rows.Scan(&run.id, &run.env, &run.dag, &run.name, &logical, &run.state, &document); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(document), &run); err != nil {
			return nil, err
		}
		run.logical = time.UnixMicro(logical).UTC()
		out = append(out, run)
	}
	return out, rows.Err()
}

// save writes a run. look is when the worker has to look at it again.
func (r *mwaaRun) save(tx *sql.Tx, now time.Time, look *time.Time) error {
	r.Updated = now
	document, err := mwaaJSON(r)
	if err != nil {
		return err
	}
	var at any
	if look != nil {
		at = look.UnixMicro()
	}
	return exactlyOne(tx.Exec("UPDATE mwaa_runs SET state=?, look_us=?, document=? WHERE id=?", r.state, at, string(document), r.id))
}

func (r *mwaaRun) end(state string, now time.Time) {
	r.state, r.Ended = state, &now
	if r.Started == nil {
		r.Started = &now
	}
}

func mwaaInstances(q querier, where string, args ...any) ([]*mwaaInstance, error) {
	rows, err := q.Query("SELECT run,position,state,document FROM mwaa_instances WHERE "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*mwaaInstance
	for rows.Next() {
		i := &mwaaInstance{}
		var document string
		if err := rows.Scan(&i.run, &i.position, &i.state, &document); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(document), i); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

func (i *mwaaInstance) save(tx *sql.Tx) error {
	document, err := mwaaJSON(i)
	if err != nil {
		return err
	}
	var queued int64
	if i.Queued != nil {
		queued = i.Queued.UnixMicro()
	}
	_, err = tx.Exec("INSERT OR REPLACE INTO mwaa_instances(run,position,task_id,state,queued_us,weight,document) VALUES(?,?,?,?,?,?,?)", i.run, i.position, i.ID, i.state, queued, i.Weight, string(document))
	return err
}

func (i *mwaaInstance) end(state string, now time.Time) {
	i.state, i.Ended = state, &now
	if i.Started == nil {
		i.Started = &now
	}
}

// errMWAARunExists is a run ID or a logical date that its DAG already has, and
// errMWAARunsFull an environment that has no room for another run.
var (
	errMWAARunExists = errors.New("the DAG has a run with this ID or logical date")
	errMWAARunsFull  = fmt.Errorf("The simulator keeps at most %d DAG runs in an environment and %d in all environments, and this environment has no ended run to remove.", mwaaRunsKept, mwaaRunsStored)
)

// mwaaAddRun queues a run with its task instances. The oldest ended runs of its
// environment make room for it; those of other environments never do.
func mwaaAddRun(tx *sql.Tx, run *mwaaRun, dag mwaaDag, now time.Time) error {
	var taken bool
	var own, ended, all int
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM mwaa_runs WHERE env=? AND dag_id=? AND (run_id=? OR logical_us=?))", run.env, run.dag, run.name, run.logical.UnixMicro()).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return errMWAARunExists
	}
	if err := tx.QueryRow("SELECT count(*) FILTER(WHERE env=?1), count(*) FILTER(WHERE env=?1 AND state IN('success','failed')), count(*) FROM mwaa_runs", run.env).Scan(&own, &ended, &all); err != nil {
		return err
	}
	excess := max(0, own+1-mwaaRunsKept, all+1-mwaaRunsStored)
	if excess > ended {
		return errMWAARunsFull
	}
	if _, err := tx.Exec("DELETE FROM mwaa_runs WHERE id IN(SELECT id FROM mwaa_runs WHERE env=? AND state IN('success','failed') ORDER BY id LIMIT ?)", run.env, excess); err != nil {
		return err
	}
	run.state, run.Queued, run.Updated = "queued", now, now
	document, err := mwaaJSON(run)
	if err != nil {
		return err
	}
	added, err := tx.Exec("INSERT INTO mwaa_runs(env,dag_id,run_id,logical_us,state,document) VALUES(?,?,?,?,?,?)", run.env, run.dag, run.name, run.logical.UnixMicro(), run.state, string(document))
	if err != nil {
		return err
	}
	if run.id, err = added.LastInsertId(); err != nil {
		return err
	}
	return mwaaAddInstances(tx, run.id, dag)
}

// mwaaAddInstances gives a run that has not started the tasks that its DAG has.
func mwaaAddInstances(tx *sql.Tx, run int64, dag mwaaDag) error {
	if _, err := tx.Exec("DELETE FROM mwaa_instances WHERE run=?", run); err != nil {
		return err
	}
	for position, task := range dag.Tasks {
		if err := (&mwaaInstance{run: run, position: int64(position), mwaaTask: task}).save(tx); err != nil {
			return err
		}
	}
	return nil
}

// schedule adds the runs that are due in an environment, starts queued ones and
// takes the running ones as far as they go without running code.
func (w *mwaaWorker) schedule(ctx context.Context, env row) error {
	return w.write(ctx, func(tx *sql.Tx) error {
		now := w.cfg.Now().UTC().Truncate(time.Microsecond)
		dags, err := mwaaDagRows(tx, `d.env=? AND `+mwaaFollowed+` AND (d.to_us<=? OR EXISTS(
			SELECT 1 FROM mwaa_runs r WHERE r.env=d.env AND r.dag_id=d.dag_id AND r.state='queued'))`, env.Seq, now.UnixMicro())
		if err != nil {
			return err
		}
		for _, dag := range dags {
			unended, err := mwaaRuns(tx, "env=? AND dag_id=? AND state IN('queued','running')", env.Seq, dag.ID)
			if err != nil {
				return err
			}
			due := dag.to != nil && !dag.to.After(now) && !dag.broken && len(unended) < dag.MaxRuns
			if due { // The planned interval is an old one after a long wait for another run to end.
				if dag.from, dag.to = dag.plan(now); dag.to == nil {
					due = false
					if err := mwaaPlan(tx, env.Seq, dag, now); err != nil {
						return err
					}
				}
			}
			if due {
				run := mwaaRun{env: env.Seq, dag: dag.ID, name: "scheduled__" + mwaaISO(*dag.from), logical: *dag.from, Type: "scheduled", Conf: json.RawMessage("{}"), From: *dag.from, To: *dag.to}
				err := mwaaAddRun(tx, &run, dag.mwaaDag, now)
				if err == nil {
					unended = append(unended, run)
				}
				// Without room for it, it is added when a run ended.
				if err == nil || errors.Is(err, errMWAARunExists) {
					dag.last = dag.to
					if _, err := tx.Exec("UPDATE mwaa_dags SET last_us=? WHERE env=? AND dag_id=?", dag.to.UnixMicro(), env.Seq, dag.ID); err != nil {
						return err
					}
					if err := mwaaPlan(tx, env.Seq, dag, now); err != nil {
						return err
					}
				} else if !errors.Is(err, errMWAARunsFull) {
					return err
				}
			}
			running := 0
			for _, run := range unended {
				if run.state == "running" {
					running++
				}
			}
			for n := range unended {
				if run := &unended[n]; run.state == "queued" && !run.logical.After(now) && running < dag.MaxRuns {
					running++
					run.state, run.Started = "running", &now
					if err := errors.Join(mwaaAddInstances(tx, run.id, dag.mwaaDag), run.save(tx, now, &now)); err != nil {
						return err
					}
				}
			}
		}
		due, err := mwaaRuns(tx, "env=? AND state='running' AND look_us<=?", env.Seq, now.UnixMicro())
		if err != nil {
			return err
		}
		for n := range due {
			if err := mwaaContinue(tx, &due[n], now); err != nil {
				return err
			}
		}
		return nil
	})
}

// mwaaFollowed selects the DAGs whose runs go on. As in Airflow, no task of a
// DAG that is paused or that left its folder starts.
const mwaaFollowed = "active AND NOT paused"

// mwaaContinue takes a running run as far as it goes without running code.
func mwaaContinue(tx *sql.Tx, run *mwaaRun, now time.Time) error {
	var followed bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM mwaa_dags WHERE env=? AND dag_id=? AND "+mwaaFollowed+")", run.env, run.dag).Scan(&followed); err != nil {
		return err
	}
	instances, err := mwaaInstances(tx, "run=? ORDER BY position", run.id)
	if err != nil {
		return err
	}
	changed, state, look := mwaaAdvance(instances, now, followed)
	for _, i := range changed {
		if err := i.save(tx); err != nil {
			return err
		}
	}
	if run.Decided = &now; state != "running" {
		run.end(state, now)
	}
	return run.save(tx, now, look)
}

// mwaaAdvance decides about the instances that wait. It returns those that it
// changed, the state of their run and when a next try is due. None starts when
// their DAG is not followed.
func mwaaAdvance(instances []*mwaaInstance, now time.Time, followed bool) (changed []*mwaaInstance, state string, look *time.Time) {
	byID, waits := map[string]*mwaaInstance{}, false
	for _, i := range instances {
		byID[i.ID] = i
	}
	for again := true; again; {
		again = false
		for _, i := range instances {
			next := ""
			switch i.state {
			case "":
				before := mwaaBefore{total: len(i.Up)}
				for _, id := range i.Up {
					before.add(byID[id])
				}
				next = mwaaTrigger(i.Rule, before)
			case "up_for_retry":
				if i.Again == nil || !i.Again.After(now) {
					next = "queued"
				}
			}
			switch {
			case next == "":
				continue
			case next == "queued" && !followed:
				waits = true
				continue
			case next == "queued" && i.Empty:
				i.end("success", now) // Airflow gives it no worker either.
			case next == "queued":
				i.state, i.Queued, i.Again = next, &now, nil
			default:
				i.end(next, now)
			}
			changed, again = append(changed, i), true
		}
	}
	state = "success"
	for _, i := range instances {
		switch {
		case !mwaaEnded(i.state):
			state, waits = "running", waits || i.state != ""
			if i.Again != nil && i.Again.After(now) && (look == nil || i.Again.Before(*look)) {
				look = i.Again
			}
		case state == "success" && len(i.Down) == 0 && (i.state == "failed" || i.state == "upstream_failed"):
			state = "failed" // The last tasks decide.
		}
	}
	if state == "running" && !waits {
		state = "failed" // As in Airflow, when nothing can start any more.
	}
	if state != "running" {
		look = nil
	}
	return changed, state, look
}

// mwaaBefore counts the tasks before an instance by their state.
type mwaaBefore struct{ total, success, failed, upstreamFailed, skipped int }

func (b *mwaaBefore) add(i *mwaaInstance) {
	if i == nil {
		return
	}
	switch i.state {
	case "success":
		b.success++
	case "failed":
		b.failed++
	case "upstream_failed":
		b.upstreamFailed++
	case "skipped":
		b.skipped++
	}
}

func (b mwaaBefore) bad() int  { return b.failed + b.upstreamFailed }
func (b mwaaBefore) all() bool { return b.success+b.bad()+b.skipped == b.total }

// mwaaVerdict is the state that an instance gets when a condition holds. queued
// lets it run.
type mwaaVerdict struct {
	holds bool
	state string
}

// mwaaRules are the trigger rules. The first verdict that holds decides, and
// the instance waits while none does.
var mwaaRules = map[string]func(mwaaBefore) []mwaaVerdict{
	"always": func(mwaaBefore) []mwaaVerdict { return []mwaaVerdict{{true, "queued"}} },
	"all_success": func(b mwaaBefore) []mwaaVerdict {
		return []mwaaVerdict{{b.bad() > 0, "upstream_failed"}, {b.skipped > 0, "skipped"}, {b.all(), "queued"}}
	},
	"all_failed": func(b mwaaBefore) []mwaaVerdict {
		return []mwaaVerdict{{b.success+b.skipped > 0, "skipped"}, {b.all(), "queued"}}
	},
	"all_done": func(b mwaaBefore) []mwaaVerdict { return []mwaaVerdict{{b.all(), "queued"}} },
	"one_success": func(b mwaaBefore) []mwaaVerdict {
		return []mwaaVerdict{{b.success > 0, "queued"}, {b.skipped == b.total, "skipped"}, {b.all(), "upstream_failed"}}
	},
	"one_failed": func(b mwaaBefore) []mwaaVerdict {
		return []mwaaVerdict{{b.bad() > 0, "queued"}, {b.all(), "skipped"}}
	},
	"one_done": func(b mwaaBefore) []mwaaVerdict {
		return []mwaaVerdict{{b.success+b.failed > 0, "queued"}, {b.all(), "skipped"}}
	},
	"none_failed": func(b mwaaBefore) []mwaaVerdict {
		return []mwaaVerdict{{b.bad() > 0, "upstream_failed"}, {b.all(), "queued"}}
	},
	"none_failed_min_one_success": func(b mwaaBefore) []mwaaVerdict {
		return []mwaaVerdict{{b.bad() > 0, "upstream_failed"}, {b.skipped == b.total, "skipped"}, {b.all(), "queued"}}
	},
	"none_skipped": func(b mwaaBefore) []mwaaVerdict {
		return []mwaaVerdict{{b.skipped > 0, "skipped"}, {b.all(), "queued"}}
	},
	"all_skipped": func(b mwaaBefore) []mwaaVerdict {
		return []mwaaVerdict{{b.success+b.bad() > 0, "skipped"}, {b.all(), "queued"}}
	},
}

func mwaaTrigger(rule string, before mwaaBefore) string {
	if before.total == 0 {
		return "queued"
	}
	for _, verdict := range mwaaRules[rule](before) {
		if verdict.holds {
			return verdict.state
		}
	}
	return ""
}

// errMWAAWithdrawn is an instance that no longer waits as it did when the
// worker took it, because of a request.
var errMWAAWithdrawn = errors.New("the task instance no longer waits")

// mwaaDue is the instance that waits longest, with its run and environment, or
// the named one if it still waits.
func mwaaDue(tx *sql.Tx, run int64, id string) (due mwaaInstance, of mwaaRun, env row, err error) {
	found, err := mwaaInstances(tx, `state='queued' AND (?1=0 OR run=?1 AND task_id=?2) AND run IN(SELECT r.id FROM mwaa_runs r
		JOIN mwaa_dags d ON d.env=r.env AND d.dag_id=r.dag_id AND `+mwaaFollowed+`
		JOIN aws_catalog_resources e ON e.service='mwaa' AND e.seq=r.env AND json_extract(e.document,'$.Status')<>'UNAVAILABLE')
		ORDER BY queued_us, weight DESC, position LIMIT 1`, run, id)
	if err != nil {
		return due, of, env, err
	}
	if len(found) == 0 {
		return due, of, env, errMWAAWithdrawn
	}
	runs, err := mwaaRuns(tx, "id=?", found[0].run)
	if err != nil {
		return due, of, env, err
	}
	env, err = mwaaRow(tx, runs[0].env)
	return *found[0], runs[0], env, err
}

// runTask runs one try of the instance that waits longest and reports whether
// there was one.
func (w *mwaaWorker) runTask(ctx context.Context) (worked bool, err error) {
	var due mwaaInstance
	var run mwaaRun
	var env row
	err = w.write(ctx, func(tx *sql.Tx) error {
		due, run, env, err = mwaaDue(tx, 0, "")
		return err
	})
	if errors.Is(err, errMWAAWithdrawn) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = w.contain(ctx, env, func() error {
		worked, err = w.try(ctx, env, run, due)
		return err
	})
	return worked, err
}

func (w *mwaaWorker) try(ctx context.Context, env row, run mwaaRun, due mwaaInstance) (bool, error) {
	guest, stop := context.WithCancel(ctx)
	defer stop()
	w.mwaaGuest.current.Store(&containerGuest{env.ARN, env.Region, fmt.Sprint(run.id), stop})
	defer w.mwaaGuest.current.Store(nil)
	try := due.Tries + 1
	event := map[string]any{"version": env.Document["AirflowVersion"], "dag": run.dag, "task": due.ID, "try": try, "max_tries": due.Retries, "start": mwaaISO(w.cfg.Now()),
		"run": map[string]any{"id": run.name, "type": run.Type, "external": run.External, "conf": run.Conf, "logical_date": mwaaISO(run.logical), "start": mwaaISO(run.From), "end": mwaaISO(run.To)}}
	in := MWAARun{Region: env.Region}
	if due.Timeout != nil {
		in.Answer = min(MWAARunLimit, time.Duration(*due.Timeout*float64(time.Second)))
	}
	var tasks []string
	err := w.write(ctx, func(tx *sql.Tx) error {
		dag, found, err := mwaaFindDag(tx, run.env, run.dag)
		if err != nil {
			return err
		}
		if !found {
			return errMWAAWithdrawn
		}
		if err := tx.QueryRow("SELECT code FROM mwaa_folders WHERE env=?", run.env).Scan(&in.Code); err != nil {
			return err
		}
		xcoms, err := mwaaXComs(tx, run.id)
		if err != nil {
			return err
		}
		stored := []map[string]any{}
		for _, x := range xcoms {
			if x.task == due.ID {
				continue // Of a try before this one, whose begin deletes them.
			}
			stored = append(stored, map[string]any{"task": x.task, "key": x.key, "value": x.value})
		}
		instances, err := mwaaInstances(tx, "run=?", run.id)
		for _, i := range instances {
			tasks = append(tasks, i.ID)
		}
		event["file"], event["xcoms"] = dag.File, stored
		return err
	})
	if errors.Is(err, errMWAAWithdrawn) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if in.Event, err = mwaaJSON(event); err != nil {
		return false, err
	}
	in.Role, err = mwaaPassedRole(env)
	began := false
	in.Begin = func() error {
		err := w.begin(guest, run, due, in.Role)
		began = err == nil
		return err
	}
	var output MWAAOutput
	if err == nil {
		output, err = w.cfg.MWAA.Run(guest, in)
	}
	if !began && guest.Err() != nil || errors.Is(err, errMWAAWithdrawn) {
		// It is taken again, now or at the next start of the simulator, unless a
		// request ended it.
		return ctx.Err() == nil, nil
	}
	var outcome mwaaOutcome
	if err == nil {
		outcome, err = output.Payload.try(tasks)
	}
	reason := ""
	if err != nil {
		outcome = mwaaOutcome{State: "failed"}
		if reason = mwaaStopped(err); guest.Err() != nil {
			reason = "A request or the end of the simulator stopped the task."
		}
	}
	// The end of a try is recorded even while the simulator is stopping.
	err = w.changeInstance(context.WithoutCancel(ctx), due.run, due.ID, func(tx *sql.Tx, i *mwaaInstance, now time.Time) error {
		i.Tries = try // A try that could not begin counts too, or it would never end.
		return w.endTry(tx, i, outcome, output.Logs, reason, now)
	})
	if errors.Is(err, errMWAAWithdrawn) {
		err = nil
	}
	return true, err
}

// begin records that a try starts. The instance may have waited for the
// interpreter, so it, its DAG and the execution role with its trust are read
// again.
func (w *mwaaWorker) begin(ctx context.Context, run mwaaRun, due mwaaInstance, role MWAARole) error {
	return w.changeInstance(ctx, run.id, due.ID, func(tx *sql.Tx, i *mwaaInstance, now time.Time) error {
		_, _, env, err := mwaaDue(tx, run.id, due.ID)
		if err != nil {
			return err
		}
		if current, err := mwaaPassedRole(env); err != nil || current != role {
			return errMWAAWithdrawn
		}
		if err := w.cfg.MWAA.Trust(ctx, tx, role); err != nil {
			return err
		}
		i.state, i.Tries, i.Started, i.Ended = "running", due.Tries+1, &now, nil
		_, err = tx.Exec("DELETE FROM mwaa_xcoms WHERE run=? AND task_id=?", i.run, i.ID)
		return err
	})
}

// changeInstance changes an instance in its own transaction. One that is gone
// with its run or its environment is errMWAAWithdrawn.
func (w *mwaaWorker) changeInstance(ctx context.Context, run int64, id string, change func(*sql.Tx, *mwaaInstance, time.Time) error) error {
	return w.write(ctx, func(tx *sql.Tx) error {
		found, err := mwaaInstances(tx, "run=? AND task_id=?", run, id)
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return errMWAAWithdrawn
		}
		if err := change(tx, found[0], w.cfg.Now().UTC().Truncate(time.Microsecond)); err != nil {
			return err
		}
		return found[0].save(tx)
	})
}

// endTry records the end of a try: its log, what it handed on and the state of
// the instance. A request that ended the instance meanwhile decides its state.
func (w *mwaaWorker) endTry(tx *sql.Tx, i *mwaaInstance, outcome mwaaOutcome, logs, reason string, now time.Time) error {
	size := 0
	for _, x := range outcome.XComs {
		size += len(x.Key) + len(x.Value) + len(x.Shown)
	}
	var used int
	if err := tx.QueryRow("SELECT coalesce(sum(length(CAST(key||value||shown AS BLOB))),0) FROM mwaa_xcoms WHERE run=?", i.run).Scan(&used); err != nil {
		return err
	}
	if used+size > mwaaRunXComs {
		outcome, reason = mwaaOutcome{State: "failed"}, fmt.Sprintf("The XComs of a DAG run have at most %d KiB in the simulator, with each value as JSON and as text.", mwaaRunXComs>>10)
	}
	if err := mwaaKeepLog(tx, i, logs, reason); err != nil {
		return err
	}
	if mwaaEnded(i.state) {
		return nil
	}
	for _, x := range outcome.XComs {
		if _, err := tx.Exec("INSERT INTO mwaa_xcoms(run,task_id,key,at_us,value,shown) VALUES(?,?,?,?,?,?)", i.run, i.ID, x.Key, now.UnixMicro(), x.Value, x.Shown); err != nil {
			return err
		}
	}
	for _, id := range outcome.Skip {
		waiting, err := mwaaInstances(tx, "run=? AND task_id=?", i.run, id) // Airflow does not look at their states either.
		if err != nil {
			return err
		}
		for _, other := range waiting {
			other.end("skipped", now)
			if err := other.save(tx); err != nil {
				return err
			}
		}
	}
	if i.end(outcome.State, now); outcome.State == "failed" && !outcome.Final && i.Tries <= i.Retries {
		again := now.Add(time.Duration(i.RetryDelay * float64(time.Second)))
		i.state, i.Again = "up_for_retry", &again
	}
	_, err := tx.Exec("UPDATE mwaa_runs SET look_us=? WHERE id=? AND state='running'", now.UnixMicro(), i.run)
	return err
}

// mwaaKeepLog stores the end of what a try printed.
func mwaaKeepLog(tx *sql.Tx, i *mwaaInstance, logs, reason string) error {
	var used int
	if err := tx.QueryRow("SELECT coalesce(sum(length(CAST(content AS BLOB))),0) FROM mwaa_logs WHERE run=?", i.run).Scan(&used); err != nil {
		return err
	}
	text := strings.TrimSpace(strings.ToValidUTF8(logs, "\uFFFD"))
	if room := max(0, min(mwaaLogBytes, mwaaRunLogs-used)); len(text) > room {
		text = fmt.Sprintf("*** The simulator keeps the last %d bytes of this log.\n%s", room, mwaaEnd(text, room))
	}
	if reason != "" {
		text += "\n*** " + reason
	}
	_, err := tx.Exec("INSERT OR REPLACE INTO mwaa_logs(run,task_id,try,content) VALUES(?,?,?,?)", i.run, i.ID, i.Tries, strings.TrimSpace(text)+"\n")
	return err
}

// endInterrupted fails the try that a stop of the simulator interrupted. The
// worker comes here only between two tries.
func (w *mwaaWorker) endInterrupted(ctx context.Context) error {
	return w.write(ctx, func(tx *sql.Tx) error {
		lost, err := mwaaInstances(tx, "state='running'")
		if err != nil {
			return err
		}
		for _, i := range lost {
			const reason = "The simulator stopped during this try or could not record its end."
			if err := w.endTry(tx, i, mwaaOutcome{State: "failed"}, "", reason, w.cfg.Now().UTC().Truncate(time.Microsecond)); err != nil {
				return err
			}
			if err := i.save(tx); err != nil {
				return err
			}
		}
		return nil
	})
}

// mwaaXCom is a value that a task handed on, as JSON and as Python shows it.
type mwaaXCom struct {
	task, key, value, shown string
	at                      time.Time
}

func mwaaXComs(q querier, run int64) ([]mwaaXCom, error) {
	rows, err := q.Query("SELECT task_id,key,value,shown,at_us FROM mwaa_xcoms WHERE run=? ORDER BY id", run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mwaaXCom
	for rows.Next() {
		var x mwaaXCom
		var at int64
		if err := rows.Scan(&x.task, &x.key, &x.value, &x.shown, &at); err != nil {
			return nil, err
		}
		x.at = time.UnixMicro(at).UTC()
		out = append(out, x)
	}
	return out, rows.Err()
}

// mwaaISO is a moment as Airflow writes it: microseconds when it has any, and
// the offset of UTC in digits.
func mwaaISO(at time.Time) string {
	at = at.UTC()
	if at.Nanosecond()/1000 == 0 {
		return at.Format("2006-01-02T15:04:05") + "+00:00"
	}
	return at.Format("2006-01-02T15:04:05.000000") + "+00:00"
}
