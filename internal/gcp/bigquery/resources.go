package bigquery

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Local bounds; BigQuery has no limit on datasets, tables or rows.
const (
	maxDatasets     = 100
	maxTablesPer    = 100 // tables of a dataset
	maxColumns      = 100
	maxTableRows    = 10_000
	maxTableBytes   = 4 << 20 // stored rows of a table
	maxProjectBytes = 32 << 20
	defaultPage     = 50
	maxPage         = 1000
)

// The rows of a table are JSON arrays of texts and nulls by column; a row that
// is older than a column has no element for it. revision counts the changes of
// metadata, for the etag. row_count and stored_bytes follow gcp_bigquery_rows
// in every transaction, and logical_bytes is what numBytes returns.
const schemaSQL = `CREATE TABLE IF NOT EXISTS gcp_bigquery_datasets(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, id TEXT NOT NULL, location TEXT NOT NULL, body TEXT NOT NULL,
 revision INTEGER NOT NULL DEFAULT 1, created INTEGER NOT NULL, modified INTEGER NOT NULL, UNIQUE(project, id));
CREATE TABLE IF NOT EXISTS gcp_bigquery_tables(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, dataset INTEGER NOT NULL REFERENCES gcp_bigquery_datasets(seq) ON DELETE CASCADE, id TEXT NOT NULL,
 body TEXT NOT NULL, revision INTEGER NOT NULL DEFAULT 1, created INTEGER NOT NULL, modified INTEGER NOT NULL,
 row_count INTEGER NOT NULL DEFAULT 0, stored_bytes INTEGER NOT NULL DEFAULT 0, logical_bytes INTEGER NOT NULL DEFAULT 0, UNIQUE(dataset, id));
CREATE TABLE IF NOT EXISTS gcp_bigquery_rows(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, table_seq INTEGER NOT NULL REFERENCES gcp_bigquery_tables(seq) ON DELETE CASCADE,
 insert_id TEXT NOT NULL, added INTEGER NOT NULL, cells TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS gcp_bigquery_rows_table ON gcp_bigquery_rows(table_seq, seq);
CREATE TABLE IF NOT EXISTS gcp_bigquery_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL,
 body TEXT NOT NULL, rows TEXT NOT NULL, UNIQUE(project, location, id))`

// metadata is what datasets and tables have in common. A null member of a
// patch removes the value, so every value is a pointer.
type metadata struct {
	FriendlyName *string            `json:"friendlyName,omitempty"`
	Description  *string            `json:"description,omitempty"`
	Labels       map[string]*string `json:"labels,omitempty"`
	Fields       []field            `json:"fields,omitempty"` // of a table
}

type field struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Mode        string `json:"mode"`
	Description string `json:"description,omitempty"`
	kind        kind
}

// record is a stored dataset or table.
type record struct {
	seq                         int64
	id, location                string // the location is that of the dataset
	created, modified, revision int64
	metadata
	rows, stored, logical int64 // of a table
}

func (r *record) etag() string {
	return base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%d.%d", r.seq, r.revision))
}

// checkMatch applies If-Match, which clients send with an etag they have read.
func (q *request) checkMatch(r *record) error {
	if given := q.header.Get("If-Match"); given != "" && given != "*" && strings.Trim(given, `"`) != r.etag() {
		return &apiError{412, "conditionNotMet", "Precondition Failed"}
	}
	return nil
}

var labelKey = regexp.MustCompile(`^[\p{Ll}\p{Lo}][\p{Ll}\p{Lo}\p{N}_-]{0,62}$`)
var labelValue = regexp.MustCompile(`^[\p{Ll}\p{Lo}\p{N}_-]{0,63}$`)

// change applies the members of a request to the stored metadata as a JSON
// merge patch.
func (m *metadata) change(given map[string]json.RawMessage) error {
	if err := errors.Join(decode(given, "friendlyName", &m.FriendlyName), decode(given, "description", &m.Description), decode(given, "labels", &m.Labels)); err != nil {
		return err
	}
	for _, text := range []**string{&m.FriendlyName, &m.Description} {
		if *text != nil && **text == "" {
			*text = nil
		} else if *text != nil && utf8.RuneCountInString(**text) > 16384 {
			return invalid("friendlyName and description have at most 16,384 characters.")
		}
	}
	if err := checkLabels(m.Labels); err != nil {
		return err
	}
	if raw, ok := given["schema"]; ok {
		fields, err := readSchema(raw)
		if err != nil {
			return err
		}
		m.Fields = fields
	}
	return nil
}

func checkLabels(labels map[string]*string) error {
	for key, text := range labels {
		if text == nil {
			delete(labels, key)
		} else if !labelKey.MatchString(key) || !labelValue.MatchString(*text) {
			return invalid("Invalid label " + clip(key) + ": keys and values have at most 63 lowercase letters, digits, underscores and dashes, and a key begins with a letter.")
		}
	}
	if len(labels) > 64 {
		return invalid("A resource has at most 64 labels.")
	}
	return nil
}

// show adds what lists return as well; describe adds the rest.
func (m *metadata) show(reply object) {
	if m.FriendlyName != nil {
		reply["friendlyName"] = *m.FriendlyName
	}
	if len(m.Labels) > 0 {
		reply["labels"] = m.Labels
	}
}

func (m *metadata) describe(reply object) {
	if m.Description != nil {
		reply["description"] = *m.Description
	}
}

var columnName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,299}$`)
var reservedColumns = []string{"_TABLE_", "_FILE_", "_PARTITION", "_ROW_TIMESTAMP", "__ROOT__", "_COLIDENTIFIER", "_CHANGE_SEQUENCE_NUMBER", "_CHANGE_TYPE", "_CHANGE_TIMESTAMP"}

func readSchema(raw []byte) ([]field, error) {
	given, err := members(raw, "schema", "fields", "")
	if err != nil {
		return nil, err
	}
	var list []json.RawMessage
	if err := decode(given, "fields", &list); err != nil {
		return nil, err
	}
	if len(list) == 0 || len(list) > maxColumns {
		return nil, invalid("schema.fields must hold 1 to 100 columns in the simulator.")
	}
	fields, seen := make([]field, len(list)), map[string]bool{}
	for i, one := range list {
		what := "schema.fields[" + decimal(i) + "]"
		given, err := members(one, what, "name type mode description", "")
		if err != nil {
			return nil, err
		}
		f := field{Mode: "NULLABLE"}
		if err := errors.Join(decode(given, "name", &f.Name), decode(given, "type", &f.Type), decode(given, "mode", &f.Mode), decode(given, "description", &f.Description)); err != nil {
			return nil, err
		}
		upper, known := strings.ToUpper(f.Name), false
		if !columnName.MatchString(f.Name) || slices.ContainsFunc(reservedColumns, func(prefix string) bool { return strings.HasPrefix(upper, prefix) }) {
			return nil, invalid("Invalid field name " + clip(f.Name) + ": it must begin with a letter or an underscore, have at most 300 letters, digits and underscores and not begin with a reserved prefix.")
		}
		if seen[upper] {
			return nil, invalid("Field " + clip(f.Name) + " already exists in schema")
		}
		seen[upper] = true
		if f.kind, known = kindOf(f.Type); !known {
			return nil, invalid("Type " + clip(f.Type) + " of field " + clip(f.Name) + " is not supported by the simulator: use STRING, INTEGER, FLOAT, BOOLEAN, DATE or TIMESTAMP.")
		}
		f.Type = apiNames[f.kind]
		if f.Mode = strings.ToUpper(f.Mode); f.Mode != "NULLABLE" && f.Mode != "REQUIRED" {
			return nil, invalid("Mode " + clip(f.Mode) + " of field " + clip(f.Name) + " is not supported by the simulator: use NULLABLE or REQUIRED.")
		}
		if utf8.RuneCountInString(f.Description) > 1024 {
			return nil, invalid("The description of a field has at most 1,024 characters.")
		}
		fields[i] = f
	}
	return fields, nil
}

// extend checks a new schema against the current one: columns stay, may become
// NULLABLE, and new ones are NULLABLE and come last.
func extend(name string, current, wanted []field) ([]field, error) {
	refuse := func(why string) ([]field, error) {
		return nil, invalid("Provided Schema does not match Table " + name + ". " + why)
	}
	find := func(fields []field, name string) int {
		return slices.IndexFunc(fields, func(f field) bool { return strings.EqualFold(f.Name, name) })
	}
	var all []field
	for _, old := range current {
		at := find(wanted, old.Name)
		switch {
		case at < 0:
			return refuse("Field " + old.Name + " is missing in new schema")
		case wanted[at].kind != old.kind:
			return refuse("Field " + old.Name + " has changed type from " + old.Type + " to " + wanted[at].Type)
		case old.Mode == "NULLABLE" && wanted[at].Mode != "NULLABLE":
			return refuse("Field " + old.Name + " has changed mode from NULLABLE to REQUIRED")
		}
		wanted[at].Name = old.Name
		all = append(all, wanted[at])
	}
	for _, f := range wanted {
		if find(current, f.Name) >= 0 {
			continue
		}
		if f.Mode != "NULLABLE" {
			return refuse("Cannot add required fields to an existing schema. (field: " + f.Name + ")")
		}
		all = append(all, f)
	}
	return all, nil
}

type scanner interface{ Scan(...any) error }

const datasetColumns = "seq, id, location, body, revision, created, modified"
const tableColumns = "t.seq, t.id, d.location, t.body, t.revision, t.created, t.modified, t.row_count, t.stored_bytes, t.logical_bytes"

func scanRecord(row scanner, counts ...any) (*record, error) {
	r, body := &record{}, ""
	err := row.Scan(append([]any{&r.seq, &r.id, &r.location, &body, &r.revision, &r.created, &r.modified}, counts...)...)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(body), &r.metadata); err != nil {
		return nil, err
	}
	for i := range r.Fields {
		known := false
		if r.Fields[i].kind, known = kindOf(r.Fields[i].Type); !known {
			return nil, errors.New("a stored BigQuery column has an unknown type")
		}
	}
	return r, nil
}

func scanTable(row scanner) (*record, error) {
	var rows, stored, logical int64
	r, err := scanRecord(row, &rows, &stored, &logical)
	if err == nil {
		r.rows, r.stored, r.logical = rows, stored, logical
	}
	return r, err
}

func (e *Engine) datasetName(id string) string { return "Dataset " + e.config.Project + ":" + id }

func (e *Engine) tableName(dataset, id string) string {
	return "Table " + e.config.Project + ":" + dataset + "." + id
}

func (e *Engine) loadDataset(tx *sql.Tx, id string) (*record, error) {
	r, err := scanRecord(tx.QueryRow("SELECT "+datasetColumns+" FROM gcp_bigquery_datasets WHERE project=? AND id=?", e.config.Project, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound(e.datasetName(id))
	}
	return r, err
}

func (e *Engine) loadTable(tx *sql.Tx, dataset, id string) (*record, error) {
	owner, err := e.loadDataset(tx, dataset)
	if err != nil {
		return nil, err
	}
	r, err := scanTable(tx.QueryRow("SELECT "+tableColumns+" FROM gcp_bigquery_tables t JOIN gcp_bigquery_datasets d ON d.seq=t.dataset WHERE t.dataset=? AND t.id=?", owner.seq, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound(e.tableName(dataset, id))
	}
	return r, err
}

func (e *Engine) datasetReference(id string) object {
	return object{"projectId": e.config.Project, "datasetId": id}
}

func (e *Engine) tableReference(dataset, id string) object {
	return object{"projectId": e.config.Project, "datasetId": dataset, "tableId": id}
}

func (e *Engine) datasetEntry(r *record) object {
	entry := object{"kind": "bigquery#dataset", "id": e.config.Project + ":" + r.id, "datasetReference": e.datasetReference(r.id), "location": r.location}
	r.show(entry)
	return entry
}

func (e *Engine) dataset(r *record) object {
	reply := e.datasetEntry(r)
	r.describe(reply)
	reply["etag"], reply["type"] = r.etag(), "DEFAULT"
	reply["creationTime"], reply["lastModifiedTime"] = decimal(r.created), decimal(r.modified)
	return reply
}

func (e *Engine) tableEntry(dataset string, r *record) object {
	entry := object{"kind": "bigquery#table", "id": e.config.Project + ":" + dataset + "." + r.id, "tableReference": e.tableReference(dataset, r.id),
		"type": "TABLE", "creationTime": decimal(r.created)}
	r.show(entry)
	return entry
}

func (e *Engine) table(dataset string, r *record) object {
	reply := e.tableEntry(dataset, r)
	r.describe(reply)
	reply["etag"], reply["location"], reply["schema"] = r.etag(), r.location, object{"fields": r.Fields}
	reply["lastModifiedTime"], reply["numRows"], reply["numBytes"] = decimal(r.modified), decimal(r.rows), decimal(r.logical)
	return reply
}

// reference reads a datasetReference or tableReference and checks it against
// the path. The last member is the ID of the resource.
func (e *Engine) reference(given map[string]json.RawMessage, name string, required bool, path ...string) (string, error) {
	raw, ok := given[name]
	if !ok {
		if required {
			return "", &apiError{400, "required", "Required parameter is missing: " + name}
		}
		return "", nil
	}
	parts := []string{"projectId", "datasetId", "tableId"}[:len(path)+2]
	inner, err := members(raw, name, strings.Join(parts, " "), "")
	if err != nil {
		return "", err
	}
	want, text := append([]string{e.config.Project}, path...), ""
	for i, part := range parts {
		text = ""
		if err := decode(inner, part, &text); err != nil {
			return "", err
		}
		if i < len(want) && text != "" && text != want[i] {
			return "", invalid(name + "." + part + " does not match the path of the request.")
		}
	}
	return text, nil
}

const outputOnly = "kind etag id selfLink creationTime lastModifiedTime type"

var datasetID = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// tableID also accepts every other ID of a path.
var tableID = regexp.MustCompile(`^[\p{L}\p{M}\p{N}\p{Pc}\p{Pd}\p{Zs}]+$`)

func validID(pattern *regexp.Regexp, id string) bool {
	return len(id) <= 1024 && pattern.MatchString(id)
}

// place returns the canonical name of a location, which BigQuery reads
// without regard to case.
func (e *Engine) place(location string) (string, error) {
	for _, known := range append([]string{"US", "EU"}, e.config.Regions...) {
		if strings.EqualFold(known, location) {
			return known, nil
		}
	}
	return "", invalid("Location " + clip(location) + " is not simulated.")
}

func (e *Engine) insertDataset(q *request) (object, error) {
	given, err := members(q.body, "dataset", "datasetReference friendlyName description labels location", outputOnly)
	if err != nil {
		return nil, err
	}
	id, err := e.reference(given, "datasetReference", true)
	if err != nil {
		return nil, err
	}
	if !validID(datasetID, id) {
		return nil, invalid("Invalid dataset ID " + clip(id) + ". Dataset IDs must be alphanumeric (plus underscores) and must be at most 1024 characters long.")
	}
	location := "US"
	if err := decode(given, "location", &location); err != nil {
		return nil, err
	}
	if location, err = e.place(location); err != nil {
		return nil, err
	}
	var m metadata
	if err := m.change(given); err != nil {
		return nil, err
	}
	var reply object
	err = e.transact(q.ctx, func(tx *sql.Tx) error {
		var exists bool
		var count int
		if err := tx.QueryRow("SELECT count(*), coalesce(max(id=?), 0) FROM gcp_bigquery_datasets WHERE project=?", id, e.config.Project).Scan(&count, &exists); err != nil {
			return err
		}
		if exists {
			return duplicate(e.datasetName(id))
		}
		if count >= maxDatasets {
			return quota("the simulator stores at most 100 datasets.")
		}
		body, err := json.Marshal(m)
		if err != nil {
			return err
		}
		now := e.now()
		if _, err := tx.Exec("INSERT INTO gcp_bigquery_datasets(project, id, location, body, created, modified) VALUES(?,?,?,?,?,?)", e.config.Project, id, location, string(body), now, now); err != nil {
			return err
		}
		r, err := e.loadDataset(tx, id)
		if err == nil {
			reply = e.dataset(r)
		}
		return err
	})
	return reply, err
}

func (e *Engine) now() int64 { return e.config.Now().UnixMilli() }

func (e *Engine) getDataset(q *request) (object, error) {
	var reply object
	err := e.transact(q.ctx, func(tx *sql.Tx) error {
		r, err := e.loadDataset(tx, q.ids[0])
		if err == nil {
			reply = e.dataset(r)
		}
		return err
	})
	return reply, err
}

// list reads one page of resources in the order of their IDs.
func (q *request) list(tx *sql.Tx, name string, scan func(scanner) (*record, error), show func(*record) object, statement string, values ...any) ([]any, string, error) {
	after, err := q.after(name)
	if err != nil {
		return nil, "", err
	}
	size, err := q.number("maxResults", defaultPage)
	if err != nil {
		return nil, "", err
	}
	size = min(size, maxPage)
	rows, err := tx.Query(statement, append(values, after, size+1)...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	entries, last := []any{}, ""
	for rows.Next() {
		r, err := scan(rows)
		if err != nil {
			return nil, "", err
		}
		if int64(len(entries)) == size {
			if size == 0 {
				return entries, "", nil
			}
			return entries, pageToken(name, last), nil
		}
		entries, last = append(entries, show(r)), r.id
	}
	return entries, "", rows.Err()
}

func (e *Engine) listDatasets(q *request) (object, error) {
	all, err := q.flag("all")
	if err != nil {
		return nil, err
	}
	reply := object{"kind": "bigquery#datasetList"}
	return reply, e.transact(q.ctx, func(tx *sql.Tx) error {
		// A dataset whose ID begins with an underscore is hidden.
		entries, next, err := q.list(tx, "datasets", func(row scanner) (*record, error) { return scanRecord(row) }, e.datasetEntry,
			"SELECT "+datasetColumns+" FROM gcp_bigquery_datasets WHERE project=? AND (? OR substr(id,1,1)<>'_') AND id>? ORDER BY id LIMIT ?", e.config.Project, all)
		if err == nil && next != "" {
			reply["nextPageToken"] = next
		}
		if len(entries) > 0 {
			reply["datasets"] = entries
		}
		return err
	})
}

func (e *Engine) patchDataset(q *request) (object, error) {
	given, err := members(q.body, "dataset", "datasetReference friendlyName description labels location", outputOnly)
	if err != nil {
		return nil, err
	}
	if id, err := e.reference(given, "datasetReference", false); err != nil || id != "" && id != q.ids[0] {
		return nil, errors.Join(err, invalid("datasetReference does not match the path of the request."))
	}
	var reply object
	err = e.transact(q.ctx, func(tx *sql.Tx) error {
		r, err := e.loadDataset(tx, q.ids[0])
		if err != nil {
			return err
		}
		if err := q.checkMatch(r); err != nil {
			return err
		}
		location := r.location
		if err := decode(given, "location", &location); err != nil {
			return err
		}
		if !strings.EqualFold(location, r.location) {
			return invalid("Cannot change the location of a dataset.")
		}
		if err := r.change(given); err != nil {
			return err
		}
		if err := e.save(tx, "gcp_bigquery_datasets", r); err != nil {
			return err
		}
		reply = e.dataset(r)
		return nil
	})
	return reply, err
}

// save stores changed metadata.
func (e *Engine) save(tx *sql.Tx, table string, r *record) error {
	body, err := json.Marshal(r.metadata)
	if err != nil {
		return err
	}
	r.revision++
	r.modified = max(e.now(), r.modified)
	_, err = tx.Exec("UPDATE "+table+" SET body=?, revision=?, modified=? WHERE seq=?", string(body), r.revision, r.modified, r.seq)
	return err
}

func (e *Engine) deleteDataset(q *request) (object, error) {
	contents, err := q.flag("deleteContents")
	if err != nil {
		return nil, err
	}
	return nil, e.transact(q.ctx, func(tx *sql.Tx) error {
		r, err := e.loadDataset(tx, q.ids[0])
		if err != nil {
			return err
		}
		if err := q.checkMatch(r); err != nil {
			return err
		}
		var used bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_bigquery_tables WHERE dataset=?)", r.seq).Scan(&used); err != nil {
			return err
		}
		if used && !contents {
			return &apiError{400, "resourceInUse", e.datasetName(r.id) + " is still in use"}
		}
		_, err = tx.Exec("DELETE FROM gcp_bigquery_datasets WHERE seq=?", r.seq)
		return err
	})
}

const tableOutputOnly = outputOnly + " location numRows numBytes"

func (e *Engine) insertTable(q *request) (object, error) {
	given, err := members(q.body, "table", "tableReference friendlyName description labels schema", tableOutputOnly)
	if err != nil {
		return nil, err
	}
	dataset := q.ids[0]
	id, err := e.reference(given, "tableReference", true, dataset)
	if err != nil {
		return nil, err
	}
	if !validID(tableID, id) {
		return nil, invalid("Invalid table ID " + clip(id) + ".")
	}
	if given["schema"] == nil {
		return nil, &apiError{400, "required", "Required parameter is missing: the simulator stores no table without a schema"}
	}
	var m metadata
	if err := m.change(given); err != nil {
		return nil, err
	}
	var reply object
	err = e.transact(q.ctx, func(tx *sql.Tx) error {
		owner, err := e.loadDataset(tx, dataset)
		if err != nil {
			return err
		}
		var exists bool
		var count int
		if err := tx.QueryRow("SELECT count(*), coalesce(max(id=?), 0) FROM gcp_bigquery_tables WHERE dataset=?", id, owner.seq).Scan(&count, &exists); err != nil {
			return err
		}
		if exists {
			return duplicate(e.tableName(dataset, id))
		}
		if count >= maxTablesPer {
			return quota("the simulator stores at most 100 tables of a dataset.")
		}
		body, err := json.Marshal(m)
		if err != nil {
			return err
		}
		now := e.now()
		if _, err := tx.Exec("INSERT INTO gcp_bigquery_tables(dataset, id, body, created, modified) VALUES(?,?,?,?,?)", owner.seq, id, string(body), now, now); err != nil {
			return err
		}
		r, err := e.loadTable(tx, dataset, id)
		if err == nil {
			reply = e.table(dataset, r)
		}
		return err
	})
	return reply, err
}

func (e *Engine) getTable(q *request) (object, error) {
	var reply object
	err := e.transact(q.ctx, func(tx *sql.Tx) error {
		r, err := e.loadTable(tx, q.ids[0], q.ids[1])
		if err == nil {
			reply = e.table(q.ids[0], r)
		}
		return err
	})
	return reply, err
}

func (e *Engine) listTables(q *request) (object, error) {
	reply := object{"kind": "bigquery#tableList"}
	return reply, e.transact(q.ctx, func(tx *sql.Tx) error {
		owner, err := e.loadDataset(tx, q.ids[0])
		if err != nil {
			return err
		}
		var total int
		if err := tx.QueryRow("SELECT count(*) FROM gcp_bigquery_tables WHERE dataset=?", owner.seq).Scan(&total); err != nil {
			return err
		}
		reply["totalItems"] = total
		entries, next, err := q.list(tx, "tables/"+owner.id, scanTable, func(r *record) object { return e.tableEntry(owner.id, r) },
			"SELECT "+tableColumns+" FROM gcp_bigquery_tables t JOIN gcp_bigquery_datasets d ON d.seq=t.dataset WHERE t.dataset=? AND t.id>? ORDER BY t.id LIMIT ?", owner.seq)
		if err == nil && next != "" {
			reply["nextPageToken"] = next
		}
		if len(entries) > 0 {
			reply["tables"] = entries
		}
		return err
	})
}

func (e *Engine) patchTable(q *request) (object, error) {
	given, err := members(q.body, "table", "tableReference friendlyName description labels schema", tableOutputOnly)
	if err != nil {
		return nil, err
	}
	dataset, id := q.ids[0], q.ids[1]
	if named, err := e.reference(given, "tableReference", false, dataset); err != nil || named != "" && named != id {
		return nil, errors.Join(err, invalid("tableReference does not match the path of the request."))
	}
	var reply object
	err = e.transact(q.ctx, func(tx *sql.Tx) error {
		r, err := e.loadTable(tx, dataset, id)
		if err != nil {
			return err
		}
		if err := q.checkMatch(r); err != nil {
			return err
		}
		current := r.Fields
		if err := r.change(given); err != nil {
			return err
		}
		if given["schema"] != nil {
			if r.Fields, err = extend(e.config.Project+":"+dataset+"."+id, current, r.Fields); err != nil {
				return err
			}
			if len(r.Fields) > maxColumns {
				return invalid("schema.fields must hold 1 to 100 columns in the simulator.")
			}
		}
		if err := e.save(tx, "gcp_bigquery_tables", r); err != nil {
			return err
		}
		reply = e.table(dataset, r)
		return nil
	})
	return reply, err
}

func (e *Engine) deleteTable(q *request) (object, error) {
	return nil, e.transact(q.ctx, func(tx *sql.Tx) error {
		r, err := e.loadTable(tx, q.ids[0], q.ids[1])
		if err != nil {
			return err
		}
		if err := q.checkMatch(r); err != nil {
			return err
		}
		_, err = tx.Exec("DELETE FROM gcp_bigquery_tables WHERE seq=?", r.seq)
		return err
	})
}
