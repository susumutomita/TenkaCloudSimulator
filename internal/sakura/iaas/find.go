package iaas

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// search is the common search of the IaaS API: paging, Sort, Filter, Include and Exclude.
type search struct {
	from, count int64
	sort        []string
	filter      map[string]any
	include     *regexp.Regexp
	exclude     *regexp.Regexp
}

// parseQuery reads the unnamed JSON query. A client can send it literally, as the SDK does,
// or percent-encode the whole object.
func parseQuery(query string) (map[string]any, error) {
	if len(query) > 8192 {
		return nil, errBodyLimit
	}
	if !literal(query) {
		var e error
		if query, e = url.PathUnescape(query); e != nil {
			return nil, ErrInvalid
		}
	}
	return parseObject([]byte(query))
}
func literal(query string) bool { return strings.HasPrefix(strings.TrimSpace(query), "{") }

func parseSearch(query string, max int64) (search, error) {
	s := search{count: max}
	if query == "" {
		return s, nil
	}
	m, e := parseQuery(query)
	if e != nil {
		return s, e
	}
	if e = keys(m, "From", "Count", "Sort", "Filter", "Include", "Exclude"); e != nil {
		return s, e
	}
	for key, to := range map[string]*int64{"From": &s.from, "Count": &s.count} {
		if v, ok := m[key]; ok {
			if *to, e = integer(v); e != nil {
				return s, e
			}
		}
	}
	if s.count == 0 {
		s.count = max
	}
	if s.count > max {
		return s, invalid("Count must be at most %d", max)
	}
	if s.sort, e = texts("Sort", m["Sort"]); e != nil {
		return s, e
	}
	if s.include, e = patterns("Include", m["Include"]); e != nil {
		return s, e
	}
	if s.exclude, e = patterns("Exclude", m["Exclude"]); e != nil {
		return s, e
	}
	if v := m["Filter"]; v != nil {
		if s.filter, e = object(v); e != nil {
			return s, e
		}
		if literal(query) {
			for key, v := range s.filter {
				if s.filter[key], e = unescape(v); e != nil {
					return s, e
				}
			}
		}
	}
	return s, nil
}

// unescape undoes the escape that the SDK applies to each filter text inside its literal JSON.
func unescape(v any) (any, error) {
	switch v := v.(type) {
	case string:
		s, e := url.PathUnescape(v)
		if e != nil {
			return nil, ErrInvalid
		}
		return s, nil
	case []any:
		for i := range v {
			var e error
			if v[i], e = unescape(v[i]); e != nil {
				return nil, e
			}
		}
	}
	return v, nil
}
func texts(name string, v any) ([]string, error) {
	if s, ok := v.(string); ok {
		return []string{s}, nil
	}
	list, ok := v.([]any)
	if v != nil && !ok {
		return nil, invalid("%s must be an array of key names", name)
	}
	out := make([]string, len(list))
	for i, item := range list {
		if out[i], ok = item.(string); !ok || out[i] == "" {
			return nil, invalid("%s must be an array of key names", name)
		}
	}
	return out, nil
}
func patterns(name string, v any) (*regexp.Regexp, error) {
	list, e := texts(name, v)
	if e != nil || len(list) == 0 {
		return nil, e
	}
	for i := range list {
		list[i] = strings.ReplaceAll(regexp.QuoteMeta(list[i]), `\*`, `.*`)
	}
	return regexp.MustCompile("^(?:" + strings.Join(list, "|") + ")$"), nil
}

// run answers one page of rows under the plural name. columns is a row without values: it
// names every key that a condition can use, so a misspelled key is refused instead of
// matching nothing. finish completes a selected row, whose offset in the result it gets.
func (s search) run(many string, columns map[string]any, rows []map[string]any, finish func(offset int64, row map[string]any)) (map[string]any, error) {
	conditions := make([]condition, 0, len(s.filter))
	for key, want := range s.filter {
		c, e := newCondition(columns, key, want)
		if e != nil {
			return nil, e
		}
		conditions = append(conditions, c)
	}
	var found []map[string]any
	for _, row := range rows {
		row, e := plain(row)
		if e != nil {
			return nil, e
		}
		if !slices.ContainsFunc(conditions, func(c condition) bool { return !c.matches(row) }) {
			found = append(found, row)
		}
	}
	order := make([]column, len(s.sort))
	for i, key := range s.sort {
		var e error
		if order[i], e = newColumn(columns, strings.TrimPrefix(key, "-")); e != nil {
			return nil, e
		}
	}
	slices.SortStableFunc(found, func(a, b map[string]any) int {
		for i, c := range order {
			if n := c.compare(c.first(a), c.first(b)); n != 0 {
				if s.sort[i][0] == '-' {
					return -n
				}
				return n
			}
		}
		return 0
	})
	total := int64(len(found))
	start := min(s.from, total)
	page := found[start : start+min(s.count, total-start)]
	answer := make([]map[string]any, len(page))
	for i, row := range page {
		finish(s.from+int64(i), row)
		answer[i] = s.trim(row)
	}
	return map[string]any{"From": s.from, "Count": len(page), "Total": total, many: answer, "is_ok": true}, nil
}

// trim keeps the keys that Include selects and then drops those that Exclude selects.
func (s search) trim(row map[string]any) map[string]any {
	if s.include != nil {
		row, _ = pick(row, "", s.include, true).(map[string]any)
	}
	if s.exclude != nil {
		row, _ = pick(row, "", s.exclude, false).(map[string]any)
	}
	if row == nil {
		row = map[string]any{}
	}
	return row
}

// pick answers nil when Include leaves nothing below v.
func pick(v any, path string, selected *regexp.Regexp, include bool) any {
	switch v := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for key, child := range v {
			switch key := strings.TrimPrefix(path+"."+key, "."); {
			case selected.MatchString(key) && !include:
				continue
			case !selected.MatchString(key):
				if child = pick(child, key, selected, include); child == nil && include {
					continue
				}
			}
			out[key] = child
		}
		if include && len(out) == 0 {
			return nil
		}
		return out
	case []any:
		var out []any
		for _, child := range v {
			if child = pick(child, path, selected, include); child != nil {
				out = append(out, child)
			}
		}
		if include && len(out) == 0 {
			return nil
		}
		return out
	}
	if include {
		return nil
	}
	return v
}

// plain gives every value the few types that JSON has.
func plain(row map[string]any) (map[string]any, error) {
	b, e := json.Marshal(row)
	if e != nil {
		return nil, e
	}
	var out map[string]any
	return out, json.Unmarshal(b, &out)
}

// column is a dotted key such as Switch.ID. An array on the way gives one value per element.
type column []string

func newColumn(columns map[string]any, key string) (column, error) {
	c := column(strings.Split(key, "."))
	if _, ok := columns[c[0]]; !ok {
		return nil, invalid("Unknown key in Filter or Sort: %s", key)
	}
	if c[0] == "Tags" { // a tag is a text, and clients call its column Tags.Name
		c = c[:1]
	}
	return c, nil
}
func (c column) values(v any) []any {
	if list, ok := v.([]any); ok {
		var out []any
		for _, item := range list {
			out = append(out, c.values(item)...)
		}
		return out
	}
	if len(c) == 0 {
		return []any{v}
	}
	if m, ok := v.(map[string]any); ok {
		return c[1:].values(m[c[0]])
	}
	return nil
}
func (c column) first(row map[string]any) any {
	if v := c.values(row); len(v) > 0 {
		return v[0]
	}
	return nil
}

// compare orders numbers and IDs by value and texts by code point; no value comes first.
func (c column) compare(a, b any) int {
	x, y := text(a), text(b)
	if _, isText := a.(string); isText && !c.isID() || a == nil || b == nil {
		return strings.Compare(x, y)
	}
	return cmp.Compare(number(x), number(y))
}
func (c column) isID() bool { return c[len(c)-1] == "ID" }
func number(s string) float64 {
	n, e := strconv.ParseFloat(s, 64)
	if e != nil {
		return math.NaN()
	}
	return n
}
func text(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}

// condition is one Filter entry: an array selects exact values with OR, a single value
// selects parts of a text with AND, and an operator compares times and numbers.
type condition struct {
	column
	operator string
	want     any
}

func newCondition(columns map[string]any, key string, want any) (condition, error) {
	name := strings.TrimRight(key, "<>= ")
	c := condition{operator: strings.TrimSpace(key[len(name):]), want: want}
	var e error
	if c.column, e = newColumn(columns, name); e != nil {
		return c, e
	}
	switch c.operator {
	case "":
	case "<", "<=", ">", ">=":
		_, number := want.(json.Number)
		if _, e := moment(text(want)); e != nil && !number {
			return c, invalid("%s needs a time or a number", key)
		}
	default:
		return c, invalid("Unknown operator in Filter: %s", key)
	}
	switch want.(type) {
	case nil, map[string]any:
		return c, invalid("Filter.%s must be a value or an array of values", key)
	}
	return c, nil
}
func (c condition) matches(row map[string]any) bool {
	have := c.values(row)
	if c.operator != "" {
		return slices.ContainsFunc(have, func(v any) bool { return c.holds(text(v)) })
	}
	same := func(want any) bool {
		return slices.ContainsFunc(have, func(v any) bool { return v != nil && strings.EqualFold(text(v), text(want)) })
	}
	if choices, ok := c.want.([]any); ok {
		return slices.ContainsFunc(choices, func(want any) bool {
			// The SDK asks for resources with all of several tags by nesting an array.
			if all, ok := want.([]any); ok {
				return !slices.ContainsFunc(all, func(want any) bool { return !same(want) })
			}
			return same(want)
		})
	}
	want, isText := c.want.(string)
	if !isText || c.isID() {
		return same(c.want)
	}
	return slices.ContainsFunc(have, func(v any) bool {
		if _, ok := v.(string); !ok {
			return v != nil && same(c.want)
		}
		for _, part := range strings.Fields(want) {
			if !strings.Contains(strings.ToLower(v.(string)), strings.ToLower(part)) {
				return false
			}
		}
		return true
	})
}
func (c condition) holds(have string) bool {
	n := cmp.Compare(number(have), number(text(c.want)))
	if a, e := moment(have); e == nil {
		b, e := moment(text(c.want))
		if e != nil {
			return false
		}
		n = a.Compare(b)
	} else if math.IsNaN(number(have)) {
		return false
	}
	return n < 0 && c.operator[0] == '<' || n > 0 && c.operator[0] == '>' || n == 0 && len(c.operator) == 2
}

// moment also reads the +0900 offset that the reference uses.
func moment(s string) (time.Time, error) {
	t, e := time.Parse(time.RFC3339, s)
	if e != nil {
		t, e = time.Parse("2006-01-02T15:04:05-0700", s)
	}
	return t, e
}
