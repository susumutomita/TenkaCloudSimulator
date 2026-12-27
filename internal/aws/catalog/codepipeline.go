package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
)

// CodePipelineObject is one S3 object version read for a pipeline action.
type CodePipelineObject struct {
	Data      []byte
	VersionID string
	ETag      string
	Modified  time.Time
}

// CodePipelineObjects is the trusted local IAM and S3 bridge of pipeline
// actions. Every function runs in the caller's SQLite transaction, so an
// action's object write and the execution state recording it commit together.
type CodePipelineObjects struct {
	// Role returns the evaluator of the identity policy of a pipeline service
	// role, or ErrCodePipelineRole when the role does not exist in the native
	// IAM store or does not trust codepipeline.amazonaws.com.
	Role func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) string, error)
	// Versioned reports whether the bucket of this Region has versioning enabled.
	Versioned func(ctx context.Context, tx *sql.Tx, region, bucket string) (bool, error)
	// Read returns the current version of one object.
	Read func(ctx context.Context, tx *sql.Tx, region, bucket, key string) (CodePipelineObject, error)
	// Write stores one object under the native object-key rules, or returns
	// ErrCodePipelineKeyInvalid without writing.
	Write func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error
}

// The bridge reports these conditions; any other error is an infrastructure fault.
var (
	ErrCodePipelineRole          = errors.New("the pipeline service role is missing or does not trust codepipeline.amazonaws.com")
	ErrCodePipelineBucketMissing = errors.New("the S3 bucket does not exist in this Region")
	ErrCodePipelineObjectMissing = errors.New("the S3 object does not exist")
	ErrCodePipelineStoreFull     = errors.New("the local S3 store refused the object write")
	ErrCodePipelineKeyInvalid    = errors.New("the object key is not printable UTF-8 of at most 1024 bytes")
)

// Past declarations, executions, the stages they entered and the actions they
// ran. A retried stage moves the actions that it runs again to a table of their
// own. Every table is removed with its pipeline row.
const codePipelineSchema = `CREATE TABLE IF NOT EXISTS aws_codepipeline_versions(
 pipeline TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 version INTEGER NOT NULL CHECK(version>=1), declaration TEXT NOT NULL, PRIMARY KEY(pipeline,version));
CREATE TABLE IF NOT EXISTS aws_codepipeline_executions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
 pipeline TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 version INTEGER NOT NULL, mode TEXT NOT NULL CHECK(mode IN ('SUPERSEDED','QUEUED')),
 status TEXT NOT NULL CHECK(status IN ('InProgress','Stopping','Stopped','Succeeded','Superseded','Failed','Cancelled')),
 stage INTEGER NOT NULL CHECK(stage>=0), place TEXT NOT NULL CHECK(place IN ('waiting','stage','done')),
 ending TEXT NOT NULL DEFAULT '' CHECK(ending IN ('','stop','cancel')), stop_reason TEXT,
 trigger_detail TEXT NOT NULL, token TEXT, start_ms INTEGER NOT NULL, update_ms INTEGER NOT NULL,
 UNIQUE(pipeline,token));
CREATE INDEX IF NOT EXISTS aws_codepipeline_executions_pipeline ON aws_codepipeline_executions(pipeline,seq);
CREATE TABLE IF NOT EXISTS aws_codepipeline_stage_runs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 execution INTEGER NOT NULL REFERENCES aws_codepipeline_executions(seq) ON DELETE CASCADE,
 pipeline TEXT NOT NULL, stage TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('InProgress','Stopping','Stopped','Succeeded','Failed','Cancelled')),
 UNIQUE(execution,stage));
CREATE INDEX IF NOT EXISTS aws_codepipeline_stage_runs_stage ON aws_codepipeline_stage_runs(pipeline,stage,seq);
CREATE TABLE IF NOT EXISTS aws_codepipeline_actions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
 execution INTEGER NOT NULL REFERENCES aws_codepipeline_executions(seq) ON DELETE CASCADE,
 pipeline TEXT NOT NULL, stage TEXT NOT NULL, action TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('InProgress','Succeeded','Failed','Abandoned')),
 start_ms INTEGER NOT NULL, update_ms INTEGER NOT NULL, deadline_ms INTEGER, token TEXT,
 answered INTEGER NOT NULL DEFAULT 0 CHECK(answered IN (0,1)), summary TEXT NOT NULL DEFAULT '',
 updated_by TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL, UNIQUE(execution,stage,action));
CREATE INDEX IF NOT EXISTS aws_codepipeline_actions_pipeline ON aws_codepipeline_actions(pipeline,seq);
CREATE TABLE IF NOT EXISTS aws_codepipeline_retried_actions(
 seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE,
 execution INTEGER NOT NULL REFERENCES aws_codepipeline_executions(seq) ON DELETE CASCADE,
 pipeline TEXT NOT NULL, stage TEXT NOT NULL, action TEXT NOT NULL, status TEXT NOT NULL,
 start_ms INTEGER NOT NULL, update_ms INTEGER NOT NULL, deadline_ms INTEGER, token TEXT,
 answered INTEGER NOT NULL, summary TEXT NOT NULL, updated_by TEXT NOT NULL, detail TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_codepipeline_retried_actions_execution ON aws_codepipeline_retried_actions(execution,stage)`

const (
	// Documented quotas, "Quotas in AWS CodePipeline".
	cpMaxStages            = 50
	cpMaxStageActions      = 50
	cpMaxQueuedExecutions  = 50
	cpApprovalDefaultMin   = 7 * 24 * 60
	cpHistoryMonths        = 12
	cpDefaultPage          = 100
	cpServicePrincipalName = "codepipeline.amazonaws.com"
	// Simulator bounds, not AWS quotas.
	cpKeptVersions   = 100
	cpKeptExecutions = 1000
)

var codePipeline = &Service{
	Model: "codepipeline", Title: "AWS CodePipeline", IAMPrefix: "codepipeline", Issues: []int{139},
	Resources: []*Resource{
		{Kind: "pipeline", Shape: "PipelineDeclaration", Summary: "PipelineSummary", ID: "name", ARN: "arn:{partition}:codepipeline:{region}:{account}:{name}",
			NameMember: "name", Unique: true, Limit: 1000, TagOnCreate: "TagResource",
			Generate: map[string]any{"executionMode": "SUPERSEDED", "created": "$now", "updated": "$now"}},
	},
	Ops: []Op{
		{Name: "CreatePipeline", Kind: Create, Resource: "pipeline", From: "pipeline", Set: map[string]any{"version": 1}, Check: cpCreateInput, Handle: cpCreate, Described: true},
		{Name: "UpdatePipeline", Kind: Native, Check: codePipelineDeclaration, Handle: cpUpdate},
		{Name: "GetPipeline", Kind: Read, Resource: "pipeline", Lookup: "name", Accept: []string{"version"}, Handle: cpGet, Described: true},
		{Name: "ListPipelines", Kind: List, Resource: "pipeline"},
		{Name: "DeletePipeline", Kind: Delete, Resource: "pipeline", Lookup: "name"},
		{Name: "StartPipelineExecution", Kind: Native, Check: cpStartInput, Handle: cpStart},
		{Name: "StopPipelineExecution", Kind: Native, Check: cpStopInput, Handle: cpStop},
		{Name: "GetPipelineExecution", Kind: Native, Handle: cpGetExecution},
		{Name: "ListPipelineExecutions", Kind: Native, Handle: cpListExecutions},
		{Name: "GetPipelineState", Kind: Native, Handle: cpState},
		{Name: "ListActionExecutions", Kind: Native, Check: cpActionFilter, Handle: cpListActions},
		{Name: "PutApprovalResult", Kind: Native, Check: cpApprovalInput, Handle: cpApprove},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: cpTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: cpTagKeys},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Pipelines are stored declarations after the documented structural checks: 2 to 50 stages, 1 to 50 actions in a stage, source actions only and always in the first stage, unique stage and action names, AWS-owned actions only, and exactly one artifact store setting. The simulator's request bound of 4,096 decoded values is reached before the documented 1,000 actions of a pipeline. UpdatePipeline replaces the declaration and adds 1 to the version; GetPipeline returns the current version or one of the 100 most recent earlier versions (a simulator bound), with the pipeline ARN and both dates as metadata. CreatePipeline and UpdatePipeline check iam:PassRole on the pipeline role and on the RoleArn of a CloudFormation action, and codestar-connections:PassConnection on the ConnectionArn of a connection source action.",
		"StartPipelineExecution runs only pipelines whose every action is an Amazon S3 source (version 1, PollForSourceChanges false), a source with a connection to GitHub, an AWS CodeBuild build or test with one input and at most one output artifact, an Amazon S3 deploy with Extract false, or a manual approval without NotificationArn, in SUPERSEDED or QUEUED mode with one unencrypted artifactStore; any other pipeline, and the variables and sourceRevisions members, are refused with ValidationException and no execution is recorded. A change of a source object in S3 starts no execution.",
		"A source with a connection (CodeStarSourceConnection) needs --code-connection for the name of the connection and UseConnection for the pipeline role. It stores the commit as a ZIP or, with CODEBUILD_CLONE_REF, a reference that a build clones. The pipeline starts when it is created and when a branch or tag of its source or of its triggers changes; the simulator compares them every 10 seconds in place of a webhook. Triggers for pull requests and with file paths are refused. A stage whose onFailure has the result RETRY is retried once. Changes become EventBridge events for the rules, functions and topics of an AWS Emulator that owns events.",
		"An S3 source action copies the current version of the object from a versioned bucket of the Region into the artifact bucket; an S3 deploy action copies that stored artifact to BucketName and ObjectKey. Both act as the pipeline role: it must exist in the local IAM store, trust codepipeline.amazonaws.com, and its policy must allow s3:GetBucketVersioning, s3:GetObject and s3:GetObjectVersion on the source, s3:PutObject and s3:GetObject on the artifact, and s3:PutObject on the destination. A missing permission, bucket, object or versioning setting fails the action and the execution; errorDetails codes are simulator choices from the FailureType values.",
		"A CodeBuild action needs container builds (--build-engine) and codebuild:StartBuild and codebuild:BatchGetBuilds on the project for the pipeline role. The input artifact is the source of the build, and the build stores its artifacts as the output artifact, both as the service role of the project. The action is in progress until the build ends and then reports its exported variables. Batch builds, several input or output artifacts and ServiceRoleArnOverride are refused. The configuration of an action can use #{codepipeline.PipelineExecutionId} and the variables of earlier actions that have a namespace.",
		"Actions of one runOrder run together and the next runOrder starts when all succeeded. A stage holds one execution at a time; in SUPERSEDED mode the newest waiting execution replaces older waiting ones, in QUEUED mode they enter in start order and the 51st unfinished execution is refused with ConcurrentPipelineExecutionsLimitExceededException. A manual approval waits for PutApprovalResult and fails when its timeout (timeoutInMinutes, 7 days by default) has passed on the engine clock, evaluated by the next request for that pipeline. StopPipelineExecution waits for open approvals or, with abandon, marks them Abandoned. UpdatePipeline cancels waiting executions at once and an execution inside a stage after its open approvals complete.",
		"GetPipelineState, GetPipelineExecution, ListPipelineExecutions and ListActionExecutions read the same rows. Finished executions leave the history 12 months after their start time; the simulator also keeps at most 1,000 finished executions per pipeline. currentRevision, entityUrl, revisionUrl and revisionSummary are never returned, and the latestInPipelineExecution filter is refused with ValidationException.",
		"Tag keys and values follow the documented rule: letters, numbers, spaces and + - = . _ : / @, not beginning with aws:, not ending with a space, and each key once in a request; a violation is InvalidTagsException. Action configuration keys, the stop reason and the approval summary must not contain characters below U+0020 or the noncharacters U+FFFE and U+FFFF, action configuration values none of them except tab, line feed and carriage return, and an S3 object key is printable UTF-8 of at most 1,024 bytes as in the local S3 store (InvalidActionDeclarationException on a declaration, ValidationException elsewhere). Stage transitions, manual retries, rollbacks, condition overrides, jobs, webhooks, custom action types, action and rule type listings, rule executions, deploy targets and PutActionRevision return UnknownOperationException with HTTP 501.",
	},
}

func cpObject(value any) map[string]any { m, _ := value.(map[string]any); return m }
func cpList(value any) []any            { l, _ := value.([]any); return l }
func cpText(value any) string           { s, _ := value.(string); return s }

// cpInt reads an integer decoded from a request (int64) or from a stored
// document (json.Number).
func cpInt(value any) (int64, bool) {
	n, ok := Number(value)
	return int64(n), ok
}

// codePipelineDeclaration applies the documented pipeline structure rules
// and refuses action owners that need external job workers or OAuth.
func codePipelineDeclaration(input map[string]any) error {
	pipeline := cpObject(input["pipeline"])
	_, single := pipeline["artifactStore"]
	_, regional := pipeline["artifactStores"]
	if single == regional {
		return Failure("InvalidStructureException", "Specify exactly one of artifactStore or artifactStores.")
	}
	stages := cpList(pipeline["stages"])
	if len(stages) < 2 || len(stages) > cpMaxStages {
		return Failure("InvalidStructureException", "A pipeline must contain at least two and at most 50 stages.")
	}
	stageNames := map[string]bool{}
	for i, item := range stages {
		stage := cpObject(item)
		name := cpText(stage["name"])
		actions := cpList(stage["actions"])
		if stageNames[name] || len(actions) == 0 || len(actions) > cpMaxStageActions {
			return Failure("InvalidStageDeclarationException", "Stage names must be unique and each stage needs 1 to 50 actions.")
		}
		stageNames[name] = true
		actionNames := map[string]bool{}
		for _, entry := range actions {
			action := cpObject(entry)
			actionName := cpText(action["name"])
			typeID := cpObject(action["actionTypeId"])
			if typeID["owner"] != "AWS" {
				return Failure("InvalidActionDeclarationException", "Only AWS-owned actions are supported; third-party and custom actions need external OAuth or job workers.")
			}
			if (typeID["category"] == "Source") != (i == 0) {
				return Failure("InvalidStructureException", "Only the first stage contains source actions, and it contains only source actions.")
			}
			if actionNames[actionName] {
				return Failure("InvalidActionDeclarationException", "Action names must be unique within a stage.")
			}
			for key, value := range cpObject(action["configuration"]) {
				text := cpText(value)
				if !cpPrintable(key) || !cpConfigValue(text) {
					return Failure("InvalidActionDeclarationException", "Action configuration keys must not contain characters below U+0020, U+FFFE or U+FFFF, and values none of them but tab, line feed and carriage return.")
				}
				if typeID["provider"] == "S3" && (key == "S3ObjectKey" || key == "ObjectKey") && !cpObjectKey(text) {
					return Failure("InvalidActionDeclarationException", "An S3 object key is printable UTF-8 of at most 1024 bytes.")
				}
			}
			actionNames[actionName] = true
		}
	}
	return nil
}

// cpPrintable is the text rule of the local S3 store for decoded request
// text, which is always valid UTF-8: no character below U+0020 and neither
// noncharacter U+FFFE nor U+FFFF.
func cpPrintable(text string) bool {
	for _, r := range text {
		if r < 32 || r == 0xfffe || r == 0xffff {
			return false
		}
	}
	return true
}

// cpConfigValue is the cpPrintable rule with tab, line feed and carriage
// return allowed: the model gives ActionConfigurationValue no pattern, and a
// value such as CloudFormation ParameterOverrides can be multi-line JSON. An
// S3 object key member keeps the stricter cpObjectKey rule.
func cpConfigValue(text string) bool {
	for _, r := range text {
		if r < 32 && r != '\t' && r != '\n' && r != '\r' || r == 0xfffe || r == 0xffff {
			return false
		}
	}
	return true
}

// cpObjectKey is the rule of the local S3 store for an object key.
func cpObjectKey(key string) bool { return key != "" && len(key) <= 1024 && cpPrintable(key) }

// cpStopInput and cpApprovalInput refuse control characters in the free text
// that the history returns.
func cpStopInput(input map[string]any) error {
	if !cpPrintable(cpText(input["reason"])) {
		return invalid("reason must not contain control characters.")
	}
	return nil
}

func cpApprovalInput(input map[string]any) error {
	if !cpPrintable(cpText(cpObject(input["result"])["summary"])) {
		return invalid("result.summary must not contain control characters.")
	}
	return nil
}

// cpTagText applies the tag rules of "Quotas in AWS CodePipeline": Unicode
// letters, numbers, spaces and + - = . _ : / @, not beginning with "aws:",
// not only spaces and not ending with a space.
func cpTagText(text string) bool {
	if strings.HasPrefix(strings.ToLower(text), "aws:") || strings.HasSuffix(text, " ") {
		return false
	}
	for _, r := range text {
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) && !strings.ContainsRune(" +-=._:/@", r) {
			return false
		}
	}
	return true
}

// cpTags checks the tags of CreatePipeline and TagResource.
func cpTags(input map[string]any) error {
	seen := map[string]bool{}
	for _, item := range cpList(input["tags"]) {
		tag := cpObject(item)
		if seen[cpText(tag["key"])] {
			return Failure("InvalidTagsException", "Tag keys must be unique within a request.")
		}
		seen[cpText(tag["key"])] = true
		if !cpTagText(cpText(tag["key"])) || !cpTagText(cpText(tag["value"])) {
			return Failure("InvalidTagsException", "Tag keys and values hold letters, numbers, spaces and + - = . _ : / @, do not begin with aws: and do not end with a space.")
		}
	}
	return nil
}

// cpTagKeys keeps the tags that only AWS itself sets.
func cpTagKeys(input map[string]any) error {
	for _, key := range cpList(input["tagKeys"]) {
		if strings.HasPrefix(strings.ToLower(cpText(key)), "aws:") {
			return Failure("InvalidTagsException", "Tag keys that begin with aws: cannot be removed.")
		}
	}
	return nil
}

type stackTagsKey struct{}

// WithStackTags gives a pipeline that a request creates the tags that AWS
// CloudFormation sets itself. A caller cannot state them in its request.
func WithStackTags(ctx context.Context, tags map[string]string) context.Context {
	return context.WithValue(ctx, stackTagsKey{}, tags)
}

func cpCreateInput(input map[string]any) error {
	if err := codePipelineDeclaration(input); err != nil {
		return err
	}
	return cpTags(input)
}

func (q *request) cpARN(name string) string {
	return "arn:aws:codepipeline:" + q.region + ":" + q.e.cfg.Account + ":" + name
}

// cpCaller is the ARN recorded for the calling simulator identity.
func (q *request) cpCaller() string {
	if strings.HasPrefix(q.principal, "arn:") {
		return q.principal
	}
	return "arn:aws:iam::" + q.e.cfg.Account + ":user/" + q.principal
}

func cpMissing(code, message string) error {
	return &fault{kind: "notfound", code: code, message: message}
}

// cpFind reads the pipeline row of an ARN inside the caller's transaction.
func cpFind(tx querier, arn string) (row, error) {
	r, err := findARN(tx, "codepipeline", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return r, cpMissing("PipelineNotFoundException", "The pipeline does not exist in this Region.")
	}
	return r, err
}

func (q *request) cpProject(out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	// A structure shape always projects a map.
	value, _ := enc.project(q.official.Output, out, 0)
	return value.(map[string]any), nil
}

// cpPassChecks evaluates the dependent actions the service authorization
// reference lists for CreatePipeline and UpdatePipeline.
func (q *request) cpPassChecks(pipeline map[string]any) error {
	if err := q.authorizeAction("iam:PassRole", cpText(pipeline["roleArn"])); err != nil {
		return err
	}
	for _, item := range cpList(pipeline["stages"]) {
		for _, entry := range cpList(cpObject(item)["actions"]) {
			action := cpObject(entry)
			configuration := cpObject(action["configuration"])
			switch cpObject(action["actionTypeId"])["provider"] {
			case "CloudFormation":
				if role := cpText(configuration["RoleArn"]); role != "" {
					if err := q.authorizeAction("iam:PassRole", role); err != nil {
						return err
					}
				}
			case "CodeStarSourceConnection":
				if connection := cpText(configuration["ConnectionArn"]); connection != "" {
					if err := q.authorizeAction("codestar-connections:PassConnection", connection); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func cpCreate(q *request) (map[string]any, error) {
	pipeline := cpObject(q.input["pipeline"])
	if err := q.authorize(q.cpARN(cpText(pipeline["name"]))); err != nil {
		return nil, err
	}
	if err := q.cpPassChecks(pipeline); err != nil {
		return nil, err
	}
	if tags, _ := q.ctx.Value(stackTagsKey{}).(map[string]string); len(tags) != 0 {
		all := cpList(q.input["tags"])
		for _, key := range slices.Sorted(maps.Keys(tags)) {
			all = append(all, map[string]any{"key": key, "value": tags[key]})
		}
		q.input["tags"] = all
	}
	out, err := q.executeKind()
	if err == nil {
		q.cpFirst(pipeline)
	}
	return out, err
}

func cpStoredDeclaration(text string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var declaration map[string]any
	if err := decoder.Decode(&declaration); err != nil || declaration == nil {
		return nil, errors.New("invalid stored pipeline version")
	}
	return declaration, nil
}

func cpGet(q *request) (map[string]any, error) {
	arn := q.cpARN(cpText(q.input["name"]))
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	r, err := cpFind(tx, arn)
	if err != nil {
		return nil, err
	}
	declaration := r.Document
	current, _ := cpInt(declaration["version"])
	if wanted, sent := q.input["version"].(int64); sent && wanted != current {
		var text string
		err := tx.QueryRowContext(q.ctx, "SELECT declaration FROM aws_codepipeline_versions WHERE pipeline=? AND version=?", arn, wanted).Scan(&text)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, cpMissing("PipelineVersionNotFoundException", "The pipeline has no stored version with this number.")
		}
		if err != nil {
			return nil, err
		}
		if declaration, err = cpStoredDeclaration(text); err != nil {
			return nil, err
		}
	}
	return q.cpProject(map[string]any{"pipeline": declaration, "metadata": map[string]any{
		"pipelineArn": arn, "created": r.Document["created"], "updated": r.Document["updated"]}})
}

func cpUpdate(q *request) (map[string]any, error) {
	pipeline := cpObject(q.input["pipeline"])
	arn := q.cpARN(cpText(pipeline["name"]))
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if err := q.cpPassChecks(pipeline); err != nil {
		return nil, err
	}
	var stored map[string]any
	err := q.cpCommit(func(tx *sql.Tx) error {
		r, err := findARN(tx, "codepipeline", arn)
		if errors.Is(err, sql.ErrNoRows) {
			// UpdatePipeline models no not-found exception.
			return invalid("The pipeline does not exist in this Region.")
		}
		if err != nil {
			return err
		}
		version, ok := cpInt(r.Document["version"])
		if !ok || version < 1 {
			return errors.New("stored pipeline has no version")
		}
		// Resolve deadlines under the old declaration before cancelling
		// the executions that are still waiting or inside a stage.
		if err := q.cpAdvance(tx, r); err != nil {
			return err
		}
		previous, err := json.Marshal(r.Document)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_codepipeline_versions(pipeline,version,declaration) VALUES(?,?,?)", arn, version, string(previous))); err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_codepipeline_versions WHERE pipeline=? AND version<=?", arn, version-cpKeptVersions); err != nil {
			return err
		}
		next := map[string]any{}
		for key, value := range pipeline {
			next[key] = value
		}
		if _, sent := next["executionMode"]; !sent {
			next["executionMode"] = "SUPERSEDED"
		}
		next["version"], next["created"], next["updated"] = version+1, r.Document["created"], q.now().Format(time.RFC3339Nano)
		r.Document = next
		if err := updateRow(tx, r); err != nil {
			return err
		}
		// The definition changed: waiting executions are cancelled now, an
		// execution inside a stage once its open approvals complete.
		now := q.now().UnixMilli()
		if _, err := tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_executions SET status='Cancelled',place='done',update_ms=? WHERE pipeline=? AND place='waiting'", now, arn); err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_executions SET ending='cancel' WHERE pipeline=? AND place='stage' AND ending=''", arn); err != nil {
			return err
		}
		stored = next
		return q.cpPruneHistory(tx, arn)
	})
	if err != nil {
		return nil, err
	}
	return q.cpProject(map[string]any{"pipeline": stored})
}
