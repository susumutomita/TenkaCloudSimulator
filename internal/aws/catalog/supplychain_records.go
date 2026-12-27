package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	scnDatasetRecords = 10_000
	scnTotalRecords   = 100_000
	scnTotalBytes     = 64 << 20
	// scnRunBytes bounds what a run reads and, separately, what it stores.
	scnRunBytes = 8 << 20
	// scnLineValues is how many fields the official model lets a dataset have.
	scnLineValues = 500
)

type scnField struct {
	kind     string
	required bool
}

type scnPartition struct{ field, transform string }

// scnDataset is what storing records needs of a stored dataset. seq tells it
// from a later dataset with the same ARN.
type scnDataset struct {
	arn        string
	seq        int64
	asc        bool
	fields     map[string]scnField
	order      []string // the fields that clients supply, as the schema lists them
	keys       []string
	partitions []scnPartition
}

// scnRecord is one checked record. primary identifies it by primary key alone,
// key by its partition and primary key, and text is what is stored.
type scnRecord struct {
	values             map[string]any
	primary, key, text string
}

// scnBatch is the only form in which records reach a transaction. Only add
// fills it, so that whatever it holds fits the schema and the limits of one
// run. All services share one database connection: the slow reading of files
// into a batch happens before a transaction takes it.
type scnBatch struct {
	dataset  scnDataset
	deleting bool
	first    int // the first record of the file being read
	size     int
	records  []scnRecord
}

func (b *scnBatch) add(raw map[string]any) error {
	if len(b.records) == scnDatasetRecords {
		return invalid("The simulator reads at most %d records at once.", scnDatasetRecords)
	}
	r, err := b.dataset.record(raw, b.deleting)
	if err != nil {
		return invalid("Record %d: %s.", len(b.records)-b.first+1, err)
	}
	if b.size += len(r.text) + len(r.key); b.size > scnRunBytes {
		return invalid("The simulator stores at most %d MiB of records at once.", scnRunBytes>>20)
	}
	b.records = append(b.records, r)
	return nil
}

func (b *scnBatch) addFile(fileType string, data []byte) error {
	b.first = len(b.records)
	if fileType == "JSON" {
		return b.addJSON(data, false)
	}
	return b.addCSV(data)
}

func newSCNDataset(r row) scnDataset {
	d := scnDataset{arn: r.ARN, seq: r.Seq, asc: r.Document["namespace"] == "asc", fields: map[string]scnField{}}
	for _, item := range scnList(lookupPath(r.Document, "schema.fields")) {
		name := dataText(item["name"])
		d.fields[name] = scnField{dataText(item["type"]), item["isRequired"] == true}
		if !d.asc || name != scnConnection {
			d.order = append(d.order, name)
		}
	}
	for _, item := range scnList(lookupPath(r.Document, "schema.primaryKeys")) {
		d.keys = append(d.keys, dataText(item["name"]))
	}
	for _, item := range scnList(lookupPath(r.Document, "partitionSpec.fields")) {
		d.partitions = append(d.partitions, scnPartition{dataText(item["name"]), dataText(lookupPath(item, "transform.type"))})
	}
	return d
}

// supplied refuses the fields that a client cannot give a dataset.
func (d scnDataset) supplied(name string) error {
	if d.asc && name == scnConnection {
		return errors.New("connection_id is filled in by the service and cannot be supplied")
	}
	if _, known := d.fields[name]; !known {
		return fmt.Errorf("the dataset has no field %q", name)
	}
	return nil
}

// record checks one raw record against the schema. A record that only says what
// to delete needs no more than its key and partition fields.
func (d scnDataset) record(raw map[string]any, deleting bool) (scnRecord, error) {
	r := scnRecord{values: map[string]any{}}
	for _, name := range slices.Sorted(maps.Keys(raw)) {
		if err := d.supplied(name); err != nil {
			return r, err
		}
		value, err := d.fields[name].value(raw[name])
		if err != nil {
			return r, fmt.Errorf("the field %s %s", name, err)
		}
		if value != nil {
			r.values[name] = value
		}
	}
	needed := slices.Clone(d.keys)
	if !deleting {
		needed = nil
		for _, name := range d.order {
			// The guide marks four key fields of shipment_lot as not required and
			// says below the table that they need a value all the same.
			if d.fields[name].required || d.asc && slices.Contains(d.keys, name) {
				needed = append(needed, name)
			}
		}
	}
	for _, name := range needed {
		if r.values[name] == nil {
			return r, fmt.Errorf("the field %s needs a value", name)
		}
	}
	if d.asc {
		r.values[scnConnection] = "simulator"
	}
	keys, partitions := []any{}, []any{}
	for _, name := range d.keys {
		keys = append(keys, r.values[name])
	}
	for _, p := range d.partitions {
		value := r.values[p.field]
		if text, ok := value.(string); ok && p.transform != "IDENTITY" {
			// A canonical timestamp starts with its year, month, day and hour.
			value = text[:map[string]int{"YEAR": 4, "MONTH": 7, "DAY": 10, "HOUR": 13}[p.transform]]
		}
		partitions = append(partitions, value)
	}
	if len(keys) > 0 {
		r.primary = scnText(keys)
		r.key = scnText([]any{partitions, keys})
	}
	r.text = scnText(r.values)
	return r, nil
}

func scnText(value any) string {
	data, _ := json.Marshal(value) // canonical field values always encode
	return string(data)
}

// value converts one supplied value to the form in which records are stored
// and compared, so that 1, "1" and "01" are the same key of an INT.
func (f scnField) value(raw any) (any, error) {
	var text string
	switch v := raw.(type) {
	case nil:
		return nil, nil
	case string:
		text = v
	case json.Number:
		if f.kind == "STRING" {
			return nil, errors.New("must be text")
		}
		text = v.String()
	default:
		return nil, fmt.Errorf("must be one value of the type %s", f.kind)
	}
	switch f.kind {
	case "STRING":
		return text, nil
	case "INT", "LONG":
		size := map[string]int{"INT": 32, "LONG": 64}[f.kind]
		n, err := strconv.ParseInt(text, 10, size)
		if err != nil {
			return nil, fmt.Errorf("must be a %d-bit integer", size)
		}
		return n, nil
	case "DOUBLE":
		n, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, errors.New("must be a finite number")
		}
		return n, nil
	}
	at, ok := scnTime(text)
	if !ok {
		return nil, errors.New("must be an ISO 8601 time or epoch milliseconds of 12 or 13 digits")
	}
	return at, nil
}

// scnEpoch are the milliseconds from 1973 to 2286. A shorter number is more
// likely a date such as 20200710 or a time in seconds, which would silently
// become a day in January 1970.
var scnEpoch = regexp.MustCompile(`^[0-9]{12,13}$`)

// scnTime reads the two forms of a timestamp that the official examples use.
func scnTime(text string) (string, bool) {
	var at time.Time
	var err error
	if scnEpoch.MatchString(text) {
		ms, _ := strconv.ParseInt(text, 10, 64) // 13 digits always fit
		at = time.UnixMilli(ms)
	} else {
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999", time.DateOnly} {
			if at, err = time.Parse(layout, text); err == nil {
				break
			}
		}
		if err != nil {
			return "", false
		}
	}
	at = at.UTC()
	return at.Format("2006-01-02T15:04:05.000Z"), at.Year() >= 1 && at.Year() <= 9999
}

// An UPSERT replaces a record, which also deletes its old decision. Carry
// outstanding work across that replacement only for the same stock target.
func scnStore(ctx context.Context, tx *sql.Tx, batch *scnBatch, operation, source string) error {
	if operation == "UPSERT" && stockDataset(batch.dataset) {
		return replaceStock(ctx, tx, batch, source)
	}
	return scnWriteRecords(ctx, tx, batch, operation, source)
}

// scnWriteRecords writes a batch. UPSERT and DELETE first remove what has the same
// partition and primary key, however often an APPEND stored it. The limits are
// checked before anything is inserted.
func scnWriteRecords(ctx context.Context, tx *sql.Tx, batch *scnBatch, operation, source string) error {
	last := map[string]int{}
	if operation != "APPEND" {
		remove, err := tx.PrepareContext(ctx, "DELETE FROM aws_scn_records WHERE dataset=? AND key=?")
		if err != nil {
			return err
		}
		defer remove.Close()
		for i, r := range batch.records {
			if _, twice := last[r.key]; !twice {
				if _, err := remove.ExecContext(ctx, batch.dataset.arn, r.key); err != nil {
					return err
				}
			}
			last[r.key] = i
		}
	}
	if operation == "DELETE" {
		return nil
	}
	var own, all, size int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM aws_scn_records WHERE dataset=?", batch.dataset.arn).Scan(&own); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "SELECT count(*), coalesce(sum(size),0) FROM aws_scn_records").Scan(&all, &size); err != nil {
		return err
	}
	count, added := 0, 0
	for i, r := range batch.records {
		if operation != "UPSERT" || last[r.key] == i {
			count, added = count+1, added+len(r.text)+len(r.key)
		}
	}
	if own+count > scnDatasetRecords || all+count > scnTotalRecords || size+added > scnTotalBytes {
		return &fault{kind: "limit", message: fmt.Sprintf("The simulator stores at most %d records in a dataset, and %d records and %d MiB in all.", scnDatasetRecords, scnTotalRecords, scnTotalBytes>>20)}
	}
	insert, err := tx.PrepareContext(ctx, "INSERT INTO aws_scn_records(dataset,key,source,size,record) VALUES(?,?,?,?,?)")
	if err != nil {
		return err
	}
	defer insert.Close()
	for i, r := range batch.records {
		if operation == "UPSERT" && last[r.key] != i {
			continue // a later record of the batch has the same key
		}
		if _, err := insert.ExecContext(ctx, batch.dataset.arn, r.key, source, len(r.text)+len(r.key), r.text); err != nil {
			return err
		}
	}
	return nil
}

// scnContents reads the stored records of a dataset, as many as fit one run.
func scnContents(ctx context.Context, tx *sql.Tx, dataset string) ([]string, error) {
	var size int
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(sum(size),0) FROM aws_scn_records WHERE dataset=?", dataset).Scan(&size); err != nil {
		return nil, err
	}
	if size > scnRunBytes {
		return nil, invalid("The source dataset holds more than the %d MiB that the simulator reads in a run.", scnRunBytes>>20)
	}
	rows, err := tx.QueryContext(ctx, "SELECT record FROM aws_scn_records WHERE dataset=? ORDER BY seq", dataset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		out = append(out, text)
	}
	return out, rows.Err()
}

// scnSupplied turns stored records into what a client would have supplied.
func scnSupplied(stored []string, asc bool) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(stored))
	for _, text := range stored {
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		var record map[string]any
		if err := decoder.Decode(&record); err != nil {
			return nil, fmt.Errorf("a stored supply chain record is damaged: %w", err)
		}
		if asc {
			delete(record, scnConnection)
		}
		out = append(out, record)
	}
	return out, nil
}

// addJSON reads records from one object or list of objects or, unless one value
// is all that is allowed, from any number of them in a row.
func (b *scnBatch) addJSON(data []byte, one bool) error {
	wrong := invalid("The data must be a JSON object or a list of JSON objects in UTF-8.")
	if !utf8.Valid(data) {
		return wrong
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	next := func() error {
		var value any
		if err := decoder.Decode(&value); err != nil {
			return wrong
		}
		object, ok := value.(map[string]any)
		if !ok {
			return invalid("Each record must be a JSON object.")
		}
		return b.add(object)
	}
	for n := 0; ; n++ {
		rest := bytes.TrimLeft(data[decoder.InputOffset():], " \t\r\n")
		if len(rest) == 0 && n > 0 {
			return nil
		}
		if one && n > 0 {
			return wrong
		}
		if !bytes.HasPrefix(rest, []byte("[")) {
			if err := next(); err != nil {
				return err
			}
			continue
		}
		// A list is read record by record, so that a long one stops at the limit.
		if _, err := decoder.Token(); err != nil {
			return wrong
		}
		for decoder.More() {
			if err := next(); err != nil {
				return err
			}
		}
		if _, err := decoder.Token(); err != nil {
			return wrong
		}
	}
}

// addCSV reads records below a header line. An empty value is no value.
func (b *scnBatch) addCSV(data []byte) error {
	if !utf8.Valid(data) {
		return invalid("A CSV file must be UTF-8 text.")
	}
	// The reader splits a whole line before anybody can look at it, and each value
	// takes some 40 bytes: a file that is all commas would need 40 times its size.
	commas, quoted := 0, false
	for _, c := range data {
		switch {
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == '\n':
			commas = 0
		case c == ',':
			if commas++; commas == scnLineValues {
				return invalid("A line of the CSV file has more than the %d values that a dataset can have.", scnLineValues)
			}
		}
	}
	reader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	header, err := reader.Read()
	if err != nil {
		return invalid("A CSV file needs a header line with field names.")
	}
	// The first name that is unknown or used twice ends the loop, so it looks at
	// no more columns than the schema has.
	seen := map[string]bool{}
	for _, name := range header {
		if err := b.dataset.supplied(name); err != nil {
			return invalid("The CSV header: %s.", err)
		}
		if seen[name] {
			return invalid("The CSV header has the field %q twice.", name)
		}
		seen[name] = true
	}
	for {
		cells, err := reader.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return invalid("The CSV file cannot be read: %s.", err)
		}
		record := map[string]any{}
		for i, cell := range cells {
			if cell != "" {
				record[header[i]] = cell
			}
		}
		if err := b.add(record); err != nil {
			return err
		}
	}
}

// scnEncode writes records as a file that a flow can read back.
func scnEncode(fileType string, order []string, records []map[string]any) ([]byte, string, error) {
	var out bytes.Buffer
	if fileType == "JSON" {
		if len(records) == 0 {
			return []byte("[]\n"), "application/json", nil // An empty file is no JSON.
		}
		for _, r := range records {
			out.WriteString(scnText(r))
			out.WriteByte('\n')
		}
		return out.Bytes(), "application/json", nil
	}
	writer := csv.NewWriter(&out) // a bytes.Buffer never fails
	_ = writer.Write(order)
	for _, r := range records {
		cells := make([]string, len(order))
		for i, name := range order {
			if r[name] != nil {
				cells[i] = fmt.Sprint(r[name])
			}
			// An empty cell reads as no value, and a line without any text as no record.
			if cells[i] == "" && (r[name] != nil || len(order) == 1) {
				return nil, "", invalid("A CSV file cannot hold a record whose field %s is an empty text, or its only field without a value. Use JSON.", name)
			}
		}
		_ = writer.Write(cells)
	}
	writer.Flush()
	return out.Bytes(), "text/csv", nil
}
