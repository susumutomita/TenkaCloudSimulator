package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

func (q *request) migrationDryRun() error {
	arn := "*"
	if stream, ok := q.input["ProgressUpdateStreamName"].(string); ok {
		arn = q.formatARN(q.b.spec.resource("progressUpdateStream"), stream, stream, nil)
	} else if stream, ok := q.input["ProgressUpdateStream"].(string); ok {
		name := q.input["MigrationTaskName"].(string)
		arn = q.formatARN(q.b.spec.resource("migrationTask"), name, name, &row{Name: stream, ID: stream})
	}
	if err := q.authorize(arn); err != nil {
		var refusal *fault
		if errors.As(err, &refusal) && refusal.kind == "denied" {
			return Failure("UnauthorizedOperation", "The caller lacks permission for this dry run.")
		}
		return err
	}
	return Failure("DryRunOperation", "The caller is authorized for this operation.")
}

func migrationWorkflow(q *request) (map[string]any, error) {
	stream, _ := q.input["ProgressUpdateStream"].(string)
	name, _ := q.input["MigrationTaskName"].(string)
	arn := "*"
	if stream != "" && name != "" {
		arn = q.formatARN(q.b.spec.resource("migrationTask"), name, name, &row{Name: stream, ID: stream})
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if strings.Contains(q.op.Name, "Application") || strings.Contains(q.op.Name, "DiscoveredResource") {
		if err := migrationHome(q); err != nil {
			return nil, err
		}
	}
	return migrationTransaction(q, func(tx *sql.Tx) (map[string]any, error) {
		if strings.Contains(q.op.Name, "Application") {
			return migrationApplications(q, tx)
		}
		if q.op.Name == "ListMigrationTasks" {
			return listMigrationTasks(q, tx)
		}
		task, err := findARN(tx, "mgh", arn)
		if err != nil {
			return nil, migrationRequired(err, "The migration task")
		}
		switch q.op.Name {
		case "NotifyMigrationTaskState":
			return notifyMigrationTask(q, tx, task)
		case "ListMigrationTaskUpdates":
			return migrationUpdates(q, tx, task.ARN)
		default:
			return migrationAssociations(q, tx, task.ARN)
		}
	})
}

func notifyMigrationTask(q *request, tx *sql.Tx, task row) (map[string]any, error) {
	state := q.input["Task"].(map[string]any)
	updated := q.input["UpdateDateTime"].(time.Time).UTC()
	stamp := updated.Format(time.RFC3339Nano)
	data, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	if previous, ok := task.Document["Task"].(map[string]any); ok {
		oldStamp, _ := task.Document["UpdateDateTime"].(string)
		old, err := time.Parse(time.RFC3339Nano, oldStamp)
		if err != nil {
			return nil, err
		}
		if updated.Before(old) {
			return nil, invalid("The update predates the stored task report.")
		}
		if updated.Equal(old) {
			before, err := json.Marshal(previous)
			if err != nil {
				return nil, err
			}
			if string(before) != string(data) {
				return nil, invalid("A different task report already exists at that time.")
			}
			return map[string]any{}, nil
		}
	}
	if err := migrationQuota(q, tx, "SELECT count(*) FROM aws_mgh_updates WHERE task=?", []any{task.ARN}, 1000); err != nil {
		return nil, err
	}
	task.Document["Task"] = stored(state)
	task.Document["UpdateDateTime"] = stamp
	if err := updateRow(tx, task); err != nil {
		return nil, err
	}
	err = exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_mgh_updates(task,updated,state) VALUES(?,?,?)", task.ARN, stamp, string(data)))
	return map[string]any{}, err
}

func newestMigrationKey(stamp, unique string) (string, error) {
	t, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return "", err
	}
	return t.UTC().Format("2006-01-02T15:04:05.000000000Z") + "|" + unique, nil
}
func migrationUpdates(q *request, tx *sql.Tx, arn string) (map[string]any, error) {
	rows, err := tx.QueryContext(q.ctx, "SELECT updated,state FROM aws_mgh_updates WHERE task=?", arn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []migrationItem
	for rows.Next() {
		var stamp, body string
		if err := rows.Scan(&stamp, &body); err != nil {
			return nil, err
		}
		var state map[string]any
		if err := json.Unmarshal([]byte(body), &state); err != nil {
			return nil, err
		}
		key, err := newestMigrationKey(stamp, arn)
		if err != nil {
			return nil, err
		}
		items = append(items, migrationItem{key, map[string]any{"UpdateDateTime": stamp, "UpdateType": "MIGRATION_TASK_STATE_UPDATED", "MigrationTaskState": state}})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return migrationPage(q, tx, items, "MigrationTaskUpdateList", 100)
}
func listMigrationTasks(q *request, tx *sql.Tx) (map[string]any, error) {
	name, _ := q.input["ResourceName"].(string)
	rows, err := tx.QueryContext(q.ctx, `SELECT r.arn,r.name,r.parent,r.document FROM aws_catalog_resources r
	WHERE r.service='mgh' AND r.region=? AND r.kind='migrationTask' AND
	(?='' OR EXISTS(SELECT 1 FROM aws_mgh_associations a JOIN aws_ads_configurations c ON c.id=a.server
	WHERE a.task=r.arn AND c.region=r.region AND (c.id=? OR c.name=?)))`, q.region, name, name, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []migrationItem
	for rows.Next() {
		var arn, name, parent, body string
		if err := rows.Scan(&arn, &name, &parent, &body); err != nil {
			return nil, err
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			return nil, err
		}
		stamp, _ := doc["UpdateDateTime"].(string)
		summary := map[string]any{"MigrationTaskName": name, "ProgressUpdateStream": parent, "UpdateDateTime": stamp}
		if state, ok := doc["Task"].(map[string]any); ok {
			for _, key := range []string{"Status", "ProgressPercent", "StatusDetail"} {
				if value, ok := state[key]; ok {
					summary[key] = value
				}
			}
		}
		key, err := newestMigrationKey(stamp, arn)
		if err != nil {
			return nil, err
		}
		items = append(items, migrationItem{key, summary})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return migrationPage(q, tx, items, "MigrationTaskSummaryList", 100)
}

func migrationAssociations(q *request, tx *sql.Tx, arn string) (map[string]any, error) {
	if q.op.Name == "ListDiscoveredResources" {
		rows, err := tx.QueryContext(q.ctx, "SELECT server,description FROM aws_mgh_associations WHERE task=?", arn)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var items []migrationItem
		for rows.Next() {
			var id, desc string
			if err := rows.Scan(&id, &desc); err != nil {
				return nil, err
			}
			doc := map[string]any{"ConfigurationId": id}
			if desc != "" {
				doc["Description"] = desc
			}
			items = append(items, migrationItem{id, doc})
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return migrationPage(q, tx, items, "DiscoveredResourceList", 10)
	}
	if q.op.Name == "DisassociateDiscoveredResource" {
		result, err := tx.ExecContext(q.ctx, "DELETE FROM aws_mgh_associations WHERE task=? AND server=?", arn, q.input["ConfigurationId"])
		if err != nil {
			return nil, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, migrationMissing("The association")
		}
		return map[string]any{}, nil
	}
	resource := q.input["DiscoveredResource"].(map[string]any)
	id := resource["ConfigurationId"].(string)
	description, _ := resource["Description"].(string)
	var exists bool
	err := tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_ads_configurations WHERE id=? AND region=? AND kind='SERVER')", id, q.region).Scan(&exists)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, migrationMissing("The imported server")
	}
	var prior string
	err = tx.QueryRowContext(q.ctx, "SELECT description FROM aws_mgh_associations WHERE task=? AND server=?", arn, id).Scan(&prior)
	if err == nil {
		if prior != description {
			return nil, invalid("Remove the existing association before changing its description.")
		}
		return map[string]any{}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err := migrationQuota(q, tx, "SELECT count(*) FROM aws_mgh_associations WHERE task=?", []any{arn}, 100); err != nil {
		return nil, err
	}
	return map[string]any{}, exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_mgh_associations(task,server,description) VALUES(?,?,?)", arn, id, description))
}

func migrationApplications(q *request, tx *sql.Tx) (map[string]any, error) {
	id, _ := q.input["ApplicationId"].(string)
	if q.op.Name == "ListApplicationStates" {
		ids := migrationValues(q.input["ApplicationIds"])
		wanted := map[string]bool{}
		for _, id := range ids {
			if wanted[id] {
				return nil, invalid("Repeated application ID.")
			}
			wanted[id] = true
		}
		rows, err := tx.QueryContext(q.ctx, `SELECT c.id,coalesce(s.status,'NOT_STARTED'),s.updated FROM aws_ads_configurations c
			LEFT JOIN aws_mgh_application_states s ON s.app=c.id WHERE c.region=? AND c.kind='APPLICATION'`, q.region)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var items []migrationItem
		for rows.Next() {
			var aid, status string
			var updated sql.NullString
			if err := rows.Scan(&aid, &status, &updated); err != nil {
				return nil, err
			}
			if len(ids) > 0 && !wanted[aid] {
				continue
			}
			doc := map[string]any{"ApplicationId": aid, "ApplicationStatus": status}
			if updated.Valid {
				doc["LastUpdatedTime"] = updated.String
			}
			items = append(items, migrationItem{aid, doc})
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return migrationPage(q, tx, items, "ApplicationStateList", 100)
	}
	var status string
	var updated sql.NullString
	err := tx.QueryRowContext(q.ctx, `SELECT coalesce(s.status,'NOT_STARTED'),s.updated FROM aws_ads_configurations c LEFT JOIN aws_mgh_application_states s ON s.app=c.id
		WHERE c.region=? AND c.id=? AND c.kind='APPLICATION'`, q.region, id).Scan(&status, &updated)
	if err != nil {
		return nil, migrationRequired(err, "The imported application")
	}
	if q.op.Name == "DescribeApplicationState" {
		doc := map[string]any{"ApplicationStatus": status}
		if updated.Valid {
			doc["LastUpdatedTime"] = updated.String
		}
		return doc, nil
	}
	report, ok := q.input["UpdateDateTime"].(time.Time)
	if !ok {
		report = q.now()
	}
	newStatus := q.input["Status"].(string)
	if updated.Valid {
		old, err := time.Parse(time.RFC3339Nano, updated.String)
		if err != nil {
			return nil, err
		}
		if report.Before(old) || report.Equal(old) && newStatus != status {
			return nil, invalid("The application report conflicts with a newer or simultaneous stored report.")
		}
	}
	err = exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_mgh_application_states(app,status,updated) VALUES(?,?,?) ON CONFLICT(app) DO UPDATE SET status=excluded.status,updated=excluded.updated`, id, newStatus, report.UTC().Format(time.RFC3339Nano)))
	return map[string]any{}, err
}
