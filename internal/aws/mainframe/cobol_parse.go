package mainframe

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"
)

// Program is a COBOL program that is ready to run.
type Program struct {
	name       string
	items      map[string][]*item
	conditions map[string][]*conditionName
	roots      []*item // levels 01 and 77 that own their storage
	areas      int
	storage    int
	files      []*programFile
	recordOf   map[*item]*programFile
	paragraphs []paragraph
	linkages   []*item
	linkage    *item // the item that receives PARM
	returnCode *item
}

type paragraph struct {
	name, section string
	sentences     [][]statement
}

type programFile struct {
	name, dd, at string
	index        int
	optional     bool
	status       *reference
	statusName   *token
	records      []*item
	length       int
	described    bool
}

// target is a procedure name that is resolved when all are known.
type target struct {
	name, section, at string
	in                string // section of the statement that names it
	from, to          int
}

type parser struct {
	*Program
	*meter
	tokens  []token
	pos     int
	targets []*target
	section string
	depth   int
	loops   int // inline PERFORM statements around the next word

	fileNamed  map[string]*programFile
	qualified  map[string]*item // what a name with its qualifiers was resolved to
	sections   map[string]*target
	procedures map[string][]int // paragraphs by "name" and by "section/name"
}

// Library is the COBOL programs and COPY members of an application version. It
// compiles a program when a job calls it for the first time. One job uses it.
type Library struct {
	programs, copies map[string]string
	compiled         map[string]*Program
	bytes, words     int // that may still be read
}

func NewLibrary(programs, copies map[string]string) *Library {
	return &Library{programs, copies, map[string]*Program{}, MaxLibrary, MaxWords}
}

// Check compiles every program, so that a statement which the subset does not
// have refuses the version and not a job that runs later.
func (l *Library) Check(ctx context.Context) error {
	m := &meter{ctx: ctx, left: MaxWork}
	for _, name := range slices.Sorted(maps.Keys(l.programs)) {
		m.held = 0 // Nothing keeps the program before.
		err := caught(func() { l.compile(m, name) })
		if stopped := (*abend)(nil); errors.As(err, &stopped) {
			return &Unsupported{name, "The simulator stopped reading the programs: " + stopped.message}
		} else if err != nil {
			return err
		}
	}
	return nil
}

// program returns a compiled program, or nil when the library does not have it.
func (l *Library) program(m *meter, name string) *Program {
	if l == nil {
		return nil
	}
	if _, ok := l.programs[name]; ok && l.compiled[name] == nil {
		l.compiled[name] = l.compile(m, name)
	}
	return l.compiled[name]
}

// compile reads one program. The meter ends it when its context does.
func (l *Library) compile(m *meter, name string) *Program {
	p := &parser{Program: &Program{items: map[string][]*item{}, conditions: map[string][]*conditionName{}, recordOf: map[*item]*programFile{}}, meter: m,
		fileNamed: map[string]*programFile{}, qualified: map[string]*item{}, sections: map[string]*target{}, procedures: map[string][]int{}}
	p.tokens = l.lex(m, name, l.programs[name], 0)
	p.returnCode = &item{name: "RETURN-CODE", level: 77, at: name, kind: '9', digits: 4, signed: true, usage: binaryUsage, size: 2, area: p.newArea(2)}
	p.add(p.returnCode)
	p.roots = append(p.roots, p.returnCode)
	p.program()
	return p.Program
}

func (p *parser) newArea(size int) *area {
	p.areas++
	p.storage += size
	return &area{size: size, slot: p.areas - 1}
}

func (p *parser) add(it *item) {
	if it.name != "FILLER" {
		p.items[it.name] = append(p.items[it.name], it)
	}
}

func (p *parser) peek() token { return p.ahead(0) }

func (p *parser) ahead(n int) token {
	if p.pos+n < len(p.tokens) {
		return p.tokens[p.pos+n]
	}
	at := ""
	if len(p.tokens) > 0 {
		at = p.tokens[len(p.tokens)-1].at
	}
	return token{kind: endToken, at: at}
}

func (p *parser) next() token {
	t := p.peek()
	p.pos++
	p.spend(1)
	return t
}

func (p *parser) is(words ...string) bool {
	t := p.peek()
	return (t.kind == wordToken || t.kind == symbolToken) && slices.Contains(words, t.text)
}

func (p *parser) accept(words ...string) bool {
	if p.is(words...) {
		p.pos++
		p.spend(1)
		return true
	}
	return false
}

func (p *parser) expect(words ...string) {
	if !p.accept(words...) {
		p.wrong("%s is expected", strings.Join(words, " or "))
	}
}

// wrong refuses the program at the next word.
func (p *parser) wrong(format string, args ...any) {
	args = append(args, p.peek())
	refuse(p.peek().at, format+" at %s.", args...)
}

func (p *parser) lacks(what string) {
	refuse(p.peek().at, "The simulator does not support %s.", what)
}

func (p *parser) name() token {
	t := p.next()
	if t.kind != wordToken || reserved[t.text] || verbs[t.text] != nil || unsupportedVerbs[t.text] {
		p.pos--
		p.wrong("A name is expected")
	}
	return t
}

func (p *parser) number() int {
	t := p.next()
	n, err := strconv.Atoi(t.text)
	if t.kind != numberToken || err != nil || n < 0 || n > MaxStorage {
		p.pos--
		p.wrong("A whole number is expected")
	}
	return n
}

// skipEntry passes over an entry that only documents the program.
func (p *parser) skipEntry() {
	for !p.accept(".") {
		if p.is("DEBUGGING") {
			p.lacks("WITH DEBUGGING MODE, which makes lines with D in column 7 part of the program")
		}
		if p.next().kind == endToken {
			p.wrong("A period is expected")
		}
	}
}

func (p *parser) division(name string) bool {
	if !p.is(name) || p.ahead(1).text != "DIVISION" {
		return false
	}
	p.pos += 2
	return true
}

func (p *parser) program() {
	if !p.division("IDENTIFICATION") && !p.division("ID") {
		p.wrong("IDENTIFICATION DIVISION is expected")
	}
	p.expect(".")
	p.expect("PROGRAM-ID")
	p.expect(".")
	p.Program.name = p.name().text
	p.expect(".")
	for p.is("AUTHOR", "INSTALLATION", "DATE-WRITTEN", "DATE-COMPILED", "SECURITY", "REMARKS") {
		line := p.next().at
		for p.peek().kind != endToken && !(p.peek().at != line && (p.is("ENVIRONMENT", "DATA", "PROCEDURE", "AUTHOR", "INSTALLATION", "DATE-WRITTEN", "DATE-COMPILED", "SECURITY", "REMARKS"))) {
			p.pos++
		}
	}
	if p.division("ENVIRONMENT") {
		p.expect(".")
		p.environment()
	}
	if p.division("DATA") {
		p.expect(".")
		p.data()
	}
	if !p.division("PROCEDURE") {
		p.wrong("PROCEDURE DIVISION is expected")
	}
	p.procedure()
}

func (p *parser) environment() {
	if p.accept("CONFIGURATION") {
		p.expect("SECTION")
		p.expect(".")
		for p.accept("SOURCE-COMPUTER", "OBJECT-COMPUTER") {
			p.expect(".")
			p.skipEntry()
		}
		if p.is("SPECIAL-NAMES", "REPOSITORY") {
			p.lacks("the paragraph " + p.peek().text)
		}
	}
	if !p.accept("INPUT-OUTPUT") {
		return
	}
	p.expect("SECTION")
	p.expect(".")
	if p.accept("FILE-CONTROL") {
		p.expect(".")
	}
	for p.accept("SELECT") {
		optional := p.accept("OPTIONAL")
		name := p.name()
		f := &programFile{name: name.text, at: name.at, index: len(p.files), optional: optional}
		if p.fileNamed[f.name] != nil {
			refuse(name.at, "%s is selected twice.", f.name)
		}
		p.expect("ASSIGN")
		p.accept("TO")
		if t := p.next(); t.kind != wordToken && t.kind != textToken {
			refuse(t.at, "ASSIGN must name a DD statement.")
		} else {
			f.dd = strings.ToUpper(t.text[strings.LastIndexByte(t.text, '-')+1:]) // UT-S-NAME and S-NAME are old forms
			if !jclName.MatchString(f.dd) {
				refuse(t.at, "%s is not the name of a DD statement.", f.dd)
			}
		}
		for !p.accept(".") {
			switch {
			case p.accept("ORGANIZATION", "ACCESS"):
				p.accept("MODE")
				p.accept("IS")
				if !p.accept("SEQUENTIAL") {
					p.lacks("files that are not SEQUENTIAL")
				}
			case p.accept("FILE", "STATUS"):
				p.accept("STATUS")
				p.accept("IS")
				name := p.name()
				f.statusName = &name
			default:
				p.lacks(p.peek().String() + " in a SELECT entry")
			}
		}
		p.files, p.fileNamed[f.name] = append(p.files, f), f
	}
	if p.is("I-O-CONTROL") {
		p.lacks("the paragraph I-O-CONTROL")
	}
}

func (p *parser) data() {
	if p.accept("FILE") {
		p.expect("SECTION")
		p.expect(".")
		for p.accept("FD") {
			p.fileDescription()
		}
		if p.is("SD") {
			p.lacks("sort files (SD)")
		}
	}
	for p.is("WORKING-STORAGE", "LINKAGE") {
		linkage := p.next().text == "LINKAGE"
		p.expect("SECTION")
		p.expect(".")
		roots := p.records()
		for _, root := range roots {
			if root.redefines == nil {
				root.area.slot = p.newArea(root.area.size).slot
				p.checkStorage(root)
				p.roots = append(p.roots, root)
				if linkage {
					p.linkages = append(p.linkages, root)
				}
			}
		}
	}
	if p.is("LOCAL-STORAGE", "COMMUNICATION", "REPORT", "SCREEN") {
		p.lacks("the " + p.peek().text + " SECTION")
	}
	for _, f := range p.files {
		if !f.described {
			refuse(f.at, "%s has no FD entry.", f.name)
		}
		if f.statusName != nil {
			f.status = p.resolve(*f.statusName, nil)
			if f.status.it.size != 2 || f.status.it.kind == 'E' {
				refuse(f.at, "The FILE STATUS item %s must have two characters.", f.status.it.name)
			}
		}
	}
}

func (p *parser) checkStorage(it *item) {
	if p.storage > MaxStorage {
		refuse(it.at, "The data items of the program take more than %d bytes.", MaxStorage)
	}
}

func (p *parser) fileDescription() {
	name := p.name()
	f := p.fileNamed[name.text]
	if f == nil || f.described {
		refuse(name.at, "%s has no SELECT entry or two FD entries.", name.text)
	}
	f.described = true
	for !p.accept(".") {
		switch {
		case p.accept("RECORDING"):
			p.accept("MODE")
			p.accept("IS")
			if !p.accept("F") {
				p.lacks("a RECORDING MODE that is not F")
			}
		case p.accept("RECORD") && !p.is("IS", "VARYING"), p.accept("BLOCK"):
			p.accept("CONTAINS")
			p.number()
			if p.is("TO") {
				p.lacks("records of variable length")
			}
			p.accept("CHARACTERS", "RECORDS")
		case p.accept("LABEL"), p.accept("RECORDS"), p.accept("RECORD"), p.accept("IS"), p.accept("ARE"), p.accept("STANDARD"), p.accept("OMITTED"):
		default:
			p.lacks(p.peek().String() + " in an FD entry")
		}
	}
	f.records = p.records()
	if len(f.records) == 0 {
		refuse(name.at, "%s has no record description.", f.name)
	}
	shared := p.newArea(0)
	for _, record := range f.records {
		p.recordOf[record] = f
		if record.redefines == nil {
			record.area.slot = shared.slot
		}
		f.length = max(f.length, record.area.size)
	}
	if f.length > MaxRecord {
		refuse(name.at, "The records of %s are longer than %d bytes.", f.name, MaxRecord)
	}
	p.storage += f.length
	p.checkStorage(f.records[0])
	// One item stands for the record area that the 01 levels share.
	p.roots = append(p.roots, &item{name: f.name, kind: 'X', size: f.length, area: &area{f.length, shared.slot}})
}

// records reads data description entries up to the next section or division.
func (p *parser) records() []*item {
	var roots []*item
	var open []*item // the group items around the next entry
	for p.peek().kind == numberToken {
		at := p.peek().at
		level := p.number()
		if level == 88 {
			if len(open) == 0 {
				refuse(at, "A level 88 entry must follow a data item.")
			}
			p.conditionName(open[len(open)-1])
			continue
		}
		if level < 1 || level > 49 && level != 77 {
			refuse(at, "The simulator does not support level %d.", level)
		}
		it := &item{name: "FILLER", at: at, level: level}
		if t := p.peek(); t.kind == wordToken && !reserved[t.text] {
			it.name = p.name().text
		} else {
			p.accept("FILLER")
		}
		if level == 1 || level == 77 {
			open = nil
			it.level = 1
		}
		for len(open) > 0 && open[len(open)-1].level >= level {
			open = open[:len(open)-1]
		}
		if level != 1 && level != 77 {
			if len(open) == 0 {
				refuse(at, "Level %d must be below a level 01.", level)
			}
			it.parent = open[len(open)-1]
			if it.parent.kind != 0 {
				refuse(at, "%s has a picture and cannot have items below it.", it.parent.name)
			}
		}
		p.clauses(it)
		if it.parent == nil {
			roots = append(roots, it)
		} else {
			it.parent.children = append(it.parent.children, it)
		}
		p.add(it)
		open = append(open, it)
		if len(open) > 49 {
			refuse(at, "The data description is nested too deeply.")
		}
	}
	for _, root := range roots {
		root.area = &area{}
		if root.redefines != nil {
			root.area = root.redefines.area
			if root.layout(0) > root.area.size {
				refuse(root.at, "%s is larger than %s, which it redefines.", root.name, root.redefines.name)
			}
			continue
		}
		root.area.size = root.layout(0)
	}
	return roots
}

func (p *parser) clauses(it *item) {
	if p.accept("REDEFINES") {
		name := p.name()
		p.spend(len(p.items[name.text]))
		for _, sibling := range p.items[name.text] {
			if sibling.parent == it.parent && sibling.level == it.level && sibling.redefines == nil {
				it.redefines = sibling
			}
		}
		if it.redefines == nil || it.redefines.occurs > 0 {
			refuse(name.at, "%s cannot be redefined here.", name.text)
		}
	}
	sign := false
	for !p.accept(".") {
		switch {
		case p.accept("PIC", "PICTURE"):
			t := p.next()
			if t.kind != pictureToken || it.kind != 0 {
				p.pos--
				p.wrong("One picture is expected")
			}
			it.parsePicture(t.text)
		case p.accept("USAGE"):
			p.accept("IS")
		case p.accept("DISPLAY"):
			it.usage, it.hasUsage = display, true
		case p.is("COMP-5", "COMPUTATIONAL-5"):
			p.lacks("USAGE COMP-5, whose numbers are not cut to their picture")
		case p.accept("COMP", "COMPUTATIONAL", "BINARY", "COMP-4", "COMPUTATIONAL-4"):
			it.usage, it.hasUsage = binaryUsage, true
		case p.accept("COMP-3", "COMPUTATIONAL-3", "PACKED-DECIMAL"):
			it.usage, it.hasUsage = packedUsage, true
		case p.accept("SIGN"):
			p.accept("IS")
			sign = true
			it.separate = 'T'
			if !p.accept("TRAILING") {
				p.expect("LEADING")
				it.separate = 'L'
			}
			if !p.accept("SEPARATE") {
				p.lacks("SIGN without SEPARATE")
			}
			p.accept("CHARACTER")
		case p.accept("OCCURS"):
			if it.level == 1 || it.redefines != nil {
				p.lacks("OCCURS at this level")
			}
			if it.occurs = p.number(); it.occurs < 1 {
				refuse(it.at, "OCCURS must be 1 or more.")
			}
			if p.is("TO", "DEPENDING") {
				p.lacks("tables of variable length")
			}
			p.accept("TIMES")
			if p.is("ASCENDING", "DESCENDING") {
				p.lacks("keys of a table")
			}
			if p.accept("INDEXED") {
				p.accept("BY")
				for p.peek().kind == wordToken && !reserved[p.peek().text] {
					p.index(p.name())
				}
			}
		case p.accept("VALUE"):
			p.accept("IS")
			it.value = p.literal()
			if it.redefines != nil {
				refuse(it.at, "An item that redefines another one cannot have a VALUE.")
			}
		default:
			p.lacks(p.peek().String() + " in a data description")
		}
	}
	if group := it.parent; group != nil && group.hasUsage {
		if it.hasUsage && it.usage != group.usage {
			refuse(it.at, "The USAGE of %s is not that of the group %s, which applies to all its items.", it.name, group.name)
		}
		it.usage, it.hasUsage = group.usage, true
	}
	if sign && (it.kind != '9' || !it.signed || it.usage != display) {
		refuse(it.at, "SIGN needs a signed DISPLAY number.")
	}
	for group := it.parent; group != nil && it.value != nil; group = group.parent {
		if group.value != nil || group.redefines != nil {
			refuse(it.at, "%s cannot have a VALUE, because the group %s has one or redefines an item.", it.name, group.name)
		}
	}
}

// index declares a table index, which holds an occurrence number.
func (p *parser) index(name token) {
	it := &item{name: name.text, at: name.at, level: 1, kind: '9', digits: 9, signed: true, usage: binaryUsage, size: 4, area: p.newArea(4)}
	p.add(it)
	p.roots = append(p.roots, it)
}

func (p *parser) conditionName(of *item) {
	c := &conditionName{name: p.name().text, of: of}
	p.expect("VALUE", "VALUES")
	p.accept("IS", "ARE")
	for !p.accept(".") {
		pair := [2]*operand{p.literal()}
		if p.accept("THRU", "THROUGH") {
			pair[1] = p.literal()
		}
		c.values = append(c.values, pair)
	}
	if len(c.values) == 0 {
		p.wrong("A value is expected")
	}
	p.conditions[c.name] = append(p.conditions[c.name], c)
}

// operand is a literal or a data item.
type operand struct {
	at      string
	ref     *reference
	literal value
	compute *expression // an arithmetic expression in a condition
	dmax    int         // of its statement
	raw     bool        // the characters of a number instead of its value
}

var figuratives = map[string]value{
	"SPACE": {fill: []byte(" ")}, "SPACES": {fill: []byte(" ")},
	"ZERO": {number: new(big.Rat), fill: []byte("0")}, "ZEROS": {number: new(big.Rat), fill: []byte("0")}, "ZEROES": {number: new(big.Rat), fill: []byte("0")},
	"HIGH-VALUE": {fill: []byte{255}}, "HIGH-VALUES": {fill: []byte{255}},
	"LOW-VALUE": {fill: []byte{0}}, "LOW-VALUES": {fill: []byte{0}},
	"QUOTE": {fill: []byte(`"`)}, "QUOTES": {fill: []byte(`"`)},
}

func (p *parser) literalAhead() bool {
	t := p.peek()
	_, figurative := figuratives[t.text]
	return t.kind == textToken || t.kind == numberToken || t.kind == wordToken && (figurative || t.text == "ALL" || t.text == "LENGTH") ||
		t.kind == symbolToken && (t.text == "-" || t.text == "+") && p.ahead(1).kind == numberToken
}

func (p *parser) literal() *operand {
	t := p.peek()
	if !p.literalAhead() {
		p.wrong("A literal is expected")
	}
	p.pos++
	o := &operand{at: t.at}
	switch t.kind {
	case textToken:
		if t.text == "" {
			refuse(t.at, "A literal needs at least one character.")
		}
		o.literal = value{data: []byte(t.text)}
	case wordToken:
		if t.text == "LENGTH" {
			p.accept("OF")
			o.literal, _ = constant(fmt.Sprintf("%09d", p.reference().it.size))
			break
		}
		if t.text == "ALL" {
			inner := p.literal()
			if inner.literal.data == nil {
				refuse(t.at, "ALL needs a text literal.")
			}
			o.literal = value{fill: inner.literal.data}
			break
		}
		o.literal = figuratives[t.text]
	default:
		text := t.text
		if t.kind == symbolToken {
			text += p.next().text
		}
		o.literal, _ = constant(text)
	}
	return o
}

func (p *parser) operandAhead() bool {
	t := p.peek()
	return p.literalAhead() || t.kind == wordToken && !reserved[t.text] && verbs[t.text] == nil && !unsupportedVerbs[t.text]
}

func (p *parser) operand() *operand {
	if p.literalAhead() {
		return p.literal()
	}
	at := p.peek().at
	return &operand{at: at, ref: p.reference()}
}

func (o *operand) numeric() bool {
	if o.compute != nil {
		return true
	}
	if o.ref != nil {
		return o.ref.numeric()
	}
	return o.literal.number != nil
}

// reference is a data item with its subscripts and reference modification.
type reference struct {
	it            *item
	at            string
	subscripts    []*expression
	tables        []*item // the items with OCCURS, outermost first
	start, length *expression
}

func (r *reference) numeric() bool { return r.it.kind == '9' && r.start == nil }

// resolve finds the one item with a name and the groups that qualify it.
func (p *parser) resolve(name token, groups []string) *reference {
	named := p.items[name.text]
	key := strings.Join(append([]string{name.text}, groups...), " OF ")
	it := p.qualified[key]
	if it == nil && len(groups) == 0 && len(named) == 1 {
		it = named[0]
	} else if it == nil && len(groups) > 0 {
		for _, candidate := range named {
			at, rest := candidate.parent, groups
			for p.spend(1); at != nil && len(rest) > 0; at = at.parent {
				p.spend(1)
				if at.name == rest[0] {
					rest = rest[1:]
				}
			}
			if len(rest) == 0 && it != nil {
				refuse(name.at, "%s is the name of several items.", key)
			} else if len(rest) == 0 {
				it = candidate
			}
		}
	}
	if it == nil && len(named) > 1 && len(groups) == 0 {
		refuse(name.at, "%s is defined %d times; qualify it with OF.", name.text, len(named))
	} else if it == nil {
		refuse(name.at, "%s is not defined.", key)
	}
	p.qualified[key] = it
	r := &reference{it: it, at: name.at}
	for ; it != nil; it = it.parent {
		if it.occurs > 0 {
			r.tables = append([]*item{it}, r.tables...)
		}
	}
	return r
}

func (p *parser) reference() *reference {
	name := p.name()
	var groups []string
	for p.accept("OF", "IN") {
		groups = append(groups, p.name().text)
	}
	r := p.resolve(name, groups)
	p.subscripts(r)
	return r
}

func (p *parser) subscripts(r *reference) {
	if len(r.tables) > 0 {
		if !p.is("(") {
			refuse(r.at, "%s is in a table and needs a subscript.", r.it.name)
		}
		p.expect("(")
		for range r.tables {
			r.subscripts = append(r.subscripts, p.arithmetic())
		}
		p.expect(")")
	}
	if p.accept("(") {
		r.start = p.arithmetic()
		p.expect(":")
		if !p.is(")") {
			r.length = p.arithmetic()
		}
		p.expect(")")
	}
}
