package kusto

import (
	"slices"
	"strings"
	"unicode/utf8"
)

// The bounds of the text of a query, which are the simulator's own.
const (
	MaxText  = 64 << 10
	maxDepth = 100   // of brackets and subqueries, about two for a bracket
	maxNodes = 20000 // of all expressions
)

// node is a part of an expression. Its kind says what the other members hold.
type node struct {
	kind  nodeKind
	at    int
	name  string // of a column, function, operator or member
	typ   Type   // of a literal
	value any    // of a literal
	args  []*node
	query *pipeline
}

type nodeKind uint8

const (
	literalNode nodeKind = iota
	nameNode
	callNode   // name(args)
	unaryNode  // -args[0]
	binaryNode // args[0] name args[1]
	listNode   // args[0] name (args[1:]), for in, has_any and has_all
	rangeNode  // args[0] name (args[1] .. args[2]), for between
	memberNode // args[0].name, or args[0][args[1]]
	starNode
	queryNode
)

// pipeline is a source and the operators after it.
type pipeline struct {
	source source
	steps  []step
}

// source is a table, a value or one of the operators that need no input.
type source struct {
	at      int
	name    string     // "", or print, union, range or datatable
	node    *node      // of the source without a name
	columns []named    // of print; from, to and step of range
	schema  []Column   // of datatable
	inputs  []pipeline // of union
	options map[string]string
	column  string // of range
}

// named is an expression with the name that the query gives to it.
type named struct {
	at   int
	name string
	node *node
	// how sort uses it
	ascending, nullsFirst bool
}

// step is one operator after a "|".
type step struct {
	at      int
	name    string
	node    *node // the condition of where, the count of take and top
	columns []named
	by      []named
	names   []pattern // of project-away and project-keep
	right   *pipeline
	kind    string // of join
	source  source // of union
}

// pattern is a name in which "*" stands for any text.
type pattern struct {
	at   int
	text string
}

// binding is one let statement.
type binding struct {
	at    int
	name  string
	value pipeline
}

type query struct {
	lets []binding
	main pipeline
}

type parser struct {
	tokens       []token
	at           int
	depth, nodes int
}

// parse reads the whole text of a query.
func parse(text string) (*query, error) {
	if len(text) > MaxText {
		return nil, malformed(MaxText, "a query has at most %d bytes", MaxText)
	}
	tokens, err := scan(text)
	if err != nil {
		return nil, err
	}
	p := &parser{tokens: tokens}
	q := &query{}
	for p.isName("let") {
		b, err := p.let()
		if err != nil {
			return nil, err
		}
		q.lets = append(q.lets, b)
	}
	if p.peek().kind == endToken {
		return nil, malformed(p.peek().at, "the query has no expression that makes a table")
	}
	if q.main, err = p.pipeline(); err != nil {
		return nil, err
	}
	for p.accept(";") {
	}
	if t := p.peek(); t.kind != endToken {
		return nil, p.unexpected("the end of the query")
	}
	return q, nil
}

func (p *parser) peek() token { return p.tokens[p.at] }

func (p *parser) next() token {
	t := p.tokens[p.at]
	if t.kind != endToken {
		p.at++
	}
	return t
}

func (p *parser) is(mark string) bool {
	t := p.peek()
	return t.kind == markToken && t.text == mark
}

func (p *parser) isName(name string) bool {
	t := p.peek()
	return t.kind == nameToken && t.text == name
}

func (p *parser) accept(mark string) bool {
	if p.is(mark) {
		p.at++
		return true
	}
	return false
}

func (p *parser) acceptName(name string) bool {
	if p.isName(name) {
		p.at++
		return true
	}
	return false
}

func (p *parser) expect(mark string) error {
	if !p.accept(mark) {
		return p.unexpected("'" + mark + "'")
	}
	return nil
}

func (p *parser) unexpected(wanted string) error {
	t := p.peek()
	switch {
	case t.kind == endToken:
		return malformed(t.at, "the query ends where %s is expected", wanted)
	case t.kind == valueToken:
		return malformed(t.at, "a value of the type %s stands where %s is expected", t.typ, wanted)
	}
	return malformed(t.at, "'%.64s' stands where %s is expected", t.text, wanted)
}

// deeper is called at the start of everything that can hold itself.
func (p *parser) deeper() error {
	if p.depth++; p.depth > maxDepth {
		return malformed(p.peek().at, "the query is nested more than %d levels", maxDepth)
	}
	return nil
}

func (p *parser) make(n node) (*node, error) {
	if p.nodes++; p.nodes > maxNodes {
		return nil, malformed(n.at, "the query has more than %d parts", maxNodes)
	}
	return &n, nil
}

// name reads a name, which can be quoted as ['a name'].
func (p *parser) name(wanted string) (string, int, error) {
	t := p.peek()
	if t.kind == nameToken && t.text[0] != '$' && !strings.HasSuffix(t.text, "~") && t.text != "datetime()" {
		p.at++
		return t.text, t.at, short(t.at, t.text)
	}
	if text, ok := p.quoted(); ok {
		return text, t.at, short(t.at, text)
	}
	return "", t.at, p.unexpected(wanted)
}

// short refuses a name that is longer than Azure allows.
func short(at int, name string) error {
	if utf8.RuneCountInString(name) > maxName {
		return refuse(at, "a name has at most %d characters", maxName)
	}
	return nil
}

func (p *parser) quoted() (string, bool) {
	if p.is("[") && p.at+2 < len(p.tokens) {
		text, end := p.tokens[p.at+1], p.tokens[p.at+2]
		if name, ok := text.value.(string); ok && name != "" && end.kind == markToken && end.text == "]" {
			p.at += 3
			return name, true
		}
	}
	return "", false
}

func (p *parser) let() (binding, error) {
	b := binding{at: p.next().at}
	var err error
	if b.name, _, err = p.name("a name"); err == nil {
		err = p.expect("=")
	}
	if err != nil {
		return b, err
	}
	if t := p.peek(); p.isName("view") || p.is("(") && p.at+1 < len(p.tokens) && (p.tokens[p.at+1].text == ")" || p.at+2 < len(p.tokens) && p.tokens[p.at+1].kind == nameToken && p.tokens[p.at+2].text == ":") {
		return b, refuse(t.at, "functions and views of a let statement are not supported by the simulator")
	}
	if b.value, err = p.pipeline(); err == nil && !p.accept(";") {
		err = p.unexpected("';'")
	}
	return b, err
}

// pipeline reads a source and its operators. A source without operators can
// also be a value; the names decide that later.
func (p *parser) pipeline() (pipeline, error) {
	var out pipeline
	if err := p.deeper(); err != nil {
		return out, err
	}
	defer func() { p.depth-- }()
	var err error
	if out.source, err = p.source(); err != nil {
		return out, err
	}
	out.steps, err = p.steps()
	return out, err
}

func (p *parser) steps() ([]step, error) {
	var out []step
	for p.accept("|") {
		if n := len(out); n > 0 && out[n-1].name == "render" {
			return nil, malformed(p.peek().at, "render must be the last operator")
		}
		s, err := p.step()
		if err != nil {
			return nil, err
		}
		if p.nodes++; p.nodes > maxNodes {
			return nil, malformed(s.at, "the query has more than %d parts", maxNodes)
		}
		out = append(out, s)
	}
	return out, nil
}

func (p *parser) follows(kind tokenKind, texts ...string) bool {
	t := p.tokens[min(p.at+1, len(p.tokens)-1)]
	return t.kind == kind && (len(texts) == 0 || slices.Contains(texts, t.text))
}

func (p *parser) source() (source, error) {
	t := p.peek()
	s := source{at: t.at}
	var err error
	switch {
	case t.kind == nameToken && t.text == "print" && !p.follows(markToken, "|", ")", ";", "="):
		p.at++
		s.name = "print"
		s.columns, err = p.columns()
	case t.kind == nameToken && t.text == "range" && p.follows(nameToken):
		p.at++
		s.name = "range"
		if s.column, _, err = p.name("the name of the column"); err != nil {
			return s, err
		}
		for _, word := range []string{"from", "to", "step"} {
			if !p.acceptName(word) {
				return s, p.unexpected("'" + word + "'")
			}
			n, err := p.expression()
			if err != nil {
				return s, err
			}
			s.columns = append(s.columns, named{at: n.at, node: n})
		}
	case t.kind == nameToken && t.text == "union" && !p.follows(markToken, "|", ";", "="):
		p.at++
		s, err = p.union(t.at)
	case t.kind == nameToken && t.text == "datatable" && p.follows(markToken, "("):
		p.at++
		s.name = "datatable"
		s.schema, s.node, err = p.datatable()
	case t.kind == nameToken && (t.text == "search" || t.text == "find") && !p.follows(markToken, "|", ")", ";"):
		err = refuse(t.at, "the operator '%s' is not supported by the simulator; name the table", t.text)
	default:
		s.node, err = p.expression()
	}
	return s, err
}

// union reads its options and its tables.
func (p *parser) union(at int) (source, error) {
	s := source{at: at, name: "union", options: map[string]string{}}
	for p.follows(markToken, "=") && p.peek().kind == nameToken {
		t := p.next()
		p.at++
		value, _, err := p.name("the value of the option")
		if err != nil {
			return s, err
		}
		if t.text != "kind" && t.text != "withsource" || s.options[t.text] != "" || t.text == "kind" && value != "outer" && value != "inner" {
			return s, refuse(t.at, "the option %.64s=%.64s of union is not supported by the simulator", t.text, value)
		}
		s.options[t.text] = value
	}
	for {
		input, err := p.input()
		if err != nil {
			return s, err
		}
		if s.inputs = append(s.inputs, input); !p.accept(",") {
			return s, nil
		}
	}
}

// input reads a table of union or join: a name, or a query in parentheses.
func (p *parser) input() (pipeline, error) {
	var out pipeline
	if p.accept("(") {
		out, err := p.pipeline()
		if err == nil {
			err = p.expect(")")
		}
		return out, err
	}
	t := p.peek()
	name, _, err := p.name("a table")
	if err == nil && p.is("*") {
		err = refuse(t.at, "'*' in the name of a table is not supported by the simulator; name the tables")
	}
	out.source = source{at: t.at, node: &node{kind: nameNode, at: t.at, name: name}}
	return out, err
}

// datatable reads the schema and the values, which are the arguments of the
// node.
func (p *parser) datatable() ([]Column, *node, error) {
	if err := p.expect("("); err != nil {
		return nil, nil, err
	}
	var schema []Column
	for {
		name, _, err := p.name("the name of a column")
		if err == nil {
			err = p.expect(":")
		}
		if err != nil {
			return nil, nil, err
		}
		t := p.next()
		typ, ok := TypeOf(t.text)
		if !ok || t.kind != nameToken {
			return nil, nil, malformed(t.at, "a type is expected, such as string or long")
		}
		if schema = append(schema, Column{Name: name, Type: typ}); !p.accept(",") {
			break
		}
	}
	if err := p.expect(")"); err != nil {
		return nil, nil, err
	}
	values, err := p.make(node{kind: listNode, at: p.peek().at})
	if err == nil {
		err = p.expect("[")
	}
	for err == nil && !p.is("]") {
		var value *node
		if value, err = p.expression(); err == nil {
			values.args = append(values.args, value)
			if !p.accept(",") {
				break
			}
		}
	}
	if err == nil {
		err = p.expect("]")
	}
	return schema, values, err
}

// refused are the operators of the language that the simulator names when it
// refuses them. Every other word is no operator.
var refused = strings.Fields(`as assert-schema consume evaluate externaldata facet find fork getschema graph graph-match graph-mark-components
 graph-to-table invoke lookup macro-expand make-graph make-series mv-apply mv-expand parse parse-kv parse-where partition project-by-names
 project-reorder reduce sample sample-distinct scan search serialize top-hitters top-nested`)

func (p *parser) step() (step, error) {
	t := p.peek()
	if t.kind != nameToken {
		return step{}, p.unexpected("an operator")
	}
	p.at++
	end := t.end
	// "project-away" is three tokens without a space.
	for p.is("-") && p.peek().at == end && p.follows(nameToken) && p.tokens[p.at+1].at == p.peek().end {
		p.at++
		word := p.next()
		t.text, end = t.text+"-"+word.text, word.end
	}
	s := step{at: t.at, name: t.text}
	var err error
	switch s.name {
	case "where", "filter":
		s.name = "where"
		s.node, err = p.expression()
	case "project", "extend":
		s.columns, err = p.columns()
	case "distinct":
		if p.is("*") {
			p.at++
			break
		}
		s.columns, err = p.columns()
	case "project-away", "project-keep":
		s.names, err = p.patterns()
	case "project-rename":
		s.columns, err = p.columns()
		for _, c := range s.columns {
			if err == nil && (c.name == "" || c.node.kind != nameNode) {
				err = malformed(c.at, "project-rename needs NewName = OldName")
			}
		}
	case "summarize":
		if !p.isName("by") {
			s.columns, err = p.columns()
		}
		if err == nil && p.acceptName("by") {
			s.by, err = p.columns()
		}
	case "order", "sort":
		s.name = "sort"
		if !p.acceptName("by") {
			return s, p.unexpected("'by'")
		}
		s.columns, err = p.ordered(false)
	case "top":
		if s.node, err = p.expression(); err != nil {
			return s, err
		}
		if !p.acceptName("by") {
			return s, p.unexpected("'by'")
		}
		s.columns, err = p.ordered(true)
	case "take", "limit":
		s.name = "take"
		s.node, err = p.expression()
	case "count":
	case "join":
		err = p.join(&s)
	case "union":
		s.source, err = p.union(t.at)
	case "render":
		// The chart is a hint for the client. The rows are the same without it.
		if _, _, err = p.name("the kind of a chart"); err == nil && p.acceptName("with") {
			err = p.expect("(")
			for err == nil && !p.is(")") && p.peek().kind != endToken {
				p.at++
			}
			if err == nil {
				err = p.expect(")")
			}
		}
	default:
		if slices.Contains(refused, s.name) {
			return s, refuse(t.at, "the operator '%s' is not supported by the simulator", s.name)
		}
		return s, malformed(t.at, "'%.64s' is no operator", s.name)
	}
	return s, err
}

// columns reads expressions that can have a name.
func (p *parser) columns() ([]named, error) {
	var out []named
	for {
		c := named{at: p.peek().at}
		start := p.at
		if p.is("(") && p.follows(nameToken) && p.at+2 < len(p.tokens) && p.tokens[p.at+2].text == "," && p.tokens[p.at+2].kind == markToken {
			return nil, refuse(c.at, "a list of names before '=' is not supported by the simulator; use one name")
		}
		if name, _, err := p.name("an expression"); err == nil && p.accept("=") {
			c.name = name
		} else {
			p.at = start
		}
		var err error
		if c.node, err = p.expression(); err != nil {
			return nil, err
		}
		if c.name == "" && p.is("=") && c.node.kind == memberNode && c.node.args[0].name == "hint" {
			return nil, refuse(c.at, "hints are not supported by the simulator")
		}
		if out = append(out, c); !p.accept(",") {
			return out, nil
		}
	}
}

// ordered reads the expressions of sort, or the one of top.
func (p *parser) ordered(one bool) ([]named, error) {
	var out []named
	for {
		c := named{at: p.peek().at}
		var err error
		if c.node, err = p.expression(); err != nil {
			return nil, err
		}
		if c.ascending = p.acceptName("asc"); !c.ascending {
			p.acceptName("desc")
		}
		c.nullsFirst = c.ascending
		if p.acceptName("nulls") {
			if c.nullsFirst = p.acceptName("first"); !c.nullsFirst && !p.acceptName("last") {
				return nil, p.unexpected("'first' or 'last'")
			}
		}
		if out = append(out, c); one || !p.accept(",") {
			return out, nil
		}
	}
}

// patterns reads names with "*", whose parts are tokens without spaces.
func (p *parser) patterns() ([]pattern, error) {
	var out []pattern
	for {
		first := p.peek()
		n := pattern{at: first.at}
		if text, ok := p.quoted(); ok {
			n.text = text
		} else {
			for end := first.at; p.peek().at == end && (p.is("*") || p.peek().kind == nameToken); {
				t := p.next()
				if n.text, end = n.text+t.text, t.end; len(n.text) > 4*maxName {
					break
				}
			}
		}
		if err := short(n.at, n.text); err != nil {
			return nil, err
		}
		if n.text == "" {
			return nil, p.unexpected("the name of a column")
		}
		if out = append(out, n); !p.accept(",") {
			return out, nil
		}
	}
}

func (p *parser) join(s *step) error {
	s.kind = "innerunique"
	for p.peek().kind == nameToken && p.follows(markToken, "=", ".") {
		t := p.next()
		if t.text != "kind" || !p.accept("=") {
			return refuse(t.at, "the option '%.64s' of join is not supported by the simulator", t.text)
		}
		kind := p.next()
		if !slices.Contains(joinKinds, kind.text) {
			return refuse(kind.at, "the join kind '%.64s' is not supported by the simulator; use %s", kind.text, strings.Join(joinKinds, ", "))
		}
		s.kind = kind.text
	}
	right, err := p.input()
	if err != nil {
		return err
	}
	s.right = &right
	if !p.acceptName("on") {
		return p.unexpected("'on'")
	}
	for {
		c := named{at: p.peek().at}
		if c.node, err = p.expression(); err != nil {
			return err
		}
		if s.columns = append(s.columns, c); !p.accept(",") {
			return nil
		}
	}
}

// The operators by their rank. Those of one level stand side by side, and only
// the arithmetic ones can follow each other.
var (
	equality = strings.Fields(`== != <> =~ !~ < <= > >= contains !contains contains_cs !contains_cs has !has has_cs !has_cs
 startswith !startswith startswith_cs !startswith_cs endswith !endswith endswith_cs !endswith_cs
 hasprefix !hasprefix hasprefix_cs !hasprefix_cs hassuffix !hassuffix hassuffix_cs !hassuffix_cs`)
	lists = strings.Fields(`in !in in~ !in~ has_any has_all`)
)

func (p *parser) expression() (*node, error) {
	if err := p.deeper(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	return p.binary([]string{"or"}, func() (*node, error) {
		return p.binary([]string{"and"}, p.comparison)
	})
}

// binary reads operands with operators of one rank between them.
func (p *parser) binary(operators []string, operand func() (*node, error)) (*node, error) {
	left, err := operand()
	for err == nil {
		t := p.peek()
		if t.kind == endToken || t.kind == valueToken || !slices.Contains(operators, t.text) {
			return left, nil
		}
		p.at++
		var right *node
		if right, err = operand(); err == nil {
			left, err = p.make(node{kind: binaryNode, at: t.at, name: t.text, args: []*node{left, right}})
		}
	}
	return nil, err
}

func (p *parser) sum() (*node, error) {
	return p.binary([]string{"+", "-"}, func() (*node, error) {
		return p.binary([]string{"*", "/", "%"}, p.unary)
	})
}

func (p *parser) comparison() (*node, error) {
	left, err := p.sum()
	if err != nil {
		return nil, err
	}
	t := p.peek()
	switch {
	case t.kind != nameToken && t.kind != markToken:
		return left, nil
	case slices.Contains(equality, t.text):
		p.at++
		right, err := p.sum()
		if err != nil {
			return nil, err
		}
		if t.text == "<>" {
			t.text = "!="
		}
		return p.make(node{kind: binaryNode, at: t.at, name: t.text, args: []*node{left, right}})
	case t.text == "matches" && p.follows(nameToken, "regex"):
		p.at += 2
		right, err := p.sum()
		if err != nil {
			return nil, err
		}
		return p.make(node{kind: binaryNode, at: t.at, name: "matches regex", args: []*node{left, right}})
	case slices.Contains(lists, t.text):
		p.at++
		if err := p.expect("("); err != nil {
			return nil, err
		}
		args, err := p.arguments()
		if err != nil {
			return nil, err
		}
		if len(args) == 0 {
			return nil, malformed(t.at, "'%s' needs a value", t.text)
		}
		return p.make(node{kind: listNode, at: t.at, name: t.text, args: append([]*node{left}, args...)})
	case t.text == "between" || t.text == "!between":
		p.at++
		err := p.expect("(")
		var low, high *node
		if err == nil {
			low, err = p.expression()
		}
		if err == nil {
			err = p.expect("..")
		}
		if err == nil {
			high, err = p.expression()
		}
		if err == nil {
			err = p.expect(")")
		}
		if err != nil {
			return nil, err
		}
		return p.make(node{kind: rangeNode, at: t.at, name: t.text, args: []*node{left, low, high}})
	}
	return left, nil
}

// unary reads any number of signs without calling itself.
func (p *parser) unary() (*node, error) {
	at, minus := p.peek().at, false
	signed := false
	for p.is("-") || p.is("+") {
		signed = true
		minus = minus != p.is("-")
		p.at++
	}
	operand, err := p.postfix()
	if err != nil || !minus {
		if err == nil && signed && operand.kind == literalNode && !operand.typ.number() && operand.typ != Timespan {
			err = malformed(at, "a sign must stand before a number or a timespan")
		}
		return operand, err
	}
	return p.make(node{kind: unaryNode, at: at, name: "-", args: []*node{operand}})
}

// postfix reads an operand with its members, such as a.b[0].
func (p *parser) postfix() (*node, error) {
	n, err := p.primary()
	for err == nil {
		t := p.peek()
		switch {
		case p.is("."):
			p.at++
			var name string
			if name, _, err = p.name("the name of a member"); err == nil {
				n, err = p.make(node{kind: memberNode, at: t.at, name: name, args: []*node{n}})
			}
		case p.is("["):
			p.at++
			var index *node
			if index, err = p.expression(); err == nil {
				err = p.expect("]")
			}
			if err == nil {
				n, err = p.make(node{kind: memberNode, at: t.at, args: []*node{n, index}})
			}
		default:
			return n, nil
		}
	}
	return nil, err
}

// arguments reads the arguments up to the bracket at the end. One of them can
// be a query.
func (p *parser) arguments() ([]*node, error) {
	var out []*node
	for !p.is(")") {
		if p.is("*") {
			star, err := p.make(node{kind: starNode, at: p.next().at})
			if err != nil {
				return nil, err
			}
			out = append(out, star)
		} else {
			n, err := p.argument()
			if err != nil {
				return nil, err
			}
			out = append(out, n)
		}
		if !p.accept(",") {
			break
		}
	}
	return out, p.expect(")")
}

// argument reads an expression, or a query when operators follow.
func (p *parser) argument() (*node, error) {
	at := p.peek().at
	q, err := p.pipeline()
	if err != nil {
		return nil, err
	}
	if q.source.name == "" && len(q.steps) == 0 {
		return q.source.node, nil
	}
	return p.make(node{kind: queryNode, at: at, query: &q})
}

func (p *parser) primary() (*node, error) {
	t := p.peek()
	switch {
	case t.kind == valueToken:
		p.at++
		return p.make(node{kind: literalNode, at: t.at, typ: t.typ, value: t.value})
	case p.accept("("):
		n, err := p.argument()
		if err == nil {
			err = p.expect(")")
		}
		return n, err
	case t.kind == nameToken && t.text == "datetime()":
		p.at++
		return p.make(node{kind: callNode, at: t.at, name: "now"})
	case t.kind == nameToken && (t.text == "true" || t.text == "false") && !p.follows(markToken, "("):
		p.at++
		return p.make(node{kind: literalNode, at: t.at, typ: Bool, value: t.text == "true"})
	case t.kind == nameToken && t.text == "dynamic" && p.follows(markToken, "("):
		p.at += 2
		value, err := p.document()
		if err == nil {
			err = p.expect(")")
		}
		if err != nil {
			return nil, err
		}
		return p.make(node{kind: literalNode, at: t.at, typ: Dynamic, value: value})
	case t.kind == nameToken && t.text == "decimal" && p.follows(markToken, "("):
		return nil, refuse(t.at, "the type decimal is not supported by the simulator; use real")
	case t.kind == nameToken && p.follows(markToken, "("):
		p.at += 2
		args, err := p.arguments()
		if err != nil {
			return nil, err
		}
		return p.make(node{kind: callNode, at: t.at, name: t.text, args: args})
	case t.kind == nameToken && (t.text == "$left" || t.text == "$right"):
		p.at++
		return p.make(node{kind: nameNode, at: t.at, name: t.text})
	}
	name, _, err := p.name("an expression")
	if err != nil {
		return nil, err
	}
	return p.make(node{kind: nameNode, at: t.at, name: name})
}

// document reads the value of a dynamic literal, which is JSON with literals of
// the language.
func (p *parser) document() (any, error) {
	if err := p.deeper(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	if p.nodes++; p.nodes > maxNodes {
		return nil, malformed(p.peek().at, "the query has more than %d parts", maxNodes)
	}
	t := p.next()
	switch {
	case t.kind == valueToken:
		return t.value, nil
	case t.kind == nameToken && (t.text == "true" || t.text == "false"):
		return t.text == "true", nil
	case t.kind == nameToken && t.text == "null":
		return nil, nil
	case t.kind == markToken && t.text == "-" && p.peek().typ.number():
		switch v := p.next().value.(type) {
		case int64:
			return -v, nil
		case float64:
			return -v, nil
		}
	case t.kind == markToken && t.text == "[":
		out := []any{}
		for !p.accept("]") {
			if len(out) > 0 {
				if err := p.expect(","); err != nil {
					return nil, err
				}
			}
			item, err := p.document()
			if err != nil {
				return nil, err
			}
			out = append(out, item)
		}
		return out, nil
	case t.kind == markToken && t.text == "{":
		out := map[string]any{}
		for !p.accept("}") {
			if len(out) > 0 {
				if err := p.expect(","); err != nil {
					return nil, err
				}
			}
			key := p.next()
			name, ok := key.value.(string)
			if _, twice := out[name]; !ok || twice {
				return nil, malformed(key.at, "a member of a property bag needs a name of its own in quotes")
			}
			if err := p.expect(":"); err != nil {
				return nil, err
			}
			item, err := p.document()
			if err != nil {
				return nil, err
			}
			out[name] = item
		}
		return out, nil
	}
	return nil, malformed(t.at, "a dynamic literal is expected")
}
