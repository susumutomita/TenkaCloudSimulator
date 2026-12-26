package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// An environment of Apache Airflow 2 becomes AVAILABLE when the simulator read
// its DAG folder: the Python files of DagS3Path are taken from Amazon S3 with
// the execution role, and mwaa_airflow.py of the aws package interprets them in
// the contained interpreter. It is not Apache Airflow. mwaa_runs.go runs the
// DAGs and mwaa_rest.go answers InvokeRestApi.

// mwaaSchema keeps what an environment has beside its row. env is the creation
// sequence of the row, which no other environment ever has, and the triggers
// remove everything in the transaction that deletes the environment or a run.
// Times are microseconds since 1970.
const mwaaSchema = `CREATE TABLE IF NOT EXISTS mwaa_folders(
 env INTEGER PRIMARY KEY, state TEXT NOT NULL, code BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS mwaa_dags(
 env INTEGER NOT NULL, dag_id TEXT NOT NULL, file TEXT NOT NULL, paused INTEGER NOT NULL, active INTEGER NOT NULL,
 parsed_us INTEGER NOT NULL, last_us INTEGER, from_us INTEGER, to_us INTEGER, document TEXT NOT NULL, PRIMARY KEY(env, dag_id));
CREATE TABLE IF NOT EXISTS mwaa_import_errors(
 id INTEGER PRIMARY KEY AUTOINCREMENT, env INTEGER NOT NULL, file TEXT NOT NULL, at_us INTEGER NOT NULL, trace TEXT NOT NULL, UNIQUE(env, file));
CREATE TABLE IF NOT EXISTS mwaa_runs(
 id INTEGER PRIMARY KEY AUTOINCREMENT, env INTEGER NOT NULL, dag_id TEXT NOT NULL, run_id TEXT NOT NULL, logical_us INTEGER NOT NULL,
 state TEXT NOT NULL, look_us INTEGER, document TEXT NOT NULL, UNIQUE(env, dag_id, run_id), UNIQUE(env, dag_id, logical_us));
CREATE INDEX IF NOT EXISTS mwaa_runs_state ON mwaa_runs(env, state);
CREATE TABLE IF NOT EXISTS mwaa_instances(
 run INTEGER NOT NULL, position INTEGER NOT NULL, task_id TEXT NOT NULL, state TEXT NOT NULL, queued_us INTEGER NOT NULL, weight INTEGER NOT NULL,
 document TEXT NOT NULL, PRIMARY KEY(run, task_id));
CREATE INDEX IF NOT EXISTS mwaa_instances_state ON mwaa_instances(state, queued_us) WHERE state IN('queued','running');
CREATE TABLE IF NOT EXISTS mwaa_logs(
 run INTEGER NOT NULL, task_id TEXT NOT NULL, try INTEGER NOT NULL, content TEXT NOT NULL, PRIMARY KEY(run, task_id, try));
CREATE TABLE IF NOT EXISTS mwaa_xcoms(
 id INTEGER PRIMARY KEY AUTOINCREMENT, run INTEGER NOT NULL, task_id TEXT NOT NULL, key TEXT NOT NULL, at_us INTEGER NOT NULL,
 value TEXT NOT NULL, shown TEXT NOT NULL, UNIQUE(run, task_id, key));
CREATE TRIGGER IF NOT EXISTS mwaa_environment_cleanup AFTER DELETE ON aws_catalog_resources WHEN OLD.service='mwaa' AND OLD.kind='environment'
 BEGIN DELETE FROM mwaa_folders WHERE env=OLD.seq; DELETE FROM mwaa_dags WHERE env=OLD.seq;
 DELETE FROM mwaa_import_errors WHERE env=OLD.seq; DELETE FROM mwaa_runs WHERE env=OLD.seq; END;
CREATE TRIGGER IF NOT EXISTS mwaa_run_cleanup AFTER DELETE ON mwaa_runs
 BEGIN DELETE FROM mwaa_instances WHERE run=OLD.id; DELETE FROM mwaa_logs WHERE run=OLD.id; DELETE FROM mwaa_xcoms WHERE run=OLD.id; END;`

// Limits of the simulator. mwaa_guest.go has those of one DAG and one try.
const (
	// MWAARunLimit is the most that the interpreter gives a DAG folder or one
	// try of a task, its own start included.
	MWAARunLimit = 30 * time.Second
	// mwaaReadTime is when the interpreter is not started again for the other
	// files of a folder because one stopped it.
	mwaaReadTime   = 60 * time.Second
	mwaaSyncEvery  = 5 * time.Second // Amazon MWAA synchronizes the folder every 30 seconds.
	mwaaDagsMax    = 50
	mwaaDagsRead   = 200 // of one answer; to check a schedule may take milliseconds
	mwaaDagBytes   = 32 << 10
	mwaaRunsKept   = 30  // in an environment
	mwaaRunsStored = 300 // in all environments of the team
	mwaaLogBytes   = 16 << 10
	mwaaRunLogs    = 128 << 10
	mwaaRunXComs   = 128 << 10 // each value counts twice: as JSON and as Airflow shows it
	mwaaConfBytes  = 16 << 10
	mwaaDagsFolder = "/usr/local/airflow/dags"
)

// MWAARunner is the trusted native composition that Amazon MWAA needs: the DAG
// folder in the native Amazon S3 and the contained interpreter.
type MWAARunner struct {
	// Folder reads the DAG folder in the caller's transaction. It returns no
	// Code when the folder still has the state known. A refusal is a
	// *MWAARefusal.
	Folder func(ctx context.Context, tx *sql.Tx, from MWAAFolder, known string) (MWAAFiles, error)
	// Trust refuses, with a *MWAARefusal, a role that Amazon MWAA cannot assume.
	Trust func(ctx context.Context, tx *sql.Tx, role MWAARole) error
	// Ready reports why the interpreter cannot run.
	Ready func(ctx context.Context) error
	// Run interprets Code with one event of mwaa_airflow.py.
	Run func(ctx context.Context, run MWAARun) (MWAAOutput, error)
}

// MWAARole is an execution role that DAG code may act as. Only mwaaPassedRole
// gives one, so no code runs as a role that nobody was allowed to pass.
type MWAARole struct{ arn string }

func (r MWAARole) ARN() string { return r.arn }

// MWAAFolder names a DAG folder and the execution role that reads it.
type MWAAFolder struct {
	Region, Bucket, Path string
	Role                 MWAARole
}

// MWAAFiles is the content of a DAG folder. Dags names the files in Code that
// can define a DAG.
type MWAAFiles struct {
	State string
	Code  []byte
	Dags  []string
}

// MWAARun is one run of the interpreter. Answer bounds the DAG code alone.
type MWAARun struct {
	Region      string
	Role        MWAARole
	Code, Event []byte
	Answer      time.Duration
	Begin       func() error
}

// MWAAOutput is what a run returned, and the end of what it printed. A run that
// failed has its Logs.
type MWAAOutput struct {
	Payload MWAAAnswer
	Logs    string
}

// MWAARefusal is why an environment cannot use its DAG folder.
type MWAARefusal struct{ Message string }

func (e *MWAARefusal) Error() string { return e.Message }

// mwaaDag is a DAG as its file defines it.
type mwaaDag struct {
	ID          string                     `json:"id"`
	File        string                     `json:"file"`
	Display     string                     `json:"display"`
	Description *string                    `json:"description"`
	Doc         *string                    `json:"doc"`
	Tags        []string                   `json:"tags"`
	Schedule    mwaaSchedule               `json:"schedule"`
	Start       *time.Time                 `json:"start"`
	End         *time.Time                 `json:"end"`
	MaxTasks    int                        `json:"max_tasks"`
	MaxRuns     int                        `json:"max_runs"`
	Paused      bool                       `json:"paused"` // when it is first seen
	Params      map[string]json.RawMessage `json:"params"`
	Tasks       []mwaaTask                 `json:"tasks"`
}

type mwaaTask struct {
	ID         string   `json:"id"`
	Display    string   `json:"display"`
	Operator   string   `json:"operator"`
	Owner      string   `json:"owner"`
	Rule       string   `json:"rule"`
	Retries    int      `json:"retries"`
	RetryDelay float64  `json:"retry_delay"`
	Timeout    *float64 `json:"timeout"`
	Weight     int      `json:"weight"`
	Empty      bool     `json:"empty"`
	Up         []string `json:"up"`
	Down       []string `json:"down"`
}

// mwaaStoredDag is a DAG with what the environment knows of it. A DAG that left
// the folder is not active, and one whose file no longer loads is broken.
type mwaaStoredDag struct {
	mwaaDag
	paused, active, broken bool
	parsed                 time.Time
	last, from, to         *time.Time // the last scheduled interval's end and the next interval
}

type mwaaImportError struct {
	File  string `json:"file"`
	Trace string `json:"trace"`
	id    int64
	at    time.Time
}

type mwaaParsed struct {
	Dags   []mwaaDag         `json:"dags"`
	Errors []mwaaImportError `json:"errors"`
}

func mwaaTime(us *int64) *time.Time {
	if us == nil {
		return nil
	}
	at := time.UnixMicro(*us).UTC()
	return &at
}

// mwaaUsable reports whether an environment has the DAGs that it last read.
func mwaaUsable(env row) bool {
	return slices.Contains([]any{"AVAILABLE", "UPDATING", "UPDATE_FAILED"}, env.Document["Status"])
}

// mwaaPassed is the member of a stored environment that names the execution role
// which a caller with iam:PassRole gave it. No answer shows it.
const mwaaPassed = "_passed"

// mwaaPassedRole is the execution role of an environment. An environment that an
// earlier release of the simulator stored has one that nobody checked.
func mwaaPassedRole(env row) (MWAARole, error) {
	role := mwaaText(env.Document, "ExecutionRoleArn")
	if role == "" || env.Document[mwaaPassed] != role {
		return MWAARole{}, &MWAARefusal{Message: "An earlier release of the simulator stored this environment without checking iam:PassRole on its execution role. Call UpdateEnvironment with ExecutionRoleArn to start it."}
	}
	return MWAARole{role}, nil
}

// mwaaRecordPass records the role that the request passed: the operation checked
// iam:PassRole on it.
func mwaaRecordPass(q *request, _ *sql.Tx, r *row) error {
	if role, given := q.input["ExecutionRoleArn"].(string); given {
		r.Document[mwaaPassed] = role
	}
	return nil
}

// mwaaRecordUpdate records an UpdateEnvironment, in its transaction. The worker
// applies it to an environment that is in use, and restores the previous values
// when it cannot, as documented for UPDATE_FAILED.
func mwaaRecordUpdate(q *request, tx *sql.Tx, r *row) error {
	if err := mwaaRecordPass(q, tx, r); err != nil {
		return err
	}
	last := map[string]any{"CreatedAt": q.now().Format(time.RFC3339Nano)}
	if strategy, ok := q.input["WorkerReplacementStrategy"].(string); ok {
		last["WorkerReplacementStrategy"] = strategy
	}
	switch status := r.Document["Status"]; status {
	case "CREATING": // It is created with the new values.
	case "AVAILABLE", "UPDATE_FAILED", "UNAVAILABLE":
		previous, err := findARN(tx, r.Service, r.ARN)
		if err != nil {
			return err
		}
		last["Status"], r.Document["_before"], r.Document["Status"] = "PENDING", previous.Document, "UPDATING"
	default:
		return Failure("ValidationException", fmt.Sprintf("The environment %s is %s and cannot be updated.", r.Name, status))
	}
	r.Document["LastUpdate"] = last
	return nil
}

// mwaaDeleting stops the code of an environment once it is deleted.
func mwaaDeleting(q *request, _ *sql.Tx, r *row) error {
	q.committed = func() { q.e.mwaaGuest.stop(func(g *containerGuest) bool { return g.arn == r.ARN }) }
	return nil
}

// mwaaWorker is the scheduler and the only worker of every environment.
type mwaaWorker struct {
	*Engine
	synced map[int64]time.Time // when the folder of an environment was last compared
}

// RunMWAA creates and updates environments, follows their DAG folders and runs
// their DAGs, until ctx ends.
func (e *Engine) RunMWAA(ctx context.Context) {
	if e == nil || e.cfg.MWAA == nil {
		return
	}
	w := &mwaaWorker{Engine: e, synced: map[int64]time.Time{}}
	workEverySecond(ctx, "Amazon MWAA could not take its next step", w.step)
}

// step does what is due and reports whether there may be more at once.
func (w *mwaaWorker) step(ctx context.Context) (worked bool, err error) {
	defer func() {
		if fault := recover(); fault != nil {
			worked, err = false, mwaaFault(fault)
		}
	}()
	if err := w.endInterrupted(ctx); err != nil {
		return false, err
	}
	envs, err := readableRows(w.store.db, "service='mwaa' AND kind='environment'")
	if err != nil {
		return false, err
	}
	var failed error
	for _, env := range envs {
		// One environment that cannot continue does not stop the others.
		if err := w.contain(ctx, env, func() error { return w.follow(ctx, env) }); err != nil && !errors.Is(err, errNotOneRow) {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", env.ARN, err))
		}
	}
	worked, err = w.runTask(ctx)
	return worked, errors.Join(failed, err)
}

func mwaaFault(fault any) error { return fmt.Errorf("panic: %v\n%s", fault, debug.Stack()) }

// contain does the work of one environment. A panic is a fault of the simulator
// that the same work would meet again, also after a restart, so it makes the
// environment UNAVAILABLE. The worker leaves it alone until it is updated.
func (w *mwaaWorker) contain(ctx context.Context, env row, work func() error) (err error) {
	defer func() {
		fault := recover()
		if fault == nil {
			return
		}
		err = errors.Join(mwaaFault(fault), w.write(ctx, func(tx *sql.Tx) error {
			env, err := mwaaRow(tx, env.Seq)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			w.fail(&env, "UNAVAILABLE", "The simulator met a fault of its own in this environment. An update starts the environment again.")
			delete(env.Document, "_before")
			return updateUnchecked(tx, env)
		}))
	}()
	return work()
}

// mwaaRow reads the environment with a creation sequence.
func mwaaRow(q querier, seq int64) (row, error) {
	return scanRow(q.QueryRow("SELECT "+columns+" FROM aws_catalog_resources WHERE service='mwaa' AND seq=?", seq))
}

// fail gives an environment a status and the reason in LastUpdate, the only
// place that the official model has for one.
func (w *mwaaWorker) fail(env *row, status, reason string) {
	last, _ := env.Document["LastUpdate"].(map[string]any)
	if last == nil {
		last = map[string]any{"CreatedAt": w.cfg.Now().UTC().Format(time.RFC3339Nano)}
	}
	code := "INCORRECT_CONFIGURATION"
	if status == "UNAVAILABLE" {
		code = "INTERNAL_FAILURE"
	}
	last["Status"], last["Error"] = "FAILED", map[string]any{"ErrorCode": code, "ErrorMessage": strings.ToValidUTF8(reason[:min(len(reason), 1024)], "")}
	env.Document["Status"], env.Document["LastUpdate"] = status, last
}

func (w *mwaaWorker) follow(ctx context.Context, env row) error {
	now := w.cfg.Now()
	switch status := env.Document["Status"]; {
	case status == "CREATING" || status == "UPDATING":
		if err := w.provision(ctx, env); err != nil {
			return err
		}
		w.synced[env.Seq] = now
	case !mwaaUsable(env):
		return nil
	case now.Sub(w.synced[env.Seq]) >= mwaaSyncEvery || now.Before(w.synced[env.Seq]):
		_, first := w.synced[env.Seq]
		if err := w.synchronize(ctx, env, !first); err != nil {
			return err
		}
		w.synced[env.Seq] = now
	}
	return w.schedule(ctx, env)
}

// provision ends the creation or the update of an environment.
func (w *mwaaWorker) provision(ctx context.Context, env row) error {
	if _, err := mwaaPassedRole(env); err != nil {
		return w.wait(ctx, env, err.Error())
	}
	files, parsed, refusal, err := w.load(ctx, env)
	if err != nil {
		return err
	}
	last, before := env.Document["LastUpdate"], env.Document["_before"]
	switch before, updating := before.(map[string]any); {
	case refusal != "" && updating:
		env.Document = before
		env.Document["LastUpdate"] = last
		w.fail(&env, "UPDATE_FAILED", refusal)
	case refusal != "":
		w.fail(&env, "CREATE_FAILED", refusal)
	default:
		env.Document["Status"] = "AVAILABLE"
		if last, _ := last.(map[string]any); updating && last != nil {
			last["Status"] = "SUCCESS"
		}
		delete(env.Document, "_before")
	}
	return w.write(ctx, func(tx *sql.Tx) error {
		// The row is as it was read, or the next step looks at it again.
		if err := updateUnchecked(tx, env); err != nil || refusal != "" || files.Code == nil {
			return err
		}
		return w.keep(tx, env.Seq, files, parsed)
	})
}

// wait leaves an environment of an earlier release as it is, and says why.
func (w *mwaaWorker) wait(ctx context.Context, env row, reason string) error {
	if refusal := mwaaVersionRefusal(env); refusal != "" {
		reason += " " + refusal
	}
	last, _ := env.Document["LastUpdate"].(map[string]any)
	if told, _ := last["Error"].(map[string]any); told["ErrorMessage"] == reason {
		return nil
	}
	w.fail(&env, "CREATING", reason)
	return w.write(ctx, func(tx *sql.Tx) error { return updateUnchecked(tx, env) })
}

// synchronize takes a change of the DAG folder. When the folder cannot be read
// the environment keeps its DAGs, and the reason is an import error of the
// folder. replan also moves the next runs to the present.
func (w *mwaaWorker) synchronize(ctx context.Context, env row, replan bool) error {
	files, parsed, refusal, err := w.load(ctx, env)
	if err != nil {
		return err
	}
	return w.write(ctx, func(tx *sql.Tx) error {
		if err := mwaaUnchanged(tx, env); err != nil {
			return err
		}
		switch {
		case refusal != "":
			if _, err := tx.Exec("UPDATE mwaa_folders SET state='' WHERE env=?", env.Seq); err != nil {
				return err
			}
			return mwaaKeepError(tx, env.Seq, mwaaImportError{Trace: refusal}, w.cfg.Now())
		case files.Code != nil:
			return w.keep(tx, env.Seq, files, parsed)
		case replan:
			return w.replan(tx, env.Seq)
		}
		return nil
	})
}

// mwaaUnchanged fails with errNotOneRow when an environment was changed or
// deleted since it was read. The next step takes what there is then.
func mwaaUnchanged(tx *sql.Tx, env row) error {
	current, err := mwaaRow(tx, env.Seq)
	if errors.Is(err, sql.ErrNoRows) || err == nil && current.Generation != env.Generation {
		return errNotOneRow
	}
	return err
}

func (w *mwaaWorker) write(ctx context.Context, change func(*sql.Tx) error) error {
	tx, err := w.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := change(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func mwaaVersionRefusal(env row) string {
	version := mwaaText(env.Document, "AirflowVersion")
	if strings.HasPrefix(version, "2.") {
		return ""
	}
	return fmt.Sprintf("The simulator runs DAGs only as Apache Airflow 2 does, and this environment has the AirflowVersion %s, which is also what an environment without an AirflowVersion gets. Create it again with the AirflowVersion 2.10.3.", version)
}

// load reads the DAG folder of an environment and, when it changed, the DAGs in
// it. refusal is why the environment cannot use the folder. A request that
// deletes the environment stops it.
func (w *mwaaWorker) load(ctx context.Context, env row) (files MWAAFiles, parsed mwaaParsed, refusal string, err error) {
	if refusal := mwaaVersionRefusal(env); refusal != "" {
		return files, parsed, refusal, nil
	}
	if err := w.cfg.MWAA.Ready(ctx); err != nil {
		return files, parsed, "The simulator could not start its Python interpreter.", ctx.Err()
	}
	guest, stop := context.WithCancel(ctx)
	defer stop()
	w.mwaaGuest.current.Store(&containerGuest{env.ARN, env.Region, "", stop})
	defer w.mwaaGuest.current.Store(nil)
	role, err := mwaaPassedRole(env)
	if err == nil {
		err = w.write(ctx, func(tx *sql.Tx) error {
			if err := mwaaUnchanged(tx, env); err != nil {
				return err
			}
			var known string
			if err := tx.QueryRow("SELECT state FROM mwaa_folders WHERE env=?", env.Seq).Scan(&known); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			from := MWAAFolder{Region: env.Region, Role: role, Path: mwaaText(env.Document, "DagS3Path")}
			_, from.Bucket, _ = strings.Cut(mwaaText(env.Document, "SourceBucketArn"), ":s3:::")
			files, err = w.cfg.MWAA.Folder(ctx, tx, from, known)
			return err
		})
	}
	if refused := (*MWAARefusal)(nil); errors.As(err, &refused) {
		return files, parsed, refused.Message, nil
	}
	if err == nil && files.Code != nil {
		if parsed, err = w.read(guest, env, role, files); guest.Err() != nil && ctx.Err() == nil {
			err = errNotOneRow
		}
	}
	return files, parsed, "", err
}

// read interprets the DAG files of a folder in one interpreter. A file whose
// code stops it has an import error, and another interpreter reads the others,
// as long as mwaaReadTime is not over.
func (w *mwaaWorker) read(ctx context.Context, env row, role MWAARole, folder MWAAFiles) (mwaaParsed, error) {
	files, stopped := slices.Clone(folder.Dags), []mwaaImportError{}
	refuse := func(reason string) {
		for _, file := range files {
			stopped = append(stopped, mwaaImportError{File: file, Trace: reason})
		}
		files = nil
	}
	for spent := time.Duration(0); len(files) != 0; {
		if spent >= mwaaReadTime {
			refuse(fmt.Sprintf("Other files of the folder stopped the interpreter for %s, so the simulator did not read this one. It reads the folder again when a .py file changes.", mwaaReadTime))
			break
		}
		event, err := mwaaJSON(map[string]any{"version": env.Document["AirflowVersion"], "files": files})
		if err != nil {
			return mwaaParsed{}, err
		}
		began := time.Now() // The wait for the interpreter does not count.
		output, err := w.cfg.MWAA.Run(ctx, MWAARun{Region: env.Region, Role: role, Code: folder.Code, Event: event, Begin: func() error { began = time.Now(); return nil }})
		spent += time.Since(began)
		if ctx.Err() != nil {
			return mwaaParsed{}, ctx.Err()
		}
		if err == nil {
			var parsed mwaaParsed
			if parsed, err = output.Payload.folder(files); err == nil {
				parsed.Errors = append(parsed.Errors, stopped...)
				return parsed, nil
			}
		}
		if at := mwaaStoppedAt(output.Logs, files); at >= 0 {
			stopped = append(stopped, mwaaImportError{File: files[at], Trace: mwaaStopped(err)})
			files = slices.Delete(files, at, at+1)
			continue
		}
		refuse("The simulator cannot tell which file of the folder caused this. " + mwaaStopped(err))
	}
	return mwaaParsed{Errors: stopped}, nil
}

// mwaaStopped says why the interpreter stopped DAG code or did not start it.
func mwaaStopped(err error) string {
	if status, exited := pythonruntime.ExitCode(err); exited {
		return fmt.Sprintf("The code ended its interpreter with the status %d.", status)
	}
	refused := (*MWAARefusal)(nil)
	switch {
	case errors.As(err, &refused):
		return refused.Message
	case errors.Is(err, errMWAAAnswer):
		return errMWAAAnswer.Error()
	case errors.Is(err, pythonruntime.ErrAnswer):
		return "AirflowTaskTimeout: the task ran over its execution_timeout."
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("The code ran over the limit of the simulator, %s.", MWAARunLimit)
	}
	return "The sandbox stopped the code, which has at most 128 MiB of memory and 256 KiB of input and of output."
}

// keep stores a changed DAG folder. A DAG whose file no longer loads stays, as
// in Airflow, while there is room; one that no file defines any more stays only
// for its runs.
func (w *mwaaWorker) keep(tx *sql.Tx, env int64, files MWAAFiles, parsed mwaaParsed) error {
	now := w.cfg.Now()
	broken, found := map[string]bool{}, map[string]string{}
	refuse := func(file, trace string) error {
		broken[file] = true
		return mwaaKeepError(tx, env, mwaaImportError{File: file, Trace: trace}, now)
	}
	if _, err := tx.Exec("INSERT INTO mwaa_folders(env,state,code) VALUES(?,?,?) ON CONFLICT(env) DO UPDATE SET state=excluded.state, code=excluded.code", env, files.State, files.Code); err != nil {
		return err
	}
	for _, problem := range parsed.Errors {
		if err := refuse(problem.File, problem.Trace); err != nil {
			return err
		}
	}
	for _, dag := range parsed.Dags {
		document, err := mwaaJSON(dag)
		if err != nil {
			return err
		}
		problem := ""
		if other, taken := found[dag.ID]; taken {
			problem = fmt.Sprintf("AirflowDagDuplicatedIdException: Ignoring DAG %s from %s/%s - also found in %s/%s", dag.ID, mwaaDagsFolder, dag.File, mwaaDagsFolder, other)
		} else if len(found) == mwaaDagsMax || len(document) > mwaaDagBytes {
			problem = fmt.Sprintf("The simulator keeps at most %d DAGs of %d KiB in an environment.", mwaaDagsMax, mwaaDagBytes>>10)
		}
		if problem != "" {
			if err := refuse(dag.File, problem); err != nil {
				return err
			}
			continue
		}
		found[dag.ID] = dag.File
		if _, err := tx.Exec(`INSERT INTO mwaa_dags(env,dag_id,file,paused,active,parsed_us,document) VALUES(?,?,?,?,1,?,?)
			ON CONFLICT(env,dag_id) DO UPDATE SET active=1, file=excluded.file, parsed_us=excluded.parsed_us, document=excluded.document`, env, dag.ID, dag.File, dag.Paused, now.UnixMicro(), string(document)); err != nil {
			return err
		}
	}
	stored, err := mwaaDags(tx, env)
	if err != nil {
		return err
	}
	loaded := map[string]bool{}
	for _, file := range found {
		loaded[file] = true
	}
	slices.SortStableFunc(stored, func(a, b mwaaStoredDag) int { return b.parsed.Compare(a.parsed) })
	room := mwaaDagsMax - len(found)
	for _, dag := range stored {
		if _, kept := found[dag.ID]; kept || !dag.active {
			continue
		}
		if broken[dag.File] && !loaded[dag.File] && room > 0 {
			room--
			continue
		}
		if _, err := tx.Exec("UPDATE mwaa_dags SET active=0 WHERE env=? AND dag_id=?", env, dag.ID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("DELETE FROM mwaa_dags WHERE env=?1 AND active=0 AND NOT EXISTS(SELECT 1 FROM mwaa_runs r WHERE r.env=?1 AND r.dag_id=mwaa_dags.dag_id)", env); err != nil {
		return err
	}
	problems, err := mwaaImportErrors(tx, env)
	if err != nil {
		return err
	}
	for _, problem := range problems {
		if !broken[problem.File] {
			if _, err := tx.Exec("DELETE FROM mwaa_import_errors WHERE id=?", problem.id); err != nil {
				return err
			}
		}
	}
	// A DAG that came back continues its runs.
	if err := mwaaLook(tx, env, now); err != nil {
		return err
	}
	return w.replan(tx, env)
}

// mwaaLook has the worker look at every running run of an environment.
func mwaaLook(tx *sql.Tx, env int64, now time.Time) error {
	_, err := tx.Exec("UPDATE mwaa_runs SET look_us=? WHERE env=? AND state='running'", now.UnixMicro(), env)
	return err
}

func mwaaKeepError(tx *sql.Tx, env int64, problem mwaaImportError, now time.Time) error {
	_, err := tx.Exec("INSERT INTO mwaa_import_errors(env,file,at_us,trace) VALUES(?,?,?,?) ON CONFLICT(env,file) DO UPDATE SET at_us=excluded.at_us, trace=excluded.trace WHERE trace<>excluded.trace",
		env, problem.File, now.UnixMicro(), problem.Trace)
	return err
}

// replan computes the next interval of every DAG from the present, so that runs
// missed while a DAG was paused or the simulator was stopped are left out.
func (w *mwaaWorker) replan(tx *sql.Tx, env int64) error {
	dags, err := mwaaDags(tx, env)
	if err != nil {
		return err
	}
	for _, dag := range dags {
		if err := mwaaPlan(tx, env, dag, w.cfg.Now()); err != nil {
			return err
		}
	}
	return nil
}

// plan is the data interval of the next scheduled run, or nothing.
func (d *mwaaStoredDag) plan(now time.Time) (from, to *time.Time) {
	var last time.Time
	if d.last != nil {
		last = *d.last
	}
	if start, end, due := d.next(last, now); due {
		return &start, &end
	}
	return nil, nil
}

func mwaaPlan(tx *sql.Tx, env int64, dag mwaaStoredDag, now time.Time) error {
	var from, to any
	if start, end := dag.plan(now); end != nil {
		from, to = start.UnixMicro(), end.UnixMicro()
	}
	_, err := tx.Exec("UPDATE mwaa_dags SET from_us=?, to_us=? WHERE env=? AND dag_id=?", from, to, env, dag.ID)
	return err
}

// mwaaDags reads the DAGs of an environment in the order of their IDs.
func mwaaDags(q querier, env int64) ([]mwaaStoredDag, error) {
	return mwaaDagRows(q, "d.env=?", env)
}

func mwaaFindDag(q querier, env int64, id string) (mwaaStoredDag, bool, error) {
	dags, err := mwaaDagRows(q, "d.env=? AND d.dag_id=?", env, id)
	if err != nil || len(dags) == 0 {
		return mwaaStoredDag{}, false, err
	}
	return dags[0], true, nil
}

func mwaaDagRows(q querier, where string, args ...any) ([]mwaaStoredDag, error) {
	rows, err := q.Query(`SELECT d.paused,d.active,d.parsed_us,d.last_us,d.from_us,d.to_us,d.document,
		EXISTS(SELECT 1 FROM mwaa_import_errors x WHERE x.env=d.env AND x.file=d.file)
		FROM mwaa_dags d WHERE `+where+" ORDER BY d.dag_id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mwaaStoredDag
	for rows.Next() {
		var dag mwaaStoredDag
		var document string
		var parsed int64
		var last, from, to *int64
		if err := rows.Scan(&dag.paused, &dag.active, &parsed, &last, &from, &to, &document, &dag.broken); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(document), &dag.mwaaDag); err != nil {
			return nil, err
		}
		dag.parsed, dag.last, dag.from, dag.to = time.UnixMicro(parsed).UTC(), mwaaTime(last), mwaaTime(from), mwaaTime(to)
		out = append(out, dag)
	}
	return out, rows.Err()
}

func mwaaImportErrors(q querier, env int64) ([]mwaaImportError, error) {
	rows, err := q.Query("SELECT id,file,at_us,trace FROM mwaa_import_errors WHERE env=? ORDER BY id", env)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mwaaImportError
	for rows.Next() {
		var problem mwaaImportError
		var at int64
		if err := rows.Scan(&problem.id, &problem.File, &at, &problem.Trace); err != nil {
			return nil, err
		}
		problem.at = time.UnixMicro(at).UTC()
		out = append(out, problem)
	}
	return out, rows.Err()
}
