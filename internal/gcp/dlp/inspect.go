package dlp

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// finding is a value in a text that may be sensitive.
type finding struct {
	kind       *kind
	from, to   int
	likelihood likelihood
	dropped    bool
}

// scan finds the values of one text in their order. header is the name of its
// column, for a cell of a table.
func (p *plan) scan(t *text, s string, header *string, w *work) ([]finding, error) {
	if !w.spend(startCost + int64(len(s))/4) {
		return nil, w.err
	}
	t.split(s)
	found := []finding{}
	emitAs := func(k *kind) emitter {
		return func(from, to int, l likelihood) bool {
			if len(found) == maxCandidates && w.err == nil {
				w.err = rest.Exhausted("A text has more than %d values that may be findings. Send less content.", maxCandidates)
			}
			found = append(found, finding{kind: k, from: from, to: to, likelihood: l})
			return w.spend(10)
		}
	}
	for _, k := range p.kinds {
		if k.built != nil {
			if !w.spend(10 + int64(len(s))) {
				return nil, w.err
			}
			k.built.find(t, emitAs(k))
		}
	}
	for _, c := range p.custom {
		start := len(found)
		if err := c.find(t, emitAs(c.kind), w); err != nil {
			return nil, err
		}
		for i := range c.rules {
			if err := c.rules[i].apply(t, header, found[start:], nil, w); err != nil {
				return nil, err
			}
		}
	}
	if len(found) == 0 || w.err != nil {
		return nil, w.err
	}
	w.spend(int64(len(found)) * 200) // to sort them
	slices.SortFunc(found, func(a, b finding) int {
		return cmp.Or(cmp.Compare(a.from, b.from), cmp.Compare(b.to, a.to), strings.Compare(a.kind.name, b.kind.name), cmp.Compare(b.likelihood, a.likelihood))
	})
	// A custom infoType can find what the built-in one of its name does.
	found = slices.CompactFunc(found, func(a, b finding) bool { return a.kind == b.kind && a.from == b.from && a.to == b.to })
	for _, set := range p.sets {
		for i := range set.rules {
			if err := set.rules[i].apply(t, header, found, set.kinds, w); err != nil {
				return nil, err
			}
		}
	}
	return slices.DeleteFunc(found, func(f finding) bool { return f.dropped || !f.kind.reported || f.likelihood < f.kind.least }), w.err
}

func (c *custom) find(t *text, emit emitter, w *work) error {
	switch {
	case c.words != nil:
		if t.tokens == nil {
			w.spend(int64(len(t.string)) * 5)
			t.tokens = tokens(t.string)
		}
		return c.words.each(t.tokens, w, func(first, last int) bool { return emit(t.tokens[first].from, t.tokens[last].to, c.likelihood) })
	case c.pattern != nil:
		return c.pattern.each(t.string, w, func(places []int) bool {
			if len(c.groups) == 0 {
				return emit(places[0], places[1], c.likelihood)
			}
			for _, group := range c.groups {
				if from, to := places[2*group], places[2*group+1]; from >= 0 && from < to && !emit(from, to, c.likelihood) {
					return false
				}
			}
			return true
		})
	}
	// A surrogate is the name of its infoType, the number of its characters in
	// brackets, a colon and the characters.
	s, mark := t.string, c.kind.name+"("
	for from := 0; w.spend(startCost); {
		next := strings.Index(s[from:], mark)
		if next < 0 {
			return nil
		}
		start := from + next
		from = start + len(mark)
		size, token := surrogateSize(s[from:])
		if size > 0 && !emit(start, from+token+size, c.likelihood) {
			break
		}
		from += token + size
	}
	return w.err
}

// surrogateSize reads the rest of the mark of a surrogate: how many characters
// it has, and where they begin. A surrogate is ASCII, so these are bytes.
func surrogateSize(s string) (size, begin int) {
	end := strings.Index(s[:min(len(s), 10)], "):")
	if end < 1 {
		return 0, 0
	}
	size, err := strconv.Atoi(s[:end])
	if begin = end + 2; err != nil || size < 1 || size > len(s)-begin {
		return 0, 0
	}
	for i := begin; i < begin+size; i++ {
		if s[i] >= utf8.RuneSelf {
			return 0, 0
		}
	}
	return size, begin
}

// apply changes the findings of kinds, or all of them when kinds is nil.
func (r *rule) apply(t *text, header *string, found []finding, kinds []*kind, w *work) error {
	affected := false
	for i := range found {
		affected = affected || kinds == nil || slices.Contains(kinds, found[i].kind)
	}
	if !w.spend(10+int64(len(found)*(1+len(kinds)))) || !affected {
		return w.err
	}
	matches, err := r.matcher(t, header, found, w)
	if err != nil {
		return err
	}
	for i := range found {
		f := &found[i]
		if f.dropped || kinds != nil && !slices.Contains(kinds, f.kind) {
			continue
		}
		match, err := matches(f)
		if err != nil {
			return err
		}
		switch {
		case !match:
		case r.exclude:
			f.dropped = true
		case r.fixed != 0:
			f.likelihood = r.fixed
		default:
			f.likelihood = max(veryUnlikely, min(veryLikely, f.likelihood+likelihood(r.relative)))
		}
	}
	return nil
}

// matcher returns the condition of a rule. What it needs of the whole text it
// collects once, so that a finding costs only a search in that.
func (r *rule) matcher(t *text, header *string, found []finding, w *work) (func(*finding) (bool, error), error) {
	inverse, full := r.matching == "MATCHING_TYPE_INVERSE_MATCH", r.matching == "MATCHING_TYPE_FULL_MATCH"
	switch {
	case r.hotword != nil:
		// The name of a column counts as what comes directly before its cells.
		if header != nil && r.before > 0 {
			if in, err := r.hotword.in(*header, false, w); in || err != nil {
				return func(*finding) (bool, error) { return true, nil }, err
			}
		}
		hot := [][2]int{}
		err := r.hotword.each(t.string, w, func(places []int) bool {
			hot = append(hot, [2]int{places[0], places[1]})
			return true
		})
		return func(f *finding) (bool, error) {
			from, to := f.from, f.to
			for i := 0; i < r.before && from > 0; i++ {
				_, size := utf8.DecodeLastRuneInString(t.string[:from])
				from -= size
			}
			for i := 0; i < r.after && to < len(t.string); i++ {
				_, size := utf8.DecodeRuneInString(t.string[to:])
				to += size
			}
			// Hotwords do not overlap, so the first one after from ends first.
			i := sort.Search(len(hot), func(i int) bool { return hot[i][0] >= from })
			return i < len(hot) && hot[i][1] <= to, w.spendErr(int64(r.before + r.after + 20))
		}, err
	case r.pattern != nil:
		return func(f *finding) (bool, error) {
			in, err := r.pattern.in(t.string[f.from:f.to], full, w)
			return in != inverse, err
		}, nil
	case r.words != nil:
		return func(f *finding) (bool, error) {
			w.spend(int64(f.to-f.from) * 5)
			parts, matched := tokens(t.string[f.from:f.to]), 0
			err := r.words.each(parts, w, func(first, last int) bool {
				matched += last - first + 1
				return true
			})
			if full {
				return matched > 0 && matched == len(parts), err
			}
			return matched > 0 != inverse, err
		}, nil
	}
	// ends has, for each finding of the others and those before it, the furthest end.
	others, ends, furthest := []int{}, []int{}, 0
	for i := range found {
		o, least := &found[i], r.least
		if r.exclude {
			least = o.kind.least
		}
		if !o.dropped && o.likelihood >= least && slices.Contains(r.others, o.kind) {
			furthest = max(furthest, o.to)
			others, ends = append(others, o.from), append(ends, furthest)
		}
	}
	return func(f *finding) (bool, error) {
		if full {
			i := sort.SearchInts(others, f.from+1)
			return i > 0 && ends[i-1] >= f.to, w.spendErr(20)
		}
		i := sort.SearchInts(others, f.to)
		return (i > 0 && ends[i-1] > f.from) != inverse, w.spendErr(20)
	}, w.spendErr(int64(len(found) * (1 + len(r.others))))
}

// spendErr is spend for a caller that returns an error.
func (w *work) spendErr(steps int64) error {
	w.spend(steps)
	return w.err
}

// check refuses an item that is not exactly one text or table within the limits.
func (c *contentItem) check() error {
	if c == nil {
		return rest.Invalid("item is required.")
	}
	members := 0
	for _, set := range []bool{c.Value != nil, c.Table != nil, c.ByteItem != nil} {
		if set {
			members++
		}
	}
	if members != 1 {
		return rest.Invalid("item must have one of value, table and byteItem.")
	}
	if b := c.ByteItem; b != nil && (b.Type == "" || !utf8.Valid(b.Data)) {
		return rest.Invalid("item.byteItem must have the type TEXT_UTF8 and valid UTF-8 as its data. The simulator does not read files.")
	}
	if c.Table == nil {
		return nil
	}
	if err := atMost(len(c.Table.Headers), maxColumns, "item.table.headers"); err != nil {
		return err
	}
	names := map[string]bool{}
	for _, h := range c.Table.Headers {
		if h.Name == "" || names[h.Name] {
			return rest.Invalid("item.table.headers must have different names.")
		}
		names[h.Name] = true
	}
	if len(c.Table.Rows)*len(c.Table.Headers) > maxValues {
		return rest.Invalid("item.table has more than %d values.", maxValues)
	}
	for i := range c.Table.Rows {
		values := c.Table.Rows[i].Values
		if len(values) != len(c.Table.Headers) {
			return rest.Invalid("item.table.rows[%d] must have a value for each header.", i)
		}
		for j := range values {
			if err := values[j].check(fmt.Sprintf("item.table.rows[%d].values[%d]", i, j)); err != nil {
				return err
			}
		}
	}
	return nil
}

// plain is the text of an item that is not a table.
func (c *contentItem) plain() string {
	if c.ByteItem != nil {
		return string(c.ByteItem.Data)
	}
	return *c.Value
}

type (
	foundType struct {
		Name             string       `json:"name"`
		SensitivityScore *sensitivity `json:"sensitivityScore,omitempty"`
	}
	sensitivity struct {
		Score string `json:"score"`
	}
	span struct {
		Start jsonwire.Int64 `json:"start,omitempty"`
		End   jsonwire.Int64 `json:"end,omitempty"`
	}
	foundLocation struct {
		ByteRange        span              `json:"byteRange"`
		CodepointRange   span              `json:"codepointRange"`
		ContentLocations []contentLocation `json:"contentLocations,omitempty"`
	}
	contentLocation struct {
		RecordLocation recordLocation `json:"recordLocation"`
	}
	recordLocation struct {
		FieldID       fieldID `json:"fieldId"`
		TableLocation struct {
			RowIndex jsonwire.Int64 `json:"rowIndex,omitempty"`
		} `json:"tableLocation"`
	}
	foundValue struct {
		Quote      string        `json:"quote,omitempty"`
		InfoType   *foundType    `json:"infoType,omitempty"`
		Likelihood likelihood    `json:"likelihood"`
		Location   foundLocation `json:"location"`
		CreateTime string        `json:"createTime"`
		FindingID  string        `json:"findingId"`
	}
	inspectResult struct {
		Findings          []foundValue `json:"findings,omitempty"`
		FindingsTruncated bool         `json:"findingsTruncated,omitempty"`
	}
)

func (k *kind) reply() *foundType {
	return &foundType{Name: k.name, SensitivityScore: &sensitivity{k.sensitivity()}}
}

func (e *Engine) inspect(q *rest.Request) (any, error) {
	var given struct {
		InspectConfig       *inspectConfig `json:"inspectConfig"`
		InspectTemplateName string         `json:"inspectTemplateName"`
		Item                *contentItem   `json:"item"`
		LocationID          string         `json:"locationId"` // documented to have no effect
	}
	if err := q.Decode("request", notServed, &given); err != nil {
		return nil, err
	}
	if err := given.Item.check(); err != nil {
		return nil, err
	}
	c, err := withTemplate(e, q, &inspectTemplates, "inspectTemplateName", given.InspectTemplateName, given.InspectConfig)
	if err != nil {
		return nil, err
	}
	return e.about(q.Context, func(w *work) (any, error) {
		p, err := newPlan(c)
		if err != nil {
			return nil, err
		}
		result, err := p.inspect(given.Item, q.Now, w)
		return map[string]any{"result": result}, err
	})
}

// about runs the work of a request about content, in its turn and with its budget.
func (e *Engine) about(ctx context.Context, do func(*work) (any, error)) (any, error) {
	leave, err := e.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	w, cancel := newWork(ctx)
	defer cancel()
	return do(w)
}

func (p *plan) inspect(item *contentItem, now time.Time, w *work) (*inspectResult, error) {
	r, t, counts := &inspectResult{}, &text{}, map[*kind]int{}
	add := func(s string, header *string, row int) (more bool, err error) {
		found, err := p.scan(t, s, header, w)
		if err != nil {
			return false, err
		}
		bytes, characters := 0, 0 // up to the last finding
		for _, f := range found {
			most := p.mostOf[f.kind]
			if most == 0 {
				most = p.mostOfOther
			}
			if most > 0 && counts[f.kind] == most {
				r.FindingsTruncated = true
				continue
			}
			if len(r.Findings) == p.most {
				r.FindingsTruncated = true
				return false, nil
			}
			counts[f.kind]++
			characters += utf8.RuneCountInString(s[bytes:f.from])
			bytes = f.from
			size := utf8.RuneCountInString(s[f.from:f.to])
			v := foundValue{Likelihood: f.likelihood, CreateTime: rest.Stamp(now), FindingID: findingID(now)}
			v.Location.ByteRange = span{jsonwire.Int64(f.from), jsonwire.Int64(f.to)}
			v.Location.CodepointRange = span{jsonwire.Int64(characters), jsonwire.Int64(characters + size)}
			if header != nil {
				at := recordLocation{FieldID: fieldID{*header}}
				at.TableLocation.RowIndex = jsonwire.Int64(row)
				v.Location.ContentLocations = []contentLocation{{at}}
			}
			if !p.nameless {
				v.InfoType = f.kind.reply()
			}
			if p.quotes && f.to-f.from <= maxQuote {
				v.Quote = s[f.from:f.to]
			}
			if w.spend(int64(f.to - f.from)); !w.produce(300 + len(v.Quote)) {
				return false, w.err
			}
			r.Findings = append(r.Findings, v)
		}
		return true, nil
	}
	if item.Table == nil {
		_, err := add(item.plain(), nil, 0)
		return r, err
	}
	for i := range item.Table.Rows {
		for j := range item.Table.Rows[i].Values {
			v := &item.Table.Rows[i].Values[j]
			if !v.set() {
				continue
			}
			if more, err := add(v.String(), &item.Table.Headers[j].Name, i); err != nil || !more {
				return r, err
			}
		}
	}
	return r, nil
}

// findingID has the form of those of Google: a time and a number.
func findingID(now time.Time) string {
	var random [8]byte
	_, _ = rand.Read(random[:])
	return now.UTC().Format("2006-01-02T15:04:05.000000Z") + strconv.FormatUint(binary.BigEndian.Uint64(random[:])>>1, 10)
}
