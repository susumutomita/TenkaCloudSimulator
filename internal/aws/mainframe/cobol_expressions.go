package mainframe

import (
	"bytes"
	"math/big"
	"strings"
)

// expression is an operand, or an operator with two expressions.
type expression struct {
	operator    string
	left, right *expression
	operand     *operand
	decimals    int  // the most of an operand that is neither a divisor nor an exponent
	inexact     bool // divides or raises to a power
}

// term is an intermediate result with the digits that are reserved for it. A
// nil number is a size error, such as a division by zero.
type term struct {
	number          *big.Rat
	whole, decimals int
	constant        bool // made of literals only
}

type condition func(*machine) bool

// must turns a size error into an abend where no ON SIZE ERROR can take it.
func must(n *big.Rat) *big.Rat {
	if n == nil {
		raise("S0CB", "A number is divided by zero, or an intermediate result is too large.")
	}
	return n
}

func (p *parser) deeper() func() {
	if p.depth++; p.depth > 100 {
		refuse(p.peek().at, "The program is nested too deeply here.")
	}
	return func() { p.depth-- }
}

func (p *parser) arithmetic() *expression {
	left := p.product()
	for p.is("+", "-") {
		operator := p.next().text
		left = combine(operator, left, p.product())
	}
	return left
}

func (p *parser) product() *expression {
	left := p.power()
	for p.is("*", "/") {
		operator := p.next().text
		left = combine(operator, left, p.power())
	}
	return left
}

func (p *parser) power() *expression {
	left := p.factor()
	for p.accept("**") {
		exponent := p.factor()
		if exponent.decimals > 0 || exponent.inexact {
			p.lacks("exponents that are not whole numbers, for which COBOL computes in floating point")
		}
		left = combine("**", left, exponent)
	}
	return left
}

func (p *parser) factor() *expression {
	defer p.deeper()()
	switch {
	case p.accept("-"):
		return combine("-", (&operand{literal: figuratives["ZERO"]}).alone(), p.factor())
	case p.accept("+"):
		return p.factor()
	case p.accept("("):
		inner := p.arithmetic()
		p.expect(")")
		return inner
	case p.is("FUNCTION"):
		p.lacks("intrinsic functions")
	}
	return p.numericOperand().alone()
}

// alone is an expression of nothing but the operand.
func (o *operand) alone() *expression {
	if o.ref != nil {
		return &expression{operand: o, decimals: o.ref.it.scale}
	}
	return &expression{operand: o, decimals: o.literal.scale}
}

func combine(operator string, left, right *expression) *expression {
	e := &expression{operator: operator, left: left, right: right, decimals: left.decimals, inexact: left.inexact || right.inexact}
	if operator == "/" || operator == "**" {
		e.inexact = true
	} else {
		e.decimals = max(left.decimals, right.decimals)
	}
	return e
}

func (o *operand) number(m *machine) *big.Rat { return o.get(m).number }

func (o *operand) term(m *machine) term {
	v := o.get(m)
	return term{v.number, v.digits - v.scale, v.scale, o.ref == nil && o.compute == nil}
}

// compute runs the operations. dmax is the number of decimals that the whole
// statement needs, which decides how many an intermediate result keeps.
func (e *expression) compute(m *machine, dmax int) term {
	if e.operand != nil {
		return e.operand.term(m)
	}
	return operate(m, e.operator, e.left.compute(m, dmax), e.right.compute(m, dmax), dmax)
}

// value computes an expression that stands for itself, such as a subscript.
func (e *expression) value(m *machine) *big.Rat { return must(e.compute(m, e.decimals).number) }

// maxDigits is what IBM Enterprise COBOL keeps of a fixed-point intermediate
// result with its default option ARITH(COMPAT).
const maxDigits = 30

// operate computes one intermediate result and cuts it to the decimals that
// "Fixed-point data and intermediate results" in the Programming Guide of IBM
// Enterprise COBOL gives it: 1 / 3 * 3 is 0.99 where the statement needs two.
func operate(m *machine, operator string, a, b term, dmax int) term {
	m.spend(1)
	if a.number == nil || b.number == nil {
		return term{}
	}
	out := term{new(big.Rat), max(a.whole, b.whole) + 1, max(a.decimals, b.decimals), a.constant && b.constant}
	switch operator {
	case "+":
		out.number.Add(a.number, b.number)
	case "-":
		out.number.Sub(a.number, b.number)
	case "*":
		out.number.Mul(a.number, b.number)
		out.whole, out.decimals = a.whole+b.whole, a.decimals+b.decimals
	case "/":
		if b.number.Sign() == 0 {
			return term{}
		}
		out.number.Quo(a.number, b.number)
		out.whole, out.decimals = a.whole+b.decimals, max(a.decimals-b.decimals, dmax)
	default:
		if b.number.Num().CmpAbs(big.NewInt(200)) > 0 {
			raise("U4038", "The simulator raises numbers to powers from -200 to 200 only.")
		}
		times := int(new(big.Int).Abs(b.number.Num()).Int64())
		if a.number.Sign() == 0 && b.number.Sign() <= 0 {
			return term{}
		}
		out.number.SetInt64(1)
		for range times {
			// The digits of the product decide what the next multiplication costs.
			m.spend(1 + out.number.Num().BitLen()/64 + out.number.Denom().BitLen()/64)
			out.number.Mul(out.number, a.number)
		}
		out.whole, out.decimals = a.whole*times, a.decimals*times
		if a.constant {
			out.whole = len(strings.TrimLeft(new(big.Int).Quo(out.number.Num(), out.number.Denom()).Text(10), "-0"))
		}
		// A power keeps all its digits where the exponent is a literal and they fit.
		if total := out.whole + out.decimals; !b.constant || total > maxDigits || total == maxDigits && (a.whole+a.decimals)%2 == 0 {
			out.whole, out.decimals = maxDigits-dmax, dmax
		}
	}
	switch {
	case out.whole+out.decimals <= maxDigits || out.decimals <= dmax:
	case out.whole+dmax <= maxDigits:
		out.decimals = maxDigits - out.whole
	default:
		out.decimals = dmax
	}
	digits, lost := fit(out.number, maxDigits, out.decimals, false)
	if lost {
		raise("U4038", "An intermediate result has more than %d digits. COBOL would go on without the first ones.", maxDigits)
	}
	out.number = scaled(digits, out.decimals)
	if operator == "**" && b.number.Sign() < 0 {
		return operate(m, "/", term{whole(1), 1, 0, true}, out, dmax)
	}
	return out
}

// condition reads a whole condition. last is the subject and the relation that
// an abbreviated condition such as A = 1 OR 2 repeats.
type lastRelation struct {
	subject  *operand
	operator string
}

func (p *parser) condition() condition { return p.disjunction(&lastRelation{}) }

func (p *parser) disjunction(last *lastRelation) condition {
	left := p.conjunction(last)
	for p.accept("OR") {
		a, b := left, p.conjunction(last)
		left = func(m *machine) bool { return a(m) || b(m) }
	}
	return left
}

func (p *parser) conjunction(last *lastRelation) condition {
	left := p.negation(last)
	for p.accept("AND") {
		a, b := left, p.negation(last)
		left = func(m *machine) bool { return a(m) && b(m) }
	}
	return left
}

func (p *parser) negation(last *lastRelation) condition {
	defer p.deeper()()
	if p.is("NOT") && last.subject != nil && relationWords[p.ahead(1).text] {
		return p.relation(last.subject, last)
	}
	if p.accept("NOT") {
		inner := p.negation(last)
		return func(m *machine) bool { return !inner(m) }
	}
	if relationWords[p.peek().text] && p.peek().kind != textToken && last.subject != nil {
		return p.relation(last.subject, last)
	}
	if test := p.named(); test != nil {
		return test
	}
	if !p.is("(") {
		return p.comparison(last)
	}
	// A parenthesis opens a condition or an arithmetic expression. The second
	// reading is tried first, because only it can be recognized by its end.
	start, depth := p.pos, p.depth
	var test condition
	within := *last
	if caught(func() { test = p.comparison(&within) }) == nil {
		*last = within
		return test
	}
	p.pos, p.depth = start, depth
	p.expect("(")
	inner := p.disjunction(&lastRelation{})
	p.expect(")")
	return inner
}

// named reads a condition-name, or returns nil when the next word is none.
func (p *parser) named() condition {
	name := p.peek()
	found := p.conditions[name.text]
	if name.kind != wordToken || len(found) == 0 {
		return nil
	}
	c, r := p.conditionReference()
	subject := &operand{at: name.at, ref: r}
	return func(m *machine) bool {
		actual := subject.get(m)
		for _, pair := range c.values {
			if pair[1] == nil && compare(m, actual, pair[0].literal) == 0 ||
				pair[1] != nil && compare(m, actual, pair[0].literal) >= 0 && compare(m, actual, pair[1].literal) <= 0 {
				return true
			}
		}
		return false
	}
}

func (p *parser) conditionReference() (*conditionName, *reference) {
	name := p.name()
	found := p.conditions[name.text]
	if len(found) == 0 {
		refuse(name.at, "%s is not a condition-name.", name.text)
	}
	var groups []string
	for p.accept("OF", "IN") {
		groups = append(groups, p.name().text)
	}
	if len(found) > 1 || len(groups) > 0 {
		refuse(name.at, "The simulator does not support qualified condition-names; give %s a name of its own.", name.text)
	}
	of := found[0].of
	r := &reference{it: of, at: name.at}
	for it := of; it != nil; it = it.parent {
		if it.occurs > 0 {
			r.tables = append([]*item{it}, r.tables...)
		}
	}
	p.subscripts(r)
	return found[0], r
}

var relationWords = map[string]bool{"IS": true, "=": true, "<": true, ">": true, "<=": true, ">=": true, "<>": true, "EQUAL": true, "GREATER": true, "LESS": true}

// comparison reads operand relation operand, or a class or sign condition.
func (p *parser) comparison(last *lastRelation) condition {
	subject := p.side()
	if !p.is("NOT") && !relationWords[p.peek().text] && !p.is("NUMERIC", "ALPHABETIC", "POSITIVE", "NEGATIVE", "ZERO") {
		if last.subject == nil {
			p.wrong("A comparison is expected")
		}
		return explicit(last.subject, last.operator, subject) // abbreviated: the subject and the relation go on
	}
	return p.relation(subject, last)
}

// side reads one side of a relation: text, or an arithmetic expression.
func (p *parser) side() *operand {
	start := p.pos
	if p.operandAhead() {
		o := p.operand()
		if !p.is("+", "-", "*", "/", "**") {
			return o
		}
		p.pos = start
	}
	at := p.peek().at
	e := p.arithmetic()
	return &operand{at: at, compute: e, dmax: e.decimals}
}

func (p *parser) relation(subject *operand, last *lastRelation) condition {
	p.accept("IS")
	negated := p.accept("NOT")
	var test condition
	switch {
	case p.accept("NUMERIC"):
		if subject.ref == nil {
			refuse(subject.at, "NUMERIC tests a data item.")
		}
		test = func(m *machine) bool { return subject.ref.isNumber(m) }
	case p.accept("ALPHABETIC"):
		if subject.ref == nil || subject.numeric() {
			refuse(subject.at, "ALPHABETIC tests a text item.")
		}
		test = func(m *machine) bool {
			return len(bytes.Trim(subject.get(m).data, " ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz")) == 0
		}
	case p.is("POSITIVE", "NEGATIVE", "ZERO"):
		word := p.next().text
		if !subject.numeric() {
			refuse(subject.at, "%s tests a number.", word)
		}
		sign := map[string]int{"POSITIVE": 1, "NEGATIVE": -1}[word]
		test = func(m *machine) bool { return must(subject.number(m)).Sign() == sign }
	default:
		operator := p.operator()
		if negated {
			operator = map[string]string{"EQ": "NE", "NE": "EQ", "LT": "GE", "GE": "LT", "GT": "LE", "LE": "GT"}[operator]
		}
		last.subject, last.operator = subject, operator
		return explicit(subject, operator, p.side())
	}
	if negated {
		inner := test
		return func(m *machine) bool { return !inner(m) }
	}
	return test
}

func (p *parser) operator() string {
	switch {
	case p.accept("="), p.accept("EQUAL"):
		p.accept("TO")
		return "EQ"
	case p.accept("<>"):
		return "NE"
	case p.accept(">="):
		return "GE"
	case p.accept("<="):
		return "LE"
	case p.accept(">"), p.accept("GREATER"):
		return p.orEqual("GT", "GE")
	case p.accept("<"), p.accept("LESS"):
		return p.orEqual("LT", "LE")
	}
	p.wrong("A comparison is expected")
	return ""
}

func (p *parser) orEqual(strict, loose string) string {
	p.accept("THAN")
	if p.is("OR") && p.ahead(1).text == "EQUAL" {
		p.pos += 2
		p.accept("TO")
		return loose
	}
	return strict
}

// explicit is a relation that a relational operator makes. An expression in it
// keeps the decimals that both sides together need.
func explicit(a *operand, operator string, b *operand) condition {
	dmax := max(a.decimals(), b.decimals())
	needing := func(o *operand) *operand {
		if o.compute == nil {
			return o
		}
		return &operand{at: o.at, compute: o.compute, dmax: dmax}
	}
	return relation(needing(a), operator, needing(b))
}

func (o *operand) decimals() int {
	switch {
	case o.compute != nil:
		return o.compute.decimals
	case o.ref != nil:
		return o.ref.it.scale
	}
	return o.literal.scale
}

func relation(a *operand, operator string, b *operand) condition {
	if a.numeric() != b.numeric() {
		a, b = a.asText(), b.asText()
	}
	return func(m *machine) bool { return compares(compare(m, a.get(m), b.get(m)), operator, 0) }
}

// compare orders two values: as numbers when both are, else as text in the
// order of ASCII.
func compare(m *machine, a, b value) int {
	if a.number != nil && b.number != nil {
		m.spend(1)
		return a.number.Cmp(b.number)
	}
	x := a.text(len(b.data))
	y := b.text(len(x))
	m.moved(max(len(x), len(y)))
	return comparePadded(x, y)
}

// asText prepares an operand to be compared with text: a number is then the
// characters of its digits.
func (o *operand) asText() *operand {
	switch {
	case !o.numeric() || o.literal.fill != nil:
		return o
	case o.compute != nil, o.decimals() > 0:
		refuse(o.at, "Only a whole number can be compared with text.")
	}
	return &operand{at: o.at, ref: o.ref, literal: o.literal, raw: o.ref != nil && o.ref.it.usage == display}
}

// get reads the operand. A number that takes part in text keeps its digits.
func (o *operand) get(m *machine) value {
	switch {
	case o.compute != nil:
		return value{number: must(o.compute.compute(m, o.dmax).number)}
	case o.ref == nil:
		return o.literal
	case o.ref.numeric() && !o.raw:
		return value{number: o.ref.it.load(o.ref.bytes(m)), digits: o.ref.it.digits, scale: o.ref.it.scale}
	}
	data := o.ref.bytes(m)
	m.moved(len(data))
	return value{data: data}
}

func (r *reference) isNumber(m *machine) bool {
	data := r.bytes(m)
	if last := data[len(data)-1]; r.numeric() && r.it.usage == display && !r.it.signed && !isDigit(last) {
		return false
	}
	if r.numeric() {
		return caught(func() { r.it.load(data) }) == nil
	}
	m.moved(len(data))
	return len(bytes.Trim(data, "0123456789")) == 0
}

// bytes returns the storage of the item that the subscripts select.
func (r *reference) bytes(m *machine) []byte {
	m.spend(1)
	offset, size := r.it.offset, r.it.size
	for i, subscript := range r.subscripts {
		table := r.tables[i]
		offset += (m.whole(subscript, table.occurs, "The subscript of "+r.it.name) - 1) * table.size
	}
	data := m.storage[r.it.area.slot][offset : offset+size]
	if r.start != nil {
		start := m.whole(r.start, size, "The position in "+r.it.name) - 1
		length := size - start
		if r.length != nil {
			length = m.whole(r.length, length, "The length in "+r.it.name)
		}
		data = data[start : start+length]
	}
	return data
}

// whole computes a number from 1 to most.
func (m *machine) whole(e *expression, most int, what string) int {
	n := e.value(m)
	if !n.IsInt() || n.Sign() <= 0 || n.Cmp(whole(int64(most))) > 0 {
		raise("U4038", "%s is %s, outside 1 to %d.", what, n.RatString(), most)
	}
	return int(n.Num().Int64())
}
