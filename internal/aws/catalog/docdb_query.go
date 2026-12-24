package catalog

import (
	"cmp"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	docdbPattern        = 1000 // characters of a regular expression
	docdbPatternProgram = 5000 // instructions of its compiled program
	docdbPatternWork    = 1 << 17
	docdbConditionWork  = 50
	docdbIDs            = 1000 // values of _id that are looked up by key
)

// docdbQuery is a filter.
type docdbQuery struct {
	// ids has the keys of every _id that can match, when the filter names them.
	ids   [][]byte
	tests []docdbTest
}

type docdbTest func(w *docdbWork, d bsonD) bool

var docdbEverything = &docdbQuery{}

func (q *docdbQuery) match(w *docdbWork, d bsonD) bool {
	return !slices.ContainsFunc(q.tests, func(test docdbTest) bool { return !w.spend(1) || !test(w, d) })
}

// docdbValues offers each the values that a condition looks at, until one
// satisfies it. exact leaves an array at the end of a path in one piece.
type docdbValues func(exact bool, each func(any) bool) bool

type docdbCondition func(w *docdbWork, values docdbValues) bool

func docdbAll(conditions []docdbCondition) docdbCondition {
	return func(w *docdbWork, values docdbValues) bool {
		return !slices.ContainsFunc(conditions, func(c docdbCondition) bool { return !w.spend(1) || !c(w, values) })
	}
}

func docdbNot(c docdbCondition) docdbCondition {
	return func(w *docdbWork, values docdbValues) bool { return !c(w, values) }
}

// walk offers each the values at a path, as MongoDB looks for them: through
// the documents in arrays, and with numbers as positions in arrays.
func (w *docdbWork) walk(d bsonD, path []string, exact bool, each func(any) bool) bool {
	if !w.spend(len(d) + 1) {
		return false
	}
	value := d.get(path[0])
	list, isList := value.([]any)
	switch sub, isDocument := value.(bsonD); {
	case len(path) == 1 && isList && !exact:
		return slices.ContainsFunc(list, func(item any) bool { return w.spend(1) && each(item) }) || each(value)
	case len(path) == 1:
		return each(value)
	case isDocument:
		return w.walk(sub, path[1:], exact, each)
	case isList:
		return w.through(list, path[1:], exact, each)
	}
	return each(bsonNone{})
}

func (w *docdbWork) through(list []any, path []string, exact bool, each func(any) bool) bool {
	at := bsonPosition(path[0])
	for i, item := range list {
		if !w.spend(1) {
			return false
		}
		sub, isDocument := item.(bsonD)
		if isDocument && w.walk(sub, path, exact, each) {
			return true
		}
		if i != at {
			continue
		}
		nested, isList := item.([]any)
		switch {
		case len(path) == 1:
			if each(item) {
				return true
			}
		case isDocument && w.walk(sub, path[1:], exact, each), isList && w.through(nested, path[1:], exact, each):
			return true
		}
	}
	return false
}

// bsonPosition reads a part of a path as a position in an array, or returns -1.
func bsonPosition(part string) int {
	if n, err := strconv.Atoi(part); err == nil && n >= 0 && strconv.Itoa(n) == part {
		return n
	}
	return -1
}

// docdbQueryOf compiles a filter. w pays for that too, because a filter can be
// as large as a message.
func docdbQueryOf(w *docdbWork, filter bsonD) (*docdbQuery, error) {
	q := &docdbQuery{}
	for _, e := range filter {
		if !w.spend(docdbConditionWork) {
			return nil, errDocDBWork
		}
		if e.name == "$comment" {
			continue
		}
		if strings.HasPrefix(e.name, "$") {
			test, err := docdbLogic(w, e)
			if err != nil {
				return nil, err
			}
			q.tests = append(q.tests, test)
			continue
		}
		condition, err := docdbConditionOf(w, e.value)
		if err != nil {
			return nil, err
		}
		path := strings.Split(e.name, ".")
		q.tests = append(q.tests, func(w *docdbWork, d bsonD) bool {
			return condition(w, func(exact bool, each func(any) bool) bool { return w.walk(d, path, exact, each) })
		})
		if ids, only := docdbIDsOf(e.value); only && e.name == "_id" {
			q.ids = [][]byte{}
			for _, id := range ids {
				q.ids = append(q.ids, bsonKey(nil, id))
			}
		}
	}
	return q, nil
}

// docdbIDsOf returns the values that a condition on _id allows, if it lists them.
func docdbIDsOf(value any) ([]any, bool) {
	ids := []any{value}
	if operators, ok := docdbOperators(value); ok {
		switch {
		case len(operators) == 1 && operators[0].name == "$eq":
			return []any{operators[0].value}, true
		case len(operators) == 1 && operators[0].name == "$in":
			ids = operators[0].value.([]any)
		default:
			return nil, false
		}
	}
	return ids, len(ids) <= docdbIDs && !slices.ContainsFunc(ids, func(id any) bool { _, pattern := id.(bsonRegex); return pattern })
}

func docdbLogic(w *docdbWork, e bsonE) (docdbTest, error) {
	if e.name != "$and" && e.name != "$or" && e.name != "$nor" {
		return nil, docdbFail(docdbUnsupported, "Feature not supported: the query operator '%.128s'", e.name)
	}
	list, _ := e.value.([]any)
	if len(list) == 0 {
		return nil, docdbFail(docdbBadValue, "%s must be a nonempty array", e.name)
	}
	var queries []*docdbQuery
	for _, item := range list {
		filter, ok := item.(bsonD)
		if !ok {
			return nil, docdbFail(docdbBadValue, "%s needs an array of documents", e.name)
		}
		query, err := docdbQueryOf(w, filter)
		if err != nil {
			return nil, err
		}
		queries = append(queries, query)
	}
	every := e.name == "$and"
	return func(w *docdbWork, d bsonD) bool {
		found := slices.ContainsFunc(queries, func(q *docdbQuery) bool { return q.match(w, d) != every })
		return found == (e.name == "$or")
	}, nil
}

// docdbOperators returns a value that is a document of operators.
func docdbOperators(value any) (bsonD, bool) {
	d, _ := value.(bsonD)
	return d, strings.HasPrefix(d.first(), "$")
}

// docdbConditionOf reads what a filter asks of one path.
func docdbConditionOf(w *docdbWork, value any) (docdbCondition, error) {
	operators, ok := docdbOperators(value)
	if !ok {
		if pattern, ok := value.(bsonRegex); ok {
			return docdbMatches(w, pattern)
		}
		return docdbCompared("$eq", value), nil
	}
	var conditions []docdbCondition
	for _, e := range operators {
		if !w.spend(docdbConditionWork) {
			return nil, errDocDBWork
		}
		condition, err := docdbOperator(w, e, operators)
		if err != nil {
			return nil, err
		}
		if condition != nil {
			conditions = append(conditions, condition)
		}
	}
	return docdbAll(conditions), nil
}

func docdbOperator(w *docdbWork, e bsonE, beside bsonD) (docdbCondition, error) {
	_, pattern := e.value.(bsonRegex)
	list, isList := e.value.([]any)
	number, isWhole := bsonWhole(e.value)
	switch e.name {
	case "$eq":
		return docdbCompared(e.name, e.value), nil
	case "$gt", "$gte", "$lt", "$lte", "$ne":
		if pattern {
			return nil, docdbFail(docdbBadValue, "Can't have RegEx as arg to %s.", e.name)
		}
		if e.name == "$ne" {
			return docdbNot(docdbCompared("$eq", e.value)), nil
		}
		return docdbCompared(e.name, e.value), nil
	case "$in", "$nin", "$all":
		if !isList {
			return nil, docdbFail(docdbBadValue, "%s needs an array", e.name)
		}
		return docdbListed(w, e.name, list)
	case "$exists":
		wanted := e.value != nil && e.value != false && (!isWhole || number != 0)
		present := docdbCondition(func(_ *docdbWork, values docdbValues) bool {
			return values(true, func(v any) bool { return v != any(bsonNone{}) })
		})
		if !wanted {
			return docdbNot(present), nil
		}
		return present, nil
	case "$type":
		return docdbTyped(e.value)
	case "$size":
		if !isWhole || number < 0 {
			return nil, docdbFail(docdbBadValue, "$size must be a whole number that is not negative")
		}
		return func(_ *docdbWork, values docdbValues) bool {
			return values(true, func(v any) bool { held, ok := v.([]any); return ok && int64(len(held)) == number })
		}, nil
	case "$elemMatch":
		return docdbElement(w, e.value)
	case "$not":
		operators, ok := docdbOperators(e.value)
		if !pattern && (!ok || operators.index("$regex") >= 0) {
			return nil, docdbFail(docdbBadValue, "$not needs a regex or a document of operators other than $regex")
		}
		condition, err := docdbConditionOf(w, e.value)
		if err != nil {
			return nil, err
		}
		return docdbNot(condition), nil
	case "$mod":
		if len(list) != 2 {
			return nil, docdbFail(docdbBadValue, "malformed mod, needs to be an array of two numbers")
		}
		divisor, first := docdbTruncated(list[0])
		remainder, second := docdbTruncated(list[1])
		if !first || !second || divisor == 0 {
			return nil, docdbFail(docdbBadValue, "malformed mod, needs numbers and a divisor other than 0")
		}
		return func(_ *docdbWork, values docdbValues) bool {
			return values(false, func(v any) bool { n, ok := docdbTruncated(v); return ok && n%divisor == remainder })
		}, nil
	case "$regex":
		value, ok := e.value.(bsonRegex)
		if text, isText := e.value.(string); isText {
			value, ok = bsonRegex{pattern: text}, true
		}
		if options := beside.get("$options"); options != any(bsonNone{}) && ok {
			value.options, ok = options.(string)
		}
		if !ok {
			return nil, docdbFail(docdbBadValue, "$regex and $options have to be strings")
		}
		return docdbMatches(w, value)
	case "$options":
		if beside.index("$regex") < 0 {
			return nil, docdbFail(docdbBadValue, "$options needs a $regex")
		}
		return nil, nil
	}
	return nil, docdbFail(docdbUnsupported, "Feature not supported: the query operator '%.128s'", e.name)
}

// docdbCompared compares values of one type, except that a missing field is
// like null and that every value is between MinKey and MaxKey.
func docdbCompared(operator string, wanted any) docdbCondition {
	cost := 1 + len(bsonKey(nil, wanted))/8
	_, order := bsonKind(wanted)
	least, most := wanted == any(bsonMin{}), wanted == any(bsonMax{})
	nan := bsonNaN(wanted)
	equal := operator == "$eq" || operator == "$gte" || operator == "$lte"
	return func(w *docdbWork, values docdbValues) bool {
		return values(false, func(v any) bool {
			if v == any(bsonNone{}) {
				v = nil
			}
			if _, held := bsonKind(v); held != order {
				return least && operator[1] == 'g' || most && operator[1] == 'l'
			}
			if !w.spend(cost) {
				return false
			}
			result := bsonCompare(v, wanted)
			if result == 0 {
				return equal
			}
			return !nan && !bsonNaN(v) && (result > 0 && operator[1] == 'g' || result < 0 && operator[1] == 'l')
		})
	}
}

func bsonNaN(v any) bool {
	f, ok := v.(float64)
	if d, decimal := v.(bsonDecimal); decimal {
		f, ok = d.number().special, true
	}
	return ok && math.IsNaN(f)
}

func docdbListed(w *docdbWork, operator string, list []any) (docdbCondition, error) {
	keys, patterns := map[string]bool{}, []docdbCondition(nil)
	var all []docdbCondition
	for _, item := range list {
		if !w.spend(docdbConditionWork) {
			return nil, errDocDBWork
		}
		if _, ok := docdbOperators(item); ok {
			return nil, docdbFail(docdbUnsupported, "Feature not supported: an operator inside %s", operator)
		}
		condition, err := docdbConditionOf(w, item)
		if err != nil {
			return nil, err
		}
		if _, pattern := item.(bsonRegex); pattern {
			patterns = append(patterns, condition)
		}
		keys[string(bsonKey(nil, item))] = true
		all = append(all, condition)
	}
	if operator == "$all" {
		if len(all) == 0 {
			return func(*docdbWork, docdbValues) bool { return false }, nil
		}
		return docdbAll(all), nil
	}
	in := docdbCondition(func(w *docdbWork, values docdbValues) bool {
		return values(false, func(v any) bool {
			if v == any(bsonNone{}) {
				v = nil
			}
			key := bsonKey(nil, v)
			return w.spend(len(key)) && keys[string(key)]
		}) || slices.ContainsFunc(patterns, func(c docdbCondition) bool { return c(w, values) })
	})
	if operator == "$nin" {
		return docdbNot(in), nil
	}
	return in, nil
}

func docdbTyped(value any) (docdbCondition, error) {
	list, ok := value.([]any)
	if !ok {
		list = []any{value}
	}
	if len(list) == 0 {
		return nil, docdbFail(9, "$type must match at least one type")
	}
	kinds := map[int]bool{}
	for _, item := range list {
		if item == any("number") {
			kinds[1], kinds[16], kinds[18], kinds[19] = true, true, true, true
			continue
		}
		number, whole := bsonWhole(item)
		known := false
		for name, kind := range bsonTypes {
			if item == any(name) || whole && number == int64(kind) {
				kinds[kind], known = true, true
			}
		}
		if !known {
			return nil, docdbFail(docdbBadValue, "Unknown type in $type")
		}
	}
	return func(_ *docdbWork, values docdbValues) bool {
		return values(false, func(v any) bool { kind, _ := bsonKind(v); return kinds[kind] })
	}, nil
}

func docdbTruncated(v any) (int64, bool) {
	if f, ok := v.(float64); ok {
		v = math.Trunc(f)
	}
	return bsonWhole(v)
}

// docdbElement is $elemMatch: one element of the array satisfies everything.
func docdbElement(w *docdbWork, value any) (docdbCondition, error) {
	d, ok := value.(bsonD)
	if !ok {
		return nil, docdbFail(docdbBadValue, "$elemMatch needs an Object")
	}
	var each func(w *docdbWork, item any) bool
	if operators, ok := docdbOperators(d); ok && !slices.Contains([]string{"$and", "$or", "$nor"}, operators.first()) {
		condition, err := docdbConditionOf(w, d)
		if err != nil {
			return nil, err
		}
		each = func(w *docdbWork, item any) bool {
			return condition(w, func(_ bool, each func(any) bool) bool { return each(item) })
		}
	} else {
		query, err := docdbQueryOf(w, d)
		if err != nil {
			return nil, err
		}
		each = func(w *docdbWork, item any) bool { d, ok := item.(bsonD); return ok && query.match(w, d) }
	}
	return func(w *docdbWork, values docdbValues) bool {
		return values(true, func(v any) bool {
			list, _ := v.([]any)
			return slices.ContainsFunc(list, func(item any) bool { return w.spend(1) && each(w, item) })
		})
	}, nil
}

// docdbMatches compiles a regular expression with RE2, whose time grows only
// with the length of the text.
func docdbMatches(w *docdbWork, wanted bsonRegex) (docdbCondition, error) {
	flags := ""
	for _, option := range wanted.options {
		if !strings.ContainsRune("ims", option) {
			return nil, docdbFail(docdbUnsupported, "Feature not supported: a regular expression option other than i, m and s")
		}
		flags += string(option)
	}
	text := wanted.pattern
	if flags != "" {
		text = "(?" + flags + ")" + text
	}
	if !w.spend(docdbPatternWork) {
		return nil, errDocDBWork
	}
	if len(text) > docdbPattern {
		return nil, docdbFail(docdbBadValue, "The simulator reads regular expressions of at most %d characters.", docdbPattern)
	}
	cost, err := acPatternCost(text)
	if err != nil || cost > docdbPatternProgram {
		return nil, docdbFail(docdbBadValue, "The simulator reads regular expressions with RE2, which refuses this one or makes it too large.")
	}
	compiled, err := regexp.Compile(text)
	if err != nil {
		return nil, err
	}
	return func(w *docdbWork, values docdbValues) bool {
		return values(false, func(v any) bool {
			text, ok := v.(string)
			return ok && w.spend((len(text)+1)*(1+cost)) && compiled.MatchString(text) || v == any(wanted)
		})
	}, nil
}

// docdbTuples returns the keys of an index with these paths, as MongoDB makes
// them: one for every element of an array, or one when there is no array.
func docdbTuples(w *docdbWork, d bsonD, paths [][]string) ([][]any, error) {
	start := docdbTuple{make([]any, len(paths)), make([]int, len(paths))}
	for i := range paths {
		start.values[i] = d
	}
	return start.expand(w, paths, nil)
}

// docdbTuple holds a value for every path, and how many parts of the path led
// to it. docdbTupleDone marks a value that is final.
type docdbTuple struct {
	values []any
	parts  []int
}

const docdbTupleDone = -1

func (t docdbTuple) expand(w *docdbWork, paths [][]string, out [][]any) ([][]any, error) {
	if !w.spend(docdbPutWork * len(paths)) {
		return nil, errDocDBWork
	}
	array := -1 // the first path that ends or goes on in an array
	var through []int
	for i, path := range paths {
		for t.parts[i] != docdbTupleDone {
			list, isList := t.values[i].([]any)
			d, isDocument := t.values[i].(bsonD)
			at := -1
			if t.parts[i] < len(path) {
				at = bsonPosition(path[t.parts[i]])
			}
			switch {
			case isList && at >= 0 && at < len(list):
				t.values[i] = list[at]
				t.parts[i]++
				continue
			case isList:
				if array >= 0 && !slices.Equal(path[:t.parts[i]], paths[array][:t.parts[array]]) {
					return nil, docdbFail(docdbParallelArrays, "cannot index parallel arrays [%.128s] [%.128s]", path[t.parts[i]-1], paths[array][t.parts[array]-1])
				}
				if through = append(through, i); array < 0 {
					array = i
				}
			case t.parts[i] == len(path):
				t.parts[i] = docdbTupleDone
			case isDocument:
				w.spend(len(d))
				t.values[i] = d.get(path[t.parts[i]])
				t.parts[i]++
				continue
			default:
				t.values[i], t.parts[i] = bsonNone{}, docdbTupleDone
			}
			break
		}
	}
	if array < 0 {
		return append(out, t.values), nil
	}
	list := t.values[array].([]any)
	if len(list) == 0 {
		list = []any{bsonEmpty{}}
	}
	for _, item := range list {
		next := docdbTuple{slices.Clone(t.values), slices.Clone(t.parts)}
		_, isDocument := item.(bsonD)
		for _, i := range through {
			switch {
			case t.parts[i] == len(paths[i]):
				next.values[i], next.parts[i] = item, docdbTupleDone
			case isDocument:
				next.values[i] = item
			default:
				next.values[i], next.parts[i] = bsonNone{}, docdbTupleDone
			}
		}
		var err error
		if out, err = next.expand(w, paths, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type docdbSort struct {
	paths [][]string
	signs []int
}

// docdbSortOf returns nil for no order.
func docdbSortOf(d bsonD) (*docdbSort, error) {
	if len(d) == 0 {
		return nil, nil
	}
	if len(d) > docdbIndexFields {
		return nil, docdbFail(docdbBadValue, "The simulator sorts by at most %d fields.", docdbIndexFields)
	}
	s := &docdbSort{}
	for _, e := range d {
		if _, computed := e.value.(bsonD); computed || strings.HasPrefix(e.name, "$") {
			return nil, docdbFail(docdbUnsupported, "Feature not supported: sort by '%.128s' with an operator", e.name)
		}
		sign, ok := bsonWhole(e.value)
		if !ok || sign != 1 && sign != -1 {
			return nil, docdbFail(15975, "$sort key ordering must be 1 (for ascending) or -1 (for descending)")
		}
		path := strings.Split(e.name, ".")
		switch {
		case e.name == "":
			return nil, docdbFail(40352, "FieldPath cannot be constructed with empty string")
		case path[len(path)-1] == "":
			return nil, docdbFail(40353, "FieldPath must not end with a '.'.")
		case slices.Contains(path, ""):
			return nil, docdbFail(15998, "FieldPath field names may not be empty strings.")
		}
		s.paths, s.signs = append(s.paths, path), append(s.signs, int(sign))
	}
	return s, nil
}

func (s *docdbSort) compare(a, b []any) int {
	for i, sign := range s.signs {
		if order := bsonCompare(a[i], b[i]); order != 0 {
			return order * sign
		}
	}
	return 0
}

// key returns what a document is sorted by: of an array, the element that
// comes first.
func (s *docdbSort) key(w *docdbWork, d bsonD) ([]any, error) {
	tuples, err := docdbTuples(w, d, s.paths)
	if err != nil {
		return nil, err
	}
	for _, tuple := range tuples {
		for i := range tuple {
			if tuple[i] == any(bsonNone{}) {
				tuple[i] = nil
			}
		}
		// Every element of an array is compared, with all that is beside it.
		if len(tuples) > 1 && !w.weigh(tuple) {
			return nil, errDocDBWork
		}
	}
	return slices.MinFunc(tuples, s.compare), nil
}

type docdbSorted[T any] struct {
	key   []any
	size  int // of the key, encoded
	value T
}

// docdbInOrder sorts; what compares equal keeps its order.
func docdbInOrder[T any](w *docdbWork, s *docdbSort, items []docdbSorted[T]) ([]T, error) {
	for i := range items {
		items[i].size = 1 + len(bsonKey(nil, items[i].key))
		if !w.spend(items[i].size) {
			return nil, errDocDBWork
		}
	}
	slices.SortStableFunc(items, func(a, b docdbSorted[T]) int {
		if !w.spend(min(a.size, b.size)) {
			return 0
		}
		return s.compare(a.key, b.key)
	})
	if w.left < 0 {
		return nil, errDocDBWork
	}
	values := make([]T, len(items))
	for i, item := range items {
		values[i] = item.value
	}
	return values, nil
}

// docdbShape is a projection: a tree of the paths that it names.
type docdbShape struct {
	include  bool
	computes bool // a field in the tree has an expression
	fields   []docdbShapeField
}

type docdbShapeField struct {
	name  string
	below *docdbShape
	value docdbExpression // of $project
}

// docdbProjectionOf returns nil for a projection that shows everything. Only
// an aggregation can compute fields.
func docdbProjectionOf(w *docdbWork, d bsonD, compute bool) (*docdbShape, error) {
	if len(d) == 0 {
		return nil, nil
	}
	root := &docdbShape{}
	kinds := map[bool]bool{}
	id := bsonE{"_id", nil}
	var add func(prefix []string, d bsonD) error
	add = func(prefix []string, d bsonD) error {
		for _, e := range d {
			path := slices.Concat(prefix, strings.Split(e.name, "."))
			for _, part := range path {
				if part == "" || part[0] == '$' {
					return docdbFail(docdbNoOperator, "Feature not supported: the projection path '%.128s'", e.name)
				}
			}
			if len(path) > docdbMaxDepth {
				return docdbFail(docdbOverflow, "A document is nested more than %d levels deep.", docdbMaxDepth)
			}
			shown, isFlag := e.value.(bool)
			if number, _ := bsonKind(e.value); !isFlag && slices.Contains([]int{1, 16, 18, 19}, number) {
				shown, isFlag = bsonCompare(e.value, int32(0)) != 0, true
			}
			var value docdbExpression
			sub, isDocument := e.value.(bsonD)
			_, isOperator := docdbOperators(e.value)
			switch {
			case isFlag && len(path) == 1 && path[0] == "_id":
				id.value = shown
				continue
			case isFlag:
				kinds[shown] = true
			case isDocument && !isOperator && len(sub) > 0:
				if err := add(path, sub); err != nil {
					return err
				}
				continue
			case !compute:
				return docdbFail(docdbNoOperator, "Feature not supported: the projection of '%.128s' with a value other than 0 and 1", e.name)
			default:
				var err error
				if value, err = docdbExpressionOf(w, e.value); err != nil {
					return err
				}
				kinds[true] = true
			}
			if err := root.add(w, path, value); err != nil {
				return err
			}
		}
		return nil
	}
	if err := add(nil, d); err != nil {
		return nil, err
	}
	if len(kinds) == 2 {
		return nil, docdbFail(31254, "A projection cannot both include and exclude fields other than _id.")
	}
	root.include = kinds[true] || len(kinds) == 0 && id.value == true
	if id.value == root.include || id.value == nil && root.include && !slices.ContainsFunc(root.fields, func(f docdbShapeField) bool { return f.name == "_id" }) {
		if err := root.add(w, []string{"_id"}, nil); err != nil {
			return nil, err
		}
	}
	root.mark(root.include)
	return root, nil
}

func (s *docdbShape) mark(include bool) {
	s.include = include
	for _, f := range s.fields {
		if f.below != nil {
			f.below.mark(include)
		}
		s.computes = s.computes || f.value != nil || f.below != nil && f.below.computes
	}
}

func (s *docdbShape) field(name string) int {
	return slices.IndexFunc(s.fields, func(f docdbShapeField) bool { return f.name == name })
}

func (s *docdbShape) add(w *docdbWork, path []string, value docdbExpression) error {
	if !w.spend(docdbConditionWork + len(s.fields)) {
		return errDocDBWork
	}
	i := s.field(path[0])
	switch {
	case i >= 0 && (len(path) == 1 || s.fields[i].below == nil):
		return docdbFail(31249, "Path collision at %.128s", path[0])
	case len(path) == 1:
		s.fields = append(s.fields, docdbShapeField{name: path[0], value: value})
		return nil
	case i < 0:
		i = len(s.fields)
		s.fields = append(s.fields, docdbShapeField{name: path[0], below: &docdbShape{}})
	}
	return s.fields[i].below.add(w, path[1:], value)
}

func (s *docdbShape) apply(w *docdbWork, d bsonD) bsonD {
	if s == nil {
		return d
	}
	return s.shape(w, d, d)
}

func (s *docdbShape) shape(w *docdbWork, root, d bsonD) bsonD {
	out := bsonD{}
	if !w.spend((len(d) + 1) * (len(s.fields) + 1)) {
		return out
	}
	for _, e := range d {
		i := s.field(e.name)
		switch {
		case i < 0:
			if !s.include {
				out = docdbPut(w, out, e)
			}
		case s.fields[i].below != nil:
			if e.value = s.fields[i].below.inside(w, root, e.value); e.value != any(bsonNone{}) {
				out = docdbPut(w, out, e)
			}
		case s.include && s.fields[i].value == nil:
			out = docdbPut(w, out, e)
		}
	}
	for _, f := range s.fields {
		value := any(bsonNone{})
		if f.value != nil {
			value = f.value(w, root)
		} else if f.below != nil && d.index(f.name) < 0 && f.below.computes {
			value = f.below.shape(w, root, nil)
		}
		if value != any(bsonNone{}) {
			out = docdbPut(w, out, bsonE{f.name, value})
		}
	}
	return out
}

// inside shapes the documents in a value. An inclusion drops other values.
func (s *docdbShape) inside(w *docdbWork, root bsonD, value any) any {
	switch v := value.(type) {
	case bsonD:
		return s.shape(w, root, v)
	case []any:
		out := []any{}
		for _, item := range v {
			if !w.spend(1) {
				break
			}
			if item = s.inside(w, root, item); item != any(bsonNone{}) {
				out = docdbPut(w, out, item)
			}
		}
		return out
	}
	switch {
	case s.computes:
		return s.shape(w, root, nil)
	case s.include:
		return bsonNone{}
	}
	return value
}

// docdbSeed takes the equality conditions of a filter as the first fields of
// the document that an upsert inserts. A replacement takes only the _id.
func docdbSeed(w *docdbWork, seed *bsonD, filter bsonD, replaces bool) error {
	for _, e := range filter {
		if list, _ := e.value.([]any); e.name == "$and" || e.name == "$or" && len(list) == 1 {
			for _, item := range list {
				if err := docdbSeed(w, seed, item.(bsonD), replaces); err != nil {
					return err
				}
			}
		}
		if strings.HasPrefix(e.name, "$") || replaces && !strings.HasPrefix(e.name+".", "_id.") {
			continue
		}
		for _, value := range docdbEqualities(e.value) {
			if _, pattern := value.(bsonRegex); pattern {
				continue
			}
			next, err := docdbEdit(w, *seed, strings.Split(e.name, "."), true, func(old any) (any, error) {
				if old != any(bsonNone{}) {
					return nil, docdbFail(docdbNoSeed, "cannot infer query fields to set, path '%.128s' is matched twice", e.name)
				}
				return value, nil
			})
			if err != nil {
				return err
			}
			if *seed = next.(bsonD); w.left < 0 {
				return errDocDBWork
			}
		}
	}
	return nil
}

// docdbEqualities returns the values that a condition wants a path to equal.
func docdbEqualities(condition any) []any {
	operators, ok := docdbOperators(condition)
	if !ok {
		return []any{condition}
	}
	var values []any
	for _, e := range operators {
		list, _ := e.value.([]any)
		switch {
		case e.name == "$eq":
			values = append(values, e.value)
		case e.name == "$all" || e.name == "$in" && len(list) == 1:
			values = append(values, list...)
		}
	}
	return values
}

// docdbOrder sorts paths as an update applies them: numbers by their value,
// before all other names by their characters. In an order that compared a
// number with another name in some other way, 9 < 10 < "1a" < 9 would go round.
func docdbOrder(a, b []string) int {
	return slices.CompareFunc(a, b, func(a, b string) int {
		switch first, second := bsonPosition(a), bsonPosition(b); {
		case first >= 0 && second >= 0:
			return cmp.Compare(first, second)
		case first >= 0:
			return -1
		case second >= 0:
			return 1
		}
		return strings.Compare(a, b)
	})
}
