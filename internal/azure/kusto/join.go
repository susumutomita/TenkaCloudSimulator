package kusto

import (
	"slices"
	"strings"
)

var joinKinds = []string{"innerunique", "inner", "leftouter", "rightouter", "fullouter", "leftsemi", "rightsemi", "leftanti", "anti", "leftantisemi", "rightanti", "rightantisemi"}

// join keeps the rows of one side in memory and looks up those of the other. A
// null is equal to nothing, as for the operator "==".
func (c *compiler) join(left *relation, s *step) (*relation, error) {
	right, err := c.pipeline(s.right)
	if err != nil {
		return nil, err
	}
	leftKeys, rightKeys, err := c.joinKeys(left, right, s)
	if err != nil {
		return nil, err
	}
	switch s.kind {
	case "leftsemi":
		return c.semi(s, left, right, leftKeys, rightKeys, true)
	case "leftanti", "anti", "leftantisemi":
		return c.semi(s, left, right, leftKeys, rightKeys, false)
	case "rightsemi":
		return c.semi(s, right, left, rightKeys, leftKeys, true)
	case "rightanti", "rightantisemi":
		return c.semi(s, right, left, rightKeys, leftKeys, false)
	}
	u := unique{}
	var columns []Column
	empty := make([]any, 0, len(left.columns)+len(right.columns))
	for _, column := range slices.Concat(left.columns, right.columns) {
		columns = append(columns, Column{u.free(column.Name), column.Type})
		empty = append(empty, null(column.Type))
	}
	return c.relation(s.at, columns, func(yield func([]any) error) error {
		type entry struct {
			row   []any
			found bool
		}
		var rows []*entry
		byKey := map[string][]*entry{}
		if err := right.run(func(row []any) error {
			key, ok, err := c.joinKey(row, rightKeys)
			if err != nil {
				return err
			}
			e := &entry{row: row}
			rows = append(rows, e)
			if ok {
				byKey[key] = append(byKey[key], e)
			}
			if err := c.b.hold(160 + len(key)); err != nil {
				return err
			}
			return c.b.holdRow(row)
		}); err != nil {
			return err
		}
		both := func(a, b []any) error {
			if err := c.b.spend(32 + 16*len(empty)); err != nil {
				return err
			}
			return yield(slices.Concat(a, b))
		}
		seen := map[string]bool{}
		if err := left.run(func(row []any) error {
			key, ok, err := c.joinKey(row, leftKeys)
			if err != nil {
				return err
			}
			var matches []*entry
			if ok {
				matches = byKey[key]
			}
			if s.kind == "innerunique" && len(matches) > 0 {
				if seen[key] {
					return nil
				}
				seen[key] = true
				if err := c.b.hold(64 + len(key)); err != nil {
					return err
				}
			}
			for _, match := range matches {
				match.found = true
				if err := both(row, match.row); err != nil {
					return err
				}
			}
			if len(matches) == 0 && (s.kind == "leftouter" || s.kind == "fullouter") {
				return both(row, empty[len(left.columns):])
			}
			return nil
		}); err != nil {
			return err
		}
		if s.kind != "rightouter" && s.kind != "fullouter" {
			return nil
		}
		for _, e := range rows {
			if !e.found {
				if err := both(empty[:len(left.columns)], e.row); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// semi gives the rows of a table that have a match in the other one, or those
// that have none.
func (c *compiler) semi(s *step, from, other *relation, keys, otherKeys []int, match bool) (*relation, error) {
	return c.relation(s.at, from.columns, func(yield func([]any) error) error {
		seen := map[string]bool{}
		if err := other.run(func(row []any) error {
			key, ok, err := c.joinKey(row, otherKeys)
			if err != nil || !ok || seen[key] {
				return err
			}
			seen[key] = true
			return c.b.hold(64 + len(key))
		}); err != nil {
			return err
		}
		return from.run(func(row []any) error {
			key, ok, err := c.joinKey(row, keys)
			if err != nil || (ok && seen[key]) != match {
				return err
			}
			return yield(row)
		})
	})
}

func (c *compiler) joinKey(row []any, places []int) (string, bool, error) {
	values := make([]any, len(places))
	for i, place := range places {
		if values[i] = row[place]; values[i] == nil {
			return "", false, c.b.spend(16)
		}
	}
	key, err := c.keyOf(values)
	return key, true, err
}

// joinKeys finds the columns that must be equal: a name that both tables have,
// or $left.a == $right.b.
func (c *compiler) joinKeys(left, right *relation, s *step) (l, r []int, err error) {
	sides := map[string]*scope{"$left": newScope(left.columns), "$right": newScope(right.columns)}
	column := func(side string, n *node, name string) (int, error) {
		i, ok := sides[side].index[name]
		if !ok {
			return 0, refuse(n.at, "%s has no column with the name '%.64s'", side, name)
		}
		return i, nil
	}
	conditions := make([]*node, 0, len(s.columns))
	for _, by := range s.columns {
		conditions = append(conditions, by.node)
	}
	for len(conditions) > 0 {
		n := conditions[0]
		conditions = conditions[1:]
		if n.kind == binaryNode && n.name == "and" {
			conditions = append(conditions, n.args...)
			continue
		}
		names := map[string]string{}
		if n.kind == nameNode && !strings.HasPrefix(n.name, "$") {
			names["$left"], names["$right"] = n.name, n.name
		}
		if n.kind == binaryNode && n.name == "==" {
			for _, side := range n.args {
				if side.kind == memberNode && len(side.args) == 1 && side.args[0].kind == nameNode {
					names[side.args[0].name] = side.name
				}
			}
		}
		if names["$left"] == "" || names["$right"] == "" {
			return nil, nil, refuse(n.at, "join needs the name of a column that both tables have, or $left.Name == $right.Name")
		}
		i, err := column("$left", n, names["$left"])
		if err != nil {
			return nil, nil, err
		}
		j, err := column("$right", n, names["$right"])
		if err != nil {
			return nil, nil, err
		}
		a, b := left.columns[i].Type, right.columns[j].Type
		if !alike(a, b) || a == Dynamic {
			return nil, nil, refuse(n.at, "join cannot compare the types %s and %s; convert them before", a, b)
		}
		l, r = append(l, i), append(r, j)
	}
	return l, r, nil
}
