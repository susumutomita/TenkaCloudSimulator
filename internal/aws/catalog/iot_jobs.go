package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// AWS IoT Device Management: static thing group membership, snapshot jobs
// and their per-thing executions, and the device-side Jobs data plane
// (iot-jobs-data) that moves an execution through its states. Things and
// thing groups are the registry rows of the iot model; memberships and
// executions bind the row id, so a thing or group deleted and created again
// under the same name starts with no memberships and no executions.

const iotJobsSchema = `CREATE TABLE IF NOT EXISTS aws_iot_group_members(
	region TEXT NOT NULL, group_id TEXT NOT NULL, thing_id TEXT NOT NULL,
	PRIMARY KEY(region, group_id, thing_id));
CREATE TABLE IF NOT EXISTS aws_iot_jobs(
	region TEXT NOT NULL, job_id TEXT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('IN_PROGRESS','CANCELED')),
	force_canceled INTEGER NOT NULL CHECK(force_canceled IN (0,1)),
	targets TEXT NOT NULL, document TEXT NOT NULL, description TEXT,
	reason_code TEXT, comment TEXT,
	created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
	PRIMARY KEY(region, job_id));
CREATE TABLE IF NOT EXISTS aws_iot_job_executions(
	region TEXT NOT NULL, job_id TEXT NOT NULL, thing_name TEXT NOT NULL, thing_id TEXT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('QUEUED','IN_PROGRESS','SUCCEEDED','FAILED','REJECTED','CANCELED')),
	force_canceled INTEGER NOT NULL CHECK(force_canceled IN (0,1)),
	details TEXT, queued_ms INTEGER NOT NULL, started_ms INTEGER, updated_ms INTEGER NOT NULL,
	version INTEGER NOT NULL CHECK(version >= 1),
	PRIMARY KEY(region, job_id, thing_name),
	FOREIGN KEY(region, job_id) REFERENCES aws_iot_jobs(region, job_id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS aws_iot_job_executions_thing ON aws_iot_job_executions(region, thing_id, queued_ms);`

const (
	// Documented quotas: "Job Targets" (AWS IoT Device Management endpoints and
	// quotas), "Maximum number of thing groups a thing can belong to" (AWS IoT
	// Core endpoints and quotas), "Active snapshot jobs", and the statusDetails
	// map limits ("StatusDetail map key-value pairs", value length).
	iotMaxTargets      = 100
	iotMaxGroups       = 10
	iotMaxJobs         = 100000
	iotMaxDetails      = 10
	iotMaxDetailValue  = 1024
	iotExecutionNumber = 1 // one execution per job and thing: retries are not simulated
	// Simulator choices that bound the team's database, not AWS quotas.
	iotMaxExecutions  = 10000    // job executions per Region
	iotMaxStoredBytes = 32 << 20 // job documents, targets and texts per Region
	iotPageSize       = 100      // list page when maxResults is absent
)

func (e *Engine) initIoTJobs() error {
	_, err := e.store.db.Exec(iotJobsSchema)
	return err
}

// iotLive is true when the execution's thing row still exists.
const iotLive = `EXISTS (SELECT 1 FROM aws_catalog_resources r WHERE r.service='iot' AND r.region=x.region AND r.kind='thing' AND r.parent='' AND r.id=x.thing_id)`

// iotEffective is an execution's status as read: a pending execution whose
// thing was deleted is REMOVED.
const iotEffective = `CASE WHEN x.status IN ('QUEUED','IN_PROGRESS') AND NOT ` + iotLive + ` THEN 'REMOVED' ELSE x.status END`

// iotJobEffective is a job's status as read: a job that was not canceled is
// COMPLETED once none of its executions is pending (targetSelection SNAPSHOT).
const iotJobEffective = `CASE WHEN j.status='CANCELED' THEN 'CANCELED' WHEN EXISTS (SELECT 1 FROM aws_iot_job_executions x WHERE x.region=j.region AND x.job_id=j.job_id AND x.status IN ('QUEUED','IN_PROGRESS') AND ` + iotLive + `) THEN 'IN_PROGRESS' ELSE 'COMPLETED' END`

func iotARN(q *request, kind, name string) string {
	return "arn:aws:iot:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + name
}

func iotTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

func (q *request) iotOutput(out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("cannot encode AWS IoT output")
	}
	return raw.(map[string]any), nil
}

func iotNotFound(message string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: message}
}

func iotRequest(format string, args ...any) error {
	return Failure("InvalidRequestException", fmt.Sprintf(format, args...))
}

// iotText refuses control characters in a stored text member; job documents
// may hold tabs and line breaks.
func iotText(input map[string]any, member string, lines bool) error {
	text, _ := input[member].(string)
	for _, r := range text {
		if r < 0x20 && !(lines && (r == '\t' || r == '\n' || r == '\r')) || r == 0x7f {
			return iotRequest("%s must not contain control characters.", member)
		}
	}
	return nil
}

// iotRefuse refuses members whose behaviour the simulator does not apply.
func iotRefuse(input map[string]any, reasons map[string]string) error {
	for _, member := range sortedKeys(reasons) {
		if _, sent := input[member]; sent {
			return iotRequest("%s is not supported by the simulator: %s.", member, reasons[member])
		}
	}
	return nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// iotDetails validates a statusDetails map against the documented quotas;
// the model checks key patterns and lengths and the value pattern.
func iotDetails(input map[string]any) error {
	details, sent := input["statusDetails"].(map[string]any)
	if !sent {
		return nil
	}
	if len(details) > iotMaxDetails {
		return iotRequest("statusDetails holds at most %d name/value pairs.", iotMaxDetails)
	}
	for key, value := range details {
		if text, _ := value.(string); len([]rune(text)) > iotMaxDetailValue {
			return iotRequest("The statusDetails value of %s exceeds %d characters.", key, iotMaxDetailValue)
		}
	}
	return nil
}

// iotTarget splits a job target ARN of this partition into its kind and name.
func iotTarget(arn string) (region, account, kind, name string, ok bool) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[1] != "aws" || parts[2] != "iot" {
		return "", "", "", "", false
	}
	kind, name, ok = strings.Cut(parts[5], "/")
	if !ok || (kind != "thing" && kind != "thinggroup") || name == "" || len(name) > 128 {
		return "", "", "", "", false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == ':' || r == '_' || r == '-') {
			return "", "", "", "", false
		}
	}
	return parts[3], parts[4], kind, name, true
}

// ---- Thing group membership ----

// iotMemberRefs reads the thing and thing group a membership request names:
// by name or by ARN, and when both are sent the ARN must be the named one.
func iotMemberRefs(q *request) (thingARN, groupARN string, err error) {
	ref := func(nameMember, arnMember, kind, label string) (string, error) {
		name, named := q.input[nameMember].(string)
		arn, arned := q.input[arnMember].(string)
		switch {
		case named && arned && arn != iotARN(q, kind, name):
			return "", iotRequest("%s and %s name different %ss.", nameMember, arnMember, label)
		case named:
			return iotARN(q, kind, name), nil
		case arned:
			return arn, nil
		}
		return "", iotRequest("Specify %s or %s.", nameMember, arnMember)
	}
	if thingARN, err = ref("thingName", "thingArn", "thing", "thing"); err != nil {
		return "", "", err
	}
	groupARN, err = ref("thingGroupName", "thingGroupArn", "thinggroup", "thing group")
	return thingARN, groupARN, err
}

// iotRow resolves an ARN of this Region and account to its registry row.
func iotRow(q *request, tx querier, arn, kind string) (row, error) {
	region, account, arnKind, name, ok := iotTarget(arn)
	label := map[string]string{"thing": "Thing", "thingGroup": "Thing group"}[kind]
	if !ok || region != q.region || account != q.e.cfg.Account || arnKind != strings.ToLower(kind) {
		return row{}, iotNotFound(label + " " + arn + " does not exist.")
	}
	r, err := findBy(tx, "iot", q.region, kind, "", name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, iotNotFound(label + " " + name + " does not exist.")
	}
	return r, err
}

func iotGroupChange(q *request) (map[string]any, error) {
	thingARN, groupARN, err := iotMemberRefs(q)
	if err != nil {
		return nil, err
	}
	for _, arn := range []string{thingARN, groupARN} {
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
	}
	add := q.op.Name == "AddThingToThingGroup"
	err = q.commit(func(tx *sql.Tx) error {
		thing, err := iotRow(q, tx, thingARN, "thing")
		if err != nil {
			return err
		}
		group, err := iotRow(q, tx, groupARN, "thingGroup")
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, `DELETE FROM aws_iot_group_members WHERE region=? AND (
			NOT EXISTS (SELECT 1 FROM aws_catalog_resources r WHERE r.service='iot' AND r.region=aws_iot_group_members.region AND r.kind='thing' AND r.parent='' AND r.id=thing_id) OR
			NOT EXISTS (SELECT 1 FROM aws_catalog_resources r WHERE r.service='iot' AND r.region=aws_iot_group_members.region AND r.kind='thingGroup' AND r.parent='' AND r.id=group_id))`, q.region); err != nil {
			return err
		}
		if !add {
			_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_iot_group_members WHERE region=? AND group_id=? AND thing_id=?", q.region, group.ID, thing.ID)
			return err
		}
		var member, groups int
		if err := tx.QueryRowContext(q.ctx, "SELECT COUNT(*), COALESCE(SUM(group_id=?),0) FROM aws_iot_group_members WHERE region=? AND thing_id=?", group.ID, q.region, thing.ID).Scan(&groups, &member); err != nil {
			return err
		}
		if member > 0 {
			return nil
		}
		if groups >= iotMaxGroups {
			return iotRequest("A thing can be added to a maximum of %d thing groups; %s already belongs to %d.", iotMaxGroups, thing.Name, groups)
		}
		_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_iot_group_members(region, group_id, thing_id) VALUES(?,?,?)", q.region, group.ID, thing.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// iotPage reads maxResults and nextToken of a list request.
func iotPage(q *request, scope string) (limit int64, after int64, err error) {
	limit = iotPageSize
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = n
	}
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, q.principal+"\x00"+scope); !valid {
			return 0, 0, iotRequest("The nextToken was not issued for this request.")
		}
	}
	return limit, after, nil
}

func iotNext(q *request, scope string, out map[string]any, more bool, last int64) {
	if more {
		out["nextToken"] = pageToken(q.op.Name, q.region, q.principal+"\x00"+scope, last)
	}
}

func iotGroupList(q *request) (map[string]any, error) {
	var arn, kind string
	if q.op.Name == "ListThingsInThingGroup" {
		arn, kind = iotARN(q, "thinggroup", dataText(q.input["thingGroupName"])), "thingGroup"
	} else {
		arn, kind = iotARN(q, "thing", dataText(q.input["thingName"])), "thing"
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	scope := fingerprint(q.input, "nextToken", "maxResults")
	limit, after, err := iotPage(q, scope)
	if err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	subject, err := iotRow(q, tx, arn, kind)
	if err != nil {
		return nil, err
	}
	// The other side of the membership, live rows only, in the order added.
	query := `SELECT m.rowid, r.name, r.arn FROM aws_iot_group_members m JOIN aws_catalog_resources r
		ON r.service='iot' AND r.region=m.region AND r.parent='' AND r.kind=? AND r.id=m.%s
		WHERE m.region=? AND m.%s=? AND m.rowid>? ORDER BY m.rowid LIMIT ?`
	other, column, key := "thing", "thing_id", "group_id"
	if kind == "thing" {
		other, column, key = "thingGroup", "group_id", "thing_id"
	}
	rows, err := tx.QueryContext(q.ctx, fmt.Sprintf(query, column, key), other, q.region, subject.ID, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	var last int64
	more := false
	for rows.Next() {
		var seq int64
		var name, arn string
		if err := rows.Scan(&seq, &name, &arn); err != nil {
			return nil, err
		}
		if int64(len(items)) == limit {
			more = true
			break
		}
		if kind == "thing" {
			items = append(items, map[string]any{"groupName": name, "groupArn": arn})
		} else {
			items = append(items, name)
		}
		last = seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"things": items}
	if kind == "thing" {
		out = map[string]any{"thingGroups": items}
	}
	iotNext(q, scope, out, more, last)
	return q.iotOutput(out)
}

// ---- Jobs ----

var iotJobUnsupported = map[string]string{
	"documentSource":             "job documents are not read from Amazon S3; send document",
	"presignedUrlConfig":         "no pre-signed Amazon S3 URL is generated",
	"jobExecutionsRolloutConfig": "every execution is created when the job is created",
	"abortConfig":                "jobs are never aborted automatically",
	"timeoutConfig":              "execution timers are not simulated",
	"namespaceId":                "no MQTT notification is sent",
	"jobTemplateArn":             "job templates are not implemented",
	"jobExecutionsRetryConfig":   "executions are not retried",
	"documentParameters":         "managed job templates are not implemented",
	"schedulingConfig":           "scheduled jobs are not simulated",
	"destinationPackageVersions": "software package catalog versions are not implemented",
	"tags":                       "jobs cannot be tagged in the simulator",
}

// iotCheckCreateJob validates CreateJob before authorization.
func iotCheckCreateJob(input map[string]any) error {
	if err := iotRefuse(input, iotJobUnsupported); err != nil {
		return err
	}
	if selection, _ := input["targetSelection"].(string); selection == "CONTINUOUS" {
		return iotRequest("targetSelection CONTINUOUS is not supported by the simulator: only SNAPSHOT jobs, whose targets are resolved when the job is created, are simulated.")
	}
	if _, sent := input["document"].(string); !sent {
		return iotRequest("document is required: the simulator does not read job documents from documentSource.")
	}
	// description, comment and reasonCode have model patterns that exclude
	// control characters; the document has none.
	if err := iotText(input, "document", true); err != nil {
		return err
	}
	targets, _ := input["targets"].([]any)
	if len(targets) > iotMaxTargets {
		return Failure("LimitExceededException", fmt.Sprintf("A job has at most %d targets.", iotMaxTargets))
	}
	for _, target := range targets {
		if _, _, _, _, ok := iotTarget(dataText(target)); !ok {
			return iotRequest("Each target must be the ARN of a thing or a thing group: %s.", dataText(target))
		}
	}
	return nil
}

// iotJobRow is one stored job with its derived status.
type iotJobRow struct {
	id, status, document             string
	targets                          []string
	description, reasonCode, comment sql.NullString
	forceCanceled                    bool
	created, updated                 int64
	completed                        sql.NullInt64
	seq                              int64
	counts                           map[string]int64
}

const iotJobColumns = `j.rowid, j.job_id, ` + iotJobEffective + `, j.force_canceled, j.targets, j.document, j.description, j.reason_code, j.comment, j.created_ms, j.updated_ms,
	(SELECT MAX(x.updated_ms) FROM aws_iot_job_executions x WHERE x.region=j.region AND x.job_id=j.job_id)`

func iotScanJob(s scanner) (iotJobRow, error) {
	var j iotJobRow
	var targets string
	var force int
	var latest sql.NullInt64
	err := s.Scan(&j.seq, &j.id, &j.status, &force, &targets, &j.document, &j.description, &j.reasonCode, &j.comment, &j.created, &j.updated, &latest)
	if err != nil {
		return j, err
	}
	j.forceCanceled = force == 1
	if err := json.Unmarshal([]byte(targets), &j.targets); err != nil {
		return j, err
	}
	if j.status == "COMPLETED" {
		j.completed = sql.NullInt64{Int64: max(latest.Int64, j.created), Valid: true}
	}
	return j, nil
}

func iotLoadJob(q *request, tx querier, id string) (iotJobRow, error) {
	j, err := iotScanJob(tx.QueryRow("SELECT "+iotJobColumns+" FROM aws_iot_jobs j WHERE j.region=? AND j.job_id=?", q.region, id))
	if errors.Is(err, sql.ErrNoRows) {
		return j, iotNotFound("Job " + id + " does not exist.")
	}
	if err != nil {
		return j, err
	}
	j.counts = map[string]int64{}
	rows, err := tx.Query("SELECT "+iotEffective+", COUNT(*) FROM aws_iot_job_executions x WHERE x.region=? AND x.job_id=? GROUP BY 1", q.region, id)
	if err != nil {
		return j, err
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n int64
		if err := rows.Scan(&status, &n); err != nil {
			return j, err
		}
		j.counts[status] = n
	}
	return j, rows.Err()
}

func iotCreateJob(q *request) (map[string]any, error) {
	id := dataText(q.input["jobId"])
	if err := q.authorize(iotARN(q, "job", id)); err != nil {
		return nil, err
	}
	var targets []string
	seen := map[string]bool{}
	for _, target := range q.input["targets"].([]any) {
		arn := dataText(target)
		if !seen[arn] {
			seen[arn] = true
			targets = append(targets, arn)
		}
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
	}
	document := dataText(q.input["document"])
	description, described := q.input["description"].(string)
	now := q.now().UnixMilli()
	err := q.commit(func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(q.ctx, "SELECT COUNT(*) FROM aws_iot_jobs WHERE region=? AND job_id=?", q.region, id).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			return &fault{kind: "conflict", code: "ResourceAlreadyExistsException", message: "Job " + id + " already exists."}
		}
		things := map[string]string{} // name -> row id
		var order []string
		addThing := func(name, rowID string) {
			if _, ok := things[name]; !ok {
				things[name] = rowID
				order = append(order, name)
			}
		}
		for _, arn := range targets {
			_, _, kind, _, _ := iotTarget(arn)
			if kind == "thing" {
				thing, err := iotRow(q, tx, arn, "thing")
				if err != nil {
					return err
				}
				addThing(thing.Name, thing.ID)
				continue
			}
			group, err := iotRow(q, tx, arn, "thingGroup")
			if err != nil {
				return err
			}
			rows, err := tx.QueryContext(q.ctx, `SELECT r.name, r.id FROM aws_iot_group_members m JOIN aws_catalog_resources r
				ON r.service='iot' AND r.region=m.region AND r.kind='thing' AND r.parent='' AND r.id=m.thing_id
				WHERE m.region=? AND m.group_id=? ORDER BY m.rowid`, q.region, group.ID)
			if err != nil {
				return err
			}
			for rows.Next() {
				var name, rowID string
				if err := rows.Scan(&name, &rowID); err != nil {
					rows.Close()
					return err
				}
				addThing(name, rowID)
			}
			if err := rows.Close(); err != nil {
				return err
			}
		}
		targetsJSON, _ := json.Marshal(targets) // strings always encode
		var jobs, executions, stored int64
		if err := tx.QueryRowContext(q.ctx, `SELECT (SELECT COUNT(*) FROM aws_iot_jobs WHERE region=?), (SELECT COUNT(*) FROM aws_iot_job_executions WHERE region=?),
			(SELECT COALESCE(SUM(length(CAST(job_id AS BLOB)) + length(CAST(targets AS BLOB)) + length(CAST(document AS BLOB)) + COALESCE(length(CAST(description AS BLOB)),0)
				+ COALESCE(length(CAST(reason_code AS BLOB)),0) + COALESCE(length(CAST(comment AS BLOB)),0)),0) FROM aws_iot_jobs WHERE region=?)`,
			q.region, q.region, q.region).Scan(&jobs, &executions, &stored); err != nil {
			return err
		}
		switch {
		case jobs >= iotMaxJobs:
			return Failure("LimitExceededException", fmt.Sprintf("A Region holds at most %d jobs.", iotMaxJobs))
		case executions+int64(len(order)) > iotMaxExecutions:
			return Failure("LimitExceededException", fmt.Sprintf("The simulator keeps at most %d job executions per Region.", iotMaxExecutions))
		case stored+int64(len(id)+len(targetsJSON)+len(document)+len(description)) > iotMaxStoredBytes:
			return Failure("LimitExceededException", fmt.Sprintf("The simulator keeps at most %d bytes of job documents, targets and descriptions per Region.", iotMaxStoredBytes))
		}
		var desc any
		if described {
			desc = description
		}
		if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_iot_jobs(region, job_id, status, force_canceled, targets, document, description, created_ms, updated_ms) VALUES(?,?,'IN_PROGRESS',0,?,?,?,?,?)",
			q.region, id, string(targetsJSON), document, desc, now, now); err != nil {
			return err
		}
		for _, name := range order {
			if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_iot_job_executions(region, job_id, thing_name, thing_id, status, force_canceled, queued_ms, updated_ms, version) VALUES(?,?,?,?,'QUEUED',0,?,?,1)",
				q.region, id, name, things[name], now, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"jobArn": iotARN(q, "job", id), "jobId": id}
	if described {
		out["description"] = description
	}
	return q.iotOutput(out)
}

func iotJobDocument(q *request, j iotJobRow) map[string]any {
	job := map[string]any{"jobArn": iotARN(q, "job", j.id), "jobId": j.id, "targetSelection": "SNAPSHOT", "status": j.status,
		"targets": toAny(j.targets), "createdAt": iotTime(j.created), "lastUpdatedAt": iotTime(j.updated), "isConcurrent": false,
		"jobProcessDetails": map[string]any{
			"numberOfCanceledThings": j.counts["CANCELED"], "numberOfSucceededThings": j.counts["SUCCEEDED"], "numberOfFailedThings": j.counts["FAILED"],
			"numberOfRejectedThings": j.counts["REJECTED"], "numberOfQueuedThings": j.counts["QUEUED"], "numberOfInProgressThings": j.counts["IN_PROGRESS"],
			"numberOfRemovedThings": j.counts["REMOVED"], "numberOfTimedOutThings": j.counts["TIMED_OUT"]}}
	if j.status == "CANCELED" {
		job["forceCanceled"] = j.forceCanceled
	}
	if j.completed.Valid {
		job["completedAt"] = iotTime(j.completed.Int64)
	}
	for member, value := range map[string]sql.NullString{"description": j.description, "reasonCode": j.reasonCode, "comment": j.comment} {
		if value.Valid {
			job[member] = value.String
		}
	}
	return job
}

func toAny(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

func iotDescribeJob(q *request) (map[string]any, error) {
	id := dataText(q.input["jobId"])
	if err := q.authorize(iotARN(q, "job", id)); err != nil {
		return nil, err
	}
	j, err := iotLoadJob(q, q.e.store.db, id)
	if err != nil {
		return nil, err
	}
	if q.op.Name == "GetJobDocument" {
		return q.iotOutput(map[string]any{"document": j.document})
	}
	return q.iotOutput(map[string]any{"job": iotJobDocument(q, j)})
}

func iotListJobs(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if _, sent := q.input["namespaceId"]; sent {
		return nil, iotRequest("namespaceId is not supported by the simulator: no job has a namespace.")
	}
	scope := fingerprint(q.input, "nextToken", "maxResults")
	limit, after, err := iotPage(q, scope)
	if err != nil {
		return nil, err
	}
	where := "j.region=? AND j.rowid>?"
	args := []any{q.region, after}
	if status, ok := q.input["status"].(string); ok {
		where += " AND " + iotJobEffective + "=?"
		args = append(args, status)
	}
	if selection, ok := q.input["targetSelection"].(string); ok && selection != "SNAPSHOT" {
		where += " AND 0"
	}
	group, named := q.input["thingGroupName"].(string)
	if groupID, ok := q.input["thingGroupId"].(string); ok {
		// A group id names the live group with that id; the job lists it by ARN.
		var name string
		err := q.e.store.db.QueryRowContext(q.ctx, "SELECT name FROM aws_catalog_resources WHERE service='iot' AND region=? AND kind='thingGroup' AND parent='' AND id=?", q.region, groupID).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			where += " AND 0"
		} else if err != nil {
			return nil, err
		} else if named && name != group {
			where += " AND 0"
		} else {
			group, named = name, true
		}
	}
	if named {
		where += " AND EXISTS (SELECT 1 FROM json_each(j.targets) t WHERE t.value=?)"
		args = append(args, iotARN(q, "thinggroup", group))
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+iotJobColumns+" FROM aws_iot_jobs j WHERE "+where+" ORDER BY j.rowid LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	var last int64
	more := false
	for rows.Next() {
		j, err := iotScanJob(rows)
		if err != nil {
			return nil, err
		}
		if int64(len(items)) == limit {
			more = true
			break
		}
		item := map[string]any{"jobArn": iotARN(q, "job", j.id), "jobId": j.id, "targetSelection": "SNAPSHOT", "status": j.status,
			"createdAt": iotTime(j.created), "lastUpdatedAt": iotTime(j.updated), "isConcurrent": false}
		if j.completed.Valid {
			item["completedAt"] = iotTime(j.completed.Int64)
		}
		items = append(items, item)
		last = j.seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"jobs": items}
	iotNext(q, scope, out, more, last)
	return q.iotOutput(out)
}

// iotCheckUpdateJob refuses the job configurations the simulator does not apply.
func iotCheckUpdateJob(input map[string]any) error {
	if err := iotRefuse(input, map[string]string{
		"presignedUrlConfig": iotJobUnsupported["presignedUrlConfig"], "jobExecutionsRolloutConfig": iotJobUnsupported["jobExecutionsRolloutConfig"],
		"abortConfig": iotJobUnsupported["abortConfig"], "timeoutConfig": iotJobUnsupported["timeoutConfig"],
		"namespaceId": iotJobUnsupported["namespaceId"], "jobExecutionsRetryConfig": iotJobUnsupported["jobExecutionsRetryConfig"],
	}); err != nil {
		return err
	}
	return nil
}

// iotCheckJobState refuses namespaces on the job state operations and
// validates the statusDetails of CancelJobExecution.
func iotCheckJobState(input map[string]any) error {
	if _, sent := input["namespaceId"]; sent {
		return iotRequest("namespaceId is not supported by the simulator: no job has a namespace.")
	}
	return iotDetails(input)
}

func iotJobChange(q *request) (map[string]any, error) {
	id := dataText(q.input["jobId"])
	if err := q.authorize(iotARN(q, "job", id)); err != nil {
		return nil, err
	}
	force, _ := q.input["force"].(bool)
	now := q.now().UnixMilli()
	var description sql.NullString
	err := q.commit(func(tx *sql.Tx) error {
		j, err := iotLoadJob(q, tx, id)
		if err != nil {
			return err
		}
		description = j.description
		switch q.op.Name {
		case "UpdateJob":
			if text, ok := q.input["description"].(string); ok {
				description = sql.NullString{String: text, Valid: true}
				_, err := tx.ExecContext(q.ctx, "UPDATE aws_iot_jobs SET description=?, updated_ms=? WHERE region=? AND job_id=?", text, now, q.region, id)
				return err
			}
			return nil
		case "DeleteJob":
			if j.status == "IN_PROGRESS" && !force {
				return Failure("InvalidStateTransitionException", "Job "+id+" is IN_PROGRESS; delete it with force or after it is COMPLETED or CANCELED.")
			}
			_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_iot_jobs WHERE region=? AND job_id=?", q.region, id)
			return err
		}
		if j.status != "IN_PROGRESS" {
			return iotRequest("Job %s is %s; only an IN_PROGRESS job can be canceled.", id, j.status)
		}
		var reason, comment any
		if text, ok := q.input["reasonCode"].(string); ok {
			reason = text
		}
		if text, ok := q.input["comment"].(string); ok {
			comment = text
		}
		if _, err := tx.ExecContext(q.ctx, "UPDATE aws_iot_jobs SET status='CANCELED', force_canceled=?, reason_code=?, comment=?, updated_ms=? WHERE region=? AND job_id=?",
			boolInt(force), reason, comment, now, q.region, id); err != nil {
			return err
		}
		statuses := "('QUEUED')"
		if force {
			statuses = "('QUEUED','IN_PROGRESS')"
		}
		_, err = tx.ExecContext(q.ctx, `UPDATE aws_iot_job_executions AS x SET force_canceled=?, status='CANCELED', version=version+1, updated_ms=?
			WHERE region=? AND job_id=? AND status IN `+statuses+` AND `+iotLive, boolInt(force), now, q.region, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	if q.op.Name == "DeleteJob" || q.op.Name == "UpdateJob" {
		return map[string]any{}, nil
	}
	out := map[string]any{"jobArn": iotARN(q, "job", id), "jobId": id}
	if description.Valid {
		out["description"] = description.String
	}
	return q.iotOutput(out)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---- Job executions ----

// iotExecution is one stored execution with its derived status.
type iotExecution struct {
	jobID, thingName, thingID, status string
	forceCanceled                     bool
	details                           map[string]any
	queued, updated                   int64
	started                           sql.NullInt64
	version, seq                      int64
}

const iotExecutionColumns = `x.rowid, x.job_id, x.thing_name, x.thing_id, ` + iotEffective + `, x.force_canceled, x.details, x.queued_ms, x.started_ms, x.updated_ms, x.version`

func iotScanExecution(s scanner) (iotExecution, error) {
	var x iotExecution
	var force int
	var details sql.NullString
	err := s.Scan(&x.seq, &x.jobID, &x.thingName, &x.thingID, &x.status, &force, &details, &x.queued, &x.started, &x.updated, &x.version)
	if err != nil {
		return x, err
	}
	x.forceCanceled = force == 1
	if details.Valid {
		if err := json.Unmarshal([]byte(details.String), &x.details); err != nil {
			return x, err
		}
	}
	return x, nil
}

func iotTerminal(status string) bool { return status != "QUEUED" && status != "IN_PROGRESS" }

// iotSummary is the control-plane JobExecutionSummary of an execution.
func iotSummary(x iotExecution) map[string]any {
	out := map[string]any{"status": x.status, "queuedAt": iotTime(x.queued), "lastUpdatedAt": iotTime(x.updated), "executionNumber": int64(iotExecutionNumber)}
	if x.started.Valid {
		out["startedAt"] = iotTime(x.started.Int64)
	}
	return out
}

// iotExecutionNumber refuses any execution number but the one an execution has.
func iotCheckExecutionNumber(q *request, jobID, thing string) error {
	if n, sent := q.input["executionNumber"].(int64); sent && n != iotExecutionNumber {
		return iotNotFound(fmt.Sprintf("Job execution %d of job %s on thing %s does not exist.", n, jobID, thing))
	}
	return nil
}

func iotLoadExecution(q *request, tx querier, jobID, thing string) (iotExecution, error) {
	x, err := iotScanExecution(tx.QueryRow("SELECT "+iotExecutionColumns+" FROM aws_iot_job_executions x WHERE x.region=? AND x.job_id=? AND x.thing_name=?", q.region, jobID, thing))
	if errors.Is(err, sql.ErrNoRows) {
		return x, iotNotFound("Job " + jobID + " has no execution on thing " + thing + ".")
	}
	return x, err
}

func iotDescribeExecution(q *request) (map[string]any, error) {
	jobID, thing := dataText(q.input["jobId"]), dataText(q.input["thingName"])
	for _, arn := range []string{iotARN(q, "job", jobID), iotARN(q, "thing", thing)} {
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
	}
	if err := iotCheckExecutionNumber(q, jobID, thing); err != nil {
		return nil, err
	}
	x, err := iotLoadExecution(q, q.e.store.db, jobID, thing)
	if err != nil {
		return nil, err
	}
	execution := map[string]any{"jobId": x.jobID, "status": x.status, "thingArn": iotARN(q, "thing", x.thingName), "queuedAt": iotTime(x.queued),
		"lastUpdatedAt": iotTime(x.updated), "executionNumber": int64(iotExecutionNumber), "versionNumber": x.version}
	if x.status == "CANCELED" {
		execution["forceCanceled"] = x.forceCanceled
	}
	if x.started.Valid {
		execution["startedAt"] = iotTime(x.started.Int64)
	}
	if x.details != nil {
		execution["statusDetails"] = map[string]any{"detailsMap": x.details}
	}
	return q.iotOutput(map[string]any{"execution": execution})
}

func iotListExecutions(q *request) (map[string]any, error) {
	forJob := q.op.Name == "ListJobExecutionsForJob"
	var arn, key, value string
	if forJob {
		value = dataText(q.input["jobId"])
		arn, key = iotARN(q, "job", value), "job_id"
	} else {
		value = dataText(q.input["thingName"])
		arn, key = iotARN(q, "thing", value), "thing_name"
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if _, sent := q.input["namespaceId"]; sent {
		return nil, iotRequest("namespaceId is not supported by the simulator: no job has a namespace.")
	}
	scope := fingerprint(q.input, "nextToken", "maxResults")
	limit, after, err := iotPage(q, scope)
	if err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if forJob {
		var n int
		if err := tx.QueryRowContext(q.ctx, "SELECT COUNT(*) FROM aws_iot_jobs WHERE region=? AND job_id=?", q.region, value).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, iotNotFound("Job " + value + " does not exist.")
		}
	}
	where := "x.region=? AND x." + key + "=? AND x.rowid>?"
	args := []any{q.region, value, after}
	if status, ok := q.input["status"].(string); ok {
		where += " AND " + iotEffective + "=?"
		args = append(args, status)
	}
	if job, ok := q.input["jobId"].(string); ok && !forJob {
		where += " AND x.job_id=?"
		args = append(args, job)
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT "+iotExecutionColumns+" FROM aws_iot_job_executions x WHERE "+where+" ORDER BY x.rowid LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	var last int64
	more := false
	for rows.Next() {
		x, err := iotScanExecution(rows)
		if err != nil {
			return nil, err
		}
		if int64(len(items)) == limit {
			more = true
			break
		}
		if forJob {
			items = append(items, map[string]any{"thingArn": iotARN(q, "thing", x.thingName), "jobExecutionSummary": iotSummary(x)})
		} else {
			items = append(items, map[string]any{"jobId": x.jobID, "jobExecutionSummary": iotSummary(x)})
		}
		last = x.seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"executionSummaries": items}
	iotNext(q, scope, out, more, last)
	return q.iotOutput(out)
}

func iotExecutionChange(q *request) (map[string]any, error) {
	jobID, thing := dataText(q.input["jobId"]), dataText(q.input["thingName"])
	for _, arn := range []string{iotARN(q, "job", jobID), iotARN(q, "thing", thing)} {
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
	}
	if err := iotCheckExecutionNumber(q, jobID, thing); err != nil {
		return nil, err
	}
	force, _ := q.input["force"].(bool)
	now := q.now().UnixMilli()
	err := q.commit(func(tx *sql.Tx) error {
		x, err := iotLoadExecution(q, tx, jobID, thing)
		if err != nil {
			return err
		}
		if q.op.Name == "DeleteJobExecution" {
			if x.status == "IN_PROGRESS" && !force {
				return Failure("InvalidStateTransitionException", "The job execution is IN_PROGRESS; delete it with force.")
			}
			_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_iot_job_executions WHERE region=? AND job_id=? AND thing_name=?", q.region, jobID, thing)
			return err
		}
		if expected, sent := q.input["expectedVersion"].(int64); sent && expected != x.version {
			return Failure("VersionConflictException", fmt.Sprintf("The job execution is at version %d, not %d.", x.version, expected))
		}
		switch {
		case iotTerminal(x.status):
			return Failure("InvalidStateTransitionException", "The job execution is "+x.status+" and cannot be canceled.")
		case x.status == "IN_PROGRESS" && !force:
			return Failure("InvalidStateTransitionException", "The job execution is IN_PROGRESS; cancel it with force.")
		}
		details := x.details
		if given, ok := q.input["statusDetails"].(map[string]any); ok {
			details = given
		}
		return iotSaveExecution(q, tx, x, "CANCELED", force, details, x.started, now)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// iotSaveExecution writes a new state of x and increments its version. The
// update matches the version read, so a concurrent change answers a conflict.
func iotSaveExecution(q *request, tx *sql.Tx, x iotExecution, status string, force bool, details map[string]any, started sql.NullInt64, now int64) error {
	var detailsJSON any
	if details != nil {
		data, _ := json.Marshal(details) // decoded strings always encode
		detailsJSON = string(data)
	}
	var startedValue any
	if started.Valid {
		startedValue = started.Int64
	}
	return exactlyOne(tx.ExecContext(q.ctx, `UPDATE aws_iot_job_executions SET status=?, force_canceled=?, details=?, started_ms=?, updated_ms=?, version=version+1
		WHERE region=? AND job_id=? AND thing_name=? AND version=?`, status, boolInt(force), detailsJSON, startedValue, now, q.region, x.jobID, x.thingName, x.version))
}

// ---- Jobs data plane (iot-jobs-data) ----

// iotCheckDevice refuses step timers, whose expiry the simulator does not apply.
func iotCheckDevice(input map[string]any) error {
	if _, sent := input["stepTimeoutInMinutes"]; sent {
		return iotRequest("stepTimeoutInMinutes is not supported by the simulator: execution timers are not simulated.")
	}
	return iotDetails(input)
}

// iotDeviceThing authorizes a data-plane request on the thing and returns
// the thing's live row inside tx.
func iotDeviceThing(q *request, tx querier, thing string) (row, error) {
	return iotRow(q, tx, iotARN(q, "thing", thing), "thing")
}

// iotPending reads the pending executions of a live thing: IN_PROGRESS
// before QUEUED, each in the order created.
func iotPending(q *request, tx querier, thingID string) ([]iotExecution, error) {
	rows, err := tx.Query("SELECT "+iotExecutionColumns+" FROM aws_iot_job_executions x WHERE x.region=? AND x.thing_id=? AND x.status IN ('IN_PROGRESS','QUEUED') ORDER BY x.status='QUEUED', x.queued_ms, x.rowid", q.region, thingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []iotExecution
	for rows.Next() {
		x, err := iotScanExecution(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// iotDeviceExecution is the data-plane JobExecution, whose times are whole
// epoch seconds (type long in the model).
func iotDeviceExecution(x iotExecution, document *string) map[string]any {
	out := map[string]any{"jobId": x.jobID, "thingName": x.thingName, "status": x.status, "queuedAt": x.queued / 1000, "lastUpdatedAt": x.updated / 1000,
		"versionNumber": x.version, "executionNumber": int64(iotExecutionNumber)}
	if x.started.Valid {
		out["startedAt"] = x.started.Int64 / 1000
	}
	if x.details != nil {
		out["statusDetails"] = x.details
	}
	if document != nil {
		out["jobDocument"] = *document
	}
	return out
}

func iotDocument(q *request, tx querier, jobID string) (string, error) {
	var document string
	err := tx.QueryRow("SELECT document FROM aws_iot_jobs WHERE region=? AND job_id=?", q.region, jobID).Scan(&document)
	return document, err
}

func iotDevice(q *request) (map[string]any, error) {
	thing := dataText(q.input["thingName"])
	if err := q.authorize(iotARN(q, "thing", thing)); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	var out map[string]any
	read := func(tx querier) error {
		live, err := iotDeviceThing(q, tx, thing)
		if err != nil {
			return err
		}
		pending, err := iotPending(q, tx, live.ID)
		if err != nil {
			return err
		}
		switch q.op.Name {
		case "GetPendingJobExecutions":
			inProgress, queued := []any{}, []any{}
			for _, x := range pending {
				summary := map[string]any{"jobId": x.jobID, "queuedAt": x.queued / 1000, "lastUpdatedAt": x.updated / 1000, "versionNumber": x.version, "executionNumber": int64(iotExecutionNumber)}
				if x.started.Valid {
					summary["startedAt"] = x.started.Int64 / 1000
				}
				if x.status == "IN_PROGRESS" {
					inProgress = append(inProgress, summary)
				} else {
					queued = append(queued, summary)
				}
			}
			out = map[string]any{"inProgressJobs": inProgress, "queuedJobs": queued}
			return nil
		case "StartNextPendingJobExecution":
			out = map[string]any{}
			if len(pending) == 0 {
				return nil // "If no job executions are pending, the response doesn't include the execution field."
			}
			x := pending[0]
			if x.status == "QUEUED" {
				details := x.details
				if given, ok := q.input["statusDetails"].(map[string]any); ok {
					details = given
				}
				if err := iotSaveExecution(q, tx.(*sql.Tx), x, "IN_PROGRESS", false, details, sql.NullInt64{Int64: now, Valid: true}, now); err != nil {
					return err
				}
				x.status, x.details, x.started, x.updated, x.version = "IN_PROGRESS", details, sql.NullInt64{Int64: now, Valid: true}, now, x.version+1
			}
			document, err := iotDocument(q, tx, x.jobID)
			if err != nil {
				return err
			}
			out["execution"] = iotDeviceExecution(x, &document)
			return nil
		}
		// DescribeJobExecution
		jobID := dataText(q.input["jobId"])
		var x iotExecution
		if jobID == "$next" {
			out = map[string]any{}
			if len(pending) == 0 {
				return nil
			}
			x = pending[0]
		} else {
			if x, err = iotLoadExecution(q, tx, jobID, thing); err != nil {
				return err
			}
			if x.thingID != live.ID {
				return iotNotFound("Job " + jobID + " has no execution on thing " + thing + ".")
			}
		}
		if err := iotCheckExecutionNumber(q, x.jobID, thing); err != nil {
			return err
		}
		var document *string
		if include, sent := q.input["includeJobDocument"].(bool); !sent || include {
			text, err := iotDocument(q, tx, x.jobID)
			if err != nil {
				return err
			}
			document = &text
		}
		out = map[string]any{"execution": iotDeviceExecution(x, document)}
		return nil
	}
	var err error
	if q.op.Name == "StartNextPendingJobExecution" {
		err = q.commit(func(tx *sql.Tx) error { return read(tx) })
	} else {
		var tx *sql.Tx
		if tx, err = q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true}); err != nil {
			return nil, err
		}
		defer tx.Rollback()
		err = read(tx)
	}
	if err != nil {
		return nil, err
	}
	return q.iotOutput(out)
}

// iotDeviceStatuses are the execution states a device sets ("Job execution
// states": initiated by device) and the documented states each may follow.
var iotDeviceStatuses = map[string][]string{
	"IN_PROGRESS": {"QUEUED", "IN_PROGRESS"},
	"SUCCEEDED":   {"IN_PROGRESS"},
	"FAILED":      {"IN_PROGRESS"},
	"REJECTED":    {"IN_PROGRESS"},
}

func iotCheckUpdateExecution(input map[string]any) error {
	if _, ok := iotDeviceStatuses[dataText(input["status"])]; !ok {
		return iotRequest("A device sets status IN_PROGRESS, SUCCEEDED, FAILED or REJECTED; %s is set only by AWS IoT Jobs.", dataText(input["status"]))
	}
	return iotCheckDevice(input)
}

func iotUpdateExecution(q *request) (map[string]any, error) {
	jobID, thing, status := dataText(q.input["jobId"]), dataText(q.input["thingName"]), dataText(q.input["status"])
	if err := q.authorize(iotARN(q, "thing", thing)); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	out := map[string]any{}
	err := q.commit(func(tx *sql.Tx) error {
		live, err := iotDeviceThing(q, tx, thing)
		if err != nil {
			return err
		}
		x, err := iotLoadExecution(q, tx, jobID, thing)
		if err != nil {
			return err
		}
		if x.thingID != live.ID {
			return iotNotFound("Job " + jobID + " has no execution on thing " + thing + ".")
		}
		if err := iotCheckExecutionNumber(q, jobID, thing); err != nil {
			return err
		}
		if expected, sent := q.input["expectedVersion"].(int64); sent && expected != x.version {
			return iotRequest("VersionMismatch: the job execution is at version %d, not %d.", x.version, expected)
		}
		allowed := false
		for _, from := range iotDeviceStatuses[status] {
			allowed = allowed || from == x.status
		}
		if !allowed {
			return Failure("InvalidStateTransitionException", fmt.Sprintf("The job execution cannot change from %s to %s.", x.status, status))
		}
		details := x.details
		if given, ok := q.input["statusDetails"].(map[string]any); ok {
			details = given
		}
		started := x.started
		if !started.Valid {
			started = sql.NullInt64{Int64: now, Valid: true}
		}
		if err := iotSaveExecution(q, tx, x, status, false, details, started, now); err != nil {
			return err
		}
		if include, _ := q.input["includeJobExecutionState"].(bool); include {
			state := map[string]any{"status": status, "versionNumber": x.version + 1}
			if details != nil {
				state["statusDetails"] = details
			}
			out["executionState"] = state
		}
		if include, _ := q.input["includeJobDocument"].(bool); include {
			document, err := iotDocument(q, tx, jobID)
			if err != nil {
				return err
			}
			out["jobDocument"] = document
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.iotOutput(out)
}

// iotJobsData is the device-side AWS IoT Jobs API. Its executions are the
// ones the iot model's CreateJob stores.
var iotJobsData = &Service{
	Model: "iot-jobs-data", Title: "AWS IoT Jobs data plane", IAMPrefix: "iotjobsdata", Issues: []int{155},
	Ops: []Op{
		{Name: "GetPendingJobExecutions", Kind: Native, Handle: iotDevice},
		{Name: "StartNextPendingJobExecution", Kind: Native, Handle: iotDevice, Check: iotCheckDevice},
		{Name: "DescribeJobExecution", Kind: Native, Handle: iotDevice},
		{Name: "UpdateJobExecution", Kind: Native, Handle: iotUpdateExecution, Check: iotCheckUpdateExecution},
	},
	Bounds: []string{
		"A device reads and moves the job executions that CreateJob of the iot model stored for its thing; the thing must exist in the Region, and an execution of a thing that was deleted and created again under the same name is not its execution. Each request is authorized as iotjobsdata:<operation> on the thing ARN; the iot:JobId condition key is not supplied to policies.",
		"GetPendingJobExecutions returns the IN_PROGRESS and QUEUED executions, each list in the order the executions were created. StartNextPendingJobExecution and DescribeJobExecution with jobId $next pick the first IN_PROGRESS execution, else the first QUEUED one, as the HTTPS device API page documents; StartNextPendingJobExecution moves a QUEUED execution to IN_PROGRESS with the statusDetails sent, leaves an IN_PROGRESS one unchanged, and returns no execution member when none is pending (DescribeJobExecution $next then also returns none, a simulator choice). Both return the job document; DescribeJobExecution omits it when includeJobDocument is false.",
		"UpdateJobExecution accepts the statuses the \"Job execution states\" table marks as set by a device: IN_PROGRESS from QUEUED or IN_PROGRESS, and SUCCEEDED, FAILED or REJECTED from IN_PROGRESS; QUEUED, TIMED_OUT, REMOVED and CANCELED answer InvalidRequestException, and any other change, including every change of a terminal execution, answers InvalidStateTransitionException. Each update replaces statusDetails when they are sent and increments versionNumber; an expectedVersion that is not the current version answers InvalidRequestException with a VersionMismatch message, because the API reference lists no error for it. executionNumber must be 1.",
		"stepTimeoutInMinutes is refused with InvalidRequestException because execution timers are not simulated, so no execution becomes TIMED_OUT and approximateSecondsBeforeTimedOut is never returned. TerminalStateException and CertificateValidationException are never returned. StartCommandExecution returns UnknownOperationException with HTTP 501.",
	},
}
