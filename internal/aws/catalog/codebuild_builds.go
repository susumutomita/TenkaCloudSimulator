package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// AWS CodeBuild builds. A project stays a generic catalog row; its builds
// live in aws_codebuild_builds. A build row holds the interpreted buildspec
// (see codebuild_buildspec.go) and the instant it started, and every read
// evaluates it against the engine clock. Nothing runs in the background.

const codeBuildSchema = `CREATE TABLE IF NOT EXISTS aws_codebuild_builds(
 region TEXT NOT NULL, id TEXT NOT NULL, project TEXT NOT NULL, project_seq INTEGER NOT NULL,
 number INTEGER NOT NULL, start_ms INTEGER NOT NULL, end_ms INTEGER NOT NULL, stop_ms INTEGER,
 timeout_min INTEGER NOT NULL, plan TEXT NOT NULL, snapshot TEXT NOT NULL,
 token TEXT NOT NULL, fingerprint TEXT NOT NULL,
 PRIMARY KEY(region, id), UNIQUE(region, project_seq, number));
CREATE INDEX IF NOT EXISTS aws_codebuild_builds_token ON aws_codebuild_builds(region, token);
CREATE TABLE IF NOT EXISTS aws_codebuild_deleted_tokens(
 region TEXT NOT NULL, token_hash BLOB NOT NULL, expires_ms INTEGER NOT NULL,
 PRIMARY KEY(region, token_hash));
CREATE INDEX IF NOT EXISTS aws_codebuild_deleted_expiry ON aws_codebuild_deleted_tokens(region, expires_ms);
CREATE TABLE IF NOT EXISTS aws_codebuild_numbers(
 region TEXT NOT NULL, project_seq INTEGER NOT NULL, next INTEGER NOT NULL,
 PRIMARY KEY(region, project_seq));`

const (
	codeBuildModel = "codebuild"
	// cbPage is the documented page size of ListBuilds and ListBuildsForProject.
	cbPage = 100
	// cbRetention is the documented time a build's history is retained
	// ("1 year"), counted here as 365 days from the end of the build.
	cbRetention = 365 * 24 * time.Hour
	// cbToken is the documented validity of a StartBuild idempotencyToken.
	cbToken = 5 * time.Minute
	// cbMaxBuilds bounds the builds stored in one Region. It is a simulator
	// limit, not an AWS quota.
	cbMaxBuilds = 1000
	// Delegated generations have a separate budget independent of retained history.
	cbMaxDelegatedGenerations = 1000
	cbColumns                 = "id, project, project_seq, number, start_ms, end_ms, stop_ms, timeout_min, plan, snapshot, token, fingerprint"
)

var (
	// cbBuildID is a build ID: the project name, a colon and a UUID.
	cbBuildID = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9\-_]{1,149}):([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)
	// cbStartMembers are the StartBuild members the fixture honours.
	cbStartMembers = []string{"projectName", "buildspecOverride", "timeoutInMinutesOverride", "idempotencyToken", "logsConfigOverride", "environmentVariablesOverride"}
	// cbEnvironmentMembers are the environment members a fixture build may carry.
	cbEnvironmentMembers = []string{"type", "image", "computeType", "environmentVariables", "privilegedMode", "imagePullCredentialsType"}
	// cbUnservedMembers are the project members that no build can honour.
	cbUnservedMembers = []string{"secondarySources", "secondarySourceVersions", "secondaryArtifacts", "sourceVersion", "vpcConfig", "fileSystemLocations"}
)

func cbInvalid(format string, args ...any) error {
	f := invalid(format, args...)
	f.code = "InvalidInputException"
	return f
}

func cbNotFound(format string, args ...any) error {
	f := invalid(format, args...)
	f.kind, f.code = "notfound", "ResourceNotFoundException"
	return f
}

// cbProjectCheck validates concurrentBuildLimit when a project is written,
// because StartBuild counts against it. The model gives the member no range;
// UpdateProject documents -1 as "remove this limit".
func cbProjectCheck(update bool) func(map[string]any) error {
	return func(input map[string]any) error {
		value, sent := input["concurrentBuildLimit"]
		if !sent {
			return nil
		}
		limit, _ := Number(value)
		if limit >= 1 || update && limit == -1 {
			return nil
		}
		if update {
			return cbInvalid("concurrentBuildLimit must be at least 1, or -1 to remove the limit.")
		}
		return cbInvalid("concurrentBuildLimit must be at least 1.")
	}
}

// cbProjectMerged removes the limit an update set to -1.
func cbProjectMerged(document, supplied map[string]any) error {
	if limit, ok := Number(supplied["concurrentBuildLimit"]); ok && limit == -1 {
		delete(document, "concurrentBuildLimit")
	}
	return nil
}

// cbPassRole requires iam:PassRole on the serviceRole a project is created or
// updated with, as the service authorization reference lists it as a dependent
// action of CreateProject and UpdateProject (condition iam:PassedToService
// codebuild.amazonaws.com, which the simulator does not evaluate). It runs
// before any write and outside the store transaction.
func (q *request) cbPassRole() error {
	role := dataText(q.input["serviceRole"])
	if role == "" {
		return nil
	}
	if !strings.HasPrefix(role, "arn:") {
		role = "arn:aws:iam::" + q.e.cfg.Account + ":role/" + role
	}
	return q.authorizeAction("iam:PassRole", role)
}

// cbControl reports whether a text holds a C0 or C1 control character or
// DEL. A buildspec may hold line breaks and tabs; no other StartBuild text may.
func cbControl(text string, buildspec bool) bool {
	for _, r := range text {
		if buildspec && (r == '\n' || r == '\r' || r == '\t') {
			continue
		}
		if r < 0x20 || r >= 0x7f && r <= 0x9f {
			return true
		}
	}
	return false
}

// cbControlMember names the first member below value whose text holds a
// control character. The accepted StartBuild members hold only text and
// structures of text (logsConfigOverride) or lists of variables.
func cbControlMember(path string, value any) string {
	switch v := value.(type) {
	case string:
		if cbControl(v, path == "buildspecOverride") {
			return path
		}
	case []any:
		for _, item := range v {
			if found := cbControlMember(path, item); found != "" {
				return found
			}
		}
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if found := cbControlMember(path+"."+key, v[key]); found != "" {
				return found
			}
		}
	}

	return ""
}

// cbStartCheck refuses every StartBuild member the fixture would ignore, and
// text with control characters, which nothing stores.
func cbStartCheck(input map[string]any) error {
	var unsupported []string
	for member := range input {
		if !slices.Contains(cbStartMembers, member) {
			unsupported = append(unsupported, member)
		}
	}
	if len(unsupported) > 0 {
		sort.Strings(unsupported)
		return cbInvalid("%s is not supported by the simulator: only buildspecOverride, timeoutInMinutesOverride, logsConfigOverride, idempotencyToken and the worker's environmentVariablesOverride are supported.", strings.Join(unsupported, ", "))
	}
	for _, member := range cbStartMembers {
		if found := cbControlMember(member, input[member]); found != "" {
			return cbInvalid("%s must not contain control characters.", found)
		}
	}
	return nil
}

// cbIDsCheck refuses a build ID that names no project, before authorization
// needs the project name inside it.
func cbIDsCheck(input map[string]any) error {
	ids, _ := input["ids"].([]any)
	if id, single := input["id"].(string); single {
		ids = []any{id}
	}
	for _, id := range ids {
		if !cbBuildID.MatchString(dataText(id)) {
			return cbInvalid("Invalid build ID provided: a build ID is <project-name>:<build-uuid>.")
		}
	}
	return nil
}

type cbBuild struct {
	id, project string
	projectSeq  int64
	number      int64
	start, end  int64
	stop        sql.NullInt64
	timeout     int64
	plan        cbPlan
	snapshot    map[string]any
	token       string
	fingerprint string
	// run is the course of a container build, which has no plan.
	run *cbRun
}

func (b *cbBuild) view(now int64) cbView {
	stop := int64(-1)
	if b.stop.Valid {
		stop = b.stop.Int64
	}
	if b.run != nil {
		return b.run.view(b.end, stop, now)
	}
	v := cbTimeline(b.start, b.plan, b.timeout, stop, now)
	if source, ok := b.snapshot["source"].(map[string]any); ok && dataText(source["type"]) == "S3" {
		phase := cbPhaseView{kind: "DOWNLOAD_SOURCE", status: "SUCCEEDED", start: b.start, end: b.start}
		if b.plan[0].SourceError != "" {
			phase.status = "FAILED"
			phase.failed = b.plan[0].SourceError
			v.phases = v.phases[:1]
			v.status = "FAILED"
		}
		v.phases = slices.Insert(v.phases, 1, phase)
	}
	return v
}

func cbScan(s scanner) (*cbBuild, error) {
	var b cbBuild
	var plan, snapshot string
	if err := s.Scan(&b.id, &b.project, &b.projectSeq, &b.number, &b.start, &b.end, &b.stop, &b.timeout, &plan, &snapshot, &b.token, &b.fingerprint); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(strings.NewReader(snapshot))
	decoder.UseNumber()
	if err := decoder.Decode(&b.snapshot); err != nil || b.snapshot == nil {
		return nil, errors.New("stored CodeBuild build snapshot is corrupt; preserved for explicit repair")
	}
	if strings.HasPrefix(plan, "{") {
		if err := json.Unmarshal([]byte(plan), &b.run); err != nil || b.timeout < 1 || b.end > b.run.latest(b.start, b.timeout) {
			return nil, errors.New("stored CodeBuild build plan is corrupt; preserved for explicit repair")
		}
		return &b, nil
	}
	if err := json.Unmarshal([]byte(plan), &b.plan); err != nil || b.timeout < 1 || b.end != cbNaturalEnd(b.start, b.plan, b.timeout) {
		return nil, errors.New("stored CodeBuild build plan is corrupt; preserved for explicit repair")
	}
	for _, phase := range b.plan {
		if phase.Seconds < 0 {
			return nil, errors.New("stored CodeBuild build plan is corrupt; preserved for explicit repair")
		}
	}
	return &b, nil
}

// cbLive is the SQL condition of a build whose history is still retained at
// the bound instant.
const cbLive = "COALESCE(stop_ms, end_ms) + ? > ?"

func cbFind(db querier, region, id string, now int64) (*cbBuild, error) {
	return cbScan(db.QueryRow("SELECT "+cbColumns+" FROM aws_codebuild_builds WHERE region=? AND id=? AND "+cbLive, region, id, cbRetention.Milliseconds(), now))
}

func (q *request) cbProjectARN(name string) string {
	return "arn:aws:codebuild:" + q.region + ":" + q.e.cfg.Account + ":project/" + name
}

func (q *request) cbBuildARN(id string) string {
	return "arn:aws:codebuild:" + q.region + ":" + q.e.cfg.Account + ":build/" + id
}

func cbTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

// cbRender is the official Build structure of a build at now.
func (q *request) cbRender(b *cbBuild, now int64) map[string]any {
	view := b.view(now)
	out := map[string]any{
		"id": b.id, "arn": q.cbBuildARN(b.id), "buildNumber": b.number, "projectName": b.project,
		"startTime": cbTime(b.start), "currentPhase": view.current, "buildStatus": view.status,
		"buildComplete": view.complete, "timeoutInMinutes": b.timeout,
	}
	for member, value := range b.snapshot {
		out[member] = value
	}
	if b.run != nil {
		out["exportedEnvironmentVariables"] = append([]any{}, b.run.Exported...)
		if b.run.Artifacts != nil {
			out["artifacts"] = b.run.Artifacts
		}
	}
	phases := make([]any, 0, len(view.phases)+1)
	for _, phase := range view.phases {
		item := map[string]any{"phaseType": phase.kind, "phaseStatus": phase.status, "startTime": cbTime(phase.start)}
		if phase.status != "IN_PROGRESS" {
			item["endTime"] = cbTime(phase.end)
			item["durationInSeconds"] = (phase.end - phase.start) / 1000
		}
		if phase.failed != "" {
			code, msg := "COMMAND_EXECUTION_ERROR", "Error while executing command: "+phase.failed+". Reason: exit status "+cbExitStatus(phase.failed)
			if phase.failed == cbWorkerFailure || phase.kind == "DOWNLOAD_SOURCE" || phase.kind == "INSTALL" && phase.failed == errBuildRuntime.Error() {
				code, msg = "CLIENT_ERROR", phase.failed
			}
			item["contexts"] = []any{map[string]any{"statusCode": code, "message": msg}}
		}
		if phase.code != "" {
			item["contexts"] = []any{map[string]any{"statusCode": phase.code, "message": phase.message}}
		}
		phases = append(phases, item)
	}
	if view.complete {
		out["endTime"] = cbTime(view.end)
		phases = append(phases, map[string]any{"phaseType": "COMPLETED", "startTime": cbTime(view.end)})
	}
	out["phases"] = phases
	return out
}

// cbOutput projects a handler result onto the official output shape, so
// timestamps and numbers leave in the protocol's wire types.
func (q *request) cbOutput(out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("invalid CodeBuild output")
	}
	return value.(map[string]any), nil
}

// cbWrite runs one write transaction bound to the request: a canceled
// request commits nothing.
func (q *request) cbWrite(change func(*sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := change(tx); err != nil {
		return err
	}
	if err := q.ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

// cbSettings is what one build takes from its project and its request.
type cbSettings struct {
	guest     *cbNodeJob
	container *cbContainerJob
	plan      cbPlan
	timeout   int64
	queued    int64 // queuedTimeoutInMinutes
	limit     int64 // concurrentBuildLimit, 0 when the project has none
	snapshot  map[string]any
}

// MaxBuildMinutes is the longest timeout of a build, from the model.
const MaxBuildMinutes = 2160

// limits reads the timeout and the concurrency limit of a build. A value it
// cannot use is named with the reason.
func (settings *cbSettings) limits(project, input map[string]any) (member, reason string) {
	// The documented default is 60 minutes; the model bounds the timeout to
	// 5..2160 minutes on every write, so only a damaged row is outside it.
	timeout, ok := float64(60), true
	if stored, set := project["timeoutInMinutes"]; set {
		timeout, ok = Number(stored)
	}
	if override, sent := input["timeoutInMinutesOverride"]; sent {
		timeout, ok = Number(override)
	}
	if settings.timeout = int64(timeout); !ok || float64(settings.timeout) != timeout || settings.timeout < 5 || settings.timeout > MaxBuildMinutes {
		return "timeoutInMinutes", "is stored outside 5 to 2160 minutes; update the project with a valid timeout"
	}
	// The model bounds this one to 5..480 minutes; 480 is the documented default.
	settings.queued = cbMaxQueuedMinutes
	if stored, set := project["queuedTimeoutInMinutes"]; set {
		queued, ok := Number(stored)
		if settings.queued = int64(queued); !ok || float64(settings.queued) != queued || settings.queued < 5 || settings.queued > cbMaxQueuedMinutes {
			return "queuedTimeoutInMinutes", "is stored outside 5 to 480 minutes; update the project with a valid timeout"
		}
	}
	if limit, set := project["concurrentBuildLimit"]; set {
		n, _ := Number(limit)
		if settings.limit = int64(n); n < 1 {
			// A row stored before the limit was validated on write.
			return "concurrentBuildLimit", "is stored as a value below 1; update the project with a limit of at least 1, or -1 to remove it"
		}
	}
	return "", ""
}

// keep adds the project members that a build reports unchanged.
func (settings *cbSettings) keep(project map[string]any) {
	for _, member := range []string{"serviceRole", "queuedTimeoutInMinutes", "encryptionKey", "cache"} {
		if value, set := project[member]; set {
			settings.snapshot[member] = value
		}
	}
}

// cbUnservedMember names a filled project member that no build honours.
func cbUnservedMember(project map[string]any) string {
	for _, member := range cbUnservedMembers {
		if cbFilled(project[member]) {
			return member
		}
	}
	if retries, _ := Number(project["autoRetryLimit"]); retries != 0 {
		return "autoRetryLimit"
	}
	return ""
}

func cbFilled(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

// cbFixture checks that the stored project and the request describe a build
// the simulator can really run, and returns that build's settings. A project
// outside the fixture is refused by naming the member that puts it there.
func cbFixture(project, input map[string]any, allowS3, workerLogs bool) (*cbSettings, error) {
	refuse := func(member, reason string) (*cbSettings, error) {
		return nil, cbInvalid("The simulator cannot run a build of this project: %s %s.", member, reason)
	}
	source, _ := project["source"].(map[string]any)
	s3 := dataText(source["type"]) == "S3" && allowS3
	if s3 {
		if !cbSourceLocation(dataText(source["location"])) {
			return refuse("source.location", "must name a supported bucket/object key")
		}
		for member := range source {
			if member == "insecureSsl" && source[member] == false {
				continue
			}
			if member != "type" && member != "location" && member != "buildspec" {
				return refuse("source."+member, "is unsupported for S3")
			}
		}
	} else if dataText(source["type"]) != "NO_SOURCE" {
		return refuse("source.type", "must be NO_SOURCE, because no source is downloaded")
	}
	if auth, _ := source["auth"].(map[string]any); dataText(auth["type"]) == "SECRETS_MANAGER" {
		return refuse("source.auth", "names a Secrets Manager secret, which the simulator cannot resolve")
	}
	for _, member := range cbUnservedMembers {
		if cbFilled(project[member]) {
			return refuse(member, "is set, and the simulator has no source, artifact store, VPC or file system for a build")
		}
	}
	if retries, _ := Number(project["autoRetryLimit"]); retries != 0 {
		return refuse("autoRetryLimit", "is set, and builds are not retried")
	}
	if artifacts, _ := project["artifacts"].(map[string]any); dataText(artifacts["type"]) != "NO_ARTIFACTS" {
		return refuse("artifacts.type", "must be NO_ARTIFACTS, because no artifact is uploaded")
	}
	if cache, set := project["cache"].(map[string]any); set && dataText(cache["type"]) != "NO_CACHE" {
		return refuse("cache.type", "must be NO_CACHE, because nothing is cached")
	}
	environment, _ := project["environment"].(map[string]any)
	if kind := dataText(environment["type"]); kind != "LINUX_CONTAINER" && kind != "ARM_CONTAINER" {
		return refuse("environment.type", "must be LINUX_CONTAINER or ARM_CONTAINER, the environments whose shell has the commands the simulator runs")
	}
	members := make([]string, 0, len(environment))
	for member := range environment {
		members = append(members, member)
	}
	sort.Strings(members)
	for _, member := range members {
		if !slices.Contains(cbEnvironmentMembers, member) {
			return refuse("environment."+member, "is set, and no image is pulled and no compute is provisioned")
		}
	}
	variables, _ := environment["environmentVariables"].([]any)
	for _, item := range variables {
		variable, _ := item.(map[string]any)
		if kind := dataText(variable["type"]); kind != "" && kind != "PLAINTEXT" {
			return refuse("environment.environmentVariables", "holds a "+kind+" variable, which the simulator cannot resolve")
		}
	}
	logs, _ := project["logsConfig"].(map[string]any)
	if override, sent := input["logsConfigOverride"].(map[string]any); sent {
		logs = override
	}
	cloudWatch, _ := logs["cloudWatchLogs"].(map[string]any)
	if dataText(cloudWatch["status"]) != "DISABLED" && !(workerLogs && s3 && logs == nil) {
		return refuse("logsConfig.cloudWatchLogs.status", "must be DISABLED (CloudWatch Logs are enabled by default), because no build log is delivered")
	}
	if s3, set := logs["s3Logs"].(map[string]any); set && dataText(s3["status"]) != "DISABLED" {
		return refuse("logsConfig.s3Logs.status", "must be DISABLED, because no build log is delivered")
	}
	buildspec := dataText(source["buildspec"])
	if override := dataText(input["buildspecOverride"]); override != "" {
		buildspec = override
	}
	var plan cbPlan
	if !s3 {
		var err error
		plan, err = cbParseBuildspec(buildspec)
		if err != nil {
			return refuse("the buildspec", "is outside what the simulator runs: "+err.Error())
		}
	}
	settings := &cbSettings{plan: plan}
	if member, reason := settings.limits(project, input); member != "" {
		return refuse(member, reason)
	}
	built := map[string]any{}
	for member, value := range source {
		built[member] = value
	}
	built["buildspec"] = buildspec
	settings.snapshot = map[string]any{"source": built, "environment": environment, "logs": logs}
	settings.keep(project)
	return settings, nil
}

// cbSettle selects how a build runs. The operator enables containers for all
// builds or for none, so the same project never runs in two ways.
func (q *request) cbSettle(project map[string]any) (*cbSettings, error) {
	if containers := q.e.cfg.BuildContainers; containers != nil {
		return cbContainerBuild(project, q.input, q.cbPipeline, containers)
	}
	if _, override := q.input["environmentVariablesOverride"]; override && q.e.cfg.BuildRunner == nil {
		return nil, cbInvalid("environmentVariablesOverride is not supported without a configured worker.")
	}
	workerLogs := q.e.cfg.BuildRunner != nil && q.e.cfg.CodeBuildLogs != nil
	return cbFixture(project, q.input, q.e.cfg.CodeBuildSource != nil, workerLogs)
}

// cbAdmission is a build that a transaction admits. Once the transaction has
// committed, cbLaunch runs a container build. If it did not, cbForget gives the
// reserved place back.
type cbAdmission struct {
	build     *cbBuild
	job       *cbNodeJob
	container *cbContainerJob
	reserved  string
	startLog  func(context.Context)
	// done runs after the end of a container build was stored.
	done func()
}

func (q *request) cbForget(admission *cbAdmission) {
	if admission.reserved != "" {
		q.e.cfg.BuildContainers.release(admission.reserved)
	}
}

// cbAdmit checks a new build of a project and stores it.
func (q *request) cbAdmit(tx *sql.Tx, admission *cbAdmission, name, token, sum string, now int64) error {
	project, err := q.cbLookupProject(tx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return cbNotFound("The project %s does not exist.", name)
	}
	if err != nil {
		return err
	}
	settings, err := q.cbSettle(project.Document)
	if err != nil {
		return err
	}
	// A native project can be retired from its authoritative local row.
	// An empty history says nothing about a delegated project's lifetime.
	if _, err := tx.Exec("DELETE FROM aws_codebuild_builds WHERE region=? AND NOT ("+cbLive+")", q.region, cbRetention.Milliseconds(), now); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM aws_codebuild_numbers WHERE region=? AND project_seq>0 AND project_seq NOT IN (SELECT seq FROM aws_catalog_resources WHERE service=? AND region=? AND kind='project')",
		q.region, codeBuildModel, q.region); err != nil {
		return err
	}
	if project.Seq < 0 {
		var others int
		if err := tx.QueryRow("SELECT count(*) FROM aws_codebuild_numbers WHERE region=? AND project_seq<0 AND project_seq<>?", q.region, project.Seq).Scan(&others); err != nil {
			return err
		}
		if others >= cbMaxDelegatedGenerations {
			return &fault{kind: "limit", code: "AccountLimitExceededException", message: "The simulator retains counters for at most 1000 delegated project generations per Region."}
		}
	}
	var kept, running int64
	if err := tx.QueryRow("SELECT count(*), COALESCE(sum(project_seq=? AND stop_ms IS NULL AND end_ms > max(start_ms, ?)), 0) FROM aws_codebuild_builds WHERE region=?", project.Seq, now, q.region).Scan(&kept, &running); err != nil {
		return err
	}
	if settings.limit > 0 && running >= settings.limit {
		return &fault{kind: "limit", code: "AccountLimitExceededException", message: "The project already runs as many builds as its concurrentBuildLimit allows."}
	}
	if kept >= cbMaxBuilds {
		return &fault{kind: "limit", code: "AccountLimitExceededException", message: "The simulator stores at most 1000 builds per Region; delete builds with BatchDeleteBuilds."}
	}
	container := settings.container
	if container == nil {
		if err := q.cbDownload(tx, settings); err != nil {
			return err
		}
	}
	job := settings.guest
	if _, override := q.input["environmentVariablesOverride"]; override && container == nil && job == nil && settings.plan[0].SourceError == "" {
		return cbInvalid("environmentVariablesOverride is not supported for this buildspec.")
	}
	uuid := newID("uuid", "")
	build := &cbBuild{id: name + ":" + uuid, project: name, projectSeq: project.Seq, start: now, timeout: settings.timeout,
		plan: settings.plan, snapshot: settings.snapshot, token: token, fingerprint: sum}
	build.end = cbNaturalEnd(now, build.plan, build.timeout)
	admission.build, admission.job, admission.container = build, job, container
	logs, _ := build.snapshot["logs"].(map[string]any)
	if container != nil {
		waits, err := q.e.cfg.BuildContainers.reserve(q.ctx, build.id)
		if err != nil {
			return err
		}
		admission.reserved = build.id
		build.snapshot["logs"] = cbContainerLogs(logs, name, uuid)
		build.end = now + build.timeout*60000
		build.run = &cbRun{Phases: []cbRunPhase{{Kind: "SUBMITTED", Status: "SUCCEEDED", Start: now, End: now}, {Kind: "QUEUED", Status: "SUCCEEDED", Start: now, End: now}}}
		if waits {
			build.end = now + settings.queued*60000
			build.run.Phases[1] = cbRunPhase{Kind: "QUEUED", Status: "IN_PROGRESS", Start: now}
		}
	} else if logs == nil {
		if job == nil && settings.plan[0].SourceError == "" {
			return cbInvalid("Default build logs require an isolated worker build.")
		}
		delete(build.snapshot, "logs")
		if job != nil {
			build.snapshot["logs"] = map[string]any{
				"groupName": "/aws/codebuild/" + name, "streamName": uuid,
				"cloudWatchLogs": map[string]any{"status": "ENABLED"},
			}
			admission.startLog, err = q.cbPrepareLog(q.ctx, tx, build, "IN_PROGRESS")
			if err != nil {
				return err
			}
			if admission.startLog == nil {
				return cbInvalid("The service role cannot deliver the default build log to local CloudWatch Logs.")
			}
		}
	}
	if err := tx.QueryRow("INSERT INTO aws_codebuild_numbers(region, project_seq, next) VALUES(?,?,2) ON CONFLICT(region, project_seq) DO UPDATE SET next=next+1 RETURNING next-1", q.region, project.Seq).Scan(&build.number); err != nil {
		return err
	}
	plan, err := json.Marshal(build.plan)
	if build.run != nil {
		plan, err = json.Marshal(build.run)
	}
	if err != nil {
		return err
	}
	snapshot, err := json.Marshal(stored(build.snapshot))
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO aws_codebuild_builds("+cbColumns+", region) VALUES(?,?,?,?,?,?,NULL,?,?,?,?,?,?)",
		build.id, build.project, build.projectSeq, build.number, build.start, build.end, build.timeout, string(plan), string(snapshot), build.token, build.fingerprint, q.region)
	return err
}

func cbStartBuild(q *request) (map[string]any, error) {
	name := dataText(q.input["projectName"])
	if err := q.authorize(q.cbProjectARN(name)); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	token := dataText(q.input["idempotencyToken"])
	sum := fingerprint(q.input, "idempotencyToken")
	var admission cbAdmission
	err := q.cbWrite(func(tx *sql.Tx) error {
		if token != "" {
			replayed, err := cbScan(tx.QueryRow("SELECT "+cbColumns+" FROM aws_codebuild_builds WHERE region=? AND token=? AND start_ms > ? ORDER BY start_ms DESC, id LIMIT 1", q.region, token, now-cbToken.Milliseconds()))
			if err == nil {
				if replayed.fingerprint != sum {
					return cbInvalid("The idempotencyToken was used within the last 5 minutes with different parameters.")
				}
				admission.build = replayed
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		// A history deletion removes the payload, not the original five-minute
		// deduplication window. Do not fetch S3 or run a job on a deleted token.
		if _, err := tx.Exec("DELETE FROM aws_codebuild_deleted_tokens WHERE region=? AND expires_ms<=?", q.region, now); err != nil {
			return err
		}
		if token != "" {
			hash := sha256.Sum256([]byte(token))
			var deleted bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM aws_codebuild_deleted_tokens WHERE region=? AND token_hash=?)", q.region, hash[:]).Scan(&deleted); err != nil {
				return err
			}
			if deleted {
				return cbInvalid("The idempotencyToken refers to a deleted build and is still within its 5 minute validity window.")
			}
			var reservations int
			if err := tx.QueryRow(`SELECT (SELECT count(*) FROM aws_codebuild_deleted_tokens WHERE region=?)
                  + (SELECT count(*) FROM aws_codebuild_builds WHERE region=? AND token<>'' AND start_ms>?)`, q.region, q.region, now-cbToken.Milliseconds()).Scan(&reservations); err != nil {
				return err
			}
			if reservations >= cbMaxBuilds {
				return &fault{kind: "limit", code: "AccountLimitExceededException", message: "The simulator allows up to 1000 active idempotency tokens per Region."}
			}
		}
		return q.cbAdmit(tx, &admission, name, token, sum, now)
	})
	if err != nil {
		q.cbForget(&admission)
		return nil, err
	}
	build := admission.build
	if admission.container != nil {
		// The build goes on without this request.
		q.cbLaunch(&admission)
	}
	if job := admission.job; job != nil {
		// Persist admission and release the SQLite transaction before guest work.
		// Only the creating request has a job. Replays only see the stored row.
		workerCtx, cancel := context.WithTimeout(context.WithoutCancel(q.ctx), 16*time.Second)
		defer cancel()
		if admission.startLog != nil {
			admission.startLog(workerCtx)
		}
		if err := q.cbExecute(workerCtx, build, job); err != nil {
			return nil, err
		}
		now = q.now().UnixMilli()
	}
	return q.cbOutput(map[string]any{"build": q.cbRender(build, now)})
}

// cbAuthorizeIDs authorizes every project named by the build IDs, in request
// order, and returns the distinct IDs.
func (q *request) cbAuthorizeIDs() ([]string, error) {
	var ids, projects []string
	for _, item := range q.input["ids"].([]any) {
		id := dataText(item)
		if slices.Contains(ids, id) {
			continue
		}
		ids = append(ids, id)
		project := cbBuildID.FindStringSubmatch(id)[1]
		if slices.Contains(projects, project) {
			continue
		}
		projects = append(projects, project)
		if err := q.authorize(q.cbProjectARN(project)); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func cbBatchGetBuilds(q *request) (map[string]any, error) {
	ids, err := q.cbAuthorizeIDs()
	if err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	builds, missing := []any{}, []any{}
	for _, id := range ids {
		build, err := cbFind(q.e.store.db, q.region, id, now)
		if errors.Is(err, sql.ErrNoRows) {
			missing = append(missing, id)
			continue
		}
		if err != nil {
			return nil, err
		}
		builds = append(builds, q.cbRender(build, now))
	}
	out := map[string]any{"builds": builds}
	if len(missing) > 0 {
		out["buildsNotFound"] = missing
	}
	return q.cbOutput(out)
}

func cbStopBuild(q *request) (map[string]any, error) {
	id := dataText(q.input["id"])
	if err := q.authorize(q.cbProjectARN(cbBuildID.FindStringSubmatch(id)[1])); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	var build *cbBuild
	stopped := false
	err := q.cbWrite(func(tx *sql.Tx) error {
		var err error
		if build, err = cbFind(tx, q.region, id, now); errors.Is(err, sql.ErrNoRows) {
			return cbNotFound("The build %s does not exist.", id)
		}
		if err != nil || build.view(now).complete {
			// A build that already ended, or was stopped, keeps its final
			// status whatever the engine clock reads.
			return err
		}
		// A build reads as running only before its end, at an instant no
		// earlier than its start, so the stop falls inside the build.
		build.stop = sql.NullInt64{Int64: max(now, build.start), Valid: true}
		if err := exactlyOne(tx.Exec("UPDATE aws_codebuild_builds SET stop_ms=? WHERE region=? AND id=? AND stop_ms IS NULL", build.stop.Int64, q.region, id)); err != nil {
			return err
		}
		stopped = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if stopped && build.run != nil {
		q.e.cfg.BuildContainers.stop(id)
	} else if stopped {
		q.cbTerminalLog(q.ctx, build, "STOPPED")
	}
	return q.cbOutput(map[string]any{"build": q.cbRender(build, now)})
}

func cbBatchDeleteBuilds(q *request) (map[string]any, error) {
	ids, err := q.cbAuthorizeIDs()
	if err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	deleted, kept := []any{}, []any{}
	err = q.cbWrite(func(tx *sql.Tx) error {
		var missing []string
		for _, id := range ids {
			build, err := cbFind(tx, q.region, id, now)
			if errors.Is(err, sql.ErrNoRows) {
				missing = append(missing, id)
				continue
			}
			if err != nil {
				return err
			}
			if !build.view(now).complete {
				kept = append(kept, map[string]any{"id": q.cbBuildARN(id), "statusCode": "BUILD_IN_PROGRESS"})
				continue
			}
			if expires := build.start + cbToken.Milliseconds(); build.token != "" && expires > now {
				hash := sha256.Sum256([]byte(build.token))
				if err := exactlyOne(tx.Exec(`INSERT INTO aws_codebuild_deleted_tokens(region, token_hash, expires_ms) VALUES(?,?,?)
					ON CONFLICT(region, token_hash) DO UPDATE SET expires_ms=max(expires_ms, excluded.expires_ms)`, q.region, hash[:], expires)); err != nil {
					return err
				}
			}
			if err := exactlyOne(tx.Exec("DELETE FROM aws_codebuild_builds WHERE region=? AND id=?", q.region, id)); err != nil {
				return err
			}
			deleted = append(deleted, q.cbBuildARN(id))
		}
		if len(missing) > 0 {
			return cbInvalid("No build was deleted, because these builds do not exist: %s.", strings.Join(missing, ", "))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if len(deleted) > 0 {
		out["buildsDeleted"] = deleted
	}
	if len(kept) > 0 {
		out["buildsNotDeleted"] = kept
	}
	return q.cbOutput(out)
}

// cbCursor is the pagination token of a string-keyed list: the digest that
// binds it to the operation, Region and scope, then the last listed key.
func cbCursor(op, region, scope, last string) string {
	return pageDigest(op, region, scope) + hex.EncodeToString([]byte(last))
}

func cbCursorAfter(token, op, region, scope string) (string, bool) {
	if len(token) <= 16 || token[:16] != pageDigest(op, region, scope) {
		return "", false
	}
	last, err := hex.DecodeString(token[16:])
	return string(last), err == nil && token[16:] == hex.EncodeToString(last)
}

func cbListBuilds(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	// The API reference states no default order; newest-first is what
	// ListBuildsForProject documents, so DESCENDING is the simulator's choice.
	order, compare := "DESCENDING", "<"
	if dataText(q.input["sortOrder"]) == "ASCENDING" {
		order, compare = "ASCENDING", ">"
	}
	query := "SELECT id FROM aws_codebuild_builds WHERE region=? AND " + cbLive
	args := []any{q.region, cbRetention.Milliseconds(), q.now().UnixMilli()}
	if token := dataText(q.input["nextToken"]); token != "" {
		last, ok := cbCursorAfter(token, q.op.Name, q.region, order)
		if !ok {
			return nil, cbInvalid("The nextToken is not valid for this request.")
		}
		query += " AND id " + compare + " ?"
		args = append(args, last)
	}
	ids, err := cbIDs(q.e.store.db, query+" ORDER BY id "+strings.TrimSuffix(order, "ENDING")+" LIMIT ?", append(args, cbPage+1)...)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"ids": ids}
	if len(ids) > cbPage {
		out["ids"] = ids[:cbPage]
		out["nextToken"] = cbCursor(q.op.Name, q.region, order, ids[cbPage-1].(string))
	}
	return q.cbOutput(out)
}

func cbIDs(db querier, query string, args ...any) ([]any, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []any{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func cbListBuildsForProject(q *request) (map[string]any, error) {
	name := dataText(q.input["projectName"])
	if err := q.authorize(q.cbProjectARN(name)); err != nil {
		return nil, err
	}
	// One read transaction, so a project deleted meanwhile reads as missing.
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	project, err := q.cbLookupProject(tx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, cbNotFound("The project %s does not exist.", name)
	}
	if err != nil {
		return nil, err
	}
	where := " FROM aws_codebuild_builds WHERE region=? AND project_seq=? AND project=? AND " + cbLive
	args := []any{q.region, project.Seq, name, cbRetention.Milliseconds(), q.now().UnixMilli()}
	order, sorted := dataText(q.input["sortOrder"]), true
	if order == "" {
		order, sorted = "DESCENDING", false
	}
	if sorted {
		var total int
		if err := tx.QueryRow("SELECT count(*)"+where, args...).Scan(&total); err != nil {
			return nil, err
		}
		if total > cbPage {
			return nil, cbInvalid("sortOrder cannot be set for a project with more than 100 builds.")
		}
	}
	scope := name + "\x00" + strconv.FormatInt(project.Seq, 10) + "\x00" + order
	compare := "<"
	if order == "ASCENDING" {
		compare = ">"
	}
	query := "SELECT id, number" + where
	if token := dataText(q.input["nextToken"]); token != "" {
		after, ok := pageAfter(token, q.op.Name, q.region, scope)
		if !ok {
			return nil, cbInvalid("The nextToken is not valid for this request.")
		}
		query += " AND number " + compare + " ?"
		args = append(args, after)
	}
	rows, err := tx.Query(query+" ORDER BY number "+strings.TrimSuffix(order, "ENDING")+" LIMIT ?", append(args, cbPage+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids, numbers := []any{}, []int64{}
	for rows.Next() {
		var id string
		var number int64
		if err := rows.Scan(&id, &number); err != nil {
			return nil, err
		}
		ids, numbers = append(ids, id), append(numbers, number)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"ids": ids}
	if len(ids) > cbPage {
		out["ids"] = ids[:cbPage]
		out["nextToken"] = pageToken(q.op.Name, q.region, scope, numbers[cbPage-1])
	}
	return q.cbOutput(out)
}
