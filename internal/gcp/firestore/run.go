package firestore

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/budget"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// hit is a document that a query returns, with its position among the results.
type hit struct {
	row
	key []byte
}

// found is what a query read. work is what is left of its budget.
type found struct {
	began   rest.Bytes
	at      string // the time of the reading
	hits    []hit
	skipped int
	work    *budget.Budget
}

// run reads the documents of a query in one SQLite transaction, which ends
// before the first of them is decoded. The caller calls done after its last use
// of the budget.
func (e *Engine) run(q *rest.Request, r reading, look *query) (out *found, done func(), err error) {
	release, err := e.querying.Take(q.Context)
	if err != nil {
		return nil, nil, err
	}
	b, cancel := budget.New(q.Context)
	end := func() { cancel(); release() }
	defer func() {
		if err != nil {
			end()
		}
	}()
	out = &found{work: b}
	rows := []row{}
	out.began, err = e.readIn(b.Context, q, r, func(s *store, t *transaction) (err error) {
		out.at = stamped(s.now(q.Now))
		if err := look.requireIndex(s); err != nil {
			return err
		}
		if rows, err = look.read(b.Context, s); err != nil {
			return err
		}
		return t.sawAll(s, look.reads())
	})
	if err != nil {
		return nil, nil, b.Over(err)
	}
	if out.hits, err = look.match(b, rows); err != nil {
		return nil, nil, err
	}
	out.skipped = min(look.offset, len(out.hits))
	out.hits = out.hits[out.skipped:]
	if look.limit >= 0 && len(out.hits) > look.limit {
		out.hits = out.hits[:look.limit]
	}
	return out, end, nil
}

// reads is the scope that the results depend on. A list of missing documents
// depends on all that lies below its collection.
func (q *query) reads() scope {
	if q.missing {
		return scope{above: below(q.scope.above, q.scope.collection), descendants: true}
	}
	return q.scope
}

func (q *query) read(ctx context.Context, s *store) ([]row, error) {
	after, limit := "", -1
	if q.plain() {
		if len(q.after) > 0 { // the key of a name
			after = strings.TrimSuffix(string(q.after[1:]), nameEnd)
		}
		if q.start == nil && q.end == nil && q.limit >= 0 {
			limit = q.offset + q.limit
		}
	}
	if !q.missing {
		return s.scan(ctx, q.scope, after, limit)
	}
	collection := below(q.scope.above, q.scope.collection)
	ids, err := s.ids(ctx, collection+separator, lastID(after), limit)
	rows := []row{}
	for i := 0; err == nil && i < len(ids); i++ {
		var r row
		r, err = s.find(below(collection, ids[i]))
		rows = append(rows, r)
	}
	return rows, err
}

// match returns the documents that a query selects, in its order.
func (q *query) match(b *budget.Budget, rows []row) ([]hit, error) {
	hits := []hit{}
	held := 0
	for _, r := range rows {
		if err := b.Spend(len(r.fields) + len(r.path) + rowBytes); err != nil {
			return nil, err
		}
		d := looked{query: q, work: b, path: r.path}
		if len(q.looks) > 0 {
			all, err := decodeFields(r.fields)
			if err != nil {
				return nil, err
			}
			d.values, d.keys = make([]value, len(q.looks)), make([][]byte, len(q.looks))
			for i, names := range q.looks {
				d.values[i], _ = all.at(names)
			}
		}
		// A value that is not there has no kind.
		if slices.ContainsFunc(q.present, func(slot int) bool { return d.values[slot].kind == 0 }) || q.where != nil && !d.matches(q.where) {
			if b.Err() != nil {
				return nil, b.Err()
			}
			continue
		}
		h := hit{row: r}
		for _, o := range q.orders {
			if o.names == nil {
				h.key = o.append(h.key, nameKey(r.path))
			} else {
				h.key = o.append(h.key, d.key(o.slot))
			}
		}
		if held += len(h.key); held > maxStoredBytes {
			return nil, rest.Exhausted("The values by which the query orders its results are too long for the simulator.")
		}
		if b.Err() != nil {
			return nil, b.Err()
		}
		if (q.start == nil || q.start.reached(h.key)) && (q.end == nil || !q.end.reached(h.key)) && (q.after == nil || bytes.Compare(h.key, q.after) > 0) {
			hits = append(hits, h)
		}
	}
	if !q.plain() {
		slices.SortFunc(hits, func(x, y hit) int {
			_ = b.Spend(1 + min(len(x.key), len(y.key))/16) // sticky: looked at below
			if b.Err() != nil {
				return 0
			}
			return bytes.Compare(x.key, y.key)
		})
	}
	return hits, b.Err()
}

// reached reports whether a key is at or after a bound.
func (at *bound) reached(key []byte) bool {
	if bytes.HasPrefix(key, at.key) {
		return at.before
	}
	return bytes.Compare(key, at.key) > 0
}

// looked is a document during the filters, with the values of the fields that
// the query looks at and their keys, each worked out once.
type looked struct {
	*query
	work   *budget.Budget
	path   string
	values []value
	keys   [][]byte
}

func (d *looked) key(slot int) []byte {
	if d.keys[slot] == nil {
		d.keys[slot] = d.values[slot].key(true)
		_ = d.work.Spend(len(d.keys[slot])) // sticky: match looks at it
	}
	return d.keys[slot]
}

func (d *looked) matches(f *filter) bool {
	switch f.op {
	case "AND":
		return !slices.ContainsFunc(f.parts, func(part filter) bool { return !d.matches(&part) })
	case "OR":
		return slices.ContainsFunc(f.parts, func(part filter) bool { return d.matches(&part) })
	}
	_ = d.work.Spend(1) // sticky: match looks at it
	var key []byte
	if f.names == nil {
		key = nameKey(d.path)
	} else if d.values[f.slot].kind == 0 {
		return false
	} else if strings.HasPrefix(f.op, "ARRAY") {
		return d.values[f.slot].kind == array && slices.ContainsFunc(d.values[f.slot].list, func(item value) bool {
			key := item.key(true)
			return d.work.Spend(len(key)) == nil && f.keys[string(key)]
		})
	} else {
		key = d.key(f.slot)
	}
	switch f.op {
	case "EQUAL", "IN":
		return f.keys[string(key)]
	case "NOT_EQUAL", "NOT_IN":
		// Null differs from nothing, and nothing differs from null in a list.
		return key[0] != nullLabel && !f.keys[string(key)] && (f.op == "NOT_EQUAL" || !f.keys[string([]byte{nullLabel})])
	}
	if key[0] != f.key[0] { // another type
		return false
	}
	switch order := bytes.Compare(key, f.key); f.op {
	case "LESS_THAN":
		return order < 0
	case "LESS_THAN_OR_EQUAL":
		return order <= 0
	case "GREATER_THAN":
		return order > 0
	}
	return bytes.Compare(key, f.key) >= 0 // GREATER_THAN_OR_EQUAL
}

// replies are the Document messages of the results.
func (f *found) replies(e *Engine, database string, m mask) ([]*reply, error) {
	size, out := 0, []*reply{}
	for _, h := range f.hits {
		if size += len(h.fields) + len(h.path) + rowBytes; size > maxReply {
			return nil, tooLarge()
		}
		if m != nil {
			if err := f.work.Spend(len(h.fields)); err != nil {
				return nil, err
			}
		}
		one, err := e.reply(database, h.row, m)
		if err != nil {
			return nil, err
		}
		out = append(out, one)
	}
	return out, nil
}

// parentOf is the document whose collections a method reads, "" for the root.
func parentOf(q *rest.Request) string {
	if len(q.IDs) < 2 {
		return ""
	}
	path, _ := parsePath(q.IDs[1]) // checked by validID
	return path
}

func (e *Engine) runQuery(q *rest.Request) (any, error) {
	var body struct {
		StructuredQuery *structuredQuery    `json:"structuredQuery"`
		Transaction     rest.Bytes          `json:"transaction"`
		NewTransaction  *transactionOptions `json:"newTransaction"`
	}
	if err := q.Decode("RunQueryRequest", unread, &body); err != nil {
		return nil, err
	}
	look, err := e.newQuery(q.IDs[0], parentOf(q), body.StructuredQuery)
	if err != nil {
		return nil, err
	}
	var m mask
	if given := body.StructuredQuery.Select; given != nil && len(given.Fields) > 0 {
		paths := []string{}
		for _, f := range given.Fields {
			paths = append(paths, f.FieldPath)
		}
		if m, err = newMask(paths); err != nil {
			return nil, rest.Invalid("select: %s", err)
		}
	}
	found, done, err := e.run(q, reading{body.Transaction, body.NewTransaction}, look)
	if err != nil {
		return nil, err
	}
	defer done()
	documents, err := found.replies(e, q.IDs[0], m)
	if err != nil {
		return nil, err
	}
	out := started(found.began)
	for _, d := range documents {
		out = append(out, streamed{Document: d, ReadTime: found.at})
	}
	if len(documents) == 0 {
		out = append(out, streamed{ReadTime: found.at})
	}
	out[len(started(found.began))].Skipped = found.skipped
	return out, nil
}

type aggregation struct {
	Alias string `json:"alias"`
	Count *struct {
		UpTo jsonwire.Int64 `json:"upTo"`
	} `json:"count"`
	Sum *struct {
		Field fieldReference `json:"field"`
	} `json:"sum"`
	Avg *struct {
		Field fieldReference `json:"field"`
	} `json:"avg"`
}

// total is an aggregation while it runs. Integers are added exactly.
type total struct {
	alias    string
	kind     string   // count, sum or avg
	upTo     int64    // of count, 0 for no bound
	names    []string // the field, nil for count
	count    int64    // of documents, or of numbers
	integers big.Int
	doubles  float64
	inexact  bool // whether there was a double
}

func (t *total) add(v value) {
	switch {
	case t.kind == "count":
	case v.kind == integer:
		t.integers.Add(&t.integers, big.NewInt(v.n))
	case v.kind == double:
		t.doubles, t.inexact = t.doubles+v.f, true
	default:
		return // sums and averages leave out what is not a number
	}
	t.count++
}

func (t *total) result() value {
	if t.kind == "count" {
		if t.upTo > 0 {
			t.count = min(t.count, t.upTo)
		}
		return value{kind: integer, n: t.count}
	}
	whole, _ := new(big.Float).SetInt(&t.integers).Float64()
	switch sum := whole + t.doubles; {
	case t.kind == "avg" && t.count == 0:
		return value{kind: null}
	case t.kind == "avg":
		return value{kind: double, f: sum / float64(t.count)}
	case !t.inexact && t.integers.IsInt64():
		return value{kind: integer, n: t.integers.Int64()}
	case math.IsNaN(sum):
		return value{kind: double, f: math.NaN()}
	default:
		return value{kind: double, f: sum}
	}
}

// newTotals checks the aggregations and adds their fields to the query. Only
// documents that have all of these fields count, as in Firestore.
func (q *query) newTotals(given []aggregation) ([]*total, error) {
	if len(given) == 0 || len(given) > maxAggregations {
		return nil, rest.Invalid("aggregations must have 1 to %d aggregations.", maxAggregations)
	}
	totals, aliases, unnamed := []*total{}, map[string]bool{}, 0
	for _, a := range given {
		t, path := &total{alias: a.Alias}, ""
		kinds := 0
		if a.Count != nil {
			kinds++
			if t.kind, t.upTo = "count", int64(a.Count.UpTo); t.upTo < 0 {
				return nil, rest.Invalid("count.upTo must be greater than zero.")
			}
		}
		if a.Sum != nil {
			kinds++
			t.kind, path = "sum", a.Sum.Field.FieldPath
		}
		if a.Avg != nil {
			kinds++
			t.kind, path = "avg", a.Avg.Field.FieldPath
		}
		if kinds != 1 {
			return nil, rest.Invalid("An aggregation must have exactly one of count, sum and avg.")
		}
		if t.kind != "count" {
			names, err := parseField(path)
			if err != nil {
				return nil, rest.Invalid("%s: %s", t.kind, err)
			}
			t.names = names
			q.present = append(q.present, q.slot(names, formatField(names)))
		}
		if t.alias == "" {
			unnamed++
			t.alias = "field_" + strconv.Itoa(unnamed)
		}
		if err := checkFieldName(t.alias); err != nil {
			return nil, rest.Invalid("alias: %s", err)
		}
		if aliases[t.alias] {
			return nil, rest.Invalid("Two aggregations have the alias %.64q.", t.alias)
		}
		aliases[t.alias] = true
		totals = append(totals, t)
	}
	if q.scope.collection == "" && len(q.looks) > 0 {
		return nil, rest.Invalid("sum and avg need the ID of a collection in from.")
	}
	return totals, nil
}

func (e *Engine) runAggregationQuery(q *rest.Request) (any, error) {
	var body struct {
		StructuredAggregationQuery struct {
			StructuredQuery *structuredQuery `json:"structuredQuery"`
			Aggregations    []aggregation    `json:"aggregations"`
		} `json:"structuredAggregationQuery"`
		Transaction    rest.Bytes          `json:"transaction"`
		NewTransaction *transactionOptions `json:"newTransaction"`
	}
	if err := q.Decode("RunAggregationQueryRequest", unread, &body); err != nil {
		return nil, err
	}
	look, err := e.newQuery(q.IDs[0], parentOf(q), body.StructuredAggregationQuery.StructuredQuery)
	if err != nil {
		return nil, err
	}
	totals, err := look.newTotals(body.StructuredAggregationQuery.Aggregations)
	if err != nil {
		return nil, err
	}
	found, done, err := e.run(q, reading{body.Transaction, body.NewTransaction}, look)
	if err != nil {
		return nil, err
	}
	defer done()
	for _, h := range found.hits {
		var all fields
		if len(look.present) > 0 { // there may be a field to add
			if err := found.work.Spend(len(h.fields)); err != nil {
				return nil, err
			}
			if all, err = decodeFields(h.fields); err != nil {
				return nil, err
			}
		}
		for _, t := range totals {
			var v value
			if t.names != nil {
				v, _ = all.at(t.names)
			}
			t.add(v)
		}
	}
	results := fields{}
	for _, t := range totals {
		results[t.alias] = t.result()
	}
	return append(started(found.began), streamed{ReadTime: found.at, Result: map[string]any{"aggregateFields": json.RawMessage(results.json(nil))}}), nil
}
