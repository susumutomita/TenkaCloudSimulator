package webpubsub

import (
	"strconv"
	"strings"
)

// A filter selects connections with the documented subset of the OData filter
// language. It is compiled once for a request, with a bounded number of parts,
// and then asked for every connection.
type filter func(*connection) bool

const (
	maxFilter      = 8 << 10
	maxFilterParts = 1000
	maxFilterDepth = 50
)

type kind int

const (
	nullKind kind = iota
	boolKind
	integerKind
	stringKind
	collectionKind
)

var kindNames = [...]string{"null", "bool", "integer", "string", "collection"}

func (k kind) String() string { return kindNames[k] }

// A term has one kind. Its value is nil, a bool, an int64 or a string. That of
// the groups is their number, which is all that a function asks of them.
type term struct {
	kind  kind
	value func(*connection) any
}

type filterParser struct {
	rest  string
	token string // the first character tells the sort; empty at the end
	parts int
	depth int
}

func badFilter(format string, args ...any) error {
	return invalid("The filter is not valid: "+format, args...)
}

// compileFilter reads the text of a filter. An empty text selects everything.
func compileFilter(text string) (filter, error) {
	if text == "" {
		return func(*connection) bool { return true }, nil
	}
	if len(text) > maxFilter {
		return nil, badFilter("it is longer than %d bytes.", maxFilter)
	}
	p := &filterParser{rest: text}
	if err := p.next(); err != nil {
		return nil, err
	}
	t, err := p.either()
	if err == nil && p.token != "" {
		err = badFilter("'%.32s' is not expected there.", p.token)
	}
	if err == nil {
		err = want(t, boolKind)
	}
	if err != nil {
		return nil, err
	}
	return func(c *connection) bool { return t.value(c) == true }, nil
}

func want(t term, k kind) error {
	if t.kind != k {
		return badFilter("a value of the type %s stands where %s is expected.", t.kind, k)
	}
	return nil
}

func wordCharacter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// next reads a token: a word, a number, a string with its first quote and the
// doubled quotes resolved, or one of ( ) and the comma.
func (p *filterParser) next() error {
	if p.parts++; p.parts > maxFilterParts {
		return badFilter("it has more than %d parts.", maxFilterParts)
	}
	p.rest = strings.TrimLeft(p.rest, " \t")
	if p.token = ""; p.rest == "" {
		return nil
	}
	end := 1
	switch c := p.rest[0]; {
	case c == '(' || c == ')' || c == ',':
	case c == '\'':
		var out strings.Builder
		out.WriteByte('\'')
		for rest := p.rest[1:]; ; {
			text, after, closed := strings.Cut(rest, "'")
			if !closed {
				return badFilter("a string has no end.")
			}
			out.WriteString(text)
			if !strings.HasPrefix(after, "'") {
				p.token, p.rest = out.String(), after
				return nil
			}
			out.WriteByte('\'')
			rest = after[1:]
		}
	case wordCharacter(c) || c == '+' || c == '-':
		for end < len(p.rest) && wordCharacter(p.rest[end]) {
			end++
		}
	default:
		return badFilter("the character %q is not part of the language.", []rune(p.rest)[0])
	}
	p.token, p.rest = p.rest[:end], p.rest[end:]
	return nil
}

func (p *filterParser) take(token string) error {
	if p.token != token {
		return badFilter("'%s' is expected before '%.32s'.", token, p.token)
	}
	return p.next()
}

func (p *filterParser) either() (term, error) {
	return p.logical("or", p.both, func(a, b bool) bool { return a || b })
}

func (p *filterParser) both() (term, error) {
	return p.logical("and", p.comparison, func(a, b bool) bool { return a && b })
}

func (p *filterParser) logical(word string, operand func() (term, error), join func(a, b bool) bool) (term, error) {
	left, err := operand()
	for err == nil && p.token == word {
		if err = want(left, boolKind); err != nil {
			break
		}
		if err = p.next(); err != nil {
			break
		}
		var right term
		if right, err = operand(); err != nil {
			break
		}
		if err = want(right, boolKind); err != nil {
			break
		}
		a, b := left.value, right.value
		left = term{boolKind, func(c *connection) any { return join(a(c) == true, b(c) == true) }}
	}
	return left, err
}

func (p *filterParser) comparison() (term, error) {
	left, err := p.unary()
	if err != nil {
		return left, err
	}
	operator := p.token
	switch operator {
	case "eq", "ne", "gt", "ge", "lt", "le":
	case "in":
		return p.contained(left)
	default:
		return left, nil
	}
	if err := p.next(); err != nil {
		return left, err
	}
	right, err := p.unary()
	if err != nil {
		return left, err
	}
	if left.kind == collectionKind || right.kind == collectionKind || left.kind != right.kind && left.kind != nullKind && right.kind != nullKind {
		return left, badFilter("%s and %s cannot be compared.", left.kind, right.kind)
	}
	a, b := left.value, right.value
	switch operator {
	case "eq":
		return term{boolKind, func(c *connection) any { return a(c) == b(c) }}, nil
	case "ne":
		return term{boolKind, func(c *connection) any { return a(c) != b(c) }}, nil
	}
	if left.kind != integerKind && right.kind != integerKind {
		return left, badFilter("the operator %s compares integers.", operator)
	}
	return term{boolKind, func(c *connection) any {
		x, some := a(c).(int64)
		y, other := b(c).(int64)
		return some && other && (operator == "gt" && x > y || operator == "ge" && x >= y || operator == "lt" && x < y || operator == "le" && x <= y)
	}}, nil
}

// contained reads the right side of the operator in: the groups, or a list.
func (p *filterParser) contained(left term) (term, error) {
	if err := p.next(); err != nil {
		return left, err
	}
	var list []term
	if p.token != "(" {
		t, err := p.primary()
		if err != nil {
			return left, err
		}
		list = append(list, t)
	} else {
		for more := true; more; more = p.token == "," {
			if err := p.next(); err != nil {
				return left, err
			}
			t, err := p.primary()
			if err != nil {
				return left, err
			}
			list = append(list, t)
		}
		if err := p.take(")"); err != nil {
			return left, err
		}
	}
	value := left.value
	if len(list) == 1 && list[0].kind == collectionKind {
		if err := want(left, stringKind); err != nil {
			return left, err
		}
		return term{boolKind, func(c *connection) any {
			group, _ := value(c).(string)
			_, member := c.groups[group]
			return member
		}}, nil
	}
	for _, t := range list {
		if t.kind == collectionKind || left.kind == collectionKind || t.kind != left.kind && t.kind != nullKind && left.kind != nullKind {
			return left, badFilter("%s cannot be in a list with %s.", left.kind, t.kind)
		}
	}
	return term{boolKind, func(c *connection) any {
		wanted := value(c)
		for _, t := range list {
			if t.value(c) == wanted {
				return true
			}
		}
		return false
	}}, nil
}

func (p *filterParser) unary() (term, error) {
	if p.token != "not" {
		return p.primary()
	}
	if p.depth++; p.depth > maxFilterDepth {
		return term{}, badFilter("it is nested more than %d deep.", maxFilterDepth)
	}
	defer func() { p.depth-- }()
	if err := p.next(); err != nil {
		return term{}, err
	}
	t, err := p.unary()
	if err == nil {
		err = want(t, boolKind)
	}
	return term{boolKind, func(c *connection) any { return t.value(c) != true }}, err
}

func (p *filterParser) primary() (term, error) {
	token := p.token
	if token == "" {
		return term{}, badFilter("it ends too early.")
	}
	if p.depth++; p.depth > maxFilterDepth {
		return term{}, badFilter("it is nested more than %d deep.", maxFilterDepth)
	}
	defer func() { p.depth-- }()
	if err := p.next(); err != nil {
		return term{}, err
	}
	constant := func(k kind, v any) (term, error) { return term{k, func(*connection) any { return v }}, nil }
	switch c := token[0]; {
	case c == '\'':
		return constant(stringKind, token[1:])
	case c == '(':
		t, err := p.either()
		if err == nil {
			err = p.take(")")
		}
		return t, err
	case c == '+' || c == '-' || c >= '0' && c <= '9':
		n, err := strconv.ParseInt(token, 10, 64)
		if err != nil {
			return term{}, badFilter("'%.32s' is not an integer.", token)
		}
		return constant(integerKind, n)
	}
	if p.token == "(" {
		return p.call(token)
	}
	switch token {
	case "true", "false":
		return constant(boolKind, token == "true")
	case "null":
		return constant(nullKind, nil)
	}
	// The names of the properties are documented as case-insensitive.
	switch strings.ToLower(token) {
	case "userid":
		return term{stringKind, func(c *connection) any { return c.user }}, nil
	case "connectionid":
		return term{stringKind, func(c *connection) any { return c.id }}, nil
	case "groups":
		return term{collectionKind, func(c *connection) any { return int64(len(c.groups)) }}, nil
	}
	return term{}, badFilter("'%.32s' is not known.", token)
}

// functions are the documented functions with the kinds of their arguments.
var functions = map[string]struct {
	result    kind
	arguments []kind
	call      func(s string, rest []any) any
}{
	"tolower":    {stringKind, []kind{stringKind}, func(s string, _ []any) any { return strings.ToLower(s) }},
	"toupper":    {stringKind, []kind{stringKind}, func(s string, _ []any) any { return strings.ToUpper(s) }},
	"trim":       {stringKind, []kind{stringKind}, func(s string, _ []any) any { return strings.TrimSpace(s) }},
	"concat":     {stringKind, []kind{stringKind, stringKind}, func(s string, r []any) any { return s + r[0].(string) }},
	"contains":   {boolKind, []kind{stringKind, stringKind}, func(s string, r []any) any { return strings.Contains(s, r[0].(string)) }},
	"startswith": {boolKind, []kind{stringKind, stringKind}, func(s string, r []any) any { return strings.HasPrefix(s, r[0].(string)) }},
	"endswith":   {boolKind, []kind{stringKind, stringKind}, func(s string, r []any) any { return strings.HasSuffix(s, r[0].(string)) }},
	"length":     {integerKind, []kind{stringKind}, func(s string, _ []any) any { return int64(len([]rune(s))) }},
	"indexof": {integerKind, []kind{stringKind, stringKind}, func(s string, r []any) any {
		before, _, found := strings.Cut(s, r[0].(string))
		if !found {
			return int64(-1)
		}
		return int64(len([]rune(before)))
	}},
	"substring": {stringKind, []kind{stringKind, integerKind, integerKind}, func(s string, r []any) any {
		text := []rune(s)
		size := int64(len(text))
		from := min(max(r[0].(int64), 0), size)
		to := size
		if len(r) == 2 {
			to = from + min(max(r[1].(int64), 0), size-from)
		}
		return string(text[from:to])
	}},
}

// call reads the arguments of a function. A function of null is null.
func (p *filterParser) call(name string) (term, error) {
	f, known := functions[name]
	if !known {
		return term{}, badFilter("the function '%.32s' is not known.", name)
	}
	var arguments []term
	for more := true; more; more = p.token == "," {
		if err := p.next(); err != nil {
			return term{}, err
		}
		t, err := p.primary()
		if err != nil {
			return term{}, err
		}
		arguments = append(arguments, t)
	}
	if err := p.take(")"); err != nil {
		return term{}, err
	}
	if name == "length" && len(arguments) == 1 && arguments[0].kind == collectionKind {
		count := arguments[0].value
		return term{integerKind, func(c *connection) any { return count(c) }}, nil
	}
	required := len(f.arguments)
	if name == "substring" && len(arguments) == 2 {
		required = 2
	}
	if len(arguments) != required {
		return term{}, badFilter("the function %s has %d arguments.", name, required)
	}
	for i, t := range arguments {
		if t.kind != f.arguments[i] && t.kind != nullKind {
			return term{}, badFilter("argument %d of %s must be of the type %s.", i+1, name, f.arguments[i])
		}
	}
	return term{f.result, func(c *connection) any {
		values := make([]any, len(arguments))
		for i, t := range arguments {
			if values[i] = t.value(c); values[i] == nil {
				return nil
			}
		}
		return f.call(values[0].(string), values[1:])
	}}, nil
}
