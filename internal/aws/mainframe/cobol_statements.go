package mainframe

import (
	"bytes"
	"math/big"
	"strings"
)

// statement runs and tells where the program goes on.
type statement func(*machine) signal

type signal byte

const (
	onward       signal = iota
	stopRun             // STOP RUN, GOBACK and the end of the program
	jump                // GO TO: machine.target
	nextSentence        // NEXT SENTENCE
	leaveLoop           // EXIT PERFORM
	nextLoop            // EXIT PERFORM CYCLE
	leaveParagraph
)

var verbs map[string]func(*parser) statement

func init() {
	verbs = map[string]func(*parser) statement{
		"ACCEPT": (*parser).acceptStatement, "ADD": (*parser).addStatement, "CLOSE": (*parser).closeStatement, "COMPUTE": (*parser).compute,
		"CONTINUE": func(*parser) statement { return func(*machine) signal { return onward } },
		"DISPLAY":  (*parser).displayStatement, "DIVIDE": (*parser).divide, "EVALUATE": (*parser).evaluate, "EXIT": (*parser).exit,
		"GO": (*parser).goTo, "GOBACK": func(*parser) statement { return always(stopRun) }, "IF": (*parser).ifStatement,
		"INITIALIZE": (*parser).initialize, "INSPECT": (*parser).inspect, "MOVE": (*parser).move, "MULTIPLY": (*parser).multiply,
		"NEXT": func(p *parser) statement { p.expect("SENTENCE"); return always(nextSentence) },
		"OPEN": (*parser).openStatement, "PERFORM": (*parser).perform, "READ": (*parser).read, "SET": (*parser).set,
		"STOP":   func(p *parser) statement { p.expect("RUN"); return always(stopRun) },
		"STRING": (*parser).stringStatement, "SUBTRACT": (*parser).subtract, "UNSTRING": (*parser).unstring, "WRITE": (*parser).write,
	}
}

func words(list string) map[string]bool {
	set := map[string]bool{}
	for _, word := range strings.Fields(list) {
		set[word] = true
	}
	return set
}

// unsupportedVerbs are statements of COBOL that the subset refuses by name.
var unsupportedVerbs = words(`ALLOCATE ALTER CALL CANCEL DELETE ENTRY EXEC FREE GENERATE INVOKE JSON MERGE RELEASE RETURN REWRITE SEARCH SORT START TERMINATE XML`)

var reserved = words(`ADVANCING AFTER ALL ALPHABETIC ALSO AND ANY ARE AT BEFORE BINARY BLOCK BY CHARACTERS COMP COMP-3 COMP-4 COMP-5 CONSOLE
	CONVERTING CORR CORRESPONDING COUNT CYCLE DATA DATE DAY DELIMITED DELIMITER DEPENDING DISPLAY DIVISION DOWN ELSE END END-ADD END-COMPUTE
	END-DIVIDE END-EVALUATE END-IF END-MULTIPLY END-PERFORM END-READ END-STRING END-SUBTRACT END-UNSTRING END-WRITE ENVIRONMENT EQUAL ERROR
	EXTEND FALSE FD FILE FILLER FIRST FOR FROM FUNCTION GIVING GREATER HIGH-VALUE HIGH-VALUES I-O IN INDEXED INITIAL INPUT INTO INVALID IS
	JUSTIFIED KEY LEADING LENGTH LESS LINE LINES LINKAGE LOW-VALUE LOW-VALUES NEGATIVE NO NOT NUMERIC OCCURS OF OFF ON OR OTHER OUTPUT
	OVERFLOW PACKED-DECIMAL PAGE PARAGRAPH PIC PICTURE POINTER POSITIVE PROCEDURE PROGRAM QUOTE QUOTES RECORD REDEFINES REFERENCE REMAINDER
	RENAMES REPLACING ROUNDED RUN SECTION SELECT SENTENCE SIGN SIZE SPACE SPACES SYSIN SYSOUT TALLYING TEST THAN THEN THROUGH THRU TIME
	TIMES TO TRAILING TRUE UNTIL UP UPON USAGE USING VALUE VALUES VARYING WHEN WITH WORKING-STORAGE YYYYMMDD ZERO ZEROES ZEROS`)

func always(s signal) statement { return func(*machine) signal { return s } }

func (p *parser) procedure() {
	if p.accept("USING") {
		p.accept("BY")
		p.accept("REFERENCE")
		name := p.name()
		for _, root := range p.linkages {
			if root.name == name.text {
				p.linkage = root
			}
		}
		if it := p.linkage; it == nil || len(it.children) != 2 || it.children[0].size != 2 || it.children[0].usage != binaryUsage {
			refuse(name.at, "The USING item must be a level 01 of the LINKAGE SECTION with a length, PIC S9(4) COMP, and a text, as PARM passes them.")
		}
		if !p.is(".") {
			p.lacks("more than one USING item: a job step passes only its PARM")
		}
	}
	for _, root := range p.linkages {
		if root != p.linkage {
			refuse(root.at, "%s is in the LINKAGE SECTION and not in PROCEDURE DIVISION USING.", root.name)
		}
	}
	p.expect(".")
	if p.is("DECLARATIVES") {
		p.lacks("DECLARATIVES")
	}
	p.paragraphs = append(p.paragraphs, paragraph{})
	for p.peek().kind != endToken {
		if t := p.peek(); (t.kind == wordToken || t.kind == numberToken) && verbs[t.text] == nil && !unsupportedVerbs[t.text] {
			if p.is("END") && p.ahead(1).text == "PROGRAM" {
				p.pos += 2
				p.name()
				p.expect(".")
				if p.peek().kind != endToken {
					p.lacks("more than one program in a member")
				}
				break
			}
			next := paragraph{name: t.text, section: p.section}
			p.pos++
			at, qualified := len(p.paragraphs), p.section+"/"+t.text
			if p.accept("SECTION") {
				p.section = t.text
				next = paragraph{section: t.text}
				if p.sections[t.text] != nil {
					refuse(t.at, "The section %s is defined twice.", t.text)
				}
				p.sections[t.text] = &target{from: at}
			} else if p.procedures[qualified] != nil {
				refuse(t.at, "The paragraph %s is defined twice.", t.text)
			} else {
				p.procedures[qualified] = []int{at}
				p.procedures[t.text] = append(p.procedures[t.text], at)
			}
			if section := p.sections[p.section]; section != nil {
				section.to = at
			}
			if !p.is(".") {
				p.pos--
				p.wrong("A statement is expected")
			}
			p.pos++
			p.paragraphs = append(p.paragraphs, next)
			continue
		}
		last := &p.paragraphs[len(p.paragraphs)-1]
		sentence := p.block()
		if len(sentence) == 0 {
			p.wrong("A statement is expected")
		}
		p.expect(".")
		last.sentences = append(last.sentences, sentence)
	}
	for _, t := range p.targets {
		p.find(t)
	}
}

// find resolves a procedure name to the paragraphs that it covers. A paragraph
// of the same section comes first.
func (p *parser) find(t *target) {
	of := t.section
	if of == "" {
		of = t.in
	}
	found, section := p.procedures[of+"/"+t.name], p.sections[t.name]
	if t.section == "" && found == nil {
		if section != nil {
			t.from, t.to = section.from, section.to
			return
		}
		found = p.procedures[t.name]
	}
	if len(found) > 1 {
		refuse(t.at, "%s is the name of several paragraphs; qualify it with OF.", t.name)
	} else if len(found) == 0 {
		refuse(t.at, "There is no paragraph or section %s.", t.name)
	}
	t.from, t.to = found[0], found[0]
}

func (p *parser) target() *target {
	t := p.next()
	if t.kind != wordToken && t.kind != numberToken || reserved[t.text] || verbs[t.text] != nil {
		p.pos--
		p.wrong("The name of a paragraph is expected")
	}
	found := &target{name: t.text, at: t.at, in: p.section}
	if p.accept("OF", "IN") {
		found.section = p.name().text
	}
	p.targets = append(p.targets, found)
	return found
}

// block reads statements up to a word that begins none.
func (p *parser) block() []statement {
	defer p.deeper()()
	var out []statement
	for {
		t := p.peek()
		if t.kind == wordToken && unsupportedVerbs[t.text] {
			p.lacks("the statement " + t.text)
		}
		verb := verbs[t.text]
		if t.kind != wordToken || verb == nil {
			return out
		}
		p.pos++
		run := verb(p)
		out = append(out, func(m *machine) signal { m.spend(1); return run(m) })
	}
}

func (m *machine) block(statements []statement) signal {
	for _, run := range statements {
		if s := run(m); s != onward {
			return s
		}
	}
	return onward
}

func (p *parser) ifStatement() statement {
	test := p.condition()
	p.accept("THEN")
	yes := p.block()
	var no []statement
	if p.accept("ELSE") {
		no = p.block()
	}
	if len(yes) == 0 {
		p.wrong("A statement is expected")
	}
	if !p.accept("END-IF") && !p.is(".", "ELSE", "WHEN") && !strings.HasPrefix(p.peek().text, "END-") {
		p.wrong("A statement or END-IF is expected")
	}
	return func(m *machine) signal {
		if test(m) {
			return m.block(yes)
		}
		return m.block(no)
	}
}

func (p *parser) evaluate() statement {
	var subject *operand
	truth := true
	if p.is("TRUE", "FALSE") {
		truth = p.next().text == "TRUE"
	} else {
		subject = p.side()
	}
	type branch struct {
		tests []condition
		run   []statement
	}
	var branches []branch
	for p.is("WHEN", "ALSO") {
		if p.is("ALSO") {
			p.lacks("EVALUATE with ALSO")
		}
		var b branch
		for p.accept("WHEN") {
			b.tests = append(b.tests, p.when(subject, truth))
			if p.is("ALSO") {
				p.lacks("EVALUATE with ALSO")
			}
		}
		b.run = p.block()
		if len(b.run) == 0 {
			p.wrong("A statement is expected")
		}
		branches = append(branches, b)
	}
	if len(branches) == 0 {
		p.wrong("WHEN is expected")
	}
	p.accept("END-EVALUATE")
	return func(m *machine) signal {
		for _, b := range branches {
			for _, test := range b.tests {
				if test(m) {
					return m.block(b.run)
				}
			}
		}
		return onward
	}
}

func (p *parser) when(subject *operand, truth bool) condition {
	if p.accept("OTHER") || subject != nil && p.accept("ANY") {
		return func(*machine) bool { return true }
	}
	if subject == nil {
		test := p.condition()
		return func(m *machine) bool { return test(m) == truth }
	}
	negated := p.accept("NOT")
	from := p.side()
	test := relation(subject, "EQ", from)
	if p.accept("THRU", "THROUGH") {
		low, high := relation(subject, "GE", from), relation(subject, "LE", p.side())
		test = func(m *machine) bool { return low(m) && high(m) }
	}
	return func(m *machine) bool { return test(m) != negated }
}

func (p *parser) perform() statement {
	var body statement
	var from, to *target
	inline := p.is("UNTIL", "VARYING", "WITH", "TEST") || p.peek().kind == numberToken && p.ahead(1).text == "TIMES" ||
		p.ahead(1).text == "TIMES" && p.items[p.peek().text] != nil || verbs[p.peek().text] != nil
	if !inline {
		from = p.target()
		to = from
		if p.accept("THRU", "THROUGH") {
			to = p.target()
		}
		body = func(m *machine) signal { return m.paragraphs(from.from, to.to) }
	}
	after := false
	if p.accept("WITH") || p.is("TEST") {
		p.expect("TEST")
		p.expect("BEFORE", "AFTER")
		after = p.tokens[p.pos-1].text == "AFTER"
	}
	var times *operand
	var varying, start, by *operand
	var until condition
	switch {
	case p.accept("VARYING"):
		varying = p.receiver(true)
		p.expect("FROM")
		start = p.numericOperand()
		p.expect("BY")
		by = p.numericOperand()
		p.expect("UNTIL")
		until = p.condition()
		if p.is("AFTER") {
			p.lacks("PERFORM VARYING with AFTER; nest two PERFORM statements")
		}
	case p.accept("UNTIL"):
		until = p.condition()
	case p.operandAhead() && (inline || p.ahead(1).text == "TIMES"):
		if times = p.numericOperand(); times.decimals() > 0 {
			refuse(times.at, "PERFORM needs a whole number of TIMES.")
		}
		p.expect("TIMES")
	}
	if inline {
		p.loops++
		statements := p.block()
		p.loops--
		p.expect("END-PERFORM")
		body = func(m *machine) signal { return m.block(statements) }
	}
	once := func(m *machine) (signal, bool) {
		switch s := body(m); {
		case s == onward || inline && s == nextLoop:
			return onward, true
		case inline && s == leaveLoop:
			return onward, false
		default:
			return s, false
		}
	}
	if times != nil {
		return func(m *machine) signal {
			for left := times.number(m); left.Sign() > 0; left = new(big.Rat).Sub(left, whole(1)) {
				m.spend(1)
				if s, more := once(m); !more {
					return s
				}
			}
			return onward
		}
	}
	return func(m *machine) signal {
		if varying != nil {
			varying.assign(m, start.get(m))
		}
		for {
			m.spend(1)
			if until != nil && !after && until(m) {
				return onward
			}
			s, more := once(m)
			if !more || until == nil {
				return s
			}
			if after && until(m) {
				return onward
			}
			if varying != nil {
				varying.assign(m, value{number: new(big.Rat).Add(varying.number(m), by.number(m))})
			}
		}
	}
}

func (p *parser) numericOperand() *operand {
	o := p.operand()
	if !o.numeric() {
		refuse(o.at, "A number is expected here.")
	}
	return o
}

// receiver reads a data item that a statement changes.
func (p *parser) receiver(numeric bool) *operand {
	at := p.peek().at
	o := &operand{at: at, ref: p.reference()}
	if numeric && !o.ref.numeric() {
		refuse(at, "%s is not a number.", o.ref.it.name)
	}
	return o
}

func (o *operand) assign(m *machine, v value) {
	data := o.ref.bytes(m)
	m.moved(len(data))
	it := o.ref.it
	if o.ref.start != nil {
		it = &item{name: it.name, kind: 'X'}
	}
	store(it, data, v, false)
}

func (p *parser) goTo() statement {
	p.accept("TO")
	to := p.target()
	if p.is("DEPENDING") || p.peek().kind == wordToken && verbs[p.peek().text] == nil && !reserved[p.peek().text] {
		p.lacks("GO TO with DEPENDING ON")
	}
	return func(m *machine) signal { m.target = to.from; return jump }
}

func (p *parser) exit() statement {
	switch {
	case p.accept("PROGRAM"):
		return always(onward) // It ends a called program, and a job step calls none.
	case p.accept("PARAGRAPH"):
		return always(leaveParagraph)
	case p.accept("PERFORM"):
		if p.loops == 0 {
			p.lacks("EXIT PERFORM outside of an inline PERFORM")
		}
		if p.accept("CYCLE") {
			return always(nextLoop)
		}
		return always(leaveLoop)
	}
	return always(onward)
}

func (p *parser) move() statement {
	if p.is("CORRESPONDING", "CORR") {
		p.lacks("MOVE CORRESPONDING")
	}
	from := p.operand()
	p.expect("TO")
	var to []*operand
	for ok := true; ok; ok = p.operandAhead() {
		receiver := p.receiver(false)
		p.movable(from, receiver)
		to = append(to, receiver)
	}
	return func(m *machine) signal {
		sent := from.sent(m)
		for _, receiver := range to {
			receiver.assign(m, sent(receiver))
		}
		return onward
	}
}

// movable refuses the moves that COBOL does not allow.
func (p *parser) movable(from, to *operand) {
	target := to.ref.it.kind
	if to.ref.start != nil {
		target = 'X'
	}
	switch {
	case target == 'G' && (from.ref != nil || from.decimals() == 0):
	case from.ref == nil && (target == '9' || target == 'E') && from.literal.number == nil && (from.literal.fill != nil || zoned(from.literal.data, 0) == nil || len(from.literal.data) > 18):
		refuse(from.at, "This literal cannot be moved to the number %s.", to.ref.it.name)
	case from.ref != nil && from.ref.start == nil && from.ref.it.kind == 'E' && (target == '9' || target == 'E'):
		refuse(from.at, "The simulator does not move the edited item %s to a number.", from.ref.it.name)
	case (target == 'X' || target == 'G') && from.numeric() && from.decimals() > 0:
		refuse(from.at, "A number with decimals cannot be moved to the text %s.", to.ref.it.name)
	}
}

// sent reads a sender once, before the first receiver changes what its
// subscripts or its storage hold, and tells what each receiver gets. A move from
// or to a group takes the bytes without a conversion.
func (o *operand) sent(m *machine) func(to *operand) value {
	if o.ref == nil {
		return func(*operand) value { return o.literal }
	}
	data, it := bytes.Clone(o.ref.bytes(m)), o.ref.it
	m.moved(len(data))
	return func(to *operand) value {
		switch {
		case o.ref.start != nil:
			return value{data: data}
		case it.kind == 'G' || to.ref.it.kind == 'G' && to.ref.start == nil:
			return value{data: data, group: true}
		case it.kind == '9':
			return value{number: it.load(data), digits: it.digits, scale: it.scale}
		}
		return value{data: data}
	}
}

func (p *parser) initialize() statement {
	var receivers []*operand
	for p.operandAhead() {
		receivers = append(receivers, p.receiver(false))
	}
	if p.is("REPLACING", "WITH", "ALL", "THEN") || len(receivers) == 0 {
		p.lacks("this form of INITIALIZE")
	}
	return func(m *machine) signal {
		for _, receiver := range receivers {
			data := receiver.ref.bytes(m)
			m.moved(len(data))
			receiver.ref.it.reset(m.meter, data)
		}
		return onward
	}
}

// reset gives one occurrence blanks and zeros, as INITIALIZE does.
func (it *item) reset(m *meter, data []byte) {
	m.spend(1)
	if len(it.children) == 0 {
		switch it.kind {
		case '9', 'E':
			store(it, data, value{number: new(big.Rat)}, false)
		default:
			copy(data, bytes.Repeat([]byte{' '}, len(data)))
		}
		return
	}
	for _, child := range it.children {
		if child.redefines != nil || child.name == "FILLER" && len(child.children) == 0 {
			continue
		}
		for i := range max(child.occurs, 1) {
			child.reset(m, data[child.offset-it.offset+i*child.size:][:child.size])
		}
	}
}

func (p *parser) set() statement {
	if name := p.peek(); len(p.conditions[name.text]) > 0 {
		c, r := p.conditionReference()
		p.expect("TO")
		p.expect("TRUE")
		to := &operand{at: name.at, ref: r}
		return func(m *machine) signal { to.assign(m, c.values[0][0].literal); return onward }
	}
	to := p.receiver(true)
	switch {
	case p.accept("TO"):
		from := p.numericOperand()
		return func(m *machine) signal { to.assign(m, from.get(m)); return onward }
	case p.accept("UP", "DOWN"):
		sign := whole(1)
		if p.tokens[p.pos-1].text == "DOWN" {
			sign = whole(-1)
		}
		p.expect("BY")
		by := p.numericOperand()
		return func(m *machine) signal {
			change := new(big.Rat).Mul(sign, by.number(m))
			to.assign(m, value{number: change.Add(change, to.number(m))})
			return onward
		}
	}
	p.wrong("TO, UP or DOWN is expected")
	return nil
}
