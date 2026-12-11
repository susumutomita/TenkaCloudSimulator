package catalog

import (
	"bytes"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The full load: an S3 source endpoint describes its tables with an
// ExternalTableDefinition and holds CSV files under
// <BucketFolder>/<TablePath>; the task's selection rules choose tables; each
// selected table is validated against its column types and written to the
// target as <BucketFolder>/<schema>/<table>/LOAD00000001.csv. Every table runs
// inside its own savepoint, so a table that fails leaves the target as it was
// and the run records the table as "Table error".

// dmsTable is one table's checkpoint and statistics.
type dmsTable struct {
	Schema  string `json:"schema"`
	Table   string `json:"table"`
	State   string `json:"state"`
	Rows    int64  `json:"rows"`
	Start   string `json:"start,omitempty"`
	End     string `json:"end,omitempty"`
	Updated string `json:"updated,omitempty"`
	Message string `json:"message,omitempty"`
}

const (
	dmsCompleted = "Table completed"
	dmsErrored   = "Table error"
)

type dmsColumn struct {
	Name, Type               string
	Length, Precision, Scale int64
}

type dmsTableDef struct {
	Schema, Name, Path string
	Columns            []dmsColumn
}

var dmsColumnTypes = map[string]bool{"INT1": true, "INT2": true, "INT4": true, "INT8": true, "UINT1": true, "UINT2": true, "UINT4": true, "UINT8": true,
	"REAL4": true, "REAL8": true, "NUMERIC": true, "STRING": true, "BOOLEAN": true, "DATE": true, "DATETIME": true}

// dmsDocumentedTypes are the other ColumnType values the S3 source page lists.
var dmsDocumentedTypes = map[string]bool{"BYTE": true, "TIME": true, "BLOB": true, "CLOB": true}

// dmsJSON decodes exactly one JSON object.
func dmsJSON(member, text string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var out map[string]any
	if err := decoder.Decode(&out); err != nil || out == nil {
		return nil, invalid("%s must be one JSON object.", member)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, invalid("%s must be one JSON object.", member)
	}
	return out, nil
}

// dmsNumber reads a count written as a JSON number or a numeric string, as
// the S3 source examples write them.
func dmsNumber(v any) (int64, bool) {
	var text string
	switch n := v.(type) {
	case json.Number:
		text = string(n)
	case string:
		text = n
	default:
		return 0, false
	}
	i, err := strconv.ParseInt(text, 10, 64)
	return i, err == nil
}

func dmsKeys(object map[string]any, where string, allowed ...string) error {
	for key := range object {
		if !slices.Contains(allowed, key) {
			return invalid("ExternalTableDefinition: %s.%s is not supported by the local Database Migration Service.", where, key)
		}
	}
	return nil
}

func dmsName(where, value string) error {
	if value == "" || len(value) > 128 || strings.ContainsAny(value, "/\\") {
		return invalid("ExternalTableDefinition: %s must be 1 to 128 bytes without a slash.", where)
	}
	return dmsText("ExternalTableDefinition "+where, value, false)
}

// dmsParseTables validates an ExternalTableDefinition.
func dmsParseTables(text string) ([]dmsTableDef, error) {
	root, err := dmsJSON("ExternalTableDefinition", text)
	if err != nil {
		return nil, err
	}
	if err := dmsKeys(root, "definition", "TableCount", "Tables"); err != nil {
		return nil, err
	}
	tables, _ := root["Tables"].([]any)
	count, ok := dmsNumber(root["TableCount"])
	if !ok || count != int64(len(tables)) || count < 1 || count > dmsMaxTables {
		return nil, invalid("ExternalTableDefinition: TableCount must equal the number of Tables, 1 to %d in the local Database Migration Service.", dmsMaxTables)
	}
	var out []dmsTableDef
	for i, item := range tables {
		t, _ := item.(map[string]any)
		where := fmt.Sprintf("Tables[%d]", i)
		if t == nil {
			return nil, invalid("ExternalTableDefinition: %s must be an object.", where)
		}
		if err := dmsKeys(t, where, "TableName", "TablePath", "TableOwner", "TableColumns", "TableColumnsTotal"); err != nil {
			return nil, err
		}
		def := dmsTableDef{}
		def.Name, _ = t["TableName"].(string)
		def.Schema, _ = t["TableOwner"].(string)
		def.Path, _ = t["TablePath"].(string)
		if err := dmsName(where+".TableName", def.Name); err != nil {
			return nil, err
		}
		if err := dmsName(where+".TableOwner", def.Schema); err != nil {
			return nil, err
		}
		if strings.Trim(def.Path, "/") == "" || strings.HasPrefix(def.Path, "/") || strings.Contains(def.Path, "//") || len(def.Path) > 512 {
			return nil, invalid("ExternalTableDefinition: %s.TablePath must be a relative folder such as hr/employee/.", where)
		}
		if err := dmsText(where+".TablePath", def.Path, false); err != nil {
			return nil, err
		}
		for _, other := range out {
			if other.Schema == def.Schema && other.Name == def.Name {
				return nil, invalid("ExternalTableDefinition: table %s.%s is defined twice.", def.Schema, def.Name)
			}
		}
		columns, _ := t["TableColumns"].([]any)
		total, ok := dmsNumber(t["TableColumnsTotal"])
		if !ok || total != int64(len(columns)) || total < 1 || total > dmsMaxColumns {
			return nil, invalid("ExternalTableDefinition: %s.TableColumnsTotal must equal the number of TableColumns, 1 to %d.", where, dmsMaxColumns)
		}
		for j, raw := range columns {
			c, _ := raw.(map[string]any)
			at := fmt.Sprintf("%s.TableColumns[%d]", where, j)
			if c == nil {
				return nil, invalid("ExternalTableDefinition: %s must be an object.", at)
			}
			if err := dmsKeys(c, at, "ColumnName", "ColumnType", "ColumnLength", "ColumnNullable", "ColumnIsPk", "ColumnPrecision", "ColumnScale"); err != nil {
				return nil, err
			}
			col := dmsColumn{}
			col.Name, _ = c["ColumnName"].(string)
			col.Type, _ = c["ColumnType"].(string)
			if err := dmsName(at+".ColumnName", col.Name); err != nil {
				return nil, err
			}
			for _, prev := range def.Columns {
				if prev.Name == col.Name {
					return nil, invalid("ExternalTableDefinition: column %s of %s.%s is defined twice.", col.Name, def.Schema, def.Name)
				}
			}
			if dmsDocumentedTypes[col.Type] {
				return nil, invalid("ExternalTableDefinition: %s.ColumnType %s is not loaded by the local Database Migration Service.", at, col.Type)
			}
			if !dmsColumnTypes[col.Type] {
				return nil, invalid("ExternalTableDefinition: %s.ColumnType %q is not a documented column type.", at, col.Type)
			}
			for _, flag := range []string{"ColumnNullable", "ColumnIsPk"} {
				if v, ok := c[flag]; ok {
					if s, isText := v.(string); !(isText && (s == "true" || s == "false")) {
						if _, isBool := v.(bool); !isBool {
							return nil, invalid("ExternalTableDefinition: %s.%s must be true or false.", at, flag)
						}
					}
				}
			}
			if v, ok := c["ColumnLength"]; ok {
				if col.Length, ok = dmsNumber(v); !ok || col.Length < 1 || col.Length > math.MaxInt32 {
					return nil, invalid("ExternalTableDefinition: %s.ColumnLength must be 1 to 2147483647.", at)
				}
			}
			if col.Type == "STRING" && col.Length == 0 {
				return nil, invalid("ExternalTableDefinition: %s needs ColumnLength for a STRING column.", at)
			}
			if col.Type == "NUMERIC" {
				var okP, okS bool
				col.Precision, okP = dmsNumber(c["ColumnPrecision"])
				col.Scale, okS = dmsNumber(c["ColumnScale"])
				if _, has := c["ColumnScale"]; !has {
					col.Scale, okS = 0, true
				}
				if !okP || !okS || col.Precision < 1 || col.Precision > 38 || col.Scale < 0 || col.Scale > 31 || col.Scale > col.Precision {
					return nil, invalid("ExternalTableDefinition: %s needs ColumnPrecision 1 to 38 and ColumnScale 0 to 31, not above the precision.", at)
				}
			} else if _, has := c["ColumnPrecision"]; has {
				return nil, invalid("ExternalTableDefinition: %s.ColumnPrecision applies only to NUMERIC.", at)
			} else if _, has := c["ColumnScale"]; has {
				return nil, invalid("ExternalTableDefinition: %s.ColumnScale applies only to NUMERIC.", at)
			}
			def.Columns = append(def.Columns, col)
		}
		out = append(out, def)
	}
	return out, nil
}

type dmsRule struct {
	Schema, Table, Action string
	Order                 int64
}

// dmsParseMappings validates the selection rules of a TableMappings document.
func dmsParseMappings(text string) ([]dmsRule, error) {
	if err := dmsText("TableMappings", text, true); err != nil {
		return nil, err
	}
	root, err := dmsJSON("TableMappings", text)
	if err != nil {
		return nil, err
	}
	for key := range root {
		if key != "rules" {
			return nil, invalid("TableMappings.%s is not supported by the local Database Migration Service.", key)
		}
	}
	items, _ := root["rules"].([]any)
	var rules []dmsRule
	ids, names := map[string]bool{}, map[string]bool{}
	include := false
	for i, item := range items {
		r, _ := item.(map[string]any)
		if r == nil {
			return nil, invalid("TableMappings rule %d must be an object.", i+1)
		}
		if kind, _ := r["rule-type"].(string); kind != "selection" {
			return nil, invalid("TableMappings rule %d: rule-type %q is not supported; the local Database Migration Service applies selection rules only.", i+1, kind)
		}
		for key := range r {
			if !slices.Contains([]string{"rule-type", "rule-id", "rule-name", "object-locator", "rule-action", "load-order"}, key) {
				return nil, invalid("TableMappings rule %d: %s is not supported by the local Database Migration Service.", i+1, key)
			}
		}
		id, okID := r["rule-id"].(string)
		if n, isNumber := r["rule-id"].(json.Number); isNumber {
			id, okID = string(n), true
		}
		name, okName := r["rule-name"].(string)
		if !okID || !okName || id == "" || name == "" || ids[id] || names[name] {
			return nil, invalid("TableMappings rule %d needs a unique rule-id and a unique rule-name.", i+1)
		}
		if _, err := strconv.ParseUint(id, 10, 64); err != nil {
			return nil, invalid("TableMappings rule %d: rule-id must be numeric.", i+1)
		}
		ids[id], names[name] = true, true
		locator, _ := r["object-locator"].(map[string]any)
		rule := dmsRule{}
		rule.Schema, _ = locator["schema-name"].(string)
		rule.Table, _ = locator["table-name"].(string)
		if rule.Schema == "" || rule.Table == "" {
			return nil, invalid("TableMappings rule %d needs object-locator schema-name and table-name.", i+1)
		}
		for key, value := range locator {
			if key == "table-type" && value == "table" || key == "schema-name" || key == "table-name" {
				continue
			}
			return nil, invalid("TableMappings rule %d: object-locator %s is not supported by the local Database Migration Service.", i+1, key)
		}
		rule.Action, _ = r["rule-action"].(string)
		switch rule.Action {
		case "include", "explicit":
			include = true
		case "exclude":
		default:
			return nil, invalid("TableMappings rule %d: rule-action must be include, exclude or explicit.", i+1)
		}
		if rule.Action == "explicit" && (strings.Contains(rule.Schema, "%") || strings.Contains(rule.Table, "%")) {
			return nil, invalid("TableMappings rule %d: an explicit rule names one table without wildcards.", i+1)
		}
		if v, ok := r["load-order"]; ok {
			n, isNumber := dmsNumber(v)
			if !isNumber || n < 1 {
				return nil, invalid("TableMappings rule %d: load-order must be a positive integer.", i+1)
			}
			rule.Order = n
		}
		rules = append(rules, rule)
	}
	if !include {
		return nil, invalid("TableMappings needs at least one selection rule that includes tables.")
	}
	return rules, nil
}

// dmsLike matches a selection name in which % stands for any sequence.
func dmsLike(pattern, value string) bool {
	parts := strings.Split(pattern, "%")
	for i := range parts {
		parts[i] = regexp.QuoteMeta(parts[i])
	}
	return regexp.MustCompile("^" + strings.Join(parts, ".*") + "$").MatchString(value)
}

// dmsSelect returns the defined tables the rules select, highest load-order
// first and otherwise in definition order.
func dmsSelect(defs []dmsTableDef, rules []dmsRule) []dmsTableDef {
	type pick struct {
		def   dmsTableDef
		order int64
		index int
	}
	var picks []pick
	for i, def := range defs {
		included, excluded := false, false
		var order int64
		for _, r := range rules {
			if !dmsLike(r.Schema, def.Schema) || !dmsLike(r.Table, def.Name) {
				continue
			}
			if r.Action == "exclude" {
				excluded = true
			} else {
				included = true
				order = max(order, r.Order)
			}
		}
		if included && !excluded {
			picks = append(picks, pick{def, order, i})
		}
	}
	slices.SortStableFunc(picks, func(a, b pick) int {
		if a.order != b.order {
			if a.order > b.order {
				return -1
			}
			return 1
		}
		return a.index - b.index
	})
	out := make([]dmsTableDef, len(picks))
	for i, p := range picks {
		out[i] = p.def
	}
	return out
}

var (
	dmsNumeric  = regexp.MustCompile(`^[+-]?([0-9]+)(?:\.([0-9]+))?$`)
	dmsDateTime = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?$`)
)

// dmsCheckValue validates one non-null source value against its column type.
func dmsCheckValue(c dmsColumn, v string) bool {
	switch c.Type {
	case "INT1", "INT2", "INT4", "INT8":
		bits := map[string]int{"INT1": 8, "INT2": 16, "INT4": 32, "INT8": 64}[c.Type]
		_, err := strconv.ParseInt(v, 10, bits)
		return err == nil
	case "UINT1", "UINT2", "UINT4", "UINT8":
		bits := map[string]int{"UINT1": 8, "UINT2": 16, "UINT4": 32, "UINT8": 64}[c.Type]
		_, err := strconv.ParseUint(v, 10, bits)
		return err == nil
	case "REAL4", "REAL8":
		bits := 32
		if c.Type == "REAL8" {
			bits = 64
		}
		f, err := strconv.ParseFloat(v, bits)
		return err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) && !strings.ContainsAny(v, "xXpP_")
	case "NUMERIC":
		m := dmsNumeric.FindStringSubmatch(v)
		return m != nil && int64(len(strings.TrimLeft(m[1], "0"))) <= c.Precision-c.Scale && int64(len(m[2])) <= c.Scale
	case "STRING":
		return int64(len(v)) <= c.Length
	case "BOOLEAN":
		switch strings.ToLower(v) {
		case "true", "false", "1", "0":
			return true
		}
		return false
	case "DATE":
		_, err := time.Parse("2006-01-02", v)
		return err == nil
	case "DATETIME":
		if !dmsDateTime.MatchString(v) {
			return false
		}
		_, err := time.Parse("2006-01-02 15:04:05.999999999", v)
		return err == nil
	}
	return false
}

// dmsDataError is a table-level failure caused by the source data.
type dmsDataError struct{ message string }

func (e *dmsDataError) Error() string { return e.message }

func dmsJoin(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p = strings.Trim(p, "/"); p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "/")
}

// dmsRows parses and validates the rows of one table's source objects.
func dmsRows(def dmsTableDef, settings map[string]any, bucket string, objects []DMSObject) ([][]*string, error) {
	delimiter, _ := settings["CsvDelimiter"].(string)
	comma, _ := utf8.DecodeRuneInString(delimiter)
	nullValue, customNull := settings["CsvNullValue"].(string)
	skip := settings["IgnoreHeaderRows"] == int64(1)
	var rows [][]*string
	for _, object := range objects {
		where := "s3://" + bucket + "/" + object.Key
		switch {
		case !utf8.Valid(object.Data):
			return nil, &dmsDataError{where + " is not valid UTF-8."}
		case bytes.HasPrefix(object.Data, []byte("\xef\xbb\xbf")):
			return nil, &dmsDataError{where + " starts with a byte order mark."}
		case bytes.IndexByte(object.Data, 0) >= 0:
			return nil, &dmsDataError{where + " contains NUL bytes."}
		case bytes.IndexByte(object.Data, '\r') >= 0:
			return nil, &dmsDataError{where + " contains carriage returns; the row delimiter is a line feed."}
		}
		reader := csv.NewReader(bytes.NewReader(object.Data))
		reader.Comma = comma
		reader.FieldsPerRecord = -1 // a skipped header row may have any number of fields
		line := 0
		for {
			record, err := reader.Read()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, &dmsDataError{fmt.Sprintf("%s cannot be read as CSV: %v", where, err)}
			}
			line++
			if line == 1 && skip {
				continue
			}
			if len(record) != len(def.Columns) {
				return nil, &dmsDataError{fmt.Sprintf("%s record %d has %d fields; the table defines %d columns.", where, line, len(record), len(def.Columns))}
			}
			row := make([]*string, len(record))
			for i, value := range record {
				if customNull && value == nullValue || !customNull && value == "" {
					continue
				}
				if !dmsCheckValue(def.Columns[i], value) {
					return nil, &dmsDataError{fmt.Sprintf("%s record %d: column %s is not a valid %s.", where, line, def.Columns[i].Name, def.Columns[i].Type)}
				}
				row[i] = &record[i]
			}
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// dmsTarget renders the rows as the target CSV object.
func dmsTarget(def dmsTableDef, settings map[string]any, rows [][]*string) []byte {
	var out bytes.Buffer
	w := csv.NewWriter(&out)
	w.Comma, _ = utf8.DecodeRuneInString(settings["CsvDelimiter"].(string))
	nullValue, _ := settings["CsvNullValue"].(string)
	op, _ := settings["IncludeOpForFullLoad"].(bool)
	if header, _ := settings["AddColumnName"].(bool); header {
		names := make([]string, len(def.Columns))
		for i, c := range def.Columns {
			names[i] = c.Name
		}
		_ = w.Write(names)
	}
	for _, row := range rows {
		record := make([]string, 0, len(row)+1)
		if op {
			record = append(record, "I")
		}
		for _, value := range row {
			if value == nil {
				record = append(record, nullValue)
			} else {
				record = append(record, *value)
			}
		}
		_ = w.Write(record)
	}
	w.Flush()
	return out.Bytes()
}

// dmsRunInput is one start of a task or a serverless replication.
type dmsRunInput struct {
	Source, Target map[string]any
	Mappings       string
	Previous       []dmsTable
	Resume         bool
	Now            time.Time
}

// dmsRun loads every selected table that the checkpoint does not record as
// completed (all of them unless Resume). It returns the new checkpoint and a
// failure message when no table could be loaded.
func (q *request) dmsRun(tx *sql.Tx, in dmsRunInput) ([]dmsTable, string, error) {
	bridge := q.e.cfg.DMS
	if bridge == nil || bridge.Read == nil || bridge.Write == nil {
		return nil, "", dmsState("The local S3 bridge of the Database Migration Service is not configured.")
	}
	// Stored settings and mappings were validated when written; a record
	// that no longer validates is damaged and fails the request.
	stored, _ := in.Source["S3Settings"].(map[string]any)
	src, err := dmsS3Settings("source", q.e.cfg.Account, stored)
	if err != nil {
		return nil, "", fmt.Errorf("stored DMS source endpoint is damaged: %v", err)
	}
	stored, _ = in.Target["S3Settings"].(map[string]any)
	dst, err := dmsS3Settings("target", q.e.cfg.Account, stored)
	if err != nil {
		return nil, "", fmt.Errorf("stored DMS target endpoint is damaged: %v", err)
	}
	defs, _ := dmsParseTables(src["ExternalTableDefinition"].(string))
	rules, err := dmsParseMappings(in.Mappings)
	if err != nil {
		return nil, "", fmt.Errorf("stored DMS table mappings are damaged: %v", err)
	}
	selected := dmsSelect(defs, rules)
	if len(selected) == 0 {
		return []dmsTable{}, "No tables were selected: the table mappings match no table of the source endpoint's ExternalTableDefinition.", nil
	}
	now := dmsTime(in.Now)
	srcBucket, dstBucket := src["BucketName"].(string), dst["BucketName"].(string)
	srcFolder, _ := src["BucketFolder"].(string)
	dstFolder, _ := dst["BucketFolder"].(string)
	budget := dmsMaxRunBytes
	var out []dmsTable
	loaded := 0
	failure := ""
	for _, def := range selected {
		if in.Resume {
			if i := slices.IndexFunc(in.Previous, func(t dmsTable) bool { return t.Schema == def.Schema && t.Table == def.Name && t.State == dmsCompleted }); i >= 0 {
				out = append(out, in.Previous[i])
				loaded++
				continue
			}
		}
		entry := dmsTable{Schema: def.Schema, Table: def.Name, Start: now, Updated: now}
		if _, err := tx.ExecContext(q.ctx, "SAVEPOINT dms_table"); err != nil {
			return nil, "", err
		}
		rows, used, err := q.dmsLoadTable(tx, bridge, def, src, dst, srcBucket, dstBucket, srcFolder, dstFolder, budget)
		var problem *DMSProblem
		var data *dmsDataError
		switch {
		case err == nil:
			if _, err := tx.ExecContext(q.ctx, "RELEASE dms_table"); err != nil {
				return nil, "", err
			}
			budget -= used
			entry.State, entry.Rows, entry.End = dmsCompleted, rows, now
			loaded++
		case errors.As(err, &problem) || errors.As(err, &data):
			if _, rollbackErr := tx.ExecContext(q.ctx, "ROLLBACK TO dms_table"); rollbackErr != nil {
				return nil, "", rollbackErr
			}
			if _, releaseErr := tx.ExecContext(q.ctx, "RELEASE dms_table"); releaseErr != nil {
				return nil, "", releaseErr
			}
			entry.State, entry.Message = dmsErrored, err.Error()
			if failure == "" {
				failure = fmt.Sprintf("Table %s.%s: %s", def.Schema, def.Name, err.Error())
			}
		default:
			return nil, "", err
		}
		out = append(out, entry)
	}
	if loaded > 0 {
		failure = ""
	}
	return out, failure, nil
}

func (q *request) dmsLoadTable(tx *sql.Tx, bridge *DMSBridge, def dmsTableDef, src, dst map[string]any, srcBucket, dstBucket, srcFolder, dstFolder string, budget int) (int64, int, error) {
	role, _ := src["ServiceAccessRoleArn"].(string)
	objects, err := bridge.Read(q.ctx, tx, DMSRead{Region: q.region, Role: role, Bucket: srcBucket, Prefix: dmsJoin(srcFolder, def.Path) + "/",
		MaxObjects: dmsMaxObjects, MaxBytes: budget})
	if err != nil {
		return 0, 0, err
	}
	used := 0
	for _, o := range objects {
		used += len(o.Data)
	}
	rows, err := dmsRows(def, src, srcBucket, objects)
	if err != nil {
		return 0, 0, err
	}
	if len(rows) == 0 {
		// The S3 target guide creates a folder only for a table that contains records.
		return 0, used, nil
	}
	key := dmsJoin(dstFolder, def.Schema, def.Name, "LOAD00000001.csv")
	if len(key) > 1024 {
		return 0, 0, &dmsDataError{"The target object key exceeds 1024 bytes."}
	}
	role, _ = dst["ServiceAccessRoleArn"].(string)
	if err := bridge.Write(q.ctx, tx, DMSWrite{Region: q.region, Role: role, Bucket: dstBucket, Key: key, Data: dmsTarget(def, dst, rows)}); err != nil {
		return 0, 0, err
	}
	return int64(len(rows)), used, nil
}

// dmsStats summarizes a checkpoint as ReplicationTaskStats / ReplicationStats.
func dmsStats(tables []dmsTable) map[string]any {
	loaded, errored := 0, 0
	for _, t := range tables {
		if t.State == dmsCompleted {
			loaded++
		} else {
			errored++
		}
	}
	percent := 0
	if len(tables) > 0 {
		percent = loaded * 100 / len(tables)
	}
	return map[string]any{"FullLoadProgressPercent": int64(percent), "ElapsedTimeMillis": int64(0), "TablesLoaded": int64(loaded),
		"TablesLoading": int64(0), "TablesQueued": int64(0), "TablesErrored": int64(errored)}
}

// dmsTableStatistics pages a checkpoint as TableStatistics.
func (q *request) dmsTableStatistics(tables []dmsTable, min, max int, epoch string) ([]any, string, error) {
	filters, err := dmsFilters(q.input, "schema-name", "table-name", "table-state")
	if err != nil {
		return nil, "", err
	}
	after, limit, scope, err := q.dmsPage(min, max, 100, epoch)
	if err != nil {
		return nil, "", err
	}
	items := []any{}
	marker := ""
	for i, t := range tables {
		if int64(i) < after || !dmsMatch(filters, "schema-name", t.Schema) || !dmsMatch(filters, "table-name", t.Table) || !dmsMatch(filters, "table-state", t.State) {
			continue
		}
		if len(items) == limit {
			marker = dmsMarker(scope, int64(i))
			break
		}
		stat := map[string]any{"SchemaName": t.Schema, "TableName": t.Table, "Inserts": int64(0), "Deletes": int64(0), "Updates": int64(0), "Ddls": int64(0),
			"FullLoadRows": t.Rows, "FullLoadCondtnlChkFailedRows": int64(0), "FullLoadErrorRows": int64(0), "FullLoadReloaded": false, "TableState": t.State}
		if t.Start != "" {
			stat["FullLoadStartTime"] = t.Start
		}
		if t.End != "" {
			stat["FullLoadEndTime"] = t.End
		}
		if t.Updated != "" {
			stat["LastUpdateTime"] = t.Updated
		}
		items = append(items, stat)
	}
	return items, marker, nil
}
