package bigquery

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Bounds of a statement, checked while it is read.
const (
	maxStatement = 16 << 10
	maxNesting   = 32 // parentheses, NOT and unary minus around one expression
	maxTables    = 4
	maxOutput    = 100 // columns of a result
	maxKeys      = 10  // items of GROUP BY and of ORDER BY
)

// node is an expression. The analysis in eval.go replaces names by columns
// and fills in the type.
type node struct {
	op       string
	pos      int
	args     []*node
	path     []string // of a name
	value    value    // of a literal
	distinct bool     // of an aggregate function
	kind     kind
	slot     int // the table of a column
	index    int // of a column, group key, aggregate or SELECT item
}

type selectItem struct {
	expr  *node
	alias string
}

type orderItem struct {
	expr       *node
	descending bool
	nullsFirst bool
}

type source struct {
	path  []string
	alias string
	pos   int
	outer bool  // LEFT JOIN
	on    *node // nil for the first table
}

type statement struct {
	items         []selectItem
	from          []source
	where, having *node
	group         []*node
	order         []orderItem
	limit, offset int64 // limit is -1 without a LIMIT clause
}

type tokenKind uint8

const (
	endToken tokenKind = iota
	nameToken
	quotedName // `name`
	stringToken
	numberToken
	symbolToken
)

type token struct {
	kind tokenKind
	text string // upper case for a reserved word
	word bool   // a reserved word
	pos  int
}

func (t token) String() string {
	switch t.kind {
	case endToken:
		return "end of statement"
	case stringToken:
		return "string literal"
	case numberToken:
		return "number " + clip(t.text)
	}
	return strconv.Quote(clip(t.text))
}

// clip bounds the caller's text in a message.
func clip(text string) string {
	if utf8.RuneCountInString(text) <= 64 {
		return text
	}
	return string([]rune(text)[:64]) + "..."
}

var reserved = func() map[string]bool {
	words := map[string]bool{}
	for _, word := range strings.Fields(`ALL AND ANY ARRAY AS ASC ASSERT_ROWS_MODIFIED AT BETWEEN BY CASE CAST COLLATE CONTAINS CREATE CROSS CUBE
		CURRENT DEFAULT DEFINE DESC DISTINCT ELSE END ENUM ESCAPE EXCEPT EXCLUDE EXISTS EXTRACT FALSE FETCH FOLLOWING FOR FROM FULL GRAPH_TABLE
		GROUP GROUPING GROUPS HASH HAVING IF IGNORE IN INNER INTERSECT INTERVAL INTO IS JOIN LATERAL LEFT LIKE LIMIT LOOKUP MERGE NATURAL NEW NO
		NOT NULL NULLS OF ON OR ORDER OUTER OVER PARTITION PRECEDING PROTO QUALIFY RANGE RECURSIVE RESPECT RIGHT ROLLUP ROWS SELECT SET SOME
		STRUCT TABLESAMPLE THEN TO TREAT TRUE UNBOUNDED UNION UNNEST USING WHEN WHERE WINDOW WITH WITHIN`) {
		words[word] = true
	}
	return words
}()

// parser reads one token ahead.
type parser struct {
	text  string
	next  int // the offset after tok
	tok   token
	depth int
	err   error // the first error; the token is then the end of the statement
}

func (p *parser) fail(pos int, format string, values ...any) {
	if p.err == nil {
		p.err = queryError(p.text, pos, format, values...)
		p.tok = token{pos: pos}
		p.next = len(p.text)
	}
}

// unexpected refuses the current token. The parser does not know whether
// GoogleSQL would accept it.
func (p *parser) unexpected() {
	p.fail(p.tok.pos, "Unexpected %s: the statement is not valid GoogleSQL or is outside the SELECT subset of the simulator", p.tok)
}

func queryError(text string, pos int, format string, values ...any) error {
	before := text[:min(pos, len(text))]
	line := strings.Count(before, "\n") + 1
	column := utf8.RuneCountInString(before[strings.LastIndexByte(before, '\n')+1:]) + 1
	return &apiError{status: 400, reason: "invalidQuery", message: fmt.Sprintf(format, values...) + fmt.Sprintf(" at [%d:%d]", line, column)}
}

func isLetter(c byte) bool { return c == '_' || c|0x20 >= 'a' && c|0x20 <= 'z' }
func isDigit(c byte) bool  { return c >= '0' && c <= '9' }

var number = regexp.MustCompile(`^(0[xX][0-9a-fA-F]+|([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?)`)

// advance reads the next token.
func (p *parser) advance() {
	if p.err != nil {
		return
	}
	text, at := p.text, p.next
	for at < len(text) {
		rest := text[at:]
		switch {
		case strings.IndexByte(" \t\r\n\f\v", rest[0]) >= 0:
			at++
			continue
		case rest[0] == '#' || strings.HasPrefix(rest, "--"):
			if end := strings.IndexByte(rest, '\n'); end >= 0 {
				at += end + 1
			} else {
				at = len(text)
			}
			continue
		case strings.HasPrefix(rest, "/*"):
			end := strings.Index(rest[2:], "*/")
			if end < 0 {
				p.fail(at, "Unclosed comment")
				return
			}
			at += end + 4
			continue
		}
		break
	}
	p.tok = token{pos: at}
	if at >= len(text) {
		p.next = at
		return
	}
	c := text[at]
	end := at + 1
	switch {
	case isLetter(c):
		for end < len(text) && (isLetter(text[end]) || isDigit(text[end])) {
			end++
		}
		p.tok.kind, p.tok.text = nameToken, text[at:end]
		if upper := strings.ToUpper(p.tok.text); reserved[upper] {
			p.tok.text, p.tok.word = upper, true
		}
	case isDigit(c) || c == '.' && end < len(text) && isDigit(text[end]):
		end = at + len(number.FindString(text[at:]))
		if end < len(text) && (isLetter(text[end]) || isDigit(text[end])) {
			p.fail(at, "A number must be separated from the name after it")
			return
		}
		p.tok.kind, p.tok.text = numberToken, text[at:end]
	case c == '\'' || c == '"' || c == '`':
		p.quoted(at)
		return
	default:
		for _, symbol := range []string{"<=", ">=", "<>", "!="} {
			if strings.HasPrefix(text[at:], symbol) {
				end = at + 2
			}
		}
		if end == at+1 && strings.IndexByte("().,*+-/=<>;", c) < 0 {
			_, size := utf8.DecodeRuneInString(text[at:])
			p.tok = token{symbolToken, text[at : at+size], false, at}
			p.unexpected()
			return
		}
		p.tok.kind, p.tok.text = symbolToken, text[at:end]
	}
	p.next = end
}

var plainEscapes = map[byte]string{'a': "\a", 'b': "\b", 'f': "\f", 'n': "\n", 'r': "\r", 't': "\t", 'v': "\v",
	'\\': `\`, '?': "?", '"': `"`, '\'': "'", '`': "`"}
var codeEscapes = map[byte]int{'x': 2, 'X': 2, 'u': 4, 'U': 8}

// quoted reads a string literal or a quoted name, which use the same escapes.
func (p *parser) quoted(at int) {
	text, quote := p.text, p.text[at]
	if quote != '`' && strings.HasPrefix(text[at:], strings.Repeat(string(quote), 3)) {
		p.fail(at, "Triple-quoted strings are not supported by the simulator")
		return
	}
	var out strings.Builder
	for i := at + 1; i < len(text) && text[i] != '\n' && text[i] != '\r'; i++ {
		switch c := text[i]; {
		case c == quote:
			p.next = i + 1
			p.tok = token{kind: stringToken, text: out.String(), pos: at}
			if quote == '`' {
				if p.tok.kind = quotedName; out.Len() == 0 {
					p.fail(at, "Invalid empty identifier")
				}
			}
			return
		case c == '\\' && i+1 < len(text):
			i++
			if plain, known := plainEscapes[text[i]]; known {
				out.WriteString(plain)
				continue
			}
			digits, base, start := codeEscapes[text[i]], 16, i+1
			if digits == 0 {
				digits, base, start = 3, 8, i
			}
			code, err := strconv.ParseUint(text[min(start, len(text)):min(start+digits, len(text))], base, 32)
			if err != nil || start+digits > len(text) || code > utf8.MaxRune || !utf8.ValidRune(rune(code)) {
				p.fail(i-1, "Illegal escape sequence")
				return
			}
			out.WriteRune(rune(code))
			i = start + digits - 1
		default:
			out.WriteByte(c)
		}
	}
	p.fail(at, "Unclosed string or identifier literal")
}

// take reads the token if it is the reserved word or symbol.
func (p *parser) take(text string) bool {
	if p.err != nil || p.tok.text != text || !(p.tok.word || p.tok.kind == symbolToken) {
		return false
	}
	p.advance()
	return true
}

func (p *parser) expect(text string) {
	if !p.take(text) {
		p.unexpected()
	}
}

func (p *parser) isName() bool {
	return p.err == nil && (p.tok.kind == quotedName || p.tok.kind == nameToken && !p.tok.word)
}

// spelling is a name as the caller wrote it: after a dot, a reserved word is a
// name as well.
func (p *parser) spelling() string {
	if p.tok.word {
		return p.text[p.tok.pos:p.next]
	}
	return p.tok.text
}

// alias reads an optional alias.
func (p *parser) alias() string {
	if explicit := p.take("AS"); !p.isName() {
		if explicit {
			p.unexpected()
		}
		return ""
	}
	name := p.tok.text
	p.advance()
	return name
}

// parse reads one SELECT statement.
func parse(text string) (*statement, error) {
	if len(text) > maxStatement {
		return nil, &apiError{status: 400, reason: "invalidQuery", message: "The query is longer than 16 KiB, the limit of the simulator."}
	}
	p := &parser{text: text}
	p.advance()
	s := p.statement()
	if p.err == nil && p.tok.kind != endToken {
		p.unexpected()
	}
	return s, p.err
}

func (p *parser) statement() *statement {
	s := &statement{limit: -1}
	if !p.take("SELECT") {
		p.fail(p.tok.pos, "The simulator runs only one SELECT statement, which cannot begin with %s", p.tok)
		return s
	}
	for more := true; more && p.err == nil; more = p.take(",") {
		if len(s.items) > 0 && p.tok.word && p.tok.text == "FROM" {
			break // A trailing comma is valid.
		}
		if len(s.items) == maxOutput {
			p.fail(p.tok.pos, "The simulator accepts at most %d SELECT items", maxOutput)
		}
		item := selectItem{}
		if star := p.tok; p.take("*") {
			item.expr = &node{op: "star", pos: star.pos}
		} else if item.expr = p.expression(); item.expr.op != "star" {
			item.alias = p.alias()
		}
		s.items = append(s.items, item)
	}
	if p.take("FROM") {
		s.from = append(s.from, p.table())
		for p.err == nil {
			outer := p.take("LEFT")
			if outer {
				p.take("OUTER")
			} else if !p.take("INNER") && p.tok.text != "JOIN" {
				break
			}
			p.expect("JOIN")
			if len(s.from) == maxTables {
				p.fail(p.tok.pos, "The simulator joins at most %d tables", maxTables)
			}
			joined := p.table()
			joined.outer = outer
			p.expect("ON")
			joined.on = p.expression()
			s.from = append(s.from, joined)
		}
		if p.take("WHERE") {
			s.where = p.expression()
		}
		if p.take("GROUP") {
			p.expect("BY")
			for more := true; more && p.err == nil; more = p.take(",") {
				if len(s.group) == maxKeys {
					p.fail(p.tok.pos, "The simulator accepts at most %d GROUP BY items", maxKeys)
				}
				s.group = append(s.group, p.expression())
			}
		}
		if p.take("HAVING") {
			s.having = p.expression()
		}
	}
	if len(s.from) > 0 && p.take("ORDER") {
		p.expect("BY")
		for more := true; more && p.err == nil; more = p.take(",") {
			if len(s.order) == maxKeys {
				p.fail(p.tok.pos, "The simulator accepts at most %d ORDER BY items", maxKeys)
			}
			item := orderItem{expr: p.expression()}
			if item.descending = p.take("DESC"); !item.descending {
				p.take("ASC")
			}
			item.nullsFirst = !item.descending
			if p.take("NULLS") {
				item.nullsFirst = strings.EqualFold(p.tok.text, "FIRST")
				if !p.isName() || !item.nullsFirst && !strings.EqualFold(p.tok.text, "LAST") {
					p.unexpected()
				}
				p.advance()
			}
			s.order = append(s.order, item)
		}
	}
	if p.take("LIMIT") {
		s.limit = p.count()
		if p.isName() && strings.EqualFold(p.tok.text, "OFFSET") {
			p.advance()
			s.offset = p.count()
		}
	}
	p.take(";")
	return s
}

func (p *parser) count() int64 {
	n, err := strconv.ParseInt(p.tok.text, 10, 64)
	if p.tok.kind != numberToken || err != nil {
		p.unexpected()
	}
	p.advance()
	return n
}

// A project ID may have hyphens in the first part of a table path without quotes.
var hyphenated = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(-[A-Za-z0-9_]+)+`)

func (p *parser) table() source {
	s := source{pos: p.tok.pos}
	if p.isName() && p.tok.kind == nameToken {
		if whole := hyphenated.FindString(p.text[p.tok.pos:]); whole != "" {
			p.tok.text, p.next = whole, p.tok.pos+len(whole)
		}
	}
	for more := true; more && p.err == nil; more = p.take(".") {
		if !p.isName() && !(len(s.path) > 0 && p.tok.word) {
			p.unexpected()
			break
		}
		if p.tok.kind == quotedName {
			s.path = append(s.path, strings.Split(p.tok.text, ".")...)
		} else {
			s.path = append(s.path, p.spelling())
		}
		p.advance()
	}
	if p.err != nil {
		return s
	}
	if len(s.path) > 3 {
		p.fail(s.pos, "A table is named project.dataset.table, dataset.table or, with a default dataset, table")
	}
	for _, part := range s.path {
		if strings.EqualFold(part, "INFORMATION_SCHEMA") || strings.Contains(part, "*") {
			p.fail(s.pos, "INFORMATION_SCHEMA views and wildcard tables are not supported by the simulator")
		}
	}
	if s.alias = p.alias(); s.alias == "" {
		s.alias = s.path[len(s.path)-1]
	}
	return s
}

func (p *parser) expression() *node { return p.chain("OR", p.conjunction) }

func (p *parser) conjunction() *node { return p.chain("AND", p.negation) }

func (p *parser) chain(word string, operand func() *node) *node {
	first := operand()
	if p.err != nil || !p.tok.word || p.tok.text != word {
		return first
	}
	n := &node{op: word, pos: p.tok.pos, args: []*node{first}}
	for p.take(word) {
		n.args = append(n.args, operand())
	}
	return n
}

// nested bounds the recursion of the parser and of everything that later
// walks the expression.
func (p *parser) nested(operand func() *node) *node {
	p.depth++
	defer func() { p.depth-- }()
	if p.depth > maxNesting {
		p.fail(p.tok.pos, "The simulator accepts expressions nested at most %d deep", maxNesting)
		return &node{op: "literal"}
	}
	return operand()
}

func (p *parser) negation() *node {
	at := p.tok.pos
	if !p.take("NOT") {
		return p.comparison()
	}
	return &node{op: "NOT", pos: at, args: []*node{p.nested(p.negation)}}
}

// comparison reads one comparison: they do not associate, as in GoogleSQL.
func (p *parser) comparison() *node {
	left := p.sum()
	n := &node{pos: p.tok.pos, args: []*node{left}}
	for _, symbol := range []string{"=", "!=", "<>", "<=", ">=", "<", ">"} {
		if p.take(symbol) {
			if n.op = symbol; symbol == "<>" {
				n.op = "!="
			}
			n.args = append(n.args, p.sum())
			return n
		}
	}
	if p.take("IS") {
		not := p.take("NOT")
		n.op = "IS " + p.tok.text
		if !p.take("NULL") && !p.take("TRUE") && !p.take("FALSE") {
			p.unexpected()
		}
		return negated(n, not)
	}
	not := p.take("NOT")
	switch {
	case p.take("BETWEEN"):
		n.op = "BETWEEN"
		n.args = append(n.args, p.sum())
		p.expect("AND")
		n.args = append(n.args, p.sum())
	case p.take("LIKE"):
		n.op = "LIKE"
		n.args = append(n.args, p.sum())
	case p.take("IN"):
		n.op = "IN"
		p.expect("(")
		for more := true; more && p.err == nil; more = p.take(",") {
			n.args = append(n.args, p.nested(p.expression))
		}
		p.expect(")")
	case not:
		p.unexpected()
	default:
		return left
	}
	return negated(n, not)
}

func negated(n *node, not bool) *node {
	if not {
		return &node{op: "NOT", pos: n.pos, args: []*node{n}}
	}
	return n
}

func (p *parser) sum() *node { return p.binary("+", "-", p.product) }

func (p *parser) product() *node { return p.binary("*", "/", p.unary) }

func (p *parser) binary(one, other string, operand func() *node) *node {
	left := operand()
	for p.err == nil {
		at := p.tok
		if left.op == "star" || !p.take(one) && !p.take(other) {
			break
		}
		left = &node{op: at.text, pos: at.pos, args: []*node{left, operand()}}
	}
	return left
}

func (p *parser) unary() *node {
	at := p.tok.pos
	if !p.take("-") {
		return p.primary()
	}
	if p.tok.kind == numberToken {
		return p.numeral("-", at)
	}
	return &node{op: "negate", pos: at, args: []*node{p.nested(p.unary)}}
}

func (p *parser) numeral(sign string, at int) *node {
	n := &node{op: "literal", pos: at}
	text, base := sign+p.tok.text, 10
	if strings.ContainsAny(text, "xX") {
		base = 0 // ParseInt reads the prefix.
	}
	if whole, err := strconv.ParseInt(text, base, 64); err == nil {
		n.value = intValue(whole)
	} else if float, err := strconv.ParseFloat(text, 64); base == 10 && strings.ContainsAny(text, ".eE") && err == nil {
		n.value = floatValue(float)
	} else {
		p.fail(at, "Invalid number literal: %s", clip(text))
	}
	p.advance()
	return n
}

func (p *parser) primary() *node {
	n := &node{op: "literal", pos: p.tok.pos}
	switch {
	case p.err != nil:
	case p.tok.kind == numberToken:
		return p.numeral("", p.tok.pos)
	case p.tok.kind == stringToken:
		n.value = stringValue(p.tok.text)
		p.advance()
	case p.take("NULL"):
	case p.take("TRUE"):
		n.value = boolValue(true)
	case p.take("FALSE"):
		n.value = boolValue(false)
	case p.take("("):
		n = p.nested(p.expression)
		if n.op == "star" {
			p.unexpected()
		}
		p.expect(")")
	case p.isName():
		return p.name()
	default:
		p.unexpected()
	}
	return n
}

var aggregates = map[string]bool{"COUNT": true, "SUM": true, "AVG": true, "MIN": true, "MAX": true}

// name reads a column, table.*, a DATE or TIMESTAMP literal or a call.
func (p *parser) name() *node {
	first := p.tok
	n := &node{op: "name", pos: first.pos, path: []string{first.text}}
	p.advance()
	upper := strings.ToUpper(first.text)
	if first.kind == nameToken && p.tok.kind == stringToken && (upper == "DATE" || upper == "TIMESTAMP") {
		n.op, n.value = "literal", stringValue(p.tok.text)
		if !coerce(n, map[string]kind{"DATE": dateKind, "TIMESTAMP": timestampKind}[upper]) {
			p.fail(first.pos, "Invalid %s literal", upper)
		}
		p.advance()
		return n
	}
	for p.take(".") {
		if p.take("*") {
			n.op = "star"
			return n
		}
		if p.tok.kind != nameToken && p.tok.kind != quotedName {
			p.unexpected()
			return n
		}
		n.path = append(n.path, p.spelling())
		p.advance()
	}
	if p.tok.text != "(" || p.tok.kind != symbolToken {
		return n
	}
	if len(n.path) > 1 || first.kind != nameToken || !aggregates[upper] {
		p.fail(first.pos, "Function not supported by the simulator: %s", clip(strings.Join(n.path, ".")))
		return n
	}
	p.advance()
	n.op = upper
	if upper == "COUNT" && p.take("*") {
		n.op = "COUNT(*)"
	} else {
		n.distinct = upper != "MIN" && upper != "MAX" && p.take("DISTINCT")
		n.args = []*node{p.nested(p.expression)}
	}
	p.expect(")")
	return n
}
