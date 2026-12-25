// Package eventfilter selects events as the filters of Azure Event Grid do.
// The resource catalog checks a filter with it before it stores one, and the
// data plane runs it.
package eventfilter

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const (
	maxFilters = 25
	maxValues  = 25
	maxText    = 512
	maxTypes   = 100
)

// ErrTooMuchWork says that a budget is spent.
var ErrTooMuchWork = errors.New("the filters need too much work for these events")

// Budget bounds the comparisons of one request.
type Budget int

func (b *Budget) spend(n int) error {
	if *b -= Budget(n); *b < 0 {
		return ErrTooMuchWork
	}
	return nil
}

// Event is what a filter reads. New lowers the case of its text, because Azure
// compares text without regard to case.
type Event struct {
	attributes map[string]any
	data       any
	subject    string
}

// New takes the attributes of an event by name, and its data.
func New(attributes map[string]any, data any) Event {
	e := Event{attributes: map[string]any{}, data: lower(data)}
	for name, value := range attributes {
		e.attributes[strings.ToLower(name)] = lower(value)
	}
	e.subject, _ = attributes["subject"].(string)
	return e
}

func lower(value any) any {
	switch v := value.(type) {
	case string:
		return strings.ToLower(v)
	case json.Number:
		n, _ := v.Float64()
		return n
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = lower(v[i])
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for name := range v {
			out[name] = lower(v[name])
		}
		return out
	}
	return value
}

// find returns the value of a key such as Subject or data.color.
func (e Event) find(key string) any {
	parts := strings.Split(key, ".")
	if !strings.EqualFold(parts[0], "data") {
		return e.attributes[strings.ToLower(key)]
	}
	value := e.data
	for _, part := range parts[1:] {
		object, _ := value.(map[string]any)
		value = object[part]
	}
	return value
}

// Filter is a compiled filter.
type Filter struct {
	types         []string
	begins, ends  string
	caseSensitive bool
	arrays        bool
	conditions    []condition
}

type condition struct {
	operator string // without Not
	not      bool
	key      string
	values   []any // string, float64, [2]float64 or bool
}

// Compile reads the filter of an event subscription. In a namespace the
// advanced filters are called filters, and they always look into arrays.
func Compile(properties map[string]any, namespace bool) (*Filter, error) {
	f := &Filter{arrays: namespace}
	f.begins, _ = properties["subjectBeginsWith"].(string)
	f.ends, _ = properties["subjectEndsWith"].(string)
	f.caseSensitive, _ = properties["isSubjectCaseSensitive"].(bool)
	if !f.caseSensitive {
		f.begins, f.ends = strings.ToLower(f.begins), strings.ToLower(f.ends)
	}
	list := "advancedFilters"
	if namespace {
		list = "filters"
	} else {
		f.arrays, _ = properties["enableAdvancedFilteringOnArrays"].(bool)
	}
	types, _ := properties["includedEventTypes"].([]any)
	if len(types) > maxTypes {
		return nil, fmt.Errorf("includedEventTypes has at most %d types in the simulator", maxTypes)
	}
	for _, value := range types {
		name, _ := value.(string)
		if name == "" || len(name) > maxText {
			return nil, fmt.Errorf("an event type in includedEventTypes has 1 to %d characters", maxText)
		}
		f.types = append(f.types, strings.ToLower(name))
	}
	if slices.Contains(f.types, "all") {
		f.types = nil
	}
	if len(f.begins) > maxText || len(f.ends) > maxText {
		return nil, fmt.Errorf("subjectBeginsWith and subjectEndsWith have at most %d characters in the simulator", maxText)
	}
	filters, _ := properties[list].([]any)
	if len(filters) > maxFilters {
		return nil, fmt.Errorf("%s has at most %d filters", list, maxFilters)
	}
	count := 0
	for i, value := range filters {
		object, _ := value.(map[string]any)
		c, err := compile(object)
		if err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", list, i, err)
		}
		if count += len(c.values); count > maxValues {
			return nil, fmt.Errorf("%s has at most %d values in all its filters", list, maxValues)
		}
		f.conditions = append(f.conditions, c)
	}
	return f, nil
}

func compile(object map[string]any) (condition, error) {
	c := condition{}
	c.operator, _ = object["operatorType"].(string)
	c.key, _ = object["key"].(string)
	if c.key == "" || len(c.key) > maxText {
		return c, fmt.Errorf("key has 1 to %d characters", maxText)
	}
	raw, many := object["values"].([]any)
	if one, ok := object["value"]; ok && !many {
		raw = []any{one}
	}
	kind := ""
	switch c.operator {
	case "IsNullOrUndefined", "IsNotNull":
		return c, nil
	case "NumberLessThan", "NumberGreaterThan", "NumberLessThanOrEquals", "NumberGreaterThanOrEquals", "NumberIn", "NumberNotIn":
		kind = "number"
	case "NumberInRange", "NumberNotInRange":
		kind = "range"
	case "BoolEquals":
		kind = "bool"
	case "StringContains", "StringBeginsWith", "StringEndsWith", "StringIn", "StringNotContains", "StringNotBeginsWith", "StringNotEndsWith", "StringNotIn":
		kind = "string"
	default:
		return c, errors.New("the operatorType is not known")
	}
	if name := strings.Replace(c.operator, "Not", "", 1); name != c.operator {
		c.operator, c.not = name, true
	}
	if len(raw) == 0 {
		return c, errors.New("the filter has no value")
	}
	for _, value := range raw {
		var v any
		ok := false
		switch kind {
		case "number":
			v, ok = number(value)
		case "bool":
			v, ok = value.(bool)
		case "string":
			var text string
			if text, ok = value.(string); len(text) > maxText {
				return c, fmt.Errorf("a value has at most %d characters", maxText)
			}
			v = strings.ToLower(text)
		case "range":
			pair, _ := value.([]any)
			if len(pair) == 2 {
				low, first := number(pair[0])
				high, second := number(pair[1])
				v, ok = [2]float64{low, high}, first && second && low <= high
			}
		}
		if !ok {
			return c, fmt.Errorf("a value is not a %s", kind)
		}
		c.values = append(c.values, v)
	}
	return c, nil
}

func number(value any) (float64, bool) {
	switch v := value.(type) {
	case int64:
		return float64(v), true
	case float64:
		return v, true
	case json.Number:
		n, err := v.Float64()
		return n, err == nil
	}
	return 0, false
}

// Match reports whether every part of the filter selects the event.
func (f *Filter) Match(e Event, budget *Budget) (bool, error) {
	kind, _ := e.attributes["type"].(string)
	if kind == "" {
		kind, _ = e.attributes["eventtype"].(string)
	}
	if err := budget.spend(1 + len(f.types)); err != nil {
		return false, err
	}
	subject := e.subject
	if !f.caseSensitive {
		subject, _ = e.attributes["subject"].(string)
	}
	if len(f.types) > 0 && !slices.Contains(f.types, kind) || !strings.HasPrefix(subject, f.begins) || !strings.HasSuffix(subject, f.ends) {
		return false, nil
	}
	for _, c := range f.conditions {
		if ok, err := c.match(e, f.arrays, budget); !ok || err != nil {
			return false, err
		}
	}
	return true, nil
}

// match follows the pseudo code of the documentation: a filter with Not fails
// as soon as one value is found, any other succeeds then, and a value of
// another type counts for nothing.
func (c condition) match(e Event, arrays bool, budget *Budget) (bool, error) {
	value := e.find(c.key)
	switch c.operator {
	case "IsNullOrUndefined":
		return value == nil, budget.spend(1)
	case "IsNotNull":
		return value != nil, budget.spend(1)
	}
	if value == nil {
		// Without the key only these are documented to match.
		return c.not && (c.operator == "NumberIn" || c.operator == "StringIn" || c.operator == "NumberInRange"), budget.spend(1)
	}
	keys, isArray := value.([]any)
	if !isArray {
		keys = []any{value}
	} else if !arrays {
		keys = nil
	}
	attribute := !isArray && !strings.HasPrefix(strings.ToLower(c.key), "data")
	for _, key := range keys {
		text, isText := key.(string)
		if attribute && !isText && strings.HasPrefix(c.operator, "String") {
			// The attributes of a CloudEvent have a text form, and the
			// documentation compares the integer 5 with the text "5".
			text, isText = format(key)
			key = text
		}
		if err := budget.spend(len(c.values) * (1 + len(text)/64)); err != nil {
			return false, err
		}
		for _, wanted := range c.values {
			if compare(c.operator, key, wanted) {
				return !c.not, nil
			}
		}
	}
	return c.not, nil
}

func format(value any) (string, bool) {
	switch v := value.(type) {
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	case bool:
		return strconv.FormatBool(v), true
	}
	return "", false
}

func compare(operator string, key, wanted any) bool {
	switch w := wanted.(type) {
	case bool:
		return key == wanted
	case string:
		k, ok := key.(string)
		switch operator {
		case "StringContains":
			return ok && strings.Contains(k, w)
		case "StringBeginsWith":
			return ok && strings.HasPrefix(k, w)
		case "StringEndsWith":
			return ok && strings.HasSuffix(k, w)
		}
		return ok && k == w
	case [2]float64:
		k, ok := key.(float64)
		return ok && k >= w[0] && k <= w[1]
	case float64:
		k, ok := key.(float64)
		switch operator {
		case "NumberLessThan":
			return ok && k < w
		case "NumberGreaterThan":
			return ok && k > w
		case "NumberLessThanOrEquals":
			return ok && k <= w
		case "NumberGreaterThanOrEquals":
			return ok && k >= w
		}
		return ok && k == w
	}
	return false
}
