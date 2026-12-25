package catalog

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The query statements and substitution templates of AWS IoT rules, a part of
// https://docs.aws.amazon.com/iot/latest/developerguide/iot-sql-reference.html.
// What is not listed in docs/aws-iot-core.md is refused when a rule is stored.
const (
	// Simulator choices.
	iotSQLBytes       = 8 << 10 // of one statement or template
	iotSQLNodes       = 256     // values and operators in it
	iotSQLDepth       = 32      // nested parentheses, calls and prefix operators
	iotSQLWork        = 1 << 20 // bytes that a rule may read, compare and make for one message
	iotNumberBytes    = 1 << 10 // digits of a number that is computed with
	iotParameterBytes = 2 << 10 // of an action parameter with its templates replaced

	iotSQL2015   = "2015-10-08"
	iotSQL2016   = "2016-03-23"
	iotIntDigits = 34 // documented
)

// iotUndefined is the value of what does not exist, which JSON cannot hold.
// Every other value is what encoding/json decodes with UseNumber.
type iotUndefined struct{}

type iotExpr func(*iotEval) any

type iotStatement struct {
	filter string // of FROM, empty without one
	star   bool   // SELECT *, alone or before items
	value  iotExpr
	items  []iotSelected
	where  iotExpr
}

type iotSelected struct {
	path []string
	expr iotExpr
}

// iotParser reads one token ahead. Its first error ends the input.
type iotParser struct {
	src    string
	pos    int
	kind   byte // 'n'umber, 's'tring, 'i'dentifier, 'o'perator or 0 at the end
	text   string
	v2016  bool
	nodes  int
	depth  int
	failed error
}

var (
	iotToken    = regexp.MustCompile(`^(?:((?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?)|('[^']*'|"[^"]*")|([A-Za-z_][A-Za-z0-9_]*)|(<=|>=|<>|[-+*/%=<>(),.}]))`)
	iotReserved = []string{"SELECT", "FROM", "WHERE", "AS", "AND", "OR", "NOT", "IN", "EXISTS", "CASE", "WHEN", "THEN", "ELSE", "END", "TRUE", "FALSE", "NULL"}
	iotBinding  = map[string]int{"OR": 1, "AND": 2, "=": 4, "<>": 4, "<": 4, "<=": 4, ">": 4, ">=": 4, "+": 5, "-": 5, "*": 6, "/": 6, "%": 6}
)

func iotSQLError(format string, args ...any) error {
	return Failure("SqlParseException", fmt.Sprintf(format, args...))
}

func (p *iotParser) fail(format string, args ...any) {
	if p.failed == nil {
		p.failed = iotSQLError(format, args...)
	}
	p.kind, p.text = 0, ""
}

func (p *iotParser) advance() {
	for p.pos < len(p.src) && strings.IndexByte(" \t\r\n", p.src[p.pos]) >= 0 {
		p.pos++
	}
	p.kind, p.text = 0, ""
	if p.failed != nil || p.pos == len(p.src) {
		return
	}
	match := iotToken.FindStringSubmatch(p.src[p.pos:])
	if match == nil {
		p.fail("The simulator does not support the SQL at byte %d: %.20q.", p.pos, p.src[p.pos:])
		return
	}
	p.pos += len(match[0])
	for i, kind := range []byte("nsio") {
		if match[i+1] != "" {
			p.kind, p.text = kind, match[i+1]
		}
	}
}

// word is the operator or upper-case keyword ahead.
func (p *iotParser) word() string {
	if p.kind == 'o' || p.kind == 'i' {
		return strings.ToUpper(p.text)
	}
	return ""
}

func (p *iotParser) take(word string) bool {
	if p.word() != word {
		return false
	}
	p.advance()
	return p.failed == nil
}

func (p *iotParser) expect(word string) {
	if !p.take(word) {
		p.fail("%s is expected before %q.", word, p.text)
	}
}

func (p *iotParser) name() string {
	name := p.text
	if p.kind != 'i' {
		p.fail("A name is expected before %q.", name)
	}
	p.advance()
	return name
}

// iotParseSQL parses the query statement of a rule.
func iotParseSQL(sql, version string) (*iotStatement, error) {
	p, s := &iotParser{src: sql, v2016: version == iotSQL2016}, &iotStatement{}
	if len(sql) > iotSQLBytes || !utf8.ValidString(sql) {
		return nil, iotSQLError("The simulator supports SQL statements of at most %d bytes of UTF-8.", iotSQLBytes)
	}
	p.advance()
	p.expect("SELECT")
	if ahead := *p; p.take("VALUE") && p.startsValue() {
		s.value = p.expr(1)
	} else {
		*p = ahead // value is an attribute here
		p.list(s)
	}
	if p.take("FROM") {
		if p.kind != 's' {
			p.fail("FROM needs one topic filter in quotes.")
		} else if s.filter = p.text[1 : len(p.text)-1]; iotTopicFilter(s.filter) != nil {
			p.fail("FROM: %s", iotTopicFilter(s.filter).Error())
		}
		p.advance()
	}
	if p.take("WHERE") {
		s.where = p.expr(1)
	}
	if p.kind != 0 {
		p.fail("The simulator does not support the SQL statement at %q.", p.text)
	}
	return s, p.failed
}

func (p *iotParser) list(s *iotStatement) {
	for first := true; first || p.take(","); first = false {
		star, path := p.take("*"), []string(nil)
		expr := func(v *iotEval) any { return v.document }
		if !star {
			expr, path = p.operand(1)
		}
		if p.take("AS") {
			path = []string{p.name()}
			for p.take(".") {
				path = append(path, p.name())
			}
		}
		switch {
		case star && path == nil && first:
			s.star = true
		case path == nil:
			p.fail("The simulator needs AS and a name for every selected expression that is not an attribute.")
		default:
			s.items = append(s.items, iotSelected{path, expr})
		}
	}
}

func (p *iotParser) startsValue() bool {
	return p.kind == 'n' || p.kind == 's' || p.kind == 'i' && !slices.Contains(iotReserved[:6], p.word()) || p.word() == "("
}

func (p *iotParser) expr(least int) iotExpr {
	expr, _ := p.operand(least)
	return expr
}

// operand parses an expression whose operators bind at least that tightly. An
// attribute also returns the name that it has in the result: its last part.
func (p *iotParser) operand(least int) (left iotExpr, attribute []string) {
	if p.depth++; p.depth > iotSQLDepth {
		p.fail("The simulator supports %d nested expressions.", iotSQLDepth)
	}
	defer func() { p.depth-- }()
	switch {
	case p.take("NOT"):
		x := p.expr(3)
		left = func(v *iotEval) any {
			if b, ok := iotTruth(x(v)); ok {
				return !b
			}
			return iotUndefined{}
		}
	case p.take("-"):
		x := p.expr(7)
		left = func(v *iotEval) any { return v.binary("-", json.Number("0"), x(v)) }
	default:
		left, attribute = p.primary()
	}
	for {
		word := p.word()
		power := iotBinding[word]
		if power == 0 || power < least {
			return left, attribute
		}
		p.advance()
		l, r := left, p.expr(power+1)
		left, attribute = func(v *iotEval) any { return v.binary(word, l(v), r(v)) }, nil
		p.count()
	}
}

func (p *iotParser) count() {
	if p.nodes++; p.nodes > iotSQLNodes {
		p.fail("The simulator supports %d values and operators in an expression.", iotSQLNodes)
	}
}

func (p *iotParser) primary() (iotExpr, []string) {
	p.count()
	var expr iotExpr
	var attribute []string
	kind, text, word := p.kind, p.text, p.word()
	switch {
	case kind == 'n':
		p.advance()
		return iotConstant(json.Number(text)), nil
	case kind == 's':
		p.advance()
		return iotConstant(text[1 : len(text)-1]), nil
	case word == "TRUE" || word == "FALSE":
		p.advance()
		return iotConstant(word == "TRUE"), nil
	case word == "NULL":
		p.advance()
		return iotConstant(nil), nil
	case p.take("("):
		expr = p.expr(1)
		p.expect(")")
	case kind == 'i' && !slices.Contains(iotReserved, word):
		if p.advance(); p.take("(") {
			expr = p.call(text)
		} else {
			expr, attribute = func(v *iotEval) any { return iotMember(v.document, text) }, []string{text}
		}
	default:
		p.fail("The simulator does not support the SQL at %q.", text)
		return iotConstant(nil), nil
	}
	for p.take(".") {
		object, name := expr, p.name()
		expr = func(v *iotEval) any { return iotMember(object(v), name) }
		if attribute != nil {
			attribute = []string{name}
		}
		p.count()
	}
	return expr, attribute
}

func iotConstant(value any) iotExpr { return func(*iotEval) any { return value } }

func iotMember(value any, name string) any {
	if object, ok := value.(map[string]any); ok {
		if member, ok := object[name]; ok {
			return member
		}
	}
	return iotUndefined{}
}

// call parses the arguments of a function. A wrong number of them is refused
// here; AWS makes the result Undefined.
func (p *iotParser) call(name string) iotExpr {
	function, known := iotFunctions[strings.ToLower(name)]
	if !known {
		p.fail("The simulator does not support the SQL function %s.", name)
	} else if function.v2016 && !p.v2016 {
		p.fail("The function %s needs awsIotSqlVersion %s.", name, iotSQL2016)
	}
	var args []iotExpr
	for !p.take(")") {
		if p.kind == 0 {
			p.fail("The arguments of %s have no end.", name)
			break
		}
		if len(args) > 0 {
			p.expect(",")
		}
		if function.scheme && len(args) == 0 && p.take("*") {
			args = append(args, func(v *iotEval) any {
				if v.exceeded() != nil {
					return iotUndefined{}
				}
				return string(v.payload)
			})
			continue
		}
		if function.scheme && len(args) == 1 && (p.kind != 's' || p.text[1:len(p.text)-1] != "base64") {
			p.fail("The simulator supports only 'base64' as the encoding scheme of %s.", name)
		}
		args = append(args, p.expr(1))
	}
	if len(args) < function.min || len(args) > function.max {
		p.fail("The function %s has %d to %d arguments.", name, function.min, function.max)
	}
	return func(v *iotEval) any {
		values := make([]any, len(args))
		for i, arg := range args {
			if values[i] = arg(v); !v.charge(values[i]) {
				return iotUndefined{}
			}
		}
		return function.call(v, values)
	}
}

// iotEval is one message while a rule looks at it. The statement and every
// template of the rule share its budget: operators and functions charge what
// they read before they run, so that the time and memory of a message have one
// limit, however many parts the rule has.
type iotEval struct {
	payload  []byte
	document any // the JSON of the payload, or Undefined
	topic    string
	client   string
	account  string
	now      time.Time
	v2016    bool
	used     int // bytes; over iotSQLWork no result counts
}

func iotJSONValue(data []byte) any {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return iotUndefined{}
	}
	if _, err := decoder.Token(); err != io.EOF {
		return iotUndefined{}
	}
	return value
}

// iotJSON encodes a value; Undefined alone is an empty string (documented).
func iotJSON(value any) []byte {
	if value == (any)(iotUndefined{}) {
		return nil
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(value) != nil {
		return nil
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n"))
}

var (
	errIoTSQLWork   = fmt.Errorf("the expressions of the rule read, compare or make more than %d bytes for one message, the simulator's limit", iotSQLWork)
	errIoTParameter = fmt.Errorf("an action parameter with its templates replaced holds at most %d bytes, the simulator's limit", iotParameterBytes)
)

// result evaluates the statement. selected is false when WHERE is not true.
func (s *iotStatement) result(v *iotEval) (payload []byte, selected bool, err error) {
	if s.where != nil {
		if yes, _ := iotTruth(s.where(v)); !yes || v.exceeded() != nil {
			return nil, false, v.exceeded()
		}
	}
	if s.star && len(s.items) == 0 {
		return v.payload, true, nil // also when it is not JSON
	}
	var selection any
	if s.value != nil {
		selection = s.value(v)
	} else {
		out := map[string]any{}
		if s.star && len(v.payload) > 0 {
			object, ok := v.document.(map[string]any)
			if !ok {
				return nil, true, fmt.Errorf("the message is not a JSON object, so nothing can be selected beside *")
			}
			out = maps.Clone(object)
		}
		for _, item := range s.items {
			if value := item.expr(v); value != (any)(iotUndefined{}) {
				v.place(out, item.path, value)
			}
		}
		selection = out
	}
	v.charge(selection)
	if err := v.exceeded(); err != nil {
		return nil, true, err
	}
	if payload = iotJSON(selection); len(payload) > iotMaxPayload {
		return nil, true, fmt.Errorf("the result of the SQL statement holds more than 128 KB, the simulator's limit")
	}
	return payload, true, nil
}

func (v *iotEval) exceeded() error {
	if v.used > iotSQLWork {
		return errIoTSQLWork
	}
	return nil
}

// place sets a member that a dotted alias names. It copies the objects on the
// way, which may belong to the message.
func (v *iotEval) place(object map[string]any, path []string, value any) {
	if len(path) == 1 {
		object[path[0]] = value
		return
	}
	inner, _ := object[path[0]].(map[string]any)
	if !v.room(8 * len(inner)) {
		return
	}
	if inner = maps.Clone(inner); inner == nil {
		inner = map[string]any{}
	}
	object[path[0]] = inner
	v.place(inner, path[1:], value)
}

// iotTemplate replaces every ${expression} of text. Without a message it only
// checks the expressions.
func iotTemplate(text, version string, v *iotEval) (string, error) {
	if len(text) > iotSQLBytes {
		return "", iotSQLError("The simulator supports action parameters of at most %d bytes.", iotSQLBytes)
	}
	out := ""
	for {
		before, rest, found := strings.Cut(text, "${")
		if out += before; len(out) > iotParameterBytes {
			return "", errIoTParameter
		}
		if !found {
			return out, nil
		}
		p := &iotParser{src: rest, v2016: version == iotSQL2016}
		p.advance()
		expr := p.expr(1)
		if p.word() != "}" {
			p.fail("A substitution template is ${expression}; the simulator does not support %q.", p.text)
		}
		if p.failed != nil {
			return "", p.failed
		}
		if v != nil {
			value := expr(v)
			v.charge(value)
			part, _ := v.text(value)
			if err := v.exceeded(); err != nil {
				return "", err
			}
			out += part
		}
		text = rest[p.pos:]
	}
}

// room charges bytes that an evaluation is about to use.
func (v *iotEval) room(n int) bool {
	v.used += n
	return v.used <= iotSQLWork
}

// charge charges a whole value, which can hold the same large part many times.
func (v *iotEval) charge(value any) bool { return v.room(iotSize(value, iotSQLWork-v.used)) }

// iotSize is about the size of the JSON of a value; it stops above limit.
func iotSize(value any, limit int) int {
	size := 4
	switch x := value.(type) {
	case string:
		size += len(x)
	case json.Number:
		size += len(x)
	case []any:
		for i := 0; i < len(x) && size <= limit; i++ {
			size += iotSize(x[i], limit-size)
		}
	case map[string]any:
		for name, member := range x {
			if size += len(name); size > limit {
				break
			}
			size += iotSize(member, limit-size)
		}
	}
	return size
}

// text is the documented conversion to a string, which Null and Undefined
// do not have.
func (v *iotEval) text(value any) (string, bool) {
	switch x := value.(type) {
	case string:
		return x, true
	case json.Number:
		return x.String(), true
	case bool:
		return strconv.FormatBool(x), true
	case []any, map[string]any:
		if v.charge(x) {
			return string(iotJSON(x)), true
		}
	}
	return "", false
}

func iotTruth(value any) (yes, ok bool) {
	switch x := value.(type) {
	case bool:
		return x, true
	case string:
		return strings.EqualFold(x, "true"), strings.EqualFold(x, "true") || strings.EqualFold(x, "false")
	}
	return false, false
}

var iotDecimalText = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?([eE]-?[0-9]+)?$`) // documented

// number converts to an Int, when whole is not nil, or to a Decimal, for which
// the simulator has double precision and not the documented 34 digits.
func (v *iotEval) number(value any) (whole *big.Int, decimal float64, ok bool) {
	text := ""
	switch x := value.(type) {
	case json.Number:
		text = x.String()
	case string:
		if !iotDecimalText.MatchString(x) {
			return nil, 0, false
		}
		text = x
	default:
		return nil, 0, false
	}
	if len(text) > iotNumberBytes {
		return nil, 0, false
	}
	decimal, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return nil, 0, false
	}
	if len(text) <= iotIntDigits+1 && !strings.ContainsAny(text, ".eE") {
		whole, _ = new(big.Int).SetString(text, 10)
	} else if v.v2016 && decimal == math.Trunc(decimal) && math.Abs(decimal) < 1<<53 {
		whole = big.NewInt(int64(decimal)) // 10.0 is an Int in this version (documented)
	}
	return whole, decimal, true
}

func iotInt(n *big.Int) any {
	text := n.String()
	if len(strings.TrimPrefix(text, "-")) > iotIntDigits {
		return iotUndefined{}
	}
	return json.Number(text)
}

func iotDecimal(f float64) any {
	data, err := json.Marshal(f)
	if err != nil { // not a finite number
		return iotUndefined{}
	}
	return json.Number(data)
}

func (v *iotEval) binary(word string, l, r any) any {
	_, noLeft := l.(iotUndefined)
	_, noRight := r.(iotUndefined)
	if noLeft || noRight || !v.charge(l) || !v.charge(r) {
		return iotUndefined{}
	}
	switch word {
	case "AND", "OR":
		a, ok := iotTruth(l)
		b, also := iotTruth(r)
		if !ok || !also {
			return iotUndefined{}
		}
		return word == "AND" && a && b || word == "OR" && (a || b)
	case "=", "<>":
		return v.equal(l, r) == (word == "=")
	case "<", "<=", ">", ">=":
		a, x, ok := v.number(l)
		b, y, also := v.number(r)
		if !ok || !also {
			return iotUndefined{}
		}
		order := 0
		switch {
		case a != nil && b != nil:
			order = a.Cmp(b)
		case x < y:
			order = -1
		case x > y:
			order = 1
		}
		return order < 0 && word[0] == '<' || order > 0 && word[0] == '>' || order == 0 && len(word) == 2
	}
	_, text := l.(string)
	_, also := r.(string)
	if word == "+" && (text || also) {
		return v.join([]any{l, r})
	}
	return v.arithmetic(word, l, r)
}

func (v *iotEval) join(values []any) any {
	parts := make([]string, len(values))
	for i, value := range values {
		text, ok := v.text(value)
		if !ok {
			return iotUndefined{}
		}
		parts[i] = text
	}
	return strings.Join(parts, "")
}

func (v *iotEval) arithmetic(word string, l, r any) any {
	a, x, ok := v.number(l)
	b, y, also := v.number(r)
	if !ok || !also || (word == "/" || word == "%") && y == 0 {
		return iotUndefined{}
	}
	if a != nil && b != nil {
		z := new(big.Int)
		switch word {
		case "+":
			z.Add(a, b)
		case "-":
			z.Sub(a, b)
		case "*":
			z.Mul(a, b)
		case "/":
			z.Quo(a, b)
		case "%":
			z.Rem(a, b)
		}
		return iotInt(z)
	}
	switch word {
	case "+":
		x += y
	case "-":
		x -= y
	case "*":
		x *= y
	case "/":
		x /= y
	case "%":
		x = math.Mod(x, y)
	}
	return iotDecimal(x)
}

// equal compares numbers by value; values of different types are not equal.
func (v *iotEval) equal(l, r any) bool {
	switch x := l.(type) {
	case json.Number:
		y, ok := r.(json.Number)
		if !ok {
			return false
		}
		a, p, ok := v.number(x)
		b, q, also := v.number(y)
		switch {
		case !ok || !also: // too large or too long to compute with
			return x == y
		case a != nil && b != nil:
			return a.Cmp(b) == 0
		}
		return p == q
	case []any:
		y, ok := r.([]any)
		return ok && slices.EqualFunc(x, y, v.equal)
	case map[string]any:
		y, ok := r.(map[string]any)
		return ok && maps.EqualFunc(x, y, v.equal)
	}
	return l == r
}

type iotFunction struct {
	min, max int
	v2016    bool // not in SQL version 2015-10-08
	scheme   bool // the first argument may be *, the second one is 'base64'
	call     func(v *iotEval, args []any) any
}

// iotOnText is a function of strings: every argument is converted to one.
func iotOnText(count int, f func(v *iotEval, s []string) any) iotFunction {
	return iotFunction{min: count, max: count, call: func(v *iotEval, args []any) any {
		s := make([]string, len(args))
		for i, arg := range args {
			text, ok := v.text(arg)
			if !ok {
				return iotUndefined{}
			}
			s[i] = text
		}
		return f(v, s)
	}}
}

// iotRounding is a function that makes an Int of a Decimal.
func iotRounding(f func(float64) float64) iotFunction {
	return iotFunction{min: 1, max: 1, call: func(v *iotEval, args []any) any {
		whole, decimal, ok := v.number(args[0])
		if !ok {
			return iotUndefined{}
		}
		if whole == nil {
			whole, _ = big.NewFloat(f(decimal)).Int(nil)
		}
		return iotInt(whole)
	}}
}

func iotSince2016(f iotFunction) iotFunction { f.v2016 = true; return f }

// index converts a position to an Int within what a message can hold. As in the
// documented examples of substring, the decimal places are cut.
func (v *iotEval) index(value any) (int, bool) {
	_, decimal, ok := v.number(value)
	return int(min(max(math.Trunc(decimal), -1), iotMaxPayload)), ok
}

var iotFunctions = map[string]iotFunction{
	"abs": {min: 1, max: 1, call: func(v *iotEval, args []any) any {
		whole, decimal, ok := v.number(args[0])
		switch {
		case !ok:
			return iotUndefined{}
		case whole != nil:
			return iotInt(whole.Abs(whole))
		}
		return iotDecimal(math.Abs(decimal))
	}},
	"accountid": {call: func(v *iotEval, _ []any) any { return v.account }},
	"ceil":      iotRounding(math.Ceil),
	"clientid":  {call: func(v *iotEval, _ []any) any { return v.client }},
	"concat": {min: 1, max: iotSQLNodes, call: func(v *iotEval, args []any) any {
		if len(args) == 1 {
			return args[0]
		}
		if !slices.ContainsFunc(args, func(arg any) bool { _, array := arg.([]any); return array }) {
			return v.join(args)
		}
		var out []any
		for _, arg := range args {
			items, array := arg.([]any)
			if !array {
				items = []any{arg}
			}
			if _, missing := arg.(iotUndefined); missing {
				return iotUndefined{}
			}
			out = append(out, items...)
		}
		return out
	}},
	"decode": {min: 2, max: 2, v2016: true, scheme: true, call: func(v *iotEval, args []any) any {
		text, _ := args[0].(string)
		data, err := base64.StdEncoding.DecodeString(text)
		if err != nil {
			return nil // "The function returns NULL if the string cannot be decoded."
		}
		if value := iotJSONValue(data); value != (any)(iotUndefined{}) {
			return value
		}
		return strings.ToValidUTF8(string(data), "\uFFFD")
	}},
	"encode": {min: 2, max: 2, v2016: true, scheme: true, call: func(v *iotEval, args []any) any {
		text, ok := v.text(args[0])
		if !ok {
			return iotUndefined{}
		}
		return base64.StdEncoding.EncodeToString([]byte(text))
	}},
	"endswith": iotOnText(2, func(_ *iotEval, s []string) any { return strings.HasSuffix(s[0], s[1]) }),
	"floor":    iotRounding(math.Floor),
	"get": {min: 2, max: 2, call: func(v *iotEval, args []any) any {
		if object, ok := args[0].(map[string]any); ok {
			name, _ := args[1].(string)
			return iotMember(object, name)
		}
		i, ok := v.index(args[1])
		if items, array := args[0].([]any); array && ok && i >= 0 && i < len(items) {
			return items[i]
		}
		if text, _ := args[0].(string); ok && i >= 0 && i < utf8.RuneCountInString(text) {
			return string([]rune(text)[i])
		}
		return iotUndefined{}
	}},
	"isnull":      {min: 1, max: 1, v2016: true, call: func(_ *iotEval, args []any) any { return args[0] == nil }},
	"isundefined": {min: 1, max: 1, v2016: true, call: func(_ *iotEval, args []any) any { _, yes := args[0].(iotUndefined); return yes }},
	"length": iotSince2016(iotOnText(1, func(_ *iotEval, s []string) any {
		return json.Number(strconv.Itoa(utf8.RuneCountInString(s[0])))
	})),
	"lower": iotOnText(1, func(_ *iotEval, s []string) any { return strings.ToLower(s[0]) }),
	"newuuid": {call: func(*iotEval, []any) any {
		return newID("uuid", "")
	}},
	"replace": iotOnText(3, func(v *iotEval, s []string) any {
		if !v.room(strings.Count(s[0], s[1]) * len(s[2])) {
			return iotUndefined{}
		}
		return strings.ReplaceAll(s[0], s[1], s[2])
	}),
	"round":      iotRounding(math.Round),
	"startswith": iotOnText(2, func(_ *iotEval, s []string) any { return strings.HasPrefix(s[0], s[1]) }),
	"substring": {min: 2, max: 3, call: func(v *iotEval, args []any) any {
		text, ok := v.text(args[0])
		if !ok {
			return iotUndefined{}
		}
		runes := []rune(text)
		bounds := [2]int{0, len(runes)}
		for i, arg := range args[1:] {
			n, ok := v.index(arg)
			if !ok {
				return iotUndefined{}
			}
			bounds[i] = min(max(n, 0), len(runes))
		}
		return string(runes[min(bounds[0], bounds[1]):bounds[1]])
	}},
	"timestamp": {call: func(v *iotEval, _ []any) any { return json.Number(strconv.FormatInt(v.now.UnixMilli(), 10)) }},
	"topic": {max: 1, call: func(v *iotEval, args []any) any {
		if len(args) == 0 {
			return v.topic
		}
		i, ok := v.index(args[0])
		if parts := strings.Split(v.topic, "/"); ok && i >= 1 && i <= len(parts) {
			return parts[i-1]
		}
		return iotUndefined{}
	}},
	"trim":  iotOnText(1, func(_ *iotEval, s []string) any { return strings.TrimSpace(s[0]) }),
	"upper": iotOnText(1, func(_ *iotEval, s []string) any { return strings.ToUpper(s[0]) }),
}
