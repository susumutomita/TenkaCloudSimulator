package search

import (
	"cmp"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The bounds of an OData expression. Azure documents fewer than 100 levels of
// parentheses, and about 2000 comparisons or 800 in one chain. The depth here
// counts parentheses, functions and lambdas.
const (
	maxDepth   = 100
	maxClauses = 3000
	maxOrders  = 32
	maxInWords = 65536
)

// env is what an expression is evaluated for: one document, the values of the
// range variables, and what its full-text expressions matched.
type env struct {
	b        *budget
	document map[string]any
	ranges   []any
	hits     *hits
	// score gets the scores of search.ismatchscoring.
	score float64
}

// operand is a checked part of an expression. A condition has the kind
// "Boolean" and a test. Everything else has a value, which is nil for null.
type operand struct {
	kind     string // the type of the value without "Edm.", or "null"
	fixed    bool   // it is a constant, and this is its value:
	constant any
	field    *field // the field of a path, or of the first argument of a function
	ranged   bool   // it is a range variable over simple values
	called   bool   // it is the result of a function
	// ands and ors say which operators are inside, after every "not" of the
	// lambda expression was applied to them.
	ands, ors bool
	value     func(*env) any
	test      func(*env) bool
}

// expression parses an OData expression for an index.
type expression struct {
	*query
	b       *budget
	text    string
	at      int // the start of the next word
	word    string
	kind    byte // 'n'ame, 's'tring, 'c'onstant, 'p'oint, 0 at the end, or the punctuation itself
	depth   int
	clauses int
	sorting bool // the expression is one of orderby
	ranges  []rangeVariable
}

type rangeVariable struct {
	name string
	over *field // the collection
	all  bool
	nots int // the number of "not" that are open in the lambda expression
}

func (q *query) expression(b *budget, text string) (*expression, error) {
	b.work(len(text))
	if len(text) > maxExpression || !utf8.ValidString(text) {
		return nil, bad("An OData expression has at most %d bytes.", maxExpression)
	}
	p := &expression{query: q, b: b, text: text}
	return p, p.next()
}

func (p *expression) wrong(format string, args ...any) error {
	return bad("Invalid expression: "+format+" (before position %d)", append(args, p.at)...)
}

// next reads a word.
func (p *expression) next() error {
	for p.at < len(p.text) && strings.IndexByte(" \t\r\n", p.text[p.at]) >= 0 {
		p.at++
	}
	rest := p.text[p.at:]
	if rest == "" {
		p.kind, p.word = 0, ""
		return nil
	}
	if geo := "geography'"; len(rest) > len(geo) && strings.EqualFold(rest[:len(geo)], geo) {
		end := strings.IndexByte(rest[len(geo):], '\'')
		if end < 0 {
			return p.wrong("A geographical literal does not end.")
		}
		p.kind, p.word = 'p', rest[len(geo):len(geo)+end]
		p.at += len(geo) + end + 1
		return nil
	}
	if rest[0] == '\'' {
		var word strings.Builder
		for i := 1; i < len(rest); i++ {
			if rest[i] != '\'' {
				word.WriteByte(rest[i])
				continue
			}
			if i+1 < len(rest) && rest[i+1] == '\'' {
				word.WriteByte('\'')
				i++
				continue
			}
			p.kind, p.word, p.at = 's', word.String(), p.at+i+1
			return nil
		}
		return p.wrong("A string does not end.")
	}
	if strings.IndexByte("(),/", rest[0]) >= 0 {
		p.kind, p.word, p.at = rest[0], rest[:1], p.at+1
		return nil
	}
	end := 0
	for end < len(rest) && (rest[end] >= '0' && rest[end] <= '9' || rest[end]|0x20 >= 'a' && rest[end]|0x20 <= 'z' || strings.IndexByte("_.$+-", rest[end]) >= 0 ||
		rest[end] == ':' && rest[0] >= '0' && rest[0] <= '9') {
		end++
	}
	if end == 0 {
		return p.wrong("There is a character that belongs to no expression.")
	}
	p.kind, p.word, p.at = 'n', rest[:end], p.at+end
	if rest[0] >= '0' && rest[0] <= '9' || rest[0] == '-' || rest[0] == '+' {
		p.kind = 'c'
	}
	return nil
}

// take reads the word if it is the wanted one. Operators are in lower case.
func (p *expression) take(word string) (bool, error) {
	if p.kind == 's' || p.kind == 'p' || p.kind == 0 || p.word != word {
		return false, nil
	}
	return true, p.next()
}

func (p *expression) need(word string) error {
	ok, err := p.take(word)
	if err == nil && !ok {
		err = p.wrong("%q is missing.", word)
	}
	return err
}

// filter parses the whole text as a condition.
func (q *query) filter(b *budget, text string) (func(*env) bool, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	p, err := q.expression(b, text)
	if err != nil {
		return nil, err
	}
	o, err := p.condition()
	if err == nil && p.kind != 0 {
		err = p.wrong("There is something after the end of the expression.")
	}
	if err != nil {
		return nil, err
	}
	return o.test, nil
}

// condition parses "a or b or c", whose parts are "a and b and c".
func (p *expression) condition() (*operand, error) {
	return p.chain("or", func() (*operand, error) { return p.chain("and", p.comparison) })
}

func (p *expression) chain(word string, part func() (*operand, error)) (*operand, error) {
	first, err := part()
	if err != nil {
		return nil, err
	}
	tests, ands, ors := []func(*env) bool{first.test}, first.ands, first.ors
	for {
		more, err := p.take(word)
		if err != nil {
			return nil, err
		}
		if !more {
			break
		}
		if tests[0] == nil {
			return nil, p.wrong("The operator %s needs a condition on both sides.", word)
		}
		o, err := part()
		if err != nil {
			return nil, err
		}
		if o.test == nil {
			return nil, p.wrong("The operator %s needs a condition on both sides.", word)
		}
		tests, ands, ors = append(tests, o.test), ands || o.ands, ors || o.ors
	}
	if len(tests) == 1 {
		return first, nil
	}
	if v := p.inner(); v != nil && v.over.kind != "ComplexType" {
		// Azure allows only what its index can answer. For strings and points,
		// that is any with "or" and all with "and". For numbers and dates, an
		// "or" cannot be inside of an "and" in any, and the reverse in all.
		and := (word == "and") != (v.nots%2 == 1)
		few := v.over.kind == "String" || v.over.kind == "GeographyPoint"
		if v.over.kind == "Boolean" || and != v.all && (few || and && ors || !and && ands) {
			return nil, p.wrong("The operator %s is not allowed here in a lambda expression over a collection of the type Edm.%s.", word, v.over.kind)
		}
		ands, ors = ands || and, ors || !and
	}
	until := word == "or" // the value of a part that decides
	return &operand{kind: "Boolean", ands: ands, ors: ors, test: func(e *env) bool {
		// All parts are evaluated, because one of them can add to the score.
		result := !until
		for _, test := range tests {
			if test(e) == until {
				result = until
			}
		}
		return result
	}}, nil
}

// inner is the innermost range variable, or nil.
func (p *expression) inner() *rangeVariable {
	if len(p.ranges) == 0 {
		return nil
	}
	return &p.ranges[len(p.ranges)-1]
}

// means says whether the lambda expression is "all" at this place: a "not" in
// it turns "any" into "all" and back.
func (v *rangeVariable) means() (all bool) { return v.all != (v.nots%2 == 1) }

var operators = []string{"eq", "ne", "gt", "ge", "lt", "le"}

func (p *expression) comparison() (*operand, error) {
	if p.clauses++; p.clauses > maxClauses {
		return nil, bad("Invalid expression: The filter expression has too many clauses.")
	}
	left, err := p.unary()
	if err != nil {
		return nil, err
	}
	at := slices.Index(operators, p.word)
	if at < 0 || p.kind != 'n' {
		if left.kind != "Boolean" {
			return nil, p.wrong("There is a value where a condition is needed.")
		}
		return left.condition(), nil
	}
	operator := p.word
	if err := p.next(); err != nil {
		return nil, err
	}
	right, err := p.unary()
	if err != nil {
		return nil, err
	}
	if left.fixed {
		left, right = right, left
		operator = map[string]string{"gt": "lt", "lt": "gt", "ge": "le", "le": "ge"}[operator] + map[string]string{"eq": "eq", "ne": "ne"}[operator]
	}
	return p.compare(left, operator, right)
}

// condition makes a condition of a Boolean field or constant. Null is not true.
func (o *operand) condition() *operand {
	if o.test != nil {
		return o
	}
	value := o.value
	return &operand{kind: "Boolean", test: func(e *env) bool { return value(e) == true }}
}

func (p *expression) compare(left *operand, operator string, right *operand) (*operand, error) {
	ordered := operator != "eq" && operator != "ne"
	numeric := left.kind == "Double" || strings.HasPrefix(left.kind, "Int")
	fits := right.kind == left.kind || right.kind == "Int64" && numeric
	if number, ok := right.constant.(float64); ok && numeric {
		fits = left.kind == "Double" || !math.IsNaN(number) && !math.IsInf(number, 0)
	}
	v := p.inner()
	switch {
	case !right.fixed || left.fixed:
		return nil, p.wrong("A comparison has a field, a range variable or a function on one side and a constant on the other side.")
	case left.test != nil:
		if !left.called || right.kind != "Boolean" || ordered {
			return nil, p.wrong("Of all conditions, only the result of a function can be compared, to true or false.")
		}
		test, want := left.test, (right.constant == true) == (operator == "eq")
		return &operand{kind: "Boolean", test: func(e *env) bool { return test(e) == want }}, nil
	case left.kind == "ComplexType" || left.kind == "GeographyPoint":
		return nil, p.wrong("Values of the type Edm.%s cannot be compared.", left.kind)
	case right.kind == "null" && ordered:
		return nil, p.wrong("Only eq and ne compare with null.")
	case right.kind != "null" && !fits:
		return nil, p.wrong("A binary operator with incompatible types was detected. Found operand types 'Edm.%s' and 'Edm.%s' for operator kind '%s'.", left.kind, right.kind, operator)
	case ordered && (left.kind == "String" || left.kind == "Boolean"):
		return nil, p.wrong("Values of the type Edm.%s can only be compared with eq and ne.", left.kind)
	case left.distance() && !ordered:
		return nil, p.wrong("The result of geo.distance can only be compared with lt, le, gt and ge.")
	case left.distance() && v != nil && v.means() != (operator[0] == 'g'):
		return nil, p.wrong("In a lambda expression, geo.distance is compared with lt or le in any, and with gt or ge in all.")
	case v != nil && left.ranged && left.kind == "String" && v.means() != (operator == "ne"):
		return nil, p.wrong("In a lambda expression over a collection of strings, any allows eq and all allows ne.")
	}
	constant, value := right.constant, left.value
	if text, ok := constant.(string); ok && left.field != nil {
		constant = left.field.normalize(text)
	}
	return &operand{kind: "Boolean", test: func(e *env) bool {
		e.b.work(8)
		have := value(e)
		if have == nil || constant == nil {
			return !ordered && (have == nil && constant == nil) == (operator == "eq")
		}
		switch order, comparable := order(e.b, have, constant); operator {
		case "eq":
			return comparable && order == 0
		case "ne":
			return !comparable || order != 0
		case "gt":
			return comparable && order > 0
		case "ge":
			return comparable && order >= 0
		case "lt":
			return comparable && order < 0
		default:
			return comparable && order <= 0
		}
	}}, nil
}

func (o *operand) distance() bool { return o.called && o.kind == "Double" && o.field != nil }

// order compares two values of the same kind, neither of them null. It is not
// comparable if one of them is not a number.
func order(b *budget, left, right any) (order int, comparable bool) {
	switch l := left.(type) {
	case string:
		r := right.(string)
		b.work(min(len(l), len(r)))
		return cmp.Compare(l, r), true
	case bool:
		return cmp.Compare(truth(l), truth(right.(bool))), true
	case instant:
		return cmp.Compare(l, right.(instant)), true
	case int64:
		if r, ok := right.(int64); ok {
			return cmp.Compare(l, r), true
		}
		// The limits of the type are exact in a float64, except for the upper one.
		r := right.(float64)
		switch whole := math.Trunc(r); {
		case r != r:
			return 0, false
		case r >= 1<<63:
			return -1, true
		case r < -1<<63:
			return 1, true
		case l != int64(whole):
			return cmp.Compare(l, int64(whole)), true
		default:
			return cmp.Compare(whole, r), true
		}
	case float64:
		r, ok := right.(float64)
		if !ok {
			r = float64(right.(int64))
		}
		return cmp.Compare(l, r), l == l && r == r
	}
	return 0, false
}

func truth(b bool) int {
	if b {
		return 1
	}
	return 0
}

// unary parses "not a" or a single operand.
func (p *expression) unary() (*operand, error) {
	p.b.work(8)
	if p.depth++; p.depth > maxDepth {
		return nil, bad("Invalid expression: Recursion depth exceeded allowed limit.")
	}
	defer func() { p.depth-- }()
	not, err := p.take("not")
	if err != nil {
		return nil, err
	}
	if !not {
		return p.primary()
	}
	// Not a pointer: a lambda expression inside can move the slice.
	last := len(p.ranges) - 1
	if last >= 0 {
		p.ranges[last].nots++
	}
	o, err := p.unary()
	if last >= 0 {
		p.ranges[last].nots--
	}
	if err != nil {
		return nil, err
	}
	if o.kind != "Boolean" || o.fixed {
		return nil, p.wrong("A unary operator with an incompatible type was detected. Found operand type 'Edm.%s' for operator kind 'Not'.", o.kind)
	}
	o = o.condition()
	test := o.test
	return &operand{kind: "Boolean", ands: o.ands, ors: o.ors, test: func(e *env) bool { return !test(e) }}, nil
}

func (p *expression) primary() (*operand, error) {
	word := p.word
	switch p.kind {
	case '(':
		if err := p.next(); err != nil {
			return nil, err
		}
		o, err := p.condition()
		if err == nil {
			err = p.need(")")
		}
		return o, err
	case 's':
		return constant("String", word), p.next()
	case 'c':
		if v, err := strconv.ParseInt(word, 10, 64); err == nil {
			return constant("Int64", v), p.next()
		}
		if strings.Contains(word, ":") {
			if v, ok := parse("DateTimeOffset", word); ok {
				return constant("DateTimeOffset", v), p.next()
			}
			return nil, p.wrong("A date needs the form 2026-01-31T23:59:59Z.")
		}
		if v, err := strconv.ParseFloat(word, 64); err == nil {
			return constant("Double", v), p.next()
		}
		if word == "-INF" {
			return constant("Double", math.Inf(-1)), p.next()
		}
		return nil, p.wrong("There is a number that cannot be read.")
	case 'n':
		switch word {
		case "null":
			return constant("null", nil), p.next()
		case "true", "false":
			return constant("Boolean", word == "true"), p.next()
		case "NaN", "INF":
			v, _ := parse("Double", word)
			return constant("Double", v), p.next()
		}
		if err := p.next(); err != nil {
			return nil, err
		}
		if p.kind != '(' {
			return p.path(word)
		}
		o, err := p.call(word)
		if err == nil {
			o.called = true
		}
		return o, err
	}
	return nil, p.wrong("An operand is missing.")
}

func constant(kind string, v any) *operand {
	return &operand{kind: kind, constant: v, fixed: true, value: func(*env) any { return v }}
}

// path parses the rest of a path, which starts at the document or at a range
// variable and can end with a lambda expression.
func (p *expression) path(name string) (*operand, error) {
	get := func(e *env) any { return any(e.document) }
	f, collection := p.x.root.inner[name], false
	if i := slices.IndexFunc(p.ranges, func(v rangeVariable) bool { return v.name == name }); i >= 0 {
		f, get = p.ranges[i].over, func(e *env) any { return e.ranges[i] }
		if p.kind != '/' {
			return &operand{kind: f.kind, field: f, ranged: true, value: normalized(f, get)}, nil
		}
	} else if f == nil {
		return nil, p.wrong("The index has no field %.128q.", name)
	} else if len(p.ranges) > 0 {
		return nil, p.wrong("A lambda expression can only use the fields of its range variables, not %s.", f.path)
	} else {
		get, collection = member(name, get), f.collection
	}
	for p.kind == '/' {
		if err := p.next(); err != nil {
			return nil, err
		}
		step := p.word
		if p.kind != 'n' {
			return nil, p.wrong("The name of a field is missing.")
		}
		if err := p.next(); err != nil {
			return nil, err
		}
		if (step == "any" || step == "all") && p.kind == '(' {
			if !collection {
				return nil, p.wrong("%s is not a collection, so %s cannot be used.", f.path, step)
			}
			return p.lambda(f, get, step == "all")
		}
		if collection {
			return nil, p.wrong("The field %s is a collection. Use any or all.", f.path)
		}
		if f = f.inner[step]; f == nil {
			return nil, p.wrong("The index has no field %.128q there.", step)
		}
		get, collection = member(step, get), f.collection
	}
	switch {
	case collection:
		return nil, p.wrong("The field %s is a collection. Use any or all.", f.path)
	case f.kind != "ComplexType" && !*f.Filterable && !p.sorting:
		return nil, p.wrong("The field %s is not filterable.", f.path)
	}
	return &operand{kind: f.kind, field: f, value: normalized(f, get)}, nil
}

func member(name string, of func(*env) any) func(*env) any {
	return func(e *env) any {
		parent, _ := of(e).(map[string]any)
		return parent[name]
	}
}

func normalized(f *field, get func(*env) any) func(*env) any {
	if f.Normalizer == nil {
		return get
	}
	return func(e *env) any {
		v := get(e)
		if s, ok := v.(string); ok {
			e.b.work(len(s))
			return f.normalize(s)
		}
		return v
	}
}

// lambda parses what follows any or all: "()" or "(x: condition)".
func (p *expression) lambda(f *field, get func(*env) any, all bool) (*operand, error) {
	if f.kind != "ComplexType" && !*f.Filterable {
		return nil, p.wrong("The field %s is not filterable.", f.path)
	}
	// The colon belongs to no other word, so the variable is read by hand.
	rest := p.text[p.at:]
	rest = strings.TrimLeft(rest[:min(len(rest), 256)], " ")
	if strings.HasPrefix(rest, ")") && !all {
		if err := p.next(); err != nil {
			return nil, err
		}
		return &operand{kind: "Boolean", test: func(e *env) bool { list, _ := get(e).([]any); return len(list) > 0 }}, p.next()
	}
	name, _, ok := strings.Cut(rest, ":")
	name = strings.TrimSpace(name)
	if !ok || !fieldName.MatchString(name) || p.x.root.inner[name] != nil || slices.ContainsFunc(p.ranges, func(v rangeVariable) bool { return v.name == name }) {
		return nil, p.wrong("A lambda expression has the form any(x: condition), where x is no field and no other variable.")
	}
	p.at += strings.IndexByte(p.text[p.at:], ':') + 1
	if err := p.next(); err != nil {
		return nil, err
	}
	depth := len(p.ranges)
	p.ranges = append(p.ranges, rangeVariable{name: name, over: f, all: all})
	o, err := p.condition()
	p.ranges = p.ranges[:depth]
	if err == nil {
		err = p.need(")")
	}
	if err != nil {
		return nil, err
	}
	test := o.test
	return &operand{kind: "Boolean", test: func(e *env) bool {
		list, _ := get(e).([]any)
		e.ranges = append(e.ranges[:depth], nil)
		for _, item := range list {
			e.b.work(8)
			if e.ranges[depth] = item; test(e) != all {
				return !all
			}
		}
		return all
	}}, nil
}

// call parses the arguments of a function. "(" was not read yet.
func (p *expression) call(name string) (*operand, error) {
	if err := p.next(); err != nil {
		return nil, err
	}
	switch name {
	case "search.in":
		return p.in()
	case "search.ismatch", "search.ismatchscoring":
		return p.match(name == "search.ismatchscoring")
	case "geo.distance":
		return p.distance()
	case "search.score":
		if p.sorting {
			return &operand{kind: "Double", value: func(e *env) any { return e.score }}, p.need(")")
		}
		return nil, p.wrong("search.score can only be used to sort.")
	case "geo.intersects":
		return nil, p.wrong("The simulator does not have geo.intersects.")
	}
	return nil, p.wrong("There is no function %.128q.", name)
}

// strings reads the string arguments up to the end of a call.
func (p *expression) strings(most int) ([]string, error) {
	var out []string
	for {
		if p.kind != 's' || len(out) == most {
			return nil, p.wrong("The arguments of the function are wrong. It takes at most %d strings here.", most)
		}
		out = append(out, p.word)
		if err := p.next(); err != nil {
			return nil, err
		}
		if more, err := p.take(","); err != nil || !more {
			if err == nil {
				err = p.need(")")
			}
			return out, err
		}
	}
}

func (p *expression) in() (*operand, error) {
	left, err := p.unary()
	if err == nil {
		err = p.need(",")
	}
	if err != nil {
		return nil, err
	}
	if left.kind != "String" || left.fixed {
		return nil, p.wrong("The first argument of search.in is a string field or a range variable over strings.")
	}
	if v := p.inner(); v != nil && left.ranged && v.means() {
		return nil, p.wrong("In a lambda expression over a collection of strings, any allows search.in and all allows not search.in.")
	}
	arguments, err := p.strings(2)
	if err != nil {
		return nil, err
	}
	between := append(arguments, " ,")[1]
	p.b.work(8 * (len(arguments[0]) + len(between)))
	separators := map[rune]bool{}
	for _, r := range between {
		separators[r] = true
	}
	set, words := map[string]bool{}, 0
	for word := range strings.FieldsFuncSeq(arguments[0], func(r rune) bool { return separators[r] }) {
		p.b.keep(len(word) + 64)
		if words++; words > maxInWords {
			return nil, p.wrong("search.in takes at most %d values.", maxInWords)
		}
		set[left.field.normalize(word)] = true
	}
	return &operand{kind: "Boolean", test: func(e *env) bool {
		s, ok := left.value(e).(string)
		e.b.work(len(s))
		return ok && set[s]
	}}, nil
}

func (p *expression) match(scoring bool) (*operand, error) {
	arguments, err := p.strings(4)
	if err != nil {
		return nil, err
	}
	switch {
	case p.sorting || !p.fullText:
		return nil, p.wrong("A full-text function cannot be used here.")
	case len(p.ranges) > 0:
		return nil, p.wrong("A full-text function cannot be used in a lambda expression.")
	case len(arguments) == 3:
		return nil, p.wrong("A full-text function takes 1, 2 or 4 arguments.")
	}
	arguments = append(arguments, []string{"", "", "simple", "any"}[len(arguments):]...)
	fields, full, mode := arguments[1], arguments[2], arguments[3]
	if full != "simple" && full != "full" || mode != "any" && mode != "all" {
		return nil, p.wrong("The third argument of a full-text function is 'simple' or 'full', and the fourth one 'any' or 'all'.")
	}
	n, err := p.search(p.b, arguments[0], fields, full == "full", mode == "all")
	if err != nil {
		return nil, err
	}
	return &operand{kind: "Boolean", test: func(e *env) bool {
		matched, score := n.match(e.b, e.hits)
		if matched && scoring {
			e.score += score
		}
		return matched
	}}, nil
}

// distance parses the arguments of geo.distance: a field and a point, in any
// order. A document without the point has the largest distance when it is
// sorted, and matches no comparison.
func (p *expression) distance() (*operand, error) {
	var place *operand
	var to *point
	for i := range 2 {
		if p.kind == 'p' {
			var lon, lat float64
			inner, ok := strings.CutPrefix(strings.ToUpper(strings.TrimSpace(p.word)), "POINT")
			parts := strings.Fields(strings.Trim(inner, " ()"))
			if ok && len(parts) == 2 {
				var err1, err2 error
				lon, err1 = strconv.ParseFloat(parts[0], 64)
				lat, err2 = strconv.ParseFloat(parts[1], 64)
				ok = err1 == nil && err2 == nil
			}
			if to = (&point{lon, lat}); !ok || len(parts) != 2 || !to.valid() {
				return nil, p.wrong("A point has the form geography'POINT(longitude latitude)'.")
			}
			if err := p.next(); err != nil {
				return nil, err
			}
		} else {
			o, err := p.unary()
			if err != nil {
				return nil, err
			}
			place = o
		}
		if err := p.need([]string{",", ")"}[i]); err != nil {
			return nil, err
		}
	}
	if place == nil || to == nil || place.kind != "GeographyPoint" {
		return nil, p.wrong("geo.distance needs a field of the type Edm.GeographyPoint and a point.")
	}
	value, at := place.value, *to
	return &operand{kind: "Double", field: place.field, value: func(e *env) any {
		from, ok := value(e).(point)
		if !ok {
			return nil
		}
		return from.distance(at)
	}}, nil
}

// distance is the length of the great circle in kilometers on a sphere with
// the mean radius of the earth.
func (p point) distance(q point) float64 {
	const radius, degree = 6371.0088, math.Pi / 180
	lat, lon := math.Sin((q.lat-p.lat)*degree/2), math.Sin((q.lon-p.lon)*degree/2)
	h := lat*lat + math.Cos(p.lat*degree)*math.Cos(q.lat*degree)*lon*lon
	return 2 * radius * math.Asin(math.Sqrt(min(h, 1)))
}

// sortKey is one criterion of an order.
type sortKey struct {
	value func(*env) any
	down  bool
	geo   bool
}

// orders parses the value of orderby.
func (q *query) orders(b *budget, text string) ([]sortKey, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	p, err := q.expression(b, text)
	if err != nil {
		return nil, err
	}
	p.sorting = true
	var out []sortKey
	for {
		if len(out) == maxOrders {
			return nil, bad("$orderby has at most %d clauses.", maxOrders)
		}
		o, err := p.unary()
		if err != nil {
			return nil, err
		}
		if o.fixed || o.test != nil || o.field != nil && (o.field.kind == "ComplexType" || !*o.field.Sortable) || o.kind == "GeographyPoint" {
			return nil, p.wrong("$orderby takes sortable fields, geo.distance and search.score.")
		}
		key := sortKey{value: o.value, geo: o.distance()}
		if up, err := p.take("asc"); err != nil {
			return nil, err
		} else if !up {
			if key.down, err = p.take("desc"); err != nil {
				return nil, err
			}
		}
		out = append(out, key)
		if more, err := p.take(","); err != nil {
			return nil, err
		} else if !more {
			break
		}
	}
	if p.kind != 0 {
		return nil, p.wrong("$orderby has the form \"field asc, field desc\".")
	}
	return out, nil
}

// compare orders two values of a key. Null is less than every other value,
// except that a document without a point is the farthest one.
func (k sortKey) compare(b *budget, left, right any) int {
	out := 0
	switch {
	case left == nil && right == nil:
	case left == nil || right == nil:
		if out = -1; (right == nil) != k.geo {
			out = 1
		}
	default:
		out, _ = order(b, left, right)
	}
	if k.down {
		return -out
	}
	return out
}
