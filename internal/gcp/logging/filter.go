package logging

import (
	"cmp"
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/budget"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/filter"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	maxFilter = 20_000 // characters, the limit of Cloud Logging
	step      = 16     // what looking at one value takes from the budget
)

// kind is the type of a field of a LogEntry.
type kind int

const (
	message kind = iota
	text
	number
	boolean
	stamp
	duration
	level   // a severity
	labels  // any name, with a text
	label   // one of these texts
	payload // any name, with any JSON value
)

type field struct {
	kind
	fields map[string]field // of a message
}

// logEntry has the fields that a filter can name.
var logEntry = field{fields: map[string]field{
	"logName": {kind: text}, "insertId": {kind: text}, "textPayload": {kind: text}, "trace": {kind: text}, "spanId": {kind: text}, "traceSampled": {kind: boolean},
	"severity": {kind: level}, "timestamp": {kind: stamp}, "receiveTimestamp": {kind: stamp}, "labels": {kind: labels}, "jsonPayload": {kind: payload}, "protoPayload": {kind: payload},
	"resource":  {fields: map[string]field{"type": {kind: text}, "labels": {kind: labels}}},
	"metadata":  {fields: map[string]field{"systemLabels": {kind: payload}, "userLabels": {kind: labels}}},
	"operation": {fields: map[string]field{"id": {kind: text}, "producer": {kind: text}, "first": {kind: boolean}, "last": {kind: boolean}}},
	"httpRequest": {fields: map[string]field{"requestMethod": {kind: text}, "requestUrl": {kind: text}, "requestSize": {kind: number}, "status": {kind: number}, "responseSize": {kind: number},
		"userAgent": {kind: text}, "remoteIp": {kind: text}, "serverIp": {kind: text}, "referer": {kind: text}, "latency": {kind: duration}, "cacheLookup": {kind: boolean},
		"cacheHit": {kind: boolean}, "cacheValidatedWithOriginServer": {kind: boolean}, "cacheFillBytes": {kind: number}, "protocol": {kind: text}}},
	"sourceLocation": {fields: map[string]field{"file": {kind: text}, "line": {kind: number}, "function": {kind: text}}},
	"split":          {fields: map[string]field{"uid": {kind: text}, "index": {kind: number}, "totalSplits": {kind: number}}},
}}

// resolve finds the field of a path and writes the path as LogEntry does. The
// language ignores the case of its names, but not of those that a user chose.
func resolve(path []string) ([]string, kind, bool) {
	f, found := logEntry, []string{}
	for i, name := range path {
		switch f.kind {
		case labels: // the key of a label can have periods
			return append(found, strings.Join(path[i:], ".")), label, true
		case payload:
			return append(found, path[i:]...), payload, true
		}
		known := false
		for official, child := range f.fields {
			if strings.EqualFold(official, name) {
				f, found, known = child, append(found, official), true
				break
			}
		}
		if !known {
			return nil, 0, false
		}
	}
	return found, f.kind, true
}

// comparison compares a field with a value. Without a path it is a value alone,
// which any field can have.
type comparison struct {
	op   string
	path []string
	kind kind // message without a path
	operand
}

type query = filter.Node[*comparison]

// operand is a value of a filter in every type that it can be converted to.
type operand struct {
	exists, isNull  bool   // the forms :* and NULL_VALUE
	folded          string // in lower case, as texts are compared
	number, level   *float64
	boolean         *bool
	stamp, duration *int64
	pattern         *regexp.Regexp
	program         int // instructions of the pattern
}

type parser struct {
	filter.Parser[*comparison]
	e *Engine
}

// parse reads the Logging query language.
func (e *Engine) parse(text string) (*query, error) {
	p := &parser{e: e}
	return p.Parse(text, maxFilter, p.term)
}

var operators = []string{"<=", ">=", "!=", "=~", "!~", "=", ":", "<", ">"}

// term reads a comparison, a function or a value alone.
func (p *parser) term() (*query, error) {
	if p.Next(`"`) {
		alone, err := p.Quoted(false)
		return filter.Term(&comparison{op: ":", operand: convert(alone)}), err
	}
	word := p.Word()
	if word == "" || word == "AND" || word == "OR" || word == "NOT" {
		return nil, p.Wrong("The name of a field or a value is missing")
	}
	name, path, quotes := word, strings.Split(word, "."), false
	for strings.HasSuffix(word, ".") && p.Next(`"`) { // as in labels."a/b".c
		part, err := p.Quoted(false)
		if err != nil {
			return nil, err
		}
		path[len(path)-1], quotes = part, true
		if word = p.Word(); word != "" {
			path = append(path, strings.Split(strings.TrimPrefix(word, "."), ".")...)
		}
	}
	if p.Next("(") {
		return p.function(name)
	}
	op := p.Operator(operators)
	if op == "" && quotes {
		return nil, p.Wrong("An operator is missing")
	}
	if op == "" {
		return filter.Term(&comparison{op: ":", operand: convert(name)}), nil
	}
	path, kind, known := resolve(path)
	if !known {
		return nil, rest.Invalid("The filter names a field that a LogEntry does not have. It begins with %.200s.", name)
	}
	if op != ":" && (kind == message || kind == labels || kind == payload && len(path) == 1) {
		return nil, rest.Invalid("The filter compares %.200s, which has fields of its own. Name one of them, or use the operator \":\".", name)
	}
	if p.Minus() {
		return nil, p.Wrong("A value that begins with a hyphen must be in double quotes")
	}
	return p.Value(func() (*query, error) {
		c, err := p.value(op, path, kind)
		return filter.Term(c), err
	})
}

// value reads the right side of a comparison, or one part of it when that is
// an expression in parentheses.
func (p *parser) value(op string, path []string, kind kind) (*comparison, error) {
	c, expression := &comparison{op: op, path: path, kind: kind}, op == "=~" || op == "!~"
	if p.Next(`"`) {
		given, err := p.Quoted(expression)
		if c.operand = convert(given); err == nil && expression {
			c.pattern, c.program, err = filter.Expression(given)
		}
		return c, err
	}
	word := p.Word()
	switch {
	case word == "":
		return nil, p.Wrong("A value is missing")
	case expression:
		return nil, p.Wrong("A regular expression must be in double quotes")
	case strings.Contains(word, "*") && (word != "*" || op != ":"):
		return nil, p.Wrong("A value with an asterisk must be in double quotes")
	}
	c.operand = convert(word)
	c.exists, c.isNull = word == "*", word == "NULL_VALUE"
	return c, nil
}

// function reads the functions that need nothing but the name of the log.
func (p *parser) function(name string) (*query, error) {
	p.Take("(")
	argument, err := "", error(nil)
	if p.Next(`"`) {
		argument, err = p.Quoted(false)
	} else {
		argument = p.Word()
	}
	if err != nil {
		return nil, err
	}
	switch {
	case name == "log_id" && p.Take(")"):
		return filter.Term(&comparison{op: "=", path: []string{"logName"}, kind: text, operand: convert(p.e.logNameOf(argument))}), nil
	case name == "source" && p.Take(")"):
		if project, ok := strings.CutPrefix(argument, "projects/"); ok && p.e.ours(project) {
			return filter.All[*comparison](), nil
		}
		return filter.None[*comparison](), nil
	}
	return nil, rest.Invalid("The simulator evaluates only the functions log_id(\"...\") and source(projects/...), not %.64s.", name)
}

var durationText = regexp.MustCompile(`^-?[0-9]{1,12}(\.[0-9]{1,9})?(ns|us|ms|s|m|h)$`)

func convert(given string) operand {
	o := operand{folded: strings.ToLower(given)}
	if n, err := strconv.ParseFloat(given, 64); err == nil {
		o.number, o.level = &n, &n
	}
	if at := slices.Index(severities, strings.ToUpper(given)); at >= 0 {
		n := float64(at * 100)
		o.level = &n
	}
	if o.folded == "true" || o.folded == "false" {
		is := o.folded == "true"
		o.boolean = &is
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999Z0700", "2006-01-02T15:04:05.999999999", time.DateOnly} {
		if at, err := time.Parse(layout, given); err == nil && o.stamp == nil {
			// The times of entries are far inside what an int64 can hold.
			n := time.Unix(max(min(at.Unix(), 1<<33), -1<<33), int64(at.Nanosecond())).UnixNano()
			o.stamp = &n
		}
	}
	if durationText.MatchString(given) {
		if d, err := time.ParseDuration(given); err == nil {
			n := int64(d)
			o.duration = &n
		}
	}
	return o
}

// times returns the range of time that all selected entries are in, as far as
// the comparisons of timestamp tell it.
func times(n *query) (low, high int64) {
	low, high = math.MinInt64, math.MaxInt64
	if n.Op == "AND" {
		for _, part := range n.Parts {
			from, to := times(part)
			low, high = max(low, from), min(high, to)
		}
	}
	c := n.Term
	if c == nil || c.kind != stamp || c.path[0] != "timestamp" || c.stamp == nil {
		return low, high
	}
	switch at := *c.stamp; c.op {
	case "=", ":":
		return at, at
	case ">":
		return at + 1, high
	case ">=":
		return at, high
	case "<":
		return low, at - 1
	case "<=":
		return low, at
	}
	return low, high
}

// selects reports whether a filter selects an entry, given as it is stored.
// The comparisons spend what each of their steps takes. They cannot stop the
// walk through the filter, so once the budget is used up they are just false.
func selects(b *budget.Budget, n *query, raw []byte) (bool, error) {
	if err := b.Spend(len(raw) + rowBytes); err != nil {
		return false, err
	}
	if n.Op == "AND" && len(n.Parts) == 0 {
		return true, nil
	}
	var entry map[string]any
	if err := json.Unmarshal(raw, &entry); err != nil {
		return false, err
	}
	matches := n.Selects(func(c *comparison) bool { return b.Spend(step) == nil && c.matches(b, entry) })
	return matches, b.Err()
}

func (c *comparison) matches(b *budget.Budget, entry map[string]any) bool {
	if c.path == nil {
		return c.has(b, entry)
	}
	values := look(b, entry, c.path)
	switch {
	case c.exists:
		return len(values) > 0
	case len(values) == 0 && c.kind != message && c.kind < labels:
		values = []any{nil} // a field of the message itself has its default value
	}
	return slices.ContainsFunc(values, func(v any) bool { return c.compare(b, v) })
}

// look returns the values at a path, none if it is missing. A list stands for
// each of its elements.
func look(b *budget.Budget, v any, path []string) []any {
	_ = b.Spend(step)
	switch v := v.(type) {
	case []any:
		all := []any{}
		for _, item := range v {
			all = append(all, look(b, item, path)...)
		}
		return all
	case map[string]any:
		if len(path) > 0 {
			child, found := v[path[0]]
			if !found {
				return nil
			}
			return look(b, child, path[1:])
		}
	}
	if len(path) > 0 {
		return nil
	}
	return []any{v}
}

// has reports whether any value inside v has the operand as a part.
func (c *comparison) has(b *budget.Budget, v any) bool {
	_ = b.Spend(step)
	switch v := v.(type) {
	case []any:
		return slices.ContainsFunc(v, func(item any) bool { return c.has(b, item) })
	case map[string]any:
		for _, item := range v {
			if c.has(b, item) {
				return true
			}
		}
		return false
	}
	return c.compare(b, v)
}

// compare compares one value with the operand. When the operand cannot have
// the type of the value, no comparison is true, not even !=.
func (c *comparison) compare(b *budget.Budget, v any) bool {
	kind := c.kind
	if kind == message || kind == labels || kind == payload { // the value tells its type
		switch v := v.(type) {
		case nil:
			return c.isNull && c.op != "!=" || !c.isNull && c.op == "!="
		case map[string]any:
			return c.op == ":" && c.has(b, v)
		case float64:
			kind = number
		case bool:
			kind = boolean
		default:
			kind = text
		}
	}
	given, _ := v.(string)
	switch kind {
	case number:
		value, isNumber := v.(float64)
		if !isNumber { // protobuf JSON writes an int64 as a text
			value, _ = strconv.ParseFloat(given, 64)
		}
		return c.number != nil && c.ordered(cmp.Compare(value, *c.number))
	case boolean:
		value, _ := v.(bool)
		order := map[bool]int{true: 1}
		return c.boolean != nil && c.ordered(order[value]-order[*c.boolean])
	case level:
		return c.level != nil && c.ordered(cmp.Compare(float64(100*max(slices.Index(severities, given), 0)), *c.level))
	case stamp:
		at, err := time.Parse(time.RFC3339Nano, given)
		return err == nil && c.stamp != nil && c.ordered(cmp.Compare(at.UnixNano(), *c.stamp))
	case duration:
		value, _ := time.ParseDuration(given)
		return c.duration != nil && c.ordered(cmp.Compare(int64(value), *c.duration))
	}
	switch _ = b.Spend(len(given) * (1 + c.program/8)); {
	case c.isNull:
		return c.op == "!="
	case c.pattern != nil:
		return c.pattern.MatchString(given) == (c.op == "=~")
	case c.op == ":":
		return strings.Contains(strings.ToLower(given), c.folded)
	}
	return c.ordered(strings.Compare(strings.ToLower(given), c.folded))
}

func (c *comparison) ordered(order int) bool {
	switch c.op {
	case "=", ":":
		return order == 0
	case "!=":
		return order != 0
	case "<":
		return order < 0
	case "<=":
		return order <= 0
	case ">":
		return order > 0
	case ">=":
		return order >= 0
	}
	return false // a regular expression matches only texts
}
