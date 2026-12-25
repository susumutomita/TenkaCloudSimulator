package kusto

import (
	"maps"
	"math"
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode/utf8"
)

const (
	maxString    = 1 << 20 // bytes of one string
	maxArguments = 64      // of a function, as the language has it
	maxPattern   = 1 << 10 // bytes of a regular expression
	maxProgram   = 2000    // instructions of a regular expression
)

// function is one that gets the values of its arguments. Every parameter is one
// letter: x is the text of any value, s string, n number, i integer, r real, d
// datetime, t timespan, b bool, j dynamic and a any value as it is. A capital
// must not depend on a row. "?" stands before what can be left out, and "+" at
// the end repeats the last one. When a value is null, the result is null,
// except for x and a.
type function struct {
	params string
	typ    Type   // 0 is the type of the first argument
	named  string // "=" gives the column the name of the first argument, "strlen_" stands before it
	run    func(c *compiler, v []any) (any, error)
}

var letters = map[byte]struct {
	name string
	fits func(Type) bool
}{
	's': {"string", func(t Type) bool { return t == String }},
	'n': {"int, long or real", Type.number},
	'r': {"real", Type.number},
	'i': {"int or long", Type.integer},
	'd': {"datetime", func(t Type) bool { return t == Datetime }},
	't': {"timespan", func(t Type) bool { return t == Timespan }},
	'b': {"bool", func(t Type) bool { return t == Bool }},
	'j': {"dynamic", func(t Type) bool { return t == Dynamic }},
}

func (c *compiler) call(n *node, s *scope) (expression, error) {
	name := n.name
	if other, ok := aliases[name]; ok {
		name = other
	}
	if c.allowed != nil && !c.allowed[name] {
		return expression{}, refuse(n.at, "the function '%.64s' is not supported here", n.name)
	}
	if _, ok := aggregates[name]; ok {
		if s.groups == nil {
			return expression{}, refuse(n.at, "the aggregate function '%s' can stand only in summarize, and not in another one", name)
		}
		return c.aggregate(n, name, s)
	}
	if special, ok := specials[name]; ok {
		e, err := special(c, n, s)
		return located(n.at, e), err
	}
	f, ok := functions[name]
	if !ok {
		return expression{}, refuse(n.at, "the function '%.64s' is not supported by the simulator", n.name)
	}
	required, optional, _ := strings.Cut(strings.TrimSuffix(f.params, "+"), "?")
	params, most := required+optional, len(required+optional)
	if strings.HasSuffix(f.params, "+") {
		most = maxArguments
	}
	if len(n.args) < len(required) || len(n.args) > most {
		return expression{}, refuse(n.at, "%s() takes %d to %d arguments, but there are %d", name, len(required), most, len(n.args))
	}
	args := make([]expression, len(n.args))
	var strict []int
	for i, arg := range n.args {
		e, err := c.expression(arg, s)
		if err != nil {
			return e, err
		}
		letter := params[min(i, len(params)-1)]
		if letter < 'a' {
			if letter += 'a' - 'A'; !e.fixed {
				return e, refuse(arg.at, "argument %d of %s() must not depend on a row", i+1, name)
			}
		}
		if want, ok := letters[letter]; ok {
			if !want.fits(e.typ) {
				return e, refuse(arg.at, "argument %d of %s() must be of the type %s, but it is %s; convert it", i+1, name, want.name, e.typ)
			}
			strict = append(strict, i)
		}
		if letter == 'r' {
			e = c.asType(e, Real)
		}
		if letter == 'x' && e.typ != String {
			plain := e
			e = c.apply(String, []expression{plain}, func(v []any) (any, error) { return c.asText(v[0]) })
			e.name = plain.name
		}
		args[i] = e
	}
	typ := f.typ
	if typ == 0 {
		typ = args[0].typ
	}
	e := c.apply(typ, args, func(v []any) (any, error) {
		for _, i := range strict {
			if v[i] == nil {
				return null(typ), nil
			}
		}
		return f.run(c, v)
	})
	if f.named != "" && args[0].name != "" {
		e.name = strings.TrimPrefix(f.named, "=") + args[0].name
	}
	return located(n.at, e), nil
}

var aliases = map[string]string{"floor": "bin", "iif": "iff", "todynamic": "parse_json", "todouble": "toreal", "monthofyear": "getmonth",
	"week_of_year": "weekofyear", "columnifexists": "column_ifexists", "pack": "bag_pack", "any": "take_any", "makelist": "make_list",
	"makeset": "make_set", "argmax": "arg_max", "argmin": "arg_min"}

// real is a function of one real number. It is null where it is not defined.
func realFunction(f func(float64) float64) function {
	return function{"r", Real, "=", func(_ *compiler, v []any) (any, error) {
		x := v[0].(float64)
		if y := f(x); !math.IsNaN(y) || math.IsNaN(x) {
			return y, nil
		}
		return nil, nil
	}}
}

func realTest(f func(float64) bool) function {
	return function{"r", Bool, "", func(_ *compiler, v []any) (any, error) { return f(v[0].(float64)), nil }}
}

func conversion(typ Type) function {
	return function{"a", typ, "=", func(c *compiler, v []any) (any, error) {
		if text, ok := v[0].(string); ok {
			if err := c.b.spend(min(len(text), 400)); err != nil {
				return nil, err
			}
		}
		return cast(v[0], typ), nil
	}}
}

func bits(f func(a, b int64) int64) function {
	return function{"ii", Long, "=", func(_ *compiler, v []any) (any, error) { return f(v[0].(int64), v[1].(int64)), nil }}
}

func textCase(f func(string) string) function {
	return function{"x", String, "", func(c *compiler, v []any) (any, error) {
		text := v[0].(string)
		if err := c.b.spend(4 * len(text)); err != nil {
			return nil, err
		}
		return c.text(f(text))
	}}
}

var functions = map[string]function{
	"strlen": {"x", Long, "strlen_", func(c *compiler, v []any) (any, error) {
		text := v[0].(string)
		return int64(utf8.RuneCountInString(text)), c.b.spend(len(text))
	}},
	"tolower":        textCase(strings.ToLower),
	"toupper":        textCase(strings.ToUpper),
	"substring":      {"xi?i", String, "", substring},
	"strcat":         {"x+", String, "", func(c *compiler, v []any) (any, error) { return c.concat("", v) }},
	"strcat_delim":   {"xxx+", String, "", func(c *compiler, v []any) (any, error) { return c.concat(v[0].(string), v[1:]) }},
	"split":          {"xs?i", Dynamic, "=", split},
	"indexof":        {"xx?iiI", Long, "", indexOf},
	"replace_string": {"sss", String, "", replaceString},
	"strcmp": {"xx", Long, "", func(c *compiler, v []any) (any, error) {
		a, b := v[0].(string), v[1].(string)
		return int64(strings.Compare(a, b)), c.b.spend(min(len(a), len(b)))
	}},
	"tostring":   {"x", String, "=", func(_ *compiler, v []any) (any, error) { return v[0], nil }},
	"isempty":    {"a", Bool, "", func(_ *compiler, v []any) (any, error) { return v[0] == nil || v[0] == "", nil }},
	"isnotempty": {"a", Bool, "", func(_ *compiler, v []any) (any, error) { return v[0] != nil && v[0] != "", nil }},
	"isnull":     {"a", Bool, "", func(_ *compiler, v []any) (any, error) { return v[0] == nil, nil }},
	"isnotnull":  {"a", Bool, "", func(_ *compiler, v []any) (any, error) { return v[0] != nil, nil }},
	"not":        {"b", Bool, "", func(_ *compiler, v []any) (any, error) { return !v[0].(bool), nil }},

	"parse_json": {"a", Dynamic, "=", func(c *compiler, v []any) (any, error) {
		text, ok := v[0].(string)
		if !ok {
			return v[0], nil
		}
		value, err := c.b.ParseJSON([]byte(text))
		if err == errNoJSON {
			return text, nil
		}
		if err != nil {
			return nil, err
		}
		size, err := c.b.size(value)
		if err == nil {
			err = c.b.make(size)
		}
		return value, err
	}},
	"array_length": {"j", Long, "", func(_ *compiler, v []any) (any, error) {
		if list, ok := v[0].([]any); ok {
			return int64(len(list)), nil
		}
		return nil, nil
	}},
	"pack_array": {"a+", Dynamic, "", func(c *compiler, v []any) (any, error) { return v, c.b.make(16 * len(v)) }},

	"toint": conversion(Int), "tolong": conversion(Long), "toreal": conversion(Real), "tobool": conversion(Bool),
	"todatetime": conversion(Datetime), "totimespan": conversion(Timespan), "toguid": conversion(GUID),

	"round": {"n?I", 0, "=", func(_ *compiler, v []any) (any, error) {
		digits := 0
		if len(v) > 1 {
			digits = int(min(max(v[1].(int64), -400), 400))
		}
		return rounded(v[0], digits), nil
	}},
	"ceiling": {"n", 0, "=", func(_ *compiler, v []any) (any, error) {
		if f, ok := v[0].(float64); ok {
			return math.Ceil(f), nil
		}
		return v[0], nil
	}},
	"sign": {"r", Real, "", func(_ *compiler, v []any) (any, error) {
		x := v[0].(float64)
		switch {
		case x > 0:
			return 1.0, nil
		case x < 0:
			return -1.0, nil
		}
		return x, nil
	}},
	"pow":   {"rr", Real, "=", func(_ *compiler, v []any) (any, error) { return math.Pow(v[0].(float64), v[1].(float64)), nil }},
	"sqrt":  realFunction(math.Sqrt),
	"exp":   realFunction(math.Exp),
	"exp2":  realFunction(math.Exp2),
	"exp10": realFunction(func(x float64) float64 { return math.Pow(10, x) }),
	"log":   realFunction(math.Log), "log2": realFunction(math.Log2), "log10": realFunction(math.Log10),
	"isnan": realTest(math.IsNaN), "isinf": realTest(func(x float64) bool { return math.IsInf(x, 0) }),
	"isfinite":   realTest(func(x float64) bool { return !math.IsInf(x, 0) && !math.IsNaN(x) }),
	"binary_and": bits(func(a, b int64) int64 { return a & b }),
	"binary_or":  bits(func(a, b int64) int64 { return a | b }),
	"binary_xor": bits(func(a, b int64) int64 { return a ^ b }),
}

// specials are the functions whose types or arguments follow no signature. They
// use the compiler, which uses them, so they are set at the start.
var specials map[string]func(*compiler, *node, *scope) (expression, error)

func init() {
	maps.Copy(functions, timeFunctions)
	specials = map[string]func(*compiler, *node, *scope) (expression, error){
		"iff": conditional, "case": conditional, "coalesce": coalesce, "min_of": extreme, "max_of": extreme, "bin": bin, "abs": absolute,
		"extract": extract, "countof": countOf, "trim": trim, "trim_start": trim, "trim_end": trim, "replace_regex": replaceRegex,
		"bag_pack": bagPack, "column_ifexists": columnIfExists, "toscalar": toScalar,
	}
}

// text checks the length of a string that a function made.
func (c *compiler) text(text string) (any, error) {
	if len(text) > maxString {
		return nil, errLong
	}
	return text, c.b.make(len(text))
}

func (c *compiler) concat(between string, v []any) (any, error) {
	n := len(between) * (len(v) - 1)
	for _, part := range v {
		n += len(part.(string))
	}
	if n > maxString {
		return nil, errLong
	}
	if err := c.b.make(n); err != nil {
		return nil, err
	}
	var out strings.Builder
	out.Grow(n)
	for i, part := range v {
		if i > 0 {
			out.WriteString(between)
		}
		out.WriteString(part.(string))
	}
	return out.String(), nil
}

// characters cuts a text by the numbers of characters. A negative start counts
// from the end.
func characters(text string, start, length int64) (part string, before int64) {
	total := int64(utf8.RuneCountInString(text))
	if start < 0 {
		start = max(0, start+total)
	}
	if start >= total {
		return "", total
	}
	if length < 0 || length > total-start {
		length = total - start
	}
	if int64(len(text)) == total {
		return text[start : start+length], start
	}
	from, at := len(text), int64(0)
	for i := range text {
		if at == start {
			from = i
		}
		if at == start+length {
			return text[from:i], start
		}
		at++
	}
	return text[from:], start
}

func substring(c *compiler, v []any) (any, error) {
	text, length := v[0].(string), int64(-1)
	if len(v) > 2 {
		length = max(0, v[2].(int64))
	}
	part, _ := characters(text, v[1].(int64), length)
	return part, c.b.spend(2 * len(text))
}

func split(c *compiler, v []any) (any, error) {
	text, between := v[0].(string), v[1].(string)
	if err := c.b.search(text, between); err != nil {
		return nil, err
	}
	// A part takes the memory of a value, however short it is.
	parts := 1
	if between != "" {
		parts += strings.Count(text, between)
	}
	if err := c.b.make(32 * parts); err != nil {
		return nil, err
	}
	out := make([]any, 0, parts)
	if between == "" {
		out = append(out, text)
	} else {
		for part := range strings.SplitSeq(text, between) {
			out = append(out, part)
		}
	}
	if len(v) > 2 {
		at := v[2].(int64)
		if at < 0 || at >= int64(len(out)) {
			return nil, nil
		}
		return []any{out[at]}, nil
	}
	return out, nil
}

func indexOf(c *compiler, v []any) (any, error) {
	text, wanted := v[0].(string), v[1].(string)
	start, length, occurrence := int64(0), int64(-1), int64(1)
	for i, to := range []*int64{&start, &length, &occurrence} {
		if i+2 < len(v) {
			*to = v[i+2].(int64)
		}
	}
	if length < -1 || occurrence < 0 {
		return nil, nil
	}
	if err := c.b.search(text, wanted); err != nil {
		return nil, err
	}
	part, before := characters(text, start, length)
	for from := 0; occurrence > 0; {
		i := strings.Index(part[from:], wanted)
		if i < 0 {
			break
		}
		if occurrence--; occurrence == 0 {
			return before + int64(utf8.RuneCountInString(part[:from+i])), nil
		}
		if err := c.b.spend(8 + 8*len(wanted)); err != nil {
			return nil, err
		}
		if from += i + 1; from > len(part) {
			break
		}
	}
	return int64(-1), nil
}

func countOf(c *compiler, n *node, s *scope) (expression, error) {
	args, err := c.arguments(n, s, 2, 3)
	if err != nil {
		return expression{}, err
	}
	kind := any("normal")
	if len(args) == 3 {
		if kind = nil; args[2].fixed {
			kind, _ = args[2].eval(nil)
		}
	}
	if args[0].typ != String || args[1].typ != String || kind != "normal" && kind != "regex" {
		return args[0], refuse(n.at, "countof() takes two strings, and \"normal\" or \"regex\"")
	}
	if kind == "regex" {
		re, err := c.regex(n.args[1].at, args[1])
		return c.apply(Long, args[:1], func(v []any) (any, error) {
			found, err := c.matches(re, v[0].(string))
			return int64(len(found)), err
		}), err
	}
	return c.apply(Long, args[:2], func(v []any) (any, error) {
		text, wanted := v[0].(string), v[1].(string)
		if err := c.b.search(text, wanted); err != nil || wanted == "" {
			return int64(0), err
		}
		// Matches of a plain text can overlap.
		count := int64(0)
		for {
			i := strings.Index(text, wanted)
			if i < 0 {
				return count, nil
			}
			count++
			text = text[i+1:]
			if err := c.b.spend(8 + 8*len(wanted)); err != nil {
				return nil, err
			}
		}
	}), nil
}

func replaceString(c *compiler, v []any) (any, error) {
	text, old, with := v[0].(string), v[1].(string), v[2].(string)
	if old == "" {
		return text, nil
	}
	if err := c.b.search(text, old); err != nil {
		return nil, err
	}
	n := strings.Count(text, old)
	size := len(text) + n*(len(with)-len(old))
	if size > maxString {
		return nil, errLong
	}
	if err := c.b.spend(n * (8 + 8*len(old))); err != nil {
		return nil, err
	}
	if err := c.b.make(size); err != nil {
		return nil, err
	}
	return strings.ReplaceAll(text, old, with), nil
}

func rounded(value any, digits int) any {
	f, isReal := number(value)
	n, _ := value.(int64)
	if !isReal || digits >= 0 && value == any(n) {
		return value
	}
	scale := math.Pow(10, math.Abs(float64(digits)))
	var out float64
	if digits >= 0 {
		out = math.Round(f*scale) / scale
	} else {
		out = math.Round(f/scale) * scale
	}
	if math.IsNaN(out) || math.IsInf(out, 0) {
		return value
	}
	if value == any(n) {
		return whole[int64](out)
	}
	return out
}

// regex is a regular expression with the number of its instructions.
type regex struct {
	*regexp.Regexp
	size, compiled int
}

// cost is the most work that one look at the text can take. A small program with
// a short text looks once at each instruction for each character (the package
// regexp allows 500 instructions and 1<<18 pairs for that). In any other one,
// every instruction can also copy the places of all groups.
func (r *regex) cost(text string) int64 {
	n := int64(len(text)+16) * int64(r.size)
	if r.compiled <= 400 && int64(r.compiled)*int64(len(text)+1) < 1<<17 {
		return 2 * n
	}
	return n * int64(4+r.NumSubexp())
}

// matches finds every match. Each one can read the whole rest of the text, so
// they are asked for in growing numbers that are paid before.
func (c *compiler) matches(re *regex, text string) ([][]int, error) {
	for n := 8; ; n *= 8 {
		if err := c.b.spend64(re.cost(text) * int64(n+1)); err != nil {
			return nil, err
		}
		if found := re.FindAllStringSubmatchIndex(text, n); len(found) < n {
			return found, nil
		}
	}
}

func (c *compiler) regex(at int, e expression) (*regex, error) {
	if e.typ != String || !e.fixed {
		return nil, refuse(at, "the simulator takes a regular expression only as a string that does not depend on a row")
	}
	value, err := e.eval(nil)
	if err != nil {
		return nil, err
	}
	text := value.(string)
	if len(text) > maxPattern {
		return nil, refuse(at, "a regular expression has at most %d bytes in the simulator", maxPattern)
	}
	// In the language these are operators between classes. Go reads them as text.
	if strings.Contains(text, "[") && (strings.Contains(text, "&&") || strings.Contains(text, "--") || strings.Contains(text, "~~")) {
		return nil, refuse(at, "'&&', '--' and '~~' in a class of a regular expression are not supported by the simulator")
	}
	tree, err := syntax.Parse(text, syntax.Perl)
	if err != nil {
		return nil, refuse(at, "the regular expression is not valid: %.200s", err)
	}
	size := instructions(tree)
	if size > maxProgram {
		return nil, refuse(at, "the regular expression is too large for the simulator; use smaller repetitions")
	}
	if err := c.b.spend(256 * size); err != nil {
		return nil, err
	}
	re, err := regexp.Compile(text)
	if err != nil {
		return nil, refuse(at, "the regular expression is not valid: %.200s", err)
	}
	program, err := syntax.Compile(tree.Simplify())
	if err != nil {
		return nil, refuse(at, "the regular expression is not valid: %.200s", err)
	}
	return &regex{re, max(size, len(program.Inst)), len(program.Inst)}, nil
}

// instructions is at least about the size of the program of an expression. It
// is known before the repetitions are written out.
func instructions(e *syntax.Regexp) int {
	n := 1 + len(e.Rune)
	for _, part := range e.Sub {
		n += instructions(part)
	}
	if e.Op == syntax.OpRepeat {
		n *= max(e.Min, e.Max, 1)
	}
	return min(n, math.MaxInt32)
}

// arguments finds the types of all arguments, whose number must be in range.
func (c *compiler) arguments(n *node, s *scope, least, most int) ([]expression, error) {
	if len(n.args) < least || len(n.args) > most {
		return nil, refuse(n.at, "%s() takes %d to %d arguments, but there are %d", n.name, least, most, len(n.args))
	}
	out := make([]expression, len(n.args))
	for i, arg := range n.args {
		var err error
		if out[i], err = c.expression(arg, s); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// common gives the expressions one type.
func (c *compiler) common(n *node, args []expression) (Type, error) {
	typ := Dynamic
	for _, e := range args {
		switch {
		case typ == Dynamic:
			typ = e.typ
		case e.typ == Dynamic || e.typ == typ:
		case e.typ.number() && typ.number():
			typ = max(typ, e.typ) // int, long, real
		default:
			return 0, refuse(n.at, "the arguments of %s() have the types %s and %s; convert one of them", n.name, typ, e.typ)
		}
	}
	for i, e := range args {
		args[i] = c.asType(e, typ)
	}
	return typ, nil
}

// conditional is iff() and case(), which evaluate only the value they return.
func conditional(c *compiler, n *node, s *scope) (expression, error) {
	most := len(n.args)
	if n.name != "case" {
		most = 3
	}
	args, err := c.arguments(n, s, 3, most)
	if err != nil {
		return expression{}, err
	}
	if len(args)%2 == 0 {
		return expression{}, refuse(n.at, "%s() needs a value for each condition, and one more at the end", n.name)
	}
	var tests, values []expression
	fixed := true
	for i, e := range args {
		fixed = fixed && e.fixed
		if i%2 == 1 || i == len(args)-1 {
			values = append(values, e)
			continue
		}
		if e.typ != Bool {
			return e, refuse(n.args[i].at, "a condition of %s() must be of the type bool, but it is %s", n.name, e.typ)
		}
		tests = append(tests, e)
	}
	typ, err := c.common(n, values)
	return expression{typ: typ, fixed: fixed, eval: func(row []any) (any, error) {
		for i, test := range tests {
			value, err := test.eval(row)
			if err != nil {
				return nil, err
			}
			if err := c.b.spend(16); err != nil {
				return nil, err
			}
			if value == true {
				return values[i].eval(row)
			}
		}
		return values[len(tests)].eval(row)
	}}, err
}

func coalesce(c *compiler, n *node, s *scope) (expression, error) {
	args, err := c.arguments(n, s, 2, maxArguments)
	if err != nil {
		return expression{}, err
	}
	typ, err := c.common(n, args)
	return c.apply(typ, args, func(v []any) (any, error) {
		for _, value := range v {
			if value != nil && value != "" {
				return value, nil
			}
		}
		return null(typ), nil
	}), err
}

// extreme is min_of() and max_of(). A null is skipped.
func extreme(c *compiler, n *node, s *scope) (expression, error) {
	args, err := c.arguments(n, s, 2, maxArguments)
	if err != nil {
		return expression{}, err
	}
	typ, err := c.common(n, args)
	if err == nil && !typ.orderable() {
		err = refuse(n.at, "%s() does not take the type %s", n.name, typ)
	}
	sign := 1
	if n.name == "min_of" {
		sign = -1
	}
	return c.apply(typ, args, func(v []any) (any, error) {
		var best any
		for _, value := range v {
			if text, ok := value.(string); ok {
				if err := c.b.spend(len(text)); err != nil {
					return nil, err
				}
			}
			if value != nil && (best == nil || sign*compare(value, best) > 0) {
				best = value
			}
		}
		return best, nil
	}), err
}

func absolute(c *compiler, n *node, s *scope) (expression, error) {
	args, err := c.arguments(n, s, 1, 1)
	if err != nil {
		return expression{}, err
	}
	typ := args[0].typ
	if !typ.number() && typ != Timespan {
		return args[0], refuse(n.at, "abs() does not take the type %s", typ)
	}
	if typ == Int {
		typ = Long
	}
	e := c.strict(typ, args, func(v []any) (any, error) {
		switch x := v[0].(type) {
		case float64:
			return math.Abs(x), nil
		case int64:
			if x == math.MinInt64 {
				return nil, errRange
			}
			return max(x, -x), nil
		}
		x := v[0].(Span)
		if x == math.MinInt64 {
			return nil, errRange
		}
		return max(x, -x), nil
	})
	e.name = args[0].name
	return e, nil
}

// bin rounds down to a multiple of a size.
func bin(c *compiler, n *node, s *scope) (expression, error) {
	args, err := c.arguments(n, s, 2, 2)
	if err != nil {
		return expression{}, err
	}
	a, size := args[0], args[1]
	typ := a.typ
	switch {
	case a.typ.number() && size.typ.number():
		typ = max(a.typ, size.typ)
	case (a.typ == Datetime || a.typ == Timespan) && size.typ == Timespan:
	default:
		return a, refuse(n.at, "%s() does not take the types %s and %s", n.name, a.typ, size.typ)
	}
	// down is the largest multiple that is not larger.
	down := func(x, size int64) (int64, error) {
		rest, _ := integerResult("%", x, size)
		out, ok := integerResult("-", x, rest.(int64))
		if !ok {
			return 0, errRange
		}
		return out.(int64), nil
	}
	e := c.strict(typ, args, func(v []any) (any, error) {
		if typ == Real {
			x, _ := number(v[0])
			step, _ := number(v[1])
			if !(step > 0) {
				return nil, nil
			}
			return math.Floor(x/step) * step, nil
		}
		step, _ := cast(v[1], Long).(int64)
		if step <= 0 {
			return nil, nil
		}
		x, _ := cast(v[0], Long).(int64)
		out, err := down(x, step)
		if err != nil {
			return nil, err
		}
		return cast(out, typ), nil
	})
	e.name = a.name
	return e, nil
}

func extract(c *compiler, n *node, s *scope) (expression, error) {
	typ := String
	if len(n.args) == 4 {
		last := n.args[3]
		ok := last.kind == callNode && last.name == "typeof" && len(last.args) == 1 && last.args[0].kind == nameNode
		if ok {
			typ, ok = TypeOf(last.args[0].name)
		}
		if !ok {
			return expression{}, refuse(last.at, "the last argument of extract() must be typeof(type)")
		}
		short := *n
		short.args = n.args[:3]
		n = &short
	}
	args, err := c.arguments(n, s, 3, 3)
	if err != nil {
		return expression{}, err
	}
	re, err := c.regex(n.args[0].at, args[0])
	if err != nil {
		return expression{}, err
	}
	if !args[1].typ.integer() || args[2].typ != String {
		return args[1], refuse(n.at, "extract() takes a regular expression, the number of a group and a string")
	}
	return c.strict(typ, args[1:], func(v []any) (any, error) {
		text := v[1].(string)
		if err := c.b.spend64(re.cost(text)); err != nil {
			return nil, err
		}
		group := v[0].(int64)
		found := re.FindStringSubmatchIndex(text)
		if group < 0 || group >= int64(len(found)/2) || found[2*group] < 0 {
			return null(typ), nil
		}
		part := text[found[2*group]:found[2*group+1]]
		if typ == Dynamic {
			return part, nil
		}
		return cast(part, typ), nil
	}), nil
}

// trim cuts every match at the start, at the end or at both.
func trim(c *compiler, n *node, s *scope) (expression, error) {
	args, err := c.arguments(n, s, 2, 2)
	if err != nil {
		return expression{}, err
	}
	if _, err := c.regex(n.args[0].at, args[0]); err != nil {
		return expression{}, err
	}
	if args[1].typ != String {
		return args[1], refuse(n.at, "%s() takes a regular expression and a string", n.name)
	}
	pattern, _ := args[0].eval(nil)
	var start, end *regex
	if n.name != "trim_end" {
		if start, err = c.regex(n.at, constant(String, `^(?:`+pattern.(string)+`)+`)); err != nil {
			return expression{}, err
		}
	}
	if n.name != "trim_start" {
		if end, err = c.regex(n.at, constant(String, `(?:`+pattern.(string)+`)+$`)); err != nil {
			return expression{}, err
		}
	}
	return c.apply(String, args[1:], func(v []any) (any, error) {
		text := v[0].(string)
		for _, re := range []*regex{start, end} {
			if re == nil {
				continue
			}
			if err := c.b.spend64(re.cost(text)); err != nil {
				return nil, err
			}
			if at := re.FindStringIndex(text); at != nil && re == start {
				text = text[at[1]:]
			} else if at != nil {
				text = text[:at[0]]
			}
		}
		return text, nil
	}), nil
}

func replaceRegex(c *compiler, n *node, s *scope) (expression, error) {
	args, err := c.arguments(n, s, 3, 3)
	if err != nil {
		return expression{}, err
	}
	re, err := c.regex(n.args[1].at, args[1])
	if err != nil {
		return expression{}, err
	}
	if args[0].typ != String || args[2].typ != String || !args[2].fixed {
		return args[0], refuse(n.at, "replace_regex() takes a string, a regular expression and a string that does not depend on a row")
	}
	rewrite, _ := args[2].eval(nil)
	text := rewrite.(string)
	if err := c.b.hold(16 * len(text)); err != nil {
		return expression{}, err
	}
	// parts are texts and, as \1, the groups of the match.
	var parts []any
	var plain []byte
	for ; text != ""; text = text[1:] {
		if text[0] == '\\' && len(text) > 1 {
			text = text[1:]
			if digit(text[0]) {
				parts = append(parts, string(plain), int(text[0]-'0'))
				plain = plain[:0]
				continue
			}
		}
		plain = append(plain, text[0])
	}
	parts = append(parts, string(plain))
	return c.apply(String, args[:1], func(v []any) (any, error) {
		text := v[0].(string)
		found, err := c.matches(re, text)
		if err != nil {
			return nil, err
		}
		var out []byte
		add := func(part string) error {
			if len(out)+len(part) > maxString {
				return errLong
			}
			out = append(out, part...)
			return c.b.spend(8 + len(part))
		}
		last := 0
		for _, match := range found {
			err := add(text[last:match[0]])
			for _, part := range parts {
				if err != nil {
					return nil, err
				}
				if group, ok := part.(int); !ok {
					err = add(part.(string))
				} else if 2*group < len(match) && match[2*group] >= 0 {
					err = add(text[match[2*group]:match[2*group+1]])
				}
			}
			if err != nil {
				return nil, err
			}
			last = match[1]
		}
		if err = add(text[last:]); err == nil {
			err = c.b.make(len(out))
		}
		return string(out), err
	}), nil
}

func bagPack(c *compiler, n *node, s *scope) (expression, error) {
	args, err := c.arguments(n, s, 2, maxArguments)
	if err != nil {
		return expression{}, err
	}
	for i := 0; i < len(args); i += 2 {
		if args[i].typ != String || len(args)%2 == 1 {
			return args[i], refuse(n.at, "%s() takes pairs of a string and a value", n.name)
		}
	}
	return c.apply(Dynamic, args, func(v []any) (any, error) {
		out := make(map[string]any, len(v)/2)
		for i := 0; i < len(v); i += 2 {
			out[v[i].(string)] = v[i+1]
		}
		return out, c.b.make(320 + 32*len(out))
	}), nil
}

func columnIfExists(c *compiler, n *node, s *scope) (expression, error) {
	args, err := c.arguments(n, s, 2, 2)
	if err != nil {
		return expression{}, err
	}
	if args[0].typ != String || !args[0].fixed {
		return args[0], refuse(n.at, "%s() takes the name of a column as a string that does not depend on a row", n.name)
	}
	name, _ := args[0].eval(nil)
	if _, ok := s.index[name.(string)]; ok {
		return c.nameOf(&node{at: n.at, name: name.(string)}, s)
	}
	return args[1], nil
}

func toScalar(c *compiler, n *node, s *scope) (expression, error) {
	if len(n.args) != 1 {
		return expression{}, refuse(n.at, "toscalar() takes one argument")
	}
	table, err := c.tableOf(n.args[0], s)
	if err != nil {
		return expression{}, err
	}
	if table == nil {
		e, err := c.expression(n.args[0], s)
		if err == nil && !e.fixed {
			err = refuse(n.at, "the argument of toscalar() must not depend on a row")
		}
		return e, err
	}
	var value any
	if err := c.first(table, 1, func(row []any) error { value = row[0]; return c.b.holdRow(row[:1]) }); err != nil {
		return expression{}, err
	}
	if value == nil {
		value = null(table.columns[0].Type)
	}
	return constant(table.columns[0].Type, value), nil
}
