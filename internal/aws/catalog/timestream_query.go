package catalog

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var timestreamQuery = &Service{
	Model: "timestream-query", Title: "Amazon Timestream for LiveAnalytics Query", IAMPrefix: "timestream", Issues: []int{131},
	Ops:    []Op{{Name: "Query", Action: "Select", Kind: Native, Handle: (*request).queryTimeSeries}, {Name: "DescribeEndpoints", Kind: Native, Handle: (*request).timeEndpoints}},
	Bounds: []string{"Query supports SELECT of time, measure_name, measure_value::DOUBLE/BIGINT/BOOLEAN/VARCHAR and dimension names FROM a database.table, optional measure_name equality, ORDER BY time ASC/DESC and LIMIT. Result pages are scoped to the local table generation, region and principal. Unsupported SQL and Query Insights are rejected. No InfluxDB or remote execution."},
}

const timeSQLName = `(?:"([A-Za-z0-9_.-]+)"|([A-Za-z_][A-Za-z0-9_]*))`

var timeSelect = regexp.MustCompile(`(?is)^\s*SELECT\s+([A-Za-z0-9_":, \t\r\n.-]+?)\s+FROM\s+` + timeSQLName + `\s*\.\s*` + timeSQLName + `(?:\s+WHERE\s+measure_name\s*=\s*'((?:[^']|'')*)')?(?:\s+ORDER\s+BY\s+time(?:\s+(ASC|DESC))?)?(?:\s+LIMIT\s+([0-9]+))?\s*;?\s*$`)
var timeDimensionColumn = regexp.MustCompile(`^(?:[A-Za-z_][A-Za-z0-9_]*|"[A-Za-z0-9_.-]+")$`)

type timeColumn struct{ Name, Type, Dimension string }
type timeSelectPlan struct {
	DB, Table, Filter string
	Desc, FilterSet   bool
	Limit             int
	Columns           []timeColumn
}
type timeResult struct {
	Columns []map[string]any
	Rows    []map[string]any
}

func parseTimeSelect(text string) (timeSelectPlan, error) {
	var p timeSelectPlan
	if len(text) > 4096 {
		return p, invalid("Local QueryString length exceeds 4096 bytes.")
	}
	m := timeSelect.FindStringSubmatch(text)
	if m == nil {
		return p, invalid("Use a supported SELECT from one named Timestream database and table.")
	}
	p.DB = m[2] + m[3]
	p.Table = m[4] + m[5]
	p.FilterSet = timeSelect.FindStringSubmatchIndex(text)[12] >= 0
	p.Filter = strings.ReplaceAll(m[6], "''", "'")
	p.Desc = strings.EqualFold(m[7], "DESC")
	p.Limit = 128
	if m[8] != "" {
		n, err := strconv.ParseUint(m[8], 10, 31)
		if err != nil {
			return p, invalid("Invalid LIMIT.")
		}
		p.Limit = min(int(n), 128)
	}
	for _, part := range strings.Split(m[1], ",") {
		name := strings.TrimSpace(part)
		c := timeColumn{Name: name}
		switch v := strings.ToLower(name); {
		case v == "time":
			c.Name = "time"
			c.Type = "TIMESTAMP"
		case v == "measure_name":
			c.Name = "measure_name"
			c.Type = "VARCHAR"
		case strings.HasPrefix(v, "measure_value::"):
			c.Type = strings.ToUpper(v[len("measure_value::"):])
			switch c.Type {
			case "DOUBLE", "BIGINT", "BOOLEAN", "VARCHAR":
			default:
				return p, invalid("Unsupported measure column type.")
			}
			c.Name = "measure_value::" + strings.ToLower(c.Type)
		default:
			if !timeDimensionColumn.MatchString(name) {
				return p, invalid("Unsupported SELECT column.")
			}
			c.Dimension = strings.Trim(name, "\"")
			c.Name = c.Dimension
			c.Type = "VARCHAR"
		}
		p.Columns = append(p.Columns, c)
	}
	if len(p.Columns) == 0 || len(p.Columns) > 16 {
		return p, invalid("Use 1 to 16 result columns.")
	}
	return p, nil
}
func (q *request) readTimeResult(tx *sql.Tx, table row, p timeSelectPlan) (timeResult, error) {
	out := timeResult{Columns: []map[string]any{}, Rows: []map[string]any{}}
	for _, c := range p.Columns {
		out.Columns = append(out.Columns, map[string]any{"Name": c.Name, "Type": map[string]any{"ScalarType": c.Type}})
	}
	direction := " ASC"
	if p.Desc {
		direction = " DESC"
	}
	stmt := "SELECT stamp,dims,measure,kind,value FROM aws_timestream_records WHERE table_seq=? AND (?=0 OR measure=?) ORDER BY stamp" + direction + ",dims,measure LIMIT ?"
	rows, err := tx.QueryContext(q.ctx, stmt, table.Seq, p.FilterSet, p.Filter, p.Limit)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var stamp int64
		var raw, measure, kind, value string
		if err = rows.Scan(&stamp, &raw, &measure, &kind, &value); err != nil {
			return out, err
		}
		var dims map[string]string
		if err = json.Unmarshal([]byte(raw), &dims); err != nil || dims == nil {
			return out, fmt.Errorf("corrupt stored Timestream dimensions")
		}
		data := make([]map[string]any, 0, len(p.Columns))
		for _, c := range p.Columns {
			datum := map[string]any{"NullValue": true}
			switch {
			case c.Dimension != "":
				if v, ok := dims[c.Dimension]; ok {
					datum = map[string]any{"ScalarValue": v}
				}
			case c.Name == "time":
				datum = map[string]any{"ScalarValue": time.Unix(0, stamp).UTC().Format("2006-01-02 15:04:05.000000000")}
			case c.Name == "measure_name":
				datum = map[string]any{"ScalarValue": measure}
			case c.Type == kind:
				datum = map[string]any{"ScalarValue": value}
			}
			data = append(data, datum)
		}
		out.Rows = append(out.Rows, map[string]any{"Data": data})
	}
	return out, rows.Err()
}
func timeRandomID() (string, error) {
	var b [20]byte
	_, err := rand.Read(b[:])
	return hex.EncodeToString(b[:]), err
}
func (q *request) queryTimeSeries() (map[string]any, error) {
	text, _ := q.input["QueryString"].(string)
	plan, err := parseTimeSelect(text)
	if err != nil {
		return nil, err
	}
	arn, err := q.timeTableARN(plan.DB, plan.Table)
	if err != nil {
		return nil, err
	}
	if err = q.authorize(arn); err != nil {
		return nil, err
	}
	if _, ok := q.input["QueryInsights"]; ok {
		return nil, invalid("QueryInsights is unavailable.")
	}
	size := 128
	if n, ok := q.input["MaxRows"]; ok {
		v, err := strconv.Atoi(fmt.Sprint(n))
		if err != nil || v < 1 || v > 1000 {
			return nil, invalid("MaxRows must be between 1 and 1000.")
		}
		size = v
	}
	client, _ := q.input["ClientToken"].(string)
	next, _ := q.input["NextToken"].(string)
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	tbl, err := q.lookupTimeTable(tx, arn)
	if err != nil {
		return nil, err
	}
	window, err := memoryWindow(tbl)
	if err != nil {
		return nil, err
	}
	if err = q.pruneTimeRecords(tx, tbl, window); err != nil {
		return nil, err
	}
	now := q.now().Unix()
	if _, err = tx.ExecContext(q.ctx, "DELETE FROM aws_timestream_queries WHERE created<=?", now-4*3600); err != nil {
		return nil, err
	}
	var id, stored, raw string
	var made int64
	var pageSize, offset int
	var output timeResult
	if next != "" {
		var uses, superseded int
		err = tx.QueryRowContext(q.ctx, `SELECT q.id,q.statement,q.created,q.page_size,q.reply,p.offset_rows,p.uses,p.superseded FROM aws_timestream_pages p JOIN aws_timestream_queries q ON q.id=p.query_id WHERE p.token=? AND q.table_seq=? AND q.principal=?`, next, tbl.Seq, q.principal).Scan(&id, &stored, &made, &pageSize, &raw, &offset, &uses, &superseded)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (stored != text || now >= made+3600 || uses >= 5 || superseded != 0) {
			return nil, invalid("Invalid pagination token.")
		}
		if err != nil {
			return nil, err
		}
		if _, ok := q.input["MaxRows"]; ok && size != pageSize {
			return nil, invalid("Use the original page size.")
		}
		size = pageSize
		if _, err = tx.ExecContext(q.ctx, "UPDATE aws_timestream_pages SET superseded=1 WHERE query_id=? AND offset_rows<?", id, offset); err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(q.ctx, "UPDATE aws_timestream_pages SET uses=uses+1 WHERE token=?", next); err != nil {
			return nil, err
		}
	} else if client != "" {
		var previousTable int64
		err = tx.QueryRowContext(q.ctx, "SELECT id,statement,created,page_size,reply,table_seq FROM aws_timestream_queries WHERE region=? AND principal=? AND client=?", q.region, q.principal, client).Scan(&id, &stored, &made, &pageSize, &raw, &previousTable)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if id != "" && (previousTable != tbl.Seq || stored != text || size != pageSize || now >= made+300) {
			return nil, invalid("ClientToken does not match this query or is outside the retry window.")
		}
	}
	if id != "" {
		if err = json.Unmarshal([]byte(raw), &output); err != nil {
			return nil, err
		}
	} else {
		output, err = q.readTimeResult(tx, tbl, plan)
		if err != nil {
			return nil, err
		}
		bytes, err := json.Marshal(output)
		if err != nil {
			return nil, err
		}
		if len(bytes) > 256<<10 {
			return nil, Failure("QueryExecutionException", "The local result exceeds 256 KiB.")
		}
		id, err = timeRandomID()
		if err != nil {
			return nil, err
		}
		if client != "" || len(output.Rows) > size {
			var count int
			if err = tx.QueryRowContext(q.ctx, "SELECT COUNT(*) FROM aws_timestream_queries").Scan(&count); err != nil {
				return nil, err
			}
			if count >= 64 {
				return nil, Failure("ThrottlingException", "The local team has 64 query snapshots.")
			}
			if client == "" {
				client = "local:" + id
			}
			if _, err = tx.ExecContext(q.ctx, "INSERT INTO aws_timestream_queries(id,table_seq,region,principal,statement,client,page_size,created,reply) VALUES(?,?,?,?,?,?,?,?,?)", id, tbl.Seq, q.region, q.principal, text, client, size, now, string(bytes)); err != nil {
				return nil, err
			}
		}
	}
	if offset < 0 || offset > len(output.Rows) {
		return nil, fmt.Errorf("corrupt Timestream page offset")
	}
	end := min(offset+size, len(output.Rows))
	response := map[string]any{"QueryId": id, "ColumnInfo": output.Columns, "Rows": output.Rows[offset:end]}
	if end < len(output.Rows) {
		var continuation string
		err = tx.QueryRowContext(q.ctx, "SELECT token FROM aws_timestream_pages WHERE query_id=? AND offset_rows=?", id, end).Scan(&continuation)
		if errors.Is(err, sql.ErrNoRows) {
			continuation, err = timeRandomID()
			if err == nil {
				_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_timestream_pages(token,query_id,offset_rows) VALUES(?,?,?)", continuation, id, end)
			}
		}
		if err != nil {
			return nil, err
		}
		response["NextToken"] = continuation
	}
	if err = q.commitMutation(tx); err != nil {
		return nil, err
	}
	return response, nil
}
