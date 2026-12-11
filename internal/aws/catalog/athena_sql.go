package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	_ "github.com/ncruces/go-sqlite3/driver"
	_ "github.com/ncruces/go-sqlite3/embed"
)

// The local Athena engine: one built-in table and a strictly parsed SELECT
// subset that the embedded SQLite evaluates. Everything outside the subset is
// refused before an execution is stored; nothing here reads Glue, S3 or a
// registered data catalog.
const (
	athenaCatalog  = "simulatorlocal"
	athenaDatabase = "demo"
	athenaTable    = "sales"
	// athenaDefaultCatalog and athenaDefaultDatabase are the names Athena
	// resolves an unqualified table against when the request carries no
	// QueryExecutionContext.
	athenaDefaultCatalog  = "awsdatacatalog"
	athenaDefaultDatabase = "default"
	// athenaMaxStatement is a simulator limit on the statement text the
	// local engine parses; the official QueryString limit is 262144 bytes.
	athenaMaxStatement = 16384
	// athenaMaxConditions and athenaMaxColumns are simulator limits on the
	// comparisons of a WHERE clause and on the entries of the select list and
	// of ORDER BY. They keep every accepted statement far below the
	// expression depth and size at which the embedded SQLite refuses or fails
	// (about 990 conditions joined by OR made the driver panic).
	athenaMaxConditions = 100
	athenaMaxColumns    = 100
)

type athenaColumn struct {
	Name string
	Type string // "integer" or "varchar"
}

var athenaSalesColumns = []athenaColumn{{"order_id", "integer"}, {"product", "varchar"}, {"region", "varchar"}, {"quantity", "integer"}}

// athenaSalesRows is the sample data bundled with the simulator.
var athenaSalesRows = [][4]any{
	{int64(1), "keyboard", "tokyo", int64(3)}, {int64(2), "mouse", "osaka", int64(10)},
	{int64(3), "monitor", "tokyo", int64(2)}, {int64(4), "keyboard", "nagoya", int64(1)},
	{int64(5), "laptop", "osaka", int64(4)}, {int64(6), "mouse", "tokyo", int64(7)},
	{int64(7), "monitor", "fukuoka", int64(5)}, {int64(8), "laptop", "tokyo", int64(1)},
	{int64(9), "keyboard", "osaka", int64(6)}, {int64(10), "mouse", "nagoya", int64(12)},
	{int64(11), "laptop", "fukuoka", int64(2)}, {int64(12), "monitor", "osaka", int64(8)},
}

type athenaToken struct {
	kind      string // word, quoted, string, number, symbol, end
	text      string
	line, col int
}

func athenaUnsupported(format string, args ...any) *fault {
	return invalid("The local Athena engine does not support this statement: "+format+" Supported: SELECT * or column names FROM %s.%s.%s, WHERE with up to %d comparisons (=, <>, !=, <, <=, >, >=) between a column and a literal of its type joined by AND, OR and parentheses, up to %d columns in the select list and in ORDER BY, LIMIT.", append(args, "SimulatorLocal", athenaDatabase, athenaTable, athenaMaxConditions, athenaMaxColumns)...)
}

// athenaLex splits a statement into tokens with the line and column of each,
// counted in characters from 1 as the engine reports positions.
func athenaLex(text string) ([]athenaToken, error) {
	var out []athenaToken
	line, col := 1, 1
	for i := 0; i < len(text); {
		c := text[i]
		start, startLine, startCol := i, line, col
		switch {
		case c == '\n':
			i, line, col = i+1, line+1, 1
			continue
		case c == ' ' || c == '\t' || c == '\r':
			i, col = i+1, col+1
			continue
		case c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
			for i < len(text) && (text[i] == '_' || text[i] >= 'a' && text[i] <= 'z' || text[i] >= 'A' && text[i] <= 'Z' || text[i] >= '0' && text[i] <= '9') {
				i++
			}
			col += i - start
			out = append(out, athenaToken{"word", text[start:i], startLine, startCol})
		case c >= '0' && c <= '9':
			for i < len(text) && text[i] >= '0' && text[i] <= '9' {
				i++
			}
			if i < len(text) && (text[i] == '_' || text[i] >= 'a' && text[i] <= 'z' || text[i] >= 'A' && text[i] <= 'Z') {
				return nil, athenaUnsupported("a number at line %d:%d runs into a name.", startLine, startCol)
			}
			col += i - start
			out = append(out, athenaToken{"number", text[start:i], startLine, startCol})
		case c == '\'' || c == '"':
			var value strings.Builder
			i, col = i+1, col+1
			closed := false
			for i < len(text) {
				r, size := utf8.DecodeRuneInString(text[i:])
				i += size
				if r == '\n' {
					line, col = line+1, 1
				} else {
					col++
				}
				if r != rune(c) {
					value.WriteRune(r)
					continue
				}
				if i < len(text) && text[i] == c {
					value.WriteByte(c)
					i, col = i+1, col+1
					continue
				}
				closed = true
				break
			}
			if !closed {
				return nil, athenaUnsupported("a quoted value at line %d:%d is not closed.", startLine, startCol)
			}
			kind := "string"
			if c == '"' {
				kind = "quoted"
			}
			out = append(out, athenaToken{kind, value.String(), startLine, startCol})
		default:
			symbol := string(c)
			if i+1 < len(text) {
				if two := text[i : i+2]; two == "<>" || two == "!=" || two == "<=" || two == ">=" {
					symbol = two
				}
			}
			if !strings.Contains(",.*()=<>;-", symbol) && len(symbol) == 1 {
				return nil, athenaUnsupported("unexpected character at line %d:%d.", startLine, startCol)
			}
			i, col = i+len(symbol), col+len(symbol)
			out = append(out, athenaToken{"symbol", symbol, startLine, startCol})
		}
	}
	return append(out, athenaToken{"end", "", line, col}), nil
}

// athenaPlan is a parsed statement resolved against the built-in table.
type athenaPlan struct {
	// Missing is the lower-case qualified name of a table that the
	// SimulatorLocal.demo database does not hold; Line and Col locate it.
	Missing   string
	Line, Col int
	Select    []int
	Where     string
	Args      []any
	Order     []string
	Limit     int64
	Limited   bool
}

type athenaParser struct {
	tokens []athenaToken
	at     int
	known  bool // the table is the built-in one, so columns resolve
	plan   athenaPlan
	// conditions counts the comparisons read so far.
	conditions int
}

func (p *athenaParser) peek() athenaToken { return p.tokens[p.at] }

func (p *athenaParser) next() athenaToken {
	t := p.tokens[p.at]
	if t.kind != "end" {
		p.at++
	}
	return t
}

func (t athenaToken) is(keyword string) bool {
	return t.kind == "word" && strings.EqualFold(t.text, keyword)
}

func (t athenaToken) symbol(text string) bool { return t.kind == "symbol" && t.text == text }

var athenaReserved = map[string]bool{"select": true, "from": true, "where": true, "order": true, "by": true, "limit": true, "and": true, "or": true, "asc": true, "desc": true, "not": true, "null": true, "true": true, "false": true}

// identifier reads one name. Identifiers are case-insensitive, quoted or not.
func (p *athenaParser) identifier() (athenaToken, error) {
	t := p.next()
	if t.kind == "quoted" && t.text != "" || t.kind == "word" && !athenaReserved[strings.ToLower(t.text)] {
		t.text = strings.ToLower(t.text)
		return t, nil
	}
	return t, athenaUnsupported("a name is expected at line %d:%d.", t.line, t.col)
}

func athenaColumnIndex(name string) int {
	for i, c := range athenaSalesColumns {
		if c.Name == name {
			return i
		}
	}
	return -1
}

func (p *athenaParser) column() (int, error) {
	t, err := p.identifier()
	if err != nil {
		return 0, err
	}
	if !p.known {
		return 0, nil
	}
	i := athenaColumnIndex(t.text)
	if i < 0 {
		return 0, athenaUnsupported("column %q at line %d:%d is not a column of the table.", t.text, t.line, t.col)
	}
	return i, nil
}

// athenaParse parses one statement. catalog and database are the lower-case
// QueryExecutionContext names an unqualified table resolves against.
func athenaParse(text, catalog, database string) (athenaPlan, error) {
	if len(text) > athenaMaxStatement {
		return athenaPlan{}, invalid("The local Athena engine accepts statements of at most %d bytes.", athenaMaxStatement)
	}
	tokens, err := athenaLex(text)
	if err != nil {
		return athenaPlan{}, err
	}
	p := &athenaParser{tokens: tokens}
	if !p.next().is("select") {
		return athenaPlan{}, athenaUnsupported("only SELECT is run.")
	}
	// The table decides how column names resolve, so find FROM first.
	from := -1
	for i, t := range tokens {
		if t.is("from") {
			from = i
			break
		}
	}
	if from < 0 {
		return athenaPlan{}, athenaUnsupported("FROM is required.")
	}
	selectStart := p.at
	p.at = from + 1
	if err := p.table(catalog, database); err != nil {
		return athenaPlan{}, err
	}
	afterTable := p.at
	p.at = selectStart
	if p.peek().symbol("*") {
		p.next()
		for i := range athenaSalesColumns {
			p.plan.Select = append(p.plan.Select, i)
		}
	} else {
		for {
			if len(p.plan.Select) == athenaMaxColumns {
				t := p.peek()
				return athenaPlan{}, athenaUnsupported("the select list at line %d:%d has more than %d columns.", t.line, t.col, athenaMaxColumns)
			}
			i, err := p.column()
			if err != nil {
				return athenaPlan{}, err
			}
			p.plan.Select = append(p.plan.Select, i)
			if !p.peek().symbol(",") {
				break
			}
			p.next()
		}
	}
	if p.at != from {
		t := p.peek()
		return athenaPlan{}, athenaUnsupported("unexpected text at line %d:%d in the select list.", t.line, t.col)
	}
	p.at = afterTable
	if p.peek().is("where") {
		p.next()
		if p.plan.Where, err = p.disjunction(0); err != nil {
			return athenaPlan{}, err
		}
	}
	if p.peek().is("order") {
		p.next()
		if !p.next().is("by") {
			return athenaPlan{}, athenaUnsupported("ORDER must be followed by BY.")
		}
		for {
			if len(p.plan.Order) == athenaMaxColumns {
				t := p.peek()
				return athenaPlan{}, athenaUnsupported("ORDER BY at line %d:%d has more than %d columns.", t.line, t.col, athenaMaxColumns)
			}
			i, err := p.column()
			if err != nil {
				return athenaPlan{}, err
			}
			direction := " ASC"
			if p.peek().is("asc") {
				p.next()
			} else if p.peek().is("desc") {
				p.next()
				direction = " DESC"
			}
			p.plan.Order = append(p.plan.Order, "c"+strconv.Itoa(i)+direction)
			if !p.peek().symbol(",") {
				break
			}
			p.next()
		}
	}
	if p.peek().is("limit") {
		p.next()
		t := p.next()
		n, err := strconv.ParseInt(t.text, 10, 64)
		if t.kind != "number" || err != nil {
			return athenaPlan{}, athenaUnsupported("LIMIT takes a row count up to 9223372036854775807 at line %d:%d.", t.line, t.col)
		}
		p.plan.Limit, p.plan.Limited = n, true
	}
	if p.peek().symbol(";") {
		p.next()
	}
	if t := p.peek(); t.kind != "end" {
		return athenaPlan{}, athenaUnsupported("unexpected text at line %d:%d.", t.line, t.col)
	}
	return p.plan, nil
}

// table reads up to three name parts and resolves them. Only the built-in
// catalog and database are queryable; another table name in that database is
// a table the engine reports as missing when the query runs.
func (p *athenaParser) table(catalog, database string) error {
	first, err := p.identifier()
	if err != nil {
		return err
	}
	parts := []string{first.text}
	for p.peek().symbol(".") && len(parts) < 3 {
		p.next()
		t, err := p.identifier()
		if err != nil {
			return err
		}
		parts = append(parts, t.text)
	}
	for len(parts) < 3 {
		if len(parts) == 2 {
			parts = append([]string{catalog}, parts...)
		} else {
			parts = append([]string{database}, parts...)
		}
	}
	if parts[0] != athenaCatalog {
		return invalid("The local Athena engine queries only the built-in catalog SimulatorLocal; the statement names catalog %q. Qualify the table as SimulatorLocal.%s.%s or set QueryExecutionContext.", parts[0], athenaDatabase, athenaTable)
	}
	if parts[1] != athenaDatabase {
		return invalid("The built-in catalog SimulatorLocal holds only the database %s; the statement names database %q.", athenaDatabase, parts[1])
	}
	p.known = parts[2] == athenaTable
	if !p.known {
		p.plan.Missing, p.plan.Line, p.plan.Col = strings.Join(parts, "."), first.line, first.col
	}
	return nil
}

const athenaMaxDepth = 32

func (p *athenaParser) disjunction(depth int) (string, error) {
	return p.chain(depth, "or", p.conjunction)
}

func (p *athenaParser) conjunction(depth int) (string, error) {
	return p.chain(depth, "and", p.predicate)
}

func (p *athenaParser) chain(depth int, keyword string, operand func(int) (string, error)) (string, error) {
	left, err := operand(depth)
	if err != nil {
		return "", err
	}
	for p.peek().is(keyword) {
		p.next()
		right, err := operand(depth)
		if err != nil {
			return "", err
		}
		left = "(" + left + " " + strings.ToUpper(keyword) + " " + right + ")"
	}
	return left, nil
}

var athenaComparisons = map[string]string{"=": "=", "<>": "<>", "!=": "<>", "<": "<", "<=": "<=", ">": ">", ">=": ">="}

func (p *athenaParser) predicate(depth int) (string, error) {
	if p.peek().symbol("(") {
		open := p.next()
		if depth >= athenaMaxDepth {
			return "", athenaUnsupported("parentheses at line %d:%d are nested deeper than %d.", open.line, open.col, athenaMaxDepth)
		}
		inner, err := p.disjunction(depth + 1)
		if err != nil {
			return "", err
		}
		if t := p.next(); !t.symbol(")") {
			return "", athenaUnsupported("a closing parenthesis is expected at line %d:%d.", t.line, t.col)
		}
		return inner, nil
	}
	if p.conditions == athenaMaxConditions {
		t := p.peek()
		return "", athenaUnsupported("WHERE at line %d:%d has more than %d conditions.", t.line, t.col, athenaMaxConditions)
	}
	p.conditions++
	i, err := p.column()
	if err != nil {
		return "", err
	}
	operator := p.next()
	comparison, ok := athenaComparisons[operator.text]
	if operator.kind != "symbol" || !ok {
		return "", athenaUnsupported("a comparison operator is expected at line %d:%d.", operator.line, operator.col)
	}
	literal := p.next()
	digits, negative := literal, false
	if literal.symbol("-") {
		digits, negative = p.next(), true
	}
	var value any
	switch {
	case digits.kind == "number":
		text := digits.text
		if negative {
			text = "-" + text
		}
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return "", athenaUnsupported("the integer at line %d:%d is outside the 64-bit range.", literal.line, literal.col)
		}
		value = n
	case literal.kind == "string":
		value = literal.text
	default:
		return "", athenaUnsupported("a string or integer literal is expected at line %d:%d.", literal.line, literal.col)
	}
	if p.known {
		_, text := value.(string)
		if text != (athenaSalesColumns[i].Type == "varchar") {
			return "", athenaUnsupported("column %s is %s and the literal at line %d:%d is not.", athenaSalesColumns[i].Name, athenaSalesColumns[i].Type, literal.line, literal.col)
		}
	}
	p.plan.Args = append(p.plan.Args, value)
	return "c" + strconv.Itoa(i) + " " + comparison + " ?", nil
}

// athenaEngine is an in-memory SQLite database of its own that evaluates
// plans. It holds no table and is never the simulator's store, so the
// evaluation runs outside every store transaction: if the driver fails or
// panics while evaluating, no store transaction or connection is left held.
var athenaEngine = sync.OnceValue(func() *sql.DB {
	// sql.Open fails only for a driver that is not registered; the driver
	// is imported above.
	db, _ := sql.Open("sqlite3", ":memory:")
	return db
})

// athenaEngineQuery runs one evaluation statement; tests replace it to make
// the driver fail.
var athenaEngineQuery = func(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	return athenaEngine().QueryContext(ctx, statement, args...)
}

// athenaRun evaluates a plan over the bundled rows with SQLite. The rows are
// bound as values of a common table expression; nothing is stored. A panic
// of the driver is returned as an error.
func athenaRun(ctx context.Context, plan athenaPlan) (out [][]string, err error) {
	defer func() {
		if failure := recover(); failure != nil {
			out, err = nil, fmt.Errorf("the local Athena engine failed: %v", failure)
		}
	}()
	var statement strings.Builder
	var args []any
	statement.WriteString("WITH t(n,c0,c1,c2,c3) AS (VALUES ")
	for n, r := range athenaSalesRows {
		if n > 0 {
			statement.WriteByte(',')
		}
		statement.WriteString("(?,?,?,?,?)")
		args = append(args, n, r[0], r[1], r[2], r[3])
	}
	statement.WriteString(") SELECT ")
	for n, i := range plan.Select {
		if n > 0 {
			statement.WriteByte(',')
		}
		statement.WriteString("c" + strconv.Itoa(i))
	}
	statement.WriteString(" FROM t")
	if plan.Where != "" {
		statement.WriteString(" WHERE " + plan.Where)
		args = append(args, plan.Args...)
	}
	statement.WriteString(" ORDER BY " + strings.Join(append(append([]string{}, plan.Order...), "n ASC"), ","))
	if plan.Limited {
		statement.WriteString(" LIMIT ?")
		args = append(args, plan.Limit)
	}
	rows, err := athenaEngineQuery(ctx, statement.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out = [][]string{}
	for rows.Next() {
		values := make([]any, len(plan.Select))
		targets := make([]any, len(plan.Select))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		record := make([]string, len(values))
		for i, v := range values {
			record[i] = fmt.Sprint(v)
		}
		out = append(out, record)
	}
	return out, rows.Err()
}
