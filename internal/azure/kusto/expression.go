package kusto

import (
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Column is a column of a table.
type Column struct {
	Name string
	Type Type
}

// expression is a scalar expression whose names and types are known.
type expression struct {
	typ   Type
	name  string // for the column of the result, when the query gives none
	fixed bool   // the value does not depend on a row
	eval  func(row []any) (any, error)
}

// scope are the names that an expression can use.
type scope struct {
	columns []Column
	index   map[string]int
	// groups is set for the expressions of summarize, where columns can stand
	// only in the arguments of an aggregate function.
	groups *groups
}

func newScope(columns []Column) *scope {
	s := &scope{columns: columns, index: make(map[string]int, len(columns))}
	for i, c := range columns {
		s.index[c.Name] = i
	}
	return s
}

func constant(typ Type, value any) expression {
	return expression{typ: typ, fixed: true, eval: func([]any) (any, error) { return value, nil }}
}

// null is the value of a type for "nothing".
func null(typ Type) any {
	if typ == String {
		return ""
	}
	return nil
}

// apply calls f with the values of the arguments.
func (c *compiler) apply(typ Type, args []expression, f func(values []any) (any, error)) expression {
	e := expression{typ: typ, fixed: true}
	for _, a := range args {
		e.fixed = e.fixed && a.fixed
	}
	e.eval = func(row []any) (any, error) {
		if err := c.b.spend(16 + 16*len(args)); err != nil {
			return nil, err
		}
		values := make([]any, len(args))
		for i, a := range args {
			var err error
			if values[i], err = a.eval(row); err != nil {
				return nil, err
			}
		}
		return f(values)
	}
	return e
}

// strict calls f unless one of the values is null. Then the result is null.
func (c *compiler) strict(typ Type, args []expression, f func(values []any) (any, error)) expression {
	return c.apply(typ, args, func(values []any) (any, error) {
		for _, v := range values {
			if v == nil {
				return null(typ), nil
			}
		}
		return f(values)
	})
}

// located gives the errors of an expression the place of a function.
func located(at int, e expression) expression {
	eval := e.eval
	e.eval = func(row []any) (any, error) {
		value, err := eval(row)
		if p, ok := err.(problem); ok {
			err = refuse(at, "%s", string(p))
		}
		return value, err
	}
	return e
}

// expression finds the names and the types of an expression. A part that does
// not depend on a row is evaluated here, once.
func (c *compiler) expression(n *node, s *scope) (expression, error) {
	if err := c.b.spend(64); err != nil {
		return expression{}, err
	}
	e, err := c.part(n, s)
	// A name stands for a value that is already known.
	if err != nil || !e.fixed || n.kind == literalNode || n.kind == nameNode {
		return e, err
	}
	var value any
	if err = c.b.during(func() error { value, err = e.eval(nil); return err }); err != nil {
		return e, err
	}
	out := constant(e.typ, value)
	out.name = e.name
	return out, c.b.holdRow([]any{value})
}

func (c *compiler) part(n *node, s *scope) (expression, error) {
	if c.allowed != nil && (n.kind == rangeNode || (n.kind == binaryNode || n.kind == listNode) && notTransforms[strings.TrimPrefix(n.name, "!")]) {
		return expression{}, refuse(n.at, "a transformation cannot use the operator '%s'", n.name)
	}
	if c.allowed != nil && n.kind == literalNode && n.typ == Dynamic {
		return expression{}, refuse(n.at, "a transformation cannot use dynamic(); use parse_json()")
	}
	switch n.kind {
	case literalNode:
		return constant(n.typ, n.value), nil
	case nameNode:
		return c.nameOf(n, s)
	case callNode:
		return c.call(n, s)
	case starNode:
		return expression{}, malformed(n.at, "'*' does not belong here")
	case queryNode:
		return expression{}, refuse(n.at, "a query stands where a value is expected; use toscalar()")
	case listNode:
		return c.membership(n, s)
	case memberNode:
		return c.member(n, s)
	}
	args := make([]expression, len(n.args))
	for i, arg := range n.args {
		var err error
		if args[i], err = c.expression(arg, s); err != nil {
			return expression{}, err
		}
	}
	switch {
	case n.kind == unaryNode && (args[0].typ.number() || args[0].typ == Timespan || args[0].typ == Dynamic):
		return c.arithmetic(n, constant(Long, int64(0)), args[0], true)
	case n.kind == unaryNode:
		return expression{}, refuse(n.at, "'-' does not take the type %s", args[0].typ)
	case n.kind == rangeNode:
		return c.between(n, args)
	}
	a, b := args[0], args[1]
	switch n.name {
	case "and", "or":
		return c.logic(n, a, b)
	case "+", "-", "*", "/", "%":
		return c.arithmetic(n, a, b, false)
	case "==", "!=", "<", "<=", ">", ">=":
		return c.comparison(n, a, b)
	}
	return c.match(n, a, b)
}

func (c *compiler) nameOf(n *node, s *scope) (expression, error) {
	i, ok := s.index[n.name]
	switch {
	case ok && s.groups != nil:
		return expression{}, refuse(n.at, "the column '%.64s' must stand in an aggregate function or after 'by'", n.name)
	case ok:
		return expression{typ: s.columns[i].Type, name: n.name, eval: func(row []any) (any, error) { return row[i], c.b.spend(8) }}, nil
	}
	if l, ok := c.lets[n.name]; ok && l.table == nil {
		e := l.value
		e.name = ""
		return e, nil
	}
	return expression{}, refuse(n.at, "there is no column or value with the name '%.64s' here", n.name)
}

// member reads a member of a dynamic value: a.name, a["name"] or a[1].
func (c *compiler) member(n *node, s *scope) (expression, error) {
	base, err := c.expression(n.args[0], s)
	if err != nil {
		return base, err
	}
	if base.typ != Dynamic {
		return base, refuse(n.at, "only a dynamic value has members, but this is of the type %s", base.typ)
	}
	index := constant(String, n.name)
	if len(n.args) == 2 {
		if index, err = c.expression(n.args[1], s); err != nil {
			return index, err
		}
	}
	if !index.typ.integer() && index.typ != String {
		return base, refuse(n.at, "a member has a name or a number, but this is of the type %s", index.typ)
	}
	e := c.apply(Dynamic, []expression{base, index}, func(v []any) (any, error) {
		switch at := v[1].(type) {
		case string:
			bag, _ := v[0].(map[string]any)
			return bag[at], c.b.spend(len(at))
		case int64:
			list, _ := v[0].([]any)
			if at < 0 {
				at += int64(len(list))
			}
			if at >= 0 && at < int64(len(list)) {
				return list[at], nil
			}
		}
		return nil, nil
	})
	if index.fixed && base.name != "" {
		at, _ := index.eval(nil)
		// A longer name would grow with every member.
		if part := cast(at, String).(string); len(base.name)+len(part) < maxName {
			e.name = base.name + "_" + part
		}
	}
	return e, nil
}

func (c *compiler) logic(n *node, a, b expression) (expression, error) {
	for _, e := range []expression{a, b} {
		if e.typ != Bool {
			return e, refuse(n.at, "'%s' needs values of the type bool, but one is of the type %s", n.name, e.typ)
		}
	}
	// One value decides alone: false for and, true for or.
	decides := n.name == "or"
	return expression{typ: Bool, fixed: a.fixed && b.fixed, eval: func(row []any) (any, error) {
		left, err := a.eval(row)
		if err != nil || left == decides {
			return left, err
		}
		right, err := b.eval(row)
		if err != nil || right == decides {
			return right, err
		}
		if left == nil || right == nil {
			return nil, c.b.spend(8)
		}
		return !decides, c.b.spend(8)
	}}, nil
}

// dynamicAs reads a dynamic value as another type. A text stays a text and is
// no number, but it can hold a time.
func dynamicAs(value any, typ Type) any {
	text, isText := value.(string)
	_, isNumber := number(value)
	switch {
	case typ == String && isText:
		return text
	case typ == Bool:
		if v, ok := value.(bool); ok {
			return v
		}
		return nil
	case typ == Dynamic:
		return value
	case typ == String, typ.number() && !isNumber:
		return nil
	}
	return cast(value, typ)
}

func (c *compiler) asType(e expression, typ Type) expression {
	if e.typ == typ {
		return e
	}
	dynamic := e.typ == Dynamic
	return c.apply(typ, []expression{e}, func(v []any) (any, error) {
		switch {
		case dynamic && typ == String:
			return c.asText(v[0])
		case dynamic:
			return dynamicAs(v[0], typ), nil
		}
		return cast(v[0], typ), nil
	})
}

func (c *compiler) arithmetic(n *node, a, b expression, sign bool) (expression, error) {
	// A dynamic value takes the type of the other one.
	switch {
	case a.typ == Dynamic && b.typ == Dynamic, sign && b.typ == Dynamic:
		return a, refuse(n.at, "'%s' needs a type; use tolong(), toreal(), todatetime() or totimespan() for the dynamic values", n.name)
	case a.typ == Dynamic:
		a = c.asType(a, b.typ)
	case b.typ == Dynamic:
		b = c.asType(b, a.typ)
	}
	overflow := refuse(n.at, "a result of '%s' is outside of the range of its type", n.name)
	span := func(f float64) (any, error) {
		if !(math.Abs(f) < math.MaxInt64) {
			return nil, overflow
		}
		return whole[Span](f), nil
	}
	moment := func(t int64) (any, error) {
		if t < 0 || Time(t) > maxTime {
			return nil, overflow
		}
		return Time(t), nil
	}
	name := n.name
	if sign && b.typ == Timespan {
		a = constant(Timespan, Span(0))
	}
	args := []expression{a, b}
	switch {
	case a.typ.integer() && b.typ.integer():
		return c.strict(Long, args, func(v []any) (any, error) {
			r, ok := integerResult(name, v[0].(int64), v[1].(int64))
			if !ok {
				return nil, overflow
			}
			return r, nil
		}), nil
	case a.typ.number() && b.typ.number():
		return c.strict(Real, args, func(v []any) (any, error) {
			x, _ := number(v[0])
			y, _ := number(v[1])
			return realResult(name, x, y), nil
		}), nil
	case a.typ == Timespan && b.typ == Timespan && name != "*":
		typ := Timespan
		if name == "/" {
			typ = Real
		}
		return c.strict(typ, args, func(v []any) (any, error) {
			x, y := v[0].(Span), v[1].(Span)
			if name == "/" {
				return float64(x) / float64(y), nil
			}
			r, ok := integerResult(name, int64(x), int64(y))
			if !ok {
				return nil, overflow
			}
			if r == nil {
				return nil, nil
			}
			return Span(r.(int64)), nil
		}), nil
	case a.typ == Timespan && b.typ.number() && (name == "*" || name == "/"), a.typ.number() && b.typ == Timespan && name == "*":
		return c.strict(Timespan, args, func(v []any) (any, error) {
			if a.typ != Timespan {
				v[0], v[1] = v[1], v[0]
			}
			if m, ok := v[1].(int64); ok {
				r, ok := integerResult(name, int64(v[0].(Span)), m)
				if !ok {
					return nil, overflow
				}
				if r == nil {
					return nil, nil
				}
				return Span(r.(int64)), nil
			}
			return span(realResult(name, float64(v[0].(Span)), v[1].(float64)))
		}), nil
	case a.typ == Datetime && b.typ == Datetime && name == "-":
		return c.strict(Timespan, args, func(v []any) (any, error) { return Span(v[0].(Time) - v[1].(Time)), nil }), nil
	case a.typ == Datetime && b.typ == Timespan && (name == "+" || name == "-"), a.typ == Timespan && b.typ == Datetime && name == "+":
		return c.strict(Datetime, args, func(v []any) (any, error) {
			if a.typ == Timespan {
				v[0], v[1] = v[1], v[0]
			}
			r, ok := integerResult(name, int64(v[0].(Time)), int64(v[1].(Span)))
			if !ok {
				return nil, overflow
			}
			return moment(r.(int64))
		}), nil
	}
	return a, refuse(n.at, "'%s' does not take the types %s and %s", name, a.typ, b.typ)
}

// integerResult is null for a division by zero, and false for a result of more
// than 64 bits.
func integerResult(operator string, a, b int64) (any, bool) {
	switch operator {
	case "+":
		r := a + b
		return r, (r > a) == (b > 0)
	case "-":
		r := a - b
		return r, (r < a) == (b > 0)
	case "*":
		if a == 0 || b == 0 {
			return int64(0), true
		}
		r := a * b
		return r, r/b == a && !(a == -1 && b == math.MinInt64) && !(b == -1 && a == math.MinInt64)
	}
	switch {
	case b == 0:
		return nil, true
	case b == -1:
		// The one division that can be too large for the type.
		if operator == "%" {
			return int64(0), true
		}
		return -a, a != math.MinInt64
	case operator == "/":
		return a / b, true
	}
	r := a % b
	if r < 0 {
		r += max(b, -b)
	}
	return r, true
}

func realResult(operator string, a, b float64) float64 {
	switch operator {
	case "+":
		return a + b
	case "-":
		return a - b
	case "*":
		return a * b
	case "/":
		return a / b
	}
	r := math.Mod(a, b)
	if r < 0 {
		r += math.Abs(b)
	}
	return r
}

// alike tells whether values of two types can be compared.
func alike(a, b Type) bool { return a == b || a.number() && b.number() }

func (c *compiler) comparison(n *node, a, b expression) (expression, error) {
	equality := n.name == "==" || n.name == "!="
	args := []expression{a, b}
	switch {
	case a.typ == Dynamic && b.typ == Dynamic && equality:
		return c.apply(Bool, args, func(v []any) (any, error) {
			x, err := c.key(nil, v[0])
			if err != nil {
				return nil, err
			}
			y, err := c.key(nil, v[1])
			if err != nil || v[0] == nil && v[1] == nil {
				return nil, err
			}
			return (string(x) == string(y)) == (n.name == "=="), nil
		}), nil
	case a.typ == Dynamic && b.typ != Dynamic:
		args[0] = c.apply(b.typ, args[:1:1], func(v []any) (any, error) { return dynamicAs(v[0], b.typ), nil })
	case b.typ == Dynamic && a.typ != Dynamic:
		args[1] = c.apply(a.typ, args[1:2:2], func(v []any) (any, error) { return dynamicAs(v[0], a.typ), nil })
	case !alike(a.typ, b.typ):
		return a, refuse(n.at, "'%s' does not take the types %s and %s; convert one of them", n.name, a.typ, b.typ)
	}
	typ := args[0].typ
	if !equality && (typ == String || typ == Dynamic || typ == GUID || typ == Bool) {
		return a, refuse(n.at, "'%s' does not take the type %s; strcmp() compares strings", n.name, typ)
	}
	return c.apply(Bool, args, func(v []any) (any, error) {
		return c.compared(n.name, v[0], v[1])
	}), nil
}

// compared compares two values of one type, of which each can be null.
func (c *compiler) compared(operator string, a, b any) (any, error) {
	equality := operator == "==" || operator == "!="
	switch {
	case a == nil && b == nil, !equality && (a == nil || b == nil):
		return nil, nil
	case a == nil || b == nil:
		return operator == "!=", nil
	}
	if x, ok := a.(string); ok {
		if err := c.b.spend(len(x)); err != nil {
			return nil, err
		}
	}
	x, _ := number(a)
	y, _ := number(b)
	if math.IsNaN(x) || math.IsNaN(y) {
		return operator == "!=", nil
	}
	order := compare(a, b)
	switch operator {
	case "==":
		return order == 0, nil
	case "!=":
		return order != 0, nil
	case "<":
		return order < 0, nil
	case "<=":
		return order <= 0, nil
	case ">":
		return order > 0, nil
	}
	return order >= 0, nil
}

func (c *compiler) between(n *node, args []expression) (expression, error) {
	x, low, high := args[0], args[1], args[2]
	if x.typ == Datetime && low.typ == Datetime && high.typ == Timespan {
		var err error
		if high, err = c.arithmetic(&node{at: n.at, name: "+"}, low, high, false); err != nil {
			return high, err
		}
		args[2] = high
	}
	if !alike(x.typ, low.typ) || !alike(x.typ, high.typ) || !x.typ.number() && x.typ != Datetime && x.typ != Timespan {
		return x, refuse(n.at, "'%s' does not take the types %s, %s and %s", n.name, x.typ, low.typ, high.typ)
	}
	inside := n.name == "between"
	return c.strict(Bool, args, func(v []any) (any, error) {
		above, _ := c.compared(">=", v[0], v[1])
		below, err := c.compared("<=", v[0], v[2])
		return (above == true && below == true) == inside, err
	}), nil
}

// fold makes the letters A to Z small. The language ignores the case of other
// letters only after tolower().
func fold(text string) string {
	for i := 0; i < len(text); i++ {
		if text[i] >= 'A' && text[i] <= 'Z' {
			out := []byte(text)
			for ; i < len(out); i++ {
				if out[i] >= 'A' && out[i] <= 'Z' {
					out[i] += 'a' - 'A'
				}
			}
			return string(out)
		}
	}
	return text
}

// asText converts a value for the operators and functions that take a string.
func (c *compiler) asText(value any) (string, error) {
	switch v := value.(type) {
	case string:
		return v, nil
	case []any, map[string]any:
		out, err := c.b.appendValue(nil, v, maxString, 0)
		if err == nil {
			err = c.b.make(len(out))
		}
		return string(out), err
	}
	return cast(value, String).(string), c.b.spend(16)
}

// match is the string operators.
func (c *compiler) match(n *node, a, b expression) (expression, error) {
	for _, e := range []expression{a, b} {
		if e.typ != String && e.typ != Dynamic {
			return e, refuse(n.at, "'%s' takes strings, but one value is of the type %s; use tostring()", n.name, e.typ)
		}
	}
	operator, negated := strings.CutPrefix(n.name, "!")
	if operator == "matches regex" {
		re, err := c.regex(n.at, b)
		return c.apply(Bool, []expression{a}, func(v []any) (any, error) {
			text, err := c.asText(v[0])
			if err == nil {
				err = c.b.spend64(re.cost(text))
			}
			if err != nil {
				return nil, err
			}
			return re.MatchString(text), nil
		}), err
	}
	operator, exact := strings.CutSuffix(operator, "_cs")
	return c.apply(Bool, []expression{a, b}, func(v []any) (any, error) {
		text, err := c.asText(v[0])
		if err != nil {
			return nil, err
		}
		wanted, err := c.asText(v[1])
		if err != nil {
			return nil, err
		}
		if operator == "contains" {
			err = c.b.search(text, wanted)
		} else { // hasTerm counts its search
			err = c.b.spend(len(text) + len(wanted))
		}
		if err != nil {
			return nil, err
		}
		if !exact {
			text, wanted = fold(text), fold(wanted)
		}
		var found bool
		switch operator {
		case "=~", "~":
			found = text == wanted
		case "contains":
			found = strings.Contains(text, wanted)
		case "startswith":
			found = strings.HasPrefix(text, wanted)
		case "endswith":
			found = strings.HasSuffix(text, wanted)
		default:
			found, err = c.hasTerm(text, wanted, operator != "hassuffix", operator != "hasprefix")
		}
		return found != negated, err
	}), nil
}

// hasTerm looks for a text between the ends of terms, which are the longest
// runs of letters and digits.
func (c *compiler) hasTerm(text, wanted string, start, end bool) (bool, error) {
	edge := func(at int) bool {
		before, _ := utf8.DecodeLastRuneInString(text[:at])
		after, _ := utf8.DecodeRuneInString(text[at:])
		return at == 0 || at == len(text) || !wordRune(before) || !wordRune(after)
	}
	if err := c.b.search(text, wanted); err != nil {
		return false, err
	}
	for from := 0; ; {
		i := strings.Index(text[from:], wanted)
		if i < 0 {
			return false, nil
		}
		at := from + i
		if (!start || edge(at)) && (!end || edge(at+len(wanted))) {
			return true, nil
		}
		// The next match can overlap this one.
		if err := c.b.spend(8 + 8*len(wanted)); err != nil {
			return false, err
		}
		from = at + 1
	}
}

func wordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// key writes a value so that two values are equal when their keys are. A whole
// number has the same key as int, long and real.
func (c *compiler) key(out []byte, value any) ([]byte, error) {
	start := len(out)
	switch v := value.(type) {
	case nil:
		out = append(out, 0)
	case string:
		out = append(out, 1)
		out = appendLength(out, len(v))
		out = append(out, v...)
	case ID:
		out = append(append(out, 2), v...)
	case bool:
		if v {
			out = append(out, 3, 1)
		} else {
			out = append(out, 3, 0)
		}
	case Time:
		out = appendLength(append(out, 4), int(v))
	case Span:
		out = appendLength(append(out, 5), int(v))
	case int64:
		out = appendLength(append(out, 6), int(v))
	case float64:
		if n := whole[int64](v); float64(n) == v {
			out = appendLength(append(out, 6), int(n))
			break
		}
		if math.IsNaN(v) {
			v = math.NaN() // there is more than one
		}
		out = appendLength(append(out, 7), int(math.Float64bits(v)))
	default:
		text, err := c.b.appendValue(nil, value, maxString, 0)
		if err != nil {
			return nil, err
		}
		out = append(appendLength(append(out, 8), len(text)), text...)
	}
	return out, c.b.spend(8 + len(out) - start)
}

func appendLength(out []byte, n int) []byte {
	v := uint64(n)
	return append(out, byte(v>>56), byte(v>>48), byte(v>>40), byte(v>>32), byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
}

// membership is the operators in, has_any and has_all with their negations.
func (c *compiler) membership(n *node, s *scope) (expression, error) {
	left, err := c.expression(n.args[0], s)
	if err != nil {
		return left, err
	}
	operator, negated := strings.CutPrefix(n.name, "!")
	terms, ignoreCase := strings.HasPrefix(operator, "has_"), operator != "in"
	if ignoreCase && left.typ != String && left.typ != Dynamic {
		return left, refuse(n.at, "'%s' takes strings, but the value is of the type %s; use tostring()", n.name, left.typ)
	}
	typ := left.typ
	if terms {
		typ = String
	}
	normal := func(value any) any {
		if text, ok := value.(string); ok && ignoreCase {
			return fold(text)
		}
		return value
	}
	// visit calls f with the value, or with every value of a dynamic array.
	var visit func(value any, f func(any) error) error
	visit = func(value any, f func(any) error) error {
		if list, ok := value.([]any); ok {
			for _, item := range list {
				if err := visit(item, f); err != nil {
					return err
				}
			}
			return c.b.spend(8)
		}
		if err := c.b.spend(16); err != nil {
			return err
		}
		return f(normal(dynamicAs(value, typ)))
	}
	// Values that do not depend on the row are found with one look.
	fixed := map[string]bool{}
	var words []string
	keep := func(value any) error {
		key, err := c.key(nil, value)
		if err != nil || fixed[string(key)] || value == nil {
			return err
		}
		fixed[string(key)] = true
		if text, ok := value.(string); ok && terms {
			words = append(words, text)
		}
		return c.b.hold(64 + 2*len(key))
	}
	var open []expression
	for _, arg := range n.args[1:] {
		if table, err := c.tableOf(arg, s); err != nil {
			return left, err
		} else if table != nil {
			if first := table.columns[0].Type; typ != Dynamic && first != Dynamic && !alike(first, typ) {
				return left, refuse(arg.at, "'%s' compares the type %s, but the first column is of the type %s", n.name, typ, first)
			}
			if err := table.run(func(row []any) error { return visit(row[0], keep) }); err != nil {
				return left, err
			}
			continue
		}
		e, err := c.expression(arg, s)
		if err != nil {
			return e, err
		}
		if e.typ != Dynamic && typ != Dynamic && !alike(e.typ, typ) {
			return e, refuse(arg.at, "'%s' compares the type %s, but this value is of the type %s", n.name, typ, e.typ)
		}
		if !e.fixed {
			open = append(open, e)
			continue
		}
		value, err := e.eval(nil)
		if err == nil {
			err = visit(value, keep)
		}
		if err != nil {
			return e, err
		}
	}
	e := expression{typ: Bool, fixed: left.fixed && len(open) == 0}
	e.eval = func(row []any) (any, error) {
		value, err := left.eval(row)
		if err != nil {
			return nil, err
		}
		if terms {
			text, err := c.asText(value)
			if err != nil {
				return nil, err
			}
			found, err := c.hasWords(fold(text), words, open, row, visit, operator == "has_all")
			return found, err
		}
		value = normal(value)
		wanted, err := c.key(nil, value)
		if err != nil {
			return nil, err
		}
		found := value != nil && fixed[string(wanted)]
		for _, item := range open {
			other, err := item.eval(row)
			if err != nil {
				return nil, err
			}
			if err := visit(other, func(item any) error {
				key, err := c.key(nil, item)
				found = found || value != nil && string(key) == string(wanted)
				return err
			}); err != nil {
				return nil, err
			}
		}
		return found != negated, nil
	}
	return e, nil
}

// hasWords looks for one of the words in the text, or for all of them.
func (c *compiler) hasWords(text string, words []string, open []expression, row []any, visit func(any, func(any) error) error, all bool) (bool, error) {
	count, found := 0, 0
	look := func(word any) error {
		wanted, ok := word.(string)
		if !ok || !all && found > 0 {
			return nil
		}
		if err := c.b.spend(16); err != nil {
			return err
		}
		has, err := c.hasTerm(text, wanted, true, true)
		if count++; has {
			found++
		}
		return err
	}
	for _, word := range words {
		if err := look(word); err != nil {
			return false, err
		}
	}
	for _, e := range open {
		value, err := e.eval(row)
		if err == nil {
			err = visit(value, look)
		}
		if err != nil {
			return false, err
		}
	}
	return found > 0 && (!all || found == count), nil
}
