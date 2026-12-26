package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/mainframe"
)

// m2JobTime is the most that one batch job runs. The work of a job has its own
// limit, which a job reaches first unless the machine is slow.
const m2JobTime = 30 * time.Second

// m2MaxAttempts bounds how often a job begins that never ends, because the
// simulator stops or fails in it. It runs again once, after a restart. A job that
// brings the simulator down must not do so at every start.
const m2MaxAttempts = 2

var m2Symbol = regexp.MustCompile(`^[A-Za-z$#@][A-Za-z0-9$#@]{0,7}$`)

// m2CheckStartBatchJob validates StartBatchJob before authorization.
func m2CheckStartBatchJob(input map[string]any) error {
	if _, ok := input["authSecretsManagerArn"]; ok {
		return m2NoSecret(input)
	}
	identifier, _ := input["batchJobIdentifier"].(map[string]any)
	file, ok := identifier["fileBatchJobIdentifier"].(map[string]any)
	if !ok {
		return invalid("The simulator starts batch jobs by fileBatchJobIdentifier only, with a JCL file of the deployed version.")
	}
	if folder := dataText(file["folderPath"]); folder != "" {
		return invalid("The JCL files of an application are directly in its jcl-file-location. Omit folderPath.")
	}
	parameters, _ := input["jobParams"].(map[string]any)
	if len(parameters) > m2MaxParameters {
		return invalid("The simulator allows at most %d job parameters.", m2MaxParameters)
	}
	symbols := map[string]bool{}
	for name, value := range parameters {
		text, symbol := dataText(value), strings.ToUpper(name)
		if symbols[symbol] {
			return invalid("Two job parameters have the name %s. JCL symbols have no lower case.", symbol)
		}
		symbols[symbol] = true
		if !m2Symbol.MatchString(name) || len(text) > 100 || strings.ContainsFunc(text, func(r rune) bool { return r < ' ' || r > '~' }) {
			return invalid("The job parameter %q must be a JCL symbol of at most 8 characters with a value of at most 100 printable ASCII characters.", name)
		}
	}
	return nil
}

// m2NoSecret refuses the credentials of an application with its own security.
func m2NoSecret(input map[string]any) error {
	if _, ok := input["authSecretsManagerArn"]; ok {
		return invalid("The simulator has no security manager inside an application. Omit authSecretsManagerArn.")
	}
	return nil
}

func m2StartBatchJob(q *request) (map[string]any, error) {
	identifier := q.input["batchJobIdentifier"].(map[string]any)
	file := dataText(identifier["fileBatchJobIdentifier"].(map[string]any)["fileName"])
	symbols := map[string]string{}
	parameters, _ := q.input["jobParams"].(map[string]any)
	for name, value := range parameters {
		symbols[strings.ToUpper(name)] = dataText(value)
	}
	arn, err := q.m2Authorize()
	if err != nil {
		return nil, err
	}
	// The JCL is read and checked before the transaction that adds the job, which
	// then only finds out whether the same version is still deployed.
	var version int64
	var batch *m2Batch
	var source string
	err = q.m2Read(func(tx *sql.Tx) error {
		app, err := q.m2Application(tx, arn)
		if err != nil {
			return err
		}
		if version, err = q.m2RunningVersion(tx, app); err != nil {
			return err
		}
		if batch, err = q.m2VersionBatch(tx, app, version); err != nil {
			return err
		}
		err = tx.QueryRowContext(q.ctx, "SELECT source FROM aws_m2_sources WHERE application_arn=? AND version=? AND kind='jcl' AND name=?", arn, version, file).Scan(&source)
		if errors.Is(err, sql.ErrNoRows) {
			return &fault{kind: "notfound", message: fmt.Sprintf("Version %d of the application has no JCL file %s.", version, file)}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	m2Translating.Lock()
	header, err := mainframe.ParseHeader(q.ctx, source, symbols)
	m2Translating.Unlock()
	if err != nil {
		return nil, invalid("The job %s is refused: %v", file, err)
	}
	if !strings.Contains(batch.classes, header.Class) {
		return nil, invalid("No initiator of the application runs jobs of class %s.", header.Class)
	}
	id := newID("alnum:26", "")
	err = q.m2Change(func(tx *sql.Tx, app *row) error {
		if running, err := q.m2RunningVersion(tx, *app); err != nil {
			return err
		} else if running != version {
			return q.m2Conflict("Another version was deployed while the batch job was submitted. Start it again.")
		}
		job := &m2Entry{Kind: "job", ID: id, Name: header.Name, Status: "Submitting", Work: map[string]any{"file": file, "version": version, "symbols": symbols}}
		job.Document = map[string]any{"executionId": id, "applicationId": app.ID, "batchJobIdentifier": identifier, "jobName": header.Name,
			"jobType": "JES2", "startTime": q.now(), "status": job.Status}
		if err := q.m2Record(tx, *app, job, m2MaxJobs); err != nil {
			return err
		}
		job.Document = stored(job.Document).(map[string]any)
		job.Document["jobId"] = fmt.Sprintf("JOB%05d", job.Seq%100000)
		return job.save(tx)
	})
	if err != nil {
		return nil, err
	}
	return q.m2Project(map[string]any{"executionId": id})
}

// m2RunningVersion returns the version that a new job of the application runs,
// or why it takes none.
func (q *request) m2RunningVersion(tx *sql.Tx, app row) (int64, error) {
	if app.Document["status"] != "Running" {
		return 0, q.m2Conflict("Start the application before you start a batch job.")
	}
	waiting, err := q.m2UnfinishedJobs(tx, app)
	if err != nil {
		return 0, err
	}
	if len(waiting) >= m2MaxWaitingJobs {
		return 0, q.m2Conflict("The simulator keeps at most %d unfinished batch jobs of one application.", m2MaxWaitingJobs)
	}
	deployed, _ := app.Document["deployedVersion"].(map[string]any)
	version, _ := Number(deployed["applicationVersion"])
	return int64(version), nil
}

func m2CancelBatchJobExecution(q *request) (map[string]any, error) {
	id := dataText(q.input["executionId"])
	err := q.m2Change(func(tx *sql.Tx, app *row) error {
		job, err := q.m2Find(tx, *app, "job", id)
		if err != nil {
			return err
		}
		if job.Status != "Submitting" && job.Status != "Running" {
			return q.m2Conflict("The batch job execution ended already with the status %s.", job.Status)
		}
		return job.end(tx, "Cancelled", q.now(), "The batch job execution was cancelled.")
	})
	if err != nil {
		return nil, err
	}
	q.e.m2Guest.stop(func(g *containerGuest) bool { return g.arn == id })
	return map[string]any{}, nil
}

// m2ListBatchJobDefinitions lists the JCL files of the deployed version, or of
// the latest one before the first deployment.
func m2ListBatchJobDefinitions(q *request) (map[string]any, error) {
	return q.m2Show(func(tx *sql.Tx, app row) (map[string]any, error) {
		version, _ := Number(app.Document["applicationVersion"])
		if deployed, ok := app.Document["deployedVersion"].(map[string]any); ok {
			version, _ = Number(deployed["applicationVersion"])
		}
		prefix, size := dataText(q.input["prefix"]), q.m2PageSize()
		after, err := q.m2AfterName()
		if err != nil {
			return nil, err
		}
		rows, err := tx.QueryContext(q.ctx, `SELECT name FROM aws_m2_sources WHERE application_arn=? AND version=? AND kind='jcl' AND substr(name,1,length(?))=? AND name>? ORDER BY name LIMIT ?`,
			app.ARN, int64(version), prefix, prefix, after, size+1)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		items, out, last := []any{}, map[string]any{}, ""
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return nil, err
			}
			if len(items) == size {
				out["nextToken"] = m2NameToken(last)
				break
			}
			items, last = append(items, map[string]any{"fileBatchJobDefinition": map[string]any{"fileName": name}}), name
		}
		out["batchJobDefinitions"] = items
		return out, rows.Err()
	})
}

// RunMainframeJobs runs the batch jobs of AWS Mainframe Modernization
// applications in the order of their submission, one at a time, until ctx ends.
func (e *Engine) RunMainframeJobs(ctx context.Context) {
	if e != nil {
		workEverySecond(ctx, "AWS Mainframe Modernization could not run its next batch job", e.runMainframeJob)
	}
}

// runMainframeJob runs the next job and reports whether there may be another.
// No transaction is open while a job runs, and nothing that it did is stored
// before its end: a job that the simulator was stopped in runs again.
func (e *Engine) runMainframeJob(ctx context.Context) (more bool, err error) {
	defer func() {
		if thrown := recover(); thrown != nil {
			more, err = false, fmt.Errorf("a defect ended the run: %v", thrown) // m2Next counted the attempt
		}
	}()
	guest, stop := context.WithTimeout(ctx, m2JobTime)
	defer stop()
	entry, app, err := e.m2Next(ctx, stop)
	if err != nil || entry == nil {
		return false, err
	}
	defer e.m2Guest.current.Store(nil)
	if entry.Status != "Running" {
		return true, nil
	}
	job, err := e.m2Prepare(guest, entry, app)
	var result mainframe.Result
	if err == nil {
		result, err = mainframe.Run(guest, job)
	}
	if ctx.Err() != nil {
		return false, nil
	}
	if errors.Is(guest.Err(), context.DeadlineExceeded) && err != nil {
		result = mainframe.Result{Failure: fmt.Sprintf("The job took longer than %s.", m2JobTime)}
	} else if err != nil {
		if guest.Err() == nil {
			log.Printf("AWS Mainframe Modernization could not run the batch job %s: %v", entry.ID, err)
		}
		result = mainframe.Result{Failure: "The simulator could not prepare the job."}
	}
	return true, e.m2Finish(context.WithoutCancel(ctx), entry.Seq, app, result)
}

// m2Next marks the job that waited longest as running, and counts the attempt.
// The request that cancels it finds the guest from then on. A job that cannot be
// read, or that began too often without an end, comes back as failed.
func (e *Engine) m2Next(ctx context.Context, stop context.CancelFunc) (*m2Entry, row, error) {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, row{}, err
	}
	defer tx.Rollback()
	entry, err := m2ScanEntry(tx.QueryRowContext(ctx, "SELECT "+m2EntryColumns+" FROM aws_m2_history WHERE "+m2Unfinished+" ORDER BY seq LIMIT 1"))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, row{}, nil
	}
	if entry.Seq == 0 || ctx.Err() != nil {
		return nil, row{}, errors.Join(err, ctx.Err())
	}
	app, missing := findARN(tx, "m2", entry.App)
	attempts, _ := Number(entry.Work["attempts"])
	now := e.cfg.Now().UTC()
	if err = errors.Join(err, missing); err != nil || attempts >= m2MaxAttempts {
		reason := fmt.Sprintf("The job began %d times and never ended.", m2MaxAttempts)
		if err != nil {
			log.Printf("AWS Mainframe Modernization cannot read the batch job %s: %v", entry.ID, err)
			reason = "The simulator cannot read the stored job."
			entry.Work = map[string]any{}
			entry.Document = map[string]any{"executionId": entry.ID, "applicationId": entry.App[strings.LastIndexByte(entry.App, '/')+1:],
				"jobName": entry.Name, "startTime": now.Format(time.RFC3339Nano)}
		}
		if err := entry.end(tx, "Failed", now, reason); err != nil {
			return nil, row{}, err
		}
		return &entry, app, tx.Commit()
	}
	entry.Status, entry.Document["status"], entry.Document["startTime"] = "Running", "Running", now.Format(time.RFC3339Nano)
	entry.Work["attempts"], entry.Work["started"] = attempts+1, now.UnixMilli()
	if err := entry.save(tx); err != nil {
		return nil, row{}, err
	}
	e.m2Guest.current.Store(&containerGuest{arn: entry.ID, stop: stop})
	if err := tx.Commit(); err != nil {
		e.m2Guest.current.Store(nil)
		return nil, row{}, err
	}
	return &entry, app, nil
}

// m2Prepare reads the sources that the job was submitted with. Its transaction
// ends before anything is compiled, because the store has one connection.
func (e *Engine) m2Prepare(ctx context.Context, entry *m2Entry, app row) (mainframe.Job, error) {
	job := mainframe.Job{Now: e.cfg.Now(), Symbols: map[string]string{}, Load: func(name string) (*mainframe.DataSet, error) { return e.m2DataSet(ctx, app.ARN, name) }}
	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return job, err
	}
	defer tx.Rollback()
	version, _ := Number(entry.Work["version"])
	var content string
	if err := tx.QueryRowContext(ctx, "SELECT content FROM aws_m2_application_versions WHERE application_arn=? AND version=?", app.ARN, int64(version)).Scan(&content); err != nil {
		return job, err
	}
	members, err := m2ReadMembers(ctx, tx, app.ARN, int64(version))
	if err != nil {
		return job, err
	}
	batch, err := m2ReadDefinition(app.Document["engineType"], content)
	if err != nil || batch == nil {
		return job, errors.Join(err, errors.New("the version has batch settings"))
	}
	for _, member := range members {
		if member.kind == "jcl" && member.name == entry.Work["file"] {
			job.JCL = member.source
		}
	}
	symbols, _ := entry.Work["symbols"].(map[string]any)
	for name, value := range symbols {
		job.Symbols[name] = dataText(value)
	}
	job.Aliases, job.Programs = batch.aliases, m2Library(members)
	return job, nil
}

// m2Finish stores the end of a job with its log and the data sets that it
// changed, all or nothing. A job that was cancelled meanwhile changes nothing.
func (e *Engine) m2Finish(ctx context.Context, seq int64, app row, result mainframe.Result) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	entry, err := m2ScanEntry(tx.QueryRowContext(ctx, "SELECT "+m2EntryColumns+" FROM aws_m2_history WHERE seq=? AND status='Running'", seq))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	now := e.cfg.Now().UTC()
	refused, err := attemptDelivery(ctx, tx, func() error { return m2KeepDataSets(ctx, tx, app.ARN, result, now) })
	if err != nil {
		return err
	}
	if refused != "" {
		result.Failure = refused
	}
	status := "Failed"
	switch {
	case result.Failure != "":
		if !strings.Contains(result.Output, result.Failure) {
			result.Output += result.Failure + "\n"
		}
	case result.Code == 0:
		status = "Succeeded"
	case result.Code <= 4:
		status = "Succeeded With Warning"
	}
	if result.Failure == "" {
		entry.Document["returnCode"] = strconv.Itoa(result.Code)
	}
	end := containerEnd{reason: result.Failure}
	if e.cfg.ContainerLog != nil {
		to := ContainerLog{Region: app.Region, Group: m2LogGroup(app.ID), Stream: entry.Name + "/" + entry.ID, ServiceOwned: true}
		if err := e.keepOutput(ctx, tx, to, result.Output, mainframe.MaxOutput, &end); err != nil {
			return err
		}
	}
	if err := entry.end(tx, status, now, end.describe(1000)); err != nil {
		return err
	}
	return tx.Commit()
}

// m2JSON is a list of names for json_each.
func m2JSON(names []string) string {
	data, _ := json.Marshal(names)
	return string(data)
}
