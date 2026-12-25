package firestore

import (
	"cmp"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// indexField is a field of a composite index. mode is ASCENDING, DESCENDING or
// CONTAINS.
type indexField struct{ path, mode string }

func direction(descending bool) string {
	if descending {
		return "DESCENDING"
	}
	return "ASCENDING"
}

// need is what one disjunction asks of the indexes: fields with a fixed value,
// in any order, before the fields that order the results.
type need struct {
	equal  map[indexField]bool // with the mode CONTAINS or none
	orders []indexField
	name   string // the direction of the name
}

func (q *query) need(all []*filter) need {
	n := need{equal: map[indexField]bool{}}
	for _, f := range all {
		if f.names != nil && !ranges[f.op] {
			mode := ""
			if strings.HasPrefix(f.op, "ARRAY") {
				mode = "CONTAINS"
			}
			n.equal[indexField{f.path, mode}] = true
		}
	}
	for _, o := range q.orders {
		if o.names == nil {
			n.name = direction(o.descending)
		} else if !n.equal[indexField{o.path, ""}] {
			n.orders = append(n.orders, indexField{o.path, direction(o.descending)})
		}
	}
	return n
}

// String lists the fields of an index that serves the need by itself.
func (n need) String() string {
	fields := []string{}
	for f := range n.equal {
		fields = append(fields, f.path+" "+cmp.Or(f.mode, direction(false)))
	}
	slices.Sort(fields)
	for _, f := range append(n.orders, indexField{nameField, n.name}) {
		fields = append(fields, f.path+" "+f.mode)
	}
	return strings.Join(fields, ", ")
}

// automatic reports whether the indexes that Firestore keeps of each single
// field are enough. It merges them for any number of equalities.
func (n need) automatic() bool {
	return len(n.orders) == 0 || len(n.orders) == 1 && len(n.equal) == 0 && n.orders[0].mode == n.name
}

// asFixed is what a field of an index looks up when its value is fixed: the
// direction then does not matter.
func (f indexField) asFixed() indexField {
	if f.mode != "CONTAINS" {
		f.mode = ""
	}
	return f
}

// served reports whether indexes, merged with each other, serve the need: each
// ends with the same orders, or all of them reversed, and together they have
// all fields with a fixed value before that.
func (n need) served(indexes [][]indexField) bool {
	covered, matched := map[indexField]bool{}, false
	for _, index := range indexes {
		last := index[len(index)-1] // without the name as last field it has this direction
		if last.path == nameField {
			index = index[:len(index)-1]
		}
		fixed := len(index) - len(n.orders)
		if fixed < 0 || slices.ContainsFunc(index[:fixed], func(f indexField) bool { return !n.equal[f.asFixed()] }) ||
			!slices.EqualFunc(index[fixed:], n.orders, func(has, wants indexField) bool {
				return has.path == wants.path && has.mode != "CONTAINS" && (has.mode == wants.mode) == (last.mode == n.name)
			}) {
			continue
		}
		matched = true
		for _, f := range index[:fixed] {
			covered[f.asFixed()] = true
		}
	}
	return matched && len(covered) == len(n.equal)
}

// requireIndex refuses a query that needs a composite index which the database
// does not have, as Firestore does.
func (q *query) requireIndex(s *store) error {
	alternatives := q.alternatives
	if alternatives == nil {
		alternatives = [][]*filter{nil}
	}
	var indexes [][]indexField
	level := "COLLECTION"
	if q.scope.descendants {
		level = "COLLECTION_GROUP"
	}
	for _, all := range alternatives {
		n := q.need(all)
		if n.automatic() {
			continue
		}
		if indexes == nil {
			var err error
			if indexes, err = s.indexes(q.scope.collection, level); err != nil {
				return err
			}
		}
		if !n.served(indexes) {
			return rest.FailedPrecondition("The query requires an index. Create one with projects.databases.collectionGroups.indexes.create for the collection group %.200s with queryScope %s and the fields %.2000s.", q.scope.collection, level, n)
		}
	}
	return nil
}

// indexes reads the composite indexes of a collection group in the catalog.
func (s *store) indexes(collection, level string) ([][]indexField, error) {
	resources, err := catalog.Resources(s.Tx, "firestore", s.name+"/collectionGroups/"+collection, "indexes")
	if err != nil {
		return nil, err
	}
	indexes := [][]indexField{}
	for _, resource := range resources {
		if resource["queryScope"] != level || resource["apiScope"] != nil && resource["apiScope"] != "ANY_API" {
			continue
		}
		if index := readIndex(resource["fields"]); len(index) > 0 {
			indexes = append(indexes, index)
		}
	}
	return indexes, nil
}

// readIndex reads the fields of an index. One with a field that this package
// does not query, such as a vector, serves nothing.
func readIndex(stored any) []indexField {
	index := []indexField{}
	list, _ := stored.([]any)
	for _, item := range list {
		member, _ := item.(map[string]any)
		path, _ := member["fieldPath"].(string)
		mode, _ := member["order"].(string)
		if member["arrayConfig"] == "CONTAINS" {
			mode = "CONTAINS"
		}
		names, err := parseField(path)
		if path != nameField {
			if err != nil {
				return nil
			}
			path = formatField(names)
		}
		if mode != "ASCENDING" && mode != "DESCENDING" && mode != "CONTAINS" {
			return nil
		}
		index = append(index, indexField{path, mode})
	}
	return index
}
