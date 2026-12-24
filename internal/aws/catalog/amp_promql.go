package catalog

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"regexp/syntax"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// The simulator evaluates a bounded subset of PromQL at one instant: number
// literals, instant vector selectors with =, !=, =~ and !~ matchers, the
// sum, min, max, avg and count aggregations with by or without, unary minus,
// and + - * / and comparison operators (with optional bool) where at least
// one side is a scalar. Anything else is refused as unsupported.
const ampLookback = 5 * time.Minute

const (
	ampMaxQueryBytes = 4096
	ampMaxQueryDepth = 64
	// ampMaxProgram bounds the instructions the regular expressions of a query
	// compile to: matching a value takes up to their number times its length.
	// Only counted repetition such as .{0,1000} gets there in so short a query.
	ampMaxProgram = 10_000
	// ampMatchTime bounds the search for the series a query selects.
	ampMatchTime = 5 * time.Second
)

type ampExpr interface{}

type ampNumber struct{ value float64 }

type ampMatcher struct {
	name, op, value string
	re              *regexp.Regexp
}

type ampSelector struct{ matchers []ampMatcher }

type ampAggregate struct {
	op       string
	without  bool
	grouping []string
	expr     ampExpr
}

type ampBinary struct {
	op          string
	returnsBool bool
	lhs, rhs    ampExpr
}

type ampNegate struct{ expr ampExpr }

type ampToken struct {
	kind string // ident, number, string, op, eof
	text string
}

type ampParser struct {
	tokens  []ampToken
	pos     int
	depth   int
	program int // instructions of the regular expressions read so far
}

func ampUnsupported(format string, args ...any) error {
	return &ampError{400, "bad_data", "the simulator does not evaluate " + fmt.Sprintf(format, args...)}
}

func ampBadQuery(format string, args ...any) error {
	return &ampError{400, "bad_data", fmt.Sprintf(format, args...)}
}

func ampLex(text string) ([]ampToken, error) {
	var tokens []ampToken
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '#':
			for i < len(text) && text[i] != '\n' {
				i++
			}
		case c == '_' || c == ':' || c < 0x80 && unicode.IsLetter(rune(c)):
			j := i
			for j < len(text) && (text[j] == '_' || text[j] == ':' || text[j] < 0x80 && (unicode.IsLetter(rune(text[j])) || unicode.IsDigit(rune(text[j])))) {
				j++
			}
			tokens = append(tokens, ampToken{"ident", text[i:j]})
			i = j
		case c >= '0' && c <= '9' || c == '.' && i+1 < len(text) && text[i+1] >= '0' && text[i+1] <= '9':
			j := i
			for j < len(text) && (text[j] >= '0' && text[j] <= '9' || text[j] == '.' || text[j] == 'e' || text[j] == 'E' ||
				(text[j] == '+' || text[j] == '-') && (text[j-1] == 'e' || text[j-1] == 'E') || text[j] >= 'a' && text[j] <= 'z' || text[j] >= 'A' && text[j] <= 'Z') {
				j++
			}
			tokens = append(tokens, ampToken{"number", text[i:j]})
			i = j
		case c == '"' || c == '\'' || c == '`':
			j := i + 1
			for j < len(text) && text[j] != c {
				if text[j] == '\\' && c != '`' {
					j++
				}
				j++
			}
			if j >= len(text) {
				return nil, ampBadQuery("unterminated string")
			}
			raw := text[i : j+1]
			var value string
			var err error
			switch c {
			case '`':
				value = raw[1 : len(raw)-1]
			case '\'':
				value, err = strconv.Unquote(`"` + strings.ReplaceAll(strings.ReplaceAll(raw[1:len(raw)-1], `\'`, `'`), `"`, `\"`) + `"`)
			default:
				value, err = strconv.Unquote(raw)
			}
			if err != nil {
				return nil, ampBadQuery("invalid string %s", raw)
			}
			tokens = append(tokens, ampToken{"string", value})
			i = j + 1
		default:
			two := ""
			if i+1 < len(text) {
				two = text[i : i+2]
			}
			switch two {
			case "!=", "=~", "!~", "==", "<=", ">=":
				tokens = append(tokens, ampToken{"op", two})
				i += 2
				continue
			}
			if !strings.ContainsRune("(){}[],=<>+-*/%^@", rune(c)) {
				return nil, ampBadQuery("unexpected character %q", c)
			}
			tokens = append(tokens, ampToken{"op", string(c)})
			i++
		}
	}
	return append(tokens, ampToken{kind: "eof"}), nil
}

// ampParse parses a query of the supported subset.
func ampParse(text string) (ampExpr, error) {
	if len(text) > ampMaxQueryBytes {
		return nil, ampBadQuery("the query exceeds the simulator's %d-byte bound", ampMaxQueryBytes)
	}
	tokens, err := ampLex(text)
	if err != nil {
		return nil, err
	}
	p := &ampParser{tokens: tokens}
	expr, err := p.binary(0)
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != "eof" {
		return nil, p.unexpected(t)
	}
	return expr, nil
}

func (p *ampParser) peek() ampToken { return p.tokens[p.pos] }
func (p *ampParser) next() ampToken { t := p.tokens[p.pos]; p.pos++; return t }

func (p *ampParser) unexpected(t ampToken) error {
	switch {
	case t.kind == "eof":
		return ampBadQuery("unexpected end of query")
	case t.text == "[":
		return ampUnsupported("range vectors")
	case t.text == "@" || t.kind == "ident" && t.text == "offset":
		return ampUnsupported("offset or @ modifiers")
	case t.kind == "ident" && (t.text == "and" || t.text == "or" || t.text == "unless"):
		return ampUnsupported("set operators")
	case t.kind == "ident" && (t.text == "on" || t.text == "ignoring" || t.text == "group_left" || t.text == "group_right"):
		return ampUnsupported("vector matching")
	case t.text == "^" || t.text == "%":
		return ampUnsupported("the %s operator", t.text)
	}
	return ampBadQuery("unexpected %q", t.text)
}

var ampPrecedence = map[string]int{"==": 1, "!=": 1, "<": 1, ">": 1, "<=": 1, ">=": 1, "+": 2, "-": 2, "*": 3, "/": 3}

func ampComparison(op string) bool { return ampPrecedence[op] == 1 }

func (p *ampParser) binary(min int) (ampExpr, error) {
	p.depth++
	defer func() { p.depth-- }()
	if p.depth > ampMaxQueryDepth {
		return nil, ampBadQuery("the query nests deeper than the simulator's bound of %d", ampMaxQueryDepth)
	}
	lhs, err := p.unary()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		prec := ampPrecedence[t.text]
		if t.kind != "op" || prec == 0 || prec < min {
			return lhs, nil
		}
		p.next()
		returnsBool := false
		if ampComparison(t.text) && p.peek().kind == "ident" && p.peek().text == "bool" {
			p.next()
			returnsBool = true
		}
		if nt := p.peek(); nt.kind == "ident" && (nt.text == "on" || nt.text == "ignoring") {
			return nil, p.unexpected(nt)
		}
		rhs, err := p.binary(prec + 1)
		if err != nil {
			return nil, err
		}
		lhs = &ampBinary{op: t.text, returnsBool: returnsBool, lhs: lhs, rhs: rhs}
	}
}

func (p *ampParser) unary() (ampExpr, error) {
	if t := p.peek(); t.kind == "op" && (t.text == "-" || t.text == "+") {
		p.next()
		p.depth++
		defer func() { p.depth-- }()
		if p.depth > ampMaxQueryDepth {
			return nil, ampBadQuery("the query nests deeper than the simulator's bound of %d", ampMaxQueryDepth)
		}
		expr, err := p.unary()
		if err != nil || t.text == "+" {
			return expr, err
		}
		return &ampNegate{expr}, nil
	}
	expr, err := p.primary()
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.text == "[" || t.text == "@" || t.kind == "ident" && t.text == "offset" {
		return nil, p.unexpected(t)
	}
	return expr, nil
}

var ampAggregations = map[string]bool{"sum": true, "min": true, "max": true, "avg": true, "count": true}

var ampOtherAggregations = map[string]bool{"stddev": true, "stdvar": true, "topk": true, "bottomk": true, "quantile": true, "count_values": true, "group": true, "limitk": true, "limit_ratio": true}

func (p *ampParser) primary() (ampExpr, error) {
	t := p.next()
	switch t.kind {
	case "number":
		return ampParseNumber(t.text)
	case "string":
		return nil, ampUnsupported("string literals")
	case "op":
		switch t.text {
		case "(":
			expr, err := p.binary(0)
			if err != nil {
				return nil, err
			}
			if c := p.next(); c.text != ")" {
				return nil, p.unexpected(c)
			}
			return expr, nil
		case "{":
			return p.selector("")
		}
		return nil, p.unexpected(t)
	case "ident":
		lower := strings.ToLower(t.text)
		if lower == "inf" || lower == "nan" {
			return ampParseNumber(t.text)
		}
		if ampAggregations[t.text] || ampOtherAggregations[t.text] {
			if n := p.peek(); n.text == "(" || n.kind == "ident" && (n.text == "by" || n.text == "without") {
				if !ampAggregations[t.text] {
					return nil, ampUnsupported("the %s aggregation", t.text)
				}
				return p.aggregate(t.text)
			}
		}
		if p.peek().text == "(" {
			return nil, ampUnsupported("functions such as %s", t.text)
		}
		if t.text == "bool" || t.text == "by" || t.text == "without" || t.text == "offset" {
			return nil, p.unexpected(t)
		}
		if p.peek().text == "{" {
			p.next()
			return p.selector(t.text)
		}
		return &ampSelector{matchers: []ampMatcher{{name: "__name__", op: "=", value: t.text}}}, nil
	}
	return nil, p.unexpected(t)
}

func ampParseNumber(text string) (ampExpr, error) {
	value, err := strconv.ParseFloat(text, 64)
	if err != nil && !strings.Contains(err.Error(), "value out of range") {
		return nil, ampBadQuery("invalid number %q", text)
	}
	return &ampNumber{value}, nil
}

func (p *ampParser) grouping() ([]string, error) {
	if t := p.next(); t.text != "(" {
		return nil, p.unexpected(t)
	}
	var labels []string
	for {
		t := p.next()
		if t.text == ")" {
			return labels, nil
		}
		if t.kind != "ident" || !ampLabelName.MatchString(t.text) {
			return nil, p.unexpected(t)
		}
		labels = append(labels, t.text)
		if n := p.next(); n.text == ")" {
			return labels, nil
		} else if n.text != "," {
			return nil, p.unexpected(n)
		}
	}
}

func (p *ampParser) aggregate(op string) (ampExpr, error) {
	agg := &ampAggregate{op: op}
	modifier := func() error {
		if t := p.peek(); t.kind == "ident" && (t.text == "by" || t.text == "without") {
			if agg.grouping != nil || agg.without {
				return ampBadQuery("an aggregation takes one by or without clause")
			}
			p.next()
			labels, err := p.grouping()
			if err != nil {
				return err
			}
			agg.without, agg.grouping = t.text == "without", append([]string{}, labels...)
		}
		return nil
	}
	if err := modifier(); err != nil {
		return nil, err
	}
	if t := p.next(); t.text != "(" {
		return nil, p.unexpected(t)
	}
	expr, err := p.binary(0)
	if err != nil {
		return nil, err
	}
	if t := p.next(); t.text != ")" {
		if t.text == "," {
			return nil, ampBadQuery("%s takes one argument", op)
		}
		return nil, p.unexpected(t)
	}
	agg.expr = expr
	if err := modifier(); err != nil {
		return nil, err
	}
	return agg, nil
}

func (p *ampParser) selector(name string) (ampExpr, error) {
	sel := &ampSelector{}
	if name != "" {
		sel.matchers = append(sel.matchers, ampMatcher{name: "__name__", op: "=", value: name})
	}
	for {
		t := p.next()
		if t.text == "}" {
			break
		}
		if t.kind != "ident" || !ampLabelName.MatchString(t.text) {
			return nil, p.unexpected(t)
		}
		op := p.next()
		if op.text != "=" && op.text != "!=" && op.text != "=~" && op.text != "!~" {
			return nil, p.unexpected(op)
		}
		value := p.next()
		if value.kind != "string" {
			return nil, p.unexpected(value)
		}
		m := ampMatcher{name: t.text, op: op.text, value: value.text}
		if op.text == "=~" || op.text == "!~" {
			var err error
			if m.re, err = p.regexp(value.text); err != nil {
				return nil, err
			}
		}
		sel.matchers = append(sel.matchers, m)
		if n := p.next(); n.text == "}" {
			break
		} else if n.text != "," {
			return nil, p.unexpected(n)
		}
	}
	nonEmpty := false
	for _, m := range sel.matchers {
		if !m.matches("") {
			nonEmpty = true
		}
	}
	if !nonEmpty {
		return nil, ampBadQuery("vector selector must contain at least one non-empty matcher")
	}
	return sel, nil
}

// regexp compiles the anchored expression of a matcher, unless the query would
// then have too many instructions.
func (p *ampParser) regexp(text string) (*regexp.Regexp, error) {
	anchored := "^(?:" + text + ")$"
	tree, err := syntax.Parse(anchored, syntax.Perl)
	if err != nil {
		return nil, ampBadQuery("invalid regular expression %q", text)
	}
	if p.program += ampProgram(tree); p.program > ampMaxProgram {
		return nil, ampBadQuery("the regular expressions of the query need more than the simulator's bound of %d instructions; use smaller repetition counts", ampMaxProgram)
	}
	re, err := regexp.Compile(anchored)
	if err != nil {
		return nil, ampBadQuery("invalid regular expression %q", text)
	}
	return re, nil
}

// ampProgram counts the instructions a regular expression compiles to, before
// anything spells out its repetitions.
func ampProgram(re *syntax.Regexp) int {
	size := 0
	for _, sub := range re.Sub {
		size += ampProgram(sub)
	}
	switch re.Op {
	case syntax.OpLiteral:
		size = len(re.Rune)
	case syntax.OpCapture, syntax.OpStar:
		size += 2
	case syntax.OpPlus, syntax.OpQuest:
		size++
	case syntax.OpAlternate:
		size += len(re.Sub) - 1
	case syntax.OpRepeat:
		// x{2,} is xx+ and x{2,4} is xx(?:x(?:x)?)?.
		size = max(re.Min, re.Max, 1)*size + max(re.Max-re.Min, 2)
	}
	return max(size, 1)
}

func (m ampMatcher) matches(value string) bool {
	switch m.op {
	case "=":
		return value == m.value
	case "!=":
		return value != m.value
	}
	return m.re.MatchString(value) == (m.op == "=~")
}

// ampStored is one stored series, in time order: the samples written to it and
// the ones a recording rule made. key is its labels as ampEncodeLabels writes them.
type ampStored struct {
	key               string
	labels            []ampLabel
	samples, recorded []ampPoint
}

// latest returns the newest sample at or before t. At one time a written sample
// comes before a recorded one.
func (s *ampStored) latest(t int64) (newest ampPoint, found bool) {
	for _, points := range [2][]ampPoint{s.samples, s.recorded} {
		i := sort.Search(len(points), func(i int) bool { return points[i].ts > t }) - 1
		if i >= 0 && (!found || points[i].ts > newest.ts) {
			newest, found = points[i], true
		}
	}
	return newest, found
}

// value returns what an instant query at t reads: the latest sample in the
// lookback window (t-5m, t], unless it is a staleness marker.
func (s *ampStored) value(t int64) (float64, bool) {
	point, found := s.latest(t)
	return ampFloat(point.bits), found && point.ts > t-ampLookback.Milliseconds() && point.bits != ampStaleBits
}

// ampSample is one element of an instant vector.
type ampSample struct {
	labels []ampLabel
	value  float64
}

type ampValue struct {
	scalar bool
	number float64
	vector []ampSample
}

// samples returns the vector, or a scalar as the one sample without labels that
// Prometheus makes of it in a rule and in a range query.
func (v ampValue) samples() []ampSample {
	if v.scalar {
		return []ampSample{{value: v.number}}
	}
	return v.vector
}

func ampLabelValue(labels []ampLabel, name string) string {
	for _, l := range labels {
		if l.Name == name {
			return l.Value
		}
	}
	return ""
}

// ampSelected holds the series the selector of one expression matches. They
// are the same at every instant, so the matchers run once for all of them.
type ampSelected []*ampStored

// ampSelect runs the matchers of expr over series. It stops between two values
// when ctx ends or the search has taken ampMatchTime.
func ampSelect(ctx context.Context, expr ampExpr, series []ampStored) (ampSelected, error) {
	selectors := ampSelectors(expr, nil)
	if len(selectors) == 0 {
		return nil, nil
	}
	if len(selectors) > 1 {
		// Each selector gives a vector, and only an operator joins two.
		return nil, ampUnsupported("operators between two instant vectors")
	}
	ctx, cancel := context.WithTimeout(ctx, ampMatchTime)
	defer cancel()
	var selected ampSelected
search:
	for i := range series {
		s := &series[i]
		for _, m := range selectors[0].matchers {
			if err := ctx.Err(); errors.Is(err, context.DeadlineExceeded) {
				return nil, &ampError{503, "timeout", fmt.Sprintf("matching the stored series took longer than the simulator's bound of %s; use fewer or simpler matchers", ampMatchTime)}
			} else if err != nil {
				return nil, err
			}
			if !m.matches(ampLabelValue(s.labels, m.name)) {
				continue search
			}
		}
		selected = append(selected, s)
	}
	return selected, nil
}

func ampSelectors(expr ampExpr, found []*ampSelector) []*ampSelector {
	switch e := expr.(type) {
	case *ampSelector:
		return append(found, e)
	case *ampNegate:
		return ampSelectors(e.expr, found)
	case *ampAggregate:
		return ampSelectors(e.expr, found)
	case *ampBinary:
		return ampSelectors(e.rhs, ampSelectors(e.lhs, found))
	}
	return found
}

// ampWork estimates the work of evaluating expr once over its series, in units
// that took about 0.3 µs when measured: 1 for every series the selector or an
// operator visits, and 4 for every label an operator writes into a key, where
// 128 bytes of a label count as another label. count and labels describe the
// vector the expression passes on.
func ampWork(expr ampExpr, series ampSelected) (work, count, labels int) {
	keyed := true
	switch e := expr.(type) {
	case *ampSelector:
		for _, s := range series {
			for _, l := range s.labels {
				labels += 1 + (len(l.Name)+len(l.Value))/128
			}
		}
		return len(series), len(series), labels
	case *ampNegate:
		work, count, labels = ampWork(e.expr, series)
	case *ampAggregate:
		work, count, labels = ampWork(e.expr, series)
		keyed = e.without || len(e.grouping) > 0
	case *ampBinary:
		work, count, labels = ampWork(e.lhs, series)
		w, c, l := ampWork(e.rhs, series)
		work, count, labels = work+w, count+c, labels+l
	}
	if keyed {
		work += 4 * labels
	}
	return work + count, count, labels
}

// ampEval evaluates an expression at instant t (milliseconds) over the
// series ampSelect found for it.
func ampEval(expr ampExpr, series ampSelected, t int64) (ampValue, error) {
	switch e := expr.(type) {
	case *ampNumber:
		return ampValue{scalar: true, number: e.value}, nil
	case *ampNegate:
		v, err := ampEval(e.expr, series, t)
		if err != nil {
			return v, err
		}
		if v.scalar {
			return ampValue{scalar: true, number: -v.number}, nil
		}
		out := make([]ampSample, 0, len(v.vector))
		for _, s := range v.vector {
			out = append(out, ampSample{ampDropName(s.labels), -s.value})
		}
		return ampUnique(out)
	case *ampSelector:
		var out []ampSample
		for _, s := range series {
			if value, found := s.value(t); found {
				out = append(out, ampSample{s.labels, value})
			}
		}
		return ampValue{vector: out}, nil
	case *ampAggregate:
		v, err := ampEval(e.expr, series, t)
		if err != nil {
			return v, err
		}
		if v.scalar {
			return v, ampBadQuery("%s expects an instant vector", e.op)
		}
		type group struct {
			labels       []ampLabel
			value, count float64
		}
		groups := map[string]*group{}
		var order []string
		for _, s := range v.vector {
			var kept []ampLabel
			for _, l := range s.labels {
				listed := false
				for _, g := range e.grouping {
					if g == l.Name {
						listed = true
					}
				}
				if e.without && !listed && l.Name != "__name__" || !e.without && listed {
					kept = append(kept, l)
				}
			}
			key := ampEncodeLabels(kept)
			g := groups[key]
			if g == nil {
				g = &group{labels: kept, value: s.value}
				groups[key] = g
				order = append(order, key)
				if e.op == "count" {
					g.value = 0
				}
			} else {
				switch e.op {
				case "sum", "avg":
					g.value += s.value
				case "min":
					if s.value < g.value || math.IsNaN(g.value) {
						g.value = s.value
					}
				case "max":
					if s.value > g.value || math.IsNaN(g.value) {
						g.value = s.value
					}
				}
			}
			g.count++
		}
		out := make([]ampSample, 0, len(order))
		for _, key := range order {
			g := groups[key]
			switch e.op {
			case "count":
				g.value = g.count
			case "avg":
				g.value /= g.count
			}
			out = append(out, ampSample{g.labels, g.value})
		}
		return ampValue{vector: out}, nil
	case *ampBinary:
		lhs, err := ampEval(e.lhs, series, t)
		if err != nil {
			return lhs, err
		}
		rhs, err := ampEval(e.rhs, series, t)
		if err != nil {
			return rhs, err
		}
		comparison := ampComparison(e.op)
		switch {
		case lhs.scalar && rhs.scalar:
			if comparison && !e.returnsBool {
				return lhs, ampBadQuery("comparisons between scalars must use the bool modifier")
			}
			value, _ := ampApply(e.op, lhs.number, rhs.number)
			return ampValue{scalar: true, number: value}, nil
		case !lhs.scalar && !rhs.scalar:
			return lhs, ampUnsupported("operators between two instant vectors")
		}
		vector, scalar, left := lhs.vector, rhs.number, true
		if lhs.scalar {
			vector, scalar, left = rhs.vector, lhs.number, false
		}
		var out []ampSample
		for _, s := range vector {
			a, b := s.value, scalar
			if !left {
				a, b = scalar, s.value
			}
			value, keep := ampApply(e.op, a, b)
			switch {
			case comparison && e.returnsBool:
				out = append(out, ampSample{ampDropName(s.labels), value})
			case comparison:
				if keep {
					out = append(out, ampSample{s.labels, s.value})
				}
			default:
				out = append(out, ampSample{ampDropName(s.labels), value})
			}
		}
		return ampUnique(out)
	}
	return ampValue{}, ampBadQuery("unknown expression")
}

// ampApply returns the arithmetic result, or for a comparison 1 or 0 and
// whether it held.
func ampApply(op string, a, b float64) (float64, bool) {
	var held bool
	switch op {
	case "+":
		return a + b, true
	case "-":
		return a - b, true
	case "*":
		return a * b, true
	case "/":
		return a / b, true
	case "==":
		held = a == b
	case "!=":
		held = a != b
	case "<":
		held = a < b
	case ">":
		held = a > b
	case "<=":
		held = a <= b
	case ">=":
		held = a >= b
	}
	if held {
		return 1, true
	}
	return 0, false
}

func ampDropName(labels []ampLabel) []ampLabel {
	out := make([]ampLabel, 0, len(labels))
	for _, l := range labels {
		if l.Name != "__name__" {
			out = append(out, l)
		}
	}
	return out
}

func ampUnique(vector []ampSample) (ampValue, error) {
	seen := map[string]bool{}
	for _, s := range vector {
		key := ampEncodeLabels(s.labels)
		if seen[key] {
			return ampValue{}, &ampError{422, "execution", "vector cannot contain metrics with the same labelset"}
		}
		seen[key] = true
	}
	return ampValue{vector: vector}, nil
}

// ampFormat writes a sample value as Prometheus does.
func ampFormat(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func ampSortVector(vector []ampSample) {
	sort.Slice(vector, func(i, j int) bool { return ampEncodeLabels(vector[i].labels) < ampEncodeLabels(vector[j].labels) })
}
