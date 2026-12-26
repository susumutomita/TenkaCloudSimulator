package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// m2BatchOnly is the status reason of a deployed application, which says what
// part of an application the simulator does not have.
const m2BatchOnly = "The simulator runs the batch jobs of the application. It has no CICS transactions, listener or load balancer."

// m2LogGroup is the log group of the batch jobs of an application. AWS documents
// no name, so this one is the simulator's.
func m2LogGroup(application string) string { return "/aws/m2/" + application + "/BatchJobLogs" }

func (q *request) m2Conflict(format string, args ...any) error {
	return &fault{kind: "conflict", message: fmt.Sprintf(format, args...)}
}

// m2EnvironmentARN names the environment of the request.
func (q *request) m2EnvironmentARN() string {
	return q.formatARN(q.b.spec.resource("environment"), dataText(q.input["environmentId"]), "", nil)
}

// m2CreateDeployment deploys one version of an application. As the user guide
// says, one version is deployed at a time and a running application is stopped
// before another one is deployed.
func m2CreateDeployment(q *request) (map[string]any, error) {
	environment := q.m2EnvironmentARN()
	if err := q.authorize(environment); err != nil {
		return nil, err
	}
	id := ""
	err := q.m2Change(func(tx *sql.Tx, app *row) (err error) {
		if id, err = q.m2Replayed(tx, *app, "deployment"); err != nil || id != "" {
			return err
		}
		env, err := findARN(tx, "m2", environment)
		if errors.Is(err, sql.ErrNoRows) {
			return &fault{kind: "notfound", message: fmt.Sprintf("The environment %v does not exist in this Region.", q.input["environmentId"])}
		}
		if err != nil {
			return err
		}
		switch current := dataText(app.Document["environmentId"]); {
		case env.Document["engineType"] != app.Document["engineType"]:
			return invalid("The application and the environment have different engine types.")
		case app.Document["status"] == "Running":
			return q.m2Conflict("Stop the application before you deploy another version.")
		case current != "" && current != env.ID:
			return q.m2Conflict("The application is deployed to the environment %s. Delete it from there first.", current)
		}
		number, _ := Number(q.input["applicationVersion"])
		if _, err := q.m2VersionBatch(tx, *app, int64(number)); err != nil {
			return err
		}
		entry := &m2Entry{Kind: "deployment", ID: newID("alnum:26", ""), Status: "Succeeded", Work: map[string]any{}}
		id = entry.ID
		entry.Document = map[string]any{"deploymentId": id, "applicationId": app.ID, "environmentId": env.ID,
			"applicationVersion": int64(number), "creationTime": q.now(), "status": "Succeeded"}
		if err := q.m2Record(tx, *app, entry, m2MaxDeployments); err != nil {
			return err
		}
		for member, value := range map[string]any{"environmentId": env.ID, "status": "Ready", "statusReason": m2BatchOnly, "deploymentStatus": "Deployed",
			"deployedVersion": map[string]any{"applicationVersion": int64(number), "status": "Succeeded"}} {
			app.Document[member] = value
		}
		if q.e.cfg.ContainerLog != nil {
			app.Document["logGroups"] = []any{map[string]any{"logGroupName": m2LogGroup(app.ID), "logType": "BatchJobLogs"}}
		}
		return updateRow(tx, *app)
	})
	if err != nil {
		return nil, err
	}
	return q.m2Project(map[string]any{"deploymentId": id})
}

func m2StartApplication(q *request) (map[string]any, error) {
	return map[string]any{}, q.m2Change(func(tx *sql.Tx, app *row) error {
		if app.Document["environmentId"] == nil {
			return q.m2Conflict("Deploy the application before you start it.")
		}
		if app.Document["status"] == "Running" {
			return q.m2Conflict("The application is running already.")
		}
		app.Document["status"], app.Document["lastStartTime"] = "Running", q.now().Format(time.RFC3339Nano)
		return updateRow(tx, *app)
	})
}

// m2StopApplication refuses while jobs are not finished. forceStop cancels them:
// that is how the simulator reads "you don't need to wait until the process
// finishes".
func m2StopApplication(q *request) (map[string]any, error) {
	var cancelled []string
	err := q.m2Change(func(tx *sql.Tx, app *row) error {
		if app.Document["status"] != "Running" {
			return q.m2Conflict("The application is not running.")
		}
		jobs, err := q.m2UnfinishedJobs(tx, *app)
		if err != nil {
			return err
		}
		if len(jobs) > 0 && q.input["forceStop"] != true {
			return q.m2Conflict("The application has %d batch jobs that did not finish. Cancel them or use forceStop.", len(jobs))
		}
		for _, job := range jobs {
			if err := job.end(tx, "Cancelled", q.now(), "The application was stopped."); err != nil {
				return err
			}
			cancelled = append(cancelled, job.ID)
		}
		app.Document["status"] = "Stopped"
		return updateRow(tx, *app)
	})
	if err != nil {
		return nil, err
	}
	for _, id := range cancelled {
		q.e.m2Guest.stop(func(g *containerGuest) bool { return g.arn == id })
	}
	return map[string]any{}, nil
}

func (q *request) m2UnfinishedJobs(tx *sql.Tx, app row) ([]m2Entry, error) {
	rows, err := tx.QueryContext(q.ctx, "SELECT "+m2EntryColumns+" FROM aws_m2_history WHERE application_arn=? AND "+m2Unfinished+" ORDER BY seq", app.ARN)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []m2Entry
	for rows.Next() {
		job, err := m2ScanEntry(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func m2DeleteApplicationFromEnvironment(q *request) (map[string]any, error) {
	return map[string]any{}, q.m2Change(func(tx *sql.Tx, app *row) error {
		if app.Document["environmentId"] != q.input["environmentId"] {
			return &fault{kind: "notfound", message: fmt.Sprintf("The application is not deployed to the environment %v.", q.input["environmentId"])}
		}
		if err := m2NotRunning(q, tx, app); err != nil {
			return err
		}
		for _, member := range []string{"environmentId", "deployedVersion", "deploymentStatus", "statusReason"} {
			delete(app.Document, member)
		}
		app.Document["status"] = "Created"
		return updateRow(tx, *app)
	})
}

// m2NotRunning refuses to delete a running application.
func m2NotRunning(q *request, _ *sql.Tx, app *row) error {
	if app.Document["status"] == "Running" {
		return q.m2Conflict("Stop the application before you delete it.")
	}
	return nil
}

// A window-only change cannot interrupt a deployment. Check other changes
// inside the write transaction, just as for deletion.
func m2EnvironmentChange(q *request, tx *sql.Tx, env *row) error {
	if q.input["instanceType"] != nil || q.input["desiredCapacity"] != nil {
		return m2Vacant(q, tx, env)
	}
	return nil
}

func m2Vacant(q *request, tx *sql.Tx, env *row) error {
	var name string
	err := tx.QueryRowContext(q.ctx, `SELECT name FROM aws_catalog_resources WHERE service='m2' AND region=? AND kind='application'
 AND json_extract(document,'$.environmentId')=? LIMIT 1`, env.Region, env.ID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return q.m2Conflict("The application %s is deployed to the environment. Delete it from the environment first.", name)
}
