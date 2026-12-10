package catalog

import (
	"cmp"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The rule language of Amazon Fraud Detector as the "Rule language
// reference" page of the user guide documents it: variables, comparison and
// membership operators, basic math, regex_match, null checks, and/or with
// parentheses, the DateTime functions, uppercase/lowercase and comments.
// Anything the page does not show is refused when a rule is written.

type fraudKind int

const (
	fraudBool fraudKind = iota
	fraudInt
	fraudFloat
	fraudString
	fraudDatetime
	fraudNull
)

func (k fraudKind) String() string {
	return [...]string{"Boolean", "Integer", "Float", "String", "DateTime", "null"}[k]
}

func (k fraudKind) numeric() bool { return k == fraudInt || k == fraudFloat }

// fraudValue is one evaluated value. null is true for a DateTime variable
// that received no value and has an empty default.
type fraudValue struct {
	kind fraudKind
	null bool
	b    bool
	i    int64
	f    float64
	s    string
	t    time.Time
}

type fraudNode struct {
	op    string // var, lit, list, and, or, not, neg, cmp, in, arith, call
	name  string // variable, operator or function name
	value fraudValue
	args  []*fraudNode
	kind  fraudKind
	re    *regexp.Regexp
}

// fraudDataKinds maps the official DataType enumeration to a value kind.
var fraudDataKinds = map[string]fraudKind{"STRING": fraudString, "INTEGER": fraudInt, "FLOAT": fraudFloat, "BOOLEAN": fraudBool, "DATETIME": fraudDatetime}

// fraudTime parses the documented form 2019-11-30T13:01:01Z, with optional
// fractional seconds. Offsets other than Z are not UTC notation and are refused.
func fraudTime(text string) (time.Time, bool) {
	if !strings.HasSuffix(text, "Z") {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, text)
	return t.UTC(), err == nil
}

// fraudParseValue converts the string an event or a default carries into the
// variable's data type.
func fraudParseValue(dataType, text string) (fraudValue, bool) {
	switch dataType {
	case "STRING":
		return fraudValue{kind: fraudString, s: text}, true
	case "INTEGER":
		n, err := strconv.ParseInt(text, 10, 64)
		return fraudValue{kind: fraudInt, i: n}, err == nil
	case "FLOAT":
		f, err := strconv.ParseFloat(text, 64)
		return fraudValue{kind: fraudFloat, f: f}, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	case "BOOLEAN":
		switch {
		case strings.EqualFold(text, "true"):
			return fraudValue{kind: fraudBool, b: true}, true
		case strings.EqualFold(text, "false"):
			return fraudValue{kind: fraudBool}, true
		}
	case "DATETIME":
		t, ok := fraudTime(text)
		return fraudValue{kind: fraudDatetime, t: t}, ok
	}
	return fraudValue{}, false
}

type fraudToken struct {
	kind string // var, list, int, float, string, word, op, end
	text string
}

func fraudWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func fraudLex(text string) ([]fraudToken, error) {
	var tokens []fraudToken
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '#':
			for i < len(text) && text[i] != '\n' {
				i++
			}
		case c == '$' || c == '@':
			j := i + 1
			for j < len(text) && fraudWordByte(text[j]) {
				j++
			}
			if j == i+1 {
				return nil, fmt.Errorf("%q at position %d must be followed by a name", string(c), i+1)
			}
			kind := "var"
			if c == '@' {
				kind = "list"
			}
			tokens = append(tokens, fraudToken{kind, text[i+1 : j]})
			i = j
		case c >= '0' && c <= '9':
			j, kind := i, "int"
			for j < len(text) && text[j] >= '0' && text[j] <= '9' {
				j++
			}
			if j+1 < len(text) && text[j] == '.' && text[j+1] >= '0' && text[j+1] <= '9' {
				kind = "float"
				for j++; j < len(text) && text[j] >= '0' && text[j] <= '9'; j++ {
				}
			}
			if j < len(text) && (fraudWordByte(text[j]) || text[j] == '.') {
				return nil, fmt.Errorf("the number at position %d is not a whole number or a decimal such as 100.0", i+1)
			}
			tokens = append(tokens, fraudToken{kind, text[i:j]})
			i = j
		case c == '"':
			var b strings.Builder
			j := i + 1
			for ; j < len(text) && text[j] != '"'; j++ {
				if text[j] == '\\' && j+1 < len(text) {
					// \" is a quotation mark; every other escape stays as written,
					// so a regular expression keeps sequences such as \. and \+.
					if text[j+1] != '"' {
						b.WriteByte('\\')
					}
					j++
				}
				b.WriteByte(text[j])
			}
			if j >= len(text) {
				return nil, fmt.Errorf("the string that starts at position %d is not closed", i+1)
			}
			tokens = append(tokens, fraudToken{"string", b.String()})
			i = j + 1
		case fraudWordByte(c):
			j := i
			for j < len(text) && fraudWordByte(text[j]) {
				j++
			}
			tokens = append(tokens, fraudToken{"word", text[i:j]})
			i = j
		default:
			if i+1 < len(text) {
				if two := text[i : i+2]; two == "==" || two == "!=" || two == ">=" || two == "<=" {
					tokens = append(tokens, fraudToken{"op", two})
					i += 2
					continue
				}
			}
			if !strings.ContainsRune("<>+-*/%!()[],", rune(c)) {
				return nil, fmt.Errorf("unexpected %q at position %d", string(c), i+1)
			}
			tokens = append(tokens, fraudToken{"op", string(c)})
			i++
		}
	}
	return append(tokens, fraudToken{kind: "end"}), nil
}

type fraudParser struct {
	tokens []fraudToken
	at     int
	vars   map[string]string // variable name -> official data type
}

func (p *fraudParser) peek() fraudToken { return p.tokens[p.at] }

func (p *fraudParser) accept(kind, text string) bool {
	if t := p.peek(); t.kind == kind && t.text == text {
		p.at++
		return true
	}
	return false
}

func (p *fraudParser) expect(text string) error {
	if !p.accept("op", text) {
		return fmt.Errorf("expected %q before %s", text, p.describe())
	}
	return nil
}

func (p *fraudParser) describe() string {
	t := p.peek()
	if t.kind == "end" {
		return "the end of the expression"
	}
	return strconv.Quote(t.text)
}

// fraudCompile parses and type-checks a rule expression against the data
// types of the variables of the detector's event type.
func fraudCompile(expression string, vars map[string]string) (*fraudNode, error) {
	tokens, err := fraudLex(expression)
	if err != nil {
		return nil, err
	}
	p := &fraudParser{tokens: tokens, vars: vars}
	node, err := p.or()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != "end" {
		return nil, fmt.Errorf("unexpected %s", p.describe())
	}
	if node.kind != fraudBool {
		return nil, fmt.Errorf("the expression evaluates to %s; a rule expression must evaluate to a Boolean value", node.kind)
	}
	return node, nil
}

func (p *fraudParser) logical(word string, next func() (*fraudNode, error)) (*fraudNode, error) {
	left, err := next()
	if err != nil {
		return nil, err
	}
	for p.accept("word", word) {
		right, err := next()
		if err != nil {
			return nil, err
		}
		if left.kind != fraudBool || right.kind != fraudBool {
			return nil, fmt.Errorf("both sides of %q must be Boolean", word)
		}
		left = &fraudNode{op: word, args: []*fraudNode{left, right}, kind: fraudBool}
	}
	return left, nil
}

func (p *fraudParser) or() (*fraudNode, error)  { return p.logical("or", p.and) }
func (p *fraudParser) and() (*fraudNode, error) { return p.logical("and", p.not) }

func (p *fraudParser) not() (*fraudNode, error) {
	if p.accept("op", "!") {
		operand, err := p.not()
		if err != nil {
			return nil, err
		}
		if operand.kind != fraudBool {
			return nil, fmt.Errorf("\"!\" needs a Boolean operand, not %s", operand.kind)
		}
		return &fraudNode{op: "not", args: []*fraudNode{operand}, kind: fraudBool}, nil
	}
	return p.comparison()
}

var fraudComparisons = map[string]bool{"==": true, "!=": true, ">=": true, "<=": true, ">": true, "<": true}

func (p *fraudParser) comparison() (*fraudNode, error) {
	left, err := p.sum()
	if err != nil {
		return nil, err
	}
	t := p.peek()
	negated := t.kind == "word" && t.text == "not"
	if negated || t.kind == "word" && t.text == "in" {
		p.at++
		if negated && !p.accept("word", "in") {
			return nil, fmt.Errorf("expected \"in\" after \"not\"")
		}
		return p.membership(left, negated)
	}
	if t.kind != "op" || !fraudComparisons[t.text] {
		return left, nil
	}
	p.at++
	right, err := p.sum()
	if err != nil {
		return nil, err
	}
	node := &fraudNode{op: "cmp", name: t.text, args: []*fraudNode{left, right}, kind: fraudBool}
	if t.text != "==" && t.text != "!=" {
		if !left.kind.numeric() || !right.kind.numeric() {
			return nil, fmt.Errorf("%q compares numbers, not %s with %s", t.text, left.kind, right.kind)
		}
		return node, nil
	}
	return node, fraudComparable(node)
}

// fraudComparable checks the operands of == and != and converts a string
// literal compared with a DateTime into that instant.
func fraudComparable(node *fraudNode) error {
	left, right := node.args[0], node.args[1]
	switch {
	case left.kind == fraudNull || right.kind == fraudNull,
		left.kind.numeric() && right.kind.numeric(),
		left.kind == right.kind:
		return nil
	}
	for i, side := range node.args {
		other := node.args[1-i]
		if side.op != "lit" || side.kind != fraudString {
			continue
		}
		switch other.kind {
		case fraudBool:
			// The reference compares Boolean results with "True" and "False".
			if side.value.s != "True" && side.value.s != "False" {
				return fmt.Errorf("a Boolean value is compared with \"True\" or \"False\", not %q", side.value.s)
			}
			node.args[i] = &fraudNode{op: "lit", kind: fraudBool, value: fraudValue{kind: fraudBool, b: side.value.s == "True"}}
			return nil
		case fraudDatetime:
			t, ok := fraudTime(side.value.s)
			if !ok {
				return fmt.Errorf("%q is not an ISO 8601 UTC time such as 2019-11-30T13:01:01Z", side.value.s)
			}
			node.args[i] = &fraudNode{op: "lit", kind: fraudDatetime, value: fraudValue{kind: fraudDatetime, t: t}}
			return nil
		}
	}
	return fmt.Errorf("%q cannot compare %s with %s", node.name, left.kind, right.kind)
}

func (p *fraudParser) membership(left *fraudNode, negated bool) (*fraudNode, error) {
	if t := p.peek(); t.kind == "list" {
		return nil, fmt.Errorf("the list @%s cannot be used: the simulator stores list metadata without entries", t.text)
	}
	if err := p.expect("["); err != nil {
		return nil, err
	}
	node := &fraudNode{op: "in", args: []*fraudNode{left}, kind: fraudBool}
	if negated {
		node.name = "not"
	}
	for {
		item, err := p.sum()
		if err != nil {
			return nil, err
		}
		if item.op != "lit" || item.kind == fraudNull {
			return nil, fmt.Errorf("a list after \"in\" holds numbers or strings")
		}
		if !(left.kind.numeric() && item.kind.numeric()) && !(left.kind == fraudString && item.kind == fraudString) {
			return nil, fmt.Errorf("\"in\" cannot look for %s in a list that holds %s", left.kind, item.kind)
		}
		node.args = append(node.args, item)
		if !p.accept("op", ",") {
			break
		}
	}
	return node, p.expect("]")
}

func (p *fraudParser) binary(operators string, next func() (*fraudNode, error)) (*fraudNode, error) {
	left, err := next()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		if t.kind != "op" || !strings.Contains(operators, t.text) {
			return left, nil
		}
		p.at++
		right, err := next()
		if err != nil {
			return nil, err
		}
		if !left.kind.numeric() || !right.kind.numeric() {
			return nil, fmt.Errorf("%q needs numbers, not %s and %s", t.text, left.kind, right.kind)
		}
		kind := fraudInt
		if left.kind == fraudFloat || right.kind == fraudFloat || t.text == "/" {
			kind = fraudFloat
		}
		left = &fraudNode{op: "arith", name: t.text, args: []*fraudNode{left, right}, kind: kind}
	}
}

func (p *fraudParser) sum() (*fraudNode, error)     { return p.binary("+-", p.product) }
func (p *fraudParser) product() (*fraudNode, error) { return p.binary("*/%", p.unary) }

func (p *fraudParser) unary() (*fraudNode, error) {
	if !p.accept("op", "-") {
		return p.primary()
	}
	operand, err := p.unary()
	if err != nil {
		return nil, err
	}
	if !operand.kind.numeric() {
		return nil, fmt.Errorf("\"-\" needs a number, not %s", operand.kind)
	}
	if operand.op == "lit" {
		// A negative literal stays a literal, so it can be a list element.
		// The smallest Integer has no positive literal and is not written this way.
		v := operand.value
		v.i, v.f = -v.i, -v.f
		return &fraudNode{op: "lit", kind: operand.kind, value: v}, nil
	}
	return &fraudNode{op: "neg", args: []*fraudNode{operand}, kind: operand.kind}, nil
}

func (p *fraudParser) primary() (*fraudNode, error) {
	t := p.peek()
	p.at++
	switch t.kind {
	case "var":
		dataType, ok := p.vars[t.text]
		if !ok {
			return nil, fmt.Errorf("the variable $%s is not a variable of the detector's event type", t.text)
		}
		return &fraudNode{op: "var", name: t.text, kind: fraudDataKinds[dataType]}, nil
	case "list":
		return nil, fmt.Errorf("the list @%s can only follow \"in\"", t.text)
	case "int":
		n, err := strconv.ParseInt(t.text, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("the number %s does not fit a 64-bit Integer", t.text)
		}
		return &fraudNode{op: "lit", kind: fraudInt, value: fraudValue{kind: fraudInt, i: n}}, nil
	case "float":
		f, err := strconv.ParseFloat(t.text, 64)
		if err != nil {
			return nil, fmt.Errorf("the number %s does not fit a Float", t.text)
		}
		return &fraudNode{op: "lit", kind: fraudFloat, value: fraudValue{kind: fraudFloat, f: f}}, nil
	case "string":
		return &fraudNode{op: "lit", kind: fraudString, value: fraudValue{kind: fraudString, s: t.text}}, nil
	case "word":
		if t.text == "null" {
			return &fraudNode{op: "lit", kind: fraudNull, value: fraudValue{kind: fraudNull, null: true}}, nil
		}
		return p.call(t.text)
	case "op":
		if t.text == "(" {
			inner, err := p.or()
			if err != nil {
				return nil, err
			}
			return inner, p.expect(")")
		}
	}
	p.at--
	return nil, fmt.Errorf("expected a value before %s", p.describe())
}

// fraudFunctions lists the documented functions with their parameter and
// result kinds. A DateTime parameter also takes a string literal.
var fraudFunctions = map[string]struct {
	params []fraudKind
	result fraudKind
}{
	"regex_match":          {[]fraudKind{fraudString, fraudString}, fraudBool},
	"uppercase":            {[]fraudKind{fraudString}, fraudString},
	"lowercase":            {[]fraudKind{fraudString}, fraudString},
	"getcurrentdatetime":   {nil, fraudDatetime},
	"isbefore":             {[]fraudKind{fraudDatetime, fraudDatetime}, fraudBool},
	"isafter":              {[]fraudKind{fraudDatetime, fraudDatetime}, fraudBool},
	"getepochmilliseconds": {[]fraudKind{fraudDatetime}, fraudInt},
}

func (p *fraudParser) call(name string) (*fraudNode, error) {
	function, ok := fraudFunctions[name]
	if !ok {
		return nil, fmt.Errorf("%q is not a function or keyword of the rule language", name)
	}
	if err := p.expect("("); err != nil {
		return nil, err
	}
	node := &fraudNode{op: "call", name: name, kind: function.result}
	for !p.accept("op", ")") {
		if len(node.args) > 0 {
			if err := p.expect(","); err != nil {
				return nil, err
			}
		}
		arg, err := p.sum()
		if err != nil {
			return nil, err
		}
		node.args = append(node.args, arg)
	}
	if len(node.args) != len(function.params) {
		return nil, fmt.Errorf("%s takes %d argument(s), not %d", name, len(function.params), len(node.args))
	}
	for i, want := range function.params {
		arg := node.args[i]
		if want == fraudDatetime && arg.op == "lit" && arg.kind == fraudString {
			t, ok := fraudTime(arg.value.s)
			if !ok {
				return nil, fmt.Errorf("%q is not an ISO 8601 UTC time such as 2019-11-30T13:01:01Z", arg.value.s)
			}
			node.args[i] = &fraudNode{op: "lit", kind: fraudDatetime, value: fraudValue{kind: fraudDatetime, t: t}}
			continue
		}
		if arg.kind != want {
			return nil, fmt.Errorf("argument %d of %s must be %s, not %s", i+1, name, want, arg.kind)
		}
	}
	if name == "regex_match" {
		pattern := node.args[0]
		if pattern.op != "lit" {
			return nil, fmt.Errorf("the pattern of regex_match must be a string literal")
		}
		// The reference describes a match of the entire string.
		re, err := regexp.Compile(`^(?:` + pattern.value.s + `)$`)
		if err != nil {
			return nil, fmt.Errorf("the pattern of regex_match is not a valid RE2 regular expression: %s", pattern.value.s)
		}
		node.re = re
	}
	return node, nil
}

// fraudEnv carries what one evaluation reads: the values of the event's
// variables and the engine clock.
type fraudEnv struct {
	values map[string]fraudValue
	now    time.Time
}

func (n *fraudNode) eval(env *fraudEnv) (fraudValue, error) {
	switch n.op {
	case "lit":
		return n.value, nil
	case "var":
		return env.values[n.name], nil
	case "and", "or":
		left, err := n.args[0].eval(env)
		if err != nil || left.b == (n.op == "or") {
			// An or stops at the first true value and an and at the first false one.
			return left, err
		}
		return n.args[1].eval(env)
	}
	args := make([]fraudValue, len(n.args))
	for i, arg := range n.args {
		value, err := arg.eval(env)
		if err != nil {
			return fraudValue{}, err
		}
		args[i] = value
	}
	if n.op == "cmp" && (n.name == "==" || n.name == "!=") {
		equal := args[0].null == args[1].null
		if equal && !args[0].null {
			equal = fraudCompare(args[0], args[1]) == 0
		}
		return fraudValue{kind: fraudBool, b: equal == (n.name == "==")}, nil
	}
	for i, arg := range args {
		if arg.null {
			return fraudValue{}, fmt.Errorf("the variable $%s has no value: only == and != accept null", n.args[i].name)
		}
	}
	switch n.op {
	case "not":
		return fraudValue{kind: fraudBool, b: !args[0].b}, nil
	case "neg":
		return fraudArithmetic("-", fraudValue{kind: args[0].kind}, args[0])
	case "cmp":
		order := fraudCompare(args[0], args[1])
		result := map[string]bool{">": order > 0, ">=": order >= 0, "<": order < 0, "<=": order <= 0}[n.name]
		return fraudValue{kind: fraudBool, b: result}, nil
	case "in":
		found := false
		for _, item := range args[1:] {
			found = found || fraudCompare(args[0], item) == 0
		}
		return fraudValue{kind: fraudBool, b: found != (n.name == "not")}, nil
	case "arith":
		return fraudArithmetic(n.name, args[0], args[1])
	}
	switch n.name {
	case "regex_match":
		return fraudValue{kind: fraudBool, b: n.re.MatchString(args[1].s)}, nil
	case "uppercase":
		return fraudValue{kind: fraudString, s: strings.ToUpper(args[0].s)}, nil
	case "lowercase":
		return fraudValue{kind: fraudString, s: strings.ToLower(args[0].s)}, nil
	case "isbefore":
		return fraudValue{kind: fraudBool, b: args[0].t.Before(args[1].t)}, nil
	case "isafter":
		return fraudValue{kind: fraudBool, b: args[0].t.After(args[1].t)}, nil
	case "getepochmilliseconds":
		return fraudValue{kind: fraudInt, i: args[0].t.UnixMilli()}, nil
	}
	return fraudValue{kind: fraudDatetime, t: env.now}, nil
}

// fraudCompare orders two values of one family. An Integer is compared with
// a Float exactly, without rounding it to a float64 first.
func fraudCompare(a, b fraudValue) int {
	switch {
	case a.kind == fraudInt && b.kind == fraudInt:
		return cmp.Compare(a.i, b.i)
	case a.kind.numeric():
		return fraudNumber(a).Cmp(fraudNumber(b))
	case a.kind == fraudString:
		return strings.Compare(a.s, b.s)
	case a.kind == fraudDatetime:
		return a.t.Compare(b.t)
	}
	if a.b == b.b {
		return 0
	}
	return 1
}

func fraudNumber(v fraudValue) *big.Float {
	if v.kind == fraudInt {
		return new(big.Float).SetInt64(v.i)
	}
	return big.NewFloat(v.f)
}

// fraudArithmetic refuses a result it cannot represent: an Integer overflow,
// a division by zero or a Float that is not finite.
func fraudArithmetic(op string, a, b fraudValue) (fraudValue, error) {
	if op == "/" || op == "%" {
		if b.kind == fraudInt && b.i == 0 || b.kind == fraudFloat && b.f == 0 {
			return fraudValue{}, fmt.Errorf("division by zero")
		}
	}
	if a.kind == fraudInt && b.kind == fraudInt && op != "/" {
		x, y := big.NewInt(a.i), big.NewInt(b.i)
		switch op {
		case "+":
			x.Add(x, y)
		case "-":
			x.Sub(x, y)
		case "*":
			x.Mul(x, y)
		default:
			x.Rem(x, y)
		}
		if !x.IsInt64() {
			return fraudValue{}, fmt.Errorf("the Integer result of %q does not fit 64 bits", op)
		}
		return fraudValue{kind: fraudInt, i: x.Int64()}, nil
	}
	x, _ := fraudNumber(a).Float64()
	y, _ := fraudNumber(b).Float64()
	var f float64
	switch op {
	case "+":
		f = x + y
	case "-":
		f = x - y
	case "*":
		f = x * y
	case "/":
		f = x / y
	default:
		f = math.Mod(x, y)
	}
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return fraudValue{}, fmt.Errorf("the Float result of %q is not a finite number", op)
	}
	return fraudValue{kind: fraudFloat, f: f}, nil
}
