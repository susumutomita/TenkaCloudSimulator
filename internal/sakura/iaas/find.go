package iaas

import (
	"cmp"
	"context"
	"encoding/json"
	"math"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// maxSearchTerms bounds the work of one search: every word and value in Filter, key in Sort,
// name in Include and Exclude, and asterisk is one term.
const maxSearchTerms = 100

// search is the common search of the IaaS API: paging, Sort, Filter, Include and Exclude.
type search struct {
	from, count      int64
	order            []sortKey
	filter           []condition
	include, exclude *selection
	terms            int
}

// find answers one search of a kind. Only read holds the database: its single connection
// serves every provider, so the rest of a search must not keep the others waiting.
func find(ctx context.Context, s beginner, k kind, query string, read func(unit) ([]any, error)) (map[string]any, error) {
	q, e := parseSearch(query, k)
	if e != nil {
		return nil, e
	}
	rows, e := transact(ctx, s, read)
	if e != nil {
		return nil, e
	}
	return q.page(k, rows)
}

// parseQuery reads the unnamed JSON query. A client can send it literally, as the SDK does,
// or percent-encoded; a browser encodes only some characters, such as the quotes.
func parseQuery(query string) (m map[string]any, literal bool, e error) {
	if len(query) > 8192 {
		return nil, false, errBodyLimit
	}
	if m, e = parseObject([]byte(query)); e == nil {
		return m, true, nil
	}
	if query, e = url.PathUnescape(query); e != nil {
		return nil, false, ErrInvalid
	}
	m, e = parseObject([]byte(query))
	return m, false, e
}

func parseSearch(query string, k kind) (s search, e error) {
	s.count = k.limit
	if query == "" {
		return s, nil
	}
	m, literal, e := parseQuery(query)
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
		s.count = k.limit // no kind has more rows, so a larger Count also answers all of them
	}
	names, e := s.texts("Sort", m["Sort"])
	if e != nil {
		return s, e
	}
	for _, name := range names {
		name, down := strings.CutPrefix(name, "-")
		c, e := newColumn(k, name)
		if e != nil {
			return s, e
		}
		s.order = append(s.order, sortKey{c, down})
	}
	if s.include, e = s.selection("Include", m["Include"]); e != nil {
		return s, e
	}
	if s.exclude, e = s.selection("Exclude", m["Exclude"]); e != nil {
		return s, e
	}
	if m["Filter"] == nil {
		return s, nil
	}
	filter, e := object(m["Filter"])
	if e != nil {
		return s, e
	}
	seen := map[string]bool{}
	for key, want := range filter {
		if literal {
			if want, e = unescape(want); e != nil {
				return s, e
			}
		}
		c, n, e := newCondition(k, key, want)
		if e == nil {
			e = s.spend(n)
		}
		if e != nil {
			return s, e
		}
		// Each condition reads its values once, so the same key again, as in "Name ", would repeat that.
		name := strings.Join(c.column, ".") + c.operator
		if seen[name] {
			return s, invalid("Filter has %s twice", name)
		}
		seen[name] = true
		s.filter = append(s.filter, c)
	}
	return s, nil
}
func (s *search) spend(terms int) error {
	if s.terms += terms; s.terms > maxSearchTerms {
		return invalid("A search has at most %d words, values, keys and asterisks", maxSearchTerms)
	}
	return nil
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
func (s *search) texts(name string, v any) ([]string, error) {
	if s, ok := v.(string); ok {
		v = []any{s}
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
	return out, s.spend(len(list))
}

// selection is the names of Include or Exclude. It remembers its answers: a page repeats a
// few dozen keys in every row.
type selection struct {
	pattern *regexp.Regexp
	known   map[string]bool
}

var asterisks = regexp.MustCompile(`\*+`)

func (s *search) selection(name string, v any) (*selection, error) {
	list, e := s.texts(name, v)
	if e != nil || len(list) == 0 {
		return nil, e
	}
	for i := range list {
		parts := asterisks.Split(list[i], -1)
		if e = s.spend(len(parts) - 1); e != nil {
			return nil, e
		}
		for j := range parts {
			parts[j] = regexp.QuoteMeta(parts[j])
		}
		list[i] = strings.Join(parts, `.*`)
	}
	return &selection{regexp.MustCompile("^(?:" + strings.Join(list, "|") + ")$"), map[string]bool{}}, nil
}
func (s *selection) has(key string) bool {
	answer, ok := s.known[key]
	if !ok {
		answer = s.pattern.MatchString(key)
		s.known[key] = answer
	}
	return answer
}

// page answers one page of rows.
func (s search) page(k kind, rows []any) (map[string]any, error) {
	type found struct {
		row   map[string]any
		ranks []rank
	}
	var all []found
	for _, row := range rows {
		row, e := plain(row)
		if e != nil {
			return nil, e
		}
		if slices.ContainsFunc(s.filter, func(c condition) bool { return !c.matches(row) }) {
			continue
		}
		f := found{row, make([]rank, len(s.order))}
		for i, by := range s.order {
			f.ranks[i] = by.rank(row)
		}
		all = append(all, f)
	}
	slices.SortStableFunc(all, func(a, b found) int {
		for i, by := range s.order {
			if n := a.ranks[i].compare(b.ranks[i]); n != 0 && by.down {
				return -n
			} else if n != 0 {
				return n
			}
		}
		return 0
	})
	total := int64(len(all))
	start := min(s.from, total)
	answer := make([]map[string]any, min(s.count, total-start))
	for i := range answer {
		row := all[start+int64(i)].row
		if k.indexed {
			row["Index"] = s.from + int64(i)
		}
		answer[i] = s.trim(row)
	}
	return map[string]any{"From": s.from, "Count": len(answer), "Total": total, k.many: answer, "is_ok": true}, nil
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
func pick(v any, path string, selected *selection, include bool) any {
	switch v := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for key, child := range v {
			switch key := strings.TrimPrefix(path+"."+key, "."); {
			case selected.has(key) && !include:
				continue
			case !selected.has(key):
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
		out := []any{}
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
func plain(row any) (map[string]any, error) {
	b, e := json.Marshal(row)
	if e != nil {
		return nil, e
	}
	var out map[string]any
	return out, json.Unmarshal(b, &out)
}

// column is a dotted key such as Switch.ID. An array on the way gives one value per element.
type column []string

// newColumn accepts the keys that the answers of the kind can have, so a misspelled key is
// refused instead of matching nothing.
func newColumn(k kind, key string) (column, error) {
	c := column(strings.Split(key, "."))
	if key == "Tags.Name" { // a tag is a text, and clients call its column Tags.Name
		c = c[:1]
	}
	t := reflect.TypeOf(k.row)
	for _, name := range c {
		var f reflect.StructField
		if t.Kind() == reflect.Struct {
			f, _ = t.FieldByName(name)
		}
		if f.Type == nil || !f.IsExported() {
			return nil, invalid("Unknown key in Filter or Sort: %s", key)
		}
		for t = f.Type; t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice; {
			t = t.Elem()
		}
	}
	if t.Kind() == reflect.Struct {
		return nil, invalid("%s is an object: name one of its keys in Filter or Sort", key)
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
		if v == nil {
			return nil
		}
		return []any{v}
	}
	if m, ok := v.(map[string]any); ok {
		return c[1:].values(m[c[0]])
	}
	return nil
}
func (c column) isID() bool { return c[len(c)-1] == "ID" }

type sortKey struct {
	column
	down bool
}

// rank orders numbers and IDs by value and texts by code point; no value comes first.
type rank struct {
	present int
	number  float64
	text    string
}

func (s sortKey) rank(row map[string]any) rank {
	v := s.values(row)
	if len(v) == 0 {
		return rank{}
	}
	if _, isText := v[0].(string); isText && !s.isID() {
		return rank{1, 0, v[0].(string)}
	}
	return rank{1, number(text(v[0])), ""}
}
func (a rank) compare(b rank) int {
	return cmp.Or(cmp.Compare(a.present, b.present), cmp.Compare(a.number, b.number), strings.Compare(a.text, b.text))
}
func number(s string) float64 {
	n, e := strconv.ParseFloat(s, 64)
	if e != nil {
		return math.NaN()
	}
	return n
}

// text is the one spelling of a scalar that both a stored value and a wanted value have.
func text(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	}
	return ""
}

// condition is one Filter entry: an array selects exact values with OR, a single value
// selects parts of a text with AND, and an operator compares times and numbers.
type condition struct {
	column
	operator, bound string
	partial         bool
	words           []string   // with partial, every one is a part of the text
	exact           [][]string // else one of these matches, each with all of its values
}

// newCondition also answers how many words or values the condition has.
func newCondition(k kind, key string, want any) (c condition, terms int, e error) {
	name := strings.TrimRight(key, "<>= ")
	c.operator, c.bound = strings.TrimSpace(key[len(name):]), text(want)
	if c.column, e = newColumn(k, name); e != nil {
		return c, 0, e
	}
	switch c.operator {
	case "":
	case "<", "<=", ">", ">=":
		_, isNumber := want.(json.Number)
		if _, e := moment(c.bound); e != nil && !isNumber {
			return c, 0, invalid("%s needs a time or a number", key)
		}
		return c, 1, nil
	default:
		return c, 0, invalid("Unknown operator in Filter: %s", key)
	}
	if s, ok := want.(string); ok && !c.isID() {
		c.partial, c.words, c.bound = true, strings.Fields(strings.ToLower(s)), strings.ToLower(s)
		return c, max(1, len(c.words)), nil
	}
	list, isList := want.([]any)
	if !isList {
		list = []any{want}
	}
	c.exact = make([][]string, len(list))
	for i, choice := range list {
		// The SDK asks for resources with all of several tags by nesting an array.
		all, nested := choice.([]any)
		if !nested {
			all = []any{choice}
		}
		for _, v := range all {
			switch v.(type) {
			case string, json.Number, bool:
			default:
				return c, 0, invalid("Filter.%s must be a value or an array of values", key)
			}
			c.exact[i] = append(c.exact[i], strings.ToLower(text(v)))
		}
		terms += max(1, len(all))
	}
	return c, terms, nil
}
func (c condition) matches(row map[string]any) bool {
	have := c.values(row)
	if c.operator != "" {
		return slices.ContainsFunc(have, func(v any) bool { return c.holds(text(v)) })
	}
	low := make([]string, len(have))
	for i, v := range have {
		low[i] = strings.ToLower(text(v))
		if _, isText := v.(string); c.partial && (isText && !slices.ContainsFunc(c.words, func(word string) bool { return !strings.Contains(low[i], word) }) || !isText && low[i] == c.bound) {
			return true
		}
	}
	return slices.ContainsFunc(c.exact, func(all []string) bool {
		return !slices.ContainsFunc(all, func(want string) bool { return !slices.Contains(low, want) })
	})
}
func (c condition) holds(have string) bool {
	n := cmp.Compare(number(have), number(c.bound))
	if a, e := moment(have); e == nil {
		b, e := moment(c.bound)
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
