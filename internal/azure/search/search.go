package search

import (
	"bytes"
	"cmp"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The bounds of a search request. Azure documents all but maxFacets.
const (
	defaultTop = 50
	maxTop     = 1000
	maxSkip    = 100000
	maxFacets  = 100
)

// searchRequest is the body of a search. The query parameters of a GET are
// read into it too.
type searchRequest struct {
	Count             *bool    `json:"count,omitempty"`
	Facets            []string `json:"facets,omitempty"`
	Filter            string   `json:"filter,omitempty"`
	Highlight         string   `json:"highlight,omitempty"`
	HighlightPostTag  *string  `json:"highlightPostTag,omitempty"`
	HighlightPreTag   *string  `json:"highlightPreTag,omitempty"`
	MinimumCoverage   *float64 `json:"minimumCoverage,omitempty"`
	OrderBy           string   `json:"orderby,omitempty"`
	QueryType         string   `json:"queryType,omitempty"`
	ScoringParameters []string `json:"scoringParameters,omitempty"`
	ScoringProfile    string   `json:"scoringProfile,omitempty"`
	ScoringStatistics string   `json:"scoringStatistics,omitempty"`
	SessionID         string   `json:"sessionId,omitempty"`
	Search            string   `json:"search,omitempty"`
	SearchFields      string   `json:"searchFields,omitempty"`
	SearchMode        string   `json:"searchMode,omitempty"`
	Select            string   `json:"select,omitempty"`
	Skip              *int     `json:"skip,omitempty"`
	Top               *int     `json:"top,omitempty"`

	Answers         any `json:"answers,omitempty"`
	Captions        any `json:"captions,omitempty"`
	Debug           any `json:"debug,omitempty"`
	MoreLikeThis    any `json:"moreLikeThis,omitempty"`
	SemanticConfig  any `json:"semanticConfiguration,omitempty"`
	SemanticErrors  any `json:"semanticErrorHandling,omitempty"`
	SemanticMaxWait any `json:"semanticMaxWaitInMilliseconds,omitempty"`
	SemanticQuery   any `json:"semanticQuery,omitempty"`
	VectorQueries   any `json:"vectorQueries,omitempty"`
	VectorFilter    any `json:"vectorFilterMode,omitempty"`
}

// check refuses what does not exist here and checks what no index is needed
// for. The settings scoringStatistics, sessionId and minimumCoverage are for
// the parts and copies of an index, which has only one of each here.
func (r *searchRequest) check() error {
	for _, off := range []struct {
		value *any
		none  string
	}{{&r.Answers, "none"}, {&r.Captions, "none"}, {&r.Debug, "disabled"}} {
		if *off.value == off.none {
			*off.value = nil
		}
	}
	if err := refused("The search", map[string]any{"answers": r.Answers, "captions": r.Captions, "debug": r.Debug, "moreLikeThis": r.MoreLikeThis, "semanticConfiguration": r.SemanticConfig,
		"semanticErrorHandling": r.SemanticErrors, "semanticMaxWaitInMilliseconds": r.SemanticMaxWait, "semanticQuery": r.SemanticQuery, "vectorQueries": r.VectorQueries, "vectorFilterMode": r.VectorFilter}); err != nil {
		return err
	}
	switch {
	case !slices.Contains([]string{"", "simple", "full"}, r.QueryType):
		return bad("queryType must be simple or full. The simulator has no semantic ranking.")
	case !slices.Contains([]string{"", "any", "all"}, r.SearchMode):
		return bad("searchMode must be any or all.")
	case !slices.Contains([]string{"", "local", "global"}, r.ScoringStatistics):
		return bad("scoringStatistics must be local or global.")
	case strings.HasPrefix(r.SessionID, "_") || len(r.SessionID) > 1024:
		return bad("sessionId cannot start with an underscore.")
	case r.Top != nil && *r.Top < 0:
		return bad("$top must be 0 or more.")
	case r.Skip != nil && (*r.Skip < 0 || *r.Skip > maxSkip):
		return bad("$skip must be between 0 and %d.", maxSkip)
	case len(r.Facets) > maxFacets:
		return bad("A search has at most %d facets.", maxFacets)
	}
	return checkShared(r.MinimumCoverage, r.HighlightPreTag, r.HighlightPostTag)
}

// checkShared checks the members that all kinds of queries have.
func checkShared(coverage *float64, before, after *string) error {
	switch {
	case coverage != nil && !(*coverage >= 0 && *coverage <= 100):
		return bad("minimumCoverage must be between 0 and 100.")
	case (before == nil) != (after == nil):
		return bad("highlightPreTag and highlightPostTag must be set together.")
	case before != nil && len(*before)+len(*after) > 1000:
		return bad("The tags of a highlight have at most 1000 bytes.")
	}
	return nil
}

// found is a document that matches.
type found struct {
	at    int // its place among the documents
	score float64
	keys  []any
}

// result is what a search returns, as JSON. more is the search that returns
// the next page, or nil.
type result struct {
	count  int
	facets []byte
	items  []byte
	more   *searchRequest
}

// search runs a search over the documents, which are in the order in which
// they came into the index.
func (q *query) run(b *budget, r *searchRequest, documents []string) (*result, error) {
	profile := r.ScoringProfile
	if profile == "" && q.x.DefaultProfile != nil {
		profile = *q.x.DefaultProfile
	}
	if profile != "" {
		at := slices.IndexFunc(q.x.Profiles, func(p *scoringProfile) bool { return p.Name == profile })
		if at < 0 {
			return nil, bad("The index has no scoring profile %.128q.", profile)
		}
		if text := q.x.Profiles[at].Text; text != nil {
			q.weights = text.Weights
		}
	}
	if len(r.ScoringParameters) > 0 {
		return nil, bad("scoringParameters are for scoring functions, which the simulator does not have.")
	}
	q.fullText = true
	main, err := q.search(b, r.Search, r.SearchFields, r.QueryType == "full", r.SearchMode == "all")
	if err != nil {
		return nil, err
	}
	test, err := q.filter(b, r.Filter)
	if err != nil {
		return nil, err
	}
	keys, err := q.orders(b, r.OrderBy)
	if err != nil {
		return nil, err
	}
	shown, err := q.selection(r.Select)
	if err != nil {
		return nil, err
	}
	marks, err := q.markers(b, main, r)
	if err != nil {
		return nil, err
	}
	var facets []*facet
	for _, text := range r.Facets {
		f, err := q.facet(b, text)
		if err == nil && slices.ContainsFunc(facets, func(other *facet) bool { return other.field == f.field }) {
			err = bad("facet: the field %s is named twice.", f.field.path)
		}
		if err != nil {
			return nil, err
		}
		facets = append(facets, f)
	}

	hitLists, scan := make([][]hit, len(documents)), q.scanner(b)
	if len(q.leaves) > 0 {
		for i, body := range documents {
			hitLists[i] = scan.scan(q.x.decode(b, body))
		}
	}
	fields := map[*field]*texts{}
	for _, f := range scan.fields {
		fields[f.field] = &f.texts
	}
	var matches []found
	h := &hits{}
	for i, body := range documents {
		q.score(b, hitLists[i], fields, h)
		matched, score := main.match(b, h)
		if !matched {
			continue
		}
		e := &env{b: b, hits: h, score: score}
		if test != nil || len(keys)+len(facets) > 0 {
			e.document = q.x.decode(b, body)
		}
		if test != nil && !test(e) {
			continue
		}
		m := found{at: i, score: e.score}
		for _, key := range keys {
			m.keys = append(m.keys, key.value(e))
		}
		for _, f := range facets {
			f.add(b, q.x, e.document)
		}
		b.keep(64 + 32*len(keys))
		matches = append(matches, m)
	}
	sortFound(b, matches, keys)

	out := &result{count: len(matches)}
	skip, top := 0, defaultTop
	if r.Skip != nil {
		skip = *r.Skip
	}
	if r.Top != nil {
		top = min(*r.Top, maxTop)
	}
	rest := matches[min(skip, len(matches)):]
	if len(rest) > top && (r.Top == nil || *r.Top > top) {
		next := *r
		skip += top
		next.Skip = &skip
		if r.Top != nil {
			left := *r.Top - top
			next.Top = &left
		}
		if skip <= maxSkip {
			out.more = &next
		}
	}
	items := &bytes.Buffer{}
	for i, m := range rest[:min(top, len(rest))] {
		if i > 0 {
			items.WriteByte(',')
		}
		from := items.Len()
		document := q.x.decode(b, documents[m.at])
		items.WriteString(`{"@search.score":` + strconv.FormatFloat(m.score, 'g', -1, 64))
		if len(marks) > 0 {
			highlights := map[string][]string{}
			for _, k := range marks {
				if texts := k.fragments(b, q.x, document); len(texts) > 0 {
					highlights[k.field.path] = texts
				}
			}
			if len(highlights) > 0 {
				data, _ := json.Marshal(highlights)
				items.WriteString(`,"@search.highlights":`)
				items.Write(data)
			}
		}
		writeMembers(b, items, q.x.root, document, shown, true, false)
		items.WriteByte('}')
		b.keep(items.Len() - from)
	}
	out.items = items.Bytes()
	if len(facets) > 0 {
		all := map[string][]map[string]any{}
		for _, f := range facets {
			all[f.field.path] = f.buckets(b)
		}
		out.facets, err = json.Marshal(all)
	}
	return out, err
}

// sortFound puts the best document first: by the keys, then by the score, then
// the older one.
func sortFound(b *budget, matches []found, keys []sortKey) {
	slices.SortFunc(matches, func(l, r found) int {
		b.work(8)
		for i, key := range keys {
			if c := key.compare(b, l.keys[i], r.keys[i]); c != 0 {
				return c
			}
		}
		return cmp.Or(cmp.Compare(r.score, l.score), cmp.Compare(l.at, r.at))
	})
}

// selection says which fields are shown. A complex field is shown with all its
// fields that are retrievable, or with those that are named.
func (q *query) selection(text string) (map[*field]bool, error) {
	paths, err := list("select", text)
	if err != nil {
		return nil, err
	}
	shown := map[*field]bool{}
	var show func(f *field) bool
	show = func(f *field) bool {
		if f.kind != "ComplexType" {
			shown[f] = shown[f] || *f.Retrievable
			return shown[f]
		}
		some := false
		for _, inner := range f.Fields {
			some = show(inner) || some
		}
		if some {
			shown[f] = true
		}
		return some
	}
	if len(paths) == 0 || slices.Contains(paths, "*") {
		show(q.x.root)
		return shown, nil
	}
	for _, path := range paths {
		f := q.x.paths[path]
		if f == nil || !show(f) {
			return nil, bad("select: the index has no retrievable field %.128q.", path)
		}
		for at := strings.LastIndexByte(path, '/'); at >= 0; at = strings.LastIndexByte(path[:at], '/') {
			shown[q.x.paths[path[:at]]] = true
		}
	}
	return shown, nil
}

// marker makes the highlights of a field.
type marker struct {
	field         *field
	leaves        []*fieldLeaf
	most          int
	before, after string
}

func (q *query) markers(b *budget, main *node, r *searchRequest) ([]*marker, error) {
	names, err := list("highlight", r.Highlight)
	if err != nil {
		return nil, err
	}
	var out []*marker
	for _, name := range names {
		k := &marker{most: 5, before: "<em>", after: "</em>"}
		path, number, limited := strings.Cut(name, "-")
		if limited {
			if k.most, err = strconv.Atoi(number); err != nil || k.most < 1 {
				return nil, bad("highlight: the number after a field is 1 or more.")
			}
		}
		if k.field = q.x.paths[path]; k.field == nil || k.field.Searchable == nil || !*k.field.Searchable {
			return nil, bad("highlight: the index has no searchable field %.128q.", path)
		}
		if r.HighlightPreTag != nil {
			k.before, k.after = *r.HighlightPreTag, *r.HighlightPostTag
		}
		main.visit(func(l *leaf) {
			b.work(len(l.fields))
			for _, fl := range l.fields {
				if fl.field == k.field {
					k.leaves = append(k.leaves, fl)
				}
			}
		})
		out = append(out, k)
	}
	return out, nil
}

// visit visits the leaves that a document can have.
func (n *node) visit(visit func(*leaf)) {
	if n.leaf != nil {
		visit(n.leaf)
	}
	for _, part := range slices.Concat(n.must, n.should) {
		part.visit(visit)
	}
}

// fragments are the sentences of the field that have a match, with the tags
// around each term.
func (k *marker) fragments(b *budget, x *index, document map[string]any) []string {
	var out []string
	k.field.strings(x, document, func(text string) {
		if len(out) == k.most {
			return
		}
		spans := k.spans(b, text)
		for i := 0; i < len(spans) && len(out) < k.most; {
			start, end := sentence(text, spans[i])
			b.work(end - start)
			var fragment strings.Builder
			for ; i < len(spans) && spans[i][0] < end; i++ {
				fragment.WriteString(text[start:spans[i][0]] + k.before + text[spans[i][0]:spans[i][1]] + k.after)
				start = spans[i][1]
				end = max(end, start)
			}
			fragment.WriteString(text[start:end])
			b.keep(fragment.Len())
			out = append(out, strings.TrimSpace(fragment.String()))
		}
	})
	return out
}

// spans are the places in a text that match, in order. Those that overlap, as
// pairs of characters do, are one.
func (k *marker) spans(b *budget, text string) [][2]int {
	tokens := k.field.index.tokens(b, text)
	scan := &fieldScan{positions: map[string][]int{}}
	for _, t := range tokens {
		scan.positions[t.text] = append(scan.positions[t.text], t.position)
	}
	b.work(16 * len(tokens))
	type place struct {
		position int
		term     string
	}
	marked := map[place]bool{}
	for _, l := range k.leaves {
		if l.leaf.pattern != nil {
			for _, t := range tokens {
				if l.leaf.pattern(b, t.text) {
					marked[place{t.position, t.text}] = true
				}
			}
		}
		for _, alternative := range l.alternatives {
			mark := func(s slot, position int) {
				for _, term := range s.terms {
					b.work(8)
					marked[place{position, term}] = true
				}
			}
			if alternative.phrase {
				scan.phrase(b, alternative, func(_ int, at []int) {
					for i, position := range at {
						mark(alternative.slots[i], position)
					}
				})
				continue
			}
			for _, s := range alternative.slots {
				for _, position := range scan.places(b, &s) {
					mark(s, position)
				}
			}
		}
	}
	var spans [][2]int
	for _, t := range tokens {
		if marked[place{t.position, t.text}] {
			spans = append(spans, [2]int{t.start, t.end})
		}
	}
	slices.SortFunc(spans, func(l, r [2]int) int { b.work(4); return cmp.Or(cmp.Compare(l[0], r[0]), cmp.Compare(l[1], r[1])) })
	var out [][2]int
	for _, s := range spans {
		if last := len(out) - 1; last >= 0 && s[0] < out[last][1] {
			out[last][1] = max(out[last][1], s[1])
			continue
		}
		out = append(out, s)
	}
	return out
}

// sentence is the part of the text around a span up to the end of a sentence
// or line.
func sentence(text string, span [2]int) (start, end int) {
	stop := func(r rune) bool { return strings.ContainsRune("\n。！？", r) }
	if i := strings.LastIndexFunc(text[:span[0]], stop); i >= 0 {
		_, size := utf8.DecodeRuneInString(text[i:])
		start = i + size
	}
	for _, mark := range []string{". ", "! ", "? "} {
		if i := strings.LastIndex(text[start:span[0]], mark); i >= 0 {
			start += i + len(mark)
		}
	}
	rest := text[span[1]:]
	end = len(rest)
	if i := strings.IndexFunc(rest, stop); i >= 0 {
		_, size := utf8.DecodeRuneInString(rest[i:])
		end = i + size
	}
	for _, mark := range []string{". ", "! ", "? "} {
		if i := strings.Index(rest[:end], mark); i >= 0 {
			end = i + 1
		}
	}
	return start, span[1] + end
}

// facet counts the documents for each value of a field.
type facet struct {
	field  *field
	most   int
	sort   string
	limits []any         // of the ranges, in ascending order
	bucket func(any) any // the start of the interval of a value
	counts map[any]int   // by value, or by the place among the ranges
}

// facet parses "field,name:value,...".
func (q *query) facet(b *budget, text string) (*facet, error) {
	path, options, _ := strings.Cut(text, ",")
	f := &facet{field: q.x.paths[strings.TrimSpace(path)], most: 10, sort: "count", counts: map[any]int{}}
	if f.field == nil || f.field.Facetable == nil || !*f.field.Facetable {
		return nil, bad("facet: the index has no facetable field %.128q.", path)
	}
	kind, given := f.field.kind, map[string]string{}
	for option := range strings.SplitSeq(options, ",") {
		if options == "" {
			break
		}
		name, value, ok := strings.Cut(option, ":")
		if name = strings.TrimSpace(name); !ok || given[name] != "" || !slices.Contains([]string{"count", "sort", "values", "interval", "timeoffset"}, name) {
			return nil, bad("facet: the options are count, sort, values, interval and timeoffset, each of them once and with a value.")
		}
		given[name] = strings.TrimSpace(value)
	}
	ranged, times := kind == "DateTimeOffset" || kind == "Double" || strings.HasPrefix(kind, "Int"), kind == "DateTimeOffset"
	switch {
	case given["interval"] != "" && given["values"] != "", (given["interval"] != "" || given["values"] != "") && (given["count"] != "" || given["sort"] != ""):
		return nil, bad("facet: interval and values cannot be combined with each other or with count and sort.")
	case (given["interval"] != "" || given["values"] != "") && !ranged:
		return nil, bad("facet: interval and values are for numbers and dates.")
	case given["timeoffset"] != "" && (given["interval"] == "" || !times):
		return nil, bad("facet: timeoffset needs an interval of dates.")
	}
	if s := given["count"]; s != "" {
		n, err := strconv.ParseUint(s, 10, 31)
		if err != nil {
			return nil, bad("facet: count is a whole number.")
		}
		f.most = int(n)
	}
	if s := given["sort"]; s != "" {
		if f.sort = s; !slices.Contains([]string{"count", "-count", "value", "-value"}, s) {
			return nil, bad("facet: sort is count, -count, value or -value.")
		}
	}
	if s := given["values"]; s != "" {
		for part := range strings.SplitSeq(s, "|") {
			var raw any = json.Number(strings.TrimSpace(part))
			read := kind
			if times {
				raw = strings.TrimSpace(part)
			} else if _, whole := parse("Int64", raw); !whole {
				read = "Double"
			}
			v, ok := parse(read, raw)
			if ok && len(f.limits) > 0 {
				order, comparable := order(b, f.limits[len(f.limits)-1], v)
				ok = comparable && order < 0
			}
			if !ok || len(f.limits) == 1000 {
				return nil, bad("facet: values are up to 1000 numbers or dates in ascending order, with | between them.")
			}
			f.limits = append(f.limits, v)
		}
		f.most, f.sort = 0, "value"
	}
	if s := given["interval"]; s != "" {
		var err error
		if f.bucket, err = interval(kind, s, given["timeoffset"]); err != nil {
			return nil, err
		}
		f.most, f.sort = 0, "value"
	}
	return f, nil
}

// interval returns the function that finds the start of the interval of a
// value.
func interval(kind, size, offset string) (func(any) any, error) {
	if kind != "DateTimeOffset" {
		n, err := strconv.ParseUint(size, 10, 31)
		if err != nil || n == 0 {
			return nil, bad("facet: the interval of a number is a whole number above 0.")
		}
		return func(v any) any {
			if i, ok := v.(int64); ok {
				rest := i % int64(n)
				if rest < 0 {
					rest += int64(n)
				}
				if i-rest > i { // below the smallest number
					return int64(math.MinInt64)
				}
				return i - rest
			}
			return math.Floor(v.(float64)/float64(n)) * float64(n)
		}, nil
	}
	zone := time.UTC
	if offset != "" {
		var at time.Time
		err := error(errStored)
		for _, form := range []string{"-07:00", "-0700", "-07"} {
			if err != nil {
				at, err = time.Parse(form, offset)
			}
		}
		if err != nil {
			return nil, bad("facet: timeoffset has the form +hh:mm, +hhmm or +hh.")
		}
		_, seconds := at.Zone()
		zone = time.FixedZone("", seconds)
	}
	steps := map[string]func(y int, m time.Month, d, hour, minute int, week time.Weekday) time.Time{
		"minute": func(y int, m time.Month, d, hour, minute int, _ time.Weekday) time.Time {
			return time.Date(y, m, d, hour, minute, 0, 0, zone)
		},
		"hour": func(y int, m time.Month, d, hour, _ int, _ time.Weekday) time.Time {
			return time.Date(y, m, d, hour, 0, 0, 0, zone)
		},
		"day": func(y int, m time.Month, d, _, _ int, _ time.Weekday) time.Time {
			return time.Date(y, m, d, 0, 0, 0, 0, zone)
		},
		"week": func(y int, m time.Month, d, _, _ int, week time.Weekday) time.Time {
			return time.Date(y, m, d-int(week+6)%7, 0, 0, 0, 0, zone)
		},
		"month": func(y int, m time.Month, _, _, _ int, _ time.Weekday) time.Time {
			return time.Date(y, m, 1, 0, 0, 0, 0, zone)
		},
		"quarter": func(y int, m time.Month, _, _, _ int, _ time.Weekday) time.Time {
			return time.Date(y, m-(m-1)%3, 1, 0, 0, 0, 0, zone)
		},
		"year": func(y int, _ time.Month, _, _, _ int, _ time.Weekday) time.Time {
			return time.Date(y, 1, 1, 0, 0, 0, 0, zone)
		},
	}
	start := steps[size]
	if start == nil {
		return nil, bad("facet: the interval of a date is minute, hour, day, week, month, quarter or year.")
	}
	return func(v any) any {
		t := time.UnixMilli(int64(v.(instant))).In(zone)
		y, m, d := t.Date()
		return instant(start(y, m, d, t.Hour(), t.Minute(), t.Weekday()).UnixMilli())
	}, nil
}

// add counts a document once for each of its values.
func (f *facet) add(b *budget, x *index, document map[string]any) {
	seen := map[any]bool{}
	var walk func(at *field, v any, path string)
	walk = func(at *field, v any, path string) {
		b.work(16)
		switch v := v.(type) {
		case nil:
			return
		case []any:
			for _, item := range v {
				walk(at, item, path)
			}
			return
		case map[string]any:
			name, rest, _ := strings.Cut(path, "/")
			walk(at.inner[name], v[name], rest)
			return
		case string:
			b.work(len(v))
			seen[f.field.normalize(v)] = true
			return
		case float64:
			if v != v {
				return // NaN is in no bucket
			}
		}
		switch {
		case f.limits != nil:
			at, _ := slices.BinarySearchFunc(f.limits, v, func(limit, v any) int {
				if c, _ := order(b, limit, v); c > 0 {
					return 1
				}
				return -1
			})
			seen[at] = true
		case f.bucket != nil:
			seen[f.bucket(v)] = true
		default:
			seen[v] = true
		}
	}
	walk(x.root, document, f.field.path)
	for v := range seen {
		if f.counts[v]++; f.counts[v] == 1 {
			b.keep(64)
		}
	}
}

func (f *facet) buckets(b *budget) []map[string]any {
	out := []map[string]any{}
	if f.limits != nil {
		for i := range len(f.limits) + 1 {
			bucket := map[string]any{"count": f.counts[i]}
			if i > 0 {
				bucket["from"] = plain(f.limits[i-1])
			}
			if i < len(f.limits) {
				bucket["to"] = plain(f.limits[i])
			}
			out = append(out, bucket)
		}
		return out
	}
	values := make([]any, 0, len(f.counts))
	for v := range f.counts {
		values = append(values, v)
	}
	slices.SortFunc(values, func(l, r any) int {
		b.work(8)
		byValue, _ := order(b, l, r)
		byCount := cmp.Compare(f.counts[r], f.counts[l])
		switch f.sort {
		case "-count":
			return cmp.Or(-byCount, byValue)
		case "value":
			return byValue
		case "-value":
			return -byValue
		}
		return cmp.Or(byCount, byValue)
	})
	if f.most > 0 {
		values = values[:min(f.most, len(values))]
	}
	for _, v := range values {
		if s, ok := v.(string); ok {
			b.keep(len(s))
		}
		b.keep(400)
		out = append(out, map[string]any{"count": f.counts[v], "value": plain(v)})
	}
	return out
}
