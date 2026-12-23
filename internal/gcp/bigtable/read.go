package bigtable

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"reflect"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

// Bigtable allows a filter of 20,480 serialized bytes and 20 levels.
const (
	maxFilter      = 32 << 10 // bytes of its JSON text
	maxFilterDepth = 20
)

// Local bounds of the work of a filter.
const (
	maxProgram = 1_000       // instructions of a regular expression
	maxPooled  = 20_000      // cells that an interleave can make of a row
	maxWork    = 500_000_000 // steps of a request: one for each instruction and byte, 64 for each cell
)

// span is the byte strings from low to before high, or all from low.
type span struct {
	low, high []byte
	endless   bool
}

// after is the string that follows another one in the order of bytes.
func after(text []byte) []byte { return slices.Concat(text, []byte{0}) }

// keySpan is the span of one row key.
func keySpan(key []byte) span { return span{low: key, high: after(key)} }

// spanOf is the span of a range message.
func spanOf(what string, startClosed, startOpen, endClosed, endOpen *blob) (span, error) {
	if startClosed != nil && startOpen != nil || endClosed != nil && endOpen != nil {
		return span{}, jsonwire.Refusal("A " + what + " range must have at most one start and one end.")
	}
	s := span{endless: true}
	switch {
	case startClosed != nil:
		s.low = *startClosed
	case startOpen != nil:
		s.low = after(*startOpen)
	}
	switch {
	case endClosed != nil:
		s.high, s.endless = after(*endClosed), false
	case endOpen != nil && len(*endOpen) > 0:
		s.high, s.endless = *endOpen, false
	}
	if !s.endless && bytes.Compare(s.low, s.high) > 0 {
		return span{}, jsonwire.Refusal("A " + what + " range must not end before it starts.")
	}
	return s, nil
}

type rowRange struct {
	StartClosed *blob `json:"startKeyClosed,omitempty"`
	StartOpen   *blob `json:"startKeyOpen,omitempty"`
	EndClosed   *blob `json:"endKeyClosed,omitempty"`
	EndOpen     *blob `json:"endKeyOpen,omitempty"`
}

type rowSet struct {
	RowKeys   []blob      `json:"rowKeys,omitempty"`
	RowRanges []*rowRange `json:"rowRanges,omitempty"`
}

// spans returns the rows of a set as sorted spans that do not overlap.
func (r *rowSet) spans() ([]span, error) {
	if r == nil || len(r.RowKeys)+len(r.RowRanges) == 0 {
		return []span{{endless: true}}, nil
	}
	if len(r.RowKeys)+len(r.RowRanges) > maxSpans {
		return nil, invalid("rows must hold at most " + strconv.Itoa(maxSpans) + " row keys and ranges.")
	}
	all := []span{}
	for _, key := range r.RowKeys {
		if err := acceptKey(string(key)); err != nil {
			return nil, err
		}
		all = append(all, keySpan(key))
	}
	for _, one := range r.RowRanges {
		if one == nil {
			return nil, invalid("rowRanges must not hold null.")
		}
		s, err := spanOf("row key", one.StartClosed, one.StartOpen, one.EndClosed, one.EndOpen)
		if err != nil {
			return nil, err
		}
		all = append(all, s)
	}
	slices.SortFunc(all, func(a, b span) int { return bytes.Compare(a.low, b.low) })
	merged := all[:1]
	for _, s := range all[1:] {
		last := &merged[len(merged)-1]
		switch {
		case last.endless:
		case bytes.Compare(s.low, last.high) > 0:
			merged = append(merged, s)
		case s.endless || bytes.Compare(s.high, last.high) > 0:
			last.high, last.endless = s.high, s.endless
		}
	}
	return merged, nil
}

type readRows struct {
	TableName    string         `json:"tableName,omitempty"`
	AppProfileID string         `json:"appProfileId,omitempty"`
	Rows         *rowSet        `json:"rows,omitempty"`
	Filter       *rowFilter     `json:"filter,omitempty"`
	RowsLimit    jsonwire.Int64 `json:"rowsLimit,omitempty"`
	StatsView    string         `json:"requestStatsView,omitempty"`
}

// chunk is a CellChunk with a whole cell.
type chunk struct {
	RowKey    []byte         `json:"rowKey,omitempty"` // in the first chunk of a row
	Family    string         `json:"familyName"`
	Qualifier string         `json:"qualifier"`
	Stamp     jsonwire.Int64 `json:"timestampMicros"`
	Value     []byte         `json:"value,omitempty"`
	CommitRow bool           `json:"commitRow,omitempty"` // in the last chunk of a row
}

// readRows returns the array of the replies that the method streams, one for
// each row. It takes a few rows at a time from the database, so no transaction
// is open while the filter works.
func (e *Engine) readRows(q *request, m readRows) (any, error) {
	if m.RowsLimit < 0 {
		return nil, invalid("rowsLimit must not be negative.")
	}
	if _, err := choose("requestStatsView", m.StatsView, "REQUEST_STATS_NONE"); err != nil {
		return nil, err
	}
	spans, err := m.Rows.spans()
	if err != nil {
		return nil, err
	}
	type loaded struct {
		key   string
		cells []cell
	}
	replies, size, now, seq := []any{}, 0, e.now(), int64(0)
	work := &evaluation{ctx: q.ctx}
	for len(spans) > 0 {
		rows, read := []loaded{}, int64(0)
		var schema resource[table]
		err := e.transact(q.ctx, func(tx *sql.Tx) (err error) {
			if schema, err = e.open(tx, q, target{m.TableName, m.AppProfileID}, false); err != nil {
				return err
			}
			if seq != 0 && seq != schema.seq { // another table with that name
				return notFound(e.full(q.name))
			}
			for seq = schema.seq; len(spans) > 0 && read < readAhead; {
				ended, err := scan(q.ctx, tx, seq, spans[0], func(key string, c cell) bool {
					if len(rows) == 0 || rows[len(rows)-1].key != key {
						if read >= readAhead {
							spans[0].low = []byte(key)
							return false
						}
						rows = append(rows, loaded{key: key})
					}
					row := &rows[len(rows)-1]
					row.cells = append(row.cells, c)
					read += c.cost(key)
					return true
				})
				if err != nil {
					return err
				}
				if ended {
					spans = spans[1:]
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			cells, err := work.row(m.Filter, row.key, schema.spec.live(row.cells, now))
			if err != nil {
				return nil, err
			}
			if len(cells) == 0 {
				continue
			}
			chunks := make([]chunk, len(cells))
			size += len(row.key)*4/3 + 64
			for i, c := range cells {
				// The size is known before a copy of the content is made.
				if size += int(c.cost(""))*4/3 + 4; size > maxReply {
					return nil, exhausted("The rows to return are larger than 8 MiB. Read them in parts with rowsLimit, row ranges or a filter.")
				}
				chunks[i] = chunk{Family: c.family, Qualifier: encode(c.qualifier), Stamp: jsonwire.Int64(c.stamp), Value: c.value}
			}
			chunks[0].RowKey, chunks[len(chunks)-1].CommitRow = []byte(row.key), true
			if replies = append(replies, map[string]any{"chunks": chunks}); int64(len(replies)) == int64(m.RowsLimit) {
				return replies, nil
			}
		}
	}
	return replies, nil
}

// rowFilter is a RowFilter without sink, rowSampleFilter,
// applyLabelTransformer and valueBitmaskFilter. One without members passes
// every cell.
type rowFilter struct {
	Chain      *filters `json:"chain,omitempty"`
	Interleave *filters `json:"interleave,omitempty"`
	Condition  *struct {
		Predicate *rowFilter `json:"predicateFilter"`
		True      *rowFilter `json:"trueFilter,omitempty"`
		False     *rowFilter `json:"falseFilter,omitempty"`
	} `json:"condition,omitempty"`
	PassAll        *bool        `json:"passAllFilter,omitempty"`
	BlockAll       *bool        `json:"blockAllFilter,omitempty"`
	StripValue     *bool        `json:"stripValueTransformer,omitempty"`
	RowKey         *pattern     `json:"rowKeyRegexFilter,omitempty"`
	Family         *textPattern `json:"familyNameRegexFilter,omitempty"`
	Qualifier      *pattern     `json:"columnQualifierRegexFilter,omitempty"`
	Value          *pattern     `json:"valueRegexFilter,omitempty"`
	ColumnRange    *columnRange `json:"columnRangeFilter,omitempty"`
	ValueRange     *valueRange  `json:"valueRangeFilter,omitempty"`
	TimestampRange *timeRange   `json:"timestampRangeFilter,omitempty"`
	RowOffset      *int32       `json:"cellsPerRowOffsetFilter,omitempty"`
	RowLimit       *int32       `json:"cellsPerRowLimitFilter,omitempty"`
	ColumnLimit    *int32       `json:"cellsPerColumnLimitFilter,omitempty"`
}

type filters struct {
	Filters []rowFilter `json:"filters"`
}

func (f *rowFilter) UnmarshalJSON(raw []byte) error {
	if len(raw) > maxFilter || depth(raw) > 2*maxFilterDepth {
		return jsonwire.Refusal(fmt.Sprintf("A filter must have at most %d KiB and %d levels.", maxFilter>>10, maxFilterDepth))
	}
	if string(raw) == "null" {
		return jsonwire.Refusal("A list of filters must not hold null.")
	}
	type plain rowFilter
	if err := jsonwire.ShapeOf(reflect.TypeFor[plain]()).Decode(raw, "filter", unread, (*plain)(f)); err != nil {
		return err
	}
	if members(*f) > 1 {
		return jsonwire.Refusal("A filter must have one kind. Put several filters into a chain or an interleave.")
	}
	for _, list := range []*filters{f.Chain, f.Interleave} {
		if list != nil && len(list.Filters) < 2 {
			return jsonwire.Refusal("A chain or an interleave must have at least two filters.")
		}
	}
	for _, flag := range []*bool{f.PassAll, f.BlockAll, f.StripValue} {
		if flag != nil && !*flag {
			return jsonwire.Refusal("passAllFilter, blockAllFilter and stripValueTransformer must be true.")
		}
	}
	for _, count := range []*int32{f.RowOffset, f.RowLimit, f.ColumnLimit} {
		if count != nil && *count < 0 {
			return jsonwire.Refusal("The number of cells in a filter must not be negative.")
		}
	}
	if f.Condition != nil && f.Condition.Predicate == nil {
		return jsonwire.Refusal("condition.predicateFilter is required.")
	}
	if f.TimestampRange != nil {
		return f.TimestampRange.accept()
	}
	return nil
}

// depth is the number of nested objects of a JSON value. Every level of a
// filter is two objects.
func depth(raw []byte) int {
	d := json.NewDecoder(bytes.NewReader(raw))
	open, most := 0, 0
	for {
		token, err := d.Token()
		if err != nil {
			return most
		}
		switch token {
		case json.Delim('{'):
			open++
			most = max(most, open)
		case json.Delim('}'):
			open--
		}
	}
}

// columnRange is a ColumnRange.
type columnRange struct {
	family     string
	qualifiers span
}

func (c *columnRange) UnmarshalJSON(raw []byte) (err error) {
	var m struct {
		Family      string `json:"familyName"`
		StartClosed *blob  `json:"startQualifierClosed"`
		StartOpen   *blob  `json:"startQualifierOpen"`
		EndClosed   *blob  `json:"endQualifierClosed"`
		EndOpen     *blob  `json:"endQualifierOpen"`
	}
	if err := jsonwire.ShapeOf(reflect.TypeOf(m)).Decode(raw, "columnRangeFilter", unread, &m); err != nil {
		return err
	}
	c.family = m.Family
	c.qualifiers, err = spanOf("qualifier", m.StartClosed, m.StartOpen, m.EndClosed, m.EndOpen)
	return err
}

// valueRange is a ValueRange.
type valueRange struct{ span }

func (v *valueRange) UnmarshalJSON(raw []byte) (err error) {
	var m struct {
		StartClosed *blob `json:"startValueClosed"`
		StartOpen   *blob `json:"startValueOpen"`
		EndClosed   *blob `json:"endValueClosed"`
		EndOpen     *blob `json:"endValueOpen"`
	}
	if err := jsonwire.ShapeOf(reflect.TypeOf(m)).Decode(raw, "valueRangeFilter", unread, &m); err != nil {
		return err
	}
	v.span, err = spanOf("value", m.StartClosed, m.StartOpen, m.EndClosed, m.EndOpen)
	return err
}

// pattern is an RE2 expression that a whole byte string must match. Bytes are
// Latin-1 characters for it, as in Bigtable.
type pattern struct {
	expression *regexp.Regexp
	cost       int64
}

func (p *pattern) UnmarshalJSON(raw []byte) error {
	var text blob
	if err := text.UnmarshalJSON(raw); err != nil {
		return err
	}
	return p.compile(text)
}

// textPattern is a pattern for column families, which are text.
type textPattern struct{ pattern }

func (p *textPattern) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return err
	}
	if strings.Contains(text, ":") {
		return jsonwire.Refusal("familyNameRegexFilter must not contain a colon.")
	}
	return p.compile([]byte(text))
}

func (p *pattern) compile(text []byte) error {
	// \z is allowed where \C is: not in a character class. So this parse
	// refuses what the replacement of \C could change.
	tree, err := syntax.Parse(latin(text, `\z`), syntax.Perl)
	if err != nil {
		return jsonwire.Refusal(fmt.Sprintf("The regular expression %.64q is not valid or not supported by the simulator.", text))
	}
	if p.cost = instructions(tree); p.cost > maxProgram {
		return jsonwire.Refusal(fmt.Sprintf("The regular expression %.64q is too large for the simulator. Use smaller repetitions.", text))
	}
	p.expression, err = regexp.Compile(`\A(?:` + latin(text, `(?s:.)`) + `)\z`)
	return err
}

// latin writes bytes as Latin-1 characters, and wildcard for the escape \C,
// which Go does not know. Between \Q and \E there are no escapes.
func latin(text []byte, wildcard string) string {
	var b strings.Builder
	quoted := false
	for i := 0; i < len(text); i++ {
		if text[i] != '\\' || i+1 == len(text) || quoted && text[i+1] != 'E' {
			b.WriteRune(rune(text[i]))
			continue
		}
		i++
		if quoted = text[i] == 'Q'; text[i] == 'C' {
			b.WriteString(wildcard)
			continue
		}
		b.WriteByte('\\')
		b.WriteRune(rune(text[i]))
	}
	if quoted { // The end of the text ends the quotation.
		b.WriteString(`\E`)
	}
	return b.String()
}

// instructions is at least about the size of the program of an expression. It
// is known before the repetitions are written out.
func instructions(e *syntax.Regexp) int64 {
	n := int64(1 + len(e.Rune))
	for _, part := range e.Sub {
		n += instructions(part)
	}
	if e.Op == syntax.OpRepeat {
		n *= int64(max(e.Min, e.Max, 1))
	}
	return min(n, math.MaxInt32)
}

// evaluation applies filters to the rows of one request. It counts the work,
// with every byte that is read, and stops when the request ends.
type evaluation struct {
	ctx  context.Context
	key  []byte // of the row
	work int64
}

// placed is a cell with its position and that of its column in the row, so
// filters compare the columns of a row only once.
type placed struct {
	cell
	at, column int
}

// row returns the cells of a row that a filter passes.
func (v *evaluation) row(f *rowFilter, key string, cells []cell) ([]cell, error) {
	if f == nil {
		return cells, nil
	}
	in := make([]placed, len(cells))
	for i, c := range cells {
		if in[i] = (placed{c, i, i}); i > 0 && c.sameColumn(cells[i-1]) {
			in[i].column = in[i-1].column
		}
	}
	v.key = []byte(key)
	out, err := v.apply(f, in)
	passed := make([]cell, len(out))
	for i, c := range out {
		passed[i] = c.cell
	}
	return passed, err
}

func (v *evaluation) spend(steps int64) error {
	if v.work += steps; v.work > maxWork {
		return exhausted("The filter does more work than the simulator allows in one request. Read fewer rows or use a simpler filter.")
	}
	return v.ctx.Err()
}

func (v *evaluation) matches(p *pattern, text []byte) (bool, error) {
	if err := v.spend(p.cost * int64(len(text)+1)); err != nil {
		return false, err
	}
	matched := p.expression.MatchReader(&latinReader{v.ctx, text, 0})
	return matched, v.ctx.Err()
}

// latinReader reads bytes as Latin-1 characters without a copy. It ends early
// when the request ends, and with it the match of a long text.
type latinReader struct {
	ctx  context.Context
	text []byte
	at   int
}

func (l *latinReader) ReadRune() (rune, int, error) {
	if l.at == len(l.text) || l.at%4096 == 0 && l.ctx.Err() != nil {
		return 0, 0, io.EOF
	}
	l.at++
	return rune(l.text[l.at-1]), 1, nil
}

func (v *evaluation) within(s *span, text []byte) (bool, error) {
	err := v.spend(int64(min(len(text), len(s.low)+len(s.high))))
	return bytes.Compare(text, s.low) >= 0 && (s.endless || bytes.Compare(text, s.high) < 0), err
}

// apply returns the cells that a filter passes. It never changes the given
// cells, because an interleave and a condition use them again.
func (v *evaluation) apply(f *rowFilter, cells []placed) ([]placed, error) {
	if err := v.spend(64 * int64(len(cells)+1)); err != nil {
		return nil, err
	}
	var err error
	// pass keeps the cells for which its function is true.
	pass := func(ok func(int, placed) bool) ([]placed, error) {
		kept := []placed{}
		for i, c := range cells {
			if ok(i, c) {
				kept = append(kept, c)
			}
			if err != nil {
				return nil, err
			}
		}
		return kept, nil
	}
	match := func(p *pattern, text []byte) (ok bool) {
		ok, err = v.matches(p, text)
		return ok
	}
	within := func(s *span, text []byte) (ok bool) {
		ok, err = v.within(s, text)
		return ok
	}
	switch {
	case f.Chain != nil:
		for i := range f.Chain.Filters {
			if cells, err = v.apply(&f.Chain.Filters[i], cells); err != nil {
				return nil, err
			}
		}
	case f.Interleave != nil:
		pooled := []placed{}
		for i := range f.Interleave.Filters {
			some, err := v.apply(&f.Interleave.Filters[i], cells)
			if err != nil {
				return nil, err
			}
			if len(pooled)+len(some) > maxPooled {
				return nil, exhausted("The filter makes more than " + strconv.Itoa(maxPooled) + " cells of one row.")
			}
			pooled = append(pooled, some...)
		}
		slices.SortStableFunc(pooled, func(a, b placed) int { return a.at - b.at })
		return pooled, nil
	case f.Condition != nil:
		found, err := v.apply(f.Condition.Predicate, cells)
		if err != nil {
			return nil, err
		}
		branch := f.Condition.False
		if len(found) > 0 {
			branch = f.Condition.True
		}
		if branch == nil {
			return nil, nil
		}
		return v.apply(branch, cells)
	case f.BlockAll != nil:
		return nil, nil
	case f.StripValue != nil:
		stripped := slices.Clone(cells)
		for i := range stripped {
			stripped[i].value = nil
		}
		return stripped, nil
	case f.RowKey != nil:
		if !match(f.RowKey, v.key) {
			return nil, err
		}
	case f.Family != nil:
		return pass(func(_ int, c placed) bool { return match(&f.Family.pattern, []byte(c.family)) })
	case f.Qualifier != nil:
		return pass(func(_ int, c placed) bool { return match(f.Qualifier, c.qualifier) })
	case f.Value != nil:
		return pass(func(_ int, c placed) bool { return match(f.Value, c.value) })
	case f.ColumnRange != nil:
		return pass(func(_ int, c placed) bool {
			return c.family == f.ColumnRange.family && within(&f.ColumnRange.qualifiers, c.qualifier)
		})
	case f.ValueRange != nil:
		return pass(func(_ int, c placed) bool { return within(&f.ValueRange.span, c.value) })
	case f.TimestampRange != nil:
		return pass(func(_ int, c placed) bool { return f.TimestampRange.holds(c.stamp) })
	case f.RowOffset != nil:
		return pass(func(i int, _ placed) bool { return i >= int(*f.RowOffset) })
	case f.RowLimit != nil:
		return pass(func(i int, _ placed) bool { return i < int(*f.RowLimit) })
	case f.ColumnLimit != nil:
		newer := 0
		return pass(func(i int, c placed) bool {
			if newer++; i == 0 || c.column != cells[i-1].column {
				newer = 0
			}
			return newer < int(*f.ColumnLimit)
		})
	}
	return cells, nil
}
