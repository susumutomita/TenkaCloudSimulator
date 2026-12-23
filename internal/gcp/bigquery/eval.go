package bigquery

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"math/bits"
	"slices"
	"strings"
	"unicode/utf8"
)

// Bounds of an execution, checked before the work or the memory is spent.
const (
	maxWork       = 50_000_000 // evaluated nodes, compared bytes / 64, ...
	maxPairs      = 4_000_000  // rows left × rows right of one join
	maxJoined     = 50_000     // rows of FROM
	maxGroups     = 10_000
	maxAggregated = 100_000 // groups × aggregate functions
	maxResultRows = 10_000
	maxResultSize = 1 << 20
)

// table is what a query reads of one table. Only the columns in use are
// decoded; columns holds their positions in the schema.
type table struct {
	fields  []field
	raw     []string // the stored rows
	columns []int
	rows    [][]value
}

// use returns the position of a schema column in the decoded rows.
func (t *table) use(column int) int {
	at := slices.Index(t.columns, column)
	if at < 0 {
		at = len(t.columns)
		t.columns = append(t.columns, column)
	}
	return at
}

// plan is an analyzed statement.
type plan struct {
	text       string
	s          *statement
	tables     []*table // by FROM item; one table can appear twice
	outputs    []*node
	schema     []field
	grouped    bool
	aggregates []*node
}

func (p *plan) fail(n *node, format string, values ...any) error {
	return queryError(p.text, n.pos, format, values...)
}

// scope says what an expression can name.
type scope struct {
	clause     string
	tables     int  // the first tables of FROM
	items      bool // SELECT aliases, which hide columns
	aggregates bool
	argument   bool // of an aggregate function, which reads rows
}

// analyze resolves the names of a statement and checks its types.
func analyze(text string, s *statement, tables []*table) (*plan, error) {
	p := &plan{text: text, s: s, tables: tables}
	for i := range s.from {
		for _, earlier := range s.from[:i] {
			if strings.EqualFold(earlier.alias, s.from[i].alias) {
				return nil, queryError(text, s.from[i].pos, "Duplicate table alias %s in the same FROM clause", clip(earlier.alias))
			}
		}
		if on := s.from[i].on; on != nil {
			if err := p.condition(on, scope{clause: "JOIN ON clause", tables: i + 1}); err != nil {
				return nil, err
			}
		}
	}
	all := len(tables)
	if s.where != nil {
		if err := p.condition(s.where, scope{clause: "WHERE clause", tables: all}); err != nil {
			return nil, err
		}
	}
	if err := p.items(all); err != nil {
		return nil, err
	}
	for i, key := range s.group {
		if key.op == "literal" && key.value.kind != intKind {
			return nil, p.fail(key, "Cannot GROUP BY literal values")
		}
		if err := p.ordinal(key, "GROUP BY"); err != nil {
			return nil, err
		}
		if err := p.resolve(key, scope{clause: "GROUP BY clause", tables: all, items: key.op == "name" && len(key.path) == 1}); err != nil {
			return nil, err
		}
		if key.op == "item" {
			s.group[i] = s.items[key.index].expr
			if s.group[i].op == "literal" || hasAggregate(s.group[i]) {
				return nil, p.fail(key, "A GROUP BY item cannot name a literal or an aggregate function")
			}
		}
	}
	p.grouped = len(s.group) > 0
	for _, item := range s.items {
		p.grouped = p.grouped || hasAggregate(item.expr)
	}
	if s.having != nil {
		if !p.grouped {
			return nil, p.fail(s.having, "The HAVING clause requires GROUP BY or aggregation to be present")
		}
		if err := p.condition(s.having, scope{clause: "HAVING clause", tables: all, items: true, aggregates: true}); err != nil {
			return nil, err
		}
	}
	for _, item := range s.order {
		if err := p.ordinal(item.expr, "ORDER BY"); err != nil {
			return nil, err
		}
		if err := p.resolve(item.expr, scope{clause: "ORDER BY clause", tables: all, items: true, aggregates: true}); err != nil {
			return nil, err
		}
		if !p.grouped && hasAggregate(item.expr) {
			return nil, p.fail(item.expr, "The ORDER BY clause only allows aggregation if GROUP BY or SELECT list aggregation is present")
		}
	}
	return p, p.settleAll()
}

func hasAggregate(n *node) bool {
	return aggregates[n.op] || n.op == "COUNT(*)" || slices.ContainsFunc(n.args, hasAggregate)
}

// items expands * and names and types the SELECT list.
func (p *plan) items(all int) error {
	var items []selectItem
	for _, item := range p.s.items {
		if item.expr.op != "star" {
			items = append(items, item)
			continue
		}
		star, found := item.expr, false
		for slot := range p.tables {
			if len(star.path) > 1 || len(star.path) == 1 && !strings.EqualFold(star.path[0], p.s.from[slot].alias) {
				continue
			}
			found = true
			for column, f := range p.tables[slot].fields {
				if len(items) == maxOutput {
					return p.fail(star, "The simulator returns at most %d columns", maxOutput)
				}
				items = append(items, selectItem{&node{op: "column", pos: star.pos, kind: f.kind, slot: slot, index: p.tables[slot].use(column), path: []string{f.Name}}, f.Name})
			}
		}
		if !found {
			return p.fail(star, "* must follow a table of the FROM clause")
		}
	}
	if len(items) > maxOutput {
		return p.fail(items[maxOutput].expr, "The simulator returns at most %d columns", maxOutput)
	}
	anonymous, used := 0, map[string]bool{}
	for i := range items {
		n := items[i].expr
		if items[i].alias == "" && n.op == "name" {
			items[i].alias = n.path[len(n.path)-1]
		}
		if n.op != "column" {
			if err := p.resolve(n, scope{clause: "SELECT list", tables: all, aggregates: true}); err != nil {
				return err
			}
		}
		// The API names an expression f0_, f1_, ... and numbers a repeated name.
		name := items[i].alias
		if name == "" {
			name = "f" + decimal(anonymous) + "_"
			anonymous++
		}
		unique := name
		for number := 1; used[strings.ToLower(unique)]; number++ {
			unique = name + "_" + decimal(number)
		}
		used[strings.ToLower(unique)] = true
		p.schema = append(p.schema, field{Name: unique, Type: apiNames[n.kind], Mode: "NULLABLE", kind: max(n.kind, intKind)})
	}
	p.s.items = items
	return nil
}

// ordinal replaces an integer in GROUP BY or ORDER BY by the SELECT item.
func (p *plan) ordinal(n *node, clause string) error {
	if n.op != "literal" {
		return nil
	}
	if n.value.kind != intKind || n.value.n < 1 || n.value.n > int64(len(p.s.items)) {
		return p.fail(n, "%s accepts no literal but the number of a SELECT item, from 1 to %d", clause, len(p.s.items))
	}
	n.op, n.index = "item", int(n.value.n-1)
	n.kind = p.s.items[n.index].expr.kind
	return nil
}

func (p *plan) condition(n *node, sc scope) error {
	if err := p.resolve(n, sc); err != nil {
		return err
	}
	if n.kind != boolKind && n.kind != nullKind {
		return p.fail(n, "%s should return type BOOL, but returns type %s", sc.clause, sqlNames[n.kind])
	}
	return nil
}

func (p *plan) resolve(n *node, sc scope) error {
	switch {
	case n.op == "literal":
		n.kind = n.value.kind
		return nil
	case n.op == "item":
		return nil
	case n.op == "star":
		return p.fail(n, "* is only valid as an item of the SELECT list and in COUNT(*)")
	case n.op == "name":
		return p.lookup(n, sc)
	case n.op == "COUNT(*)" || aggregates[n.op]:
		if !sc.aggregates {
			return p.fail(n, "Aggregate function %s not allowed in %s", strings.TrimSuffix(n.op, "(*)"), sc.clause)
		}
		if sc.tables == 0 {
			return p.fail(n, "The simulator does not support an aggregate function in a query without a FROM clause")
		}
		sc = scope{clause: "an aggregate function", tables: sc.tables, items: sc.items, argument: true}
	}
	for _, arg := range n.args {
		if err := p.resolve(arg, sc); err != nil {
			return err
		}
	}
	return p.check(n)
}

func (p *plan) lookup(n *node, sc scope) error {
	name := n.path[len(n.path)-1]
	if sc.items && len(n.path) == 1 {
		found := -1
		for i, item := range p.s.items {
			if !strings.EqualFold(item.alias, name) {
				continue
			}
			if found >= 0 && !same(item.expr, p.s.items[found].expr) {
				return p.fail(n, "Column name %s is ambiguous", clip(name))
			}
			found = i
		}
		if found >= 0 && !sc.argument {
			n.op, n.index, n.kind = "item", found, p.s.items[found].expr.kind
			return nil
		}
		if found >= 0 {
			expr := p.s.items[found].expr
			if expr.op != "column" {
				return p.fail(n, "The simulator does not support the SELECT alias %s inside an aggregate function; to read a column of this name, write its table before it", clip(name))
			}
			n.op, n.kind, n.slot, n.index = expr.op, expr.kind, expr.slot, expr.index
			return nil
		}
	}
	matches, table := 0, false
	for slot, t := range p.tables[:sc.tables] {
		if len(n.path) == 2 && !strings.EqualFold(p.s.from[slot].alias, n.path[0]) {
			continue
		}
		table = true
		for column, f := range t.fields {
			if len(n.path) <= 2 && strings.EqualFold(f.Name, name) {
				if matches++; matches == 1 {
					n.op, n.kind, n.slot, n.index = "column", f.kind, slot, t.use(column)
				}
			}
		}
	}
	switch {
	case matches > 1:
		return p.fail(n, "Column name %s is ambiguous", clip(name))
	case matches == 1:
		return nil
	case len(n.path) == 2 && table:
		return p.fail(n, "Name %s not found inside %s", clip(name), clip(n.path[0]))
	}
	return p.fail(n, "Unrecognized name: %s", clip(n.path[0]))
}

// check gives an operator or function its type.
func (p *plan) check(n *node) error {
	kinds := make([]string, min(len(n.args), 8)) // before unify changes them
	for i := range kinds {
		kinds[i] = sqlNames[n.args[i].kind]
	}
	mismatch := func() error {
		return p.fail(n, "No signature of %s in the simulator for argument types: %s", n.op, strings.Join(kinds, ", "))
	}
	every := func(accepted ...kind) bool {
		return !slices.ContainsFunc(n.args, func(arg *node) bool { return arg.kind != nullKind && !slices.Contains(accepted, arg.kind) })
	}
	n.kind = boolKind
	switch n.op {
	case "AND", "OR", "NOT", "IS TRUE", "IS FALSE":
		if !every(boolKind) {
			return mismatch()
		}
	case "IS NULL":
	case "=", "!=", "<", "<=", ">", ">=", "BETWEEN", "IN":
		if _, same := unify(n.args); !same {
			return mismatch()
		}
	case "LIKE":
		if !every(stringKind) || slices.ContainsFunc(n.args, func(arg *node) bool { return arg.kind == nullKind }) {
			return mismatch()
		}
	case "+", "-", "*", "/":
		if !every(intKind, floatKind) {
			return mismatch()
		}
		n.kind, _ = unify(n.args)
		if n.kind = max(n.kind, intKind); n.op == "/" {
			n.kind = floatKind
			for i := range n.args {
				n.args[i] = toFloat(n.args[i])
			}
		}
	case "negate", "SUM", "AVG":
		if !every(intKind, floatKind) {
			return mismatch()
		}
		if n.kind = max(n.args[0].kind, intKind); n.op == "AVG" {
			n.kind = floatKind
		}
	case "MIN", "MAX":
		n.kind = max(n.args[0].kind, intKind)
	default: // COUNT
		n.kind = intKind
	}
	return nil
}

// unify brings operands to one type: INT64 becomes FLOAT64 beside a FLOAT64,
// and a string literal a DATE or TIMESTAMP beside one.
func unify(args []*node) (kind, bool) {
	common := nullKind
	for _, arg := range args {
		literal := arg.op == "literal" && arg.kind == stringKind
		switch {
		case common == nullKind || common == intKind && arg.kind == floatKind:
			common = arg.kind
		case arg.kind == nullKind || arg.kind == common || common == floatKind && arg.kind == intKind || literal:
		case common == stringKind:
			common = arg.kind
		default:
			return common, false
		}
	}
	for i, arg := range args {
		switch {
		case arg.kind == nullKind || arg.kind == common:
		case common == floatKind && arg.kind == intKind:
			args[i] = toFloat(arg)
		case arg.op != "literal" || !coerce(arg, common):
			return common, false
		}
	}
	return common, true
}

func toFloat(n *node) *node {
	if n.kind != intKind {
		return n
	}
	return &node{op: "float", pos: n.pos, kind: floatKind, args: []*node{n}}
}

// coerce turns a string literal into a DATE or TIMESTAMP literal.
func coerce(n *node, to kind) bool {
	var number int64
	ok := false
	switch {
	case n.value.kind != stringKind:
	case to == dateKind:
		number, ok = parseDay(n.value.s)
	case to == timestampKind:
		number, ok = parseMoment(n.value.s)
	}
	if ok {
		n.kind, n.value = to, value{kind: to, n: number}
	}
	return ok
}

func same(a, b *node) bool {
	return a == b || a.op == b.op && a.kind == b.kind && a.value == b.value && a.distinct == b.distinct && a.slot == b.slot && a.index == b.index &&
		len(a.args) == len(b.args) && slices.EqualFunc(a.args, b.args, same)
}

// settleAll makes every expression after the grouping read group keys and
// aggregates instead of rows, and every alias the expression that it names.
func (p *plan) settleAll() (err error) {
	for _, item := range p.s.items {
		output, err := p.settle(item.expr)
		if err != nil {
			return err
		}
		p.outputs = append(p.outputs, output)
	}
	if p.s.having != nil {
		if p.s.having, err = p.settle(p.s.having); err != nil {
			return err
		}
	}
	for i := range p.s.order {
		if p.s.order[i].expr, err = p.settle(p.s.order[i].expr); err != nil {
			return err
		}
	}
	return nil
}

func (p *plan) settle(n *node) (*node, error) {
	if n.op == "item" {
		return p.outputs[n.index], nil
	}
	if p.grouped {
		for i, key := range p.s.group {
			if same(n, key) {
				return &node{op: "key", kind: n.kind, index: i}, nil
			}
		}
		if aggregates[n.op] || n.op == "COUNT(*)" {
			at := slices.IndexFunc(p.aggregates, func(have *node) bool { return same(n, have) })
			if at < 0 {
				at = len(p.aggregates)
				p.aggregates = append(p.aggregates, n)
			}
			return &node{op: "aggregate", kind: n.kind, index: at}, nil
		}
		if n.op == "column" {
			return nil, p.fail(n, "An expression references column %s which is neither grouped nor aggregated", clip(n.path[len(n.path)-1]))
		}
	}
	for i, arg := range n.args {
		settled, err := p.settle(arg)
		if err != nil {
			return nil, err
		}
		n.args[i] = settled
	}
	return n, nil
}

// run is one execution.
type run struct {
	ctx         context.Context
	work, check int
	err         error // the first exhausted bound
}

func exceeded(message string) error {
	return &apiError{status: 400, reason: "resourcesExceeded", message: "Resources exceeded during query execution: " + message}
}

// spend accounts for work before it is done.
func (r *run) spend(units int) error {
	if r.work -= units; r.work < 0 && r.err == nil {
		r.err = exceeded("the query needs more evaluation steps than the simulator allows.")
	}
	if r.check -= units; r.check < 0 && r.err == nil {
		r.check = 1 << 16
		r.err = r.ctx.Err()
	}
	return r.err
}

// frame is what an expression reads: the current row of every table, or the
// keys and aggregates of a group.
type frame struct {
	rows       [maxTables][]value
	keys       []value
	aggregates []value
}

func (r *run) condition(n *node, f *frame) (bool, error) {
	if n == nil {
		return true, nil
	}
	v, err := r.eval(n, f)
	return v.n == 1, err
}

func (r *run) eval(n *node, f *frame) (value, error) {
	if err := r.spend(1); err != nil {
		return value{}, err
	}
	switch n.op {
	case "literal":
		return n.value, nil
	case "column":
		if row := f.rows[n.slot]; row != nil {
			return row[n.index], nil
		}
		return value{}, nil // of the row that LEFT JOIN did not find
	case "key":
		return f.keys[n.index], nil
	case "aggregate":
		return f.aggregates[n.index], nil
	case "AND", "OR":
		decisive, unknown := int64(0), false
		if n.op == "OR" {
			decisive = 1
		}
		for _, arg := range n.args {
			v, err := r.eval(arg, f)
			if err != nil || v.kind == boolKind && v.n == decisive {
				return v, err
			}
			unknown = unknown || v.kind == nullKind
		}
		if unknown {
			return value{}, nil
		}
		return value{kind: boolKind, n: 1 - decisive}, nil
	case "IN":
		return r.in(n, f)
	}
	var args [3]value
	for i, arg := range n.args {
		var err error
		if args[i], err = r.eval(arg, f); err != nil {
			return value{}, err
		}
	}
	a, b := args[0], args[1]
	switch n.op {
	case "IS NULL":
		return boolValue(a.kind == nullKind), nil
	case "IS TRUE":
		return boolValue(a.kind == boolKind && a.n == 1), nil
	case "IS FALSE":
		return boolValue(a.kind == boolKind && a.n == 0), nil
	case "BETWEEN": // x >= low AND x <= high
		low, err := r.compare(">=", a, b)
		if err != nil {
			return low, err
		}
		high, err := r.compare("<=", a, args[2])
		switch {
		case err != nil || low.kind == boolKind && low.n == 0:
			return low, err
		case low.kind == nullKind && high.n == 1:
			return low, nil
		}
		return high, nil
	}
	if a.kind == nullKind || len(n.args) > 1 && b.kind == nullKind {
		return value{}, nil
	}
	switch n.op {
	case "NOT":
		return boolValue(a.n == 0), nil
	case "float":
		return floatValue(float64(a.n)), nil
	case "negate":
		if a.kind == floatKind {
			return floatValue(-a.float()), nil
		}
		return integers("-", 0, a.n)
	case "LIKE":
		found, err := r.like(a.s, b.s)
		return boolValue(found), err
	case "+", "-", "*", "/":
		if a.kind == intKind {
			return integers(n.op, a.n, b.n)
		}
		return floats(n.op, a.float(), b.float())
	}
	return r.compare(n.op, a, b)
}

// compare applies a comparison operator. A comparison with NaN is false,
// except that NaN differs from everything.
func (r *run) compare(op string, a, b value) (value, error) {
	if a.kind == nullKind || b.kind == nullKind {
		return value{}, nil
	}
	if err := r.spend(min(len(a.s), len(b.s)) / 64); err != nil {
		return value{}, err
	}
	if a.kind == floatKind && (math.IsNaN(a.float()) || math.IsNaN(b.float())) {
		return boolValue(op == "!="), nil
	}
	order := compareValues(a, b)
	holds := order == 0
	switch op {
	case "!=":
		holds = order != 0
	case "<":
		holds = order < 0
	case "<=":
		holds = order <= 0
	case ">":
		holds = order > 0
	case ">=":
		holds = order >= 0
	}
	return boolValue(holds), nil
}

func (r *run) in(n *node, f *frame) (value, error) {
	left, err := r.eval(n.args[0], f)
	if err != nil || left.kind == nullKind {
		return value{}, err
	}
	result := boolValue(false)
	for _, arg := range n.args[1:] {
		v, err := r.eval(arg, f)
		if err != nil {
			return value{}, err
		}
		if v, err = r.compare("=", left, v); err != nil || v.n == 1 {
			return v, err
		}
		if v.kind == nullKind {
			result = v
		}
	}
	return result, nil
}

func invalidQuery(message string) error {
	return &apiError{status: 400, reason: "invalidQuery", message: message}
}

func integers(op string, a, b int64) (value, error) {
	var out int64
	ok := true
	switch op {
	case "+":
		out = a + b
		ok = (out > a) == (b > 0)
	case "-":
		out = a - b
		ok = (out < a) == (b > 0)
	default:
		high, low := bits.Mul64(magnitude(a), magnitude(b))
		out = a * b
		negative := (a < 0) != (b < 0)
		ok = high == 0 && (low <= math.MaxInt64 || negative && low == 1<<63)
	}
	if !ok {
		return value{}, invalidQuery("int64 overflow: " + decimal(a) + " " + op + " " + decimal(b))
	}
	return intValue(out), nil
}

func magnitude(n int64) uint64 {
	if n < 0 {
		return -uint64(n)
	}
	return uint64(n)
}

func floats(op string, a, b float64) (value, error) {
	var out float64
	switch op {
	case "+":
		out = a + b
	case "-":
		out = a - b
	case "*":
		out = a * b
	default:
		if b == 0 {
			return value{}, invalidQuery("division by zero: " + floatText(a) + " / " + floatText(b))
		}
		out = a / b
	}
	if finite(a) && finite(b) && !finite(out) {
		return value{}, invalidQuery("double overflow: " + floatText(a) + " " + op + " " + floatText(b))
	}
	return floatValue(out), nil
}

func finite(f float64) bool { return !math.IsInf(f, 0) && !math.IsNaN(f) }

// like matches % and _ without recursion: after a mismatch only the last %
// takes one more character.
func (r *run) like(text, pattern string) (bool, error) {
	if err := r.spend(len(pattern) / 8); err != nil {
		return false, err
	}
	const one, many = -1, -2
	var want []rune
	escaped := false
	for _, c := range pattern {
		switch {
		case escaped:
			escaped = false
		case c == '\\':
			escaped = true
			continue
		case c == '_':
			c = one
		case c == '%':
			c = many
		}
		want = append(want, c)
	}
	if escaped {
		return false, invalidQuery("LIKE pattern ends with a backslash")
	}
	at, next, star, retry := 0, 0, -1, 0
	for at < len(text) {
		if err := r.spend(1); err != nil {
			return false, err
		}
		c, size := utf8.DecodeRuneInString(text[at:])
		switch {
		case next < len(want) && want[next] == many:
			star, retry = next, at
			next++
		case next < len(want) && (want[next] == one || want[next] == c):
			next++
			at += size
		case star >= 0:
			_, size = utf8.DecodeRuneInString(text[retry:])
			retry += size
			at, next = retry, star+1
		default:
			return false, nil
		}
	}
	for next < len(want) && want[next] == many {
		next++
	}
	return next == len(want), nil
}

// aggregate is the state of one aggregate function in one group.
type aggregate struct {
	count     int64
	high, low uint64 // the 128-bit sum of integers
	sum       float64
	overflow  bool
	best      value
	seen      map[string]bool
}

func (r *run) add(n *node, a *aggregate, f *frame) error {
	if n.op == "COUNT(*)" {
		a.count++
		return r.spend(1)
	}
	v, err := r.eval(n.args[0], f)
	if err != nil || v.kind == nullKind {
		return err
	}
	if n.distinct {
		key, err := r.key(nil, v)
		if err != nil || a.seen[string(key)] {
			return err
		}
		if err := r.spend(100); err != nil { // the memory of the entry
			return err
		}
		if a.seen == nil {
			a.seen = map[string]bool{}
		}
		a.seen[string(key)] = true
	}
	a.count++
	switch {
	case n.op == "MIN" || n.op == "MAX":
		if err := r.spend(min(len(v.s), len(a.best.s)) / 64); err != nil {
			return err
		}
		switch {
		case a.count == 1 || v.kind == floatKind && math.IsNaN(v.float()):
			a.best = v
		case v.kind == floatKind && math.IsNaN(a.best.float()):
		case (compareValues(v, a.best) < 0) == (n.op == "MIN"):
			a.best = v
		}
	case v.kind == intKind:
		low, carry := bits.Add64(a.low, uint64(v.n), 0)
		a.low = low
		a.high += uint64(v.n>>63) + carry
	case v.kind == floatKind:
		sum := a.sum + v.float()
		a.overflow = a.overflow || finite(a.sum) && finite(v.float()) && !finite(sum)
		a.sum = sum
	}
	return nil
}

func (a *aggregate) result(n *node) (value, error) {
	fits := a.high == uint64(int64(a.low)>>63)
	switch {
	case n.op == "COUNT" || n.op == "COUNT(*)":
		return intValue(a.count), nil
	case a.count == 0:
		return value{}, nil
	case n.op == "MIN" || n.op == "MAX":
		return a.best, nil
	case a.overflow:
		return value{}, invalidQuery("double overflow in aggregate function " + n.op)
	case n.op == "SUM" && n.kind == intKind:
		if !fits {
			return value{}, invalidQuery("int64 overflow in aggregate function SUM")
		}
		return intValue(int64(a.low)), nil
	case n.op == "SUM":
		return floatValue(a.sum), nil
	case n.args[0].kind == floatKind:
		return floatValue(a.sum / float64(a.count)), nil
	case fits:
		return floatValue(float64(int64(a.low)) / float64(a.count)), nil
	}
	return floatValue((float64(int64(a.high))*0x1p64 + float64(a.low)) / float64(a.count)), nil
}

// key appends a value so that equal values, and only they, have equal keys. A
// long string is replaced by its hash, which bounds the memory of the keys.
func (r *run) key(key []byte, v value) ([]byte, error) {
	if err := r.spend(len(v.s) / 8); err != nil {
		return nil, err
	}
	key = append(key, byte(v.kind))
	if v.kind != stringKind {
		if v.kind == floatKind && v.float() == 0 {
			v.n = 0
		} else if v.kind == floatKind && math.IsNaN(v.float()) {
			v = value{kind: floatKind, n: int64(math.Float64bits(math.NaN()))}
		}
		return binary.BigEndian.AppendUint64(key, uint64(v.n)), nil
	}
	key = binary.BigEndian.AppendUint64(key, uint64(len(v.s)))
	if len(v.s) > 64 {
		sum := sha256.Sum256([]byte(v.s))
		return append(key, sum[:]...), nil
	}
	return append(key, v.s...), nil
}

// position is a row of the FROM clause: the row of every table, or -1.
type position [maxTables]int32

func (p *plan) load(at position, f *frame) {
	for slot, t := range p.tables {
		f.rows[slot] = nil
		if at[slot] >= 0 {
			f.rows[slot] = t.rows[at[slot]]
		}
	}
}

// execute returns the rows of the result.
func (p *plan) execute(ctx context.Context) ([][]value, error) {
	r := &run{ctx: ctx, work: maxWork}
	found, err := p.scan(r)
	if err != nil {
		return nil, err
	}
	count, load := len(found), func(i int, f *frame) { p.load(found[i], f) }
	if p.grouped {
		groups, err := p.gather(r, found)
		if err != nil {
			return nil, err
		}
		count, load = len(groups), func(i int, f *frame) { *f = groups[i] }
	}
	order := make([]int, count)
	for i := range order {
		order[i] = i
	}
	if len(p.s.order) > 0 {
		if err := p.sort(r, order, load); err != nil {
			return nil, err
		}
	}
	order = order[min(p.s.offset, int64(count)):]
	if p.s.limit >= 0 {
		order = order[:min(p.s.limit, int64(len(order)))]
	}
	if len(order) > maxResultRows {
		return nil, &apiError{status: 403, reason: "responseTooLarge", message: "The result has more than 10,000 rows, the limit of the simulator."}
	}
	rows, size, f := make([][]value, len(order)), 0, frame{}
	for i, at := range order {
		load(at, &f)
		rows[i] = make([]value, len(p.outputs))
		for column, output := range p.outputs {
			if rows[i][column], err = r.eval(output, &f); err != nil {
				return nil, err
			}
			if size += 8 + len(rows[i][column].s); size > maxResultSize {
				return nil, &apiError{status: 403, reason: "responseTooLarge", message: "The result is larger than 1 MiB, the limit of the simulator."}
			}
		}
	}
	return rows, nil
}

// scan joins the tables and applies WHERE.
func (p *plan) scan(r *run) ([]position, error) {
	found := []position{{-1, -1, -1, -1}}
	var f frame
	for slot, from := range p.s.from {
		rows := len(p.tables[slot].rows)
		if len(found)*rows > maxPairs {
			return nil, exceeded("a join compares more than 4,000,000 pairs of rows, the limit of the simulator.")
		}
		var joined []position
		for _, left := range found {
			matched := false
			for row := range rows {
				at := left
				at[slot] = int32(row)
				p.load(at, &f)
				match, err := r.condition(from.on, &f)
				if err != nil {
					return nil, err
				}
				if match {
					matched = true
					joined = append(joined, at)
				}
			}
			if from.outer && !matched {
				joined = append(joined, left)
			}
			if len(joined) > maxJoined {
				return nil, exceeded("a join returns more than 50,000 rows, the limit of the simulator.")
			}
		}
		found = joined
	}
	if p.s.where == nil {
		return found, nil
	}
	kept := found[:0]
	for _, at := range found {
		p.load(at, &f)
		match, err := r.condition(p.s.where, &f)
		if err != nil {
			return nil, err
		}
		if match {
			kept = append(kept, at)
		}
	}
	return kept, nil
}

// gather groups the rows, in the order in which the groups appear, and
// applies HAVING.
func (p *plan) gather(r *run, found []position) ([]frame, error) {
	type group struct {
		keys   []value
		states []aggregate
	}
	var groups []*group
	byKey := map[string]*group{}
	begin := func(keys []value) *group {
		g := &group{keys, make([]aggregate, len(p.aggregates))}
		groups = append(groups, g)
		return g
	}
	if len(p.s.group) == 0 {
		byKey[""] = begin(nil) // Without GROUP BY there is one group, even of no rows.
	}
	var f frame
	for _, at := range found {
		p.load(at, &f)
		keys, key := make([]value, len(p.s.group)), []byte{}
		for i, n := range p.s.group {
			var err error
			if keys[i], err = r.eval(n, &f); err == nil {
				key, err = r.key(key, keys[i])
			}
			if err != nil {
				return nil, err
			}
		}
		g := byKey[string(key)]
		if g == nil {
			if len(groups) == maxGroups || (len(groups)+1)*len(p.aggregates) > maxAggregated {
				return nil, exceeded("the query has more groups than the simulator allows.")
			}
			g = begin(keys)
			byKey[string(key)] = g
		}
		for i, n := range p.aggregates {
			if err := r.add(n, &g.states[i], &f); err != nil {
				return nil, err
			}
		}
	}
	var kept []frame
	for _, g := range groups {
		one := frame{keys: g.keys, aggregates: make([]value, len(p.aggregates))}
		for i, n := range p.aggregates {
			var err error
			if one.aggregates[i], err = g.states[i].result(n); err != nil {
				return nil, err
			}
		}
		match, err := r.condition(p.s.having, &one)
		if err != nil {
			return nil, err
		}
		if match {
			kept = append(kept, one)
		}
	}
	return kept, nil
}

func (p *plan) sort(r *run, order []int, load func(int, *frame)) error {
	keys := make([][]value, len(order))
	var f frame
	for i := range order {
		load(i, &f)
		keys[i] = make([]value, len(p.s.order))
		for column, item := range p.s.order {
			var err error
			if keys[i][column], err = r.eval(item.expr, &f); err != nil {
				return err
			}
		}
	}
	slices.SortStableFunc(order, func(a, b int) int {
		for column, item := range p.s.order {
			x, y := keys[a][column], keys[b][column]
			if r.spend(1+min(len(x.s), len(y.s))/64) != nil {
				return 0
			}
			switch {
			case x.kind == nullKind && y.kind == nullKind:
			case x.kind == nullKind || y.kind == nullKind:
				if (x.kind == nullKind) == item.nullsFirst {
					return -1
				}
				return 1
			default:
				if result := compareValues(x, y); result != 0 && item.descending {
					return -result
				} else if result != 0 {
					return result
				}
			}
		}
		return 0
	})
	return r.err
}
