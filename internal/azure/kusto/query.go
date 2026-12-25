// Package kusto runs queries of the Kusto Query Language over tables that the
// caller gives. It has a part of the language, and refuses the rest with the
// place in the query. Nothing here reads a file or a network.
package kusto

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The bounds of one table while a query runs, which are the simulator's own.
const (
	maxColumns = 1000
	maxName    = 1024 // characters, as in Azure
)

// Table is an input of a query. Rows gives the same rows each time it is
// called, with the values that Cast makes for the types of the columns. A row
// must not change afterwards.
type Table struct {
	Columns []Column
	Rows    func(yield func(row []any) error) error
}

// Env is what a query can reach.
type Env struct {
	// Table returns nil when there is no table with the name.
	Table  func(name string) (*Table, error)
	Now    time.Time
	Budget *Budget
	// Transform allows only what Azure Monitor allows in the transformation of a
	// data collection rule, where every row stands alone.
	Transform bool
}

// Query is a query whose names and types are known.
type Query struct {
	Columns []Column
	text    string
	table   *relation
}

// Cast converts a value to a type. The result is null when that is not
// possible.
func Cast(value any, typ Type) any {
	if out := cast(value, typ); out != nil {
		return out
	}
	return null(typ)
}

// Compile finds the names and the types of a query. The parts that do not
// depend on a row, with toscalar(), run here already.
func Compile(text string, env Env) (*Query, error) {
	c := &compiler{b: env.Budget, now: TimeOf(env.Now), env: env, lets: map[string]meaning{}, tables: map[string]*relation{}}
	if env.Transform {
		c.allowed = transformFunctions
	}
	if err := env.Budget.spend(16 * len(text)); err != nil {
		return nil, err
	}
	q, err := parse(text)
	var out *relation
	if err == nil {
		out, err = c.query(q)
	}
	if err != nil {
		return nil, locate(err, text)
	}
	return &Query{Columns: out.columns, text: text, table: out}, nil
}

// Run makes the rows of the result.
func (q *Query) Run(yield func(row []any) error) error {
	return locate(q.table.run(yield), q.text)
}

func locate(err error, text string) error {
	if e, ok := err.(*Error); ok && e.Line == 0 {
		e.locate(text)
	}
	return err
}

type compiler struct {
	b       *Budget
	now     Time
	env     Env
	allowed map[string]bool // functions; nil allows all
	lets    map[string]meaning
	tables  map[string]*relation
}

// meaning is what a let statement names: a table or a value.
type meaning struct {
	table *relation
	value expression
}

// relation is a table whose columns are known. run makes its rows from the
// start each time, and stops with the error of yield. No row changes after it
// is given away.
type relation struct {
	columns []Column
	name    string // of the table that it reads
	run     func(yield func(row []any) error) error
}

func (c *compiler) relation(at int, columns []Column, run func(yield func([]any) error) error) (*relation, error) {
	if len(columns) == 0 {
		return nil, refuse(at, "the table has no column left")
	}
	if len(columns) > maxColumns {
		return nil, refuse(at, "the table has %d columns, but the simulator allows %d", len(columns), maxColumns)
	}
	counted := func(yield func([]any) error) error {
		// A table without rows costs something too: a short query can read it
		// very often.
		if err := c.b.spend(64); err != nil {
			return err
		}
		return run(func(row []any) error {
			return c.b.during(func() error { return yield(row) })
		})
	}
	size := 0
	for _, column := range columns {
		size += 64 + len(column.Name)
	}
	return &relation{columns: columns, run: counted}, c.b.hold(size)
}

// unique gives every column a name of its own.
type unique struct {
	used    map[string]int
	unnamed int
}

func (u *unique) column(given named, e expression) (Column, error) {
	name := given.name
	if _, taken := u.used[name]; taken && name != "" {
		return Column{}, refuse(given.at, "there are two columns with the name '%.64s'", name)
	}
	if name == "" {
		name = e.name
	}
	for taken := name == ""; taken; _, taken = u.used[name] {
		u.unnamed++
		name = "Column" + strconv.Itoa(u.unnamed)
	}
	return Column{u.free(name), e.typ}, nil
}

// free adds a number to a name that is taken. The next number for each name is
// kept, so many equal names take no more time.
func (u *unique) free(name string) string {
	if u.used == nil {
		u.used = map[string]int{}
	}
	for base := name; ; {
		if _, taken := u.used[name]; !taken {
			u.used[name] = 1
			return name
		}
		name = base + strconv.Itoa(u.used[base])
		u.used[base]++
	}
}

func (c *compiler) query(q *query) (*relation, error) {
	for i := range q.lets {
		b := &q.lets[i]
		if _, ok := c.lets[b.name]; ok {
			return nil, refuse(b.at, "there are two let statements for '%.64s'", b.name)
		}
		var made meaning
		var err error
		if b.value.source.name == "" && len(b.value.steps) == 0 {
			if made.table, err = c.tableOf(b.value.source.node, nil); err == nil && made.table == nil {
				made.value, err = c.expression(b.value.source.node, newScope(nil))
			}
		} else {
			made.table, err = c.pipeline(&b.value)
		}
		if err != nil {
			return nil, err
		}
		c.lets[b.name] = made
	}
	return c.pipeline(&q.main)
}

func (c *compiler) pipeline(p *pipeline) (*relation, error) {
	t, err := c.source(&p.source, nil)
	for i := range p.steps {
		if err != nil {
			return nil, err
		}
		name, s := t.name, &p.steps[i]
		if t, err = c.step(t, s); err == nil && s.name != "union" && s.name != "join" {
			t.name = name
		}
	}
	return t, err
}

// tableOf returns the table that an expression names, or nil when it is a
// value. The scope is nil where no columns are.
func (c *compiler) tableOf(n *node, s *scope) (*relation, error) {
	switch {
	case n.kind == queryNode:
		return c.pipeline(n.query)
	case n.kind == callNode && n.name == "materialize" && c.allowed == nil:
		// Every read of the table gives the same rows, so nothing needs to be kept.
		var t *relation
		var err error
		if len(n.args) == 1 {
			t, err = c.tableOf(n.args[0], s)
		}
		if err == nil && t == nil {
			err = refuse(n.at, "materialize() takes one table")
		}
		return t, err
	case n.kind != nameNode:
		return nil, nil
	}
	if s != nil {
		if _, ok := s.index[n.name]; ok {
			return nil, nil
		}
	}
	if l, ok := c.lets[n.name]; ok {
		return l.table, nil
	}
	if t := c.tables[n.name]; t != nil {
		return t, nil
	}
	t, err := c.env.Table(n.name)
	if t == nil || err != nil {
		return nil, err
	}
	out, err := c.relation(n.at, t.Columns, func(yield func([]any) error) error {
		if err := c.b.spend(256); err != nil {
			return err
		}
		return t.Rows(func(row []any) error {
			if err := c.b.spend(16 + 8*len(row)); err != nil {
				return err
			}
			return yield(row)
		})
	})
	if err != nil {
		return nil, err
	}
	out.name = n.name
	c.tables[n.name] = out
	return out, nil
}

// source makes the table at the start of a pipeline. The input is the table
// before the operator union, or nil.
func (c *compiler) source(s *source, input *relation) (*relation, error) {
	if c.allowed != nil && (s.name == "union" || s.name == "range") {
		return nil, refuse(s.at, "a transformation cannot use the operator '%s'", s.name)
	}
	switch s.name {
	case "print":
		return c.print(s)
	case "range":
		return c.rangeOf(s)
	case "datatable":
		return c.datatable(s)
	case "union":
		return c.union(s, input)
	}
	t, err := c.tableOf(s.node, nil)
	if err != nil || t != nil {
		return t, err
	}
	if s.node.kind == nameNode {
		return nil, refuse(s.at, "there is no table with the name '%.64s'", s.node.name)
	}
	if _, err := c.expression(s.node, newScope(nil)); err != nil {
		return nil, err
	}
	return nil, refuse(s.at, "the query is a value and no table; write print before it")
}

// print makes a table of one row.
func (c *compiler) print(s *source) (*relation, error) {
	columns, values := make([]Column, len(s.columns)), make([]expression, len(s.columns))
	u := unique{}
	for i, column := range s.columns {
		e, err := c.expression(column.node, newScope(nil))
		if err != nil {
			return nil, err
		}
		if column.name == "" {
			e.name = "print_" + strconv.Itoa(i)
		}
		if columns[i], err = u.column(column, e); err != nil {
			return nil, err
		}
		values[i] = e
	}
	return c.relation(s.at, columns, func(yield func([]any) error) error {
		row, err := c.values(values, nil)
		if err != nil {
			return err
		}
		return yield(row)
	})
}

// values evaluates expressions for one row.
func (c *compiler) values(from []expression, row []any) ([]any, error) {
	out := make([]any, len(from))
	for i, e := range from {
		var err error
		if out[i], err = e.eval(row); err != nil {
			return nil, err
		}
	}
	return out, c.b.spend(16 + 16*len(from))
}

func (c *compiler) rangeOf(s *source) (*relation, error) {
	bounds := make([]expression, 3)
	for i, part := range s.columns {
		e, err := c.expression(part.node, newScope(nil))
		if err != nil {
			return nil, err
		}
		bounds[i] = e
	}
	typ, step := bounds[0].typ, bounds[2].typ
	if typ.number() && bounds[1].typ.number() && step.number() {
		typ = max(typ, bounds[1].typ, step)
	} else if bounds[1].typ != typ || typ != Datetime && typ != Timespan || step != Timespan {
		return nil, refuse(s.at, "range does not take the types %s, %s and %s", typ, bounds[1].typ, step)
	}
	values, err := c.values(bounds, nil)
	if err != nil {
		return nil, err
	}
	if typ == Real {
		for i := range values {
			values[i] = cast(values[i], Real)
		}
	}
	zero := cast(int64(0), step)
	if slices.Contains(values, nil) || compare(values[2], zero) == 0 {
		return nil, refuse(s.at, "range needs a start, an end and a step that is not 0")
	}
	up := compare(values[2], zero) > 0
	return c.relation(s.at, []Column{{s.column, typ}}, func(yield func([]any) error) error {
		for i, at := int64(0), values[0]; ; i++ {
			if order := compare(at, values[1]); order != 0 && (order > 0) == up {
				return nil
			}
			if err := c.b.spend(64); err != nil {
				return err
			}
			if err := yield([]any{at}); err != nil {
				return err
			}
			if typ == Real {
				// One multiplication keeps the error smaller than many additions.
				at = values[0].(float64) + float64(i+1)*values[2].(float64)
				if math.IsInf(at.(float64), 0) || math.IsNaN(at.(float64)) {
					return nil
				}
				continue
			}
			a, _ := cast(at, Long).(int64)
			b, _ := cast(values[2], Long).(int64)
			next, ok := integerResult("+", a, b)
			if at = cast(next, typ); !ok || at == nil {
				return nil
			}
		}
	})
}

func (c *compiler) datatable(s *source) (*relation, error) {
	u := unique{}
	for _, column := range s.schema {
		if u.free(column.Name) != column.Name {
			return nil, refuse(s.at, "there are two columns with the name '%.64s'", column.Name)
		}
	}
	width := len(s.schema)
	if len(s.node.args)%width != 0 {
		return nil, refuse(s.node.at, "the number of values must be a multiple of the %d columns", width)
	}
	var rows [][]any
	for i, arg := range s.node.args {
		e, err := c.expression(arg, newScope(nil))
		if err != nil {
			return nil, err
		}
		want := s.schema[i%width].Type
		if !e.fixed || e.typ != want && want != Dynamic && !(e.typ.number() && want.number()) && e.typ != String && e.typ != Dynamic {
			return nil, refuse(arg.at, "a value of the type %s cannot stand in the column '%.64s'", e.typ, s.schema[i%width].Name)
		}
		value, err := e.eval(nil)
		if err != nil {
			return nil, err
		}
		if i%width == 0 {
			rows = append(rows, make([]any, 0, width))
		}
		row := &rows[len(rows)-1]
		*row = append(*row, Cast(value, want))
	}
	return c.relation(s.at, s.schema, func(yield func([]any) error) error {
		for _, row := range rows {
			if err := c.b.spend(16 + 16*width); err != nil {
				return err
			}
			if err := yield(row); err != nil {
				return err
			}
		}
		return nil
	})
}

func (c *compiler) union(s *source, first *relation) (*relation, error) {
	var inputs []*relation
	if first != nil {
		inputs = append(inputs, first)
	}
	for i := range s.inputs {
		t, err := c.pipeline(&s.inputs[i])
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, t)
	}
	// Columns are the same when their names and their types are.
	var columns []Column
	seen, types := map[Column]int{}, map[string]map[Type]bool{}
	for _, t := range inputs {
		if err := c.b.spend(256 * len(t.columns)); err != nil {
			return nil, err
		}
		for _, column := range t.columns {
			if seen[column]++; seen[column] == 1 {
				columns = append(columns, column)
				if types[column.Name] == nil {
					types[column.Name] = map[Type]bool{}
				}
				types[column.Name][column.Type] = true
			}
		}
	}
	if s.options["kind"] == "inner" {
		columns = slices.DeleteFunc(columns, func(column Column) bool { return seen[column] < len(inputs) })
	}
	u, at := unique{}, map[Column]int{}
	var out []Column
	named := s.options["withsource"]
	if named != "" {
		u.free(named)
		out = append(out, Column{named, String})
	}
	for _, column := range columns {
		name := column.Name
		if s.options["kind"] != "inner" && len(types[name]) > 1 {
			name += "_" + column.Type.String()
		}
		at[column] = len(out)
		out = append(out, Column{u.free(name), column.Type})
	}
	if named != "" {
		for _, t := range inputs {
			if t.name == "" {
				return nil, refuse(s.at, "withsource needs inputs that read a table with a name")
			}
		}
	}
	return c.relation(s.at, out, func(yield func([]any) error) error {
		empty := make([]any, len(out))
		for i, column := range out {
			empty[i] = null(column.Type)
		}
		for _, t := range inputs {
			places := make([]int, len(t.columns))
			for i, column := range t.columns {
				places[i] = -1
				if place, ok := at[column]; ok {
					places[i] = place
				}
			}
			if err := c.b.spend(64 * (1 + len(places))); err != nil {
				return err
			}
			if err := t.run(func(row []any) error {
				made := slices.Clone(empty)
				if named != "" {
					made[0] = t.name
				}
				for i, place := range places {
					if place >= 0 {
						made[place] = row[i]
					}
				}
				if err := c.b.spend(16 * (1 + len(made))); err != nil {
					return err
				}
				return yield(made)
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// transforms are the operators that a transformation can use. The functions are
// those that Azure Monitor documents for it, as far as the simulator has them.
var transforms = []string{"where", "extend", "project", "project-away", "project-rename"}

func (c *compiler) step(t *relation, s *step) (*relation, error) {
	if c.allowed != nil && !slices.Contains(transforms, s.name) {
		return nil, refuse(s.at, "a transformation cannot use the operator '%s'", s.name)
	}
	switch s.name {
	case "where":
		return c.where(t, s)
	case "project", "extend", "distinct":
		return c.project(t, s)
	case "project-away", "project-keep":
		return c.projectNames(t, s)
	case "project-rename":
		return c.rename(t, s)
	case "summarize":
		return c.summarize(t, s)
	case "sort", "top":
		return c.sort(t, s)
	case "take":
		n, err := c.number(s)
		if err != nil {
			return nil, err
		}
		return c.relation(s.at, t.columns, func(yield func([]any) error) error { return c.first(t, n, yield) })
	case "count":
		return c.relation(s.at, []Column{{"Count", Long}}, func(yield func([]any) error) error {
			n := int64(0)
			if err := t.run(func([]any) error { n++; return nil }); err != nil {
				return err
			}
			return yield([]any{n})
		})
	case "join":
		return c.join(t, s)
	case "union":
		return c.source(&s.source, t)
	}
	return t, nil // render
}

func (c *compiler) where(t *relation, s *step) (*relation, error) {
	test, err := c.expression(s.node, newScope(t.columns))
	if err == nil && test.typ != Bool {
		err = refuse(s.node.at, "where needs a value of the type bool, but it is %s", test.typ)
	}
	if err != nil {
		return nil, err
	}
	return c.relation(s.at, t.columns, func(yield func([]any) error) error {
		return t.run(func(row []any) error {
			value, err := test.eval(row)
			if err != nil || value != true {
				return err
			}
			return yield(row)
		})
	})
}

// project is also extend, which keeps the columns that it does not replace, and
// distinct, which gives equal rows once.
func (c *compiler) project(t *relation, s *step) (*relation, error) {
	in := newScope(t.columns)
	u := unique{}
	var columns []Column
	var values []expression
	made := map[string]bool{}
	for _, column := range s.columns {
		e, err := c.expression(column.node, in)
		if err != nil {
			return nil, err
		}
		if s.name == "distinct" && e.typ == Dynamic {
			return nil, refuse(column.at, "distinct cannot compare the type dynamic; use tostring() or another conversion")
		}
		name, err := u.column(column, e)
		if err != nil {
			return nil, err
		}
		made[name.Name] = true
		columns, values = append(columns, name), append(values, e)
	}
	if s.name == "extend" || s.name == "distinct" && len(s.columns) == 0 {
		var kept []Column
		var same []expression
		for i, column := range t.columns {
			if made[column.Name] {
				continue
			}
			if s.name == "distinct" && column.Type == Dynamic {
				return nil, refuse(s.at, "distinct cannot compare the column '%.64s' of the type dynamic", column.Name)
			}
			kept = append(kept, column)
			same = append(same, expression{typ: column.Type, eval: func(row []any) (any, error) { return row[i], nil }})
		}
		columns, values = append(kept, columns...), append(same, values...)
	}
	return c.relation(s.at, columns, func(yield func([]any) error) error {
		seen := map[string]bool{}
		return t.run(func(row []any) error {
			out, err := c.values(values, row)
			if err != nil {
				return err
			}
			if s.name == "distinct" {
				if first, err := c.once(seen, out); err != nil || !first {
					return err
				}
			}
			return yield(out)
		})
	})
}

func (c *compiler) projectNames(t *relation, s *step) (*relation, error) {
	matched := map[string]bool{}
	index := newScope(t.columns).index
	for _, name := range s.names {
		if !strings.Contains(name.text, "*") {
			if _, ok := index[name.text]; !ok {
				return nil, refuse(name.at, "there is no column with the name '%.64s'", name.text)
			}
			matched[name.text] = true
			continue
		}
		for _, column := range t.columns {
			if err := c.b.spend(2*(len(name.text)+len(column.Name)) + len(name.text)*len(column.Name)/16); err != nil {
				return nil, err
			}
			if name.matches(column.Name) {
				matched[column.Name] = true
			}
		}
	}
	var places []int
	var columns []Column
	for i, column := range t.columns {
		if matched[column.Name] == (s.name == "project-keep") {
			places, columns = append(places, i), append(columns, column)
		}
	}
	return c.relation(s.at, columns, func(yield func([]any) error) error {
		return t.run(func(row []any) error {
			out := make([]any, len(places))
			for i, place := range places {
				out[i] = row[place]
			}
			if err := c.b.spend(16 + 16*len(out)); err != nil {
				return err
			}
			return yield(out)
		})
	})
}

func (p pattern) matches(name string) bool {
	parts := strings.Split(p.text, "*")
	last := len(parts) - 1
	rest, ok := strings.CutPrefix(name, parts[0])
	for _, part := range parts[1:last] {
		if ok {
			_, rest, ok = strings.Cut(rest, part)
		}
	}
	return ok && strings.HasSuffix(rest, parts[last])
}

func (c *compiler) rename(t *relation, s *step) (*relation, error) {
	columns, index := slices.Clone(t.columns), newScope(t.columns).index
	for _, column := range s.columns {
		i, ok := index[column.node.name]
		if !ok {
			return nil, refuse(column.at, "there is no column with the name '%.64s'", column.node.name)
		}
		columns[i].Name = column.name
	}
	u := unique{}
	for _, column := range columns {
		if u.free(column.Name) != column.Name {
			return nil, refuse(s.at, "there are two columns with the name '%.64s'", column.Name)
		}
	}
	return c.relation(s.at, columns, t.run)
}

// number is the constant of take and top.
func (c *compiler) number(s *step) (int64, error) {
	e, err := c.expression(s.node, newScope(nil))
	if err != nil {
		return 0, err
	}
	value, err := e.eval(nil)
	if n, ok := value.(int64); ok && n >= 0 && e.typ.integer() || err != nil {
		return n, err
	}
	return 0, refuse(s.node.at, "%s needs a whole number that is not negative", s.name)
}

// first gives up to n rows and then stops the table.
func (c *compiler) first(t *relation, n int64, yield func([]any) error) error {
	if n == 0 {
		return nil
	}
	enough := errors.New("enough")
	err := t.run(func(row []any) error {
		if err := yield(row); err != nil {
			return err
		}
		if n--; n == 0 {
			return enough
		}
		return nil
	})
	if err == enough {
		return nil
	}
	return err
}

func (c *compiler) sort(t *relation, s *step) (*relation, error) {
	limit := int64(math.MaxInt64)
	if s.name == "top" {
		var err error
		if limit, err = c.number(s); err != nil {
			return nil, err
		}
	}
	in := newScope(t.columns)
	keys := make([]expression, len(s.columns))
	for i, column := range s.columns {
		e, err := c.expression(column.node, in)
		if err == nil && !e.typ.orderable() {
			err = refuse(column.at, "the type %s has no order; use tostring() or another conversion", e.typ)
		}
		if err != nil {
			return nil, err
		}
		keys[i] = e
	}
	return c.relation(s.at, t.columns, func(yield func([]any) error) error {
		type entry struct{ keys, row []any }
		var rows []entry
		if err := t.run(func(row []any) error {
			values, err := c.values(keys, row)
			if err != nil {
				return err
			}
			if err := c.b.holdRow(values); err != nil {
				return err
			}
			rows = append(rows, entry{values, row})
			return c.b.holdRow(row)
		}); err != nil {
			return err
		}
		// A comparison cannot stop the sort, so the rest of it is skipped.
		var failed error
		slices.SortStableFunc(rows, func(a, b entry) int {
			if failed != nil {
				return 0
			}
			for i, by := range s.columns {
				if failed = c.b.spend(16); failed != nil {
					return 0
				}
				x, y := a.keys[i], b.keys[i]
				if m, n := rank(x), rank(y); m != n || m > 0 {
					if m == n {
						continue
					}
					return map[bool]int{true: n - m, false: m - n}[by.nullsFirst]
				}
				if text, ok := x.(string); ok {
					if failed = c.b.spend(min(len(text), len(y.(string)))); failed != nil {
						return 0
					}
				}
				if order := compare(x, y); order != 0 {
					if !by.ascending {
						order = -order
					}
					return order
				}
			}
			return 0
		})
		if failed != nil {
			return failed
		}
		for i, entry := range rows {
			if int64(i) == limit {
				break
			}
			if err := yield(entry.row); err != nil {
				return err
			}
		}
		return nil
	})
}

// rank keeps null and NaN together at one end, with null outside.
func rank(value any) int {
	if value == nil {
		return 2
	}
	if f, ok := value.(float64); ok && math.IsNaN(f) {
		return 1
	}
	return 0
}
