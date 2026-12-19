package catalog

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Amazon Quick Sight data sources, datasets and SPICE ingestions. A data source
// is an Amazon S3 manifest in the native S3 store; a dataset is one S3Source
// table of STRING columns imported into SPICE; an ingestion reads the manifest
// and its CSV or TSV files from the native S3 store inside the request and
// records the rows it counted. No other engine is embedded: every other data
// source type and every query feature is refused. docs/aws-quicksight.md lists
// the rules and their sources.

const qsSchema = `
CREATE TABLE IF NOT EXISTS aws_qs_data_sources(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL,
 bucket TEXT NOT NULL, key TEXT NOT NULL, gen INTEGER NOT NULL DEFAULT 1,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL, seq INTEGER NOT NULL UNIQUE, UNIQUE(region,id));
CREATE TABLE IF NOT EXISTS aws_qs_data_sets(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL,
 source_arn TEXT NOT NULL, physical TEXT NOT NULL, columns TEXT NOT NULL, gen INTEGER NOT NULL DEFAULT 1,
 total_rows INTEGER NOT NULL DEFAULT 0, created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
 seq INTEGER NOT NULL UNIQUE, UNIQUE(region,id));
CREATE TABLE IF NOT EXISTS aws_qs_ingestions(
 data_set TEXT NOT NULL REFERENCES aws_qs_data_sets(arn) ON DELETE CASCADE, id TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('COMPLETED','FAILED')), error_type TEXT, error_message TEXT,
 rows_ingested INTEGER, rows_dropped INTEGER, total_rows INTEGER, size_bytes INTEGER,
 request_type TEXT NOT NULL, created_ms INTEGER NOT NULL, seq INTEGER NOT NULL UNIQUE, PRIMARY KEY(data_set,id));
CREATE TABLE IF NOT EXISTS aws_qs_refreshes(
 data_set TEXT NOT NULL REFERENCES aws_qs_data_sets(arn) ON DELETE CASCADE, id TEXT NOT NULL,
 created_ms INTEGER NOT NULL, PRIMARY KEY(data_set,id));`

const (
	// Documented quotas: the CreateIngestion API reference and the service
	// quotas page (API_CREATE-INGESTION, Enterprise edition, 24 hours), and
	// the user guide's data source quotas (columns per file, column name
	// length and field length).
	qsIngestionsPerDay = 32
	qsMaxColumns       = 2000
	qsMaxColumnName    = 127
	qsMaxField         = 2047
	// Simulator choices, reported in Bounds and docs.
	qsMaxManifest      = 64 << 10
	qsMaxFile          = 1 << 20
	qsMaxFiles         = 16
	qsMaxTotal         = 4 << 20
	qsMaxSources       = 100
	qsMaxSets          = 100
	qsKeptIngestions   = 100
	qsDefaultPage      = 100
	qsMaxDataSetIDRune = 96
)

func qsInvalid(format string, args ...any) error {
	return &fault{kind: "validation", code: "InvalidParameterValueException", message: fmt.Sprintf(format, args...)}
}

func qsNotFound(format string, args ...any) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf(format, args...)}
}

func qsExists(format string, args ...any) error {
	return &fault{kind: "conflict", code: "ResourceExistsException", message: fmt.Sprintf(format, args...)}
}

func qsConflict(format string, args ...any) error {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...)}
}

func qsLimit(format string, args ...any) error {
	return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf(format, args...)}
}

// qsRefuse names a member the bounded service would otherwise ignore.
func qsRefuse(input map[string]any, why string, members ...string) error {
	for _, member := range members {
		if _, ok := input[member]; ok {
			return qsInvalid("%s is not supported by the simulator: %s.", member, why)
		}
	}
	return nil
}

// qsPlain refuses control characters in a stored text value.
func qsPlain(member, value string) error {
	if !utf8.ValidString(value) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return qsInvalid("%s must not contain control characters.", member)
	}
	return nil
}

// qsResourceID checks a ResourceId, which the model leaves unconstrained. The
// identifier is part of an ARN, so a slash or a control character is refused.
func qsResourceID(member, value string, max int) error {
	if value == "" || utf8.RuneCountInString(value) > max || strings.Contains(value, "/") {
		return qsInvalid("%s must be 1 to %d characters without a slash.", member, max)
	}
	return qsPlain(member, value)
}

func (q *request) qsARN(kind, id string) string {
	return "arn:aws:quicksight:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + id
}

func qsTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

func qsRequestID() string {
	var b [16]byte
	rand.Read(b[:]) // crypto/rand.Read never returns an error.
	s := hex.EncodeToString(b[:])
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}

// qsOut adds the Status and RequestId members every output carries and
// projects the value through the official output shape.
func (q *request) qsOut(value map[string]any) (map[string]any, error) {
	value["Status"] = int64(200)
	value["RequestId"] = qsRequestID()
	// The value holds only JSON types, so it encodes and decodes.
	raw, _ := json.Marshal(value)
	var normalized map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	_ = decoder.Decode(&normalized)
	normalized["Status"] = int64(200)
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, normalized, 0)
	if !ok {
		return nil, errors.New("invalid Quick Sight output")
	}
	return out.(map[string]any), nil
}

// qsPage reads MaxResults and NextToken. A token binds the operation, Region
// and scope and continues after a sequence number.
func (q *request) qsPage(scope string) (int, int64, error) {
	limit := qsDefaultPage
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	var after int64
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return 0, 0, &fault{kind: "token", code: "InvalidNextTokenException", message: "The NextToken is not valid for this request."}
		}
	}
	return limit, after, nil
}

// qsPaged keeps at most limit items and returns the token for the rest.
func (q *request) qsPaged(scope string, items []any, seqs []int64, limit int) ([]any, string) {
	if len(items) <= limit {
		return items, ""
	}
	return items[:limit], pageToken(q.op.Name, q.region, scope, seqs[limit-1])
}

// quickSight serves every native Quick Sight operation.
func quickSightNative(q *request) (map[string]any, error) {
	switch q.op.Name {
	case "CreateDataSource", "DescribeDataSource", "ListDataSources", "UpdateDataSource", "DeleteDataSource":
		return q.qsDataSource()
	case "CreateDataSet", "UpdateDataSet":
		return q.qsWriteDataSet()
	case "DescribeDataSet", "ListDataSets", "DeleteDataSet":
		return q.qsDataSet()
	case "CreateIngestion", "DescribeIngestion", "ListIngestions":
		return q.qsIngestion()
	case "CreateGroup", "DescribeGroup", "ListGroups", "DeleteGroup":
		return q.qsGroup()
	case "CreateAnalysis", "UpdateAnalysis", "DescribeAnalysis", "DescribeAnalysisDefinition", "ListAnalyses", "DeleteAnalysis", "RestoreAnalysis":
		return q.qsAnalysis()
	default:
		return q.qsDashboard()
	}
}

const qsNoEngine = "the simulator reads Amazon S3 manifests only and embeds no other data engine"

// qsS3Location validates the S3Parameters of a data source write.
func qsS3Location(input map[string]any) (string, string, error) {
	params, _ := input["DataSourceParameters"].(map[string]any)
	if params == nil {
		return "", "", qsInvalid("DataSourceParameters with S3Parameters is required.")
	}
	for name := range params {
		if name != "S3Parameters" {
			return "", "", qsInvalid("DataSourceParameters.%s is not supported: %s.", name, qsNoEngine)
		}
	}
	s3, _ := params["S3Parameters"].(map[string]any)
	if _, ok := s3["RoleArn"]; ok {
		return "", "", qsInvalid("S3Parameters.RoleArn is not supported: the simulator evaluates the caller's own s3:GetObject permission when an ingestion reads.")
	}
	location, _ := s3["ManifestFileLocation"].(map[string]any)
	bucket, _ := location["Bucket"].(string)
	key, _ := location["Key"].(string)
	if !importBucketName.MatchString(bucket) {
		return "", "", qsInvalid("ManifestFileLocation.Bucket must be an Amazon S3 bucket name.")
	}
	if err := qsPlain("ManifestFileLocation.Key", key); err != nil {
		return "", "", err
	}
	return bucket, key, nil
}

func (q *request) qsDataSource() (map[string]any, error) {
	id, _ := q.input["DataSourceId"].(string)
	arn := q.qsARN("datasource", id)
	switch q.op.Name {
	case "CreateDataSource", "UpdateDataSource":
		if err := qsRefuse(q.input, "the simulator stores only the name and the S3 manifest location", "Credentials", "Permissions", "VpcConnectionProperties", "SslProperties", "Tags", "FolderArns"); err != nil {
			return nil, err
		}
		if kind, ok := q.input["Type"].(string); ok && kind != "S3" {
			return nil, qsInvalid("Type %s is not supported: %s.", kind, qsNoEngine)
		}
		if err := qsResourceID("DataSourceId", id, 128); err != nil {
			return nil, err
		}
		name, _ := q.input["Name"].(string)
		if err := qsPlain("Name", name); err != nil {
			return nil, err
		}
		bucket, key, err := qsS3Location(q.input)
		if err != nil {
			return nil, err
		}
		resource := arn
		if q.op.Name == "CreateDataSource" {
			// The reference names no resource type for CreateDataSource.
			resource = "*"
		}
		if err := q.authorize(resource); err != nil {
			return nil, err
		}
		now := q.now().UnixMilli()
		err = q.commit(func(tx *sql.Tx) error {
			if q.op.Name == "UpdateDataSource" {
				res, err := tx.ExecContext(q.ctx, "UPDATE aws_qs_data_sources SET name=?,bucket=?,key=?,gen=gen+1,updated_ms=? WHERE arn=? AND region=?", name, bucket, key, now, arn, q.region)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n == 0 {
					return qsNotFound("Data source %s was not found.", id)
				}
				return nil
			}
			var count int
			var exists bool
			if err := tx.QueryRowContext(q.ctx, "SELECT count(*), coalesce(max(id=?),0) FROM aws_qs_data_sources WHERE region=?", id, q.region).Scan(&count, &exists); err != nil {
				return err
			}
			if exists {
				return qsExists("Data source %s already exists.", id)
			}
			if count >= qsMaxSources {
				return qsLimit("The simulator keeps at most %d data sources per Region.", qsMaxSources)
			}
			seq, err := nextSeq(tx)
			if err != nil {
				return err
			}
			return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_qs_data_sources(arn,region,id,name,bucket,key,created_ms,updated_ms,seq) VALUES(?,?,?,?,?,?,?,?,?)", arn, q.region, id, name, bucket, key, now, now, seq))
		})
		if err != nil {
			return nil, err
		}
		out := map[string]any{"Arn": arn, "DataSourceId": id}
		if q.op.Name == "CreateDataSource" {
			out["CreationStatus"] = "CREATION_SUCCESSFUL"
		} else {
			out["UpdateStatus"] = "UPDATE_SUCCESSFUL"
		}
		return q.qsOut(out)
	case "ListDataSources":
		limit, after, err := q.qsPage("")
		if err != nil {
			return nil, err
		}
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT arn,id,name,created_ms,updated_ms,seq FROM aws_qs_data_sources WHERE region=? AND seq>? ORDER BY seq LIMIT ?", q.region, after, limit+1)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var items []any
		var seqs []int64
		for rows.Next() {
			var arn, id, name string
			var created, updated, seq int64
			if err := rows.Scan(&arn, &id, &name, &created, &updated, &seq); err != nil {
				return nil, err
			}
			items = append(items, map[string]any{"Arn": arn, "DataSourceId": id, "Name": name, "Type": "S3", "CreatedTime": qsTime(created), "LastUpdatedTime": qsTime(updated)})
			seqs = append(seqs, seq)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		page, token := q.qsPaged("", items, seqs, limit)
		out := map[string]any{"DataSources": qsList(page)}
		if token != "" {
			out["NextToken"] = token
		}
		return q.qsOut(out)
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if q.op.Name == "DeleteDataSource" {
		err := q.commit(func(tx *sql.Tx) error {
			res, err := tx.ExecContext(q.ctx, "DELETE FROM aws_qs_data_sources WHERE arn=? AND region=?", arn, q.region)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return qsNotFound("Data source %s was not found.", id)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return q.qsOut(map[string]any{"Arn": arn, "DataSourceId": id})
	}
	var name, bucket, key string
	var created, updated, gen int64
	err := q.e.store.db.QueryRowContext(q.ctx, "SELECT name,bucket,key,gen,created_ms,updated_ms FROM aws_qs_data_sources WHERE arn=? AND region=?", arn, q.region).Scan(&name, &bucket, &key, &gen, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, qsNotFound("Data source %s was not found.", id)
	}
	if err != nil {
		return nil, err
	}
	status := "CREATION_SUCCESSFUL"
	if gen > 1 {
		status = "UPDATE_SUCCESSFUL"
	}
	return q.qsOut(map[string]any{"DataSource": map[string]any{"Arn": arn, "DataSourceId": id, "Name": name, "Type": "S3", "Status": status,
		"CreatedTime": qsTime(created), "LastUpdatedTime": qsTime(updated),
		"DataSourceParameters": map[string]any{"S3Parameters": map[string]any{"ManifestFileLocation": map[string]any{"Bucket": bucket, "Key": key}}}}})
}

func qsList(items []any) []any {
	if items == nil {
		return []any{}
	}
	return items
}

// qsTable is the one S3Source table of a dataset.
type qsTable struct {
	ID, Source string
	Columns    []string
	Settings   map[string]any
	Raw        map[string]any
}

const qsSetRefusal = "the simulator imports one S3Source table of STRING columns as it is and keeps no transforms, permissions or configuration"

// qsParseTable validates the PhysicalTableMap of a dataset write.
func (q *request) qsParseTable() (qsTable, error) {
	var t qsTable
	if err := qsRefuse(q.input, qsSetRefusal, "LogicalTableMap", "ColumnGroups", "FieldFolders", "Permissions", "RowLevelPermissionDataSet",
		"RowLevelPermissionTagConfiguration", "ColumnLevelPermissionRules", "Tags", "DataSetUsageConfiguration", "DatasetParameters", "FolderArns",
		"PerformanceConfiguration", "UseAs", "DataPrepConfiguration", "SemanticModelConfiguration"); err != nil {
		return t, err
	}
	if mode, _ := q.input["ImportMode"].(string); mode != "SPICE" {
		return t, qsInvalid("ImportMode %s is not supported: the simulator runs no query engine, so a dataset is imported into SPICE.", mode)
	}
	id, _ := q.input["DataSetId"].(string)
	if err := qsResourceID("DataSetId", id, qsMaxDataSetIDRune); err != nil {
		return t, err
	}
	name, _ := q.input["Name"].(string)
	if err := qsPlain("Name", name); err != nil {
		return t, err
	}
	tables, _ := q.input["PhysicalTableMap"].(map[string]any)
	if len(tables) != 1 {
		return t, qsInvalid("PhysicalTableMap must hold exactly one table in the simulator.")
	}
	for key, value := range tables {
		t.ID = key
		table, _ := value.(map[string]any)
		for kind := range table {
			if kind != "S3Source" {
				return t, qsInvalid("PhysicalTable %s is not supported: %s.", kind, qsNoEngine)
			}
		}
		source, _ := table["S3Source"].(map[string]any)
		t.Source, _ = source["DataSourceArn"].(string)
		columns, _ := source["InputColumns"].([]any)
		if len(columns) == 0 || len(columns) > qsMaxColumns {
			return t, qsInvalid("InputColumns must hold 1 to %d columns.", qsMaxColumns)
		}
		seen := map[string]bool{}
		for _, item := range columns {
			column, _ := item.(map[string]any)
			name, _ := column["Name"].(string)
			if kind, _ := column["Type"].(string); kind != "STRING" {
				return t, qsInvalid("Column %s has Type %s: for files that aren't JSON, only STRING data types are supported in input columns.", name, kind)
			}
			if _, ok := column["SubType"]; ok {
				return t, qsInvalid("Column %s: SubType applies only to decimal columns.", name)
			}
			if utf8.RuneCountInString(name) > qsMaxColumnName {
				return t, qsInvalid("Column names have at most %d characters.", qsMaxColumnName)
			}
			if err := qsPlain("InputColumns.Name", name); err != nil {
				return t, err
			}
			if seen[name] {
				return t, qsInvalid("Column %s is declared twice.", name)
			}
			seen[name] = true
			t.Columns = append(t.Columns, name)
		}
		settings, _ := source["UploadSettings"].(map[string]any)
		if format, ok := settings["Format"].(string); ok && format != "CSV" && format != "TSV" {
			return t, qsInvalid("UploadSettings.Format %s is not supported: the simulator reads CSV and TSV files.", format)
		}
		if qualifier, ok := settings["TextQualifier"].(string); ok && qualifier != "DOUBLE_QUOTE" {
			return t, qsInvalid("UploadSettings.TextQualifier %s is not supported: the simulator reads double-quoted fields.", qualifier)
		}
		if _, ok := settings["CustomCellAddressRange"]; ok {
			return t, qsInvalid("UploadSettings.CustomCellAddressRange applies to Excel files, which the simulator does not read.")
		}
		if delimiter, ok := settings["Delimiter"].(string); ok && !qsDelimiter(delimiter) {
			return t, qsInvalid("UploadSettings.Delimiter must be one printable character other than a double quote.")
		}
		t.Settings = settings
		t.Raw = table
	}
	return t, nil
}

func qsDelimiter(text string) bool {
	r, size := utf8.DecodeRuneInString(text)
	return size == len(text) && r != '"' && r != utf8.RuneError && (r == '\t' || !unicode.IsControl(r))
}

// qsSourceARN parses a data source ARN of this account and Region.
func (q *request) qsSourceARN(arn string) (string, error) {
	prefix := q.qsARN("datasource", "")
	id := strings.TrimPrefix(arn, prefix)
	if !strings.HasPrefix(arn, prefix) || id == "" || strings.Contains(id, "/") {
		return "", qsNotFound("Data source %s was not found in this account and Region.", arn)
	}
	return id, nil
}

// qsRun is the outcome of reading a dataset's files.
type qsRun struct {
	status, errType, errMessage string
	ingested, dropped, size     int64
	// source identifies the data source row and its generation that were read.
	source string
}

func qsFailed(errType, format string, args ...any) *qsRun {
	return &qsRun{status: "FAILED", errType: errType, errMessage: fmt.Sprintf(format, args...)}
}

// qsObject reads one object of the native S3 store.
func (q *request) qsObject(tx *sql.Tx, bucket, key string, limit int) ([]byte, error) {
	if q.e.cfg.QuickSightObject == nil {
		return nil, sql.ErrNoRows
	}
	return q.e.cfg.QuickSightObject(q.ctx, tx, q.region, bucket, key, limit)
}

type qsManifest struct {
	FileLocations []struct {
		URIs        []string `json:"URIs"`
		URIPrefixes []string `json:"URIPrefixes"`
	} `json:"fileLocations"`
	GlobalUploadSettings map[string]any `json:"globalUploadSettings"`
}

type qsFile struct{ bucket, key string }

// qsIngest reads the manifest and the files it names and counts the rows. The
// caller's s3:GetObject is evaluated on the manifest before it is read, and on
// every object the manifest names before any of them is read, so whether an
// object exists, and what it holds, is reported only to a caller allowed to
// read it. Each read runs in a transaction of its own that is rolled back, and
// no authorization runs inside a transaction. The last read checks that the
// data source and the manifest are the ones that were authorized. A refusal of
// the data is a FAILED run; only a storage fault is an error.
func (q *request) qsIngest(t qsTable) (*qsRun, error) {
	var bucket, key, gen string
	err := q.e.store.db.QueryRowContext(q.ctx, "SELECT bucket,key,"+qsSourceVersion+" FROM aws_qs_data_sources WHERE arn=? AND region=?", t.Source, q.region).Scan(&bucket, &key, &gen)
	if errors.Is(err, sql.ErrNoRows) {
		return qsFailed("DATA_SOURCE_NOT_FOUND", "Data source %s was not found.", t.Source), nil
	}
	if err != nil {
		return nil, err
	}
	if denied, err := q.qsDenied([]qsFile{{bucket, key}}, "the manifest"); denied != nil || err != nil {
		return denied, err
	}
	manifest, err := q.qsReadManifest(bucket, key)
	if err != nil {
		return nil, err
	}
	run, files, settings := qsParseManifest(manifest, t)
	if run != nil {
		return run, nil
	}
	if denied, err := q.qsDenied(files, "a file the manifest names"); denied != nil || err != nil {
		return denied, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var current string
	err = tx.QueryRowContext(q.ctx, "SELECT "+qsSourceVersion+" FROM aws_qs_data_sources WHERE arn=? AND region=?", t.Source, q.region).Scan(&current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	again, err := q.qsObject(tx, bucket, key, qsMaxManifest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if current != gen || !bytes.Equal(again, manifest.raw) {
		return qsFailed("INGESTION_SUPERSEDED", "The data source or its manifest changed while the ingestion was authorized."), nil
	}
	return q.qsReadFiles(tx, files, settings, len(t.Columns), gen)
}

// qsDenied evaluates s3:GetObject on each object and reports the first one
// that is not allowed without saying whether it exists.
func (q *request) qsDenied(files []qsFile, what string) (*qsRun, error) {
	for i, f := range files {
		decision, err := q.e.cfg.Authorize(q.ctx, q.principal, "s3:GetObject", "arn:aws:s3:::"+f.bucket+"/"+f.key)
		if err != nil {
			return nil, err
		}
		if decision != "allowed" {
			where := what
			if len(files) > 1 || what != "the manifest" {
				where = fmt.Sprintf("%s (URI %d)", what, i+1)
			}
			return qsFailed("PERMISSION_DENIED", "IAM evaluation of s3:GetObject on %s: %s.", where, decision), nil
		}
	}
	return nil, nil
}

// qsManifestData is the manifest as read, or the reason it could not be.
type qsManifestData struct {
	raw     []byte
	missing bool
}

func (q *request) qsReadManifest(bucket, key string) (qsManifestData, error) {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return qsManifestData{}, err
	}
	defer tx.Rollback()
	raw, err := q.qsObject(tx, bucket, key, qsMaxManifest)
	if errors.Is(err, sql.ErrNoRows) {
		return qsManifestData{missing: true}, nil
	}
	return qsManifestData{raw: raw}, err
}

// qsParseManifest returns the files of a manifest the caller may read, or the
// FAILED run that explains why it cannot be used.
func qsParseManifest(m qsManifestData, t qsTable) (*qsRun, []qsFile, qsUpload) {
	if m.missing {
		return qsFailed("S3_MANIFEST_ERROR", "The manifest is missing, in another Region or larger than %d bytes.", qsMaxManifest), nil, qsUpload{}
	}
	var manifest qsManifest
	decoder := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(m.raw, []byte("\xef\xbb\xbf"))))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return qsFailed("S3_MANIFEST_ERROR", "The manifest is not a JSON object with fileLocations and globalUploadSettings."), nil, qsUpload{}
	}
	settings, problem := qsSettings(manifest.GlobalUploadSettings, t.Settings)
	if problem != "" {
		return qsFailed("S3_MANIFEST_ERROR", "%s", problem), nil, qsUpload{}
	}
	var files []qsFile
	for _, location := range manifest.FileLocations {
		if len(location.URIPrefixes) > 0 {
			return qsFailed("S3_MANIFEST_ERROR", "URIPrefixes are not supported by the simulator; list each file in URIs."), nil, qsUpload{}
		}
		for _, uri := range location.URIs {
			rest, ok := strings.CutPrefix(uri, "s3://")
			b, k, cut := strings.Cut(rest, "/")
			if !ok || !cut || !importBucketName.MatchString(b) || k == "" || qsPlain("URI", k) != nil {
				return qsFailed("S3_MANIFEST_ERROR", "The simulator reads s3://bucket/key URIs only; %q is not one.", uri), nil, qsUpload{}
			}
			files = append(files, qsFile{b, k})
		}
	}
	if len(files) == 0 {
		return qsFailed("S3_MANIFEST_ERROR", "The manifest names no file in fileLocations URIs."), nil, qsUpload{}
	}
	if len(files) > qsMaxFiles {
		return qsFailed("DATA_SET_SIZE_LIMIT_EXCEEDED", "The simulator reads at most %d files per ingestion.", qsMaxFiles), nil, qsUpload{}
	}
	return nil, files, settings
}

// qsReadFiles reads the authorized files and counts their rows.
func (q *request) qsReadFiles(tx *sql.Tx, files []qsFile, settings qsUpload, columns int, source string) (*qsRun, error) {
	run := &qsRun{status: "COMPLETED", source: source}
	for _, f := range files {
		data, err := q.qsObject(tx, f.bucket, f.key, qsMaxFile)
		if errors.Is(err, sql.ErrNoRows) {
			return qsFailed("S3_FILE_INACCESSIBLE", "s3://%s/%s is missing, in another Region or larger than %d bytes.", f.bucket, f.key, qsMaxFile), nil
		}
		if err != nil {
			return nil, err
		}
		run.size += int64(len(data))
		if run.size > qsMaxTotal {
			return qsFailed("DATA_SET_SIZE_LIMIT_EXCEEDED", "The simulator reads at most %d bytes per ingestion.", qsMaxTotal), nil
		}
		ingested, dropped, problem := qsCount(data, settings, columns)
		if problem != "" {
			return qsFailed("CUSTOMER_ERROR", "s3://%s/%s: %s", f.bucket, f.key, problem), nil
		}
		run.ingested += ingested
		run.dropped += dropped
	}
	return run, nil
}

type qsUpload struct {
	delimiter rune
	header    bool
	start     int64
}

// qsSettings combines the manifest's globalUploadSettings, the dataset's
// UploadSettings (which take precedence) and the documented defaults.
func qsSettings(global, local map[string]any) (qsUpload, string) {
	u := qsUpload{delimiter: ',', header: true, start: 1}
	format := "CSV"
	for name, value := range global {
		text, _ := value.(string)
		switch name {
		case "format":
			format = text
		case "delimiter":
			if !qsDelimiter(text) {
				return u, "globalUploadSettings.delimiter must be one printable character other than a double quote."
			}
			u.delimiter, _ = utf8.DecodeRuneInString(text)
		case "textqualifier":
			if text != `"` {
				return u, "The simulator reads only the double quote text qualifier."
			}
		case "containsHeader":
			switch value {
			case "true", true:
				u.header = true
			case "false", false:
				u.header = false
			default:
				return u, "globalUploadSettings.containsHeader must be true or false."
			}
		default:
			return u, "globalUploadSettings." + name + " is not a manifest setting."
		}
	}
	_, explicit := global["delimiter"]
	if f, ok := local["Format"].(string); ok {
		format = f
	}
	if format != "CSV" && format != "TSV" {
		return u, "The simulator reads CSV and TSV files only; the format is " + format + "."
	}
	if format == "TSV" && !explicit {
		u.delimiter = '\t'
	}
	if d, ok := local["Delimiter"].(string); ok {
		u.delimiter, _ = utf8.DecodeRuneInString(d)
	}
	if h, ok := local["ContainsHeader"].(bool); ok {
		u.header = h
	}
	switch s := local["StartFromRow"].(type) {
	case int64:
		u.start = s
	case json.Number:
		// A stored dataset decodes numbers as json.Number.
		if n, err := s.Int64(); err == nil {
			u.start = n
		}
	}
	return u, ""
}

// qsCount parses one file and counts the rows that fit the columns. Values are
// matched to the declared columns by position; a header row is skipped and not
// compared. A row with another number of fields, or with a field longer than
// the documented 2,047 characters, is dropped.
func qsCount(data []byte, u qsUpload, columns int) (int64, int64, string) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return 0, 0, "the file is not UTF-8 text without NUL characters."
	}
	reader := csv.NewReader(bytes.NewReader(data))
	reader.Comma = u.delimiter
	reader.FieldsPerRecord = -1
	var ingested, dropped int64
	skip := u.start - 1
	if u.header {
		skip++
	}
	for {
		record, err := reader.Read()
		if err == io.EOF {
			return ingested, dropped, ""
		}
		if err != nil {
			return 0, 0, "the file is not valid delimited text: " + err.Error() + "."
		}
		if skip > 0 {
			skip--
			continue
		}
		fits := len(record) == columns
		for _, field := range record {
			if utf8.RuneCountInString(field) > qsMaxField {
				fits = false
			}
		}
		if fits {
			ingested++
		} else {
			dropped++
		}
	}
}

// qsDataSetRow is a stored dataset.
type qsDataSetRow struct {
	ARN, ID, Name, Source string
	Physical              map[string]any
	Columns               []string
	Gen, Rows             int64
	Created, Updated, Seq int64
}

type qsQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (q *request) qsLoadDataSet(db qsQuerier, arn string) (qsDataSetRow, error) {
	var d qsDataSetRow
	var physical, columns string
	err := db.QueryRowContext(q.ctx, "SELECT arn,id,name,source_arn,physical,columns,gen,total_rows,created_ms,updated_ms,seq FROM aws_qs_data_sets WHERE arn=? AND region=?", arn, q.region).
		Scan(&d.ARN, &d.ID, &d.Name, &d.Source, &physical, &columns, &d.Gen, &d.Rows, &d.Created, &d.Updated, &d.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		return d, qsNotFound("Dataset %s was not found.", strings.TrimPrefix(arn, q.qsARN("dataset", "")))
	}
	if err != nil {
		return d, err
	}
	reader := json.NewDecoder(strings.NewReader(physical))
	reader.UseNumber()
	if reader.Decode(&d.Physical) != nil || json.Unmarshal([]byte(columns), &d.Columns) != nil || len(d.Columns) == 0 ||
		q.qsShaped("PhysicalTableMap", d.Physical) != nil {
		return d, errors.New("stored Quick Sight dataset is damaged")
	}
	return d, nil
}

// qsWriteDataSet creates or replaces a dataset and runs its ingestion.
func (q *request) qsWriteDataSet() (map[string]any, error) {
	t, err := q.qsParseTable()
	if err != nil {
		return nil, err
	}
	id, _ := q.input["DataSetId"].(string)
	name, _ := q.input["Name"].(string)
	arn := q.qsARN("dataset", id)
	if q.op.Name == "UpdateDataSet" {
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
	}
	// The reference lists the datasource resource for both operations and
	// PassDataSource as their dependent action.
	if err := q.authorize(t.Source); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("quicksight:PassDataSource", t.Source); err != nil {
		return nil, err
	}
	if _, err := q.qsSourceARN(t.Source); err != nil {
		return nil, err
	}
	run, err := q.qsIngest(t)
	if err != nil {
		return nil, err
	}
	ingestion := qsRequestID()
	requestType := "INITIAL_INGESTION"
	if q.op.Name == "UpdateDataSet" {
		requestType = "EDIT"
	}
	physical, _ := json.Marshal(q.input["PhysicalTableMap"])
	columns, _ := json.Marshal(t.Columns)
	now := q.now().UnixMilli()
	err = q.commit(func(tx *sql.Tx) error {
		var gen string
		err := tx.QueryRowContext(q.ctx, "SELECT "+qsSourceVersion+" FROM aws_qs_data_sources WHERE arn=? AND region=?", t.Source, q.region).Scan(&gen)
		if errors.Is(err, sql.ErrNoRows) {
			return qsNotFound("Data source %s was not found.", t.Source)
		}
		if err != nil {
			return err
		}
		if run.status == "COMPLETED" && gen != run.source {
			return qsConflict("The data source changed while the dataset was read; retry the request.")
		}
		if q.op.Name == "UpdateDataSet" {
			if _, err := q.qsLoadDataSet(tx, arn); err != nil {
				return err
			}
			if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_qs_data_sets SET name=?,source_arn=?,physical=?,columns=?,gen=gen+1,updated_ms=? WHERE arn=?", name, t.Source, string(physical), string(columns), now, arn)); err != nil {
				return err
			}
		} else {
			var count int
			var exists bool
			if err := tx.QueryRowContext(q.ctx, "SELECT count(*), coalesce(max(id=?),0) FROM aws_qs_data_sets WHERE region=?", id, q.region).Scan(&count, &exists); err != nil {
				return err
			}
			if exists {
				return qsExists("Dataset %s already exists.", id)
			}
			if count >= qsMaxSets {
				return qsLimit("The simulator keeps at most %d datasets per Region.", qsMaxSets)
			}
			seq, err := nextSeq(tx)
			if err != nil {
				return err
			}
			if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_qs_data_sets(arn,region,id,name,source_arn,physical,columns,created_ms,updated_ms,seq) VALUES(?,?,?,?,?,?,?,?,?,?)",
				arn, q.region, id, name, t.Source, string(physical), string(columns), now, now, seq)); err != nil {
				return err
			}
		}
		return q.qsRecord(tx, arn, ingestion, requestType, run, now)
	})
	if err != nil {
		return nil, err
	}
	return q.qsOut(map[string]any{"Arn": arn, "DataSetId": id, "IngestionArn": arn + "/ingestion/" + ingestion, "IngestionId": ingestion})
}

// qsRecord stores one finished ingestion, updates the dataset's row count when
// it completed and keeps the newest ingestions of the dataset.
func (q *request) qsRecord(tx *sql.Tx, set, id, requestType string, run *qsRun, now int64) error {
	seq, err := nextSeq(tx)
	if err != nil {
		return err
	}
	var errType, errMessage, ingested, dropped, total, size any
	if run.status == "FAILED" {
		errType, errMessage = run.errType, run.errMessage
	} else {
		ingested, dropped, total, size = run.ingested, run.dropped, run.ingested, run.size
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_qs_data_sets SET total_rows=? WHERE arn=?", run.ingested, set)); err != nil {
			return err
		}
	}
	if err := exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_qs_ingestions(data_set,id,status,error_type,error_message,rows_ingested,rows_dropped,total_rows,size_bytes,request_type,created_ms,seq)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, set, id, run.status, errType, errMessage, ingested, dropped, total, size, requestType, now, seq)); err != nil {
		return err
	}
	_, err = tx.ExecContext(q.ctx, "DELETE FROM aws_qs_ingestions WHERE data_set=? AND seq NOT IN (SELECT seq FROM aws_qs_ingestions WHERE data_set=? ORDER BY seq DESC LIMIT ?)", set, set, qsKeptIngestions)
	return err
}

func (q *request) qsDataSet() (map[string]any, error) {
	if q.op.Name == "ListDataSets" {
		limit, after, err := q.qsPage("")
		if err != nil {
			return nil, err
		}
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT arn,id,name,created_ms,updated_ms,seq FROM aws_qs_data_sets WHERE region=? AND seq>? ORDER BY seq LIMIT ?", q.region, after, limit+1)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var items []any
		var seqs []int64
		for rows.Next() {
			var arn, id, name string
			var created, updated, seq int64
			if err := rows.Scan(&arn, &id, &name, &created, &updated, &seq); err != nil {
				return nil, err
			}
			items = append(items, map[string]any{"Arn": arn, "DataSetId": id, "Name": name, "ImportMode": "SPICE", "CreatedTime": qsTime(created), "LastUpdatedTime": qsTime(updated),
				"RowLevelPermissionTagConfigurationApplied": false, "ColumnLevelPermissionRulesApplied": false})
			seqs = append(seqs, seq)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		page, token := q.qsPaged("", items, seqs, limit)
		out := map[string]any{"DataSetSummaries": qsList(page)}
		if token != "" {
			out["NextToken"] = token
		}
		return q.qsOut(out)
	}
	id, _ := q.input["DataSetId"].(string)
	arn := q.qsARN("dataset", id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if q.op.Name == "DeleteDataSet" {
		err := q.commit(func(tx *sql.Tx) error {
			res, err := tx.ExecContext(q.ctx, "DELETE FROM aws_qs_data_sets WHERE arn=? AND region=?", arn, q.region)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return qsNotFound("Dataset %s was not found.", id)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return q.qsOut(map[string]any{"Arn": arn, "DataSetId": id})
	}
	d, err := q.qsLoadDataSet(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	output := make([]any, 0, len(d.Columns))
	for _, column := range d.Columns {
		output = append(output, map[string]any{"Name": column, "Type": "STRING"})
	}
	return q.qsOut(map[string]any{"DataSet": map[string]any{"Arn": d.ARN, "DataSetId": d.ID, "Name": d.Name, "CreatedTime": qsTime(d.Created), "LastUpdatedTime": qsTime(d.Updated),
		"PhysicalTableMap": d.Physical, "OutputColumns": output, "ImportMode": "SPICE"}})
}

func (q *request) qsIngestion() (map[string]any, error) {
	set, _ := q.input["DataSetId"].(string)
	setARN := q.qsARN("dataset", set)
	id, _ := q.input["IngestionId"].(string)
	switch q.op.Name {
	case "ListIngestions":
		limit, after, err := q.qsPage(set)
		if err != nil {
			return nil, err
		}
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		if _, err := q.qsLoadDataSet(q.e.store.db, setARN); err != nil {
			return nil, err
		}
		rows, err := q.e.store.db.QueryContext(q.ctx, qsIngestionSelect+" WHERE data_set=? AND seq>? ORDER BY seq LIMIT ?", setARN, after, limit+1)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var items []any
		var seqs []int64
		for rows.Next() {
			item, seq, err := qsScanIngestion(rows, setARN)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
			seqs = append(seqs, seq)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		page, token := q.qsPaged(set, items, seqs, limit)
		out := map[string]any{"Ingestions": qsList(page)}
		if token != "" {
			out["NextToken"] = token
		}
		return q.qsOut(out)
	case "DescribeIngestion":
		if err := q.authorize(setARN + "/ingestion/" + id); err != nil {
			return nil, err
		}
		if _, err := q.qsLoadDataSet(q.e.store.db, setARN); err != nil {
			return nil, err
		}
		row := q.e.store.db.QueryRowContext(q.ctx, qsIngestionSelect+" WHERE data_set=? AND id=?", setARN, id)
		item, _, err := qsScanIngestion(row, setARN)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, qsNotFound("Ingestion %s of dataset %s was not found.", id, set)
		}
		if err != nil {
			return nil, err
		}
		return q.qsOut(map[string]any{"Ingestion": item})
	}
	if kind, ok := q.input["IngestionType"].(string); ok && kind != "FULL_REFRESH" {
		return nil, qsInvalid("IngestionType %s is not supported: the simulator keeps no incremental refresh configuration.", kind)
	}
	if err := q.authorize(setARN + "/ingestion/" + id); err != nil {
		return nil, err
	}
	d, err := q.qsLoadDataSet(q.e.store.db, setARN)
	if err != nil {
		return nil, err
	}
	t := qsTable{Source: d.Source, Columns: d.Columns}
	for _, value := range d.Physical {
		table, _ := value.(map[string]any)
		source, _ := table["S3Source"].(map[string]any)
		t.Settings, _ = source["UploadSettings"].(map[string]any)
	}
	run, err := q.qsIngest(t)
	if err != nil {
		return nil, err
	}
	now := q.now()
	err = q.commit(func(tx *sql.Tx) error {
		current, err := q.qsLoadDataSet(tx, setARN)
		if err != nil {
			return err
		}
		if current.Seq != d.Seq {
			return qsNotFound("Dataset %s was replaced while it was read.", set)
		}
		var gen sql.NullString
		if err := tx.QueryRowContext(q.ctx, "SELECT "+qsSourceVersion+" FROM aws_qs_data_sources WHERE arn=? AND region=?", d.Source, q.region).Scan(&gen); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// CreateIngestion declares no ConflictException: a dataset or data
		// source that changed while the files were read supersedes the run.
		if run.status == "COMPLETED" && (current.Gen != d.Gen || !gen.Valid || gen.String != run.source) {
			run = qsFailed("INGESTION_SUPERSEDED", "The dataset or its data source changed while the files were read.")
		}
		var exists bool
		var recent int
		since := now.Add(-24 * time.Hour).UnixMilli()
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_qs_refreshes WHERE data_set=? AND created_ms<=?", setARN, since); err != nil {
			return err
		}
		// The quota counts the refresh records, which history pruning never
		// removes, and FULL_REFRESH ingestions stored before they existed.
		if err := tx.QueryRowContext(q.ctx, `SELECT EXISTS(SELECT 1 FROM aws_qs_ingestions WHERE data_set=? AND id=?),
			(SELECT count(*) FROM (SELECT id FROM aws_qs_refreshes WHERE data_set=? AND created_ms>?
			 UNION SELECT id FROM aws_qs_ingestions WHERE data_set=? AND request_type='FULL_REFRESH' AND created_ms>?))`,
			setARN, id, setARN, since, setARN, since).Scan(&exists, &recent); err != nil {
			return err
		}
		if exists {
			return qsExists("Ingestion %s of dataset %s already exists.", id, set)
		}
		if recent >= qsIngestionsPerDay {
			return qsLimit("A dataset can be refreshed manually %d times in a 24-hour period.", qsIngestionsPerDay)
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_qs_refreshes(data_set,id,created_ms) VALUES(?,?,?)", setARN, id, now.UnixMilli())); err != nil {
			return err
		}
		return q.qsRecord(tx, setARN, id, "FULL_REFRESH", run, now.UnixMilli())
	})
	if err != nil {
		return nil, err
	}
	return q.qsOut(map[string]any{"Arn": setARN + "/ingestion/" + id, "IngestionId": id, "IngestionStatus": run.status})
}

const qsIngestionSelect = "SELECT id,status,error_type,error_message,rows_ingested,rows_dropped,total_rows,size_bytes,request_type,created_ms,seq FROM aws_qs_ingestions"

type qsScanner interface{ Scan(dest ...any) error }

func qsScanIngestion(row qsScanner, set string) (map[string]any, int64, error) {
	var id, status, requestType string
	var errType, errMessage sql.NullString
	var ingested, dropped, total, size sql.NullInt64
	var created, seq int64
	if err := row.Scan(&id, &status, &errType, &errMessage, &ingested, &dropped, &total, &size, &requestType, &created, &seq); err != nil {
		return nil, 0, err
	}
	item := map[string]any{"Arn": set + "/ingestion/" + id, "IngestionId": id, "IngestionStatus": status, "CreatedTime": qsTime(created),
		"IngestionTimeInSeconds": int64(0), "RequestSource": "MANUAL", "RequestType": requestType}
	if errType.Valid {
		item["ErrorInfo"] = map[string]any{"Type": errType.String, "Message": errMessage.String}
	}
	if ingested.Valid {
		item["RowInfo"] = map[string]any{"RowsIngested": ingested.Int64, "RowsDropped": dropped.Int64, "TotalRowsInDataset": total.Int64}
		item["IngestionSizeInBytes"] = size.Int64
	}
	return item, seq, nil
}

// quickSightBounds states what the simulator does and does not do.
// qsSourceVersion selects the identity of a data source row and its
// generation, so a source deleted and created again under the same ARN is
// not taken for the one that was read.
const qsSourceVersion = "seq||':'||gen"

var quickSightBounds = []string{
	"Folders and namespaces are stored records of the generic catalog. Data sources, datasets, SPICE ingestions, groups, analyses, dashboards with versions, and dashboard permissions are native (docs/aws-quicksight.md). There is no Quick Sight account subscription, user, template, theme, topic, embedding, refresh schedule, folder membership or rendering engine: every other official operation, including CancelIngestion, the analysis and dataset permission operations and every user operation, returns UnknownOperationException with HTTP 501. No row is created at start-up.",
	"A data source must have Type S3 and DataSourceParameters with S3Parameters.ManifestFileLocation only; every other type and parameter, S3Parameters.RoleArn, Credentials, Permissions, VpcConnectionProperties, SslProperties, Tags and FolderArns are refused with InvalidParameterValueException. Creating or updating a data source does not read the manifest. DataSourceId and DataSetId must be 1 to 128 (datasets: 96, as the model documents) characters without a slash or control character.",
	"A dataset has ImportMode SPICE and exactly one S3Source physical table of 1 to 2,000 STRING InputColumns (the model: for files that aren't JSON only STRING is supported; the user guide: 2,000 columns and 127-character column names). LogicalTableMap and every other optional member (ColumnGroups, FieldFolders, Permissions, row and column level security, Tags, DatasetParameters, FolderArns, PerformanceConfiguration, UseAs, DataPrepConfiguration, SemanticModelConfiguration) are refused, as are DIRECT_QUERY, the XLSX, JSON, CLF and ELF formats, a single-quote qualifier and CustomCellAddressRange. CreateDataSet and UpdateDataSet are authorized on the data source ARN (and UpdateDataSet also on the dataset ARN) with quicksight:PassDataSource on the data source, and the data source must exist in this Region (ResourceNotFoundException). OutputColumns equal the input columns; LogicalTableMap and ConsumedSpiceCapacityInBytes are not returned.",
	"An ingestion runs inside the request: CreateDataSet (INITIAL_INGESTION), UpdateDataSet (EDIT) and CreateIngestion (FULL_REFRESH only; INCREMENTAL_REFRESH is refused) evaluate the caller's own s3:GetObject on the manifest before reading it and on every object it lists before reading any of them (AWS reads with the Quick Sight service role; this is the simulator's choice; a denied object is PERMISSION_DENIED whether or not it exists, and is not named), read them from the native S3 store of the same Region, and record COMPLETED or FAILED at once with IngestionTimeInSeconds 0 and RequestSource MANUAL. The manifest is the documented JSON with fileLocations URIs (s3://bucket/key only; URIPrefixes are refused) and globalUploadSettings (format CSV or TSV, delimiter, textqualifier double quote, containsHeader, with the documented defaults CSV, comma, double quote and true); the dataset's UploadSettings take precedence (the simulator's choice). Values are matched to the columns by position; a header row and the rows before StartFromRow are skipped; a row with another number of fields or a field over 2,047 characters is dropped and counted in RowsDropped. Errors are FAILED ingestions with ErrorInfo: DATA_SOURCE_NOT_FOUND, S3_MANIFEST_ERROR, S3_FILE_INACCESSIBLE (missing, another Region or too large), PERMISSION_DENIED, DATA_SET_SIZE_LIMIT_EXCEEDED, CUSTOMER_ERROR (text that is not UTF-8, has NUL or is not valid delimited text; the mapping is the simulator's) and INGESTION_SUPERSEDED (the dataset, the data source or the manifest changed while the files were authorized or read). A FAILED ingestion keeps the dataset's previous row count. Simulator limits: a 64 KiB manifest, 16 files of at most 1 MiB, 4 MiB per ingestion. CreateIngestion counts the documented 32 manual refreshes per dataset in a rolling 24 hours on the engine clock (LimitExceededException); the newest 100 ingestions of a dataset are kept, and the manual refreshes of the last 24 hours are counted from their own records, so pruning the history never frees quota. A dataset write whose data source changed after its files were read answers ConflictException. Rows are counted, not stored, so no query or visual can read them.",
	"Groups exist only in the default namespace, in each Region separately (AWS keeps them in the identity Region), with at most the documented 10,000 per namespace; another namespace is refused with InvalidParameterValueException. PrincipalId is not returned. Deleting a group removes its dashboard permissions in the same transaction (the simulator's choice).",
	"An analysis or dashboard needs a Definition: SourceEntity, Parameters, ThemeArn, Tags, FolderArns, analysis Permissions, LinkSharingConfiguration and LinkEntities are refused. Each declared dataset must exist in this Region (ResourceNotFoundException) and is authorized with quicksight:PassDataSet; every object of the definition that carries a DataSetIdentifier must name a declared identifier, and its ColumnName a column of that dataset or a calculated field of it (InvalidParameterValueException; AWS reports some of these as asset errors instead). Expressions, visuals and layouts are stored and returned as sent, never evaluated or rendered. ValidationStrategy is accepted and changes nothing. Status is CREATION_SUCCESSFUL or UPDATE_SUCCESSFUL at once. DescribeAnalysisDefinition and DescribeDashboardDefinition are authorized as quicksight:DescribeAnalysis and quicksight:DescribeDashboard. ListAnalyses, ListDashboards, SearchDashboards and ListGroups are authorized on \"*\" although the reference lists the analysis, dashboard and group resource types for them; which ARN AWS evaluates for a list is unverified, so a policy scoped to dashboard/* does not allow them here.",
	"DeleteAnalysis schedules the deletion after RecoveryWindowInDays (7 to 30, default 30) and returns DeletionTime; ForceDeleteWithoutRecovery deletes at once and cannot be combined with a window. A scheduled analysis reads as DELETED in DescribeAnalysis and ListAnalyses until the window ends on the engine clock, then is gone and removed by the next analysis write; RestoreAnalysis restores it (InvalidParameterValueException when it is not scheduled, RestoreToFolders true is refused), and UpdateAnalysis or a second scheduled delete answer ConflictException.",
	"A dashboard is created with version 1 published. UpdateDashboard adds the next version without publishing it; UpdateDashboardPublishedVersion publishes a stored version. DescribeDashboard and DescribeDashboardDefinition read VersionNumber, AliasName $LATEST or $PUBLISHED, or by default the published version; any other alias is ResourceNotFoundException. DeleteDashboard with VersionNumber removes that version, except the published one (ConflictException); version numbers are never reused. Simulator limits: 100 data sources, 100 datasets, 100 analyses and 100 dashboards per Region and 100 versions per dashboard (LimitExceededException).",
	"Dashboard permissions are grants of quicksight: actions to groups of the default namespace in this Region; user, namespace and IAM principals are refused (no users exist), and a missing group is ResourceNotFoundException. GrantPermissions adds actions and RevokePermissions removes them; one principal cannot be in both; a principal keeps at most 20 actions and a dashboard at most 64 principals (the model's list maximums). Which action combinations AWS accepts is not documented on a page the simulator could read, so any quicksight: action is stored. SearchDashboards takes exactly one filter: DASHBOARD_NAME matches a case-sensitive substring; the ownership filters need StringEquals and a group ARN, a group is an owner when it holds quicksight:UpdateDashboardPermissions (the simulator's definition) and a viewer when it holds any action, and the indirect filters equal the direct ones because groups have no members and folders carry no permissions. QUICKSIGHT_USER is refused.",
	"AwsAccountId must be the simulator account. AccessDeniedException answers HTTP 401, as the model and the operation pages state (the Common Errors page lists 403). Lists page in creation order (versions in ascending number) with MaxResults 1 to 100 (default 100, the simulator's choice) and a NextToken bound to the operation, Region and list (InvalidNextTokenException). Responses carry Status and RequestId. Timestamps keep milliseconds. Tags of the generic folder and namespace rows work as before; the native resources keep no tags, so TagResource on their ARNs answers ResourceNotFoundException. The limits of 100 folders and 100 namespaces per Region are local; a folder is a flat container, permissions and a nonempty ParentFolderArn are refused, a duplicate FolderId or namespace fails with ConflictException where AWS answers ResourceExistsException, a namespace is CREATED at once with CapacityRegion set to the Region, and the default namespace is not a stored namespace.",
}
