package bigquery

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

const (
	insertIDWindow = time.Minute // BigQuery remembers an insertId for up to one minute
	maxPageBytes   = 1 << 20     // cells of one page
)

var decimalText = regexp.MustCompile(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?$`)

// readCell converts a JSON value to the type of a column.
func readCell(k kind, raw json.RawMessage) (value, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var given any
	if d.Decode(&given) != nil {
		return value{}, false
	}
	text, isText := given.(string)
	number, isNumber := given.(json.Number)
	if isNumber {
		text = number.String()
	}
	switch {
	case given == nil:
		return value{}, true
	case k == boolKind:
		if b, ok := given.(bool); ok {
			return boolValue(b), true
		}
		return boolValue(strings.EqualFold(text, "true")), isText && (strings.EqualFold(text, "true") || strings.EqualFold(text, "false"))
	case k == intKind && (isText || isNumber):
		n, err := strconv.ParseInt(text, 10, 64)
		return intValue(n), err == nil
	case k == floatKind && (isText || isNumber):
		if special, ok := map[string]float64{"NaN": math.NaN(), "Infinity": math.Inf(1), "-Infinity": math.Inf(-1)}[text]; ok {
			return floatValue(special), true
		}
		f, err := strconv.ParseFloat(text, 64)
		return floatValue(f + 0), err == nil && decimalText.MatchString(text) // -0 + 0 is 0
	case !isText:
		return value{}, false
	case k == stringKind:
		return stringValue(text), true
	}
	n := &node{value: stringValue(text)}
	ok := coerce(n, k)
	return n.value, ok
}

func rowError(location, message string) object {
	return object{"reason": "invalid", "location": location, "debugInfo": "", "message": message}
}

// readRow converts one row to the stored form and returns its logical size.
func readRow(fields []field, raw json.RawMessage, ignoreUnknown bool) ([]*string, int64, []any) {
	var given map[string]json.RawMessage
	if len(raw) == 0 || jsonwire.Object(raw, &given) != nil {
		return nil, 0, []any{rowError("", "The json member of a row must be one JSON object without repeated members.")}
	}
	cells, size, problems := make([]*string, len(fields)), int64(0), []any{}
	for _, name := range slices.Sorted(maps.Keys(given)) {
		at := slices.IndexFunc(fields, func(f field) bool { return strings.EqualFold(f.Name, name) })
		if at < 0 {
			if !ignoreUnknown && len(problems) < maxColumns {
				problems = append(problems, rowError(clip(name), "no such field: "+clip(name)+"."))
			}
			continue
		}
		v, ok := readCell(fields[at].kind, given[name])
		if !ok {
			problems = append(problems, rowError(fields[at].Name, "Cannot convert value to "+sqlNames[fields[at].kind]+" (bad value)."))
			continue
		}
		if v.kind != nullKind {
			text := v.text()
			cells[at] = &text
			size += v.size()
		}
	}
	if len(problems) == 0 {
		for i, f := range fields {
			if f.Mode == "REQUIRED" && cells[i] == nil {
				problems = append(problems, rowError(f.Name, "Missing required field: "+f.Name+"."))
			}
		}
	}
	return cells, size, problems
}

type newRow struct {
	insertID, cells string
	size            int64
}

func (e *Engine) insertAll(q *request) (object, error) {
	given, err := members(q.body, "request", "kind rows skipInvalidRows ignoreUnknownValues traceId", "")
	if err != nil {
		return nil, err
	}
	var skipInvalid, ignoreUnknown bool
	var list []json.RawMessage
	if err := errors.Join(decode(given, "skipInvalidRows", &skipInvalid), decode(given, "ignoreUnknownValues", &ignoreUnknown), decode(given, "rows", &list)); err != nil {
		return nil, err
	}
	if len(list) == 0 || len(list) > maxTableRows {
		return nil, invalid("A request holds 1 to 10,000 rows in the simulator.")
	}
	dataset, id := q.ids[0], q.ids[1]
	var target *record
	if err := e.transact(q.ctx, func(tx *sql.Tx) (err error) {
		target, err = e.loadTable(tx, dataset, id)
		return err
	}); err != nil {
		return nil, err
	}
	// The rows are converted without a transaction. The schema is checked again below.
	rows, valid, refused := []newRow{}, []int{}, []any{}
	for i, raw := range list {
		row, err := members(raw, "rows["+decimal(i)+"]", "insertId json", "")
		if err != nil {
			return nil, err
		}
		one := newRow{}
		if err := decode(row, "insertId", &one.insertID); err != nil {
			return nil, err
		}
		if len(one.insertID) > 128 {
			return nil, invalid("An insertId has at most 128 bytes.")
		}
		cells, size, problems := readRow(target.Fields, row["json"], ignoreUnknown)
		if len(problems) > 0 {
			refused = append(refused, object{"index": i, "errors": problems})
			continue
		}
		text, err := json.Marshal(cells)
		if err != nil {
			return nil, err
		}
		one.cells, one.size = string(text), size
		rows, valid = append(rows, one), append(valid, i)
	}
	reply := object{"kind": "bigquery#tableDataInsertAllResponse"}
	if len(refused) > 0 {
		if !skipInvalid {
			for _, i := range valid {
				refused = append(refused, object{"index": i, "errors": []any{object{"reason": "stopped", "location": "", "debugInfo": "", "message": ""}}})
			}
			rows = nil
		}
		slices.SortFunc(refused, func(a, b any) int { return a.(object)["index"].(int) - b.(object)["index"].(int) })
		reply["insertErrors"] = refused
	}
	if len(rows) == 0 {
		return reply, nil
	}
	return reply, e.transact(q.ctx, func(tx *sql.Tx) error { return e.store(tx, target, dataset, rows) })
}

// store adds converted rows, except those whose insertId was used within the
// last minute.
func (e *Engine) store(tx *sql.Tx, target *record, dataset string, rows []newRow) error {
	now := e.now()
	current, err := e.loadTable(tx, dataset, target.id)
	if err != nil {
		return err
	}
	if current.seq != target.seq || current.revision != target.revision {
		return &apiError{503, "backendError", "The table changed while the rows were read. Try again."}
	}
	known := map[string]bool{}
	recent, err := tx.Query("SELECT insert_id FROM gcp_bigquery_rows WHERE table_seq=? AND insert_id<>'' AND added>?", current.seq, now-insertIDWindow.Milliseconds())
	if err != nil {
		return err
	}
	defer recent.Close()
	for recent.Next() {
		var id string
		if err := recent.Scan(&id); err != nil {
			return err
		}
		known[id] = true
	}
	if err := recent.Err(); err != nil {
		return err
	}
	kept := rows[:0]
	for _, row := range rows {
		if row.insertID != "" && known[row.insertID] {
			continue
		}
		known[row.insertID] = true
		kept = append(kept, row)
		current.rows++
		current.stored += int64(len(row.cells))
		current.logical += row.size
	}
	var project int64
	if err := tx.QueryRow("SELECT coalesce(sum(t.stored_bytes), 0) FROM gcp_bigquery_tables t JOIN gcp_bigquery_datasets d ON d.seq=t.dataset WHERE d.project=? AND t.seq<>?", e.config.Project, current.seq).Scan(&project); err != nil {
		return err
	}
	if current.rows > maxTableRows || current.stored > maxTableBytes || project+current.stored > maxProjectBytes {
		return quota("the simulator stores at most 10,000 rows and 4 MiB of a table and 32 MiB of a project.")
	}
	insert, err := tx.Prepare("INSERT INTO gcp_bigquery_rows(table_seq, insert_id, added, cells) VALUES(?,?,?,?)")
	if err != nil {
		return err
	}
	defer insert.Close()
	for _, row := range kept {
		if _, err := insert.Exec(current.seq, row.insertID, now, row.cells); err != nil {
			return err
		}
	}
	_, err = tx.Exec("UPDATE gcp_bigquery_tables SET row_count=?, stored_bytes=?, logical_bytes=?, modified=max(modified, ?) WHERE seq=?",
		current.rows, current.stored, current.logical, now, current.seq)
	return err
}

// page is what one page of rows shows. It ends after maxPageBytes, but holds
// at least one row.
type page struct {
	list        string
	start, size int64
	int64Times  bool
	bytes       int
	entries     []any
	fields      []field
}

// readPage reads the position and format of a page of rows.
func (q *request) readPage(list string, fields []field) (*page, error) {
	p := &page{list: list, fields: fields, entries: []any{}}
	after, err := q.after(list)
	if err != nil {
		return nil, err
	}
	if after != "" && q.query.Has("startIndex") {
		return nil, invalid("Give either startIndex or pageToken.")
	}
	if after != "" {
		if p.start, err = strconv.ParseInt(after, 10, 64); err != nil || p.start < 0 {
			return nil, invalid("Invalid page token for this list.")
		}
	} else if p.start, err = q.number("startIndex", 0); err != nil {
		return nil, err
	}
	if p.size, err = q.number("maxResults", maxResultRows); err != nil {
		return nil, err
	}
	p.size = min(p.size, maxResultRows)
	p.int64Times, err = q.flag("formatOptions.useInt64Timestamp")
	return p, err
}

// add shows one stored row.
func (p *page) add(cells []*string) error {
	row := make([]any, len(p.fields))
	for i, f := range p.fields {
		var shown any
		if i < len(cells) && cells[i] != nil {
			v, err := stored(f.kind, *cells[i])
			if err != nil {
				return err
			}
			shown = v.wire(p.int64Times)
			p.bytes += len(*cells[i])
		}
		row[i] = object{"v": shown}
		p.bytes += 8
	}
	p.entries = append(p.entries, object{"f": row})
	return nil
}

func (p *page) full() bool { return int64(len(p.entries)) >= p.size || p.bytes >= maxPageBytes }

// show writes the page of a list with total rows.
func (p *page) show(reply object, total int64) {
	reply["totalRows"] = decimal(total)
	if len(p.entries) > 0 {
		reply["rows"] = p.entries
		if next := p.start + int64(len(p.entries)); next < total {
			reply["pageToken"] = pageToken(p.list, decimal(next))
		}
	}
}

func (e *Engine) listRows(q *request) (object, error) {
	reply := object{"kind": "bigquery#tableDataList"}
	return reply, e.transact(q.ctx, func(tx *sql.Tx) error {
		r, err := e.loadTable(tx, q.ids[0], q.ids[1])
		if err != nil {
			return err
		}
		p, err := q.readPage("rows/"+decimal(r.seq), r.Fields)
		if err != nil {
			return err
		}
		reply["etag"] = r.etag()
		rows, err := tx.Query("SELECT cells FROM gcp_bigquery_rows WHERE table_seq=? ORDER BY seq LIMIT ? OFFSET ?", r.seq, p.size, p.start)
		if err != nil {
			return err
		}
		defer rows.Close()
		for !p.full() && rows.Next() {
			var text string
			var cells []*string
			if err := rows.Scan(&text); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(text), &cells); err != nil {
				return err
			}
			if err := p.add(cells); err != nil {
				return err
			}
		}
		p.show(reply, r.rows)
		return rows.Err()
	})
}

// decodeRows reads the columns in use from the stored rows and returns their
// logical size, which is what BigQuery counts as processed.
func (t *table) decodeRows() (int64, error) {
	t.rows = make([][]value, len(t.raw))
	size := int64(0)
	for i, text := range t.raw {
		var cells []*string
		if len(t.columns) > 0 {
			if err := json.Unmarshal([]byte(text), &cells); err != nil {
				return 0, err
			}
		}
		row := make([]value, len(t.columns))
		for k, column := range t.columns {
			if column >= len(cells) || cells[column] == nil {
				continue
			}
			v, err := stored(t.fields[column].kind, *cells[column])
			if err != nil {
				return 0, err
			}
			row[k] = v
			size += v.size()
		}
		t.rows[i] = row
	}
	t.raw = nil
	return size, nil
}
