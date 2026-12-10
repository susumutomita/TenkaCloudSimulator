package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
)

// The event-pattern matcher of the simulator's EventBridge. It implements a
// documented subset of the operators of
// https://docs.aws.amazon.com/eventbridge/latest/userguide/eb-event-patterns-content-based-filtering.html
// and refuses everything else when the pattern is stored or tested, so no
// accepted pattern is silently ignored.
//
// Supported, and nothing else:
//   - a nested object, which matches the same object in the event (an array of
//     objects in the event, nested arrays included, matches when any element
//     does; a missing parent matches only through {"exists": false} leaves);
//   - an array of alternatives per leaf (OR); every field of a pattern must
//     match (AND); an event array, flattened through nested arrays, matches
//     when any element matches;
//   - exact string, number (compared as binary64), true, false, null and "";
//   - {"prefix": s}, {"suffix": s}, {"equals-ignore-case": s};
//   - {"anything-but": x} where x is a string, a number, or a list of strings
//     or of numbers;
//   - {"numeric": [op, n]} and {"numeric": [lowerOp, n, upperOp, n]} with op
//     one of =, <, <=, >, >= and |n| <= 2^53;
//   - {"exists": true|false}.
//
// Refused: $or, cidr, wildcard, the nested forms of prefix, suffix and
// anything-but, and any other key.
const (
	eventPatternMaxChars   = 2048 // "Event pattern size" of the Classic table of the quota page
	eventPatternMaxDepth   = 10
	eventPatternMaxValues  = 100
	eventNumericIntegerMax = 9007199254740992 // 2^53
)

type eventMatcher struct {
	kind   string // exact, prefix, suffix, ignorecase, anythingbut, numeric, exists
	value  any    // string, float64, bool or nil for exact; string for prefix, suffix and ignorecase
	list   []any  // excluded values of anything-but
	bounds []eventBound
	flag   bool // exists
}

type eventBound struct {
	op string
	n  float64
}

type eventNode struct {
	object   map[string]*eventNode // non-nil for a nested object
	matchers []eventMatcher
}

func eventPatternError(format string, args ...any) error {
	return Failure("InvalidEventPatternException", "Event pattern is not valid: "+fmt.Sprintf(format, args...))
}

func parseEventPattern(text string) (*eventNode, error) {
	if len(text) > eventPatternMaxChars {
		return nil, eventPatternError("the pattern is longer than %d characters.", eventPatternMaxChars)
	}
	object, ok := decodeEventObject(text)
	if !ok {
		return nil, eventPatternError("it is not a single JSON object.")
	}
	return parseEventObject(object, 1)
}

func parseEventObject(object map[string]any, depth int) (*eventNode, error) {
	if len(object) == 0 {
		return nil, eventPatternError("an object needs at least one field.")
	}
	if depth > eventPatternMaxDepth {
		return nil, eventPatternError("objects are nested deeper than %d levels.", eventPatternMaxDepth)
	}
	node := &eventNode{object: map[string]*eventNode{}}
	for key, value := range object {
		if strings.HasPrefix(key, "$") {
			return nil, eventPatternError("the operator %q is not supported by the simulator.", key)
		}
		switch v := value.(type) {
		case map[string]any:
			child, err := parseEventObject(v, depth+1)
			if err != nil {
				return nil, err
			}
			node.object[key] = child
		case []any:
			child, err := parseEventLeaf(key, v)
			if err != nil {
				return nil, err
			}
			node.object[key] = child
		default:
			return nil, eventPatternError("the value of %q must be an array or an object.", key)
		}
	}
	return node, nil
}

func parseEventLeaf(key string, values []any) (*eventNode, error) {
	if len(values) == 0 || len(values) > eventPatternMaxValues {
		return nil, eventPatternError("the array of %q needs 1 to %d values.", key, eventPatternMaxValues)
	}
	leaf := &eventNode{}
	for _, value := range values {
		matcher, err := parseEventMatcher(key, value)
		if err != nil {
			return nil, err
		}
		leaf.matchers = append(leaf.matchers, matcher)
	}
	return leaf, nil
}

// eventNumber converts a JSON number inside the exactly representable range.
func eventNumber(value any) (float64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	if !strings.ContainsAny(number.String(), ".eE") {
		if whole, err := number.Int64(); err != nil || whole > eventNumericIntegerMax || whole < -eventNumericIntegerMax {
			return 0, false
		}
	}
	f, err := number.Float64()
	if err != nil || math.IsInf(f, 0) || math.Abs(f) > eventNumericIntegerMax {
		return 0, false
	}
	return f, true
}

func parseEventMatcher(key string, value any) (eventMatcher, error) {
	switch v := value.(type) {
	case nil, bool, string:
		return eventMatcher{kind: "exact", value: v}, nil
	case json.Number:
		f, ok := eventNumber(v)
		if !ok {
			return eventMatcher{}, eventPatternError("the number in %q is outside +/-2^53 and is not supported.", key)
		}
		return eventMatcher{kind: "exact", value: f}, nil
	case map[string]any:
		if len(v) != 1 {
			return eventMatcher{}, eventPatternError("a matcher of %q must have exactly one operator.", key)
		}
		for operator, argument := range v {
			return parseEventOperator(key, operator, argument)
		}
	}
	return eventMatcher{}, eventPatternError("a value of %q is not supported.", key)
}

func parseEventOperator(key, operator string, argument any) (eventMatcher, error) {
	switch operator {
	case "prefix", "suffix", "equals-ignore-case":
		text, ok := argument.(string)
		if !ok {
			return eventMatcher{}, eventPatternError("%q of %q needs a string; its nested forms are not supported by the simulator.", operator, key)
		}
		kind := map[string]string{"prefix": "prefix", "suffix": "suffix", "equals-ignore-case": "ignorecase"}[operator]
		return eventMatcher{kind: kind, value: text}, nil
	case "exists":
		flag, ok := argument.(bool)
		if !ok {
			return eventMatcher{}, eventPatternError("\"exists\" of %q needs true or false.", key)
		}
		return eventMatcher{kind: "exists", flag: flag}, nil
	case "anything-but":
		return parseAnythingBut(key, argument)
	case "numeric":
		return parseNumeric(key, argument)
	}
	return eventMatcher{}, eventPatternError("the operator %q of %q is not supported by the simulator.", operator, key)
}

func parseAnythingBut(key string, argument any) (eventMatcher, error) {
	items, isList := argument.([]any)
	if !isList {
		items = []any{argument}
	}
	if len(items) == 0 || len(items) > eventPatternMaxValues {
		return eventMatcher{}, eventPatternError("\"anything-but\" of %q needs 1 to %d values.", key, eventPatternMaxValues)
	}
	matcher := eventMatcher{kind: "anythingbut"}
	strs, nums := 0, 0
	for _, item := range items {
		switch v := item.(type) {
		case string:
			strs++
			matcher.list = append(matcher.list, v)
		case json.Number:
			f, ok := eventNumber(v)
			if !ok {
				return eventMatcher{}, eventPatternError("a number of \"anything-but\" in %q is outside +/-2^53.", key)
			}
			nums++
			matcher.list = append(matcher.list, f)
		default:
			return eventMatcher{}, eventPatternError("\"anything-but\" of %q takes strings or numbers; its nested forms are not supported by the simulator.", key)
		}
	}
	if strs > 0 && nums > 0 {
		return eventMatcher{}, eventPatternError("\"anything-but\" of %q must not mix strings and numbers.", key)
	}
	return matcher, nil
}

func parseNumeric(key string, argument any) (eventMatcher, error) {
	items, _ := argument.([]any)
	if len(items) != 2 && len(items) != 4 {
		return eventMatcher{}, eventPatternError("\"numeric\" of %q needs [operator, number] or two such pairs.", key)
	}
	matcher := eventMatcher{kind: "numeric"}
	for i := 0; i < len(items); i += 2 {
		op, _ := items[i].(string)
		n, ok := eventNumber(items[i+1])
		if !ok || !map[string]bool{"=": true, "<": true, "<=": true, ">": true, ">=": true}[op] {
			return eventMatcher{}, eventPatternError("\"numeric\" of %q has an unsupported operator or number.", key)
		}
		matcher.bounds = append(matcher.bounds, eventBound{op, n})
	}
	if len(matcher.bounds) == 2 {
		lower := func(op string) bool { return op == ">" || op == ">=" }
		upper := func(op string) bool { return op == "<" || op == "<=" }
		if !lower(matcher.bounds[0].op) || !upper(matcher.bounds[1].op) {
			return eventMatcher{}, eventPatternError("a numeric range of %q must be a lower bound (> or >=) and then an upper bound (< or <=).", key)
		}
	}
	return matcher, nil
}

// parseEventDocument decodes an event for matching, with numbers kept exact.
func parseEventDocument(text string) (map[string]any, error) {
	object, ok := decodeEventObject(text)
	if !ok {
		return nil, fmt.Errorf("the event is not a single JSON object")
	}
	return object, nil
}

// decodeEventObject decodes text that holds exactly one JSON object, with
// numbers kept exact. Decoder.More does not prove the input has ended (it
// reports false before a stray "]" or "}"), so a second Decode must reach
// the end of the input.
func decodeEventObject(text string) (map[string]any, bool) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var raw, extra any
	if err := decoder.Decode(&raw); err != nil {
		return nil, false
	}
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, false
	}
	object, ok := raw.(map[string]any)
	return object, ok
}

func (n *eventNode) matches(event map[string]any) bool {
	keys := make([]string, 0, len(n.object))
	for key := range n.object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		child := n.object[key]
		value, present := event[key]
		if child.object != nil {
			if !child.matchesValue(value) {
				return false
			}
			continue
		}
		if !child.leafMatches(value, present) {
			return false
		}
	}
	return true
}

// matchesValue matches a nested pattern against the event value of its field.
func (n *eventNode) matchesValue(value any) bool {
	// Ruler crushes arrays out at any depth: each object, also one inside a
	// nested array, is matched on its own as the field's value.
	objects := eventObjects(value)
	for _, object := range objects {
		if n.matches(object) {
			return true
		}
	}
	// A missing field, a scalar and an array holding no object have no field
	// below them, so the nested pattern is matched against no fields: only
	// exists:false leaves can hold, as Ruler's flattened keys show (an event
	// with "status":"PAID" has no status.x key).
	return len(objects) == 0 && n.matches(map[string]any{})
}

// eventObjects crushes the arrays of an event field out, at any depth, as
// Ruler does, and returns the objects the field holds.
func eventObjects(value any) []map[string]any {
	switch v := value.(type) {
	case map[string]any:
		return []map[string]any{v}
	case []any:
		var objects []map[string]any
		for _, item := range v {
			objects = append(objects, eventObjects(item)...)
		}
		return objects
	}
	return nil
}

// eventLeaves crushes the arrays of an event field out, at any depth, as
// Ruler does: it returns the scalar leaves the field offers and whether an
// object was found among them.
func eventLeaves(value any) (scalars []any, object bool) {
	switch v := value.(type) {
	case map[string]any:
		return nil, true
	case []any:
		scalars = []any{}
		for _, item := range v {
			leaves, found := eventLeaves(item)
			scalars, object = append(scalars, leaves...), object || found
		}
		return scalars, object
	}
	return []any{value}, false
}

func (n *eventNode) leafMatches(value any, present bool) bool {
	scalars, object := eventLeaves(value)
	// Operators work on leaf nodes: an object is not a leaf, and Ruler treats
	// the objects of an array as the field's value, so for "exists" an object
	// or an array holding only objects counts as absent. An empty array holds
	// no object and stays present; the documentation does not cover it.
	if object && len(scalars) == 0 {
		present = false
	}
	for _, matcher := range n.matchers {
		switch matcher.kind {
		case "exists":
			if matcher.flag == present {
				return true
			}
		case "anythingbut":
			// Arrays are matched per element: one element that is not excluded matches.
			if present && slicesAny(scalars, func(v any) bool { return !matcher.excludes(v) }) {
				return true
			}
		default:
			if present && slicesAny(scalars, matcher.matchesScalar) {
				return true
			}
		}
	}
	return false
}

func slicesAny(values []any, test func(any) bool) bool {
	for _, value := range values {
		if test(value) {
			return true
		}
	}
	return false
}

func eventEqual(pattern, value any) bool {
	switch p := pattern.(type) {
	case nil:
		return value == nil
	case string:
		s, ok := value.(string)
		return ok && s == p
	case bool:
		b, ok := value.(bool)
		return ok && b == p
	case float64:
		f, ok := eventNumber(value)
		return ok && f == p
	}
	return false
}

func (m eventMatcher) excludes(value any) bool {
	for _, excluded := range m.list {
		if eventEqual(excluded, value) {
			return true
		}
	}
	return false
}

func (m eventMatcher) matchesScalar(value any) bool {
	switch m.kind {
	case "exact":
		return eventEqual(m.value, value)
	case "prefix", "suffix", "ignorecase":
		s, ok := value.(string)
		if !ok {
			return false
		}
		want, _ := m.value.(string)
		switch m.kind {
		case "prefix":
			return strings.HasPrefix(s, want)
		case "suffix":
			return strings.HasSuffix(s, want)
		}
		return strings.EqualFold(s, want)
	}
	f, ok := eventNumber(value)
	if !ok {
		return false
	}
	for _, bound := range m.bounds {
		holds := map[string]bool{"=": f == bound.n, "<": f < bound.n, "<=": f <= bound.n, ">": f > bound.n, ">=": f >= bound.n}[bound.op]
		if !holds {
			return false
		}
	}
	return true
}

// eventMatches reports whether a parsed pattern matches an event document.
func eventMatches(pattern *eventNode, event map[string]any) bool { return pattern.matches(event) }

// validEventPattern is the storage-time check used by PutRule, TestEventPattern
// and the archive operations.
func validEventPattern(text string) error {
	_, err := parseEventPattern(text)
	return err
}

func eventJSON(value any) []byte {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return bytes.TrimRight(buffer.Bytes(), "\n")
}
