package catalog

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
)

// The parts of Managed Service for Apache Flink that concern a job. No Flink
// engine exists here, so a start that passes every check ends as a FAILED
// application operation that says why, the application stays READY, and the
// operations that need a running application answer as AWS documents them for a
// READY one. No snapshot can exist.

// flinkMaxStarts is how many starts of an application are kept, a simulator
// choice reported in Bounds: no operation deletes them.
const flinkMaxStarts = 100

// FlinkAccess is the trusted native composition that uses the execution role of
// an application. A refusal of either function is an *ObjectRefusal.
type FlinkAccess struct {
	// Role reports whether the service may assume the execution role.
	Role func(ctx context.Context, tx *sql.Tx, role string) error
	// Code reads bounded application code from S3 as the execution role.
	Code func(ctx context.Context, tx *sql.Tx, from CodePackage) ([]byte, error)
}

func (q *request) flinkAccess() (*FlinkAccess, error) {
	if q.e.cfg.Flink == nil {
		return nil, errors.New("this catalog has no IAM and S3 store for Flink applications")
	}
	return q.e.cfg.Flink, nil
}

// flinkCode is what the simulator found in the application code when a version
// was made: AWS reads an object once and does not load it again under the same
// name ("UpdateApplication action isn't reloading application code"). The bytes
// are not kept. Files is 0 when the object is not a ZIP or JAR archive.
type flinkCode struct {
	Bucket  string `json:"bucket"`
	Key     string `json:"key"`
	Version string `json:"version,omitempty"`
	Size    int64  `json:"size"`
	MD5     string `json:"md5"`
	SHA256  string `json:"sha256"`
	Files   int    `json:"files"`
}

func flinkStoredCode(text sql.NullString) (*flinkCode, error) {
	if !text.Valid {
		return nil, nil
	}
	var code flinkCode
	if err := json.Unmarshal([]byte(text.String), &code); err != nil || code.Bucket == "" || code.Key == "" {
		return nil, errors.New("stored Flink application has invalid code")
	}
	return &code, nil
}

func (c *flinkCode) stored() sql.NullString {
	if c == nil {
		return sql.NullString{}
	}
	raw, _ := json.Marshal(c)
	return sql.NullString{String: string(raw), Valid: true}
}

func (c *flinkCode) describe() map[string]any {
	location := map[string]any{"BucketARN": "arn:aws:s3:::" + c.Bucket, "FileKey": c.Key}
	if c.Version != "" {
		location["ObjectVersion"] = c.Version
	}
	return map[string]any{"CodeContentType": "ZIPFILE", "CodeContentDescription": map[string]any{
		"CodeMD5": c.MD5, "CodeSize": c.Size, "S3ApplicationCodeLocationDescription": location}}
}

// flinkCodeInput reads the S3 location of application code from a create
// request, or from an update, whose members carry the suffix "Update". Every
// other part of the application configuration is refused.
func flinkCodeInput(input map[string]any, suffix string, refuse func(string, ...any) error) (from CodePackage, given bool, err error) {
	config, given := input["ApplicationConfiguration"+suffix].(map[string]any)
	if !given {
		return from, false, nil
	}
	name := "ApplicationCodeConfiguration" + suffix
	for _, member := range slices.Sorted(maps.Keys(config)) {
		if member != name {
			return from, true, refuse("ApplicationConfiguration%s.%s is not supported: %s.", suffix, member, flinkNoConfig)
		}
	}
	code, ok := config[name].(map[string]any)
	if !ok {
		return from, true, refuse("ApplicationConfiguration%s is not supported without %s.", suffix, name)
	}
	const only = "the simulator reads application code only from a ZIP or JAR object in Amazon S3"
	if kind, ok := code["CodeContentType"+suffix].(string); ok && kind != "ZIPFILE" {
		return from, true, refuse("CodeContentType%s %s is not supported: %s.", suffix, kind, only)
	}
	content, _ := code["CodeContent"+suffix].(map[string]any)
	for _, member := range []string{"TextContent", "ZipFileContent"} {
		if _, ok := content[member+suffix]; ok {
			return from, true, refuse("%s%s is not supported: %s.", member, suffix, only)
		}
	}
	object, _ := content["S3ContentLocation"+suffix].(map[string]any)
	if arn := dataText(object["BucketARN"+suffix]); arn != "" {
		if from.Bucket, ok = strings.CutPrefix(arn, "arn:aws:s3:::"); !ok || !s3BucketName.MatchString(from.Bucket) {
			return from, true, flinkInvalid("BucketARN%s must be the ARN of an Amazon S3 bucket, arn:aws:s3:::<bucket>.", suffix)
		}
	}
	from.Key, from.Version = dataText(object["FileKey"+suffix]), dataText(object["ObjectVersion"+suffix])
	return from, true, nil
}

// flinkFetch reads the application code as the execution role and keeps what it
// is. Only the read happens in a transaction.
func (q *request) flinkFetch(role string, from CodePackage) (*flinkCode, error) {
	if from.Bucket == "" || from.Key == "" {
		return nil, flinkInvalid("The application code needs the bucket ARN and the file key of its Amazon S3 object.")
	}
	access, err := q.flinkAccess()
	if err != nil {
		return nil, err
	}
	from.Region, from.Role = q.region, role
	var data []byte
	err = q.commit(func(tx *sql.Tx) (err error) {
		data, err = access.Code(q.ctx, tx, from)
		return err
	})
	var refusal *ObjectRefusal
	if errors.As(err, &refusal) {
		return nil, flinkInvalid("The application code cannot be read: %s", refusal.Message)
	}
	if err != nil {
		return nil, err
	}
	weak, strong := md5.Sum(data), sha256.Sum256(data)
	code := &flinkCode{Bucket: from.Bucket, Key: from.Key, Version: from.Version, Size: int64(len(data)), MD5: hex.EncodeToString(weak[:]), SHA256: hex.EncodeToString(strong[:])}
	if archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data))); err == nil {
		for _, file := range archive.File {
			if !strings.HasSuffix(file.Name, "/") {
				code.Files++
			}
		}
	}
	return code, nil
}

// flinkUpdatedCode is the code of an application after an update: the members
// the request leaves out stay, and only another object or version is read.
func (q *request) flinkUpdatedCode(a flinkApp, role string, update CodePackage) (*flinkCode, error) {
	if !strings.HasPrefix(a.Runtime, "FLINK-") {
		return nil, flinkInvalid("ApplicationCodeConfigurationUpdate is not supported for an application on %s.", a.Runtime)
	}
	if a.Code != nil {
		update.Bucket, update.Key = cmp.Or(update.Bucket, a.Code.Bucket), cmp.Or(update.Key, a.Code.Key)
		if update.Bucket == a.Code.Bucket && update.Key == a.Code.Key && (update.Version == "" || update.Version == a.Code.Version) {
			return a.Code, nil
		}
	}
	return q.flinkFetch(role, update)
}

// flinkCheckStart holds the refusals of a run configuration that need no state.
func flinkCheckStart(input map[string]any) error {
	if lookupPath(input, "RunConfiguration.SqlRunConfigurations") != nil {
		return flinkInvalid("SqlRunConfigurations is only for SQL applications, which AWS no longer starts.")
	}
	if name, custom := flinkSnapshot(input); custom && name == "" {
		return flinkInvalid("RESTORE_FROM_CUSTOM_SNAPSHOT needs a SnapshotName.")
	}
	return nil
}

func flinkSnapshot(input map[string]any) (name string, custom bool) {
	restore, _ := lookupPath(input, "RunConfiguration.ApplicationRestoreConfiguration").(map[string]any)
	return dataText(restore["SnapshotName"]), restore["ApplicationRestoreType"] == "RESTORE_FROM_CUSTOM_SNAPSHOT"
}

// flinkStart checks a start and records how it ended. A request that AWS would
// refuse records nothing.
func (q *request) flinkStart(arn string) (map[string]any, error) {
	id, err := newID("alnum:12", "")
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		a, err := q.flinkLoad(tx, arn)
		if err != nil {
			return err
		}
		switch {
		case flinkClosedRuntimes[a.Runtime] != "":
			return flinkMisconfigured("AWS no longer starts applications on RuntimeEnvironment %s.", a.Runtime)
		case a.Code == nil && strings.HasPrefix(a.Runtime, "FLINK-"):
			return flinkMisconfigured("Application %s has no application code. Add it with UpdateApplication and ApplicationCodeConfigurationUpdate.", a.Name)
		}
		if name, custom := flinkSnapshot(q.input); custom {
			return flinkNoSnapshot(a, name)
		}
		reason, err := q.flinkStartFailure(tx, a)
		if err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_flink_failed_starts(arn,seq,id,at_ms,reason) VALUES(?,?,?,?,?)", arn, seq, id, q.now().UnixMilli(), reason)); err != nil {
			return err
		}
		_, err = tx.ExecContext(q.ctx, "DELETE FROM aws_flink_failed_starts WHERE arn=?1 AND seq<=(SELECT seq FROM aws_flink_failed_starts WHERE arn=?1 ORDER BY seq DESC LIMIT 1 OFFSET ?2)", arn, flinkMaxStarts)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"OperationId": id}, nil
}

// flinkStartFailure says why a start failed, in the 512 characters that
// ErrorString has: what the caller can correct first, then the engine.
func (q *request) flinkStartFailure(tx *sql.Tx, a flinkApp) (string, error) {
	const engine = "This simulator has no Apache Flink engine, so no job was started."
	reasons := []string{engine}
	if c := a.Code; c != nil {
		found := fmt.Sprintf("(%d bytes, SHA-256 %s).", c.Size, c.SHA256)
		if c.Files > 0 {
			reasons = []string{engine, fmt.Sprintf("The application code is a ZIP archive with %d files", c.Files), found}
		} else {
			reasons = []string{"The application code is not a ZIP or JAR archive that holds a file", found, engine}
		}
	}
	access, err := q.flinkAccess()
	if err != nil {
		return "", err
	}
	err = access.Role(q.ctx, tx, a.Role)
	var refusal *ObjectRefusal
	if errors.As(err, &refusal) {
		reasons, err = append([]string{refusal.Message}, reasons...), nil
	}
	return strings.Join(reasons, " "), err
}

func flinkMisconfigured(format string, args ...any) error {
	return &fault{kind: "validation", code: "InvalidApplicationConfigurationException", message: fmt.Sprintf(format, args...)}
}

func flinkNoSnapshot(a flinkApp, name string) error {
	return flinkNotFound("Snapshot %s of application %s was not found.", name, a.Name)
}

// flinkWithoutJob answers the operations on a running application and on its
// snapshots, for an application that is READY and never had a job.
func (q *request) flinkWithoutJob(arn string) (map[string]any, error) {
	db := q.e.store.db
	switch q.op.Name {
	case "StopApplication":
		a, err := q.flinkLoad(db, arn)
		if err != nil {
			return nil, err
		}
		if q.input["Force"] == true {
			return nil, flinkNotRunning(a, "STARTING, UPDATING, STOPPING, AUTOSCALING or RUNNING")
		}
		return nil, flinkNotRunning(a, "RUNNING")
	case "RollbackApplication":
		a, err := q.flinkCurrent(db, arn)
		if err != nil {
			return nil, err
		}
		return nil, flinkNotRunning(a, "UPDATING, AUTOSCALING or RUNNING")
	}
	a, err := q.flinkOnly(arn)
	if err != nil {
		return nil, err
	}
	switch q.op.Name {
	case "CreateApplicationSnapshot":
		return nil, flinkMisconfigured("A snapshot is taken of a RUNNING application; application %s is READY.", a.Name)
	case "ListApplicationSnapshots":
		_, _, err := q.flinkPage(a.Name)
		return map[string]any{"SnapshotSummaries": []any{}}, err
	default: // DescribeApplicationSnapshot, DeleteApplicationSnapshot
		return nil, flinkNoSnapshot(a, dataText(q.input["SnapshotName"]))
	}
}

func flinkNotRunning(a flinkApp, states string) error {
	return &fault{kind: "conflict", code: "ResourceInUseException", message: fmt.Sprintf("Application %s is READY; this operation needs an application that is %s.", a.Name, states)}
}

// flinkOperations lists the starts of an application, newest first as the
// developer guide says. Every stored operation is a failed StartApplication, so
// a filter for anything else selects none.
func (q *request) flinkOperations(arn string) (map[string]any, error) {
	a, err := q.flinkOnly(arn)
	if err != nil {
		return nil, err
	}
	operation, status := cmp.Or(dataText(q.input["Operation"]), "StartApplication"), cmp.Or(dataText(q.input["OperationStatus"]), "FAILED")
	scope := a.Name + "\x00" + operation + "\x00" + status
	limit, before, err := q.flinkPage(scope)
	if err != nil {
		return nil, err
	}
	out, found := map[string]any{}, []any{}
	if operation == "StartApplication" && status == "FAILED" {
		rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT seq,id,at_ms FROM aws_flink_failed_starts WHERE arn=? AND seq<? ORDER BY seq DESC LIMIT ?", arn, cmp.Or(before, math.MaxInt64), limit+1)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var last int64
		for rows.Next() {
			var seq, at int64
			var id string
			if err := rows.Scan(&seq, &id, &at); err != nil {
				return nil, err
			}
			if len(found) == limit {
				out["NextToken"] = pageToken(q.op.Name, q.region, scope, last)
				break
			}
			start := flinkFailedStart(at)
			start["OperationId"] = id
			found, last = append(found, start), seq
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	out["ApplicationOperationInfoList"] = found
	return q.flinkProject(q.official.Output, out)
}

func flinkFailedStart(at int64) map[string]any {
	return map[string]any{"Operation": "StartApplication", "OperationStatus": "FAILED", "StartTime": flinkMS(at), "EndTime": flinkMS(at)}
}

func (q *request) flinkOperation(arn string) (map[string]any, error) {
	a, err := q.flinkOnly(arn)
	if err != nil {
		return nil, err
	}
	id := dataText(q.input["OperationId"])
	var at int64
	var reason string
	err = q.e.store.db.QueryRowContext(q.ctx, "SELECT at_ms,reason FROM aws_flink_failed_starts WHERE arn=? AND id=?", arn, id).Scan(&at, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, flinkNotFound("Operation %s of application %s was not found.", id, a.Name)
	}
	if err != nil {
		return nil, err
	}
	start := flinkFailedStart(at)
	start["OperationFailureDetails"] = map[string]any{"ErrorInfo": map[string]any{"ErrorString": reason}}
	return q.flinkProject(q.official.Output, map[string]any{"ApplicationOperationInfoDetails": start})
}
