package firestore

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// Limits of Firestore, Standard edition, for a query.
const (
	maxDisjunctions = 30  // in the disjunctive normal form
	maxParts        = 100 // filters, orders and the parent
	maxRanges       = 10  // fields with a range or an inequality
	maxNotIn        = 10  // values
	maxAggregations = 5
)

// maxFilterDepth is a local bound.
const maxFilterDepth = 20

type fieldReference struct {
	FieldPath string `json:"fieldPath"`
}

type cursor struct {
	Values []operand `json:"values"`
	Before bool      `json:"before"`
}

type structuredQuery struct {
	Select *struct {
		Fields []fieldReference `json:"fields"`
	} `json:"select"`
	From []struct {
		CollectionID   string `json:"collectionId"`
		AllDescendants bool   `json:"allDescendants"`
	} `json:"from"`
	Where   *filter `json:"where"`
	OrderBy []struct {
		Field     fieldReference  `json:"field"`
		Direction json.RawMessage `json:"direction"`
	} `json:"orderBy"`
	StartAt *cursor `json:"startAt"`
	EndAt   *cursor `json:"endAt"`
	Offset  int32   `json:"offset"`
	Limit   *int32  `json:"limit"`
}

var (
	fieldOperators = []string{"OPERATOR_UNSPECIFIED", "LESS_THAN", "LESS_THAN_OR_EQUAL", "GREATER_THAN", "GREATER_THAN_OR_EQUAL", "EQUAL", "NOT_EQUAL", "ARRAY_CONTAINS", "IN", "ARRAY_CONTAINS_ANY", "NOT_IN"}
	unaryOperators = []string{"OPERATOR_UNSPECIFIED", "", "IS_NAN", "IS_NULL", "IS_NOT_NAN", "IS_NOT_NULL"}
	bothOperators  = []string{"OPERATOR_UNSPECIFIED", "AND", "OR"}
)

// filter is a node of the tree of filters: AND or OR with its parts, or an
// operator on a field.
type filter struct {
	op    string // of a CompositeFilter or a FieldFilter; that of a UnaryFilter becomes EQUAL or NOT_EQUAL
	parts []filter

	names   []string // the field, nil for the name of the document
	path    string   // the field as text
	operand value
	slot    int             // of the field in the fields that a query looks at
	key     []byte          // of the operand
	keys    map[string]bool // of the elements of the operand of IN, NOT_IN and the ARRAY_CONTAINS operators
}

// UnmarshalJSON reads the whole tree in one pass, so its depth costs nothing.
func (f *filter) UnmarshalJSON(raw []byte) (err error) {
	left := maxParts
	*f, err = read(raw, func(r reader) (filter, error) { return r.filter(1, &left) })
	return err
}

func (r reader) filter(depth int, left *int) (filter, error) {
	const one = jsonwire.Refusal("A filter must have exactly one of fieldFilter, unaryFilter and compositeFilter.")
	f := filter{}
	if depth > maxFilterDepth {
		return f, jsonwire.Refusal(fmt.Sprintf("Filters can be at most %d levels deep in the simulator.", maxFilterDepth))
	}
	if token, err := r.Token(); err != nil || token != json.Delim('{') {
		return f, orRefuse(err, one)
	}
	token, err := r.Token()
	if err != nil {
		return f, err
	}
	kind, _ := token.(string)
	if !slices.Contains([]string{"fieldFilter", "unaryFilter", "compositeFilter"}, kind) {
		return f, one
	}
	if token, err = r.Token(); err != nil || token != json.Delim('{') {
		return f, orRefuse(err, jsonwire.Refusal(kind+" must be an object."))
	}
	seen := map[string]bool{}
	for r.More() {
		if token, err = r.Token(); err != nil {
			return f, err
		}
		member, _ := token.(string)
		if seen[member] {
			return f, jsonwire.Refusal(fmt.Sprintf("%s.%.64s appears twice.", kind, member))
		}
		seen[member] = true
		switch kind + "." + member {
		case "fieldFilter.op", "unaryFilter.op", "compositeFilter.op":
			operators := map[string][]string{"fieldFilter": fieldOperators, "unaryFilter": unaryOperators, "compositeFilter": bothOperators}[kind]
			var raw json.RawMessage
			if err = r.Decode(&raw); err == nil {
				f.op, err = rest.Enum(raw, kind+".op", operators)
			}
		case "fieldFilter.field", "unaryFilter.field":
			f.path, err = r.fieldPath()
		case "fieldFilter.value":
			f.operand, err = r.value(-1)
		case "compositeFilter.filters":
			if token, err = r.Token(); err != nil || token != json.Delim('[') {
				return f, orRefuse(err, "compositeFilter.filters must be a list.")
			}
			for err == nil && r.More() {
				var part filter
				if part, err = r.filter(depth+1, left); err == nil {
					f.parts = append(f.parts, part)
				}
			}
			if err == nil {
				_, err = r.Token()
			}
		default:
			err = jsonwire.Refusal(fmt.Sprintf("%s.%.64s is not supported.", kind, member))
		}
		if err != nil {
			return f, err
		}
	}
	if _, err = r.Token(); err != nil {
		return f, err
	}
	if token, err = r.Token(); err != nil || token != json.Delim('}') {
		return f, orRefuse(err, one)
	}
	if f.op == "" || f.op == "OPERATOR_UNSPECIFIED" {
		return f, jsonwire.Refusal(kind + ".op is required.")
	}
	if kind == "compositeFilter" {
		if len(f.parts) == 0 {
			return f, jsonwire.Refusal("compositeFilter.filters must have at least one filter.")
		}
		return f, nil
	}
	if *left--; *left < 0 {
		return f, jsonwire.Refusal(fmt.Sprintf("A query can have at most %d filters.", maxParts))
	}
	return f, f.settle(kind)
}

// fieldPath reads a FieldReference.
func (r reader) fieldPath() (string, error) {
	path, wrong := "", jsonwire.Refusal(`The field of a filter must be an object such as {"fieldPath": "a"}.`)
	for i := range 4 {
		token, err := r.Token()
		if err != nil {
			return "", err
		}
		if i == 2 {
			path, _ = token.(string)
		} else if token != []json.Token{json.Delim('{'), "fieldPath", nil, json.Delim('}')}[i] {
			return "", wrong
		}
	}
	return path, nil
}

// settle checks a filter on a field and prepares its operand.
func (f *filter) settle(kind string) (err error) {
	if f.path != nameField {
		if f.names, err = parseField(f.path); err != nil {
			return err
		}
		f.path = formatField(f.names)
	}
	if kind == "unaryFilter" {
		f.operand = value{kind: null}
		if strings.HasSuffix(f.op, "NAN") {
			f.operand = value{kind: double, f: math.NaN()}
		}
		if strings.HasPrefix(f.op, "IS_NOT") {
			f.op = "NOT_EQUAL"
		} else {
			f.op = "EQUAL"
		}
	}
	return nil
}

// order is one of the orders of the results, nil names for that of the names.
type order struct {
	names      []string
	path       string
	slot       int
	descending bool
}

// bound is a position in the order of the results: keys that begin with key
// are at it. before says whether the bound lies before or after them.
type bound struct {
	key    []byte
	before bool
}

// query is a checked query, a list or an aggregation.
type query struct {
	scope      scope
	where      *filter
	orders     []order // after complete they end with that of the names
	given      int     // how many of them the request has
	start, end *bound
	after      []byte // the key after which a page of a list begins
	offset     int
	limit      int  // negative for none
	missing    bool // whether to list documents that only have others below them

	alternatives [][]*filter // the disjunctive normal form of where

	looks   [][]string // the fields that filters, orders and aggregations look at
	slots   map[string]int
	present []int // the slots of the fields that a result must have
}

// slot returns the place of a field among those that the query looks at.
func (q *query) slot(names []string, path string) int {
	if q.slots == nil {
		q.slots = map[string]int{}
	}
	at, known := q.slots[path]
	if !known {
		at = len(q.looks)
		q.slots[path], q.looks = at, append(q.looks, names)
	}
	return at
}

func (q *query) plain() bool { return q.where == nil && len(q.orders) == 1 && !q.orders[0].descending }

// newQuery checks a StructuredQuery on the documents below a parent.
func (e *Engine) newQuery(database, above string, given *structuredQuery) (*query, error) {
	if given == nil {
		return nil, rest.Invalid("structuredQuery is required.")
	}
	q := &query{scope: scope{above: above, descendants: true}, where: given.Where, limit: -1, offset: int(given.Offset)}
	if len(given.From) > 1 {
		return nil, rest.Invalid("from must have one collection.")
	}
	if len(given.From) == 1 {
		from := given.From[0]
		if _, ok := parsePath(from.CollectionID); from.CollectionID != "" && (!ok || strings.Contains(from.CollectionID, "/")) {
			return nil, rest.Invalid("from.collectionId is not a valid ID of a collection.")
		}
		if from.CollectionID == "" && !from.AllDescendants {
			return nil, rest.Invalid("from must have a collectionId, or allDescendants for the documents of every collection.")
		}
		q.scope.collection, q.scope.descendants = from.CollectionID, from.AllDescendants
	}
	if given.Limit != nil {
		q.limit = int(*given.Limit)
	}
	if q.offset < 0 || given.Limit != nil && q.limit < 0 {
		return nil, rest.Invalid("offset and limit must not be negative.")
	}
	if len(given.OrderBy) > maxParts {
		return nil, rest.Invalid("A query can have at most %d filters and orders.", maxParts)
	}
	for _, by := range given.OrderBy {
		direction, err := rest.Enum(by.Direction, "orderBy.direction", []string{"DIRECTION_UNSPECIFIED", "ASCENDING", "DESCENDING"})
		if err != nil {
			return nil, err
		}
		o, err := newOrder(by.Field.FieldPath, direction == "DESCENDING")
		if err != nil {
			return nil, err
		}
		q.orders = append(q.orders, o)
	}
	if q.where != nil {
		if err := e.prepare(database, q, q.where); err != nil {
			return nil, err
		}
	}
	if err := q.complete(); err != nil {
		return nil, err
	}
	var err error
	if q.start, err = e.newBound(database, q, "startAt", given.StartAt); err != nil {
		return nil, err
	}
	q.end, err = e.newBound(database, q, "endAt", given.EndAt)
	return q, err
}

func newOrder(path string, descending bool) (order, error) {
	if path == nameField {
		return order{path: path, descending: descending}, nil
	}
	names, err := parseField(path)
	if err != nil {
		return order{}, rest.Invalid("orderBy: %s", err)
	}
	return order{names: names, path: formatField(names), descending: descending}, nil
}

// parseOrderBy reads the orders of a list, such as "priority desc, __name__ desc".
func parseOrderBy(given string) ([]order, error) {
	orders := []order{}
	if strings.TrimSpace(given) == "" {
		return orders, nil
	}
	quoted, from := false, 0
	for i := 0; i <= len(given); i++ {
		if i < len(given) {
			switch c := given[i]; {
			case c == '\\' && quoted:
				i++
				continue
			case c == '`':
				quoted = !quoted
				continue
			case c != ',' || quoted:
				continue
			}
		}
		part := strings.TrimSpace(given[from:min(i, len(given))])
		from = i + 1
		descending := false
		if cut := strings.LastIndexByte(part, ' '); cut > 0 && !strings.HasSuffix(part, "`") {
			switch direction := part[cut+1:]; {
			case strings.EqualFold(direction, "desc"):
				descending = true
			case !strings.EqualFold(direction, "asc"):
				return nil, rest.Invalid(`orderBy must be a list such as "priority desc, __name__ desc".`)
			}
			part = strings.TrimSpace(part[:cut])
		}
		o, err := newOrder(part, descending)
		if err != nil {
			return nil, err
		}
		if orders = append(orders, o); len(orders) > maxParts {
			return nil, rest.Invalid("orderBy can have at most %d orders.", maxParts)
		}
	}
	if quoted {
		return nil, rest.Invalid("orderBy has a field path without its closing backtick.")
	}
	return orders, nil
}

// ranges are the operators for which the results are in the order of the field.
var ranges = map[string]bool{"LESS_THAN": true, "LESS_THAN_OR_EQUAL": true, "GREATER_THAN": true, "GREATER_THAN_OR_EQUAL": true, "NOT_EQUAL": true, "NOT_IN": true}

// prepare works out the keys of the operands in a tree of filters.
func (e *Engine) prepare(database string, q *query, f *filter) error {
	if f.parts != nil {
		for i := range f.parts {
			if err := e.prepare(database, q, &f.parts[i]); err != nil {
				return err
			}
		}
		return nil
	}
	if f.operand.kind == 0 {
		return rest.Invalid("fieldFilter.value is required.")
	}
	if f.operand.kind == edge && f.names != nil {
		return rest.Invalid("%s", edgeOnlyForNames)
	}
	operands := []value{f.operand}
	many := f.op == "IN" || f.op == "NOT_IN" || f.op == "ARRAY_CONTAINS_ANY"
	if many {
		if operands = f.operand.list; f.operand.kind != array || len(operands) == 0 {
			return rest.Invalid("The value of %s must be an array that is not empty.", f.op)
		}
		if f.op == "NOT_IN" && len(operands) > maxNotIn {
			return rest.Invalid("NOT_IN takes at most %d values.", maxNotIn)
		}
	}
	if f.names == nil && strings.HasPrefix(f.op, "ARRAY") {
		return rest.Invalid("%s cannot be used with %s.", f.op, nameField)
	}
	if ranges[f.op] && !strings.HasPrefix(f.op, "NOT") && (f.operand.kind == null || f.operand.kind == double && math.IsNaN(f.operand.f)) {
		return rest.Invalid("%s does not take null or NaN.", f.op)
	}
	if f.names != nil {
		f.slot = q.slot(f.names, f.path)
	}
	f.keys = map[string]bool{}
	for _, operand := range operands {
		if f.key = operand.key(true); f.names == nil {
			var err error
			if f.key, err = e.nameOperand(database, operand); err != nil {
				return err
			}
		}
		f.keys[string(f.key)] = true
	}
	return nil
}

const edgeOnlyForNames = "The ID __id-9223372036854775808__ can be compared only with " + nameField + "."

// nameOperand is the key of a value that is compared with the name of a document.
func (e *Engine) nameOperand(database string, operand value) ([]byte, error) {
	if operand.kind == edge {
		collection, end := strings.CutSuffix(operand.s, separator)
		path, err := e.pathOf(database, "A value for "+nameField, collection+"/a")
		return edgeKey(above(path), end), err
	}
	if operand.kind != reference {
		return nil, rest.Invalid("%s can be compared only with a referenceValue.", nameField)
	}
	path, err := e.pathOf(database, "A value for "+nameField, operand.s)
	return nameKey(path), err
}

// disjunctions counts the parts of the disjunctive normal form of a filter, up
// to one more than are allowed.
func (f *filter) disjunctions() int {
	n := 1
	switch f.op {
	case "IN", "ARRAY_CONTAINS_ANY":
		n = len(f.keys)
	case "AND":
		for i := range f.parts {
			n = min(n*f.parts[i].disjunctions(), maxDisjunctions+1)
		}
	case "OR":
		n = 0
		for i := range f.parts {
			n = min(n+f.parts[i].disjunctions(), maxDisjunctions+1)
		}
	}
	return min(n, maxDisjunctions+1)
}

// alternatives is the disjunctive normal form of a filter whose number of
// disjunctions is known to be small. Each part is a list of filters on fields.
func (f *filter) alternatives() [][]*filter {
	switch f.op {
	case "OR":
		all := [][]*filter{}
		for i := range f.parts {
			all = append(all, f.parts[i].alternatives()...)
		}
		return all
	case "AND":
		all := [][]*filter{{}}
		for i := range f.parts {
			longer := [][]*filter{}
			for _, before := range all {
				for _, more := range f.parts[i].alternatives() {
					longer = append(longer, slices.Concat(before, more))
				}
			}
			all = longer
		}
		return all
	}
	return [][]*filter{{f}}
}

// each calls visit for a filter and all inside it.
func (f *filter) each(visit func(*filter)) {
	visit(f)
	for i := range f.parts {
		f.parts[i].each(visit)
	}
}

// complete checks the filters and the orders together and adds the orders that
// Firestore implies: those of the fields with a range, then that of the names.
func (q *query) complete() error {
	q.given = len(q.orders)
	parts := q.given
	if q.scope.above != "" {
		parts++
	}
	fields, names, equalName, nots, notIn, either := map[string][]string{}, false, false, 0, false, false
	if q.where != nil {
		if q.where.disjunctions() > maxDisjunctions {
			return rest.Invalid("A query can have at most %d disjunctions in its disjunctive normal form. IN and ARRAY_CONTAINS_ANY count one for each value.", maxDisjunctions)
		}
		q.alternatives = q.where.alternatives()
		q.where.each(func(f *filter) {
			either = either || f.op == "OR" || f.op == "IN" || f.op == "ARRAY_CONTAINS_ANY"
			notIn = notIn || f.op == "NOT_IN"
			if strings.HasPrefix(f.op, "NOT") {
				nots++
			}
			switch {
			case f.parts != nil:
			case f.names != nil && ranges[f.op]:
				fields[f.path] = f.names
			case f.names == nil:
				names, equalName = names || ranges[f.op], equalName || !ranges[f.op]
			}
		})
	}
	for _, all := range q.alternatives {
		parts += len(all)
		contains := 0
		for _, f := range all {
			if strings.HasPrefix(f.op, "ARRAY") {
				contains++
			}
		}
		if contains > 1 {
			return rest.Invalid("A query can have at most one ARRAY_CONTAINS or ARRAY_CONTAINS_ANY filter in each disjunction.")
		}
	}
	switch {
	case notIn && either:
		return rest.Invalid("NOT_IN cannot be used with OR, IN or ARRAY_CONTAINS_ANY.")
	case nots > 1:
		return rest.Invalid("A query can have at most one of NOT_EQUAL, NOT_IN, IS_NOT_NULL and IS_NOT_NAN.")
	case len(fields) > maxRanges:
		return rest.Invalid("A query can have ranges and inequalities on at most %d fields.", maxRanges)
	case len(fields) > 0 && equalName && !names:
		return rest.Invalid("A query with a range or an inequality on a field cannot have only an equality on %s.", nameField)
	}
	if parts > maxParts {
		return rest.Invalid("A query can have at most %d filters and orders, counted in its disjunctive normal form and with one for a parent document.", maxParts)
	}
	last, seen := order{path: nameField}, map[string]bool{}
	for i := range q.orders {
		if last = q.orders[i]; seen[last.path] || last.names == nil && i < len(q.orders)-1 {
			return rest.Invalid("orderBy must have each field once, and %s only as the last one.", nameField)
		}
		seen[last.path] = true
	}
	if !seen[nameField] {
		for _, path := range slices.Sorted(maps.Keys(fields)) {
			if !seen[path] {
				q.orders = append(q.orders, order{names: fields[path], path: path, descending: last.descending})
			}
		}
		q.orders = append(q.orders, order{path: nameField, descending: last.descending})
	} else {
		for path := range fields {
			if !seen[path] {
				return rest.Invalid("orderBy must have the field %.64s, which has a range or an inequality, before %s.", path, nameField)
			}
		}
	}
	for i := range q.orders {
		if o := &q.orders[i]; o.names != nil {
			o.slot = q.slot(o.names, o.path)
			q.present = append(q.present, o.slot)
		}
	}
	if q.scope.collection == "" && len(q.looks) > 0 {
		return rest.Invalid("A query on the documents of every collection can filter and order only by %s.", nameField)
	}
	return nil
}

// newBound turns a cursor into the beginning of the keys at its position.
func (e *Engine) newBound(database string, q *query, member string, given *cursor) (*bound, error) {
	if given == nil {
		return nil, nil
	}
	if len(given.Values) == 0 || len(given.Values) > q.given {
		return nil, rest.Invalid("%s must have at least one value and at most as many as orderBy has fields.", member)
	}
	b := &bound{before: given.Before}
	for i, v := range given.Values {
		o := q.orders[i]
		if o.names != nil && v.kind == edge {
			return nil, rest.Invalid("%s: %s", member, edgeOnlyForNames)
		}
		key := v.key(true)
		if o.names == nil {
			var err error
			if key, err = e.nameOperand(database, v.value); err != nil {
				return nil, err
			}
		}
		b.key = o.append(b.key, key)
	}
	return b, nil
}

// append adds the key of one value to that of a position.
func (o order) append(out, key []byte) []byte {
	from := len(out)
	if out = append(out, key...); o.descending {
		for i := from; i < len(out); i++ {
			out[i] = ^out[i]
		}
	}
	return out
}
