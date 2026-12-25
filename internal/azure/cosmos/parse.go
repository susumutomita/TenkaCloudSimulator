package cosmos

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The bounds of a query, checked while it is read.
const (
	maxQuery   = 512 << 10 // bytes, the limit of Azure
	maxTerms   = 20_000    // constants, names and operations
	maxNesting = 64        // parentheses, brackets, signs and subqueries around one expression
	maxJoins   = 10        // the limit of Azure
	maxKeys    = 10        // of GROUP BY and of ORDER BY
)

// expr is an expression. bind.go checks the names in it.
type expr struct {
	op    string
	pos   int
	name  string // of an alias, a parameter, a function or an aggregate
	value any    // of a constant
	names []string
	args  []*expr
	query *query // of a subquery
	call  *function
	slot  int // of an alias, a key of GROUP BY or an aggregate
	size  int // the number of terms
}

// source is one part of FROM. It is a path or a subquery.
type source struct {
	alias string
	pos   int
	path  *expr
	query *query
	each  bool // IN: the elements of the arrays
	slot  int
}

type sortKey struct {
	expr       *expr
	descending bool
}

type query struct {
	pos                int
	distinct, star     bool
	top, offset, limit *expr // nil without the clause
	output             *expr
	from               []*source
	where              *expr
	group              []*expr
	order              []sortKey
	aggregates         []*expr // that bind.go finds in the output
	grouped            bool    // has aggregates or GROUP BY
	slots              int     // of the outermost query: the number of places
}

type tokenKind uint8

const (
	endToken tokenKind = iota
	nameToken
	keywordToken // in upper case
	parameterToken
	stringToken
	numberToken
	symbolToken
)

type token struct {
	kind   tokenKind
	text   string
	number float64
	pos    int
}

// describe shows a token in a message. The text of a string is data.
func (t token) describe() string {
	switch t.kind {
	case endToken:
		return "the end of the query"
	case stringToken:
		return "a text"
	case numberToken:
		return "a number"
	}
	return "'" + clip(t.text) + "'"
}

func clip(text string) string {
	if len(text) > 64 {
		text = strings.ToValidUTF8(text[:64], "") + "..."
	}
	return text
}

// The words that cannot be a name. After a dot they need brackets: c["order"].
var keywords = strings.Fields(`AND AS ASC BETWEEN BY DESC DISTINCT ESCAPE EXISTS FALSE FROM GROUP IN JOIN LIKE LIMIT NOT NULL OFFSET OR ORDER SELECT TOP TRUE
	UNDEFINED VALUE WHERE`)

// The symbols, the longer ones first.
var symbols = []string{">>>", "<=", ">=", "<>", "!=", "<<", ">>", "||", "??",
	"(", ")", "[", "]", "{", "}", ",", ".", ":", "?", "*", "+", "-", "/", "%", "&", "|", "^", "~", "=", "<", ">"}

// parser reads one token ahead. After the first error the token is the end of
// the query, so that every loop ends.
type parser struct {
	text  string
	next  int // the offset after tok
	tok   token
	terms int
	depth int
	err   error
}

func parse(text string) (*query, error) {
	if len(text) > maxQuery {
		return nil, bad("The query is longer than 512 KiB.")
	}
	p := &parser{text: text}
	p.advance()
	q := p.query()
	if p.tok.kind != endToken {
		p.unexpected()
	}
	if p.err == nil {
		p.err = (&binder{text: text}).bind(q)
	}
	return q, p.err
}

// queryError names the place as the number of the character.
func queryError(text string, pos int, format string, values ...any) error {
	return bad("%s (at character %d of the query)", fmt.Sprintf(format, values...), utf8.RuneCountInString(text[:pos])+1)
}

func (p *parser) fail(pos int, format string, values ...any) {
	if p.err == nil {
		p.err = queryError(p.text, pos, format, values...)
	}
	p.tok, p.next = token{pos: pos}, len(p.text)
}

func (p *parser) unexpected() {
	p.fail(p.tok.pos, "%s is not expected here: the query is not valid or uses a part of the language that the simulator does not have.", p.tok.describe())
}

func letter(c byte) bool { return c == '_' || c|0x20 >= 'a' && c|0x20 <= 'z' }
func digit(c byte) bool  { return c >= '0' && c <= '9' }

// advance reads the next token.
func (p *parser) advance() {
	for p.next < len(p.text) && strings.IndexByte(" \t\r\n", p.text[p.next]) >= 0 {
		p.next++
	}
	start := p.next
	p.tok = token{pos: start}
	if start == len(p.text) {
		return
	}
	c := p.text[start]
	switch {
	case letter(c) || c == '@':
		end := start + 1
		for end < len(p.text) && (letter(p.text[end]) || digit(p.text[end])) {
			end++
		}
		p.next = end
		p.tok.kind, p.tok.text = nameToken, p.text[start:end]
		if c == '@' {
			p.tok.kind = parameterToken
		} else if word := strings.ToUpper(p.tok.text); slices.Contains(keywords, word) {
			p.tok.kind, p.tok.text = keywordToken, word
		}
	case digit(c) || c == '.' && start+1 < len(p.text) && digit(p.text[start+1]):
		p.number()
	case c == '"' || c == '\'':
		p.string(c)
	default:
		at := slices.IndexFunc(symbols, func(s string) bool { return strings.HasPrefix(p.text[start:], s) })
		if at < 0 {
			p.fail(start, "The query has a character that the language does not have.")
			return
		}
		p.tok.kind, p.tok.text = symbolToken, symbols[at]
		p.next += len(symbols[at])
	}
}

func (p *parser) number() {
	start, end := p.next, p.next
	digits := func(allowed func(byte) bool) {
		for end < len(p.text) && allowed(p.text[end]) {
			end++
		}
	}
	var err error
	if rest := p.text[start:]; len(rest) > 2 && rest[0] == '0' && rest[1]|0x20 == 'x' {
		end += 2
		digits(func(c byte) bool { return digit(c) || c|0x20 >= 'a' && c|0x20 <= 'f' })
		var n uint64
		n, err = strconv.ParseUint(p.text[start+2:end], 16, 64)
		p.tok.number = float64(n)
	} else {
		digits(digit)
		if end < len(p.text) && p.text[end] == '.' {
			end++
			digits(digit)
		}
		if end < len(p.text) && p.text[end]|0x20 == 'e' {
			end++
			if end < len(p.text) && (p.text[end] == '+' || p.text[end] == '-') {
				end++
			}
			digits(digit)
		}
		p.tok.number, err = strconv.ParseFloat(p.text[start:end], 64)
	}
	if err != nil || end < len(p.text) && letter(p.text[end]) {
		p.fail(start, "The number is not valid.")
		return
	}
	p.tok.kind, p.next = numberToken, end
}

var escapes = map[byte]byte{'\'': '\'', '"': '"', '\\': '\\', '/': '/', 'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t'}

func (p *parser) string(quote byte) {
	start := p.next
	var b strings.Builder
	for i := start + 1; i < len(p.text); i++ {
		c := p.text[i]
		if c == quote {
			p.tok.kind, p.tok.text, p.next = stringToken, b.String(), i+1
			return
		}
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		i++
		if i < len(p.text) && p.text[i] == 'u' {
			r, size := escaped(p.text[i+1:])
			if size == 0 {
				break
			}
			b.WriteRune(r)
			i += size
			continue
		}
		if i == len(p.text) || escapes[p.text[i]] == 0 {
			break
		}
		b.WriteByte(escapes[p.text[i]])
	}
	p.fail(start, "The text has no end or an escape that is not valid.")
}

// escaped reads the digits of \uXXXX, and those of the second half of a pair.
func escaped(text string) (rune, int) {
	unit := func(text string) (rune, bool) {
		if len(text) < 4 {
			return 0, false
		}
		n, err := strconv.ParseUint(text[:4], 16, 16)
		return rune(n), err == nil
	}
	high, ok := unit(text)
	if !ok {
		return 0, 0
	}
	if high>>10 == 0xd800>>10 && strings.HasPrefix(text[4:], `\u`) {
		if low, ok := unit(text[6:]); ok && low>>10 == 0xdc00>>10 {
			return (high-0xd800)<<10 + low - 0xdc00 + 0x10000, 10
		}
	}
	return high, 4 // half a pair becomes U+FFFD
}

// is tells whether the token is a keyword or a symbol.
func (p *parser) is(text string) bool {
	return p.tok.text == text && (p.tok.kind == keywordToken || p.tok.kind == symbolToken)
}

func (p *parser) accept(text string) bool {
	if !p.is(text) {
		return false
	}
	p.advance()
	return true
}

func (p *parser) expect(text string) {
	if !p.accept(text) {
		p.unexpected()
	}
}

func (p *parser) enter() {
	if p.depth++; p.depth > maxNesting {
		p.fail(p.tok.pos, "The query has more than %d levels, the limit of the simulator.", maxNesting)
	}
}

func (p *parser) leave() { p.depth-- }

func (p *parser) node(op string, pos int, args ...*expr) *expr {
	if p.terms++; p.terms > maxTerms {
		p.fail(pos, "The query has more than 20,000 terms, the limit of the simulator.")
	}
	return &expr{op: op, pos: pos, args: args}
}

func (p *parser) constant(pos int, v any) *expr {
	e := p.node("constant", pos)
	e.value = v
	return e
}

func (p *parser) query() *query {
	p.enter()
	defer p.leave()
	q := &query{pos: p.tok.pos}
	p.expect("SELECT")
	q.distinct = p.accept("DISTINCT")
	if p.accept("TOP") {
		q.top = p.count()
	}
	switch {
	case p.accept("VALUE"):
		q.output = p.expr()
		p.alias() // is allowed and has no effect
	case p.accept("*"):
		q.star = true
	default:
		q.output = p.list()
	}
	if p.accept("FROM") {
		q.from = append(q.from, p.source())
		for p.is("JOIN") {
			if len(q.from) > maxJoins {
				p.fail(p.tok.pos, "The query has more than 10 JOINs.")
			}
			p.advance()
			q.from = append(q.from, p.source())
		}
	}
	if p.accept("WHERE") {
		q.where = p.expr()
	}
	if p.accept("GROUP") {
		p.expect("BY")
		for more := true; more; more = p.accept(",") {
			q.group = append(q.group, p.expr())
		}
	}
	if p.accept("ORDER") {
		p.expect("BY")
		for more := true; more; more = p.accept(",") {
			key := sortKey{expr: p.expr()}
			if !p.accept("ASC") {
				key.descending = p.accept("DESC")
			}
			q.order = append(q.order, key)
		}
	}
	if len(q.group) > maxKeys || len(q.order) > maxKeys {
		p.fail(q.pos, "GROUP BY and ORDER BY have at most %d expressions in the simulator.", maxKeys)
	}
	if p.accept("OFFSET") {
		q.offset = p.count()
		p.expect("LIMIT")
		q.limit = p.count()
	}
	return q
}

// count is the number of TOP, OFFSET or LIMIT.
func (p *parser) count() *expr {
	if p.tok.kind != numberToken && p.tok.kind != parameterToken {
		p.unexpected()
	}
	return p.primary()
}

// alias reads a name with or without AS.
func (p *parser) alias() string {
	if !p.accept("AS") && p.tok.kind != nameToken {
		return ""
	}
	return p.name()
}

func (p *parser) name() string {
	name := p.tok.text
	if p.tok.kind != nameToken {
		p.unexpected()
	}
	p.advance()
	return name
}

// list reads a select list. It is the same as SELECT VALUE with an object.
func (p *parser) list() *expr {
	list := p.node("object", p.tok.pos)
	seen, unnamed := map[string]bool{}, 0
	for more := true; more; more = p.accept(",") {
		pos := p.tok.pos
		e := p.expr()
		name := p.alias()
		if name == "" {
			name = lastName(e)
		}
		if name == "" {
			unnamed++
			name = "$" + strconv.Itoa(unnamed)
		}
		if seen[name] {
			p.fail(pos, "The result cannot have two properties with the name '%s'. Use AS.", clip(name))
		}
		seen[name] = true
		list.names, list.args = append(list.names, name), append(list.args, e)
	}
	return list
}

// lastName is the name of a property or of an alias, or "".
func lastName(e *expr) string {
	switch e.op {
	case "name":
		return e.name
	case "member":
		name, _ := e.args[1].value.(string)
		return name
	}
	return ""
}

func (p *parser) source() *source {
	s := &source{pos: p.tok.pos}
	if p.tok.kind == nameToken {
		name := p.node("name", p.tok.pos)
		name.name = p.name()
		if s.each = p.accept("IN"); s.each {
			s.alias = name.name
		} else {
			s.path = p.path(name)
		}
	}
	if s.path == nil {
		pos := p.tok.pos
		if p.accept("(") {
			s.query = p.query()
			p.expect(")")
		} else {
			name := p.node("name", pos)
			name.name = p.name()
			s.path = p.path(name)
		}
	}
	if s.each {
		return s
	}
	if s.alias = p.alias(); s.alias == "" && s.path != nil {
		s.alias = lastName(s.path)
	}
	return s
}

// path reads what follows a value: properties and elements.
func (p *parser) path(e *expr) *expr {
	for {
		pos := p.tok.pos
		switch {
		case p.accept("."):
			if p.tok.kind == keywordToken {
				p.fail(p.tok.pos, "The property name %s is a keyword. Write it in brackets, as in c[\"order\"].", p.tok.describe())
			}
			e = p.node("member", pos, e, p.constant(p.tok.pos, p.name()))
		case p.accept("["):
			p.enter()
			e = p.node("member", pos, e, p.expr())
			p.leave()
			p.expect("]")
		default:
			return e
		}
	}
}

func (p *parser) expr() *expr {
	p.enter()
	defer p.leave()
	e := p.coalesce()
	if pos := p.tok.pos; p.accept("?") {
		yes := p.expr()
		p.expect(":")
		e = p.node("choose", pos, e, yes, p.expr())
	}
	return e
}

func (p *parser) coalesce() *expr {
	e := p.binary(0)
	for p.is("??") {
		pos := p.tok.pos
		p.advance()
		e = p.node("??", pos, e, p.binary(0))
	}
	return e
}

// binary reads OR (0) and AND (1).
func (p *parser) binary(level int) *expr {
	word := []string{"OR", "AND"}[level]
	next := func() *expr {
		if level == 0 {
			return p.binary(1)
		}
		return p.condition()
	}
	e := next()
	for p.is(word) {
		pos := p.tok.pos
		p.advance()
		e = p.node(word, pos, e, next())
	}
	return e
}

var (
	comparisons = []string{"=", "!=", "<>", "<", "<=", ">", ">="}
	bitwise     = []string{"&", "|", "^", "<<", ">>", ">>>", "||"}
)

func (p *parser) among(symbols []string) bool {
	return p.tok.kind == symbolToken && slices.Contains(symbols, p.tok.text)
}

// condition reads NOT, a comparison, IN, BETWEEN or LIKE. The documentation
// does not say how these bind next to each other and to bitwise operators, so
// a query must say it with parentheses.
func (p *parser) condition() *expr {
	pos := p.tok.pos
	if p.accept("NOT") {
		p.enter()
		defer p.leave()
		e := p.node("NOT", pos, p.unary())
		p.separate()
		return e
	}
	e := p.bits()
	pos = p.tok.pos
	switch {
	case p.among(comparisons):
		op := p.tok.text
		if op == "<>" {
			op = "!="
		}
		p.advance()
		e = p.node(op, pos, e, p.bits())
		p.separate()
		return e
	case p.accept("NOT"):
		return p.node("NOT", pos, p.predicate(pos, e))
	case p.is("IN") || p.is("BETWEEN") || p.is("LIKE"):
		return p.predicate(pos, e)
	}
	return e
}

// separate refuses another operator without parentheses.
func (p *parser) separate() {
	if p.among(comparisons) || p.among(bitwise) || p.among([]string{"+", "-", "*", "/", "%"}) || p.is("IN") || p.is("BETWEEN") || p.is("LIKE") || p.is("NOT") {
		p.fail(p.tok.pos, "Put parentheses around the expression before %s.", p.tok.describe())
	}
}

func (p *parser) predicate(pos int, e *expr) *expr {
	switch {
	case p.accept("IN"):
		p.expect("(")
		args := []*expr{e, p.expr()}
		for p.accept(",") {
			args = append(args, p.expr())
		}
		p.expect(")")
		e = p.node("IN", pos, args...)
	case p.accept("BETWEEN"):
		least := p.bits()
		p.expect("AND")
		e = p.node("BETWEEN", pos, e, least, p.bits())
	default:
		p.expect("LIKE")
		e = p.node("LIKE", pos, e, p.bits())
		if p.accept("ESCAPE") {
			e.args = append(e.args, p.bits())
		}
	}
	p.separate()
	return e
}

// bits reads bitwise operators, shifts and ||. The documentation does not say
// how they bind, so different ones, and one next to a comparison, need
// parentheses.
func (p *parser) bits() *expr {
	e := p.sum()
	if !p.among(bitwise) {
		return e
	}
	op := p.tok.text
	for p.is(op) {
		pos := p.tok.pos
		p.advance()
		e = p.node(op, pos, e, p.sum())
	}
	p.separate()
	return e
}

func (p *parser) sum() *expr {
	e := p.product()
	for p.is("+") || p.is("-") {
		op, pos := p.tok.text, p.tok.pos
		p.advance()
		e = p.node(op, pos, e, p.product())
	}
	return e
}

func (p *parser) product() *expr {
	e := p.unary()
	for p.is("*") || p.is("/") || p.is("%") {
		op, pos := p.tok.text, p.tok.pos
		p.advance()
		e = p.node(op, pos, e, p.unary())
	}
	return e
}

func (p *parser) unary() *expr {
	if !p.is("-") && !p.is("+") && !p.is("~") {
		return p.path(p.primary())
	}
	p.enter()
	defer p.leave()
	op, pos := p.tok.text, p.tok.pos
	p.advance()
	return p.node("sign"+op, pos, p.unary())
}

func (p *parser) primary() *expr {
	t := p.tok
	switch t.kind {
	case numberToken:
		p.advance()
		return p.constant(t.pos, t.number)
	case stringToken:
		p.advance()
		return p.constant(t.pos, t.text)
	case parameterToken:
		p.advance()
		e := p.node("parameter", t.pos)
		e.name = t.text
		return e
	case nameToken:
		p.advance()
		if p.is("(") {
			return p.function(t)
		}
		e := p.node("name", t.pos)
		e.name = t.text
		return e
	}
	switch {
	case p.accept("NULL"):
		return p.constant(t.pos, nil)
	case p.accept("TRUE"):
		return p.constant(t.pos, true)
	case p.accept("FALSE"):
		return p.constant(t.pos, false)
	case p.accept("UNDEFINED"):
		return p.constant(t.pos, undefined{})
	case p.accept("EXISTS"):
		p.expect("(")
		return p.subquery("EXISTS", t.pos)
	case p.accept("("):
		if p.is("SELECT") {
			return p.subquery("subquery", t.pos)
		}
		e := p.expr()
		p.expect(")")
		return e
	case p.accept("["):
		e := p.node("array", t.pos)
		e.args = p.items("]")
		return e
	case p.accept("{"):
		return p.object(t.pos)
	}
	p.unexpected()
	return p.constant(t.pos, undefined{})
}

// subquery reads a query up to the closing parenthesis.
func (p *parser) subquery(op string, pos int) *expr {
	e := p.node(op, pos)
	e.query = p.query()
	p.expect(")")
	return e
}

func (p *parser) items(end string) []*expr {
	items := []*expr{}
	for !p.accept(end) && p.err == nil {
		if len(items) > 0 {
			p.expect(",")
		}
		items = append(items, p.expr())
	}
	return items
}

func (p *parser) object(pos int) *expr {
	e := p.node("object", pos)
	seen := map[string]bool{}
	for !p.accept("}") && p.err == nil {
		if len(e.names) > 0 {
			p.expect(",")
		}
		name := p.tok
		if name.kind != nameToken && name.kind != stringToken && name.kind != keywordToken || seen[name.text] {
			p.unexpected()
			break
		}
		if name.kind == keywordToken {
			name.text = p.text[name.pos:p.next] // as it was written
		}
		seen[name.text] = true
		p.advance()
		p.expect(":")
		e.names, e.args = append(e.names, name.text), append(e.args, p.expr())
	}
	return e
}

func (p *parser) function(name token) *expr {
	p.expect("(")
	if strings.EqualFold(name.text, "ARRAY") && p.is("SELECT") {
		return p.subquery("ARRAY", name.pos)
	}
	p.enter()
	defer p.leave()
	e := p.node("call", name.pos)
	e.name, e.args = strings.ToUpper(name.text), p.items(")")
	return e
}

// same tells whether two expressions are written alike. The sizes are first, so
// that a search for one expression in another reads each term once.
func (e *expr) same(o *expr) bool {
	return e.size == o.size && e.op == o.op && e.name == o.name && e.slot == o.slot && e.value == o.value && e.query == nil && o.query == nil &&
		slices.Equal(e.names, o.names) && slices.EqualFunc(e.args, o.args, (*expr).same)
}

// binder gives every name its place and checks what the grammar cannot.
type binder struct {
	text  string
	slots int // the first one is the document
	err   error
}

// scope holds the aliases of one query. A subquery sees those around it.
type scope struct {
	slots map[string]int
	outer *scope
}

func (s *scope) find(name string) (int, bool) {
	for ; s != nil; s = s.outer {
		if slot, found := s.slots[name]; found {
			return slot, true
		}
	}
	return 0, false
}

func (b *binder) fail(pos int, format string, values ...any) {
	if b.err == nil {
		b.err = queryError(b.text, pos, format, values...)
	}
}

func (b *binder) bind(q *query) error {
	b.slots = 1
	b.query(q, nil)
	q.slots = b.slots
	return b.err
}

func (b *binder) query(q *query, outer *scope) {
	s := &scope{slots: map[string]int{}, outer: outer}
	for i, from := range q.from {
		if from.query != nil {
			b.query(from.query, s)
		} else {
			b.source(from.path, s, i == 0 && outer == nil)
		}
		from.slot = b.slots
		b.slots++
		if from.alias == "" {
			continue
		}
		if _, taken := s.slots[from.alias]; taken {
			b.fail(from.pos, "The alias '%s' is used two times.", clip(from.alias))
		}
		s.slots[from.alias] = from.slot
	}
	if q.star {
		if len(q.from) != 1 || q.from[0].alias == "" {
			b.fail(q.pos, "SELECT * needs a FROM clause with exactly one alias.")
			return
		}
		q.output = &expr{op: "name", pos: q.pos, name: q.from[0].alias}
	}
	for _, e := range []*expr{q.where, q.top, q.offset, q.limit} {
		if e != nil {
			b.expr(e, s, false)
		}
	}
	for _, e := range q.group {
		b.expr(e, s, false)
	}
	for _, key := range q.order {
		if b.expr(key.expr, s, false); !property(key.expr) {
			b.fail(key.expr.pos, "ORDER BY needs a property, as in c.name.")
		}
	}
	b.expr(q.output, s, true)
	if q.grouped = len(q.group) > 0 || aggregates(q.output); q.grouped && b.err == nil {
		b.group(q, q.output)
	}
	switch {
	case len(q.order) > 0 && (q.grouped || len(q.from) > 1):
		b.fail(q.pos, "ORDER BY cannot be used with JOIN, GROUP BY or an aggregate function.")
	case q.top != nil && q.limit != nil:
		b.fail(q.pos, "TOP cannot be used with OFFSET LIMIT.")
	}
}

// source binds a path of FROM. Only the first one of the outermost query can
// begin at the container, which can have any name there.
func (b *binder) source(e *expr, s *scope, container bool) {
	for ; e.op == "member"; e = e.args[0] {
		if e.args[1].op != "constant" {
			b.fail(e.pos, "A path in FROM needs constant names and indexes.")
		}
	}
	slot, found := s.find(e.name)
	if !found && !container {
		b.fail(e.pos, "The name '%s' is not an alias that is known here.", clip(e.name))
	}
	e.slot = slot
}

func property(e *expr) bool {
	for ; e.op == "member"; e = e.args[0] {
		if e.args[0].op == "name" {
			return true
		}
	}
	return false
}

func aggregates(e *expr) bool {
	return e.op == "aggregate" || slices.ContainsFunc(e.args, aggregates)
}

func (b *binder) expr(e *expr, s *scope, aggregate bool) {
	if e.query != nil {
		b.query(e.query, s)
	}
	switch e.op {
	case "name":
		slot, found := s.find(e.name)
		switch {
		case found:
			e.slot = slot
		case e.name == "NaN":
			e.op, e.value = "constant", math.NaN()
		case e.name == "Infinity":
			e.op, e.value = "constant", math.Inf(1)
		default:
			b.fail(e.pos, "The name '%s' is not an alias that is known here.", clip(e.name))
		}
	case "call":
		if slices.Contains(aggregateNames, e.name) {
			if e.op = "aggregate"; !aggregate {
				b.fail(e.pos, "The aggregate function %s can only be used in SELECT, and not in another one.", e.name)
			}
			if len(e.args) != 1 {
				b.fail(e.pos, "The function %s needs one argument.", e.name)
			}
			aggregate = false
			break
		}
		f, known := functions[e.name]
		if e.call = &f; !known {
			b.fail(e.pos, "The simulator has no function '%s'.", clip(e.name))
		} else if len(e.args) < f.least || len(e.args) > f.most {
			b.fail(e.pos, "The function %s has the wrong number of arguments.", e.name)
		}
	}
	e.size = 1
	for _, arg := range e.args {
		b.expr(arg, s, aggregate)
		e.size += arg.size
	}
}

// group replaces the keys of GROUP BY and the aggregates in the output by
// their places. Nothing else can depend on a row.
func (b *binder) group(q *query, e *expr) {
	if at := slices.IndexFunc(q.group, e.same); at >= 0 {
		*e = expr{op: "key", pos: e.pos, slot: at}
		return
	}
	switch {
	case e.op == "aggregate":
		e.slot = len(q.aggregates)
		q.aggregates = append(q.aggregates, e)
		return
	case e.op == "name":
		b.fail(e.pos, "The name '%s' is not in an aggregate function or an expression of GROUP BY.", clip(e.name))
	case e.query != nil:
		b.fail(e.pos, "The simulator has no subquery next to GROUP BY or an aggregate function. Use it inside of the function.")
	}
	for _, arg := range e.args {
		b.group(q, arg)
	}
}
