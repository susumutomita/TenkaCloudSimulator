package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const timeRecordSchema = `
CREATE TABLE IF NOT EXISTS aws_timestream_records (
 table_seq INTEGER NOT NULL, stamp INTEGER NOT NULL, dims TEXT NOT NULL, measure TEXT NOT NULL,
 kind TEXT NOT NULL, value TEXT NOT NULL, version INTEGER NOT NULL, expires INTEGER NOT NULL,
 PRIMARY KEY(table_seq,stamp,dims,measure));
CREATE INDEX IF NOT EXISTS aws_timestream_record_expiry ON aws_timestream_records(expires);
CREATE TABLE IF NOT EXISTS aws_timestream_queries (
 id TEXT PRIMARY KEY, table_seq INTEGER NOT NULL, region TEXT NOT NULL, principal TEXT NOT NULL, statement TEXT NOT NULL,
 client TEXT NOT NULL, page_size INTEGER NOT NULL, created INTEGER NOT NULL, reply TEXT NOT NULL,
 UNIQUE(region,principal,client));
CREATE TABLE IF NOT EXISTS aws_timestream_pages (
 token TEXT PRIMARY KEY, query_id TEXT NOT NULL REFERENCES aws_timestream_queries(id) ON DELETE CASCADE,
 offset_rows INTEGER NOT NULL, uses INTEGER NOT NULL DEFAULT 0, superseded INTEGER NOT NULL DEFAULT 0, UNIQUE(query_id,offset_rows));
CREATE TRIGGER IF NOT EXISTS aws_timestream_table_cleanup AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='timestream-write' AND OLD.kind='table' BEGIN
 DELETE FROM aws_timestream_records WHERE table_seq=OLD.seq;
 DELETE FROM aws_timestream_queries WHERE table_seq=OLD.seq;
 END;`

var timeIdent = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,256}$`)

// Local record budgets of the Timestream memory store: records per table and
// per team. They are simulator limits, not AWS quotas.
const (
	timeTableRecordLimit = 128
	timeTeamRecordLimit  = 1024
)

type timeRecord struct {
	stamp, version             int64
	dims, measure, kind, value string
}
type timeRejectedRow struct {
	RecordIndex     int
	Reason          string
	ExistingVersion int64 `json:",omitempty"`
}
type timeRecordRejections []timeRejectedRow

func (r *timeRecordRejections) Error() string { return "One or more records were rejected." }
func (r *timeRecordRejections) write(w http.ResponseWriter, m *Model) {
	w.Header().Set("X-Amzn-ErrorType", "RejectedRecordsException")
	w.Header().Set("Content-Type", contentType(m))
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"__type": "RejectedRecordsException", "Message": r.Error(), "RejectedRecords": *r})
}

func (q *request) timeEndpoints() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	addr, ok := q.ctx.Value(http.LocalAddrContextKey).(*net.TCPAddr)
	if !ok || addr == nil || !addr.IP.IsLoopback() || addr.Port == 0 {
		return nil, Failure("InvalidEndpointException", "Discovery requires this team's numeric loopback listener.")
	}
	return map[string]any{"Endpoints": []any{map[string]any{"Address": addr.String(), "CachePeriodInMinutes": 1}}}, nil
}

func (q *request) timeTableARN(db, table string) (string, error) {
	if !timeIdent.MatchString(db) || !timeIdent.MatchString(table) {
		return "", invalid("Use a local Timestream database and table name.")
	}
	return fmt.Sprintf("arn:aws:timestream:%s:%s:database/%s/table/%s", q.region, q.e.cfg.Account, db, table), nil
}
func (q *request) lookupTimeTable(tx *sql.Tx, arn string) (row, error) {
	table, err := findARN(tx, "timestream-write", arn)
	if errors.Is(err, sql.ErrNoRows) {
		if q.op.Name == "Query" {
			return row{}, Failure("ValidationException", "The named Timestream table does not exist.")
		}
		return row{}, Failure("ResourceNotFoundException", "The named Timestream table does not exist.")
	}
	return table, err
}
func memoryWindow(tbl row) (int64, error) {
	p, _ := tbl.Document["RetentionProperties"].(map[string]any)
	h, err := strconv.ParseInt(fmt.Sprint(p["MemoryStoreRetentionPeriodInHours"]), 10, 32)
	if err != nil || h < 1 || h > 8766 {
		return 0, fmt.Errorf("invalid stored Timestream memory retention")
	}
	return h * int64(time.Hour), nil
}
func (q *request) pruneTimeRecords(tx *sql.Tx, tbl row, window int64) error {
	now := q.now().UnixNano()
	_, err := tx.ExecContext(q.ctx, `DELETE FROM aws_timestream_records WHERE expires<=? OR (table_seq=? AND stamp<=?)`, now, tbl.Seq, now-window)
	return err
}
func (q *request) updateTimeRetention(tx *sql.Tx, tbl row) error {
	window, err := memoryWindow(tbl)
	if err != nil {
		return err
	}
	if err = q.pruneTimeRecords(tx, tbl, window); err != nil {
		return err
	}
	_, err = tx.ExecContext(q.ctx, "UPDATE aws_timestream_records SET expires=stamp+? WHERE table_seq=?", window, tbl.Seq)
	return err
}

func parseTimeRecord(common, record map[string]any) (timeRecord, error) {
	fields := map[string]any{}
	for k, v := range common {
		fields[k] = v
	}
	for k, v := range record {
		fields[k] = v
	}
	var r timeRecord
	r.measure, _ = fields["MeasureName"].(string)
	if r.measure == "" || len(r.measure) > 256 {
		return r, fmt.Errorf("Provide a single measure name of up to 256 bytes")
	}
	r.kind, _ = fields["MeasureValueType"].(string)
	if r.kind == "" {
		r.kind = "DOUBLE"
	}
	if _, ok := fields["MeasureValues"]; ok {
		return r, fmt.Errorf("Multi-measure records are unavailable")
	}
	text, ok := fields["MeasureValue"].(string)
	if !ok || text == "" {
		return r, fmt.Errorf("MeasureValue is required")
	}
	r.value = text
	switch r.kind {
	case "DOUBLE":
		v, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return r, fmt.Errorf("Specify a finite DOUBLE")
		}
		r.value = strconv.FormatFloat(v, 'g', -1, 64)
	case "BIGINT":
		v, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return r, fmt.Errorf("Specify a BIGINT")
		}
		r.value = strconv.FormatInt(v, 10)
	case "BOOLEAN":
		if !strings.EqualFold(text, "true") && !strings.EqualFold(text, "false") {
			return r, fmt.Errorf("Specify true or false")
		}
		r.value = strings.ToLower(text)
	case "VARCHAR":
	default:
		return r, fmt.Errorf("Use a scalar DOUBLE, BIGINT, BOOLEAN or VARCHAR")
	}
	unit, _ := fields["TimeUnit"].(string)
	factor := int64(time.Millisecond)
	switch unit {
	case "", "MILLISECONDS":
	case "SECONDS":
		factor = int64(time.Second)
	case "MICROSECONDS":
		factor = int64(time.Microsecond)
	case "NANOSECONDS":
		factor = 1
	default:
		return r, fmt.Errorf("Unsupported TimeUnit")
	}
	ts, err := strconv.ParseInt(fmt.Sprint(fields["Time"]), 10, 64)
	if err != nil || ts < 0 || ts > math.MaxInt64/factor {
		return r, fmt.Errorf("Time must be a representable nonnegative epoch value")
	}
	r.stamp = ts * factor
	r.version = 1
	if value, ok := fields["Version"]; ok {
		r.version, err = strconv.ParseInt(fmt.Sprint(value), 10, 64)
		if err != nil || r.version < 1 {
			return r, fmt.Errorf("Version must be positive")
		}
	}
	dim := map[string]string{}
	size := len(r.measure) + len(r.value) + 8
	for _, source := range []map[string]any{common, record} {
		entries, _ := source["Dimensions"].([]any)
		for _, v := range entries {
			d, _ := v.(map[string]any)
			name, _ := d["Name"].(string)
			value, _ := d["Value"].(string)
			if name == "" || len(name) > 60 || value == "" || len(value) > 256 || len(dim) >= 128 {
				return r, fmt.Errorf("Invalid dimension count or size")
			}
			if _, dup := dim[name]; dup {
				return r, fmt.Errorf("Dimension names must be unique across common and record attributes")
			}
			if strings.HasPrefix(strings.ToLower(name), "measure_value") || strings.EqualFold(name, "time") || strings.EqualFold(name, "measure_name") {
				return r, fmt.Errorf("Reserved dimension name")
			}
			dim[name] = value
			size += len(name) + len(value)
		}
	}
	if size > 2048 {
		return r, fmt.Errorf("The record exceeds the 2 KiB record-size limit")
	}
	encoded, err := json.Marshal(dim)
	r.dims = string(encoded)
	return r, err
}

func (q *request) writeTimeRecords() (map[string]any, error) {
	db, _ := q.input["DatabaseName"].(string)
	name, _ := q.input["TableName"].(string)
	arn, err := q.timeTableARN(db, name)
	if err != nil {
		return nil, err
	}
	if err = q.authorize(arn); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	tbl, err := q.lookupTimeTable(tx, arn)
	if err != nil {
		return nil, err
	}
	common, _ := q.input["CommonAttributes"].(map[string]any)
	records, _ := q.input["Records"].([]any)
	if len(records) < 1 || len(records) > 100 {
		return nil, invalid("A batch contains between 1 and 100 records.")
	}
	accepted, rejected, err := q.storeTimeRecords(tx, tbl, common, records)
	if err != nil {
		return nil, err
	}
	if err = q.commitMutation(tx); err != nil {
		return nil, err
	}
	if len(rejected) > 0 {
		return nil, &rejected
	}
	return map[string]any{"RecordsIngested": map[string]any{"MemoryStore": accepted, "MagneticStore": 0, "Total": accepted}}, nil
}

// storeTimeRecords applies records to the memory store of a table inside tx.
// It returns how many it stored and why it rejected each of the others.
func (q *request) storeTimeRecords(tx *sql.Tx, tbl row, common map[string]any, records []any) (int, timeRecordRejections, error) {
	window, err := memoryWindow(tbl)
	if err != nil {
		return 0, nil, err
	}
	if err = q.pruneTimeRecords(tx, tbl, window); err != nil {
		return 0, nil, err
	}
	var global, local int
	if err = tx.QueryRowContext(q.ctx, "SELECT COUNT(*),COUNT(CASE WHEN table_seq=? THEN 1 END) FROM aws_timestream_records", tbl.Seq).Scan(&global, &local); err != nil {
		return 0, nil, err
	}
	now := q.now().UnixNano()
	accepted := 0
	var rejected timeRecordRejections
	for i, entry := range records {
		raw, _ := entry.(map[string]any)
		r, why := parseTimeRecord(common, raw)
		if why != nil {
			rejected = append(rejected, timeRejectedRow{i, why.Error(), 0})
			continue
		}
		if r.stamp <= now-window || r.stamp > now+int64(15*time.Minute) {
			rejected = append(rejected, timeRejectedRow{i, "Timestamp lies outside the current memory-store window.", 0})
			continue
		}
		var existing int64
		var kind string
		err = tx.QueryRowContext(q.ctx, "SELECT version,kind FROM aws_timestream_records WHERE table_seq=? AND stamp=? AND dims=? AND measure=?", tbl.Seq, r.stamp, r.dims, r.measure).Scan(&existing, &kind)
		newRow := errors.Is(err, sql.ErrNoRows)
		if err != nil && !newRow {
			return 0, nil, err
		}
		if !newRow && (r.version <= existing || r.kind != kind) {
			rejected = append(rejected, timeRejectedRow{i, "Specify a greater version and preserve the stored measure type.", existing})
			continue
		}
		if newRow {
			var storedType string
			typeErr := tx.QueryRowContext(q.ctx, "SELECT kind FROM aws_timestream_records WHERE table_seq=? AND measure=? LIMIT 1", tbl.Seq, r.measure).Scan(&storedType)
			if typeErr != nil && !errors.Is(typeErr, sql.ErrNoRows) {
				return 0, nil, typeErr
			}
			if typeErr == nil && storedType != r.kind {
				rejected = append(rejected, timeRejectedRow{i, "Use the existing measure's scalar type.", 0})
				continue
			}
		}
		if newRow && (local >= timeTableRecordLimit || global >= timeTeamRecordLimit) {
			rejected = append(rejected, timeRejectedRow{i, "Local table or team record limit reached.", 0})
			continue
		}
		_, err = tx.ExecContext(q.ctx, `INSERT INTO aws_timestream_records(table_seq,stamp,dims,measure,kind,value,version,expires) VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(table_seq,stamp,dims,measure) DO UPDATE SET value=excluded.value,version=excluded.version,expires=excluded.expires`, tbl.Seq, r.stamp, r.dims, r.measure, r.kind, r.value, r.version, r.stamp+window)
		if err != nil {
			return 0, nil, err
		}
		if newRow {
			global++
			local++
		}
		accepted++
	}
	return accepted, rejected, nil
}
