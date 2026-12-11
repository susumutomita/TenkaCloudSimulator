package catalog

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The openCypher subset that Neptune Analytics ExecuteQuery serves. A query is
// one optional MATCH (with an optional WHERE), then at most one of CREATE, SET
// or [DETACH] DELETE, then an optional RETURN with ORDER BY, SKIP and LIMIT.
// Everything else is refused before the graph is read; see
// docs/aws-neptune.md for the grammar.

// cypherError is a refused query: reason is a modeled ValidationExceptionReason.
type cypherError struct {
	reason, message string
}

func (e *cypherError) Error() string { return e.message }

func cypherMalformed(format string, args ...any) error {
	return &cypherError{reason: "MALFORMED_QUERY", message: fmt.Sprintf(format, args...)}
}

func cypherUnsupported(format string, args ...any) error {
	return &cypherError{reason: "UNSUPPORTED_OPERATION", message: fmt.Sprintf(format, args...)}
}

type cypherTokenKind int

const (
	tokEOF cypherTokenKind = iota
	tokIdent
	tokString
	tokInt
	tokFloat
	tokParam
	tokPunct
)

type cypherToken struct {
	kind   cypherTokenKind
	text   string // identifier name, decoded string, number text, parameter name or punctuation
	quoted bool   // a backtick-quoted identifier, never a keyword
	pos    int    // byte offset of the token in the query
	end    int
}

// cypherKeywords are reserved: an unquoted identifier with one of these names
// is read as the keyword. The second group is openCypher syntax outside the
// subset, refused by name so a caller learns why.
var (
	cypherKeywords = map[string]bool{
		"MATCH": true, "WHERE": true, "RETURN": true, "CREATE": true, "SET": true, "DELETE": true, "DETACH": true,
		"AND": true, "OR": true, "NOT": true, "AS": true, "LIMIT": true, "SKIP": true, "ORDER": true, "BY": true,
		"ASC": true, "DESC": true, "ASCENDING": true, "DESCENDING": true, "TRUE": true, "FALSE": true, "NULL": true,
		"IS": true, "COUNT": true,
	}
	cypherUnsupportedKeywords = map[string]bool{
		"OPTIONAL": true, "MERGE": true, "UNWIND": true, "WITH": true, "CALL": true, "UNION": true, "REMOVE": true,
		"FOREACH": true, "DISTINCT": true, "XOR": true, "IN": true, "STARTS": true, "ENDS": true, "CONTAINS": true,
		"CASE": true, "EXISTS": true, "LOAD": true, "USING": true, "YIELD": true, "EXPLAIN": true, "PROFILE": true,
	}
)

func cypherLex(query string) ([]cypherToken, error) {
	if strings.ContainsRune(query, 0) {
		return nil, cypherMalformed("The query contains a NUL character.")
	}
	var tokens []cypherToken
	i := 0
	for i < len(query) {
		r, size := utf8.DecodeRuneInString(query[i:])
		if r == utf8.RuneError && size == 1 {
			return nil, cypherMalformed("The query is not valid UTF-8.")
		}
		switch {
		case unicode.IsSpace(r):
			i += size
		case r == '/' && strings.HasPrefix(query[i:], "//"):
			end := strings.IndexByte(query[i:], '\n')
			if end < 0 {
				i = len(query)
			} else {
				i += end + 1
			}
		case r == '/' && strings.HasPrefix(query[i:], "/*"):
			end := strings.Index(query[i+2:], "*/")
			if end < 0 {
				return nil, cypherMalformed("A block comment is not closed.")
			}
			i += end + 4
		case r == '_' || unicode.IsLetter(r):
			start := i
			for i < len(query) {
				c, n := utf8.DecodeRuneInString(query[i:])
				if c != '_' && !unicode.IsLetter(c) && !unicode.IsDigit(c) {
					break
				}
				i += n
			}
			tokens = append(tokens, cypherToken{kind: tokIdent, text: query[start:i], pos: start, end: i})
		case r == '`':
			end := strings.IndexByte(query[i+1:], '`')
			if end < 0 {
				return nil, cypherMalformed("A quoted name is not closed.")
			}
			name := query[i+1 : i+1+end]
			if name == "" {
				return nil, cypherMalformed("A quoted name is empty.")
			}
			tokens = append(tokens, cypherToken{kind: tokIdent, text: name, quoted: true, pos: i, end: i + end + 2})
			i += end + 2
		case r == '\'' || r == '"':
			text, next, err := cypherString(query, i)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, cypherToken{kind: tokString, text: text, pos: i, end: next})
			i = next
		case r >= '0' && r <= '9':
			start := i
			for i < len(query) && query[i] >= '0' && query[i] <= '9' {
				i++
			}
			kind := tokInt
			if i+1 < len(query) && query[i] == '.' && query[i+1] >= '0' && query[i+1] <= '9' {
				kind = tokFloat
				i++
				for i < len(query) && query[i] >= '0' && query[i] <= '9' {
					i++
				}
			}
			if i < len(query) && (query[i] == 'e' || query[i] == 'E') {
				j := i + 1
				if j < len(query) && (query[j] == '+' || query[j] == '-') {
					j++
				}
				if j < len(query) && query[j] >= '0' && query[j] <= '9' {
					kind = tokFloat
					for i = j; i < len(query) && query[i] >= '0' && query[i] <= '9'; i++ {
					}
				}
			}
			if i < len(query) && (query[i] == '_' || unicode.IsLetter(rune(query[i]))) {
				return nil, cypherMalformed("Invalid number at offset %d.", start)
			}
			tokens = append(tokens, cypherToken{kind: kind, text: query[start:i], pos: start, end: i})
		case r == '$':
			start := i
			i++
			for i < len(query) {
				c, n := utf8.DecodeRuneInString(query[i:])
				if c != '_' && !unicode.IsLetter(c) && !unicode.IsDigit(c) {
					break
				}
				i += n
			}
			if i == start+1 {
				return nil, cypherMalformed("A parameter needs a name at offset %d.", start)
			}
			tokens = append(tokens, cypherToken{kind: tokParam, text: query[start+1 : i], pos: start, end: i})
		default:
			for _, p := range []string{"<>", "<=", ">=", "->", "<-", "(", ")", "[", "]", "{", "}", ":", ",", ".", "-", ">", "<", "=", "*", ";"} {
				if strings.HasPrefix(query[i:], p) {
					tokens = append(tokens, cypherToken{kind: tokPunct, text: p, pos: i, end: i + len(p)})
					i += len(p)
					goto next
				}
			}
			return nil, cypherUnsupported("The character %q at offset %d is not part of the supported openCypher subset.", r, i)
		next:
		}
	}
	return append(tokens, cypherToken{kind: tokEOF, pos: len(query), end: len(query)}), nil
}

// cypherString reads a quoted string literal with the openCypher escapes.
func cypherString(query string, start int) (string, int, error) {
	quote := query[start]
	var b strings.Builder
	for i := start + 1; i < len(query); {
		c := query[i]
		switch {
		case c == quote:
			return b.String(), i + 1, nil
		case c == '\\':
			if i+1 >= len(query) {
				return "", 0, cypherMalformed("A string literal ends with a backslash.")
			}
			switch e := query[i+1]; e {
			case '\\', '\'', '"':
				b.WriteByte(e)
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'u':
				if i+6 > len(query) {
					return "", 0, cypherMalformed("A \\u escape needs four hexadecimal digits.")
				}
				n, err := strconv.ParseUint(query[i+2:i+6], 16, 16)
				if err != nil || n == 0 || n >= 0xD800 && n <= 0xDFFF {
					return "", 0, cypherMalformed("A \\u escape must name a character other than NUL or a surrogate.")
				}
				b.WriteRune(rune(n))
				i += 6
				continue
			default:
				return "", 0, cypherMalformed("Unknown escape \\%c in a string literal.", e)
			}
			i += 2
		default:
			b.WriteByte(c)
			i++
		}
	}
	return "", 0, cypherMalformed("A string literal is not closed.")
}

// cypherValue is a literal or parameter reference inside a query.
type cypherValue struct {
	param   string
	literal any // nil, string, int64, float64 or bool
}

type cypherNodePattern struct {
	variable string
	labels   []string
	props    []cypherProp
}

type cypherRelPattern struct {
	variable string
	types    []string
	props    []cypherProp
	outgoing bool // (left)-[]->(right) when true, (left)<-[]-(right) otherwise
}

type cypherProp struct {
	key   string
	value cypherValue
}

// cypherPath is one comma-separated pattern: nodes[i] -rels[i]- nodes[i+1].
type cypherPath struct {
	nodes []cypherNodePattern
	rels  []cypherRelPattern
}

// cypherExpr is a WHERE predicate, a projected item or an operand.
type cypherExpr struct {
	op       string // and, or, not, cmp, isnull, notnull, prop, var, value, count
	cmp      string
	args     []*cypherExpr
	variable string
	key      string
	value    cypherValue
	star     bool // count(*)
}

type cypherSet struct {
	variable, key string
	value         cypherValue
}

type cypherItem struct {
	expr *cypherExpr
	name string
}

type cypherSort struct {
	item int
	desc bool
}

type cypherQuery struct {
	match      []cypherPath
	where      *cypherExpr
	create     []cypherPath
	set        []cypherSet
	deleteVars []string
	detach     bool
	returns    []cypherItem
	returnAll  bool
	order      []cypherSort
	skip       int64
	limit      int64
	hasReturn  bool
	parameters map[string]bool
}

// reads, writes and deletes name the IAM data actions the query needs.
func (c *cypherQuery) reads() bool   { return len(c.match) > 0 }
func (c *cypherQuery) writes() bool  { return len(c.create) > 0 || len(c.set) > 0 }
func (c *cypherQuery) deletes() bool { return len(c.deleteVars) > 0 }

type cypherParser struct {
	query  string
	tokens []cypherToken
	at     int
	out    *cypherQuery
}

func parseCypher(query string) (*cypherQuery, error) {
	tokens, err := cypherLex(query)
	if err != nil {
		return nil, err
	}
	p := &cypherParser{query: query, tokens: tokens, out: &cypherQuery{limit: -1, parameters: map[string]bool{}}}
	if err := p.parse(); err != nil {
		return nil, err
	}
	return p.out, nil
}

func (p *cypherParser) peek() cypherToken { return p.tokens[p.at] }

func (p *cypherParser) next() cypherToken {
	t := p.tokens[p.at]
	if t.kind != tokEOF {
		p.at++
	}
	return t
}

// keyword reports whether the current token is the unquoted keyword word.
func (p *cypherParser) keyword(word string) bool {
	t := p.peek()
	return t.kind == tokIdent && !t.quoted && strings.EqualFold(t.text, word)
}

func (p *cypherParser) acceptKeyword(word string) bool {
	if p.keyword(word) {
		p.at++
		return true
	}
	return false
}

func (p *cypherParser) punct(text string) bool {
	t := p.peek()
	return t.kind == tokPunct && t.text == text
}

func (p *cypherParser) accept(text string) bool {
	if p.punct(text) {
		p.at++
		return true
	}
	return false
}

func (p *cypherParser) expect(text string) error {
	if !p.accept(text) {
		return p.unexpected("'" + text + "'")
	}
	return nil
}

func (p *cypherParser) unexpected(want string) error {
	t := p.peek()
	if t.kind == tokIdent && !t.quoted && cypherUnsupportedKeywords[strings.ToUpper(t.text)] {
		return cypherUnsupported("%s is not part of the supported openCypher subset.", strings.ToUpper(t.text))
	}
	if t.kind == tokEOF {
		return cypherMalformed("Expected %s at the end of the query.", want)
	}
	return cypherMalformed("Expected %s at offset %d, found %q.", want, t.pos, p.query[t.pos:t.end])
}

// name reads a variable, label, type or property name.
func (p *cypherParser) name(what string) (string, error) {
	t := p.peek()
	if t.kind != tokIdent || !t.quoted && (cypherKeywords[strings.ToUpper(t.text)] || cypherUnsupportedKeywords[strings.ToUpper(t.text)]) {
		return "", p.unexpected(what)
	}
	p.at++
	return t.text, nil
}

func (p *cypherParser) parse() error {
	q := p.out
	if p.acceptKeyword("MATCH") {
		paths, err := p.patterns(false)
		if err != nil {
			return err
		}
		q.match = paths
		if p.acceptKeyword("WHERE") {
			if q.where, err = p.or(); err != nil {
				return err
			}
		}
	}
	switch {
	case p.acceptKeyword("CREATE"):
		paths, err := p.patterns(true)
		if err != nil {
			return err
		}
		q.create = paths
	case p.acceptKeyword("SET"):
		for {
			variable, err := p.name("a variable")
			if err != nil {
				return err
			}
			if err := p.expect("."); err != nil {
				return err
			}
			key, err := p.name("a property name")
			if err != nil {
				return err
			}
			if err := p.expect("="); err != nil {
				return err
			}
			value, err := p.value()
			if err != nil {
				return err
			}
			q.set = append(q.set, cypherSet{variable: variable, key: key, value: value})
			if !p.accept(",") {
				break
			}
		}
	case p.keyword("DETACH") || p.keyword("DELETE"):
		q.detach = p.acceptKeyword("DETACH")
		if !p.acceptKeyword("DELETE") {
			return p.unexpected("DELETE")
		}
		for {
			variable, err := p.name("a variable")
			if err != nil {
				return err
			}
			q.deleteVars = append(q.deleteVars, variable)
			if !p.accept(",") {
				break
			}
		}
	}
	if p.acceptKeyword("RETURN") {
		if err := p.returns(); err != nil {
			return err
		}
	}
	p.accept(";")
	if p.peek().kind != tokEOF {
		return p.unexpected("the end of the query")
	}
	if !q.hasReturn && len(q.create) == 0 && len(q.set) == 0 && len(q.deleteVars) == 0 {
		if len(q.match) == 0 {
			return cypherMalformed("The query has no clause.")
		}
		return cypherMalformed("A MATCH must be followed by RETURN, CREATE, SET or DELETE.")
	}
	if q.hasReturn && len(q.match) == 0 && len(q.create) == 0 {
		return cypherUnsupported("RETURN needs a MATCH or CREATE clause in the supported subset.")
	}
	return p.bindVariables()
}

func (p *cypherParser) patterns(create bool) ([]cypherPath, error) {
	var paths []cypherPath
	for {
		path, err := p.path(create)
		if err != nil {
			return nil, err
		}
		paths = append(paths, path)
		if !p.accept(",") {
			return paths, nil
		}
	}
}

func (p *cypherParser) path(create bool) (cypherPath, error) {
	var path cypherPath
	if p.peek().kind == tokIdent && !p.peek().quoted && p.tokens[p.at+1].kind == tokPunct && p.tokens[p.at+1].text == "=" {
		return path, cypherUnsupported("Named paths are not part of the supported openCypher subset.")
	}
	node, err := p.node()
	if err != nil {
		return path, err
	}
	path.nodes = append(path.nodes, node)
	for p.punct("-") || p.punct("<-") {
		incoming := p.accept("<-")
		if !incoming {
			p.next()
		}
		if !p.punct("[") {
			return path, cypherUnsupported("Relationship patterns without brackets are not part of the supported openCypher subset; write -[]-> or <-[]-.")
		}
		rel, err := p.rel()
		if err != nil {
			return path, err
		}
		if incoming {
			if err := p.expect("-"); err != nil {
				return path, err
			}
			if p.punct(">") {
				return path, cypherMalformed("A relationship cannot point both ways.")
			}
		} else if !p.accept("->") {
			if p.punct("-") {
				return path, cypherUnsupported("Undirected relationship patterns are not part of the supported openCypher subset; use -> or <-.")
			}
			return path, p.unexpected("'->'")
		}
		rel.outgoing = !incoming
		if create && len(rel.types) != 1 {
			return path, cypherMalformed("A created relationship needs exactly one type.")
		}
		node, err := p.node()
		if err != nil {
			return path, err
		}
		path.rels = append(path.rels, rel)
		path.nodes = append(path.nodes, node)
	}
	return path, nil
}

func (p *cypherParser) node() (cypherNodePattern, error) {
	var n cypherNodePattern
	if err := p.expect("("); err != nil {
		return n, err
	}
	if p.peek().kind == tokIdent {
		name, err := p.name("a variable")
		if err != nil {
			return n, err
		}
		n.variable = name
	}
	for p.accept(":") {
		label, err := p.name("a label")
		if err != nil {
			return n, err
		}
		n.labels = append(n.labels, label)
	}
	if p.punct("{") {
		props, err := p.props()
		if err != nil {
			return n, err
		}
		n.props = props
	}
	return n, p.expect(")")
}

func (p *cypherParser) rel() (cypherRelPattern, error) {
	var r cypherRelPattern
	if err := p.expect("["); err != nil {
		return r, err
	}
	if p.peek().kind == tokIdent {
		name, err := p.name("a variable")
		if err != nil {
			return r, err
		}
		r.variable = name
	}
	if p.accept(":") {
		kind, err := p.name("a relationship type")
		if err != nil {
			return r, err
		}
		r.types = append(r.types, kind)
	}
	if p.punct("*") || p.punct(":") {
		return r, cypherUnsupported("Variable-length and multi-type relationship patterns are not part of the supported openCypher subset.")
	}
	if p.punct("{") {
		props, err := p.props()
		if err != nil {
			return r, err
		}
		r.props = props
	}
	return r, p.expect("]")
}

func (p *cypherParser) props() ([]cypherProp, error) {
	if err := p.expect("{"); err != nil {
		return nil, err
	}
	var props []cypherProp
	seen := map[string]bool{}
	if p.accept("}") {
		return props, nil
	}
	for {
		key, err := p.name("a property name")
		if err != nil {
			return nil, err
		}
		if seen[key] {
			return nil, cypherMalformed("The property %s is given twice in one map.", key)
		}
		seen[key] = true
		if err := p.expect(":"); err != nil {
			return nil, err
		}
		value, err := p.value()
		if err != nil {
			return nil, err
		}
		props = append(props, cypherProp{key: key, value: value})
		if !p.accept(",") {
			break
		}
	}
	return props, p.expect("}")
}

// value reads a literal or a parameter.
func (p *cypherParser) value() (cypherValue, error) {
	negative := p.accept("-")
	t := p.peek()
	switch {
	case t.kind == tokParam && !negative:
		p.at++
		p.out.parameters[t.text] = true
		return cypherValue{param: t.text}, nil
	case t.kind == tokString && !negative:
		p.at++
		return cypherValue{literal: t.text}, nil
	case t.kind == tokInt:
		p.at++
		text := t.text
		if negative {
			text = "-" + text
		}
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return cypherValue{}, cypherMalformed("The integer %s is outside the 64-bit range.", text)
		}
		return cypherValue{literal: n}, nil
	case t.kind == tokFloat:
		p.at++
		f, err := strconv.ParseFloat(t.text, 64)
		if err != nil || math.IsInf(f, 0) {
			return cypherValue{}, cypherMalformed("The number %s is outside the 64-bit floating-point range.", t.text)
		}
		if negative {
			f = -f
		}
		return cypherValue{literal: f}, nil
	case !negative && p.acceptKeyword("TRUE"):
		return cypherValue{literal: true}, nil
	case !negative && p.acceptKeyword("FALSE"):
		return cypherValue{literal: false}, nil
	case !negative && p.acceptKeyword("NULL"):
		return cypherValue{literal: nil}, nil
	case !negative && t.kind == tokPunct && (t.text == "[" || t.text == "{"):
		return cypherValue{}, cypherUnsupported("List and map values are not part of the supported openCypher subset.")
	}
	return cypherValue{}, p.unexpected("a literal or a parameter")
}

func (p *cypherParser) or() (*cypherExpr, error) {
	left, err := p.and()
	if err != nil {
		return nil, err
	}
	for p.acceptKeyword("OR") {
		right, err := p.and()
		if err != nil {
			return nil, err
		}
		left = &cypherExpr{op: "or", args: []*cypherExpr{left, right}}
	}
	return left, nil
}

func (p *cypherParser) and() (*cypherExpr, error) {
	left, err := p.not()
	if err != nil {
		return nil, err
	}
	for p.acceptKeyword("AND") {
		right, err := p.not()
		if err != nil {
			return nil, err
		}
		left = &cypherExpr{op: "and", args: []*cypherExpr{left, right}}
	}
	return left, nil
}

func (p *cypherParser) not() (*cypherExpr, error) {
	if p.acceptKeyword("NOT") {
		inner, err := p.not()
		if err != nil {
			return nil, err
		}
		return &cypherExpr{op: "not", args: []*cypherExpr{inner}}, nil
	}
	if p.accept("(") {
		inner, err := p.or()
		if err != nil {
			return nil, err
		}
		return inner, p.expect(")")
	}
	left, err := p.operand()
	if err != nil {
		return nil, err
	}
	if p.acceptKeyword("IS") {
		op := "isnull"
		if p.acceptKeyword("NOT") {
			op = "notnull"
		}
		if !p.acceptKeyword("NULL") {
			return nil, p.unexpected("NULL")
		}
		return &cypherExpr{op: op, args: []*cypherExpr{left}}, nil
	}
	t := p.peek()
	if t.kind != tokPunct || !strings.Contains(" = <> < <= > >= ", " "+t.text+" ") {
		return nil, p.unexpected("a comparison operator")
	}
	p.at++
	right, err := p.operand()
	if err != nil {
		return nil, err
	}
	return &cypherExpr{op: "cmp", cmp: t.text, args: []*cypherExpr{left, right}}, nil
}

// operand reads variable, variable.property, a literal or a parameter.
func (p *cypherParser) operand() (*cypherExpr, error) {
	t := p.peek()
	if t.kind == tokIdent && (t.quoted || !cypherKeywords[strings.ToUpper(t.text)]) {
		variable, err := p.name("a variable")
		if err != nil {
			return nil, err
		}
		if p.punct("(") {
			return nil, cypherUnsupported("Functions are not part of the supported openCypher subset, except count in RETURN.")
		}
		if !p.accept(".") {
			return &cypherExpr{op: "var", variable: variable}, nil
		}
		key, err := p.name("a property name")
		if err != nil {
			return nil, err
		}
		return &cypherExpr{op: "prop", variable: variable, key: key}, nil
	}
	value, err := p.value()
	if err != nil {
		return nil, err
	}
	return &cypherExpr{op: "value", value: value}, nil
}

func (p *cypherParser) returns() error {
	q := p.out
	q.hasReturn = true
	if p.accept("*") {
		q.returnAll = true
	} else {
		names := map[string]bool{}
		for {
			start := p.peek().pos
			var expr *cypherExpr
			if p.keyword("COUNT") {
				p.at++
				if err := p.expect("("); err != nil {
					return err
				}
				expr = &cypherExpr{op: "count"}
				if p.accept("*") {
					expr.star = true
				} else {
					inner, err := p.operand()
					if err != nil {
						return err
					}
					if inner.op != "var" && inner.op != "prop" {
						return cypherUnsupported("count takes *, a variable or a property in the supported subset.")
					}
					expr.args = []*cypherExpr{inner}
				}
				if err := p.expect(")"); err != nil {
					return err
				}
			} else {
				inner, err := p.operand()
				if err != nil {
					return err
				}
				if inner.op != "var" && inner.op != "prop" {
					return cypherUnsupported("RETURN takes variables, properties and count in the supported subset.")
				}
				expr = inner
			}
			name := strings.TrimSpace(p.query[start:p.tokens[p.at-1].end])
			if p.acceptKeyword("AS") {
				alias, err := p.name("an alias")
				if err != nil {
					return err
				}
				name = alias
			}
			if names[name] {
				return cypherMalformed("The column %s is returned twice.", name)
			}
			names[name] = true
			q.returns = append(q.returns, cypherItem{expr: expr, name: name})
			if !p.accept(",") {
				break
			}
		}
	}
	if p.acceptKeyword("ORDER") {
		if !p.acceptKeyword("BY") {
			return p.unexpected("BY")
		}
		if q.returnAll {
			return cypherUnsupported("ORDER BY with RETURN * is not part of the supported subset; name the columns.")
		}
		for {
			start := p.peek().pos
			expr, err := p.operand()
			if err != nil {
				return err
			}
			text := strings.TrimSpace(p.query[start:p.tokens[p.at-1].end])
			index := -1
			for i, item := range q.returns {
				if item.name == text || item.expr.op == expr.op && item.expr.variable == expr.variable && item.expr.key == expr.key && expr.op != "value" {
					index = i
					break
				}
			}
			if index < 0 {
				return cypherUnsupported("ORDER BY must name a returned column in the supported subset.")
			}
			desc := p.acceptKeyword("DESC") || p.acceptKeyword("DESCENDING")
			if !desc {
				_ = p.acceptKeyword("ASC") || p.acceptKeyword("ASCENDING")
			}
			q.order = append(q.order, cypherSort{item: index, desc: desc})
			if !p.accept(",") {
				break
			}
		}
	}
	if p.acceptKeyword("SKIP") {
		n, err := p.count("SKIP")
		if err != nil {
			return err
		}
		q.skip = n
	}
	if p.acceptKeyword("LIMIT") {
		n, err := p.count("LIMIT")
		if err != nil {
			return err
		}
		q.limit = n
	}
	return nil
}

func (p *cypherParser) count(what string) (int64, error) {
	t := p.peek()
	if t.kind != tokInt {
		return 0, cypherUnsupported("%s takes a non-negative integer literal in the supported subset.", what)
	}
	p.at++
	n, err := strconv.ParseInt(t.text, 10, 64)
	if err != nil {
		return 0, cypherMalformed("%s %s is outside the 64-bit range.", what, t.text)
	}
	return n, nil
}

// cypherBinding records what a variable names: a node or a relationship.
type cypherBinding int

const (
	bindNode cypherBinding = iota + 1
	bindRel
)

// bindVariables checks variable use: each name names one kind, CREATE does not
// redeclare a bound variable with labels or properties, and SET, DELETE,
// WHERE and RETURN only use declared variables.
func (p *cypherParser) bindVariables() error {
	q := p.out
	kinds := map[string]cypherBinding{}
	declare := func(name string, kind cypherBinding) error {
		if name == "" {
			return nil
		}
		if previous, ok := kinds[name]; ok && previous != kind {
			return cypherMalformed("The variable %s names both a node and a relationship.", name)
		}
		kinds[name] = kind
		return nil
	}
	rels := map[string]bool{}
	for _, path := range q.match {
		for _, n := range path.nodes {
			if err := declare(n.variable, bindNode); err != nil {
				return err
			}
		}
		for _, r := range path.rels {
			if r.variable != "" && rels[r.variable] {
				return cypherMalformed("The relationship variable %s is used twice in MATCH.", r.variable)
			}
			rels[r.variable] = r.variable != ""
			if err := declare(r.variable, bindRel); err != nil {
				return err
			}
		}
	}
	matched := map[string]bool{}
	for name := range kinds {
		matched[name] = true
	}
	created := map[string]bool{}
	for _, path := range q.create {
		for _, n := range path.nodes {
			if n.variable != "" && matched[n.variable] && (len(n.labels) > 0 || len(n.props) > 0) {
				return cypherMalformed("The variable %s is already bound; CREATE cannot add labels or properties to it.", n.variable)
			}
			if n.variable != "" && created[n.variable] && (len(n.labels) > 0 || len(n.props) > 0) {
				return cypherMalformed("The variable %s is declared twice in CREATE.", n.variable)
			}
			if err := declare(n.variable, bindNode); err != nil {
				return err
			}
			if n.variable != "" && !matched[n.variable] {
				created[n.variable] = true
			}
		}
		for _, r := range path.rels {
			if r.variable != "" && (matched[r.variable] || created[r.variable]) {
				return cypherMalformed("The relationship variable %s is already bound.", r.variable)
			}
			if err := declare(r.variable, bindRel); err != nil {
				return err
			}
			if r.variable != "" {
				created[r.variable] = true
			}
		}
	}
	use := func(name string) error {
		if _, ok := kinds[name]; !ok {
			return cypherMalformed("The variable %s is not defined.", name)
		}
		return nil
	}
	// walk checks the variables of an expression; WHERE sees only MATCH variables.
	var walk func(e *cypherExpr, scope map[string]bool) error
	walk = func(e *cypherExpr, scope map[string]bool) error {
		if e.op == "var" || e.op == "prop" {
			if scope != nil && !scope[e.variable] {
				return cypherMalformed("The variable %s is not defined.", e.variable)
			}
			if err := use(e.variable); err != nil {
				return err
			}
		}
		for _, arg := range e.args {
			if err := walk(arg, scope); err != nil {
				return err
			}
		}
		return nil
	}
	if q.where != nil {
		if err := walk(q.where, matched); err != nil {
			return err
		}
	}
	for _, s := range q.set {
		if err := use(s.variable); err != nil {
			return err
		}
	}
	for _, name := range q.deleteVars {
		if err := use(name); err != nil {
			return err
		}
	}
	aggregates := 0
	for _, item := range q.returns {
		if err := walk(item.expr, nil); err != nil {
			return err
		}
		if item.expr.op == "count" {
			aggregates++
		}
	}
	if aggregates > 0 && aggregates != len(q.returns) {
		return cypherUnsupported("Grouping is not part of the supported subset: RETURN either only count items or none.")
	}
	if aggregates > 0 && len(q.order) > 0 {
		return cypherUnsupported("ORDER BY with count is not part of the supported subset.")
	}
	return nil
}
