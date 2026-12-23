package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Amazon Managed Service for Apache Flink (kinesisanalyticsv2): applications,
// their versions and tags. Each application is a stored control-plane record.
// The simulator embeds no Flink engine, so an application is always READY and
// no job, snapshot or application state exists. An in-place runtime upgrade of
// a READY application is a stored change, as AWS documents it. What the
// operations that need a job answer is in flink_operations.go.
// docs/aws-managed-flink.md lists every rule, where it comes from and which
// rules could not be checked.
const flinkModel = "kinesisanalyticsv2"

const flinkSchema = `
CREATE TABLE IF NOT EXISTS aws_flink_applications(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, name TEXT NOT NULL, description TEXT,
 runtime TEXT NOT NULL, mode TEXT, version INTEGER NOT NULL CHECK(version>=1),
 created_ms INTEGER NOT NULL, tags TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, UNIQUE(region,name));
CREATE TABLE IF NOT EXISTS aws_flink_versions(
 arn TEXT NOT NULL REFERENCES aws_flink_applications(arn) ON DELETE CASCADE,
 version INTEGER NOT NULL CHECK(version>=1), role TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(arn,version));
CREATE TABLE IF NOT EXISTS aws_flink_failed_starts(
 arn TEXT NOT NULL REFERENCES aws_flink_applications(arn) ON DELETE CASCADE,
 seq INTEGER NOT NULL, id TEXT NOT NULL, at_ms INTEGER NOT NULL, reason TEXT NOT NULL,
 PRIMARY KEY(arn,seq), UNIQUE(arn,id));`

// flinkPrepare creates the tables and adds the per-version columns to a
// database of an earlier release. A version row without a runtime was written
// before runtime upgrades existed, when an application's runtime never changed,
// so it has the runtime of its application. A version row without code has no
// application code. Start-up writes no row.
func flinkPrepare(db *sql.DB) error {
	if _, err := db.Exec(flinkSchema); err != nil {
		return err
	}
	for _, column := range []string{"runtime", "code"} {
		var present int
		if err := db.QueryRow("SELECT count(*) FROM pragma_table_info('aws_flink_versions') WHERE name=?", column).Scan(&present); err != nil {
			return err
		}
		if present == 0 {
			if _, err := db.Exec("ALTER TABLE aws_flink_versions ADD COLUMN " + column + " TEXT"); err != nil {
				return err
			}
		}
	}
	return nil
}

const (
	// The documented maximum of user-defined tags per application.
	flinkMaxTags = 50
	// Largest ApplicationVersionId the official model allows.
	flinkMaxVersionID = 999999999
	// The documented quota of applications per Region in an account.
	flinkMaxApplications = 100
	// Simulator choices the documentation leaves open, reported in Bounds.
	flinkMaxVersions = 1000
	flinkDefaultPage = 50
)

var flinkARNText = regexp.MustCompile(`^arn:aws:kinesisanalytics:([a-z0-9-]+):([0-9]{12}):(application|snapshot)/([a-zA-Z0-9_.-]+)$`)

// flinkQuerier is satisfied by *sql.DB and *sql.Tx.
type flinkQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

type flinkApp struct {
	ARN, Name, Runtime, Role        string
	Description, Mode               sql.NullString
	Version, CreatedMS, VersionedMS int64
	Code                            *flinkCode
	Tags                            map[string]string
	Seq                             int64
}

func flinkInvalid(format string, args ...any) error {
	return &fault{kind: "validation", code: "InvalidArgumentException", message: fmt.Sprintf(format, args...)}
}

func flinkUnsupported(format string, args ...any) error {
	return &fault{kind: "unsupported", code: "UnsupportedOperationException", message: fmt.Sprintf(format, args...)}
}

func flinkNotFound(format string, args ...any) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf(format, args...)}
}

func flinkConcurrent(format string, args ...any) error {
	return &fault{kind: "stale", code: "ConcurrentModificationException", message: fmt.Sprintf(format, args...)}
}

func flinkTooManyTags() error {
	return &fault{kind: "tags", code: "TooManyTagsException", message: fmt.Sprintf("An application holds at most %d user-defined tags.", flinkMaxTags)}
}

// flinkRefuse names a member that the bounded service would otherwise ignore.
func flinkRefuse(input map[string]any, why string, members ...string) error {
	for _, member := range members {
		if _, ok := input[member]; ok {
			return flinkUnsupported("%s is not supported: %s", member, why)
		}
	}
	return nil
}

const flinkNoConfig = "no Flink job runs in the simulator, so nothing would read it"

// flinkCheckCreate and flinkCheckUpdate hold the input-only refusals. They run
// before authorization and read no state.
func flinkCheckCreate(input map[string]any) error {
	if runtime, _ := input["RuntimeEnvironment"].(string); flinkClosedRuntimes[runtime] != "" {
		return flinkUnsupported("RuntimeEnvironment %s cannot be used for a new application: %s.", runtime, flinkClosedRuntimes[runtime])
	} else if _, given, err := flinkCodeInput(input, "", flinkUnsupported); err != nil {
		return err
	} else if given && !strings.HasPrefix(runtime, "FLINK-") {
		return flinkUnsupported("ApplicationCodeConfiguration is not supported for RuntimeEnvironment %s.", runtime)
	}
	return flinkRefuse(input, flinkNoConfig, "CloudWatchLoggingOptions")
}

// flinkClosedRuntimes are runtimes the pinned model lists but AWS no longer
// accepts for a new application, each with the documented reason and date.
var flinkClosedRuntimes = map[string]string{
	"SQL-1_0":    "AWS stopped creating Kinesis Data Analytics SQL applications on 2025-10-15 and deletes them from 2026-01-27",
	"FLINK-1_6":  "AWS stopped creating applications for Apache Flink 1.6, 1.8 and 1.11 on 2024-11-05",
	"FLINK-1_8":  "AWS stopped creating applications for Apache Flink 1.6, 1.8 and 1.11 on 2024-11-05",
	"FLINK-1_11": "AWS stopped creating applications for Apache Flink 1.6, 1.8 and 1.11 on 2024-11-05",
}

// flinkUpgrade applies the documented in-place version upgrade rules to a
// READY application, the only state the simulator has. The page "Upgrade your
// application to a new Apache Flink version" says "You can update the runtime
// of your applications in READY state to any Flink version" and that no check
// runs until the application starts; "Use in-place version upgrades for Apache
// Flink" says the feature cannot be used with Managed Service for Apache Flink
// Studio. A runtime AWS no longer accepts for new applications is refused as
// a target too. UpdateApplication models no UnsupportedOperationException, so
// the refusal is InvalidArgumentException, the model's error for an input
// value that is not valid; which exception AWS returns is not documented.
func flinkUpgrade(from, to string) error {
	if to == from {
		return nil
	}
	if !strings.HasPrefix(from, "FLINK-") {
		return flinkInvalid("RuntimeEnvironmentUpdate is not supported for an application on %s: in-place version upgrades are only for Apache Flink applications, not Studio or SQL applications.", from)
	}
	if !strings.HasPrefix(to, "FLINK-") {
		return flinkInvalid("RuntimeEnvironmentUpdate %s is not supported: an Apache Flink application can be upgraded only to another Apache Flink runtime.", to)
	}
	if reason := flinkClosedRuntimes[to]; reason != "" {
		return flinkInvalid("RuntimeEnvironmentUpdate %s is not supported: %s.", to, reason)
	}
	return nil
}

func flinkCheckUpdate(input map[string]any) error {
	if _, _, err := flinkCodeInput(input, "Update", flinkInvalid); err != nil {
		return err
	}
	if _, ok := input["CloudWatchLoggingOptionUpdates"]; ok {
		return flinkInvalid("CloudWatchLoggingOptionUpdates is not supported: %s.", flinkNoConfig)
	}
	// "Troubleshoot restore errors" of the developer guide: an update with a
	// restore configuration needs a RUNNING application.
	if _, ok := input["RunConfigurationUpdate"]; ok {
		return flinkInvalid("RunConfigurationUpdate needs a RUNNING application, and no application runs in the simulator; send the run configuration with StartApplication.")
	}
	if _, ok := input["ConditionalToken"]; ok {
		return flinkInvalid("ConditionalToken is not supported: the simulator issues no conditional token; send CurrentApplicationVersionId.")
	}
	if _, ok := input["CurrentApplicationVersionId"]; !ok {
		return flinkInvalid("CurrentApplicationVersionId is required: the simulator issues no ConditionalToken.")
	}
	return nil
}

// flinkOnly loads an application for an operation on versions, operations or
// snapshots, which the model or the developer guide describe only for Managed
// Service for Apache Flink, and refuses it for a SQL application.
func (q *request) flinkOnly(arn string) (flinkApp, error) {
	a, err := q.flinkLoad(q.e.store.db, arn)
	if err == nil && strings.HasPrefix(a.Runtime, "SQL-") {
		err = flinkUnsupported("%s is supported only for Managed Service for Apache Flink, not for the SQL runtime %s.", q.op.Name, a.Runtime)
	}
	return a, err
}

func (q *request) flinkARN(name string) string {
	return "arn:aws:kinesisanalytics:" + q.region + ":" + q.e.cfg.Account + ":application/" + name
}

func flinkMS(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

func flinkTags(raw any) (map[string]string, error) {
	tags := map[string]string{}
	list, _ := raw.([]any)
	for _, item := range list {
		tag, _ := item.(map[string]any)
		key, _ := tag["Key"].(string)
		tags[key], _ = tag["Value"].(string)
	}
	if len(tags) > flinkMaxTags {
		return nil, flinkTooManyTags()
	}
	return tags, nil
}

// flinkLoad reads one application with its current version. A row without its
// current version is damaged, so it is reported as an internal error rather
// than as a missing application.
func (q *request) flinkLoad(db flinkQuerier, arn string) (flinkApp, error) {
	var a flinkApp
	var tags string
	var role sql.NullString
	var versioned sql.NullInt64
	var versionRuntime, code sql.NullString
	err := db.QueryRowContext(q.ctx, `SELECT a.arn,a.name,a.description,a.runtime,a.mode,a.version,a.created_ms,a.tags,a.seq,v.role,v.created_ms,v.runtime,v.code
		FROM aws_flink_applications a LEFT JOIN aws_flink_versions v ON v.arn=a.arn AND v.version=a.version WHERE a.arn=? AND a.region=?`, arn, q.region).
		Scan(&a.ARN, &a.Name, &a.Description, &a.Runtime, &a.Mode, &a.Version, &a.CreatedMS, &tags, &a.Seq, &role, &versioned, &versionRuntime, &code)
	if errors.Is(err, sql.ErrNoRows) {
		return a, flinkNotFound("Application %s was not found.", arn)
	}
	if err != nil {
		return a, err
	}
	if !role.Valid || !versioned.Valid {
		return a, errors.New("stored Flink application has no current version")
	}
	a.Role, a.VersionedMS = role.String, versioned.Int64
	if versionRuntime.Valid && versionRuntime.String != a.Runtime {
		return a, errors.New("stored Flink application disagrees with the runtime of its current version")
	}
	if err := json.Unmarshal([]byte(tags), &a.Tags); err != nil || a.Tags == nil {
		return a, errors.New("stored Flink application has invalid tags")
	}
	a.Code, err = flinkStoredCode(code)
	return a, err
}

// flinkCurrent is flinkLoad for a request that names the current version.
func (q *request) flinkCurrent(db flinkQuerier, arn string) (flinkApp, error) {
	a, err := q.flinkLoad(db, arn)
	if current, _ := q.input["CurrentApplicationVersionId"].(int64); err == nil && a.Version != current {
		err = flinkConcurrent("CurrentApplicationVersionId %d is not the current version %d of the application.", current, a.Version)
	}
	return a, err
}

// flinkProject serializes a document through the official output shape.
func (q *request) flinkProject(shape string, value map[string]any) (map[string]any, error) {
	raw, _ := json.Marshal(value)
	var normalized map[string]any
	_ = json.Unmarshal(raw, &normalized)
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(shape, normalized, 0)
	if !ok {
		return nil, errors.New("invalid Managed Service for Apache Flink output")
	}
	return out.(map[string]any), nil
}

// flinkDetail is the ApplicationDetail of an application at its version. The
// application is always READY. LastUpdateTimestamp is the creation time of the
// version, because only the creation of a version updates an application.
func flinkDetail(a flinkApp) map[string]any {
	detail := map[string]any{"ApplicationARN": a.ARN, "ApplicationName": a.Name, "RuntimeEnvironment": a.Runtime,
		"ServiceExecutionRole": a.Role, "ApplicationStatus": "READY", "ApplicationVersionId": a.Version,
		"CreateTimestamp": flinkMS(a.CreatedMS), "LastUpdateTimestamp": flinkMS(a.VersionedMS), "ApplicationVersionCreateTimestamp": flinkMS(a.VersionedMS)}
	if a.Description.Valid {
		detail["ApplicationDescription"] = a.Description.String
	}
	if a.Mode.Valid {
		detail["ApplicationMode"] = a.Mode.String
	}
	if a.Version > 1 {
		detail["ApplicationVersionUpdatedFrom"] = a.Version - 1
	}
	if a.Code != nil {
		detail["ApplicationConfigurationDescription"] = map[string]any{"ApplicationCodeConfigurationDescription": a.Code.describe()}
	}
	return detail
}

func (q *request) flinkResponse(a flinkApp) (map[string]any, error) {
	return q.flinkProject(q.official.Output, map[string]any{"ApplicationDetail": flinkDetail(a)})
}

// flinkPage validates Limit and the pagination token of a list. The token binds
// the operation, Region and list scope and continues after the last position.
func (q *request) flinkPage(scope string) (int, int64, error) {
	limit := flinkDefaultPage
	if n, ok := q.input["Limit"].(int64); ok {
		limit = int(n)
	}
	var after int64
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return 0, 0, &fault{kind: "token", code: "InvalidArgumentException", message: "The NextToken is not valid for this request."}
		}
	}
	return limit, after, nil
}

// flink serves every bound operation of kinesisanalyticsv2.
func (q *request) flink() (map[string]any, error) {
	switch q.op.Name {
	case "CreateApplication":
		return q.flinkCreate()
	case "ListApplications":
		return q.flinkList()
	case "TagResource", "UntagResource", "ListTagsForResource":
		return q.flinkTags()
	}
	name, _ := q.input["ApplicationName"].(string)
	arn := q.flinkARN(name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	switch q.op.Name {
	case "DescribeApplication":
		a, err := q.flinkLoad(q.e.store.db, arn)
		if err != nil {
			return nil, err
		}
		return q.flinkResponse(a)
	case "UpdateApplication":
		return q.flinkUpdate(arn)
	case "DeleteApplication":
		return q.flinkDelete(arn)
	case "DescribeApplicationVersion":
		return q.flinkDescribeVersion(arn)
	case "ListApplicationVersions":
		return q.flinkVersions(arn)
	case "StartApplication":
		return q.flinkStart(arn)
	case "ListApplicationOperations":
		return q.flinkOperations(arn)
	case "DescribeApplicationOperation":
		return q.flinkOperation(arn)
	default:
		return q.flinkWithoutJob(arn)
	}
}

func (q *request) flinkCreate() (map[string]any, error) {
	name, _ := q.input["ApplicationName"].(string)
	role, _ := q.input["ServiceExecutionRole"].(string)
	runtime, _ := q.input["RuntimeEnvironment"].(string)
	tags, err := flinkTags(q.input["Tags"])
	if err != nil {
		return nil, err
	}
	arn := q.flinkARN(name)
	// The reference lists no resource type for CreateApplication, so it is
	// authorized on "*"; the role and the tags are separate documented actions.
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("iam:PassRole", role); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction(q.b.spec.IAMPrefix+":TagResource", arn); err != nil {
			return nil, err
		}
	}
	location, given, err := flinkCodeInput(q.input, "", flinkUnsupported)
	if err != nil {
		return nil, err
	}
	var code *flinkCode
	if given {
		if code, err = q.flinkFetch(role, location); err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_flink_applications WHERE arn=?", arn).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			return &fault{kind: "conflict", code: "ResourceInUseException", message: "Application " + name + " already exists."}
		}
		var count int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_flink_applications WHERE region=?", q.region).Scan(&count); err != nil {
			return err
		}
		if count >= flinkMaxApplications {
			return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("An account can have at most %d Managed Service for Apache Flink applications per Region (the documented quota).", flinkMaxApplications)}
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		created := q.now().UnixMilli()
		a := flinkApp{ARN: arn, Name: name, Runtime: runtime, Role: role, Version: 1, CreatedMS: created, VersionedMS: created, Code: code, Tags: tags, Seq: seq}
		if text, ok := q.input["ApplicationDescription"].(string); ok {
			a.Description = sql.NullString{String: text, Valid: true}
		}
		if text, ok := q.input["ApplicationMode"].(string); ok {
			a.Mode = sql.NullString{String: text, Valid: true}
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_flink_applications(arn,region,name,description,runtime,mode,version,created_ms,tags,seq) VALUES(?,?,?,?,?,?,1,?,?,?)`,
			arn, q.region, name, a.Description, runtime, a.Mode, created, jsonMarshalTags(tags), seq)); err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_flink_versions(arn,version,role,created_ms,runtime,code) VALUES(?,1,?,?,?,?)", arn, role, created, runtime, code.stored())); err != nil {
			return err
		}
		out, err = q.flinkResponse(a)
		return err
	})
	return out, err
}

func (q *request) flinkList() (map[string]any, error) {
	limit, after, err := q.flinkPage("")
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, `SELECT arn,name,runtime,mode,version,seq FROM aws_flink_applications WHERE region=? AND seq>? ORDER BY seq LIMIT ?`, q.region, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	summaries := []any{}
	var last int64
	token := ""
	for rows.Next() {
		var arn, name, runtime string
		var mode sql.NullString
		var version, seq int64
		if err := rows.Scan(&arn, &name, &runtime, &mode, &version, &seq); err != nil {
			return nil, err
		}
		if len(summaries) == limit {
			token = pageToken(q.op.Name, q.region, "", last)
			break
		}
		summary := map[string]any{"ApplicationName": name, "ApplicationARN": arn, "ApplicationStatus": "READY", "ApplicationVersionId": version, "RuntimeEnvironment": runtime}
		if mode.Valid {
			summary["ApplicationMode"] = mode.String
		}
		summaries = append(summaries, summary)
		last = seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"ApplicationSummaries": summaries}
	if token != "" {
		out["NextToken"] = token
	}
	return q.flinkProject(q.official.Output, out)
}

func (q *request) flinkUpdate(arn string) (map[string]any, error) {
	role, hasRole := q.input["ServiceExecutionRoleUpdate"].(string)
	if hasRole {
		if err := q.authorizeAction("iam:PassRole", role); err != nil {
			return nil, err
		}
	}
	location, given, err := flinkCodeInput(q.input, "Update", flinkInvalid)
	if err != nil {
		return nil, err
	}
	// The code is read before the write transaction, for the application as it
	// is now; that transaction makes sure that it still is.
	var before flinkApp
	if given {
		if before, err = q.flinkCurrent(q.e.store.db, arn); err != nil {
			return nil, err
		}
		if before.Code, err = q.flinkUpdatedCode(before, cmp.Or(role, before.Role), location); err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		a, err := q.flinkCurrent(tx, arn)
		if err != nil {
			return err
		}
		if given && a.Seq != before.Seq {
			return flinkConcurrent("The application was replaced while its code was read.")
		}
		runtime := a.Runtime
		if update, ok := q.input["RuntimeEnvironmentUpdate"].(string); ok {
			if err := flinkUpgrade(a.Runtime, update); err != nil {
				return err
			}
			runtime = update
		}
		if a.Version >= flinkMaxVersions {
			return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("The simulator keeps at most %d versions per application.", flinkMaxVersions)}
		}
		if hasRole {
			a.Role = role
		}
		if given {
			a.Code = before.Code
		}
		// Versions stored by the previous release carry no runtime; they have
		// the runtime the application had until now, so it is written into
		// them before the runtime can change.
		if _, err := tx.ExecContext(q.ctx, "UPDATE aws_flink_versions SET runtime=? WHERE arn=? AND runtime IS NULL", a.Runtime, arn); err != nil {
			return err
		}
		a.Version++
		a.Runtime = runtime
		a.VersionedMS = q.now().UnixMilli()
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_flink_versions(arn,version,role,created_ms,runtime,code) VALUES(?,?,?,?,?,?)", arn, a.Version, a.Role, a.VersionedMS, a.Runtime, a.Code.stored())); err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_flink_applications SET version=?, runtime=? WHERE arn=? AND version=?", a.Version, a.Runtime, arn, a.Version-1)); err != nil {
			return err
		}
		out, err = q.flinkResponse(a)
		return err
	})
	return out, err
}

func (q *request) flinkDelete(arn string) (map[string]any, error) {
	stamp, _ := q.input["CreateTimestamp"].(time.Time)
	err := q.commit(func(tx *sql.Tx) error {
		a, err := q.flinkLoad(tx, arn)
		if err != nil {
			return err
		}
		// SDKs send the timestamp as whole epoch seconds, so the comparison is
		// made at second resolution.
		if stamp.Unix() != a.CreatedMS/1000 {
			return flinkConcurrent("CreateTimestamp does not match the application; read it with DescribeApplication.")
		}
		return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_flink_applications WHERE arn=?", arn))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) flinkDescribeVersion(arn string) (map[string]any, error) {
	id, _ := q.input["ApplicationVersionId"].(int64)
	a, err := q.flinkOnly(arn)
	if err != nil {
		return nil, err
	}
	var runtime, code sql.NullString
	err = q.e.store.db.QueryRowContext(q.ctx, "SELECT version,role,created_ms,runtime,code FROM aws_flink_versions WHERE arn=? AND version=?", arn, id).
		Scan(&a.Version, &a.Role, &a.VersionedMS, &runtime, &code)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, flinkNotFound("Version %d of application %s was not found.", id, a.Name)
	}
	if err != nil {
		return nil, err
	}
	// A version of the previous release has no stored runtime: the runtime
	// never changed then, so it is the application's.
	if runtime.Valid {
		a.Runtime = runtime.String
	}
	if a.Code, err = flinkStoredCode(code); err != nil {
		return nil, err
	}
	return q.flinkProject(q.official.Output, map[string]any{"ApplicationVersionDetail": flinkDetail(a)})
}

func (q *request) flinkVersions(arn string) (map[string]any, error) {
	a, err := q.flinkOnly(arn)
	if err != nil {
		return nil, err
	}
	limit, after, err := q.flinkPage(a.Name)
	if err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT version FROM aws_flink_versions WHERE arn=? AND version>? ORDER BY version LIMIT ?", arn, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	summaries := []any{}
	var last int64
	token := ""
	for rows.Next() {
		var version int64
		if err := rows.Scan(&version); err != nil {
			return nil, err
		}
		if len(summaries) == limit {
			token = pageToken(q.op.Name, q.region, a.Name, last)
			break
		}
		summaries = append(summaries, map[string]any{"ApplicationVersionId": version, "ApplicationStatus": "READY"})
		last = version
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"ApplicationVersionSummaries": summaries}
	if token != "" {
		out["NextToken"] = token
	}
	return q.flinkProject(q.official.Output, out)
}

// flinkTags serves TagResource, UntagResource and ListTagsForResource for an
// application ARN. A snapshot ARN names a resource that cannot exist here.
func (q *request) flinkTags() (map[string]any, error) {
	arn, _ := q.input["ResourceARN"].(string)
	match := flinkARNText.FindStringSubmatch(arn)
	if match == nil {
		return nil, flinkInvalid("ResourceARN must be an application ARN of the form arn:aws:kinesisanalytics:<region>:<account>:application/<name>.")
	}
	var add map[string]string
	if q.op.Name == "TagResource" {
		var err error
		if add, err = flinkTags(q.input["Tags"]); err != nil {
			return nil, err
		}
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	// An ARN of another Region or account never matches a stored application.
	if match[3] != "application" {
		return nil, flinkNotFound("Resource %s was not found.", arn)
	}
	if q.op.Name == "ListTagsForResource" {
		a, err := q.flinkLoad(q.e.store.db, arn)
		if err != nil {
			return nil, err
		}
		return q.flinkProject(q.official.Output, map[string]any{"Tags": flinkTagList(a.Tags)})
	}
	err := q.commit(func(tx *sql.Tx) error {
		a, err := q.flinkLoad(tx, arn)
		if err != nil {
			return err
		}
		if q.op.Name == "TagResource" {
			for key, value := range add {
				a.Tags[key] = value
			}
		} else {
			keys, _ := q.input["TagKeys"].([]any)
			for _, key := range keys {
				delete(a.Tags, key.(string))
			}
		}
		if len(a.Tags) > flinkMaxTags {
			return flinkTooManyTags()
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_flink_applications SET tags=? WHERE arn=?", jsonMarshalTags(a.Tags), arn))
	})
	return map[string]any{}, err
}

func flinkTagList(tags map[string]string) []any {
	keys := make([]string, 0, len(tags))
	for key := range tags {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	list := make([]any, 0, len(keys))
	for _, key := range keys {
		list = append(list, map[string]any{"Key": key, "Value": tags[key]})
	}
	return list
}
