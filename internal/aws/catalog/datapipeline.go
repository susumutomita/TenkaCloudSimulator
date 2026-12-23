package catalog

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// DataPipelineRole is a local native IAM role resolved for a pipeline.
type DataPipelineRole struct{ Name, ARN, ID string }

// DataPipelineProblem is an expected, reportable refusal of the trusted
// bridge: a missing role, a missing object or a denied permission. Any other
// error from the bridge is an infrastructure failure.
type DataPipelineProblem struct{ Message string }

func (p *DataPipelineProblem) Error() string { return p.Message }

// DataPipelineCopyRequest is one bounded copy between two local S3 objects.
type DataPipelineCopyRequest struct {
	Region, Role, RoleID    string
	InputBucket, InputKey   string
	OutputBucket, OutputKey string
	MaxBytes                int
}

// DataPipelineCopyResult names the S3 versions the copy read and wrote.
type DataPipelineCopyResult struct {
	InputVersion, OutputVersion string
	Bytes                       int
}

const (
	dpRunDelay     = 2 * time.Second // the simulator's choice: a run starts this long after activation
	dpMaxPipelines = 100             // documented quota per Region
	dpMaxRuns      = 100             // the simulator's retention bound on run history per pipeline
	dpListPage     = 25              // the simulator's choice: pipelines per ListPipelines page
	dpQueryPage    = 100             // documented default of QueryObjects limit
	dpIDAlphabet   = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
)

const dataPipelineSchema = `
CREATE TABLE IF NOT EXISTS aws_dp_pipelines(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL, unique_id TEXT NOT NULL,
	description TEXT, created_ms INTEGER NOT NULL,
	latest TEXT, latest_errored INTEGER NOT NULL DEFAULT 0 CHECK(latest_errored IN (0,1)),
	active TEXT, activated INTEGER NOT NULL DEFAULT 0 CHECK(activated IN (0,1)),
	deactivated INTEGER NOT NULL DEFAULT 0 CHECK(deactivated IN (0,1)),
	UNIQUE(region,id), UNIQUE(region,name,unique_id));
CREATE TABLE IF NOT EXISTS aws_dp_runs(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	pipeline INTEGER NOT NULL REFERENCES aws_dp_pipelines(seq) ON DELETE CASCADE,
	no INTEGER NOT NULL, activated_ms INTEGER NOT NULL, due_ms INTEGER NOT NULL,
	state TEXT NOT NULL CHECK(state IN ('SCHEDULED','FINISHED','FAILED','CANCELED')),
	started_ms INTEGER, ended_ms INTEGER, error TEXT,
	definition TEXT NOT NULL, role_id TEXT NOT NULL,
	input_version TEXT, output_version TEXT,
	UNIQUE(pipeline,no));`

var dataPipeline = &Service{
	Model: "datapipeline", Title: "AWS Data Pipeline", IAMPrefix: "datapipeline", Issues: []int{66},
	// Pipelines live in the service's own tables; the resource only names the
	// ARN shape, so the console and descriptors have a resource to present.
	Resources: []*Resource{
		{Kind: "pipeline", Shape: "PipelineDescription", ID: "name", ARN: "arn:{partition}:datapipeline:{region}:{account}:pipeline/{id}", NameMember: "name",
			Unsearched: "kept in aws_dp_pipelines"},
	},
	Ops: []Op{
		{Name: "CreatePipeline", Kind: Native, Handle: dpCreate},
		{Name: "ValidatePipelineDefinition", Kind: Native, Handle: dpValidatePut},
		{Name: "PutPipelineDefinition", Kind: Native, Handle: dpValidatePut},
		{Name: "GetPipelineDefinition", Kind: Native, Handle: dpGetDefinition},
		{Name: "DescribePipelines", Kind: Native, Handle: dpDescribePipelines},
		{Name: "ListPipelines", Kind: Native, Handle: dpList, Described: true},
		{Name: "ActivatePipeline", Kind: Native, Handle: dpActivate},
		{Name: "DeactivatePipeline", Kind: Native, Handle: dpDeactivate},
		{Name: "QueryObjects", Kind: Native, Handle: dpQuery},
		{Name: "DescribeObjects", Kind: Native, Handle: dpDescribeObjects},
		{Name: "DeletePipeline", Kind: Native, Handle: dpDelete},
	},
	Bounds: []string{
		"A pipeline holds one definition this simulator can run: a Default object (scheduleType ondemand and a local IAM role that trusts datapipeline.amazonaws.com), two S3DataNode objects (filePath s3://bucket/key, s3EncryptionType NONE) and one CopyActivity (input, output and workerGroup local-copy). Any other object type, field or reference is reported as a validation error: ValidatePipelineDefinition and PutPipelineDefinition return errored=true with the messages, PutPipelineDefinition keeps the definition as the latest version and ActivatePipeline refuses it with InvalidRequestException. No EC2 or EMR resource, task runner, schedule, precondition, parameter, expression, shell command, SNS notification or retry exists.",
		"ActivatePipeline records one run of the copy and returns an empty body. The run starts 2 seconds later and is executed by the first DescribePipelines, QueryObjects, DescribeObjects, ActivatePipeline, DeactivatePipeline or DeletePipeline of that pipeline at or after that time, evaluated against the engine clock: there is no background worker, and GetPipelineDefinition and ListPipelines do not run it. It copies the whole current version of the input object to the output key with the permissions of the Default role only (s3:GetObject on the input, s3:PutObject on the output), in one SQLite transaction with the run record; the copy runs inside a savepoint that is rolled back on any refusal, so a FAILED run leaves S3 exactly as it was. A missing, deleted, multipart, over 8 MiB, NUL-containing or non-UTF-8 input, a bucket in another Region, a role that is gone, replaced, untrusted or denied, or a full local store makes the run FAILED with a message and leaves the output as it was. Text with CRLF or other bytes the copy would have to alter is also refused. Reactivating a pipeline cancels a run that has not started. A run is never in the RUNNING state.",
		"DeactivatePipeline with cancelActive true (the default) cancels the run that has not started. With cancelActive false that run still executes when due and the pipeline is DEACTIVATING until it has. Deactivating a pipeline that was never activated is refused with InvalidRequestException; deactivating an INACTIVE pipeline succeeds. DeletePipeline first runs a run that is already due, then removes the pipeline, its definitions and its run history, cancelling only a run that has not started yet, and leaves every S3 object. Afterwards the pipeline is PipelineNotFoundException everywhere: PipelineDeletedException is never returned.",
		"QueryObjects and DescribeObjects serve COMPONENT objects from the active definition, INSTANCE objects (one per run, id @<activity>_run<n>) and ATTEMPT objects (one per run that executed or failed, id @<activity>_run<n>_Attempt=1). Only the CopyActivity has instances and attempts. A query takes up to ten selectors and supports name and @status with EQ, @componentParent and @instanceParent with REF_EQ; other fields and operators are refused with InvalidRequestException. QueryObjects limit defaults to 100. DescribeObjects takes up to 25 ids, an unknown id is InvalidRequestException and evaluateExpressions has no effect because definitions hold no expressions.",
		"DescribePipelines returns the @pipelineState (PENDING, SCHEDULED, DEACTIVATING or INACTIVE), @accountId and uniqueId fields and the description. @userId, tags and a FINISHED pipeline state are not served. ListPipelines returns 25 pipelines per page (the simulator's choice; AWS documents no size) with a hasMoreResults flag and a marker bound to the Region. At most 100 pipelines per Region (documented quota) and 100 runs per pipeline (the simulator's retention bound; ActivatePipeline then refuses with InvalidRequestException until the pipeline is deleted) are kept. The simulator picks the pipeline identifier format df- followed by 19 characters.",
		"CreatePipeline repeated with the same name and uniqueId in a Region returns the first pipelineId and changes nothing; the pair is free again after DeletePipeline. Tags, parameterObjects, parameterValues and a startTimestamp that would matter are not supported: tags and parameters are refused with InvalidRequestException, and startTimestamp is accepted and ignored because AWS does not use it for on-demand pipelines. A field with both or neither of stringValue and refValue is refused with InvalidRequestException and changes nothing. An empty string value and more than 100 objects are reported as validation errors with errored=true (as the PutPipelineDefinition reference lists them) and the definition is not saved; a pipeline-level error has no id. An object id or name over 256 bytes is a validation error. More than 50 fields or 15360 bytes in an object are validation errors. Authorization uses the datapipeline actions the service authorization reference lists for each operation. In addition, as the simulator's reading of the Developer Guide (which grants iam:PassRole on the roles Data Pipeline needs), PutPipelineDefinition and ActivatePipeline check iam:PassRole on the role the Default object names, before any write and outside the store transaction; ValidatePipelineDefinition and a Put that is not saved do not. The role is also checked when the pipeline is defined and run. The copy uses the Default role field; the AWS resourceRole, Task Runner and EC2 resources do not exist.",
		"AddTags, RemoveTags, EvaluateExpression, GetAccountLimits, PollForTask, PutAccountLimits, ReportTaskProgress, ReportTaskRunnerHeartbeat, SetStatus and SetTaskStatus are not implemented and answer HTTP 501 UnknownOperationException. Access to a pipeline without the datapipeline action is AccessDeniedException (HTTP 403).",
	},
}

func dpFail(code, format string, args ...any) error {
	return &fault{kind: "validation", code: code, message: fmt.Sprintf(format, args...)}
}

func dpNotFound(id string) error {
	return &fault{kind: "notfound", code: "PipelineNotFoundException", message: fmt.Sprintf("Pipeline %s does not exist.", id)}
}

func (q *request) dpARN(id string) string {
	return fmt.Sprintf("arn:aws:datapipeline:%s:%s:pipeline/%s", q.region, q.e.cfg.Account, id)
}

type dpPipeline struct {
	Seq                         int64
	ID, Name, UniqueID, Desc    string
	Created                     int64
	Latest, Active              string
	LatestErrored               bool
	Activated, Deactivated      bool
	pendingRun                  bool
	hasLatest, hasActive        bool
	latestObjects, activeObject []dpObject
}

const dpPipelineColumns = `seq,id,name,unique_id,coalesce(description,''),created_ms,coalesce(latest,''),latest_errored,coalesce(active,''),activated,deactivated,
	EXISTS(SELECT 1 FROM aws_dp_runs r WHERE r.pipeline=aws_dp_pipelines.seq AND r.state='SCHEDULED')`

func dpScan(s interface{ Scan(...any) error }) (dpPipeline, error) {
	var p dpPipeline
	err := s.Scan(&p.Seq, &p.ID, &p.Name, &p.UniqueID, &p.Desc, &p.Created, &p.Latest, &p.LatestErrored, &p.Active, &p.Activated, &p.Deactivated, &p.pendingRun)
	if err != nil {
		return p, err
	}
	if p.Latest != "" {
		if err = json.Unmarshal([]byte(p.Latest), &p.latestObjects); err != nil {
			return p, fmt.Errorf("stored Data Pipeline definition is damaged: %w", err)
		}
		p.hasLatest = true
	}
	if p.Active != "" {
		if err = json.Unmarshal([]byte(p.Active), &p.activeObject); err != nil {
			return p, fmt.Errorf("stored Data Pipeline definition is damaged: %w", err)
		}
		p.hasActive = true
	}
	return p, nil
}

func (q *request) dpLookup(tx querier, id string) (dpPipeline, error) {
	p, err := dpScan(tx.QueryRow("SELECT "+dpPipelineColumns+" FROM aws_dp_pipelines WHERE region=? AND id=?", q.region, id))
	if errors.Is(err, sql.ErrNoRows) {
		return p, dpNotFound(id)
	}
	return p, err
}

func (p dpPipeline) state() string {
	switch {
	case !p.Activated:
		return "PENDING"
	case !p.Deactivated:
		return "SCHEDULED"
	case p.pendingRun:
		return "DEACTIVATING"
	}
	return "INACTIVE"
}

func dpTime(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05") }

func (q *request) dpOutput(out map[string]any) (map[string]any, error) {
	if q.official.Output == "" {
		return map[string]any{}, nil
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("cannot encode Data Pipeline output")
	}
	return raw.(map[string]any), nil
}

func (q *request) dpNow() time.Time { return q.e.cfg.Now().UTC() }

func (q *request) dpBegin() (*sql.Tx, error) { return q.e.store.db.BeginTx(q.ctx, nil) }

func (q *request) dpPipelineID() string {
	id := make([]byte, 19)
	if _, err := rand.Read(id); err != nil {
		panic(err)
	}
	for i := range id {
		id[i] = dpIDAlphabet[int(id[i])%len(dpIDAlphabet)]
	}
	return "df-" + string(id)
}

func dpCreate(q *request) (map[string]any, error) {
	if tags, _ := q.input["tags"].([]any); len(tags) != 0 {
		return nil, dpFail("InvalidRequestException", "Tags are not supported by the local Data Pipeline.")
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	name, unique := dataText(q.input["name"]), dataText(q.input["uniqueId"])
	tx, err := q.dpBegin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(q.ctx, "SELECT id FROM aws_dp_pipelines WHERE region=? AND name=? AND unique_id=?", q.region, name, unique).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		var count int
		if err = tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_dp_pipelines WHERE region=?", q.region).Scan(&count); err != nil {
			return nil, err
		}
		if count >= dpMaxPipelines {
			return nil, dpFail("InvalidRequestException", "At most %d pipelines can exist in a Region.", dpMaxPipelines)
		}
		id = q.dpPipelineID()
		_, err = tx.ExecContext(q.ctx, `INSERT INTO aws_dp_pipelines(region,id,name,unique_id,description,created_ms) VALUES(?,?,?,?,?,?)`,
			q.region, id, name, unique, dataText(q.input["description"]), q.dpNow().UnixMilli())
	}
	if err != nil {
		return nil, err
	}
	if err = q.commitMutation(tx); err != nil {
		return nil, err
	}
	return q.dpOutput(map[string]any{"pipelineId": id})
}

// dpRoleIssues checks the Default role through the trusted bridge.
func (q *request) dpRole(tx *sql.Tx, name string) (DataPipelineRole, *DataPipelineProblem, error) {
	if q.e.cfg.DataPipelineRole == nil {
		return DataPipelineRole{}, &DataPipelineProblem{"This simulator has no local IAM role store attached."}, nil
	}
	role, err := q.e.cfg.DataPipelineRole(q.ctx, tx, name)
	var problem *DataPipelineProblem
	if errors.As(err, &problem) {
		return DataPipelineRole{}, problem, nil
	}
	return role, nil, err
}

// dpAssess validates a definition fully: its structure and its role.
func (q *request) dpAssess(tx *sql.Tx, objects []dpObject) ([]dpIssue, *dpPlan, DataPipelineRole, error) {
	issues, plan := dpCheckStructure(objects)
	if plan == nil {
		return issues, nil, DataPipelineRole{}, nil
	}
	role, problem, err := q.dpRole(tx, plan.Role)
	if err != nil {
		return nil, nil, role, err
	}
	if problem != nil {
		return []dpIssue{{ID: dpDefaultObjectID, Messages: []string{problem.Message}}}, nil, role, nil
	}
	return nil, plan, role, nil
}

func dpIssueList(issues []dpIssue) []any {
	out := []any{}
	for _, issue := range issues {
		messages := make([]any, len(issue.Messages))
		for i, m := range issue.Messages {
			messages[i] = m
		}
		entry := map[string]any{"errors": messages}
		if issue.ID != "" {
			entry["id"] = issue.ID
		}
		out = append(out, entry)
	}
	return out
}

// dpPassRole checks iam:PassRole on the role the Default object names. It runs
// before any write and outside the store transaction.
func (q *request) dpPassRole(objects []dpObject) error {
	for _, o := range objects {
		if o.ID != dpDefaultObjectID {
			continue
		}
		for _, f := range o.Fields {
			if f.Key == "role" && f.String != nil && *f.String != "" {
				return q.authorizeAction("iam:PassRole", "arn:aws:iam::"+q.e.cfg.Account+":role/"+*f.String)
			}
		}
	}
	return nil
}

func dpValidatePut(q *request) (map[string]any, error) {
	for _, member := range []string{"parameterObjects", "parameterValues"} {
		if list, _ := q.input[member].([]any); len(list) != 0 {
			return nil, dpFail("InvalidRequestException", "%s are not supported by the local Data Pipeline.", member)
		}
	}
	id := dataText(q.input["pipelineId"])
	if err := q.authorize(q.dpARN(id)); err != nil {
		return nil, err
	}
	objects, blocking, err := parseDPObjects(q.input["pipelineObjects"])
	if err != nil {
		return nil, err
	}
	store := q.op.Name == "PutPipelineDefinition"
	if store && len(blocking) == 0 {
		if err = q.dpPassRole(objects); err != nil {
			return nil, err
		}
	}
	tx, err := q.dpBegin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p, err := q.dpLookup(tx, id)
	if err != nil {
		return nil, err
	}
	issues := blocking
	if len(blocking) == 0 {
		if issues, _, _, err = q.dpAssess(tx, objects); err != nil {
			return nil, err
		}
	}
	if store && len(blocking) == 0 {
		raw, err := json.Marshal(objects)
		if err != nil {
			return nil, err
		}
		result, err := tx.ExecContext(q.ctx, "UPDATE aws_dp_pipelines SET latest=?, latest_errored=? WHERE seq=?", string(raw), len(issues) != 0, p.Seq)
		if err != nil {
			return nil, err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return nil, errors.New("exactly one pipeline must be updated")
		}
		if err = q.commitMutation(tx); err != nil {
			return nil, err
		}
	}
	return q.dpOutput(map[string]any{"errored": len(issues) != 0, "validationErrors": dpIssueList(issues), "validationWarnings": []any{}})
}

func dpObjectList(objects []dpObject) []any {
	out := make([]any, 0, len(objects))
	for _, o := range objects {
		out = append(out, dpObjectValue(o.ID, o.Name, o.Fields))
	}
	return out
}

func dpObjectValue(id, name string, fields []dpField) map[string]any {
	list := make([]any, 0, len(fields))
	for _, f := range fields {
		entry := map[string]any{"key": f.Key}
		if f.String != nil {
			entry["stringValue"] = *f.String
		} else if f.Ref != nil {
			entry["refValue"] = *f.Ref
		}
		list = append(list, entry)
	}
	return map[string]any{"id": id, "name": name, "fields": list}
}

func dpGetDefinition(q *request) (map[string]any, error) {
	id := dataText(q.input["pipelineId"])
	if err := q.authorize(q.dpARN(id)); err != nil {
		return nil, err
	}
	version := "latest"
	if v, ok := q.input["version"].(string); ok {
		version = v
	}
	if version != "latest" && version != "active" {
		return nil, dpFail("InvalidRequestException", "version must be latest or active.")
	}
	tx, err := q.dpBegin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p, err := q.dpLookup(tx, id)
	if err != nil {
		return nil, err
	}
	objects := p.latestObjects
	if version == "active" {
		if !p.hasActive {
			return nil, dpFail("InvalidRequestException", "Pipeline %s has never been activated; it has no active definition.", id)
		}
		objects = p.activeObject
	}
	return q.dpOutput(map[string]any{"pipelineObjects": dpObjectList(objects)})
}

func dpDescribePipelines(q *request) (map[string]any, error) {
	ids := dpStrings(q.input["pipelineIds"])
	if len(ids) == 0 {
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		return nil, dpFail("InvalidRequestException", "Name at least one pipeline identifier.")
	}
	if len(ids) > 25 {
		return nil, dpFail("InvalidRequestException", "At most 25 pipeline identifiers can be described at once.")
	}
	for _, id := range ids {
		if err := q.authorize(q.dpARN(id)); err != nil {
			return nil, err
		}
	}
	tx, err := q.dpBegin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	list := []any{}
	for _, id := range ids {
		p, err := q.dpLookup(tx, id)
		if err != nil {
			return nil, err
		}
		if err = q.dpSettle(tx, &p); err != nil {
			return nil, err
		}
		entry := map[string]any{"pipelineId": p.ID, "name": p.Name, "fields": []any{
			map[string]any{"key": "@pipelineState", "stringValue": p.state()},
			map[string]any{"key": "@accountId", "stringValue": q.e.cfg.Account},
			map[string]any{"key": "uniqueId", "stringValue": p.UniqueID},
		}}
		if p.Desc != "" {
			entry["description"] = p.Desc
		}
		list = append(list, entry)
	}
	if err = q.commitMutation(tx); err != nil {
		return nil, err
	}
	return q.dpOutput(map[string]any{"pipelineDescriptionList": list})
}

func dpStrings(value any) []string {
	list, _ := value.([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		out = append(out, dataText(v))
	}
	return out
}

// dpPage reads a marker bound to the operation, Region and scope.
func (q *request) dpPage(scope string) (int64, error) {
	token, ok := q.input["marker"].(string)
	if !ok || token == "" {
		return 0, nil
	}
	after, valid := pageAfter(token, q.op.Name, q.region, scope)
	if !valid {
		return 0, dpFail("InvalidRequestException", "The marker is not valid for this request.")
	}
	return after, nil
}

func dpList(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	after, err := q.dpPage("")
	if err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT seq,id,name FROM aws_dp_pipelines WHERE region=? AND seq>? ORDER BY seq LIMIT ?", q.region, after, dpListPage+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []any{}
	var last int64
	more := false
	for rows.Next() {
		var seq int64
		var id, name string
		if err = rows.Scan(&seq, &id, &name); err != nil {
			return nil, err
		}
		if len(list) == dpListPage {
			more = true
			break
		}
		list = append(list, map[string]any{"id": id, "name": name})
		last = seq
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"pipelineIdList": list, "hasMoreResults": more}
	if more {
		out["marker"] = pageToken(q.op.Name, q.region, "", last)
	}
	return q.dpOutput(out)
}

// dpSettle executes every run of the pipeline that is due at the engine clock.
func (q *request) dpSettle(tx *sql.Tx, p *dpPipeline) error {
	now := q.dpNow().UnixMilli()
	rows, err := tx.QueryContext(q.ctx, "SELECT seq,no,definition,role_id FROM aws_dp_runs WHERE pipeline=? AND state='SCHEDULED' AND due_ms<=? ORDER BY no", p.Seq, now)
	if err != nil {
		return err
	}
	type due struct {
		seq, no          int64
		definition, role string
	}
	var runs []due
	for rows.Next() {
		var d due
		if err = rows.Scan(&d.seq, &d.no, &d.definition, &d.role); err != nil {
			rows.Close()
			return err
		}
		runs = append(runs, d)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, d := range runs {
		state, message, in, out, err := q.dpExecute(tx, p, d.no, d.definition, d.role)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(q.ctx, `UPDATE aws_dp_runs SET state=?, started_ms=?, ended_ms=?, error=?, input_version=?, output_version=? WHERE seq=? AND state='SCHEDULED'`,
			state, now, now, nullString(message), nullString(in), nullString(out), d.seq); err != nil {
			return err
		}
	}
	if len(runs) != 0 {
		p.pendingRun = false
		var pending bool
		if err = tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_dp_runs WHERE pipeline=? AND state='SCHEDULED')", p.Seq).Scan(&pending); err != nil {
			return err
		}
		p.pendingRun = pending
	}
	return nil
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (q *request) dpExecute(tx *sql.Tx, p *dpPipeline, no int64, definition, roleID string) (state, message, in, out string, err error) {
	var objects []dpObject
	if err = json.Unmarshal([]byte(definition), &objects); err != nil {
		return "", "", "", "", fmt.Errorf("stored Data Pipeline run is damaged: %w", err)
	}
	plan, ok := dpPlanOf(objects)
	if !ok {
		return "", "", "", "", errors.New("stored Data Pipeline run holds an invalid definition")
	}
	if q.e.cfg.DataPipelineCopy == nil {
		return "FAILED", "This simulator has no local S3 store attached.", "", "", nil
	}
	// A refused copy must leave S3 exactly as it was: the bridge may already
	// have removed the output's null version before the store refused it.
	if _, err = tx.ExecContext(q.ctx, "SAVEPOINT dp_copy"); err != nil {
		return "", "", "", "", err
	}
	result, err := q.e.cfg.DataPipelineCopy(q.ctx, tx, DataPipelineCopyRequest{
		Region: q.region, Role: plan.Role, RoleID: roleID,
		InputBucket: plan.InputBucket, InputKey: plan.InputKey, OutputBucket: plan.OutputBucket, OutputKey: plan.OutputKey,
		MaxBytes: dpMaxCopyBytes,
	})
	var problem *DataPipelineProblem
	if errors.As(err, &problem) {
		if _, err = tx.ExecContext(q.ctx, "ROLLBACK TO dp_copy"); err != nil {
			return "", "", "", "", err
		}
		if _, err = tx.ExecContext(q.ctx, "RELEASE dp_copy"); err != nil {
			return "", "", "", "", err
		}
		message = problem.Message
		if len(message) > 1000 {
			message = message[:1000]
		}
		return "FAILED", message, "", "", nil
	}
	if err != nil {
		return "", "", "", "", err
	}
	if _, err = tx.ExecContext(q.ctx, "RELEASE dp_copy"); err != nil {
		return "", "", "", "", err
	}
	return "FINISHED", "", result.InputVersion, result.OutputVersion, nil
}

func dpActivate(q *request) (map[string]any, error) {
	if list, _ := q.input["parameterValues"].([]any); len(list) != 0 {
		return nil, dpFail("InvalidRequestException", "parameterValues are not supported by the local Data Pipeline.")
	}
	id := dataText(q.input["pipelineId"])
	if err := q.authorize(q.dpARN(id)); err != nil {
		return nil, err
	}
	// The role named by the definition read now must be passable by the
	// caller. The transaction below acts on that same definition only.
	checked, err := q.dpLookup(q.e.store.db, id)
	if err != nil {
		return nil, err
	}
	if !checked.hasLatest {
		return nil, dpFail("InvalidRequestException", "Pipeline %s has no definition; call PutPipelineDefinition first.", id)
	}
	if err = q.dpPassRole(checked.latestObjects); err != nil {
		return nil, err
	}
	tx, err := q.dpBegin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p, err := q.dpLookup(tx, id)
	if err != nil {
		return nil, err
	}
	if p.Latest != checked.Latest {
		return nil, &fault{kind: "conflict", message: "The pipeline definition changed while it was being activated; retry."}
	}
	if err = q.dpSettle(tx, &p); err != nil {
		return nil, err
	}
	issues, _, role, err := q.dpAssess(tx, p.latestObjects)
	if err != nil {
		return nil, err
	}
	if len(issues) != 0 {
		return nil, dpFail("InvalidRequestException", "Pipeline %s failed validation: %s", id, dpFirstMessage(issues))
	}
	var runs int64
	var count int
	if err = tx.QueryRowContext(q.ctx, "SELECT count(*), coalesce(max(no),0) FROM aws_dp_runs WHERE pipeline=?", p.Seq).Scan(&count, &runs); err != nil {
		return nil, err
	}
	if count >= dpMaxRuns {
		return nil, dpFail("InvalidRequestException", "Pipeline %s holds %d runs, the most this simulator keeps; delete the pipeline to clear its history.", id, dpMaxRuns)
	}
	now := q.dpNow()
	if _, err = tx.ExecContext(q.ctx, "UPDATE aws_dp_runs SET state='CANCELED', ended_ms=? WHERE pipeline=? AND state='SCHEDULED'", now.UnixMilli(), p.Seq); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(q.ctx, `INSERT INTO aws_dp_runs(pipeline,no,activated_ms,due_ms,state,definition,role_id) VALUES(?,?,?,?,'SCHEDULED',?,?)`,
		p.Seq, runs+1, now.UnixMilli(), now.Add(dpRunDelay).UnixMilli(), p.Latest, role.ID); err != nil {
		return nil, err
	}
	result, err := tx.ExecContext(q.ctx, "UPDATE aws_dp_pipelines SET active=latest, activated=1, deactivated=0 WHERE seq=?", p.Seq)
	if err != nil {
		return nil, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return nil, errors.New("exactly one pipeline must be updated")
	}
	if err = q.commitMutation(tx); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func dpFirstMessage(issues []dpIssue) string {
	return strings.Join(issues[0].Messages, " ")
}

func dpDeactivate(q *request) (map[string]any, error) {
	id := dataText(q.input["pipelineId"])
	if err := q.authorize(q.dpARN(id)); err != nil {
		return nil, err
	}
	cancel := true
	if v, ok := q.input["cancelActive"].(bool); ok {
		cancel = v
	}
	tx, err := q.dpBegin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p, err := q.dpLookup(tx, id)
	if err != nil {
		return nil, err
	}
	if err = q.dpSettle(tx, &p); err != nil {
		return nil, err
	}
	if !p.Activated {
		return nil, dpFail("InvalidRequestException", "Pipeline %s has never been activated.", id)
	}
	if cancel {
		if _, err = tx.ExecContext(q.ctx, "UPDATE aws_dp_runs SET state='CANCELED', ended_ms=? WHERE pipeline=? AND state='SCHEDULED'", q.dpNow().UnixMilli(), p.Seq); err != nil {
			return nil, err
		}
	}
	if _, err = tx.ExecContext(q.ctx, "UPDATE aws_dp_pipelines SET deactivated=1 WHERE seq=?", p.Seq); err != nil {
		return nil, err
	}
	if err = q.commitMutation(tx); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func dpDelete(q *request) (map[string]any, error) {
	id := dataText(q.input["pipelineId"])
	if err := q.authorize(q.dpARN(id)); err != nil {
		return nil, err
	}
	tx, err := q.dpBegin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p, err := q.dpLookup(tx, id)
	if err != nil {
		return nil, err
	}
	// A run that is already due has happened: settle it before the history goes.
	if err = q.dpSettle(tx, &p); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(q.ctx, "DELETE FROM aws_dp_pipelines WHERE seq=?", p.Seq); err != nil {
		return nil, err
	}
	if err = q.commitMutation(tx); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// dpObjectsOf builds every runtime and definition object of a pipeline.
type dpRunObject struct {
	ID, Name, Sphere, Status, Parent string
	Fields                           []dpField
}

func dpStr(key, value string) dpField { return dpField{Key: key, String: &value} }
func dpRefField(key, value string) dpField {
	return dpField{Key: key, Ref: &value}
}

type dpRun struct {
	Seq, No, Activated, Due int64
	State, Error            string
	Started, Ended          sql.NullInt64
	Definition              string
}

func (q *request) dpRuns(tx *sql.Tx, p dpPipeline) ([]dpRun, error) {
	rows, err := tx.QueryContext(q.ctx, "SELECT seq,no,activated_ms,due_ms,state,coalesce(error,''),started_ms,ended_ms,definition FROM aws_dp_runs WHERE pipeline=? ORDER BY no", p.Seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []dpRun
	for rows.Next() {
		var r dpRun
		if err = rows.Scan(&r.Seq, &r.No, &r.Activated, &r.Due, &r.State, &r.Error, &r.Started, &r.Ended, &r.Definition); err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	return runs, rows.Err()
}

// dpObjects lists the COMPONENT, INSTANCE and ATTEMPT objects of a pipeline.
func (q *request) dpObjects(tx *sql.Tx, p dpPipeline) ([]dpRunObject, error) {
	var all []dpRunObject
	for _, o := range p.activeObject {
		fields := append([]dpField{}, o.Fields...)
		fields = append(fields, dpStr("@sphere", "COMPONENT"))
		all = append(all, dpRunObject{ID: o.ID, Name: o.Name, Sphere: "COMPONENT", Fields: fields})
	}
	runs, err := q.dpRuns(tx, p)
	if err != nil {
		return nil, err
	}
	for _, r := range runs {
		var objects []dpObject
		if err = json.Unmarshal([]byte(r.Definition), &objects); err != nil {
			return nil, fmt.Errorf("stored Data Pipeline run is damaged: %w", err)
		}
		plan, ok := dpPlanOf(objects)
		if !ok {
			return nil, errors.New("stored Data Pipeline run holds an invalid definition")
		}
		instance := fmt.Sprintf("@%s_run%d", plan.Activity, r.No)
		fields := []dpField{dpStr("@sphere", "INSTANCE"), dpStr("@status", r.State), dpRefField("@componentParent", plan.Activity),
			dpStr("@scheduledStartTime", dpTime(r.Due))}
		if r.Started.Valid {
			fields = append(fields, dpStr("@actualStartTime", dpTime(r.Started.Int64)))
		}
		if r.Ended.Valid {
			fields = append(fields, dpStr("@actualEndTime", dpTime(r.Ended.Int64)))
		}
		all = append(all, dpRunObject{ID: instance, Name: instance, Sphere: "INSTANCE", Fields: fields})
		if r.State == "FINISHED" || r.State == "FAILED" {
			attempt := instance + "_Attempt=1"
			fields = []dpField{dpStr("@sphere", "ATTEMPT"), dpStr("@status", r.State), dpRefField("@instanceParent", instance),
				dpStr("@actualStartTime", dpTime(r.Started.Int64)), dpStr("@actualEndTime", dpTime(r.Ended.Int64))}
			if r.State == "FAILED" {
				fields = append(fields, dpStr("errorMessage", r.Error))
			}
			all = append(all, dpRunObject{ID: attempt, Name: attempt, Sphere: "ATTEMPT", Fields: fields})
		}
	}
	return all, nil
}

func dpField1(o dpRunObject, key string) (dpField, bool) {
	for _, f := range o.Fields {
		if f.Key == key {
			return f, true
		}
	}
	return dpField{}, false
}

type dpSelector struct{ field, op, value string }

func dpSelectors(q *request) ([]dpSelector, error) {
	query, _ := q.input["query"].(map[string]any)
	list, _ := query["selectors"].([]any)
	if len(list) > 10 {
		return nil, dpFail("InvalidRequestException", "A query can hold at most ten selectors.")
	}
	var out []dpSelector
	for _, item := range list {
		m, _ := item.(map[string]any)
		field := dataText(m["fieldName"])
		operator, _ := m["operator"].(map[string]any)
		kind := dataText(operator["type"])
		values := dpStrings(operator["values"])
		want := map[string]string{"name": "EQ", "@status": "EQ", "@componentParent": "REF_EQ", "@instanceParent": "REF_EQ"}[field]
		if want == "" || kind != want {
			return nil, dpFail("InvalidRequestException", "This simulator supports name and @status with EQ, and @componentParent and @instanceParent with REF_EQ.")
		}
		if len(values) != 1 {
			return nil, dpFail("InvalidRequestException", "Selector %s needs exactly one value.", field)
		}
		out = append(out, dpSelector{field, kind, values[0]})
	}
	return out, nil
}

func dpQuery(q *request) (map[string]any, error) {
	id := dataText(q.input["pipelineId"])
	if err := q.authorize(q.dpARN(id)); err != nil {
		return nil, err
	}
	sphere := dataText(q.input["sphere"])
	if sphere != "COMPONENT" && sphere != "INSTANCE" && sphere != "ATTEMPT" {
		return nil, dpFail("InvalidRequestException", "sphere must be COMPONENT, INSTANCE or ATTEMPT.")
	}
	selectors, err := dpSelectors(q)
	if err != nil {
		return nil, err
	}
	limit := dpQueryPage
	if v, ok := q.input["limit"]; ok {
		n, _ := Number(v)
		if n < 1 {
			return nil, dpFail("InvalidRequestException", "limit must be at least 1.")
		}
		if n < float64(limit) {
			limit = int(n)
		} else {
			limit = int(min(n, 1<<20))
		}
	}
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%v", id, sphere, selectors)))
	scope := id + "|" + sphere + "|" + hex.EncodeToString(digest[:8])
	after, err := q.dpPage(scope)
	if err != nil {
		return nil, err
	}
	tx, err := q.dpBegin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p, err := q.dpLookup(tx, id)
	if err != nil {
		return nil, err
	}
	if err = q.dpSettle(tx, &p); err != nil {
		return nil, err
	}
	objects, err := q.dpObjects(tx, p)
	if err != nil {
		return nil, err
	}
	if err = q.commitMutation(tx); err != nil {
		return nil, err
	}
	var ids []string
	for _, o := range objects {
		if o.Sphere != sphere || !dpMatches(o, selectors) {
			continue
		}
		ids = append(ids, o.ID)
	}
	if after > int64(len(ids)) {
		return nil, dpFail("InvalidRequestException", "The marker is not valid for this request.")
	}
	page := ids[after:]
	more := len(page) > limit
	if more {
		page = page[:limit]
	}
	list := make([]any, len(page))
	for i, v := range page {
		list[i] = v
	}
	out := map[string]any{"ids": list, "hasMoreResults": more}
	if more {
		out["marker"] = pageToken(q.op.Name, q.region, scope, after+int64(limit))
	}
	return q.dpOutput(out)
}

func dpMatches(o dpRunObject, selectors []dpSelector) bool {
	for _, s := range selectors {
		if s.field == "name" {
			if o.Name != s.value {
				return false
			}
			continue
		}
		f, ok := dpField1(o, s.field)
		if !ok || f.value() != s.value {
			return false
		}
	}
	return true
}

func dpDescribeObjects(q *request) (map[string]any, error) {
	id := dataText(q.input["pipelineId"])
	if err := q.authorize(q.dpARN(id)); err != nil {
		return nil, err
	}
	ids := dpStrings(q.input["objectIds"])
	if len(ids) > 25 {
		return nil, dpFail("InvalidRequestException", "At most 25 object identifiers can be described at once.")
	}
	if m, _ := q.input["marker"].(string); m != "" {
		return nil, dpFail("InvalidRequestException", "The marker is not valid for this request.")
	}
	tx, err := q.dpBegin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p, err := q.dpLookup(tx, id)
	if err != nil {
		return nil, err
	}
	if err = q.dpSettle(tx, &p); err != nil {
		return nil, err
	}
	objects, err := q.dpObjects(tx, p)
	if err != nil {
		return nil, err
	}
	list := []any{}
	for _, want := range ids {
		found := false
		for _, o := range objects {
			if o.ID == want {
				list = append(list, dpObjectValue(o.ID, o.Name, o.Fields))
				found = true
				break
			}
		}
		if !found {
			return nil, dpFail("InvalidRequestException", "Object %q does not exist in pipeline %s.", want, id)
		}
	}
	if err = q.commitMutation(tx); err != nil {
		return nil, err
	}
	return q.dpOutput(map[string]any{"pipelineObjects": list, "hasMoreResults": false})
}
