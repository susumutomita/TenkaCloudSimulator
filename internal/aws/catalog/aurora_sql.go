package catalog

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The local SQL subset of the Amazon Aurora RDS Data API. It is not MySQL or
// PostgreSQL: the simulator parses one statement of a small documented
// grammar itself and keeps the tables of each tracked Aurora DB cluster in
// its own SQLite rows. No SQL text reaches SQLite. The rows of a DB cluster
// snapshot are in the same tables: cluster_seq is then the sequence of the
// snapshot, which no cluster shares.

const auroraSQLSchema = `CREATE TABLE IF NOT EXISTS aws_aurora_sql_tables(
 cluster_seq INTEGER NOT NULL, name TEXT NOT NULL, columns TEXT NOT NULL, next_id INTEGER NOT NULL,
 PRIMARY KEY(cluster_seq, name));
CREATE TABLE IF NOT EXISTS aws_aurora_sql_rows(
 cluster_seq INTEGER NOT NULL, name TEXT NOT NULL, id INTEGER NOT NULL, data TEXT NOT NULL,
 PRIMARY KEY(cluster_seq, name, id),
 FOREIGN KEY(cluster_seq, name) REFERENCES aws_aurora_sql_tables(cluster_seq, name) ON DELETE CASCADE);`

// Simulator limits of the local SQL subset. None is an AWS quota.
const (
	auroraMaxTables      = 32
	auroraMaxColumns     = 32
	auroraMaxRows        = 1000
	auroraMaxTextBytes   = 16384
	auroraMaxClusterData = 8 << 20
	auroraMaxIdentifier  = 63
	// auroraMaxResult is the documented 1 MiB response size limit of the Data API.
	auroraMaxResult = 1 << 20
)

var auroraKeywords = []string{"and", "asc", "bigint", "bool", "boolean", "by", "create", "delete", "desc", "drop", "exists", "false", "from", "if",
	"insert", "int", "integer", "into", "is", "key", "limit", "not", "null", "or", "order", "primary", "select", "set", "table", "text", "true",
	"update", "values", "varchar", "where"}

func sqlError(format string, args ...any) error {
	return &fault{kind: "validation", code: "DatabaseErrorException", message: fmt.Sprintf(format, args...)}
}

type sqlToken struct {
	kind string // word, number, string, param, symbol, end
	text string
}

func sqlTokens(text string) ([]sqlToken, error) {
	var out []sqlToken
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_':
			j := i
			for j < len(text) && (text[j] >= 'a' && text[j] <= 'z' || text[j] >= 'A' && text[j] <= 'Z' || text[j] >= '0' && text[j] <= '9' || text[j] == '_') {
				j++
			}
			out = append(out, sqlToken{"word", text[i:j]})
			i = j
		case c >= '0' && c <= '9':
			j := i
			for j < len(text) && text[j] >= '0' && text[j] <= '9' {
				j++
			}
			out = append(out, sqlToken{"number", text[i:j]})
			i = j
		case c == '\'':
			var b strings.Builder
			j := i + 1
			for {
				if j >= len(text) {
					return nil, sqlError("unterminated quoted string")
				}
				if text[j] == '\'' {
					if j+1 < len(text) && text[j+1] == '\'' {
						b.WriteByte('\'')
						j += 2
						continue
					}
					break
				}
				b.WriteByte(text[j])
				j++
			}
			out = append(out, sqlToken{"string", b.String()})
			i = j + 1
		case c == ':':
			j := i + 1
			for j < len(text) && (text[j] >= 'a' && text[j] <= 'z' || text[j] >= 'A' && text[j] <= 'Z' || text[j] >= '0' && text[j] <= '9' || text[j] == '_') {
				j++
			}
			if j == i+1 {
				return nil, sqlError("syntax error at or near \":\"")
			}
			out = append(out, sqlToken{"param", text[i+1 : j]})
			i = j
		case c == '<' || c == '>' || c == '!':
			if i+1 < len(text) && (text[i+1] == '=' || c == '<' && text[i+1] == '>') {
				out = append(out, sqlToken{"symbol", text[i : i+2]})
				i += 2
				continue
			}
			if c == '!' {
				return nil, sqlError("syntax error at or near \"!\"")
			}
			out = append(out, sqlToken{"symbol", string(c)})
			i++
		case strings.IndexByte("(),;*=-", c) >= 0:
			out = append(out, sqlToken{"symbol", string(c)})
			i++
		default:
			r, _ := utf8.DecodeRuneInString(text[i:])
			return nil, sqlError("syntax error at or near %q", string(r))
		}
	}
	return append(out, sqlToken{"end", ""}), nil
}

type sqlExpr struct {
	param string
	value any // nil, int64, string or bool
}

type sqlColumn struct {
	Name    string `json:"name"`
	Type    string `json:"type"` // BIGINT, TEXT, VARCHAR or BOOLEAN
	Size    int    `json:"size,omitempty"`
	NotNull bool   `json:"notNull,omitempty"`
	Primary bool   `json:"primary,omitempty"`
}

type sqlPred struct {
	column string
	op     string // = <> < <= > >= or "is null", "is not null"
	expr   sqlExpr
}

type sqlOrder struct {
	column string
	desc   bool
}

type sqlStatement struct {
	verb     string // create, drop, insert, select, update, delete
	table    string
	columns  []sqlColumn
	ifExists bool
	names    []string // insert or select columns; nil selects every column
	rows     [][]sqlExpr
	sets     []string
	values   []sqlExpr
	where    []sqlPred
	order    []sqlOrder
	limit    int64
}

type sqlParser struct {
	tokens []sqlToken
	at     int
}

func (p *sqlParser) peek() sqlToken { return p.tokens[p.at] }

func (p *sqlParser) next() sqlToken {
	t := p.tokens[p.at]
	if t.kind != "end" {
		p.at++
	}
	return t
}

func (p *sqlParser) fail() error {
	t := p.peek()
	if t.kind == "end" {
		return sqlError("syntax error at end of input")
	}
	if t.kind == "string" {
		return sqlError("syntax error at or near '%s'", t.text)
	}
	return sqlError("syntax error at or near %q", t.text)
}

func (p *sqlParser) keyword(word string) bool {
	if t := p.peek(); t.kind == "word" && strings.EqualFold(t.text, word) {
		p.at++
		return true
	}
	return false
}

func (p *sqlParser) expect(word string) error {
	if p.keyword(word) {
		return nil
	}
	return p.fail()
}

func (p *sqlParser) symbol(s string) bool {
	if t := p.peek(); t.kind == "symbol" && t.text == s {
		p.at++
		return true
	}
	return false
}

func (p *sqlParser) expectSymbol(s string) error {
	if p.symbol(s) {
		return nil
	}
	return p.fail()
}

func (p *sqlParser) identifier() (string, error) {
	t := p.peek()
	if t.kind != "word" {
		return "", p.fail()
	}
	name := strings.ToLower(t.text)
	if slices.Contains(auroraKeywords, name) {
		return "", p.fail()
	}
	if len(name) > auroraMaxIdentifier {
		return "", sqlError("identifier %s is longer than %d characters", t.text, auroraMaxIdentifier)
	}
	p.at++
	return name, nil
}

func (p *sqlParser) expr() (sqlExpr, error) {
	t := p.peek()
	switch {
	case t.kind == "param":
		p.at++
		return sqlExpr{param: t.text}, nil
	case t.kind == "string":
		p.at++
		return sqlExpr{value: t.text}, nil
	case t.kind == "number" || t.kind == "symbol" && t.text == "-":
		text := ""
		if t.kind == "symbol" {
			p.at++
			text = "-"
			if p.peek().kind != "number" {
				return sqlExpr{}, p.fail()
			}
		}
		text += p.next().text
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return sqlExpr{}, sqlError("integer %s is out of range for type bigint", text)
		}
		return sqlExpr{value: n}, nil
	case p.keyword("true"):
		return sqlExpr{value: true}, nil
	case p.keyword("false"):
		return sqlExpr{value: false}, nil
	case p.keyword("null"):
		return sqlExpr{}, nil
	}
	return sqlExpr{}, p.fail()
}

func (p *sqlParser) where() ([]sqlPred, error) {
	if !p.keyword("where") {
		return nil, nil
	}
	var preds []sqlPred
	for {
		column, err := p.identifier()
		if err != nil {
			return nil, err
		}
		pred := sqlPred{column: column}
		if p.keyword("is") {
			pred.op = "is null"
			if p.keyword("not") {
				pred.op = "is not null"
			}
			if err := p.expect("null"); err != nil {
				return nil, err
			}
		} else {
			t := p.peek()
			if t.kind != "symbol" || !slices.Contains([]string{"=", "<>", "!=", "<", "<=", ">", ">="}, t.text) {
				return nil, p.fail()
			}
			p.at++
			pred.op = t.text
			if pred.op == "!=" {
				pred.op = "<>"
			}
			if pred.expr, err = p.expr(); err != nil {
				return nil, err
			}
		}
		preds = append(preds, pred)
		if !p.keyword("and") {
			return preds, nil
		}
	}
}

func (p *sqlParser) names() ([]string, error) {
	var names []string
	for {
		name, err := p.identifier()
		if err != nil {
			return nil, err
		}
		names = append(names, name)
		if !p.symbol(",") {
			return names, nil
		}
	}
}

func (p *sqlParser) columnDef() (sqlColumn, error) {
	name, err := p.identifier()
	if err != nil {
		return sqlColumn{}, err
	}
	c := sqlColumn{Name: name}
	switch {
	case p.keyword("bigint") || p.keyword("integer") || p.keyword("int"):
		c.Type = "BIGINT"
	case p.keyword("text"):
		c.Type = "TEXT"
	case p.keyword("varchar"):
		c.Type = "VARCHAR"
		if err := p.expectSymbol("("); err != nil {
			return c, err
		}
		t := p.next()
		n, err := strconv.Atoi(t.text)
		if t.kind != "number" || err != nil || n < 1 || n > auroraMaxTextBytes {
			return c, sqlError("length for type varchar must be from 1 to %d", auroraMaxTextBytes)
		}
		c.Size = n
		if err := p.expectSymbol(")"); err != nil {
			return c, err
		}
	case p.keyword("boolean") || p.keyword("bool"):
		c.Type = "BOOLEAN"
	default:
		return c, p.fail()
	}
	for {
		switch {
		case p.keyword("not"):
			if err := p.expect("null"); err != nil {
				return c, err
			}
			c.NotNull = true
		case p.keyword("primary"):
			if err := p.expect("key"); err != nil {
				return c, err
			}
			c.Primary, c.NotNull = true, true
		default:
			return c, nil
		}
	}
}

// parseSQL reads exactly one statement of the subset, optionally ended by a
// semicolon.
func parseSQL(text string) (*sqlStatement, error) {
	tokens, err := sqlTokens(text)
	if err != nil {
		return nil, err
	}
	p := &sqlParser{tokens: tokens}
	s := &sqlStatement{limit: -1}
	switch {
	case p.keyword("create"):
		s.verb = "create"
		if err := p.expect("table"); err != nil {
			return nil, err
		}
		if s.table, err = p.identifier(); err != nil {
			return nil, err
		}
		if err := p.expectSymbol("("); err != nil {
			return nil, err
		}
		for {
			c, err := p.columnDef()
			if err != nil {
				return nil, err
			}
			s.columns = append(s.columns, c)
			if !p.symbol(",") {
				break
			}
		}
		if err := p.expectSymbol(")"); err != nil {
			return nil, err
		}
	case p.keyword("drop"):
		s.verb = "drop"
		if err := p.expect("table"); err != nil {
			return nil, err
		}
		if p.keyword("if") {
			if err := p.expect("exists"); err != nil {
				return nil, err
			}
			s.ifExists = true
		}
		if s.table, err = p.identifier(); err != nil {
			return nil, err
		}
	case p.keyword("insert"):
		s.verb = "insert"
		if err := p.expect("into"); err != nil {
			return nil, err
		}
		if s.table, err = p.identifier(); err != nil {
			return nil, err
		}
		if p.symbol("(") {
			if s.names, err = p.names(); err != nil {
				return nil, err
			}
			if err := p.expectSymbol(")"); err != nil {
				return nil, err
			}
		}
		if err := p.expect("values"); err != nil {
			return nil, err
		}
		for {
			if err := p.expectSymbol("("); err != nil {
				return nil, err
			}
			var tuple []sqlExpr
			for {
				e, err := p.expr()
				if err != nil {
					return nil, err
				}
				tuple = append(tuple, e)
				if !p.symbol(",") {
					break
				}
			}
			if err := p.expectSymbol(")"); err != nil {
				return nil, err
			}
			s.rows = append(s.rows, tuple)
			if !p.symbol(",") {
				break
			}
		}
	case p.keyword("select"):
		s.verb = "select"
		if !p.symbol("*") {
			if s.names, err = p.names(); err != nil {
				return nil, err
			}
		}
		if err := p.expect("from"); err != nil {
			return nil, err
		}
		if s.table, err = p.identifier(); err != nil {
			return nil, err
		}
		if s.where, err = p.where(); err != nil {
			return nil, err
		}
		if p.keyword("order") {
			if err := p.expect("by"); err != nil {
				return nil, err
			}
			for {
				column, err := p.identifier()
				if err != nil {
					return nil, err
				}
				o := sqlOrder{column: column}
				if p.keyword("desc") {
					o.desc = true
				} else {
					p.keyword("asc")
				}
				s.order = append(s.order, o)
				if !p.symbol(",") {
					break
				}
			}
		}
		if p.keyword("limit") {
			t := p.next()
			n, err := strconv.ParseInt(t.text, 10, 64)
			if t.kind != "number" || err != nil {
				return nil, sqlError("LIMIT needs a non-negative integer")
			}
			s.limit = n
		}
	case p.keyword("update"):
		s.verb = "update"
		if s.table, err = p.identifier(); err != nil {
			return nil, err
		}
		if err := p.expect("set"); err != nil {
			return nil, err
		}
		for {
			column, err := p.identifier()
			if err != nil {
				return nil, err
			}
			if err := p.expectSymbol("="); err != nil {
				return nil, err
			}
			e, err := p.expr()
			if err != nil {
				return nil, err
			}
			s.sets, s.values = append(s.sets, column), append(s.values, e)
			if !p.symbol(",") {
				break
			}
		}
		if s.where, err = p.where(); err != nil {
			return nil, err
		}
	case p.keyword("delete"):
		s.verb = "delete"
		if err := p.expect("from"); err != nil {
			return nil, err
		}
		if s.table, err = p.identifier(); err != nil {
			return nil, err
		}
		if s.where, err = p.where(); err != nil {
			return nil, err
		}
	default:
		return nil, p.fail()
	}
	if p.symbol(";") && p.peek().kind != "end" {
		return nil, sqlError("Multi-statements aren't supported.")
	}
	if p.peek().kind != "end" {
		return nil, p.fail()
	}
	return s, nil
}

// sqlResult is what one statement produced.
type sqlResult struct {
	columns []sqlColumn
	table   string
	rows    [][]any
	updated int64
}

type sqlTable struct {
	columns []sqlColumn
	nextID  int64
}

type sqlRow struct {
	id     int64
	values []any
}

type sqlRun struct {
	tx      *sql.Tx
	cluster int64
	nullsLo bool // MySQL orders NULL first ascending; PostgreSQL last
	params  map[string]any
}

func (t *sqlTable) index(name string) int {
	for i, c := range t.columns {
		if c.Name == name {
			return i
		}
	}
	return -1
}

func (run *sqlRun) table(name string) (*sqlTable, error) {
	var columns string
	t := &sqlTable{}
	err := run.tx.QueryRow("SELECT columns, next_id FROM aws_aurora_sql_tables WHERE cluster_seq=? AND name=?", run.cluster, name).Scan(&columns, &t.nextID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sqlError("table %s does not exist", name)
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(columns), &t.columns); err != nil || len(t.columns) == 0 {
		return nil, errors.New("stored Aurora SQL table has unreadable columns")
	}
	return t, nil
}

func (run *sqlRun) rows(name string, t *sqlTable) ([]sqlRow, error) {
	result, err := run.tx.Query("SELECT id, data FROM aws_aurora_sql_rows WHERE cluster_seq=? AND name=? ORDER BY id", run.cluster, name)
	if err != nil {
		return nil, err
	}
	defer result.Close()
	var out []sqlRow
	for result.Next() {
		var r sqlRow
		var data string
		if err := result.Scan(&r.id, &data); err != nil {
			return nil, err
		}
		decoder := json.NewDecoder(strings.NewReader(data))
		decoder.UseNumber()
		var raw []any
		if err := decoder.Decode(&raw); err != nil || len(raw) != len(t.columns) {
			return nil, errors.New("stored Aurora SQL row is unreadable")
		}
		for i, v := range raw {
			if n, ok := v.(json.Number); ok {
				parsed, err := strconv.ParseInt(n.String(), 10, 64)
				if err != nil {
					return nil, errors.New("stored Aurora SQL row is unreadable")
				}
				raw[i] = parsed
			}
		}
		r.values = raw
		out = append(out, r)
	}
	return out, result.Err()
}

// resolve gives an expression's value, taking parameters from the request.
func (run *sqlRun) resolve(e sqlExpr) (any, error) {
	if e.param == "" {
		return e.value, nil
	}
	value, ok := run.params[strings.ToLower(e.param)]
	if !ok {
		return nil, sqlError("No value specified for parameter %s", e.param)
	}
	return value, nil
}

func sqlTypeName(v any) string {
	switch v.(type) {
	case int64:
		return "BIGINT"
	case string:
		return "TEXT"
	case bool:
		return "BOOLEAN"
	}
	return "NULL"
}

// fit checks a value against a column.
func fit(c sqlColumn, v any) error {
	if v == nil {
		if c.NotNull {
			return sqlError("null value in column %s violates not-null constraint", c.Name)
		}
		return nil
	}
	switch c.Type {
	case "BIGINT":
		if _, ok := v.(int64); ok {
			return nil
		}
	case "TEXT", "VARCHAR":
		if text, ok := v.(string); ok {
			if len(text) > auroraMaxTextBytes {
				return sqlError("value for column %s is longer than %d bytes", c.Name, auroraMaxTextBytes)
			}
			if c.Size > 0 && utf8.RuneCountInString(text) > c.Size {
				return sqlError("value too long for type varchar(%d)", c.Size)
			}
			return nil
		}
	case "BOOLEAN":
		if _, ok := v.(bool); ok {
			return nil
		}
	}
	return sqlError("column %s is of type %s but the value is of type %s", c.Name, c.Type, sqlTypeName(v))
}

// compare orders two non-NULL values of one type.
func compare(a, b any) int {
	switch x := a.(type) {
	case int64:
		y := b.(int64)
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	case string:
		return strings.Compare(x, b.(string))
	case bool:
		y := b.(bool)
		switch {
		case x == y:
			return 0
		case !x:
			return -1
		}
		return 1
	}
	return 0
}

// predicates resolves a WHERE clause against a table into a row matcher.
func (run *sqlRun) predicates(t *sqlTable, preds []sqlPred) (func([]any) bool, error) {
	type check struct {
		index int
		op    string
		value any
	}
	var checks []check
	for _, p := range preds {
		i := t.index(p.column)
		if i < 0 {
			return nil, sqlError("column %s does not exist", p.column)
		}
		c := check{index: i, op: p.op}
		if !strings.HasPrefix(p.op, "is") {
			value, err := run.resolve(p.expr)
			if err != nil {
				return nil, err
			}
			column := t.columns[i]
			if value != nil {
				want := column.Type
				if want == "VARCHAR" {
					want = "TEXT"
				}
				if sqlTypeName(value) != want {
					return nil, sqlError("operator does not exist: %s %s %s", column.Type, p.op, sqlTypeName(value))
				}
				if want == "BOOLEAN" && p.op != "=" && p.op != "<>" {
					return nil, sqlError("operator does not exist: BOOLEAN %s BOOLEAN", p.op)
				}
			}
			c.value = value
		}
		checks = append(checks, c)
	}
	return func(values []any) bool {
		for _, c := range checks {
			v := values[c.index]
			switch c.op {
			case "is null":
				if v != nil {
					return false
				}
				continue
			case "is not null":
				if v == nil {
					return false
				}
				continue
			}
			if v == nil || c.value == nil {
				return false
			}
			n := compare(v, c.value)
			ok := map[string]bool{"=": n == 0, "<>": n != 0, "<": n < 0, "<=": n <= 0, ">": n > 0, ">=": n >= 0}[c.op]
			if !ok {
				return false
			}
		}
		return true
	}, nil
}

func encodeSQLRow(values []any) (string, error) {
	data, err := json.Marshal(values)
	return string(data), err
}

// unique refuses two rows with one primary key value.
func unique(t *sqlTable, rows []sqlRow) error {
	for i, c := range t.columns {
		if !c.Primary {
			continue
		}
		seen := map[string]bool{}
		for _, r := range rows {
			key := fmt.Sprintf("%T:%v", r.values[i], r.values[i])
			if seen[key] {
				return sqlError("duplicate key value violates unique constraint on column %s", c.Name)
			}
			seen[key] = true
		}
	}
	return nil
}

func (run *sqlRun) exec(s *sqlStatement) (*sqlResult, error) {
	switch s.verb {
	case "create":
		return run.create(s)
	case "drop":
		result, err := run.tx.Exec("DELETE FROM aws_aurora_sql_tables WHERE cluster_seq=? AND name=?", run.cluster, s.table)
		if err != nil {
			return nil, err
		}
		if n, err := result.RowsAffected(); err != nil {
			return nil, err
		} else if n == 0 && !s.ifExists {
			return nil, sqlError("table %s does not exist", s.table)
		}
		return &sqlResult{}, nil
	}
	t, err := run.table(s.table)
	if err != nil {
		return nil, err
	}
	rows, err := run.rows(s.table, t)
	if err != nil {
		return nil, err
	}
	switch s.verb {
	case "insert":
		return run.insert(s, t, rows)
	case "select":
		return run.query(s, t, rows)
	}
	match, err := run.predicates(t, s.where)
	if err != nil {
		return nil, err
	}
	if s.verb == "delete" {
		var n int64
		for _, r := range rows {
			if match(r.values) {
				if _, err := run.tx.Exec("DELETE FROM aws_aurora_sql_rows WHERE cluster_seq=? AND name=? AND id=?", run.cluster, s.table, r.id); err != nil {
					return nil, err
				}
				n++
			}
		}
		return &sqlResult{updated: n}, nil
	}
	return run.update(s, t, rows, match)
}

func (run *sqlRun) create(s *sqlStatement) (*sqlResult, error) {
	if len(s.columns) > auroraMaxColumns {
		return nil, sqlError("tables can have at most %d columns", auroraMaxColumns)
	}
	primary := 0
	for i, c := range s.columns {
		if c.Primary {
			primary++
		}
		for _, other := range s.columns[:i] {
			if other.Name == c.Name {
				return nil, sqlError("column %s specified more than once", c.Name)
			}
		}
	}
	if primary > 1 {
		return nil, sqlError("multiple primary keys for table %s are not allowed", s.table)
	}
	var count int
	if err := run.tx.QueryRow("SELECT count(*) FROM aws_aurora_sql_tables WHERE cluster_seq=?", run.cluster).Scan(&count); err != nil {
		return nil, err
	}
	var exists int
	if err := run.tx.QueryRow("SELECT count(*) FROM aws_aurora_sql_tables WHERE cluster_seq=? AND name=?", run.cluster, s.table).Scan(&exists); err != nil {
		return nil, err
	}
	if exists > 0 {
		return nil, sqlError("table %s already exists", s.table)
	}
	if count >= auroraMaxTables {
		return nil, sqlError("a DB cluster holds at most %d tables in the simulator", auroraMaxTables)
	}
	columns, err := json.Marshal(s.columns)
	if err != nil {
		return nil, err
	}
	if _, err := run.tx.Exec("INSERT INTO aws_aurora_sql_tables(cluster_seq, name, columns, next_id) VALUES(?,?,?,1)", run.cluster, s.table, string(columns)); err != nil {
		return nil, err
	}
	return &sqlResult{}, nil
}

func (run *sqlRun) insert(s *sqlStatement, t *sqlTable, rows []sqlRow) (*sqlResult, error) {
	indexes := make([]int, 0, len(t.columns))
	if s.names == nil {
		for i := range t.columns {
			indexes = append(indexes, i)
		}
	}
	for _, name := range s.names {
		i := t.index(name)
		if i < 0 {
			return nil, sqlError("column %s of table %s does not exist", name, s.table)
		}
		if slices.Contains(indexes, i) {
			return nil, sqlError("column %s specified more than once", name)
		}
		indexes = append(indexes, i)
	}
	if len(rows)+len(s.rows) > auroraMaxRows {
		return nil, sqlError("a table holds at most %d rows in the simulator", auroraMaxRows)
	}
	all := slices.Clone(rows)
	var added []sqlRow
	for _, tuple := range s.rows {
		if len(tuple) != len(indexes) {
			return nil, sqlError("INSERT has %d target columns but %d expressions", len(indexes), len(tuple))
		}
		values := make([]any, len(t.columns))
		for j, e := range tuple {
			v, err := run.resolve(e)
			if err != nil {
				return nil, err
			}
			values[indexes[j]] = v
		}
		for i, c := range t.columns {
			if err := fit(c, values[i]); err != nil {
				return nil, err
			}
		}
		r := sqlRow{id: t.nextID, values: values}
		t.nextID++
		added = append(added, r)
		all = append(all, r)
	}
	if err := unique(t, all); err != nil {
		return nil, err
	}
	for _, r := range added {
		data, err := encodeSQLRow(r.values)
		if err != nil {
			return nil, err
		}
		if _, err := run.tx.Exec("INSERT INTO aws_aurora_sql_rows(cluster_seq, name, id, data) VALUES(?,?,?,?)", run.cluster, s.table, r.id, data); err != nil {
			return nil, err
		}
	}
	if _, err := run.tx.Exec("UPDATE aws_aurora_sql_tables SET next_id=? WHERE cluster_seq=? AND name=?", t.nextID, run.cluster, s.table); err != nil {
		return nil, err
	}
	return &sqlResult{updated: int64(len(added))}, run.budget()
}

func (run *sqlRun) update(s *sqlStatement, t *sqlTable, rows []sqlRow, match func([]any) bool) (*sqlResult, error) {
	indexes := make([]int, len(s.sets))
	values := make([]any, len(s.sets))
	for j, name := range s.sets {
		i := t.index(name)
		if i < 0 {
			return nil, sqlError("column %s of table %s does not exist", name, s.table)
		}
		if slices.Contains(indexes[:j], i) {
			return nil, sqlError("multiple assignments to same column %s", name)
		}
		v, err := run.resolve(s.values[j])
		if err != nil {
			return nil, err
		}
		if err := fit(t.columns[i], v); err != nil {
			return nil, err
		}
		indexes[j], values[j] = i, v
	}
	var changed []sqlRow
	for k, r := range rows {
		if !match(r.values) {
			continue
		}
		next := slices.Clone(r.values)
		for j, i := range indexes {
			next[i] = values[j]
		}
		rows[k].values = next
		changed = append(changed, rows[k])
	}
	if err := unique(t, rows); err != nil {
		return nil, err
	}
	for _, r := range changed {
		data, err := encodeSQLRow(r.values)
		if err != nil {
			return nil, err
		}
		if _, err := run.tx.Exec("UPDATE aws_aurora_sql_rows SET data=? WHERE cluster_seq=? AND name=? AND id=?", data, run.cluster, s.table, r.id); err != nil {
			return nil, err
		}
	}
	return &sqlResult{updated: int64(len(changed))}, run.budget()
}

func (run *sqlRun) query(s *sqlStatement, t *sqlTable, rows []sqlRow) (*sqlResult, error) {
	var indexes []int
	if s.names == nil {
		for i := range t.columns {
			indexes = append(indexes, i)
		}
	}
	for _, name := range s.names {
		i := t.index(name)
		if i < 0 {
			return nil, sqlError("column %s does not exist", name)
		}
		indexes = append(indexes, i)
	}
	match, err := run.predicates(t, s.where)
	if err != nil {
		return nil, err
	}
	var order []int
	for _, o := range s.order {
		i := t.index(o.column)
		if i < 0 {
			return nil, sqlError("column %s does not exist", o.column)
		}
		order = append(order, i)
	}
	var selected []sqlRow
	for _, r := range rows {
		if match(r.values) {
			selected = append(selected, r)
		}
	}
	sort.SliceStable(selected, func(a, b int) bool {
		for k, i := range order {
			x, y := selected[a].values[i], selected[b].values[i]
			var n int
			switch {
			case x == nil && y == nil:
				n = 0
			case x == nil:
				n = 1
				if run.nullsLo {
					n = -1
				}
			case y == nil:
				n = -1
				if run.nullsLo {
					n = 1
				}
			default:
				n = compare(x, y)
			}
			if s.order[k].desc {
				n = -n
			}
			if n != 0 {
				return n < 0
			}
		}
		return false
	})
	if s.limit >= 0 && int64(len(selected)) > s.limit {
		selected = selected[:s.limit]
	}
	result := &sqlResult{table: s.table, rows: [][]any{}}
	for _, i := range indexes {
		result.columns = append(result.columns, t.columns[i])
	}
	for _, r := range selected {
		out := make([]any, len(indexes))
		for j, i := range indexes {
			out[j] = r.values[i]
		}
		result.rows = append(result.rows, out)
	}
	return result, nil
}

// budget bounds the stored SQL data of one DB cluster in bytes.
func (run *sqlRun) budget() error {
	var total sql.NullInt64
	if err := run.tx.QueryRow("SELECT sum(length(CAST(data AS BLOB))) FROM aws_aurora_sql_rows WHERE cluster_seq=?", run.cluster).Scan(&total); err != nil {
		return err
	}
	if total.Int64 > auroraMaxClusterData {
		return sqlError("the simulator keeps at most %d bytes of row data per DB cluster", auroraMaxClusterData)
	}
	return nil
}

// auroraDropData removes the local SQL data of a DB cluster or of a DB
// cluster snapshot.
func auroraDropData(tx *sql.Tx, cluster int64) error {
	if _, err := tx.Exec("DELETE FROM aws_aurora_sql_rows WHERE cluster_seq=?", cluster); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM aws_aurora_sql_tables WHERE cluster_seq=?", cluster)
	return err
}

// sqlJSONTypes are the java.sql.Types codes the simulator reports.
var sqlJSONTypes = map[string]int64{"BIGINT": -5, "TEXT": 12, "VARCHAR": 12, "BOOLEAN": 16}

// field renders one value as a Data API Field.
func field(v any, longAsString bool) map[string]any {
	switch x := v.(type) {
	case int64:
		if longAsString {
			return map[string]any{"stringValue": strconv.FormatInt(x, 10)}
		}
		return map[string]any{"longValue": x}
	case string:
		return map[string]any{"stringValue": x}
	case bool:
		return map[string]any{"booleanValue": x}
	}
	return map[string]any{"isNull": true}
}

// formatted renders a result as the Data API JSON string: an array of
// objects keyed by column label in select order.
func formatted(result *sqlResult, longAsString bool) (string, error) {
	var b bytes.Buffer
	b.WriteByte('[')
	for i, values := range result.rows {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('{')
		for j, c := range result.columns {
			if j > 0 {
				b.WriteByte(',')
			}
			key, _ := json.Marshal(c.Name)
			b.Write(key)
			b.WriteByte(':')
			v := values[j]
			if n, ok := v.(int64); ok && longAsString {
				v = strconv.FormatInt(n, 10)
			}
			value, err := json.Marshal(v)
			if err != nil {
				return "", err
			}
			b.Write(value)
		}
		b.WriteByte('}')
	}
	b.WriteByte(']')
	return b.String(), nil
}
