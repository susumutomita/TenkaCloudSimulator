package mainframe

import (
	"bytes"
	"math/big"
	"slices"
)

// receivers are the items that an arithmetic statement changes.
type receivers struct {
	items   []*operand
	rounded []bool
	rest    *operand // REMAINDER, of a value that is one division
}

func (p *parser) receivers(edited bool) receivers {
	var r receivers
	for p.operandAhead() {
		o := p.receiver(!edited)
		if edited && !o.ref.numeric() && o.ref.it.kind != 'E' {
			refuse(o.at, "%s is not a number.", o.ref.it.name)
		}
		r.items = append(r.items, o)
		r.rounded = append(r.rounded, p.accept("ROUNDED"))
	}
	if len(r.items) == 0 {
		p.wrong("A data item is expected")
	}
	return r
}

// handlers reads the phrases ON word ... and NOT ON word ..., in which a
// statement says what follows from its end.
func (p *parser) handlers(prefix string, name ...string) (on, not []statement) {
	ahead := func(from int) int {
		n := from
		if p.ahead(n).text == prefix {
			n++
		}
		for _, word := range name {
			if p.ahead(n).kind != wordToken || p.ahead(n).text != word {
				return 0
			}
			n++
		}
		return n
	}
	phrase := func() []statement {
		block := p.block()
		if len(block) == 0 {
			p.wrong("A statement is expected")
		}
		return block
	}
	if n := ahead(0); n > 0 {
		p.pos += n
		on = phrase()
	}
	if p.is("NOT") {
		if n := ahead(1); n > 0 {
			p.pos += n
			not = phrase()
		}
	}
	return on, not
}

// calculation finishes an arithmetic statement: each receiver takes the value,
// or what the operator makes of its old number and the whole.
func (p *parser) calculation(end string, to receivers, whole *expression, operator string) statement {
	on, not := p.handlers("ON", "SIZE", "ERROR")
	p.accept(end)
	dmax := whole.decimals
	for i, item := range to.items {
		scale := item.ref.it.scale
		if to.rounded[i] {
			scale++
		}
		dmax = max(dmax, scale)
	}
	return func(m *machine) signal {
		failed := false
		set := func(item *operand, number *big.Rat, rounded bool) {
			if number == nil && on == nil {
				must(nil)
			} else if number == nil {
				failed = true
				return
			}
			data := item.ref.bytes(m)
			m.moved(len(data))
			before := bytes.Clone(data)
			if store(item.ref.it, data, value{number: number}, rounded) {
				failed = true
				if on != nil {
					copy(data, before) // with ON SIZE ERROR the receiver keeps its value
				}
			}
		}
		prepared := whole.compute(m, dmax)
		var rest *big.Rat
		if to.rest != nil && prepared.number != nil {
			// The remainder belongs to the quotient as its item holds it.
			scale := to.items[0].ref.it.scale
			quotient, _ := fit(prepared.number, maxDigits, scale, false)
			rest = new(big.Rat).Mul(scaled(quotient, scale), whole.right.compute(m, dmax).number)
			rest.Sub(whole.left.compute(m, dmax).number, rest)
		}
		for i, item := range to.items {
			result := prepared
			if operator != "" {
				result = operate(m, operator, item.term(m), prepared, dmax)
			}
			set(item, result.number, to.rounded[i])
		}
		if to.rest != nil && !(failed && on != nil) {
			set(to.rest, rest, false)
		}
		if failed {
			return m.block(on)
		}
		return m.block(not)
	}
}

func (p *parser) sum() *expression {
	total := p.numericOperand().alone()
	for p.operandAhead() {
		total = combine("+", total, p.numericOperand().alone())
	}
	return total
}

func (p *parser) addStatement() statement {
	total := p.sum()
	if p.accept("TO") {
		start := p.pos
		to := p.numericOperand()
		if !p.is("GIVING") {
			p.pos = start
			return p.calculation("END-ADD", p.receivers(false), total, "+")
		}
		total = combine("+", total, to.alone())
	}
	p.expect("GIVING")
	return p.calculation("END-ADD", p.receivers(true), total, "")
}

func (p *parser) subtract() statement {
	total := p.sum()
	p.expect("FROM")
	start := p.pos
	from := p.numericOperand()
	if p.accept("GIVING") {
		return p.calculation("END-SUBTRACT", p.receivers(true), combine("-", from.alone(), total), "")
	}
	p.pos = start
	return p.calculation("END-SUBTRACT", p.receivers(false), total, "-")
}

func (p *parser) multiply() statement {
	factor := p.numericOperand()
	p.expect("BY")
	start := p.pos
	by := p.numericOperand()
	if p.accept("GIVING") {
		return p.calculation("END-MULTIPLY", p.receivers(true), combine("*", factor.alone(), by.alone()), "")
	}
	p.pos = start
	return p.calculation("END-MULTIPLY", p.receivers(false), factor.alone(), "*")
}

func (p *parser) divide() statement {
	first := p.numericOperand()
	dividend, divisor := first, first
	if p.accept("BY") {
		divisor = p.numericOperand()
	} else {
		p.expect("INTO")
		start := p.pos
		dividend = p.numericOperand()
		if !p.is("GIVING") {
			p.pos = start
			return p.calculation("END-DIVIDE", p.receivers(false), divisor.alone(), "/")
		}
	}
	p.expect("GIVING")
	to := p.receivers(true)
	if p.accept("REMAINDER") {
		if len(to.items) != 1 || to.rounded[0] {
			p.lacks("REMAINDER with ROUNDED or several quotients")
		}
		to.rest = p.receiver(false)
		if r := to.rest.ref; !r.numeric() && r.it.kind != 'E' {
			refuse(to.rest.at, "%s is not a number.", r.it.name)
		}
	}
	return p.calculation("END-DIVIDE", to, combine("/", dividend.alone(), divisor.alone()), "")
}

func (p *parser) compute() statement {
	to := p.receivers(true)
	p.expect("=", "EQUAL")
	return p.calculation("END-COMPUTE", to, p.arithmetic(), "")
}

// text reads an operand of STRING, UNSTRING or INSPECT.
func (p *parser) text() *operand {
	o := p.operand()
	if o.numeric() && o.literal.fill == nil {
		if o.ref == nil || o.ref.it.scale > 0 {
			refuse(o.at, "Text is expected here.")
		}
		return o.asText()
	}
	return o
}

// characters is the text of an operand; a figurative constant is one character.
func (o *operand) characters(m *machine) []byte {
	v := o.get(m)
	if v.fill != nil {
		return v.fill
	}
	return v.text(0)
}

func (p *parser) stringStatement() statement {
	type source struct{ from, until *operand }
	var sources []source
	for p.operandAhead() {
		first := len(sources)
		for p.operandAhead() {
			sources = append(sources, source{from: p.text()})
		}
		p.expect("DELIMITED")
		p.accept("BY")
		if !p.accept("SIZE") {
			until := p.text()
			for i := first; i < len(sources); i++ {
				sources[i].until = until
			}
		}
	}
	p.expect("INTO")
	into := p.receiver(false)
	var pointer *operand
	if p.is("WITH", "POINTER") {
		p.accept("WITH")
		p.expect("POINTER")
		pointer = p.receiver(true)
	}
	on, not := p.handlers("ON", "OVERFLOW")
	p.accept("END-STRING")
	if len(sources) == 0 || into.ref.it.kind == '9' {
		refuse(into.at, "STRING needs text operands and a text item.")
	}
	return func(m *machine) signal {
		var joined []byte
		for _, s := range sources {
			part := s.from.characters(m)
			if s.until != nil {
				if at := bytes.Index(part, s.until.characters(m)); at >= 0 {
					part = part[:at]
				}
			}
			m.moved(len(part))
			if joined = append(joined, part...); len(joined) > MaxStorage {
				break
			}
		}
		data := into.ref.bytes(m)
		at := 1
		if pointer != nil {
			n := pointer.number(m)
			if n.Sign() <= 0 || n.Cmp(whole(int64(len(data)))) > 0 {
				return m.block(on)
			}
			at = int(n.Num().Int64())
		}
		copied := copy(data[at-1:], joined)
		if pointer != nil {
			pointer.assign(m, value{number: whole(int64(at + copied))})
		}
		if copied < len(joined) {
			return m.block(on)
		}
		return m.block(not)
	}
}

func (p *parser) unstring() statement {
	from := p.text()
	type delimiter struct {
		text *operand
		all  bool
	}
	var delimiters []delimiter
	if p.accept("DELIMITED") {
		p.accept("BY")
		for ok := true; ok; ok = p.accept("OR") {
			all := p.accept("ALL")
			delimiters = append(delimiters, delimiter{p.text(), all})
		}
	}
	p.expect("INTO")
	var into []*operand
	for p.operandAhead() {
		o := p.receiver(false)
		if o.ref.it.kind == 'E' {
			refuse(o.at, "UNSTRING cannot fill the edited item %s.", o.ref.it.name)
		}
		into = append(into, o)
		if p.is("DELIMITER", "COUNT") {
			p.lacks("UNSTRING with DELIMITER IN or COUNT IN")
		}
	}
	if p.is("WITH", "POINTER") || len(into) == 0 || len(delimiters) == 0 {
		p.lacks("this form of UNSTRING")
	}
	var tallying *operand
	if p.accept("TALLYING") {
		p.accept("IN")
		tallying = p.receiver(true)
	}
	on, not := p.handlers("ON", "OVERFLOW")
	p.accept("END-UNSTRING")
	return func(m *machine) signal {
		rest := bytes.Clone(from.characters(m))
		found, done := 0, false
		for _, receiver := range into {
			if done {
				break
			}
			m.moved(len(rest) * len(delimiters))
			at, width, all := len(rest), 0, false
			for _, d := range delimiters {
				text := d.text.characters(m)
				if i := bytes.Index(rest, text); i >= 0 && i < at {
					at, width, all = i, len(text), d.all
				}
			}
			part, mark := rest[:at], rest[at:at+width]
			rest = rest[at+width:]
			for all && bytes.HasPrefix(rest, mark) {
				rest = rest[width:]
			}
			done = width == 0 || len(rest) == 0
			if receiver.ref.numeric() && len(part) == 0 {
				part = []byte("0")
			}
			receiver.assign(m, value{data: part})
			found++
		}
		if tallying != nil {
			tallying.assign(m, value{number: new(big.Rat).Add(tallying.number(m), whole(int64(found)))})
		}
		if !done {
			return m.block(on)
		}
		return m.block(not)
	}
}

func (p *parser) inspect() statement {
	subject := p.receiver(false)
	if subject.ref.numeric() && subject.ref.it.usage != display {
		refuse(subject.at, "INSPECT needs an item of characters.")
	}
	bounded := func() {
		if p.is("BEFORE", "AFTER") {
			p.lacks("INSPECT with BEFORE or AFTER")
		}
	}
	// scan finds text in data and reports each place, one behind the other.
	scan := func(m *machine, data, text []byte, mode string, found func(at int)) {
		for at := 0; at+len(text) <= len(data); {
			m.moved(len(text))
			if !bytes.HasPrefix(data[at:], text) {
				if mode == "LEADING" {
					return
				}
				at++
				continue
			}
			found(at)
			if mode == "FIRST" {
				return
			}
			at += len(text)
		}
	}
	switch {
	case p.accept("CONVERTING"):
		from := p.text()
		p.expect("TO")
		to := p.text()
		bounded()
		return func(m *machine) signal {
			a := from.characters(m)
			b := to.get(m).text(len(a))
			if len(a) != len(b) {
				raise("U4038", "INSPECT CONVERTING has texts of %d and %d characters.", len(a), len(b))
			}
			var table [256]byte
			for i := range table {
				table[i] = byte(i)
			}
			for i := len(a) - 1; i >= 0; i-- { // the first of equal characters counts
				table[a[i]] = b[i]
			}
			data := subject.ref.bytes(m)
			m.moved(len(data) + len(a))
			for i, c := range data {
				data[i] = table[c]
			}
			return onward
		}
	case p.accept("TALLYING"):
		tally := p.receiver(true)
		p.expect("FOR")
		if p.accept("CHARACTERS") {
			bounded()
			return func(m *machine) signal {
				tally.assign(m, value{number: new(big.Rat).Add(tally.number(m), whole(int64(len(subject.ref.bytes(m)))))})
				return onward
			}
		}
		p.expect("ALL", "LEADING")
		mode := p.tokens[p.pos-1].text
		text := p.text()
		bounded()
		if p.operandAhead() || p.is("ALL", "LEADING", "REPLACING") {
			p.lacks("INSPECT with several phrases; write one statement for each")
		}
		return func(m *machine) signal {
			count := int64(0)
			scan(m, subject.ref.bytes(m), text.characters(m), mode, func(int) { count++ })
			tally.assign(m, value{number: new(big.Rat).Add(tally.number(m), whole(count))})
			return onward
		}
	}
	p.expect("REPLACING")
	if p.is("CHARACTERS") {
		p.lacks("INSPECT REPLACING CHARACTERS")
	}
	p.expect("ALL", "LEADING", "FIRST")
	mode := p.tokens[p.pos-1].text
	text := p.text()
	p.expect("BY")
	by := p.text()
	bounded()
	if p.operandAhead() || p.is("ALL", "LEADING", "FIRST") {
		p.lacks("INSPECT with several phrases; write one statement for each")
	}
	return func(m *machine) signal {
		data, old := subject.ref.bytes(m), slices.Clone(text.characters(m))
		replacement := bytes.Clone(by.get(m).text(len(old)))
		if len(replacement) != len(old) {
			raise("U4038", "INSPECT REPLACING has texts of %d and %d characters.", len(old), len(replacement))
		}
		scan(m, data, old, mode, func(at int) { copy(data[at:], replacement) })
		return onward
	}
}
