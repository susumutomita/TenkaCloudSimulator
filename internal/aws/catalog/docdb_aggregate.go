package catalog

import (
	"cmp"
	"strings"
)

const docdbStages = 500 // the quota of Amazon DocumentDB for one pipeline

// docdbExpression computes a value from a document, or bsonNone.
type docdbExpression func(w *docdbWork, root bsonD) any

func docdbExpressionOf(w *docdbWork, value any) (docdbExpression, error) {
	if !w.spend(docdbConditionWork) {
		return nil, errDocDBWork
	}
	switch v := value.(type) {
	case string:
		return docdbPathOf(v)
	case []any:
		var items []docdbExpression
		for _, item := range v {
			expression, err := docdbExpressionOf(w, item)
			if err != nil {
				return nil, err
			}
			items = append(items, expression)
		}
		return func(w *docdbWork, root bsonD) any {
			out := []any{}
			for _, item := range items {
				value := item(w, root)
				if value == any(bsonNone{}) {
					value = nil
				}
				out = docdbPut(w, out, value)
			}
			return out
		}, nil
	case bsonD:
		if v.first() == "$literal" && len(v) == 1 {
			return func(*docdbWork, bsonD) any { return v[0].value }, nil
		}
		var fields []docdbExpression
		for i, e := range v {
			if strings.HasPrefix(e.name, "$") {
				return nil, docdbFail(168, "Unrecognized expression '%.128s'. The simulator has $literal only.", e.name)
			}
			w.spend(i) // the search for a second field of the name
			if e.name == "" || strings.Contains(e.name, ".") || v.index(e.name) != i {
				return nil, docdbFail(40183, "'%.128s' cannot be a field name in an expression.", e.name)
			}
			expression, err := docdbExpressionOf(w, e.value)
			if err != nil {
				return nil, err
			}
			fields = append(fields, expression)
		}
		return func(w *docdbWork, root bsonD) any {
			out := bsonD{}
			for i, field := range fields {
				if value := field(w, root); value != any(bsonNone{}) {
					out = docdbPut(w, out, bsonE{v[i].name, value})
				}
			}
			return out
		}, nil
	}
	return func(*docdbWork, bsonD) any { return value }, nil
}

func docdbPathOf(text string) (docdbExpression, error) {
	path, isPath := strings.CutPrefix(text, "$")
	if !isPath {
		return func(*docdbWork, bsonD) any { return text }, nil
	}
	if variable, ok := strings.CutPrefix(path, "$"); ok {
		name, rest, below := strings.Cut(variable, ".")
		if name != "ROOT" && name != "CURRENT" {
			return nil, docdbFail(17276, "Use of undefined variable: %.128s", name)
		}
		if path = rest; !below {
			return func(_ *docdbWork, root bsonD) any { return root }, nil
		}
	}
	parts := strings.Split(path, ".")
	for _, part := range parts {
		if part == "" || part[0] == '$' {
			return nil, docdbFail(16872, "'%.128s' is not a valid field path", text)
		}
	}
	return func(w *docdbWork, root bsonD) any { return docdbAt(w, root, parts) }, nil
}

// docdbAt reads a field path: of an array, the values in its documents. It
// skips every other element, also an array in the array.
func docdbAt(w *docdbWork, value any, path []string) any {
	if len(path) == 0 {
		return value
	}
	switch v := value.(type) {
	case bsonD:
		if w.spend(len(v) + 1) {
			return docdbAt(w, v.get(path[0]), path[1:])
		}
	case []any:
		out := []any{}
		for _, item := range v {
			if !w.spend(1) {
				break
			}
			d, _ := item.(bsonD)
			if found := docdbAt(w, d, path); found != any(bsonNone{}) {
				out = docdbPut(w, out, found)
			}
		}
		return out
	}
	return bsonNone{}
}

type docdbStage func(w *docdbWork, in []bsonD) ([]bsonD, error)

func docdbAggregate(t *docdbTx, f *docdbFields) (bsonD, error) {
	c, err := t.collection(docdbField[string](f, f.of), false)
	if err != nil {
		return nil, err
	}
	pipeline, cursor := docdbRequired[[]any](f, "pipeline"), f.document("cursor")
	batch := cursor.number("batchSize", docdbFirstBatch)
	_ = f.flag("allowDiskUse") // everything is in memory
	if err := cmp.Or(f.err, cursor.done(), f.done()); err != nil {
		return nil, err
	}
	if f.d.index("cursor") < 0 {
		return nil, docdbFail(9, "The 'cursor' option is required")
	}
	if len(pipeline) > docdbStages {
		return nil, docdbFail(docdbBadValue, "A pipeline has at most %d stages.", docdbStages)
	}
	query := docdbEverything
	var stages []docdbStage
	for i, item := range pipeline {
		d, _ := item.(bsonD)
		if len(d) != 1 {
			return nil, docdbFail(40323, "A pipeline stage specification object must contain exactly one field.")
		}
		if filter, ok := d[0].value.(bsonD); i == 0 && ok && d[0].name == "$match" {
			if query, err = docdbQueryOf(&t.docdbWork, filter); err != nil {
				return nil, err
			}
			continue
		}
		stage, err := docdbStageOf(&t.docdbWork, d[0])
		if err != nil {
			return nil, err
		}
		stages = append(stages, stage)
	}
	var documents []bsonD
	if err := t.scan(c, query, func(r docdbRow) error { documents = append(documents, r.d); return nil }); err != nil {
		return nil, err
	}
	for _, stage := range stages {
		if documents, err = stage(&t.docdbWork, documents); err != nil {
			return nil, err
		}
		if t.left < 0 {
			return nil, errDocDBWork
		}
	}
	var found []bsonRaw
	size := 0
	for _, d := range documents {
		raw, err := bsonEncode(d, docdbMaxDocument)
		if err != nil {
			return nil, err
		}
		if !t.spend(len(raw)) {
			return nil, errDocDBWork
		}
		if size += len(raw) + docdbHeldEach; size > docdbCursorBytes {
			return nil, docdbFail(docdbTooMuch, "The result of an aggregation can have at most %d MB in the simulator.", docdbCursorBytes>>20)
		}
		found = append(found, raw)
	}
	return t.cursor(t.db+"."+f.d[0].value.(string), found, batch, false)
}

func docdbStageOf(w *docdbWork, e bsonE) (docdbStage, error) {
	d, isDocument := e.value.(bsonD)
	number, isWhole := bsonWhole(e.value)
	switch e.name {
	case "$match":
		if !isDocument {
			return nil, docdbFail(15959, "the match filter must be an expression in an object")
		}
		query, err := docdbQueryOf(w, d)
		return func(w *docdbWork, in []bsonD) ([]bsonD, error) {
			var out []bsonD
			for _, d := range in {
				if query.match(w, d) {
					out = append(out, d)
				}
			}
			return out, nil
		}, err
	case "$sort":
		sort, err := docdbSortOf(d)
		if err == nil && sort == nil {
			err = docdbFail(15976, "$sort stage must have at least one sort key")
		}
		return func(w *docdbWork, in []bsonD) ([]bsonD, error) {
			var items []docdbSorted[bsonD]
			for _, d := range in {
				key, err := sort.key(w, d)
				if err != nil {
					return nil, err
				}
				items = append(items, docdbSorted[bsonD]{key: key, value: d})
			}
			return docdbInOrder(w, sort, items)
		}, err
	case "$skip":
		if !isWhole || number < 0 {
			return nil, docdbFail(15956, "Argument to $skip must be a whole number that is not negative")
		}
		return func(_ *docdbWork, in []bsonD) ([]bsonD, error) { return in[min(number, int64(len(in))):], nil }, nil
	case "$limit":
		if !isWhole || number < 1 {
			return nil, docdbFail(15958, "the limit must be positive")
		}
		return func(_ *docdbWork, in []bsonD) ([]bsonD, error) { return in[:min(number, int64(len(in)))], nil }, nil
	case "$project":
		if len(d) == 0 {
			return nil, docdbFail(40177, "$project requires at least one output field.")
		}
		shape, err := docdbProjectionOf(w, d, true)
		return func(w *docdbWork, in []bsonD) ([]bsonD, error) {
			return docdbMade(w, len(in), func(i int) bsonD { return shape.apply(w, in[i]) })
		}, err
	case "$count":
		name, _ := e.value.(string)
		if name == "" || name[0] == '$' || strings.ContainsAny(name, ".\x00") {
			return nil, docdbFail(40156, "the count field must be a non-empty string without '$', '.' and null")
		}
		return func(_ *docdbWork, in []bsonD) ([]bsonD, error) {
			if len(in) == 0 {
				return nil, nil
			}
			return []bsonD{{{name, int32(len(in))}}}, nil
		}, nil
	case "$group":
		return docdbGroup(w, d)
	}
	return nil, docdbFail(docdbNoStage, "Aggregation stage not supported: '%.128s'", e.name)
}

// docdbMade builds the documents of a stage. A document can name one value many
// times, so its size is checked before the next stage can do so again.
func docdbMade(w *docdbWork, n int, build func(int) bsonD) ([]bsonD, error) {
	out, size := make([]bsonD, n), 0
	for i := range out {
		out[i] = build(i)
		raw, err := bsonEncode(out[i], docdbMaxDocument)
		if err != nil {
			return nil, err
		}
		if size += len(raw); size > docdbClusterBytes {
			return nil, docdbFail(docdbTooMuch, "The documents between two stages can have at most %d MB in the simulator.", docdbClusterBytes>>20)
		}
		if !w.spend(docdbHeldEach + len(raw)) {
			return nil, errDocDBWork
		}
	}
	return out, nil
}

const docdbAccumulatorHeld = 128 // work that stands for the memory of an accumulator

// docdbAccumulator collects the values of one group.
type docdbAccumulator struct {
	name  string
	value any
	n     int64
	sum   float64
	list  []any
	held  map[string]bool
}

func docdbGroup(w *docdbWork, d bsonD) (docdbStage, error) {
	if d.index("_id") < 0 {
		return nil, docdbFail(15955, "a group specification must include an _id")
	}
	id, err := docdbExpressionOf(w, d.get("_id"))
	if err != nil {
		return nil, err
	}
	var names, operators []string
	var values []docdbExpression
	for i, e := range d {
		if e.name == "_id" {
			if d.index("_id") != i {
				return nil, docdbFail(15948, "a group's _id may only be specified once")
			}
			continue
		}
		w.spend(i) // the search for a second field of the name
		accumulator, _ := e.value.(bsonD)
		if e.name == "" || e.name[0] == '$' || strings.Contains(e.name, ".") || d.index(e.name) != i || len(accumulator) != 1 {
			return nil, docdbFail(40234, "The field '%.128s' of $group must have a simple name and one accumulator.", e.name)
		}
		switch accumulator[0].name {
		case "$sum", "$avg", "$min", "$max", "$first", "$last", "$push", "$addToSet":
		default:
			return nil, docdbFail(docdbNoAccumulator, "Feature not supported: the accumulator '%.128s'", accumulator[0].name)
		}
		value, err := docdbExpressionOf(w, accumulator[0].value)
		if err != nil {
			return nil, err
		}
		names, operators, values = append(names, e.name), append(operators, accumulator[0].name), append(values, value)
	}
	type group struct {
		id           any
		accumulators []docdbAccumulator
	}
	return func(w *docdbWork, in []bsonD) ([]bsonD, error) {
		var groups []*group
		byKey := map[string]*group{}
		for _, d := range in {
			of := id(w, d)
			if of == any(bsonNone{}) {
				of = nil
			}
			if !w.weigh(of) {
				return nil, errDocDBWork
			}
			key := string(bsonKey(nil, of))
			g := byKey[key]
			if g == nil {
				if !w.spend(docdbHeldEach + docdbAccumulatorHeld*len(names)) {
					return nil, errDocDBWork
				}
				g = &group{of, make([]docdbAccumulator, len(names))}
				groups, byKey[key] = append(groups, g), g
			}
			for i := range names {
				value := values[i](w, d)
				if !w.weigh(value) {
					return nil, errDocDBWork
				}
				g.accumulators[i].name = operators[i]
				if err := g.accumulators[i].add(w, value); err != nil {
					return nil, err
				}
			}
		}
		return docdbMade(w, len(groups), func(i int) bsonD {
			out := bsonD{{"_id", groups[i].id}}
			for j := range names {
				out = append(out, bsonE{names[j], groups[i].accumulators[j].result()})
			}
			return out
		})
	}, nil
}

func (a *docdbAccumulator) add(w *docdbWork, v any) error {
	none := v == any(bsonNone{})
	switch a.name {
	case "$sum", "$avg":
		if _, decimal := v.(bsonDecimal); decimal {
			return docdbFail(docdbUnsupported, "Feature not supported: the simulator does not calculate with Decimal128")
		}
		double, isNumber := bsonAdd(0.0, v)
		if !isNumber {
			return nil
		}
		a.n++
		a.sum += double.(float64)
		if a.value == nil {
			a.value = int32(0)
		}
		if sum, fits := bsonAdd(a.value, v); fits {
			a.value = sum
		} else {
			a.value = a.sum
		}
	case "$min", "$max":
		sign := map[string]int{"$min": -1, "$max": 1}[a.name]
		if !none && v != nil && (a.value == nil || bsonCompare(v, a.value)*sign > 0) {
			a.value = v
		}
	case "$first", "$last":
		if a.n++; a.n == 1 || a.name == "$last" {
			if a.value = v; none {
				a.value = nil
			}
		}
	default:
		if none {
			return nil
		}
		if a.name == "$addToSet" {
			key := string(bsonKey(nil, v))
			if a.held == nil {
				a.held = map[string]bool{}
			}
			if a.held[key] || !w.spend(docdbAccumulatorHeld) {
				return nil
			}
			a.held[key] = true
		}
		a.list = docdbPut(w, a.list, v)
	}
	return nil
}

func (a *docdbAccumulator) result() any {
	switch a.name {
	case "$sum":
		if a.value == nil {
			return int32(0)
		}
	case "$avg":
		if a.n == 0 {
			return nil
		}
		return a.sum / float64(a.n)
	case "$push", "$addToSet":
		if a.list == nil {
			return []any{}
		}
		return a.list
	}
	return a.value
}
