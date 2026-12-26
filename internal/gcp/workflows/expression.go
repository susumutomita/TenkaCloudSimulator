package workflows

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxExpression = 400 // characters

// node is a part of an expression.
type node struct {
	op      string // an operator, or literal, variable, field, index or call
	literal value
	name    string // of a variable, a field or a called function
	args    []*node

	variable *variable
	function *function
	routine  *routine
}

// dotted returns the name that a chain of fields spells, such as
// http.default_retry, and the variable that it begins with.
func (n *node) dotted() (string, bool) {
	switch n.op {
	case "variable":
		return n.name, true
	case "field":
		left, ok := n.args[0].dotted()
		return left + "." + n.name, ok
	}
	return "", false
}

// each calls visit with n and every node under it.
func (n *node) each(visit func(*node)) {
	visit(n)
	for _, arg := range n.args {
		arg.each(visit)
	}
}

type token struct {
	kind string // name, literal, end, or the operator itself
	text string
	lit  value
}

type parser struct {
	tokens []token
	next   int
}

// parseExpression reads the text between ${ and }.
func parseExpression(text string) (*node, error) {
	// A character has at most four bytes, so this bounds the count below.
	if len(text) > 4*maxExpression || utf8.RuneCountInString(text) > maxExpression {
		return nil, fmt.Errorf("the expression has more than %d characters", maxExpression)
	}
	tokens, err := scan(text)
	if err != nil {
		return nil, err
	}
	p := &parser{tokens: tokens}
	n, err := p.binary(0)
	if err == nil && p.peek().kind != "end" {
		err = fmt.Errorf("unexpected %q in the expression", p.peek().text)
	}
	return n, err
}

var words = map[string]token{
	"true": {kind: "literal", lit: true}, "True": {kind: "literal", lit: true}, "TRUE": {kind: "literal", lit: true},
	"false": {kind: "literal", lit: false}, "False": {kind: "literal", lit: false}, "FALSE": {kind: "literal", lit: false},
	"null": {kind: "literal"}, "Null": {kind: "literal"}, "NULL": {kind: "literal"},
	"and": {kind: "and"}, "AND": {kind: "and"}, "or": {kind: "or"}, "OR": {kind: "or"}, "not": {kind: "not"}, "NOT": {kind: "not"},
	"in": {kind: "in"}, "IN": {kind: "in"},
}

func isLetter(c byte) bool { return c == '_' || c|0x20 >= 'a' && c|0x20 <= 'z' }
func isDigit(c byte) bool  { return c >= '0' && c <= '9' }

func scan(text string) ([]token, error) {
	tokens := []token{}
	for i := 0; i < len(text); {
		c, from := text[i], i
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
			continue
		case isLetter(c):
			for i < len(text) && (isLetter(text[i]) || isDigit(text[i])) {
				i++
			}
			t, known := words[text[from:i]]
			if !known {
				t.kind = "name"
			}
			t.text = text[from:i]
			tokens = append(tokens, t)
		case isDigit(c) || c == '.' && i+1 < len(text) && isDigit(text[i+1]):
			for i < len(text) && (isDigit(text[i]) || text[i] == '.' || text[i]|0x20 == 'e' || (text[i] == '+' || text[i] == '-') && text[i-1]|0x20 == 'e') {
				i++
			}
			n, err := number(text[from:i])
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, token{kind: "literal", text: text[from:i], lit: n})
		case c == '"':
			for i++; i < len(text) && text[i] != '"'; i++ {
				if text[i] == '\\' {
					i++
				}
			}
			if i >= len(text) {
				return nil, fmt.Errorf("a string in the expression has no end")
			}
			i++
			s, err := unquote(text[from+1 : i-1])
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, token{kind: "literal", text: text[from:i], lit: s})
		default:
			i++
			if i < len(text) {
				if two := text[from : i+1]; strings.Contains("== != <= >= //", two) && two[1] != ' ' {
					i++
				}
			}
			op := text[from:i]
			if !strings.Contains(" + - * / // % ( ) [ ] . , < <= > >= == != ", " "+op+" ") {
				r, _ := utf8.DecodeRuneInString(text[from:])
				return nil, fmt.Errorf("unexpected character %q in the expression", r)
			}
			tokens = append(tokens, token{kind: op, text: op})
		}
	}
	return append(tokens, token{kind: "end", text: "end"}), nil
}

func number(text string) (value, error) {
	if !strings.ContainsAny(text, ".eE") {
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%.40s is not an integer of 64 bits", text)
		}
		return n, nil
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return nil, fmt.Errorf("%.40s is not a double", text)
	}
	return f, nil
}

func unquote(text string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] != '\\' {
			b.WriteByte(text[i])
			continue
		}
		i++
		switch text[i] {
		case '"', '\\', '/', '\'':
			b.WriteByte(text[i])
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'u':
			if i+5 > len(text) {
				return "", fmt.Errorf("a string in the expression has an incomplete \\u escape")
			}
			n, err := strconv.ParseUint(text[i+1:i+5], 16, 16)
			if err != nil || n >= 0xD800 && n < 0xE000 {
				return "", fmt.Errorf("a string in the expression has a \\u escape that is not a character")
			}
			b.WriteRune(rune(n))
			i += 4
		default:
			return "", fmt.Errorf("a string in the expression has the unknown escape \\%c", text[i])
		}
	}
	return b.String(), nil
}

func (p *parser) peek() token { return p.tokens[p.next] }

func (p *parser) take(kind string) bool {
	if p.peek().kind != kind {
		return false
	}
	p.next++
	return true
}

func (p *parser) want(kind string) error {
	if !p.take(kind) {
		return fmt.Errorf("expected %q, not %q, in the expression", kind, p.peek().text)
	}
	return nil
}

// levels are the binary operators from the loosest to the tightest.
var levels = []string{" or ", " and ", " < <= > >= == != in ", " + - ", " * / // % "}

func (p *parser) binary(level int) (*node, error) {
	if level == len(levels) {
		return p.unary()
	}
	left, err := p.binary(level + 1)
	for err == nil && strings.Contains(levels[level], " "+p.peek().kind+" ") {
		op := p.peek().kind
		p.next++
		var right *node
		if right, err = p.binary(level + 1); err == nil {
			left = &node{op: op, args: []*node{left, right}}
		}
	}
	return left, err
}

func (p *parser) unary() (*node, error) {
	for _, op := range []string{"not", "-"} {
		if p.take(op) {
			arg, err := p.unary()
			if op == "-" {
				op = "negate"
			}
			return &node{op: op, args: []*node{arg}}, err
		}
	}
	return p.postfix()
}

func (p *parser) postfix() (*node, error) {
	n, err := p.primary()
	for err == nil {
		switch {
		case p.take("."):
			t := p.peek()
			if t.kind != "name" && words[t.text].kind == "" {
				return nil, fmt.Errorf("expected a field after the dot, not %q", t.text)
			}
			p.next++
			n = &node{op: "field", name: t.text, args: []*node{n}}
		case p.take("["):
			var index *node
			if index, err = p.binary(0); err == nil {
				n, err = &node{op: "index", args: []*node{n, index}}, p.want("]")
			}
		case p.peek().kind == "(":
			name, ok := n.dotted()
			if !ok {
				return nil, fmt.Errorf("only a function can be called in an expression")
			}
			p.next++
			n = &node{op: "call", name: name}
			n.args, err = p.until(")")
		default:
			return n, nil
		}
	}
	return nil, err
}

// until reads expressions with commas between them up to the closing token.
func (p *parser) until(closing string) (all []*node, err error) {
	for !p.take(closing) {
		if len(all) > 0 {
			if err := p.want(","); err != nil {
				return nil, err
			}
		}
		n, err := p.binary(0)
		if err != nil {
			return nil, err
		}
		all = append(all, n)
	}
	return all, nil
}

func (p *parser) primary() (*node, error) {
	t := p.peek()
	p.next++
	switch t.kind {
	case "literal":
		return &node{op: "literal", literal: t.lit}, nil
	case "name":
		return &node{op: "variable", name: t.text}, nil
	case "[":
		items, err := p.until("]")
		return &node{op: "list", args: items}, err
	case "(":
		n, err := p.binary(0)
		if err != nil {
			return nil, err
		}
		// A group ends a chain of names, so (a).b is a field and not a function.
		return &node{op: "group", args: []*node{n}}, p.want(")")
	}
	p.next--
	return nil, fmt.Errorf("unexpected %q in the expression", t.text)
}

// evaluate computes n.
func (t *thread) evaluate(n *node) (value, error) {
	if err := t.m.charge(costNode); err != nil {
		return nil, err
	}
	switch n.op {
	case "literal":
		return n.literal, nil
	case "variable":
		return t.read(n.variable)
	case "and", "or":
		return t.logical(n)
	}
	args, err := t.each(len(n.args), func(i int) (value, error) { return t.evaluate(n.args[i]) })
	if err != nil {
		return nil, err
	}
	switch n.op {
	case "group":
		return args[0], nil
	case "list":
		return t.list(args)
	case "field":
		return t.element(args[0], n.name)
	case "index":
		return t.element(args[0], args[1])
	case "call":
		if n.routine != nil {
			return t.invoke(n.routine, args)
		}
		// An optional argument that is not given is null.
		return n.function.run(t, append(args, make([]value, len(n.function.params)-len(args))...))
	case "not":
		b, ok := args[0].(bool)
		if !ok {
			return nil, typeError("The operand of 'not' must be a boolean; got: %s", typeOf(args[0]))
		}
		return !b, nil
	case "negate":
		switch v := args[0].(type) {
		case int64:
			if v == math.MinInt64 {
				return nil, overflow()
			}
			return -v, nil
		case float64:
			return -v, nil
		}
		return nil, typeError("The operand of '-' must be a number; got: %s", typeOf(args[0]))
	case "in":
		return t.contains(args[1], args[0])
	case "==", "!=":
		if err := t.m.charge(min(sizeOf(args[0]), sizeOf(args[1]))); err != nil {
			return nil, err
		}
		equal, ok := same(args[0], args[1])
		if !ok {
			return nil, typeError("Cannot compare %s and %s with '%s'", typeOf(args[0]), typeOf(args[1]), n.op)
		}
		return equal == (n.op == "=="), nil
	case "<", "<=", ">", ">=":
		return ordered(n.op, args[0], args[1])
	case "+":
		return t.add(args[0], args[1])
	}
	return arithmetic(n.op, args[0], args[1])
}

func (t *thread) logical(n *node) (value, error) {
	for _, arg := range n.args {
		v, err := t.evaluate(arg)
		if err != nil {
			return nil, err
		}
		b, ok := v.(bool)
		if !ok {
			return nil, typeError("The operands of '%s' must be booleans; got: %s", n.op, typeOf(v))
		}
		if b == (n.op == "or") {
			return b, nil // The rest cannot change the result.
		}
	}
	return n.op == "and", nil
}

// element reads one element of a list or a map.
func (t *thread) element(from, key value) (value, error) {
	switch from := from.(type) {
	case *object:
		name, ok := key.(string)
		if !ok {
			return nil, typeError("The key of a map must be a string; got: %s", typeOf(key))
		}
		if err := t.m.charge(len(name)); err != nil {
			return nil, err
		}
		v, ok := from.members[name]
		if !ok {
			return nil, keyError("key not found: %.200s", name)
		}
		return v, nil
	case *list:
		i, err := position(key, len(from.items))
		if err != nil {
			return nil, err
		}
		return from.items[i], nil
	}
	return nil, typeError("Only a list or a map has elements; got: %s", typeOf(from))
}

func position(key value, length int) (int, error) {
	i, ok := key.(int64)
	if !ok {
		return 0, typeError("The index of a list must be an integer; got: %s", typeOf(key))
	}
	if i < 0 || i >= int64(length) {
		return 0, indexError("index out of range: %d of %d elements", i, length)
	}
	return int(i), nil
}

func (t *thread) contains(in, v value) (value, error) {
	switch in := in.(type) {
	case *object:
		name, ok := v.(string)
		if !ok {
			return nil, typeError("The key of a map must be a string; got: %s", typeOf(v))
		}
		_, found := in.members[name]
		return found, t.m.charge(len(name))
	case *list:
		if err := t.m.charge(costNode + in.size); err != nil {
			return nil, err
		}
		for _, item := range in.items {
			// A list or a map in the list is never equal, as with ==.
			if equal, ok := same(item, v); ok && equal {
				return true, nil
			}
		}
		return false, nil
	}
	return nil, typeError("The argument of 'in' must be a dict or an array; got: %s", typeOf(in))
}

// same compares two values. ok is false for types that cannot be compared.
func same(a, b value) (equal, ok bool) {
	if a == nil || b == nil {
		return a == nil && b == nil, true
	}
	if x, y, both := doubles(a, b); both {
		if i, ok := a.(int64); ok {
			if j, ok := b.(int64); ok {
				return i == j, true
			}
		}
		return x == y, true
	}
	switch a := a.(type) {
	case string:
		b, ok := b.(string)
		return ok && a == b, ok
	case bool:
		b, ok := b.(bool)
		return ok && a == b, ok
	}
	return false, false
}

func toDouble(v value) (float64, bool) {
	switch v := v.(type) {
	case int64:
		return float64(v), true
	case float64:
		return v, true
	}
	return 0, false
}

func doubles(a, b value) (x, y float64, ok bool) {
	x, first := toDouble(a)
	y, second := toDouble(b)
	return x, y, first && second
}

func ordered(op string, a, b value) (value, error) {
	x, y, ok := doubles(a, b)
	if !ok {
		return nil, typeError("The operands of '%s' must be numbers; got: %s and %s", op, typeOf(a), typeOf(b))
	}
	less, equal := x < y, x == y
	if i, ok := a.(int64); ok {
		if j, ok := b.(int64); ok {
			less, equal = i < j, i == j
		}
	}
	switch op {
	case "<":
		return less, nil
	case "<=":
		return less || equal, nil
	case ">":
		return !less && !equal, nil
	}
	return !less, nil
}

func overflow() error {
	return raiseTagged([]string{"OverflowError", "ArithmeticError"}, "OverflowError: the result does not fit into a number")
}

func finite(f float64) (value, error) {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return nil, overflow()
	}
	return f, nil
}

// text is v as + and string() write it, false for a type that they refuse.
func text(v value) (string, bool) {
	switch v := v.(type) {
	case string:
		return v, true
	case bool:
		return strconv.FormatBool(v), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64), true
	}
	return "", false
}

func (t *thread) add(a, b value) (value, error) {
	_, left := a.(string)
	_, right := b.(string)
	if left || right {
		x, first := text(a)
		y, second := text(b)
		if !first || !second {
			return nil, typeError("Cannot add %s and %s", typeOf(a), typeOf(b))
		}
		if len(x)+len(y) > maxString {
			return nil, memoryError("The string is larger than the limit of %d bytes", maxString)
		}
		return x + y, t.m.charge(len(x) + len(y))
	}
	return arithmetic("+", a, b)
}

func arithmetic(op string, a, b value) (value, error) {
	x, y, ok := doubles(a, b)
	if !ok {
		return nil, typeError("Cannot use '%s' with %s and %s", op, typeOf(a), typeOf(b))
	}
	i, first := a.(int64)
	j, second := b.(int64)
	integers := first && second && op != "/"
	if y == 0 && strings.Contains("//%", op) {
		return nil, raiseTagged([]string{"ZeroDivisionError", "ArithmeticError"}, "ZeroDivisionError: division by zero")
	}
	if !integers {
		switch op {
		case "+":
			return finite(x + y)
		case "-":
			return finite(x - y)
		case "*":
			return finite(x * y)
		case "/":
			return finite(x / y)
		case "//":
			return finite(math.Floor(x / y))
		}
		return finite(math.Mod(x, y))
	}
	switch op {
	case "+":
		if sum := i + j; (sum > i) == (j > 0) {
			return sum, nil
		}
		return nil, overflow()
	case "-":
		if d := i - j; (d < i) == (j > 0) {
			return d, nil
		}
		return nil, overflow()
	case "*":
		if i == 0 || j == 0 {
			return int64(0), nil
		}
		if p := i * j; p/j == i && !(i == -1 && j == math.MinInt64) && !(j == -1 && i == math.MinInt64) {
			return p, nil
		}
		return nil, overflow()
	}
	if j == -1 { // The one quotient that can overflow.
		if i == math.MinInt64 && op == "//" {
			return nil, overflow()
		}
		return map[bool]int64{true: -i, false: 0}[op == "//"], nil
	}
	if op == "%" {
		return i % j, nil
	}
	q := i / j
	if i%j != 0 && (i < 0) != (j < 0) {
		q--
	}
	return q, nil
}

func validName(name string) bool {
	if name == "" || len(name) > 256 || isDigit(name[0]) {
		return false
	}
	return strings.IndexFunc(name, func(r rune) bool { return r > unicode.MaxASCII || !isLetter(byte(r)) && !isDigit(byte(r)) }) < 0
}
