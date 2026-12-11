package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// The simulator's own timing on the engine clock; AWS documents none. A
	// deployment is Created for codeDeployStartMS, InProgress until
	// codeDeployRunMS after its creation, and Failed from then on.
	codeDeployStartMS = 2000
	codeDeployRunMS   = 10000
	// Documented quotas of the "CodeDeploy quotas" page of the user guide.
	codeDeployGroupConcurrency   = 1    // Concurrent deployments per deployment group
	codeDeployAccountConcurrency = 1300 // Concurrent deployments per account
	codeDeployBatch              = 25   // BatchGetDeployments: at most 25 deployment IDs
	// Simulator bounds on stored text; the official shapes state none.
	codeDeployDescriptionMax = 4096
	codeDeployS3BucketMax    = 63   // characters
	codeDeployS3KeyMax       = 1024 // characters of key, version and eTag
	codeDeployColumns        = "seq, id, group_arn, created_ms, stopped_ms, stop_rollback, document"
	codeDeployNoInstances    = "No instances were found for the deployment group: the simulator matches no Amazon EC2 or on-premises instance, so no revision was deployed."
	codeDeployNoRollback     = "The deployment cannot be rolled back: the deployment group has no previous successful deployment, because the simulator deploys to no instance. No rollback deployment was created."
)

// codeDeployID is the form of the deployment IDs the simulator issues: d-
// and the creation sequence as nine uppercase base-36 digits.
var codeDeployID = regexp.MustCompile(`^d-[A-Z0-9]{9}$`)

type codeDeployDeployment struct {
	Seq      int64
	ID       string
	GroupARN string
	Created  int64
	Stopped  sql.NullInt64
	// Rollback is the autoRollbackEnabled value of the StopDeployment call.
	Rollback sql.NullBool
	Document map[string]any
}

func codeDeployLoad(s scanner) (codeDeployDeployment, error) {
	var d codeDeployDeployment
	var document string
	if err := s.Scan(&d.Seq, &d.ID, &d.GroupARN, &d.Created, &d.Stopped, &d.Rollback, &document); err != nil {
		return d, err
	}
	decoder := json.NewDecoder(strings.NewReader(document))
	decoder.UseNumber()
	if err := decoder.Decode(&d.Document); err != nil || d.Document == nil {
		return d, errors.New("CodeDeploy deployment document is corrupt; preserved for explicit repair")
	}
	return d, nil
}

func codeDeployTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
}

// status evaluates the deployment on the engine clock: its status, and the
// start and completion times in milliseconds (zero while they have not come).
func (d codeDeployDeployment) status(now time.Time) (string, int64, int64) {
	start, end := d.Created+codeDeployStartMS, d.Created+codeDeployRunMS
	if d.Stopped.Valid {
		if d.Stopped.Int64 < start {
			start = 0
		}
		return "Stopped", start, d.Stopped.Int64
	}
	switch at := now.UnixMilli(); {
	case at < start:
		return "Created", 0, 0
	case at < end:
		return "InProgress", start, 0
	}
	return "Failed", start, end
}

// rollback reports whether the completed deployment asked for a rollback: a
// failure with the DEPLOYMENT_FAILURE event, or a stop with an explicit
// autoRollbackEnabled or, without one, the DEPLOYMENT_STOP_ON_REQUEST event.
func (d codeDeployDeployment) rollback(status string) bool {
	config, _ := d.Document["autoRollbackConfiguration"].(map[string]any)
	enabled, _ := config["enabled"].(bool)
	events, _ := config["events"].([]any)
	listed := func(event string) bool {
		for _, item := range events {
			if item == event {
				return enabled
			}
		}
		return false
	}
	switch status {
	case "Failed":
		return listed("DEPLOYMENT_FAILURE")
	case "Stopped":
		if d.Rollback.Valid {
			return d.Rollback.Bool
		}
		return listed("DEPLOYMENT_STOP_ON_REQUEST")
	}
	return false
}

// info is the DeploymentInfo of the deployment at the engine clock.
func (d codeDeployDeployment) info(now time.Time) map[string]any {
	info := map[string]any{}
	for key, value := range d.Document {
		info[key] = value
	}
	status, start, complete := d.status(now)
	info["deploymentId"], info["status"], info["createTime"] = d.ID, status, codeDeployTime(d.Created)
	info["creator"], info["computePlatform"] = "user", "Server"
	info["deploymentOverview"] = map[string]any{"Pending": 0, "InProgress": 0, "Succeeded": 0, "Failed": 0, "Skipped": 0, "Ready": 0}
	if start != 0 {
		info["startTime"] = codeDeployTime(start)
	}
	if complete != 0 {
		info["completeTime"] = codeDeployTime(complete)
	}
	if status == "Failed" {
		info["errorInformation"] = map[string]any{"code": "NO_INSTANCES", "message": codeDeployNoInstances}
	}
	if d.rollback(status) {
		info["rollbackInfo"] = map[string]any{"rollbackMessage": codeDeployNoRollback}
	}
	return info
}

// codeDeployRevision accepts an Amazon S3 revision location only. The object
// is never read: no instance exists that would download it.
func codeDeployRevision(value any) error {
	revision, ok := value.(map[string]any)
	if !ok {
		return Failure("RevisionRequiredException", "A revision is required.")
	}
	location, _ := revision["s3Location"].(map[string]any)
	if revision["revisionType"] != "S3" || len(revision) != 2 || location == nil {
		return Failure("InvalidRevisionException", "The simulator deploys only to the Server compute platform from Amazon S3: revisionType must be S3 with an s3Location and no other location. GitHub revisions need a GitHub connection, which the simulator does not have.")
	}
	bucket, key := dataText(location["bucket"]), dataText(location["key"])
	count := utf8.RuneCountInString
	if bucket == "" || count(bucket) > codeDeployS3BucketMax || key == "" || count(key) > codeDeployS3KeyMax ||
		count(dataText(location["version"])) > codeDeployS3KeyMax || count(dataText(location["eTag"])) > codeDeployS3KeyMax {
		return Failure("InvalidRevisionException", fmt.Sprintf("s3Location needs a bucket of 1 to %d characters and a key of 1 to %d characters; version and eTag hold at most %d characters.", codeDeployS3BucketMax, codeDeployS3KeyMax, codeDeployS3KeyMax))
	}
	return nil
}

// codeDeployCreateDeployment validates CreateDeployment before authorization.
func codeDeployCreateDeployment(input map[string]any) error {
	if _, ok := input["deploymentGroupName"]; !ok {
		return Failure("DeploymentGroupNameRequiredException", "deploymentGroupName is required.")
	}
	if err := codeDeployGroupNames(input); err != nil {
		return err
	}
	if err := codeDeployRevision(input["revision"]); err != nil {
		return err
	}
	if len(dataText(input["description"])) > codeDeployDescriptionMax {
		return Failure("DescriptionTooLongException", fmt.Sprintf("The simulator stores a description of at most %d bytes.", codeDeployDescriptionMax))
	}
	if _, ok := input["targetInstances"]; ok {
		return Failure("InvalidTargetInstancesException", "targetInstances names the replacement environment of a blue/green deployment, which the simulator does not run.")
	}
	if _, ok := input["overrideAlarmConfiguration"]; ok {
		return Failure("InvalidAlarmConfigException", "The simulator does not poll CloudWatch alarms during a deployment, so overrideAlarmConfiguration is not supported.")
	}
	return codeDeployRollbackConfig(input["autoRollbackConfiguration"])
}

func (q *request) codeDeployCreateDeployment() (map[string]any, error) {
	application, name := dataText(q.input["applicationName"]), dataText(q.input["deploymentGroupName"])
	arn := q.codeDeployARN("deploymentgroup", application+"/"+name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	// The deployment configuration is the request's or, without one, the
	// group's, so the group is read before the dependent actions are checked.
	group, err := codeDeployGroup(q.e.store.db, q.region, application, name)
	if err != nil {
		return nil, err
	}
	config, ok := q.input["deploymentConfigName"].(string)
	if !ok {
		config = dataText(group.Document["deploymentConfigName"])
	}
	if err := q.authorizeAction("codedeploy:GetDeploymentConfig", q.codeDeployARN("deploymentconfig", config)); err != nil {
		return nil, err
	}
	for _, action := range []string{"codedeploy:GetApplicationRevision", "codedeploy:RegisterApplicationRevision"} {
		if err := q.authorizeAction(action, q.codeDeployARN("application", application)); err != nil {
			return nil, err
		}
	}
	document := map[string]any{"deploymentConfigName": config, "ignoreApplicationStopFailures": false, "updateOutdatedInstancesOnly": false, "fileExistsBehavior": "DISALLOW"}
	for _, key := range []string{"autoRollbackConfiguration", "deploymentStyle"} {
		if value, ok := group.Document[key]; ok {
			document[key] = value
		}
	}
	for key, value := range q.input {
		document[key] = stored(value)
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		return nil, err
	}
	var id string
	err = q.commit(func(tx *sql.Tx) error {
		current, err := codeDeployGroup(tx, q.region, application, name)
		if err != nil {
			return err
		}
		if current.ID != group.ID || !ok && current.Document["deploymentConfigName"] != config {
			return codeDeployFault("notfound", "DeploymentGroupDoesNotExistException", "The deployment group %s was replaced while the deployment was being created.", name)
		}
		if err := codeDeployConfig(tx, q.region, config); err != nil {
			return err
		}
		now := q.now().UnixMilli()
		active := "stopped_ms IS NULL AND created_ms>?"
		var inGroup, inRegion int
		var running sql.NullString
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*), max(id) FROM aws_codedeploy_deployments WHERE group_arn=? AND "+active, current.ARN, now-codeDeployRunMS).Scan(&inGroup, &running); err != nil {
			return err
		}
		if inGroup >= codeDeployGroupConcurrency {
			return codeDeployFault("limit", "DeploymentLimitExceededException", "The deployment group %s already has the active deployment %s; a deployment group runs one deployment at a time (the documented quota).", name, running.String)
		}
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_codedeploy_deployments WHERE region=? AND "+active, q.region, now-codeDeployRunMS).Scan(&inRegion); err != nil {
			return err
		}
		if inRegion >= codeDeployAccountConcurrency {
			return codeDeployFault("limit", "DeploymentLimitExceededException", "An account runs at most %d concurrent deployments per Region (the documented quota).", codeDeployAccountConcurrency)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		id = fmt.Sprintf("d-%09s", strings.ToUpper(strconv.FormatInt(seq, 36)))
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_codedeploy_deployments(seq,id,region,group_arn,created_ms,document) VALUES(?,?,?,?,?,?)", seq, id, q.region, current.ARN, now, string(encoded)))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"deploymentId": id}, nil
}

// codeDeployFind reads one deployment of the request's Region by its ID.
func (q *request) codeDeployFind(db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (codeDeployDeployment, error) {
	return codeDeployLoad(db.QueryRowContext(q.ctx, "SELECT "+codeDeployColumns+" FROM aws_codedeploy_deployments WHERE id=? AND region=?", id, q.region))
}

// codeDeployAuthorized reads a deployment and authorizes the caller on its
// deployment group before anything about it is disclosed. A missing
// deployment is authorized on a group ARN no deployment group can have.
func (q *request) codeDeployAuthorized(id string) (codeDeployDeployment, bool, error) {
	if !codeDeployID.MatchString(id) {
		return codeDeployDeployment{}, false, Failure("InvalidDeploymentIdException", "A deployment ID is d- followed by nine uppercase letters or digits.")
	}
	d, err := q.codeDeployFind(q.e.store.db, id)
	if errors.Is(err, sql.ErrNoRows) {
		return d, false, q.authorize(q.codeDeployARN("deploymentgroup", "*"))
	}
	if err != nil {
		return d, false, err
	}
	return d, true, q.authorize(d.GroupARN)
}

func (q *request) codeDeployGetDeployment() (map[string]any, error) {
	id := dataText(q.input["deploymentId"])
	d, found, err := q.codeDeployAuthorized(id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, codeDeployFault("notfound", "DeploymentDoesNotExistException", "No deployment %s exists in this Region.", id)
	}
	return q.codeDeployProject(map[string]any{"deploymentInfo": d.info(q.now())})
}

// codeDeployBatchGet returns the deployments that exist, in request order and
// once each; the official operation models no not-found error.
func (q *request) codeDeployBatchGet() (map[string]any, error) {
	ids, _ := q.input["deploymentIds"].([]any)
	if len(ids) == 0 {
		return nil, Failure("DeploymentIdRequiredException", "At least one deployment ID is required.")
	}
	if len(ids) > codeDeployBatch {
		return nil, Failure("BatchLimitExceededException", fmt.Sprintf("At most %d deployment IDs can be specified.", codeDeployBatch))
	}
	infos := []any{}
	seen := map[string]bool{}
	for _, item := range ids {
		id := dataText(item)
		if seen[id] {
			continue
		}
		seen[id] = true
		d, found, err := q.codeDeployAuthorized(id)
		if err != nil {
			return nil, err
		}
		if found {
			infos = append(infos, d.info(q.now()))
		}
	}
	return q.codeDeployProject(map[string]any{"deploymentsInfo": infos})
}

func (q *request) codeDeployListDeployments() (map[string]any, error) {
	application, hasApplication := q.input["applicationName"].(string)
	name, hasGroup := q.input["deploymentGroupName"].(string)
	if hasApplication && !hasGroup {
		return nil, Failure("DeploymentGroupNameRequiredException", "If applicationName is specified, then deploymentGroupName must be specified.")
	}
	if hasGroup && !hasApplication {
		return nil, Failure("ApplicationNameRequiredException", "If deploymentGroupName is specified, then applicationName must be specified.")
	}
	var from, to sql.NullInt64
	if window, ok := q.input["createTimeRange"].(map[string]any); ok {
		if start, ok := window["start"].(time.Time); ok {
			from = sql.NullInt64{Int64: start.UnixMilli(), Valid: true}
		}
		if end, ok := window["end"].(time.Time); ok {
			to = sql.NullInt64{Int64: end.UnixMilli(), Valid: true}
		}
		if from.Valid && to.Valid && from.Int64 > to.Int64 {
			return nil, Failure("InvalidTimeRangeException", "The start of createTimeRange is after its end.")
		}
	}
	statuses, _ := q.input["includeOnlyStatuses"].([]any)
	resource := "*"
	if hasGroup {
		resource = q.codeDeployARN("deploymentgroup", application+"/"+name)
	}
	if err := q.authorize(resource); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	arn := ""
	if hasGroup {
		group, err := codeDeployGroup(tx, q.region, application, name)
		if err != nil {
			return nil, err
		}
		arn = group.ARN
	}
	// The token is bound to every filter, so it cannot continue another list.
	scope := fingerprint(q.input, "nextToken")
	before, err := q.codeDeployAfter(scope)
	if err != nil {
		return nil, err
	}
	deployments := []any{}
	out := map[string]any{"deployments": deployments}
	if _, external := q.input["externalId"]; external {
		// No deployment of the simulator is linked to an external resource.
		return out, nil
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT "+codeDeployColumns+` FROM aws_codedeploy_deployments WHERE region=? AND (?='' OR group_arn=?)
 AND (?=0 OR seq<?) AND (? IS NULL OR created_ms>=?) AND (? IS NULL OR created_ms<=?) ORDER BY seq DESC`, q.region, arn, arn, before, before, from, from, to, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var last int64
	for rows.Next() {
		d, err := codeDeployLoad(rows)
		if err != nil {
			return nil, err
		}
		if status, _, _ := d.status(q.now()); len(statuses) > 0 && !containsAny(statuses, status) {
			continue
		}
		if len(deployments) == codeDeployPage {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, last)
			break
		}
		deployments = append(deployments, d.ID)
		last = d.Seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["deployments"] = deployments
	return out, nil
}

func containsAny(items []any, value string) bool {
	for _, item := range items {
		if item == value {
			return true
		}
	}
	return false
}

// codeDeployStop stops a deployment that has not completed. The stop takes
// effect at once, so the documented StopStatus is Succeeded.
func (q *request) codeDeployStop() (map[string]any, error) {
	id := dataText(q.input["deploymentId"])
	if !codeDeployID.MatchString(id) {
		return nil, Failure("InvalidDeploymentIdException", "A deployment ID is d- followed by nine uppercase letters or digits.")
	}
	// The service authorization reference lists no resource type for StopDeployment.
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var rollback sql.NullBool
	if enabled, ok := q.input["autoRollbackEnabled"].(bool); ok {
		rollback = sql.NullBool{Bool: enabled, Valid: true}
	}
	err := q.commit(func(tx *sql.Tx) error {
		d, err := q.codeDeployFind(tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return codeDeployFault("notfound", "DeploymentDoesNotExistException", "No deployment %s exists in this Region.", id)
		}
		if err != nil {
			return err
		}
		now := q.now()
		if status, _, _ := d.status(now); status == "Failed" || status == "Stopped" {
			return codeDeployFault("conflict", "DeploymentAlreadyCompletedException", "The deployment %s is already completed with status %s.", id, status)
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codedeploy_deployments SET stopped_ms=?, stop_rollback=? WHERE seq=?", now.UnixMilli(), rollback, d.Seq))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"status": "Succeeded"}, nil
}
