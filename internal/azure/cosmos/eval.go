package cosmos

import (
	"cmp"
	"context"
	"crypto/sha256"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// The bounds of the work for one page. A step is a term of an expression, a
// comparison, or a byte that is read, compared or made.
const (
	maxWork = 200_000_000
	maxTime = 5 * time.Second // the limit of Azure for one operation
	maxKept = 64 << 20        // bytes that wait for ORDER BY, GROUP BY and DISTINCT
	maxMade = 64 << 20        // bytes that expressions make from one document
	place   = 64              // bytes for one value in a list that grows, with a small value in it
)

// evaluator answers one query. All that it does takes from the same limits,
// and after the first error every loop ends.
type evaluator struct {
	ctx              context.Context
	deadline, now    time.Time
	work, kept, made int // what is left
	err              error
	exhausted        bool // err is about time or work, so a page can end here
	main             *query
	parameters       *object
	vars             []any // the document, and the values of the aliases
	group            *group
	// documents calls a function for each document, which it puts in vars[0].
	documents func(func() bool) bool
}

// encoded is the JSON of a result that waits for ORDER BY.
type encoded []byte

func (ev *evaluator) fail(format string, values ...any) {
	if ev.err == nil {
		ev.err = bad(format, values...)
	}
}

// spend takes steps. It is false when the query must end.
func (ev *evaluator) spend(steps int) bool {
	before := ev.work
	if ev.work -= steps; ev.err != nil || before>>16 == ev.work>>16 {
		return ev.err == nil
	}
	switch {
	case ev.ctx.Err() != nil:
		ev.err = ev.ctx.Err()
	case ev.work < 0:
		ev.fail("The query takes more than 200 million steps for a page, the limit of the simulator.")
		ev.exhausted = true
	case time.Now().After(ev.deadline):
		ev.err = because("RequestTimeout", "The query takes longer than 5 seconds.")
		ev.exhausted = true
	}
	return ev.err == nil
}

// keep takes memory that waits, and gives it back when bytes is negative. own
// is the sum of what one query keeps, which it gives back at its end.
func (ev *evaluator) keep(own *int, bytes int) bool {
	*own += bytes
	if ev.kept -= bytes; ev.kept < 0 {
		ev.fail("The query keeps more than 64 MiB for ORDER BY, GROUP BY or DISTINCT, the limit of the simulator.")
	}
	return ev.spend(1)
}

// make takes memory for a value, before the value is made.
func (ev *evaluator) make(bytes int) bool {
	if ev.made -= bytes; ev.made < 0 {
		ev.fail("The expressions make more than 64 MiB from one document, the limit of the simulator.")
	}
	return ev.spend(bytes)
}

// encode is the JSON of a result.
func (ev *evaluator) encode(v any, sorted bool) []byte {
	if done, ok := v.(encoded); ok {
		return done
	}
	e := encoder{limit: maxPageBytes, sorted: sorted}
	e.value(v)
	if e.over() {
		ev.fail("A result of the query is larger than 4 MiB.")
	}
	ev.spend(len(e.data))
	return e.data
}

// run calls emit for each result of the query. It is false when emit was false
// or the query must end.
func (ev *evaluator) run(q *query, emit func(any) bool) bool {
	own := 0
	defer func() { ev.kept += own }()
	skip, left := ev.count(q.offset, 0), ev.count(q.limit, ev.count(q.top, math.MaxInt))
	more := ev.err == nil
	if left == 0 {
		return more
	}
	deliver := func(v any) bool {
		if skip > 0 {
			skip--
			return true
		}
		left--
		more = emit(v)
		return more && left > 0
	}
	type row struct {
		keys  []any
		value any
		size  int
		place int
	}
	var held []row
	seen := map[[sha256.Size]byte]struct{}{}
	result := func() bool {
		v := ev.eval(q.output)
		if !exists(v) || ev.err != nil {
			return ev.err == nil
		}
		if q.distinct {
			sum := sha256.Sum256(ev.encode(v, true))
			if _, again := seen[sum]; again || !ev.keep(&own, 4*len(sum)) {
				return ev.err == nil
			}
			seen[sum] = struct{}{}
		}
		if len(q.order) == 0 {
			return deliver(v)
		}
		r := row{value: v, size: 128, place: len(held)}
		for _, key := range q.order {
			k := ev.eval(key.expr)
			if ev.spend(length(k)); rank(k) >= rankArray {
				k = ranked(rank(k))
			}
			r.keys, r.size = append(r.keys, detach(k)), r.size+32+length(k)
		}
		if q == ev.main {
			data := ev.encode(v, false)
			r.value, r.size = encoded(data), r.size+cap(data)
		}
		held = append(held, r)
		return ev.keep(&own, r.size)
	}
	if q.grouped {
		ev.groups(q, &own, result)
	} else {
		ev.rows(q, result)
	}
	slices.SortFunc(held, func(a, b row) int {
		for i, key := range q.order {
			n := ev.order(a.keys[i], b.keys[i])
			if key.descending {
				n = -n
			}
			if n != 0 {
				return n
			}
		}
		return a.place - b.place
	})
	for _, r := range held {
		if !ev.keep(&own, -r.size) || !deliver(r.value) {
			break
		}
	}
	return more && ev.err == nil
}

// count is the number of a TOP, OFFSET or LIMIT clause.
func (ev *evaluator) count(e *expr, absent int) int {
	if e == nil {
		return absent
	}
	n, ok := whole(ev.eval(e))
	if !ok || n < 0 {
		ev.fail("TOP, OFFSET and LIMIT need a whole number that is not negative.")
	}
	return n
}

// rows calls each for every combination of the sources that WHERE allows.
func (ev *evaluator) rows(q *query, each func() bool) bool {
	if q == ev.main && len(q.from) > 0 && q.from[0].path != nil {
		return ev.documents(func() bool { return ev.join(q, 0, each) })
	}
	return ev.join(q, 0, each)
}

func (ev *evaluator) join(q *query, i int, each func() bool) bool {
	if i == len(q.from) {
		if q.where != nil && ev.eval(q.where) != any(true) {
			return ev.err == nil
		}
		return ev.err == nil && each()
	}
	s := q.from[i]
	next := func(v any) bool {
		ev.vars[s.slot] = v
		return ev.spend(1) && ev.join(q, i+1, each)
	}
	if s.each {
		one := next
		next = func(v any) bool {
			list, _ := v.([]any)
			for _, item := range list {
				if !one(item) {
					return false
				}
			}
			return ev.err == nil
		}
	}
	if s.query != nil {
		return ev.run(s.query, next)
	}
	v := ev.eval(s.path)
	if v == any(undefined{}) {
		return ev.err == nil
	}
	return next(v)
}

// group is one group of GROUP BY, or all rows without it.
type group struct {
	keys    []any
	results []accumulator
}

type accumulator struct {
	count int
	sum   float64
	best  any
	wrong bool // it had a value that the function does not take
}

var aggregateNames = []string{"AVG", "COUNT", "MAX", "MIN", "SUM"}

// groups calls each for every group, in the order of their first rows.
func (ev *evaluator) groups(q *query, own *int, each func() bool) {
	found, all := map[string]*group{}, []*group{}
	add := func(text string, keys []any, size int) *group {
		g := &group{}
		if ev.keep(own, 256+2*len(text)+size+64*len(q.aggregates)) {
			for _, key := range keys {
				g.keys = append(g.keys, detach(key))
			}
			g.results = make([]accumulator, len(q.aggregates))
			found[text], all = g, append(all, g)
		}
		return g
	}
	if len(q.group) == 0 {
		add("", nil, 0)
	}
	ev.rows(q, func() bool {
		text, keys, size := []byte{}, make([]any, len(q.group)), 0
		for i, e := range q.group {
			if keys[i] = ev.eval(e); exists(keys[i]) {
				data := ev.encode(keys[i], true)
				if text = append(text, data...); rank(keys[i]) >= rankArray {
					size += 16 * len(data) // such a value takes more than its text
				}
			}
			text = append(text, ',')
		}
		g := found[string(text)]
		if g == nil {
			g = add(string(text), keys, size)
		}
		for i, e := range q.aggregates {
			if ev.err != nil {
				return false
			}
			ev.add(own, &g.results[i], e.name, ev.eval(e.args[0]))
		}
		return ev.err == nil
	})
	for _, g := range all {
		if ev.group = g; !ev.spend(1) || !each() {
			return
		}
	}
}

func (ev *evaluator) add(own *int, a *accumulator, name string, v any) {
	if v == any(undefined{}) {
		return
	}
	a.count++
	switch name {
	case "SUM", "AVG":
		n, ok := v.(float64)
		a.sum, a.wrong = a.sum+n, a.wrong || !ok
	case "MIN", "MAX":
		if rank(v) >= rankArray {
			a.wrong = true
			return
		}
		n := 0
		if a.count > 1 {
			n = ev.order(v, a.best)
		}
		if a.count == 1 || name == "MIN" && n < 0 || name == "MAX" && n > 0 {
			ev.spend(length(v))
			ev.keep(own, length(v)-length(a.best))
			a.best = detach(v)
		}
	}
}

func (a *accumulator) result(name string) any {
	switch {
	case name == "COUNT":
		return float64(a.count)
	case a.wrong || a.count == 0 && name != "SUM":
		return undefined{}
	case name == "SUM":
		return a.sum
	case name == "AVG":
		return a.sum / float64(a.count)
	}
	return a.best
}

// detach copies a value that is kept. A part of a text would otherwise keep the
// whole text in memory.
func detach(v any) any {
	switch v := v.(type) {
	case string:
		return strings.Clone(v)
	case []any:
		list := make([]any, len(v))
		for i, item := range v {
			list[i] = detach(item)
		}
		return list
	case *object:
		o := &object{}
		for i, name := range v.names {
			o.add(strings.Clone(name), detach(v.values[i]))
		}
		return o
	}
	return v
}

// length is the number of bytes of a text and of items of an array.
func length(v any) int {
	switch v := v.(type) {
	case string:
		return len(v)
	case []any:
		return len(v)
	}
	return 0
}

// whole is a number without a fraction, limited to the range of 32 bits, which
// is more than any position in a value.
func whole(v any) (int, bool) {
	n, ok := v.(float64)
	if !ok || n != math.Trunc(n) {
		return 0, false
	}
	return int(max(math.MinInt32, min(n, math.MaxInt32))), true
}

// order compares two values in the order of ORDER BY. Arrays are equal to each
// other in it, and so are objects.
func (ev *evaluator) order(a, b any) int {
	if !ev.spend(1) {
		return 0
	}
	if n := cmp.Compare(rank(a), rank(b)); n != 0 {
		return n
	}
	switch a := a.(type) {
	case bool:
		if b, _ := b.(bool); a != b {
			if a {
				return 1
			}
			return -1
		}
	case float64:
		b, _ := b.(float64)
		return cmp.Compare(a, b)
	case string:
		b, _ := b.(string)
		ev.spend(min(len(a), len(b)))
		return strings.Compare(a, b)
	}
	return 0
}

func (ev *evaluator) equal(a, b any) bool {
	if !ev.spend(1) {
		return false
	}
	switch a := a.(type) {
	case string:
		b, ok := b.(string)
		return ok && len(a) == len(b) && ev.spend(len(a)) && a == b
	case []any:
		b, ok := b.([]any)
		return ok && slices.EqualFunc(a, b, ev.equal)
	case *object:
		b, ok := b.(*object)
		return ok && len(a.names) == len(b.names) && ev.within(a, b)
	}
	return a == b
}

// within tells whether b has all members of a.
func (ev *evaluator) within(a, b *object) bool {
	for i, name := range a.names {
		if !ev.spend(len(name)) || !ev.equal(a.values[i], b.get(name)) {
			return false
		}
	}
	return true
}

func (ev *evaluator) compare(op string, a, b any) any {
	kind := rank(a)
	if kind != rank(b) || kind == 0 || kind >= rankArray && op != "=" {
		return undefined{}
	}
	switch op {
	case "=":
		return ev.equal(a, b)
	case "!=":
		return !ev.equal(a, b)
	}
	if a != a || b != b { // NaN is not before or after a number
		return false
	}
	n := ev.order(a, b)
	switch op {
	case "<":
		return n < 0
	case "<=":
		return n <= 0
	case ">":
		return n > 0
	}
	return n >= 0
}

func not(v any) any {
	if b, ok := v.(bool); ok {
		return !b
	}
	return undefined{}
}

// both is AND of three-valued logic: false wins, then what is undefined.
func both(a, b any) any {
	switch {
	case a == any(false) || b == any(false):
		return false
	case a == any(true) && b == any(true):
		return true
	}
	return undefined{}
}

func (ev *evaluator) eval(e *expr) any {
	if !ev.spend(1) {
		return undefined{}
	}
	switch e.op {
	case "constant":
		return e.value
	case "name":
		return ev.vars[e.slot]
	case "parameter":
		return ev.parameters.get(e.name)
	case "key":
		return ev.group.keys[e.slot]
	case "aggregate":
		return ev.group.results[e.slot].result(e.name)
	case "subquery", "EXISTS", "ARRAY":
		return ev.subquery(e)
	case "array":
		if !ev.make(24 + place/2*len(e.args)) {
			return undefined{}
		}
		list := make([]any, 0, len(e.args))
		for _, arg := range e.args {
			if v := ev.eval(arg); exists(v) {
				list = append(list, v)
			}
		}
		return list
	case "object":
		if !ev.make(place + 2*place*len(e.args)) {
			return undefined{}
		}
		o := &object{}
		for i, arg := range e.args {
			if v := ev.eval(arg); exists(v) && ev.spend(len(e.names[i])) {
				o.add(e.names[i], v)
			}
		}
		return o
	case "call":
		return ev.call(e)
	case "choose":
		if ev.eval(e.args[0]) == any(true) {
			return ev.eval(e.args[1])
		}
		return ev.eval(e.args[2])
	case "LIKE":
		return ev.like(e)
	}

	a := ev.eval(e.args[0])
	switch e.op { // what does not always need the second operand
	case "NOT":
		return not(a)
	case "sign-":
		return numeric(a, func(n float64) float64 { return -n })
	case "sign+":
		return numeric(a, func(n float64) float64 { return n })
	case "sign~":
		return numeric(a, func(n float64) float64 { return float64(^int32(bits(n))) })
	case "??":
		if a != any(undefined{}) {
			return a
		}
		return ev.eval(e.args[1])
	case "AND":
		if a == any(false) {
			return false
		}
		return both(a, ev.eval(e.args[1]))
	case "OR":
		if a == any(true) {
			return true
		}
		return not(both(not(a), not(ev.eval(e.args[1]))))
	case "IN":
		return ev.in(a, e.args[1:])
	}

	b := ev.eval(e.args[1])
	switch e.op {
	case "member":
		ev.spend(length(b))
		return member(a, b)
	case "BETWEEN":
		return both(ev.compare(">=", a, b), ev.compare("<=", a, ev.eval(e.args[2])))
	case "||":
		return ev.concat([]any{a, b})
	case "=", "!=", "<", "<=", ">", ">=":
		return ev.compare(e.op, a, b)
	}
	x, first := a.(float64)
	y, second := b.(float64)
	if !first || !second {
		return undefined{}
	}
	return arithmetic(e.op, x, y)
}

// member is a property of an object or an element of an array.
func member(v, key any) any {
	switch v := v.(type) {
	case *object:
		if name, ok := key.(string); ok {
			return v.get(name)
		}
	case []any:
		if i, ok := whole(key); ok && i >= 0 && i < len(v) {
			return v[i]
		}
	}
	return undefined{}
}

func numeric(v any, f func(float64) float64) any {
	if n, ok := v.(float64); ok {
		return f(n)
	}
	return undefined{}
}

// bits are the 32 bits of a number for a bitwise operator, as in JavaScript.
func bits(n float64) uint32 {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return 0
	}
	return uint32(int64(math.Mod(math.Trunc(n), 1<<32)))
}

func arithmetic(op string, a, b float64) any {
	switch op {
	case "+":
		return a + b
	case "-":
		return a - b
	case "*":
		return a * b
	case "/":
		return a / b
	case "%":
		return math.Mod(a, b)
	case "&":
		return float64(int32(bits(a) & bits(b)))
	case "|":
		return float64(int32(bits(a) | bits(b)))
	case "^":
		return float64(int32(bits(a) ^ bits(b)))
	case "<<":
		return float64(int32(bits(a) << (bits(b) & 31)))
	case ">>":
		return float64(int32(bits(a)) >> (bits(b) & 31))
	case ">>>":
		return float64(bits(a) >> (bits(b) & 31))
	}
	return undefined{}
}

func (ev *evaluator) in(v any, list []*expr) any {
	if v == any(undefined{}) {
		return v
	}
	for _, e := range list {
		if ev.compare("=", v, ev.eval(e)) == any(true) {
			return true
		}
	}
	return false
}

func (ev *evaluator) subquery(e *expr) any {
	list := []any{}
	ev.run(e.query, func(v any) bool {
		if e.op == "subquery" && len(list) == 1 {
			ev.fail("A subquery that stands for one value has more than one result.")
			return false
		}
		list = append(list, v)
		return ev.make(place) && e.op != "EXISTS"
	})
	switch {
	case ev.err != nil:
		return undefined{}
	case e.op == "ARRAY":
		return list
	case e.op == "EXISTS":
		return len(list) > 0
	case len(list) == 0:
		return undefined{}
	}
	return list[0]
}

func (ev *evaluator) call(e *expr) any {
	args := make([]any, len(e.args))
	for i, arg := range e.args {
		args[i] = ev.eval(arg)
		if args[i] == any(undefined{}) && !e.call.any {
			return undefined{}
		}
		ev.spend(length(args[i]))
	}
	if ev.err != nil {
		return undefined{}
	}
	return e.call.eval(ev, args)
}

func (ev *evaluator) concat(args []any) any {
	texts, size := make([]string, len(args)), 0
	for i, arg := range args {
		text, ok := arg.(string)
		if !ok {
			return undefined{}
		}
		texts[i], size = text, size+len(text)
	}
	if !ev.make(16 + size) {
		return undefined{}
	}
	return strings.Join(texts, "")
}

// wildcard is one part of a pattern of LIKE.
type wildcard struct {
	many bool   // %
	any  bool   // _
	not  bool   // [^
	set  []rune // the first and the last character of each range
}

func (ev *evaluator) like(e *expr) any {
	args := make([]string, 3)
	for i, arg := range e.args {
		text, ok := ev.eval(arg).(string)
		if !ok {
			return undefined{}
		}
		args[i] = text
	}
	if len(e.args) == 3 && utf8.RuneCountInString(args[2]) != 1 {
		ev.fail("ESCAPE needs a text of one character.")
	}
	if !ev.make(64 * len(args[1])) {
		return undefined{}
	}
	parts, ok := wildcards(args[1], args[2])
	if !ok {
		return undefined{}
	}
	return ev.matches(args[0], parts)
}

// wildcards reads a pattern. It is false for a [ without its ].
func wildcards(pattern, escape string) ([]wildcard, bool) {
	parts := []wildcard{}
	for pattern != "" {
		c, quoted, rest := character(pattern, escape)
		pattern = rest
		switch {
		case quoted || c != '%' && c != '_' && c != '[':
			parts = append(parts, wildcard{set: []rune{c, c}})
			continue
		case c != '[':
			parts = append(parts, wildcard{many: c == '%', any: c == '_'})
			continue
		}
		part := wildcard{not: strings.HasPrefix(pattern, "^")}
		pattern = strings.TrimPrefix(pattern, "^")
		for ranged := false; ; {
			if pattern == "" {
				return nil, false
			}
			c, quoted, rest = character(pattern, escape)
			pattern = rest
			if c == ']' && !quoted {
				break
			}
			if ranged {
				part.set[len(part.set)-1], ranged = c, false
				continue
			}
			if c == '-' && !quoted && len(part.set) > 0 && pattern != "" && pattern[0] != ']' {
				ranged = true
				continue
			}
			part.set = append(part.set, c, c)
		}
		parts = append(parts, part)
	}
	return parts, true
}

// character takes one character from the pattern, and the one after it when
// it is the escape character.
func character(pattern, escape string) (c rune, quoted bool, rest string) {
	if escape != "" && strings.HasPrefix(pattern, escape) && len(pattern) > len(escape) {
		pattern, quoted = pattern[len(escape):], true
	}
	c, size := utf8.DecodeRuneInString(pattern)
	return c, quoted, pattern[size:]
}

func (ev *evaluator) matches(text string, parts []wildcard) any {
	at, part := 0, 0
	many, mark := -1, 0 // the last % and the text after what it stands for
	for at < len(text) {
		if !ev.spend(1) {
			return undefined{}
		}
		c, size := utf8.DecodeRuneInString(text[at:])
		switch {
		case part < len(parts) && parts[part].many:
			many, mark = part, at
			part++
		case part < len(parts) && ev.fits(parts[part], c):
			at, part = at+size, part+1
		case many >= 0:
			_, size := utf8.DecodeRuneInString(text[mark:])
			mark += size
			at, part = mark, many+1
		default:
			return false
		}
	}
	for part < len(parts) && parts[part].many {
		part++
	}
	return part == len(parts)
}

func (ev *evaluator) fits(w wildcard, c rune) bool {
	if w.any {
		return true
	}
	ev.spend(len(w.set))
	for i := 0; i < len(w.set); i += 2 {
		if c >= w.set[i] && c <= w.set[i+1] {
			return !w.not
		}
	}
	return w.not
}
