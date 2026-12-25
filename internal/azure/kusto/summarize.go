package kusto

import (
	"math"
	"strings"
)

// groups collects the aggregate functions in the expressions of summarize. Each
// one has a slot, and the expressions read the slots as if they were columns.
type groups struct {
	input *scope
	keys  map[string]bool // columns that summarize groups by
	slots []slot
}

type slot struct {
	args  []expression
	when  *expression // the condition of the functions that end in "if"
	start func() accumulator
}

// accumulator is the state of an aggregate function for one group.
type accumulator struct {
	add    func(values []any) error
	result func() (any, error)
}

// aggregate is a function of one value and an optional constant number.
type aggregate struct {
	prefix string // of the name of the column
	most   int    // arguments without a condition
	typ    func(Type) (Type, bool)
	start  func(c *compiler, typ Type, limit int64) accumulator
}

func sameType(t Type) (Type, bool) { return t, t.orderable() }

func anyType(result Type) func(Type) (Type, bool) {
	return func(Type) (Type, bool) { return result, true }
}

var aggregates = map[string]aggregate{
	"count":     {"count_", 0, anyType(Long), count},
	"countif":   {"countif_", 0, anyType(Long), count},
	"sum":       {"sum_", 1, summable, sum},
	"sumif":     {"sumif_", 1, summable, sum},
	"avg":       {"avg_", 1, averaged, average},
	"avgif":     {"avgif_", 1, averaged, average},
	"min":       {"min_", 1, sameType, extremeOf(-1)},
	"minif":     {"minif_", 1, sameType, extremeOf(-1)},
	"max":       {"max_", 1, sameType, extremeOf(1)},
	"maxif":     {"maxif_", 1, sameType, extremeOf(1)},
	"dcount":    {"dcount_", 2, anyType(Long), distinctCount},
	"dcountif":  {"dcountif_", 2, anyType(Long), distinctCount},
	"make_list": {"list_", 2, anyType(Dynamic), makeList(false)},
	"make_set":  {"set_", 2, func(t Type) (Type, bool) { return Dynamic, t != Dynamic }, makeList(true)},
	"take_any":  {"", 1, func(t Type) (Type, bool) { return t, true }, takeAny},
	"arg_max":   {}, "arg_min": {}, // several columns, which rowOf makes
}

// aggregate reserves a slot for a call and returns the expression that reads it.
func (c *compiler) aggregate(n *node, name string, s *scope) (expression, error) {
	f := aggregates[name]
	if f.start == nil {
		return expression{}, refuse(n.at, "%s() must stand alone in summarize", name)
	}
	args, conditional := n.args, strings.HasSuffix(name, "if")
	wanted := min(f.most, 1)
	if conditional {
		wanted++
	}
	if len(args) < wanted || len(args) > max(wanted, wanted+f.most-1) {
		return expression{}, refuse(n.at, "%s() takes %d arguments, but there are %d", name, wanted, len(args))
	}
	out := slot{}
	var typ Type
	column := ""
	limit := int64(math.MaxInt64)
	for i, arg := range args {
		e, err := c.expression(arg, s.groups.input)
		switch {
		case err != nil:
			return e, err
		case i == 0 && f.most > 0:
			var ok bool
			if typ, ok = f.typ(e.typ); !ok {
				return e, refuse(arg.at, "%s() does not take the type %s; convert it", name, e.typ)
			}
			column = e.name
			out.args = append(out.args, e)
		case conditional && out.when == nil:
			if e.typ != Bool {
				return e, refuse(arg.at, "the condition of %s() must be of the type bool, but it is %s", name, e.typ)
			}
			out.when = &e
		default:
			var value any
			if e.fixed && e.typ.integer() {
				if value, err = e.eval(nil); err != nil {
					return e, err
				}
			}
			var ok bool
			if limit, ok = value.(int64); !ok || limit < 0 || strings.HasPrefix(name, "dcount") && limit > 4 {
				return e, refuse(arg.at, "the last argument of %s() must be a whole number in its range that does not depend on a row", name)
			}
		}
	}
	if f.most == 0 {
		typ = Long
	}
	out.start = func() accumulator { return f.start(c, typ, limit) }
	at := len(s.groups.slots)
	s.groups.slots = append(s.groups.slots, out)
	return expression{typ: typ, name: f.prefix + column, eval: func(row []any) (any, error) { return row[at], c.b.spend(8) }}, nil
}

func count(*compiler, Type, int64) accumulator {
	n := int64(0)
	return accumulator{func([]any) error { n++; return nil }, func() (any, error) { return n, nil }}
}

func summable(t Type) (Type, bool) {
	if t == Int {
		t = Long
	}
	return t, t.number() || t == Timespan
}

func averaged(t Type) (Type, bool) {
	if t.number() {
		return Real, true
	}
	return t, t == Timespan || t == Datetime
}

func sum(_ *compiler, typ Type, _ int64) accumulator {
	whole, real, fits := int64(0), 0.0, true
	add := func(v []any) error {
		switch x := v[0].(type) {
		case float64:
			real += x
			return nil
		case int64, Span:
			n, _ := cast(x, Long).(int64)
			next, ok := integerResult("+", whole, n)
			whole, fits = next.(int64), fits && ok
		}
		return nil
	}
	return accumulator{add, func() (any, error) {
		switch {
		case typ == Real:
			return real, nil
		case !fits:
			return nil, errRange
		case typ == Timespan:
			return Span(whole), nil
		}
		return whole, nil
	}}
}

func average(_ *compiler, typ Type, _ int64) accumulator {
	total, n := 0.0, 0.0
	add := func(v []any) error {
		x, ok := number(v[0])
		if !ok && v[0] != nil {
			ticks, _ := cast(v[0], Long).(int64)
			x, ok = float64(ticks), true
		}
		if ok {
			total, n = total+x, n+1
		}
		return nil
	}
	return accumulator{add, func() (any, error) {
		switch {
		case typ == Real:
			return total / n, nil
		case n == 0:
			return nil, nil
		}
		return cast(whole[int64](total/n), typ), nil
	}}
}

// better tells whether a value replaces the best one so far.
func (c *compiler) better(sign int, value, best any) (bool, error) {
	if value == nil || best == nil {
		return value != nil, nil
	}
	if text, ok := value.(string); ok {
		if err := c.b.spend(len(text)); err != nil {
			return false, err
		}
	}
	return sign*compare(value, best) > 0, nil
}

func extremeOf(sign int) func(*compiler, Type, int64) accumulator {
	return func(c *compiler, typ Type, _ int64) accumulator {
		var best any
		size := 0
		return accumulator{func(v []any) error {
			better, err := c.better(sign, v[0], best)
			if err != nil || !better {
				return err
			}
			best = v[0]
			return c.keep(&size, best)
		}, func() (any, error) {
			if best == nil {
				best = null(typ)
			}
			return best, nil
		}}
	}
}

// keep counts the memory of a value that replaces another one.
func (c *compiler) keep(size *int, values ...any) error {
	n := 0
	for _, value := range values {
		m, err := c.b.size(value)
		if err != nil {
			return err
		}
		n += m
	}
	n, *size = n-*size, n
	return c.b.hold(n)
}

func distinctCount(c *compiler, _ Type, _ int64) accumulator {
	seen := map[string]bool{}
	return accumulator{func(v []any) error {
		if v[0] == nil {
			return nil
		}
		_, err := c.once(seen, v[:1])
		return err
	}, func() (any, error) { return int64(len(seen)), nil }}
}

// once tells whether the values are seen for the first time.
func (c *compiler) once(seen map[string]bool, values []any) (bool, error) {
	key, err := c.keyOf(values)
	if err != nil || seen[key] {
		return false, err
	}
	seen[key] = true
	return true, c.b.hold(64 + len(key))
}

func (c *compiler) keyOf(values []any) (string, error) {
	var out []byte
	var err error
	for _, value := range values {
		if out, err = c.key(out, value); err != nil {
			return "", err
		}
	}
	return string(out), nil
}

func makeList(set bool) func(*compiler, Type, int64) accumulator {
	return func(c *compiler, _ Type, limit int64) accumulator {
		out, seen := []any{}, map[string]bool{}
		return accumulator{func(v []any) error {
			if v[0] == nil || int64(len(out)) >= limit {
				return nil
			}
			if set {
				if first, err := c.once(seen, v[:1]); err != nil || !first {
					return err
				}
			}
			out = append(out, v[0])
			return c.b.holdRow(v[:1])
		}, func() (any, error) { return out, nil }}
	}
}

func takeAny(c *compiler, typ Type, _ int64) accumulator {
	best, size := null(typ), 0
	return accumulator{func(v []any) error {
		if best != null(typ) || v[0] == null(typ) {
			return nil
		}
		best = v[0]
		return c.keep(&size, best)
	}, func() (any, error) { return best, nil }}
}

// rowOf is arg_max(), arg_min() and take_any() with several values. Its slot
// holds the values of one row, and it returns the expressions that read them.
func (c *compiler) rowOf(n *node, name string, s *scope) ([]expression, error) {
	var args []expression
	for i, arg := range n.args {
		if arg.kind != starNode {
			e, err := c.expression(arg, s.groups.input)
			if err != nil {
				return nil, err
			}
			args = append(args, e)
			continue
		}
		if i != len(n.args)-1 {
			return nil, refuse(arg.at, "'*' must be the last argument")
		}
		for at, column := range s.groups.input.columns {
			if !s.groups.keys[column.Name] && (len(args) == 0 || args[0].name != column.Name) {
				e, err := c.nameOf(&node{at: arg.at, name: s.groups.input.columns[at].Name}, s.groups.input)
				if err != nil {
					return nil, err
				}
				args = append(args, e)
			}
		}
	}
	sign := map[string]int{"arg_max": 1, "arg_min": -1}[name]
	if len(args) == 0 || sign != 0 && !args[0].typ.orderable() {
		return nil, refuse(n.at, "%s() needs a value that has an order", name)
	}
	if len(args) > maxColumns {
		return nil, refuse(n.at, "%s() makes too many columns", name)
	}
	slots := len(s.groups.slots)
	s.groups.slots = append(s.groups.slots, slot{args: args, start: func() accumulator {
		var kept []any
		size := 0
		return accumulator{func(v []any) error {
			better := kept == nil
			if !better && sign != 0 {
				var err error
				if better, err = c.better(sign, v[0], kept[0]); err != nil {
					return err
				}
			}
			if !better {
				return nil
			}
			kept = v
			return c.keep(&size, v...)
		}, func() (any, error) { return kept, nil }}
	}})
	out := make([]expression, len(args))
	for i, e := range args {
		out[i] = expression{typ: e.typ, name: e.name, eval: func(row []any) (any, error) {
			kept, _ := row[slots].([]any)
			if kept == nil {
				return null(e.typ), nil
			}
			return kept[i], c.b.spend(8)
		}}
	}
	return out, nil
}

func (c *compiler) summarize(t *relation, step *step) (*relation, error) {
	input := newScope(t.columns)
	u := unique{}
	var columns []Column
	var keys []expression
	g := &groups{input: input, keys: map[string]bool{}}
	for _, by := range step.by {
		e, err := c.expression(by.node, input)
		if err == nil && e.typ == Dynamic {
			err = refuse(by.at, "summarize cannot group by the type dynamic; use tostring() or another conversion")
		}
		if err != nil {
			return nil, err
		}
		column, err := u.column(by, e)
		if err != nil {
			return nil, err
		}
		if e.name == column.Name {
			g.keys[column.Name] = true
		}
		columns, keys = append(columns, column), append(keys, e)
	}
	var values []expression
	inner := &scope{columns: t.columns, index: input.index, groups: g}
	for _, column := range step.columns {
		name := column.node.name
		if other, ok := aliases[name]; ok {
			name = other
		}
		var made []expression
		var err error
		if several := name == "arg_max" || name == "arg_min" || name == "take_any" && (len(column.node.args) != 1 || column.node.args[0].kind == starNode); column.node.kind == callNode && several {
			made, err = c.rowOf(column.node, name, inner)
		} else {
			made = make([]expression, 1)
			made[0], err = c.expression(column.node, inner)
		}
		if err != nil {
			return nil, err
		}
		for i, e := range made {
			given := column
			if i > 0 {
				given.name = ""
			}
			out, err := u.column(given, e)
			if err != nil {
				return nil, err
			}
			columns, values = append(columns, out), append(values, e)
		}
	}
	return c.relation(step.at, columns, func(yield func([]any) error) error {
		type group struct {
			keys  []any
			state []accumulator
		}
		byKey := map[string]*group{}
		var order []*group
		find := func(key string, values []any) (*group, error) {
			if found := byKey[key]; found != nil {
				return found, nil
			}
			made := &group{keys: values, state: make([]accumulator, len(g.slots))}
			for i, slot := range g.slots {
				made.state[i] = slot.start()
			}
			byKey[key], order = made, append(order, made)
			if err := c.b.hold(160 + len(key) + 256*len(g.slots)); err != nil {
				return nil, err
			}
			return made, c.b.holdRow(values)
		}
		if len(keys) == 0 {
			if _, err := find("", nil); err != nil {
				return err
			}
		}
		err := t.run(func(row []any) error {
			values, err := c.values(keys, row)
			if err != nil {
				return err
			}
			key, err := c.keyOf(values)
			if err != nil {
				return err
			}
			into, err := find(key, values)
			if err != nil {
				return err
			}
			for i, slot := range g.slots {
				if slot.when != nil {
					if value, err := slot.when.eval(row); err != nil {
						return err
					} else if value != true {
						continue
					}
				}
				values, err := c.values(slot.args, row)
				if err == nil {
					err = into.state[i].add(values)
				}
				if err != nil {
					return err
				}
			}
			return c.b.spend(16 * (1 + len(g.slots)))
		})
		if err != nil {
			return err
		}
		for _, done := range order {
			row := make([]any, len(done.state))
			for i, state := range done.state {
				if row[i], err = state.result(); err != nil {
					return refuse(step.at, "%s", err)
				}
			}
			if err := c.b.during(func() error {
				made, err := c.values(values, row)
				if err != nil {
					return err
				}
				return yield(append(done.keys[:len(done.keys):len(done.keys)], made...))
			}); err != nil {
				return err
			}
		}
		return nil
	})
}
