package catalog

import (
	"math"
	"slices"
	"strings"
)

// docdbUpdateSpec is a replacement, or operators in the order of their paths.
type docdbUpdateSpec struct {
	replaces  bool
	document  bsonD
	operators []docdbUpdateOperator
}

type docdbUpdateOperator struct {
	name   string
	path   []string
	inside bool // changes only what is there
	change func(w *docdbWork, old any) (any, error)
}

const docdbPadding = 10_000 // how far past the end of an array an update can write

func docdbUpdateOf(w *docdbWork, value any) (*docdbUpdateSpec, error) {
	d, ok := value.(bsonD)
	if !ok {
		if _, pipeline := value.([]any); pipeline {
			return nil, docdbFail(docdbUnsupported, "Feature not supported: an update with an aggregation pipeline")
		}
		return nil, docdbFail(9, "An update needs a document.")
	}
	if !strings.HasPrefix(d.first(), "$") {
		return &docdbUpdateSpec{replaces: true, document: d}, docdbStorable(d)
	}
	u := &docdbUpdateSpec{}
	for _, operator := range d {
		make := docdbUpdates[operator.name]
		if make == nil {
			return nil, docdbFail(docdbUnsupported, "Feature not supported: the update operator '%.128s'", operator.name)
		}
		fields, ok := operator.value.(bsonD)
		if !ok {
			return nil, docdbFail(9, "Modifiers operate on fields but we found another type for '%s'.", operator.name)
		}
		for _, field := range fields {
			if !w.spend(docdbConditionWork) {
				return nil, errDocDBWork
			}
			path := strings.Split(field.name, ".")
			for _, part := range path {
				switch {
				case part == "":
					return nil, docdbFail(docdbEmptyName, "The update path '%.128s' contains an empty field name, which is not allowed.", field.name)
				case part == "$" || strings.HasPrefix(part, "$["):
					return nil, docdbFail(docdbUnsupported, "Feature not supported: the positional operator in '%.128s'", field.name)
				case part[0] == '$':
					return nil, docdbFail(docdbDollarName, "The dollar ($) prefixed field '%.128s' is not valid for storage.", part)
				}
			}
			if len(path) > docdbMaxDepth {
				return nil, docdbFail(docdbOverflow, "A document is nested more than %d levels deep.", docdbMaxDepth)
			}
			change, err := make(w, field.value)
			if err != nil {
				return nil, err
			}
			inside := operator.name == "$unset" || operator.name == "$pull" || operator.name == "$pop"
			u.operators = append(u.operators, docdbUpdateOperator{operator.name, path, inside, change})
		}
	}
	slices.SortStableFunc(u.operators, func(a, b docdbUpdateOperator) int { return docdbOrder(a.path, b.path) })
	for i := 1; i < len(u.operators); i++ {
		// A path comes right before the paths below it.
		if a, b := u.operators[i-1].path, u.operators[i].path; len(a) <= len(b) && slices.Equal(a, b[:len(a)]) {
			return nil, docdbFail(docdbConflict, "Updating the path '%.128s' would create a conflict at '%.128s'", strings.Join(b, "."), strings.Join(a, "."))
		}
	}
	return u, nil
}

// apply changes a document in place.
func (u *docdbUpdateSpec) apply(w *docdbWork, d bsonD, inserting bool) (bsonD, error) {
	if u.replaces {
		id := d.get("_id")
		if u.document.index("_id") >= 0 || id == any(bsonNone{}) {
			if inserting && id != any(bsonNone{}) && bsonCompare(id, u.document.get("_id")) != 0 {
				return nil, docdbFail(docdbImmutable, "The _id field cannot be changed from the one in the query.")
			}
			return slices.Clone(u.document), nil
		}
		return append(bsonD{{"_id", id}}, u.document...), nil
	}
	for _, operator := range u.operators {
		if operator.name == "$setOnInsert" && !inserting {
			continue
		}
		next, err := docdbEdit(w, d, operator.path, !operator.inside, func(old any) (any, error) { return operator.change(w, old) })
		if err != nil {
			return nil, err
		}
		if d = next.(bsonD); w.left < 0 {
			return nil, errDocDBWork
		}
	}
	return d, nil
}

// docdbEdit changes the value at a path and returns what holds it. change gets
// bsonNone for a missing field, and returns it to have none. create makes the
// documents on the way.
func docdbEdit(w *docdbWork, in any, path []string, create bool, change func(any) (any, error)) (any, error) {
	if len(path) == 0 {
		return change(in)
	}
	if in == any(bsonNone{}) && create {
		in = bsonD{}
	}
	switch v := in.(type) {
	case bsonD:
		w.spend(len(v))
		i, old := v.index(path[0]), v.get(path[0])
		next, err := docdbEdit(w, old, path[1:], create, change)
		switch {
		case err != nil:
			return nil, err
		case next == any(bsonNone{}) && i >= 0:
			return slices.Delete(v, i, i+1), nil
		case next == any(bsonNone{}):
			return v, nil
		case i < 0:
			return append(v, bsonE{path[0], next}), nil
		}
		v[i].value = next
		return v, nil
	case []any:
		at := bsonPosition(path[0])
		if at >= 0 && at < len(v) {
			next, err := docdbEdit(w, v[at], path[1:], create, change)
			if next == any(bsonNone{}) {
				next = nil // $unset keeps the places of the other elements
			}
			v[at] = next
			return v, err
		}
		if !create {
			return in, nil
		}
		if at > len(v)+docdbPadding {
			return nil, docdbFail(docdbBadValue, "The simulator adds at most %d elements to an array before the one that an update sets.", docdbPadding)
		}
		if at >= 0 {
			if !w.spend(docdbPutWork * (at - len(v))) {
				return nil, errDocDBWork
			}
			next, err := docdbEdit(w, bsonNone{}, path[1:], create, change)
			return append(append(v, make([]any, at-len(v))...), next), err
		}
	}
	if !create {
		return in, nil
	}
	return nil, docdbFail(docdbPathBlocked, "Cannot create field '%.128s' in an element that is not a document", path[0])
}

// docdbUpdates makes the change of an operator from its argument.
var docdbUpdates map[string]docdbUpdateMaker

type docdbUpdateMaker func(w *docdbWork, value any) (func(w *docdbWork, old any) (any, error), error)

func init() {
	type change = func(*docdbWork, any) (any, error)
	set := func(_ *docdbWork, value any) (change, error) {
		return func(*docdbWork, any) (any, error) { return value, nil }, nil
	}
	docdbUpdates = map[string]docdbUpdateMaker{
		"$set":         set,
		"$setOnInsert": set,
		"$unset": func(*docdbWork, any) (change, error) {
			return func(*docdbWork, any) (any, error) { return bsonNone{}, nil }, nil
		},
		"$inc":      func(_ *docdbWork, value any) (change, error) { return docdbCalculated(value, bsonAdd) },
		"$mul":      func(_ *docdbWork, value any) (change, error) { return docdbCalculated(value, bsonMultiply) },
		"$min":      func(_ *docdbWork, value any) (change, error) { return docdbBounded(value, -1), nil },
		"$max":      func(_ *docdbWork, value any) (change, error) { return docdbBounded(value, 1), nil },
		"$push":     func(_ *docdbWork, value any) (change, error) { return docdbAdded(value, false) },
		"$addToSet": func(_ *docdbWork, value any) (change, error) { return docdbAdded(value, true) },
		"$pop":      docdbPopped,
		"$pull":     docdbPulled,
	}
}

func docdbBounded(value any, sign int) func(*docdbWork, any) (any, error) {
	return func(_ *docdbWork, old any) (any, error) {
		if old != any(bsonNone{}) && bsonCompare(value, old)*sign <= 0 {
			return old, nil
		}
		return value, nil
	}
}

func docdbCalculated(value any, calculate func(a, b any) (any, bool)) (func(*docdbWork, any) (any, error), error) {
	zero, ok := calculate(int32(0), value)
	if !ok {
		return nil, docdbFail(docdbTypeMismatch, "Cannot increment or multiply with a value that is not a double or an integer. The simulator does not calculate with Decimal128.")
	}
	return func(_ *docdbWork, old any) (any, error) {
		if old == any(bsonNone{}) {
			return zero, nil
		}
		result, ok := calculate(old, value)
		if _, _, whole := bsonIntegers(old, value); !ok && whole {
			return nil, docdbFail(docdbBadValue, "The result does not fit into a 64-bit integer.")
		}
		if !ok {
			return nil, docdbFail(docdbTypeMismatch, "Cannot calculate with a field that is not a double or an integer.")
		}
		return result, nil
	}, nil
}

func bsonIntegers(a, b any) (x, y int64, ok bool) {
	integer := func(v any) (int64, bool) {
		switch v := v.(type) {
		case int32:
			return int64(v), true
		case int64:
			return v, true
		}
		return 0, false
	}
	x, first := integer(a)
	y, second := integer(b)
	return x, y, first && second
}

// bsonAdd reports false for a result that no integer holds and for values that
// are not integers or doubles.
func bsonAdd(a, b any) (any, bool) {
	x, y, whole := bsonIntegers(a, b)
	sum := x + y
	return bsonResult(a, b, sum, whole, (sum > x) == (y > 0), func(a, b float64) float64 { return a + b })
}

func bsonMultiply(a, b any) (any, bool) {
	x, y, whole := bsonIntegers(a, b)
	product := x * y
	fits := x == 0 || product/x == y && (x != -1 || y != math.MinInt64)
	return bsonResult(a, b, product, whole, fits, func(a, b float64) float64 { return a * b })
}

func bsonResult(a, b any, integer int64, whole, fits bool, calculate func(a, b float64) float64) (any, bool) {
	if whole {
		_, first := a.(int32)
		if _, second := b.(int32); first && second && int64(int32(integer)) == integer {
			return int32(integer), true
		}
		return integer, fits
	}
	double := func(v any) (float64, bool) {
		switch v := v.(type) {
		case float64:
			return v, true
		case int32:
			return float64(v), true
		case int64:
			return float64(v), true
		}
		return 0, false
	}
	x, first := double(a)
	y, second := double(b)
	return calculate(x, y), first && second
}

// docdbAdded is $push and $addToSet.
func docdbAdded(value any, set bool) (func(*docdbWork, any) (any, error), error) {
	items := []any{value}
	if modifiers, ok := docdbOperators(value); ok {
		f := docdbFieldsOf("$push", modifiers)
		items = docdbField[[]any](f, "$each")
		if err := f.done(); err != nil {
			return nil, err
		}
		if modifiers.index("$each") < 0 || items == nil {
			return nil, docdbFail(docdbTypeMismatch, "The argument to $each must be an array")
		}
	}
	return func(w *docdbWork, old any) (any, error) {
		if old == any(bsonNone{}) {
			old = []any{}
		}
		list, ok := old.([]any)
		if !ok {
			return nil, docdbFail(docdbBadValue, "The field must be an array for $push and $addToSet.")
		}
		if !set {
			return append(list, items...), nil
		}
		held := map[string]bool{}
		isNew := func(item any) bool {
			key := string(bsonKey(nil, item))
			found := held[key]
			held[key] = true
			return w.spend(1+len(key)) && !found
		}
		for _, item := range list {
			isNew(item)
		}
		for _, item := range items {
			if isNew(item) {
				list = append(list, item)
			}
		}
		return list, nil
	}, nil
}

func docdbPopped(_ *docdbWork, value any) (func(*docdbWork, any) (any, error), error) {
	end, ok := bsonWhole(value)
	if !ok || end != 1 && end != -1 {
		return nil, docdbFail(9, "$pop expects 1 or -1")
	}
	return func(_ *docdbWork, old any) (any, error) {
		list, ok := old.([]any)
		switch {
		case old == any(bsonNone{}) || ok && len(list) == 0:
			return old, nil
		case !ok:
			return nil, docdbFail(docdbTypeMismatch, "The field must be an array for $pop.")
		case end == 1:
			return list[:len(list)-1], nil
		}
		return list[1:], nil
	}, nil
}

func docdbPulled(w *docdbWork, value any) (func(*docdbWork, any) (any, error), error) {
	var pulled func(w *docdbWork, item any) bool
	d, isDocument := value.(bsonD)
	if _, operators := docdbOperators(value); isDocument && !operators {
		query, err := docdbQueryOf(w, d)
		if err != nil {
			return nil, err
		}
		pulled = func(w *docdbWork, item any) bool { d, ok := item.(bsonD); return ok && query.match(w, d) }
	} else {
		condition, err := docdbConditionOf(w, value)
		if err != nil {
			return nil, err
		}
		pulled = func(w *docdbWork, item any) bool {
			return condition(w, func(_ bool, each func(any) bool) bool { return each(item) })
		}
	}
	return func(w *docdbWork, old any) (any, error) {
		if old == any(bsonNone{}) {
			return old, nil
		}
		list, ok := old.([]any)
		if !ok {
			return nil, docdbFail(docdbBadValue, "Cannot apply $pull to a non-array value")
		}
		list = slices.DeleteFunc(list, func(item any) bool { return w.spend(1) && pulled(w, item) })
		if w.left < 0 {
			return nil, errDocDBWork
		}
		return list, nil
	}, nil
}
