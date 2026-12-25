package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/mainframe"
)

// The cataloged data sets of an application: sequential ones with records of one
// length. Imports and exports move them between the catalog and Amazon S3 with
// the permissions of the caller.

// m2DataSet reads a data set for a job, or nil when there is none.
func (e *Engine) m2DataSet(ctx context.Context, app, name string) (*mainframe.DataSet, error) {
	found := &mainframe.DataSet{Name: name}
	err := e.store.db.QueryRowContext(ctx, "SELECT length, data FROM aws_m2_data_sets WHERE application_arn=? AND name=?", app, name).Scan(&found.Length, &found.Data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return found, nil
}

// m2KeepDataSets stores what a job did to the catalog. Its refusal is an
// *EventDeliveryFailure, for attemptDelivery.
func m2KeepDataSets(ctx context.Context, tx *sql.Tx, app string, result mainframe.Result, now time.Time) error {
	if _, err := tx.ExecContext(ctx, "UPDATE aws_m2_data_sets SET referenced=? WHERE application_arn=? AND name IN (SELECT value FROM json_each(?))",
		now.Format(time.RFC3339Nano), app, m2JSON(result.Read)); err != nil {
		return err
	}
	for name, changed := range result.Changed {
		if changed == nil {
			if _, err := tx.ExecContext(ctx, "DELETE FROM aws_m2_data_sets WHERE application_arn=? AND name=?", app, name); err != nil {
				return err
			}
			continue
		}
		if err := m2PutDataSet(ctx, tx, app, name, changed.Length, changed.Data, now); err != nil {
			return err
		}
	}
	return m2Room(ctx, tx, app)
}

func m2PutDataSet(ctx context.Context, tx *sql.Tx, app, name string, length int, data []byte, now time.Time) error {
	if data == nil {
		data = []byte{}
	}
	at := now.Format(time.RFC3339Nano)
	_, err := tx.ExecContext(ctx, `INSERT INTO aws_m2_data_sets VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(application_arn, name) DO UPDATE SET length=excluded.length, data=excluded.data, updated=excluded.updated, referenced=excluded.referenced`,
		app, name, length, data, at, at, at)
	return err
}

// m2Room refuses more data sets than the simulator keeps.
func m2Room(ctx context.Context, tx *sql.Tx, app string) error {
	var count, size int64
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM aws_m2_data_sets WHERE application_arn=?), (SELECT coalesce(sum(length(data)),0) FROM aws_m2_data_sets)`, app).Scan(&count, &size); err != nil {
		return err
	}
	if count > m2MaxDataSets || size > m2MaxStoredData {
		return &EventDeliveryFailure{Reason: fmt.Sprintf("The simulator keeps at most %d data sets of one application and %d bytes of data sets of the account.", m2MaxDataSets, m2MaxStoredData)}
	}
	return nil
}

// m2ObjectOf splits an s3:// location.
func m2ObjectOf(location any) (bucket, key string, err error) {
	bucket, key, found := strings.Cut(strings.TrimPrefix(dataText(location), "s3://"), "/")
	if !found || bucket == "" || key == "" || !strings.HasPrefix(dataText(location), "s3://") {
		return "", "", invalid("The s3Location %q must be s3://bucket/key.", dataText(location))
	}
	return bucket, key, nil
}

// m2Import is one validated data set of an import request.
type m2Import struct {
	name, bucket, key string
	length            int
	lines             bool // LSEQ: lines of text instead of records of one length
	data              []byte
	failure           string
}

func m2Listed(input map[string]any, config string) ([]map[string]any, error) {
	given, _ := input[config].(map[string]any)
	if _, ok := given["s3Location"]; ok {
		return nil, invalid("The simulator does not read a list of data sets from Amazon S3. Give dataSets.")
	}
	items, _ := given["dataSets"].([]any)
	if len(items) == 0 || len(items) > m2MaxTaskDataSets {
		return nil, invalid("Give between 1 and %d data sets.", m2MaxTaskDataSets)
	}
	var out []map[string]any
	for _, item := range items {
		listed, _ := item.(map[string]any)
		out = append(out, listed)
	}
	return out, nil
}

func m2ReadImports(input map[string]any) ([]*m2Import, error) {
	items, err := m2Listed(input, "importConfig")
	if err != nil {
		return nil, err
	}
	var imports []*m2Import
	for _, item := range items {
		set, _ := item["dataSet"].(map[string]any)
		in := &m2Import{name: dataText(set["datasetName"])}
		if !mainframe.ValidName(in.name) || slices.ContainsFunc(imports, func(other *m2Import) bool { return other.name == in.name }) {
			return nil, invalid("%q is not a data set name in mainframe format, or it is listed twice.", in.name)
		}
		organization, _ := set["datasetOrg"].(map[string]any)
		ps, ok := organization["ps"].(map[string]any)
		if !ok {
			return nil, invalid("The simulator imports sequential data sets (ps) only, not %s.", in.name)
		}
		if storage := dataText(set["storageType"]); storage != "" && storage != "Database" {
			return nil, invalid("The simulator keeps data sets in its database. storageType must be Database or absent.")
		}
		if encoding := dataText(ps["encoding"]); encoding != "" && encoding != "A" && encoding != "ASCII" {
			return nil, invalid("The simulator imports data sets in ASCII (A) only.")
		}
		switch format := dataText(ps["format"]); format {
		case "F", "FB":
		case "LSEQ":
			in.lines = true
		default:
			return nil, invalid("The simulator imports the record formats F, FB and LSEQ, not %q.", format)
		}
		records, _ := set["recordLength"].(map[string]any)
		least, _ := Number(records["min"])
		most, _ := Number(records["max"])
		if in.length = int(most); least != most && !in.lines || most < 1 || most > mainframe.MaxRecord {
			return nil, invalid("The recordLength of %s must have the same min and max, between 1 and %d.", in.name, mainframe.MaxRecord)
		}
		external, _ := item["externalLocation"].(map[string]any)
		if in.bucket, in.key, err = m2ObjectOf(external["s3Location"]); err != nil {
			return nil, err
		}
		if strings.HasSuffix(in.key, "/") {
			return nil, invalid("The s3Location of %s must be one object.", in.name)
		}
		imports = append(imports, in)
	}
	return imports, nil
}

func m2CheckImport(input map[string]any) error {
	_, err := m2ReadImports(input)
	return err
}

// take makes records of the object.
func (in *m2Import) take(data []byte) {
	if in.lines {
		number := 0
		for line := range bytes.Lines(data) {
			line, number = bytes.TrimRight(line, "\r\n"), number+1
			if len(line) > in.length {
				in.failure = fmt.Sprintf("line %d is longer than the record length %d", number, in.length)
				return
			}
			if in.data = append(append(in.data, line...), bytes.Repeat([]byte(" "), in.length-len(line))...); len(in.data) > mainframe.MaxDataSet {
				break
			}
		}
	} else if in.data = data; len(data)%in.length != 0 {
		in.failure = fmt.Sprintf("the object has %d bytes, which is no multiple of the record length %d", len(data), in.length)
		return
	}
	if len(in.data) > mainframe.MaxDataSet {
		in.failure = fmt.Sprintf("the data set is larger than %d bytes", mainframe.MaxDataSet)
	}
}

// m2CreateDataSetImportTask imports at once and records how it went, because the
// data is already in the simulator.
func m2CreateDataSetImportTask(q *request) (map[string]any, error) {
	imports, err := m2ReadImports(q.input)
	if err != nil {
		return nil, err
	}
	// The permission on the application comes before those on the objects.
	if _, err := q.m2Authorize(); err != nil {
		return nil, err
	}
	for _, in := range imports {
		objects, err := q.m2Objects(in.bucket, in.key, 1, mainframe.MaxDataSet)
		var refused *ObjectRefusal
		if errors.As(err, &refused) {
			in.failure = refused.Message
		} else if err != nil {
			return nil, err
		} else {
			in.take(objects[0].Data)
		}
	}
	return q.m2Task("import", func(tx *sql.Tx, app *row) ([]string, error) {
		var failures []string
		for _, in := range imports {
			failure := in.failure
			if failure == "" {
				failure, err = attemptDelivery(q.ctx, tx, func() error {
					if err := m2PutDataSet(q.ctx, tx, app.ARN, in.name, in.length, in.data, q.now()); err != nil {
						return err
					}
					return m2Room(q.ctx, tx, app.ARN)
				})
				if err != nil {
					return nil, err
				}
			}
			if failure != "" {
				failures = append(failures, in.name+": "+failure)
			}
		}
		return failures, nil
	}, len(imports))
}

// m2Task records an import or export of total data sets, whose move returns
// what failed. Data sets do not change while a job may read them.
func (q *request) m2Task(kind string, move func(*sql.Tx, *row) ([]string, error), total int) (map[string]any, error) {
	id := ""
	err := q.m2Change(func(tx *sql.Tx, app *row) (err error) {
		if id, err = q.m2Replayed(tx, *app, kind); err != nil || id != "" {
			return err
		}
		if app.Document["environmentId"] == nil {
			return q.m2Conflict("Deploy the application before you import or export its data sets.")
		}
		jobs, err := q.m2UnfinishedJobs(tx, *app)
		if err != nil {
			return err
		}
		if len(jobs) > 0 {
			return q.m2Conflict("The application has %d batch jobs that did not finish.", len(jobs))
		}
		failures, err := move(tx, app)
		if err != nil {
			return err
		}
		task := &m2Entry{Kind: kind, ID: newID("alnum:26", ""), Status: "Completed"}
		id = task.ID
		if len(failures) > 0 {
			task.Status = "Failed"
		}
		task.Document = map[string]any{"taskId": id, "status": task.Status,
			"summary": map[string]any{"total": total, "succeeded": total - len(failures), "failed": len(failures), "inProgress": 0, "pending": 0}}
		if len(failures) > 0 {
			task.Document["statusReason"] = m2Reason(strings.Join(failures, "; "))
		}
		return q.m2Record(tx, *app, task, m2MaxTasks)
	})
	if err != nil {
		return nil, err
	}
	return q.m2Project(map[string]any{"taskId": id})
}

type m2Export struct{ name, bucket, key string }

func m2ReadExports(input map[string]any) ([]m2Export, error) {
	if _, ok := input["kmsKeyId"]; ok {
		return nil, invalid("The simulator does not encrypt exported data sets with a customer managed key. Omit kmsKeyId.")
	}
	items, err := m2Listed(input, "exportConfig")
	if err != nil {
		return nil, err
	}
	var exports []m2Export
	for _, item := range items {
		out := m2Export{name: dataText(item["datasetName"])}
		external, _ := item["externalLocation"].(map[string]any)
		if out.bucket, out.key, err = m2ObjectOf(external["s3Location"]); err != nil {
			return nil, err
		}
		if strings.HasSuffix(out.key, "/") {
			out.key += out.name
		}
		if slices.ContainsFunc(exports, func(other m2Export) bool { return other.bucket == out.bucket && other.key == out.key }) {
			return nil, invalid("Two data sets have the same s3Location.")
		}
		exports = append(exports, out)
	}
	return exports, nil
}

func m2CheckExport(input map[string]any) error {
	_, err := m2ReadExports(input)
	return err
}

// m2CreateDataSetExportTask writes the records of each data set to one object.
func m2CreateDataSetExportTask(q *request) (map[string]any, error) {
	exports, err := m2ReadExports(q.input)
	if err != nil {
		return nil, err
	}
	if _, err := q.m2Authorize(); err != nil {
		return nil, err
	}
	for _, out := range exports {
		if err := q.authorizeAction("s3:PutObject", "arn:aws:s3:::"+out.bucket+"/"+out.key); err != nil {
			return nil, err
		}
	}
	return q.m2Task("export", func(tx *sql.Tx, app *row) ([]string, error) {
		var failures []string
		for _, out := range exports {
			failure, err := attemptDelivery(q.ctx, tx, func() error { return q.m2Export(tx, app.ARN, out) })
			if err != nil {
				return nil, err
			}
			if failure != "" {
				failures = append(failures, out.name+": "+failure)
			}
		}
		return failures, nil
	}, len(exports))
}

func (q *request) m2Export(tx *sql.Tx, app string, out m2Export) error {
	var data []byte
	err := tx.QueryRowContext(q.ctx, "SELECT data FROM aws_m2_data_sets WHERE application_arn=? AND name=?", app, out.name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return &EventDeliveryFailure{Reason: "the application has no such data set"}
	}
	if err != nil {
		return err
	}
	if q.e.cfg.MainframeS3.Write == nil {
		return &EventDeliveryFailure{Reason: "the local S3 store is not connected"}
	}
	err = q.e.cfg.MainframeS3.Write(q.ctx, tx, q.region, out.bucket, out.key, "application/octet-stream", data)
	if refused := (*ObjectRefusal)(nil); errors.As(err, &refused) {
		return &EventDeliveryFailure{Reason: refused.Message}
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(q.ctx, "UPDATE aws_m2_data_sets SET referenced=? WHERE application_arn=? AND name=?", q.now().Format(time.RFC3339Nano), app, out.name)
	return err
}

const m2DataSetColumns = "name, length, length(data), created, updated, referenced"

func m2ScanDataSet(from interface{ Scan(...any) error }) (map[string]any, error) {
	var name, created, updated, referenced string
	var length, size int64
	err := from.Scan(&name, &length, &size, &created, &updated, &referenced)
	return map[string]any{"dataSetName": name, "recordLength": length, "fileSize": size, "creationTime": created, "lastUpdatedTime": updated, "lastReferencedTime": referenced}, err
}

func m2GetDataSetDetails(q *request) (map[string]any, error) {
	return q.m2Show(func(tx *sql.Tx, app row) (map[string]any, error) {
		name := dataText(q.input["dataSetName"])
		set, err := m2ScanDataSet(tx.QueryRowContext(q.ctx, "SELECT "+m2DataSetColumns+" FROM aws_m2_data_sets WHERE application_arn=? AND name=?", app.ARN, name))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, &fault{kind: "notfound", message: fmt.Sprintf("The application %s has no data set %s.", app.ID, name)}
		}
		set["dataSetOrg"] = map[string]any{"ps": map[string]any{"format": "FB", "encoding": "A"}}
		return set, err
	})
}

// m2ListDataSets lists the data sets by name. The name filter has the wild cards
// of the API reference: * for any text and % for one character.
func m2ListDataSets(q *request) (map[string]any, error) {
	return q.m2Show(func(tx *sql.Tx, app row) (map[string]any, error) {
		pattern := "*"
		if filter := dataText(q.input["nameFilter"]); filter != "" {
			pattern = strings.NewReplacer("[", "[[]", "?", "[?]", "%", "?").Replace(filter)
		}
		after, err := q.m2AfterName()
		if err != nil {
			return nil, err
		}
		prefix, size := dataText(q.input["prefix"]), q.m2PageSize()
		rows, err := tx.QueryContext(q.ctx, "SELECT "+m2DataSetColumns+` FROM aws_m2_data_sets
 WHERE application_arn=? AND name>? AND substr(name,1,length(?))=? AND name GLOB ? ORDER BY name LIMIT ?`, app.ARN, after, prefix, prefix, pattern, size+1)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		items, out := []any{}, map[string]any{}
		for rows.Next() {
			set, err := m2ScanDataSet(rows)
			if err != nil {
				return nil, err
			}
			if len(items) == size {
				out["nextToken"] = m2NameToken(dataText(items[size-1].(map[string]any)["dataSetName"]))
				break
			}
			set["dataSetOrg"], set["format"] = "PS", "FB"
			items = append(items, set)
		}
		out["dataSets"] = items
		return out, rows.Err()
	})
}
