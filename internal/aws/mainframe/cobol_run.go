package mainframe

import (
	"math/big"
	"strings"
)

// machine is a program while it runs.
type machine struct {
	*run
	program  *Program
	files    map[string]*file
	storage  [][]byte
	open     []openFile
	performs int
	target   int    // of GO TO
	cards    cursor // records of SYSIN that ACCEPT has read
	line     string // DISPLAY WITH NO ADVANCING
}

type openFile struct {
	file  *file
	mode  string // INPUT, OUTPUT or EXTEND
	next  cursor
	ended bool
}

func (p *Program) run(r *run, s *step, files map[string]*file) int {
	m := &machine{run: r, program: p, files: files, storage: make([][]byte, p.areas), open: make([]openFile, len(p.files))}
	m.borrow(p.storage)
	for _, root := range p.roots {
		data := make([]byte, root.area.size)
		root.initial(m.meter, data)
		m.storage[root.area.slot] = data
	}
	if p.linkage != nil {
		data := m.storage[p.linkage.area.slot]
		putBinary(data[:2], big.NewInt(int64(len(s.parm))))
		copy(data[2:], s.parm)
	}
	m.paragraphs(0, -1)
	if m.line != "" {
		m.print(m.line)
	}
	code := p.returnCode.load(m.storage[p.returnCode.area.slot]).Num().Int64()
	if code < 0 || code > 4095 {
		raise("U4038", "RETURN-CODE is %d, outside 0 to 4095.", code)
	}
	return int(code)
}

// paragraphs runs from one paragraph to the end of another, as PERFORM does;
// with -1 it runs to the end of the program.
func (m *machine) paragraphs(from, to int) signal {
	if m.performs++; m.performs > 200 {
		raise("U4038", "PERFORM statements are nested more than 200 deep.")
	}
	defer func() { m.performs-- }()
	for at := from; at < len(m.program.paragraphs); {
		m.spend(1)
		switch m.sentences(m.program.paragraphs[at].sentences) {
		case stopRun:
			return stopRun
		case jump:
			at = m.target
			continue
		}
		if at == to {
			return onward
		}
		at++
	}
	return stopRun
}

func (m *machine) sentences(sentences [][]statement) signal {
	for _, sentence := range sentences {
		switch s := m.block(sentence); s {
		case stopRun, jump:
			return s
		case leaveParagraph:
			return onward
		}
	}
	return onward
}

func (p *parser) displayStatement() statement {
	var parts []*operand
	for p.operandAhead() {
		parts = append(parts, p.operand())
	}
	if len(parts) == 0 {
		p.wrong("Something to display is expected")
	}
	if p.accept("UPON") {
		p.expect("CONSOLE", "SYSOUT")
	}
	more := false
	if p.is("WITH", "NO") {
		p.accept("WITH")
		p.expect("NO")
		p.expect("ADVANCING")
		more = true
	}
	return func(m *machine) signal {
		if f := m.files["SYSOUT"]; f != nil && (f.dataSet != "" || f.dummy) {
			raise("U4038", "The simulator sends DISPLAY to the job output only: DD SYSOUT must be SYSOUT=*.")
		}
		for _, part := range parts {
			m.line += part.shown(m)
			m.moved(len(m.line))
			if len(m.line) > MaxRecord {
				raise("U4038", "A line of DISPLAY is longer than %d characters.", MaxRecord)
			}
		}
		if !more {
			m.print(m.line)
			m.line = ""
		}
		return onward
	}
}

// shown is the text of an operand in DISPLAY, as DISPSIGN(COMPAT) has it: a
// number is its digits in storage, without a decimal point, and the sign of a
// negative one is in the last digit unless SIGN IS SEPARATE.
func (o *operand) shown(m *machine) string {
	switch {
	case o.ref == nil && o.literal.written != "":
		return o.literal.written
	case o.ref == nil:
		return printable(o.characters(m))
	}
	data, it := o.ref.bytes(m), o.ref.it
	m.moved(len(data))
	if o.ref.numeric() && it.usage != display {
		n, _ := fit(it.load(data), it.digits, it.scale, false)
		data = make([]byte, it.digits)
		putZoned(data, n, it.signed)
	}
	return printable(data)
}

func (p *parser) acceptStatement() statement {
	to := p.receiver(false)
	if p.accept("FROM") {
		layout := ""
		switch {
		case p.accept("DATE"):
			layout = "060102"
			if p.accept("YYYYMMDD") {
				layout = "20060102"
			}
		case p.accept("TIME"):
			layout = "150405"
		case p.accept("SYSIN"):
		default:
			p.lacks("ACCEPT FROM " + p.peek().String())
		}
		if layout != "" {
			return func(m *machine) signal {
				text := m.job.Now.UTC().Format(layout)
				if layout == "150405" {
					text += "00"
				}
				to.assign(m, value{data: []byte(text)})
				return onward
			}
		}
	}
	return func(m *machine) signal {
		var data []byte
		if f := m.files["SYSIN"]; f != nil {
			data = m.cards.next(f.contents())
		}
		if data == nil {
			raise("U4038", "ACCEPT found no further record in DD SYSIN.")
		}
		if to.ref.numeric() {
			data = []byte(strings.TrimRight(string(data), " "))
		}
		to.assign(m, value{data: data})
		return onward
	}
}

func (p *parser) fileName() *programFile {
	name := p.name()
	f := p.fileNamed[name.text]
	if f == nil {
		refuse(name.at, "%s is not a file of the program.", name.text)
	}
	return f
}

// ended records the FILE STATUS of an operation. A program without one, and
// without AT END where that applies, ends abnormally.
func (m *machine) ended(f *programFile, code string, handled bool, what string) {
	if f.status != nil {
		copy(f.status.bytes(m), code)
	} else if code[0] != '0' && !handled {
		raise("U4038", "%s of the file %s (DD %s) ended with file status %s: %s", what, f.name, f.dd, code, fileStatus[code])
	}
}

var fileStatus = map[string]string{
	"10": "there is no further record.", "35": "the step has no such DD statement.", "39": "the records of the data set have another length.",
	"41": "the file is open.", "42": "the file is not open.", "46": "the end of the file was read before.",
	"47": "the file is not open for input.", "48": "the file is not open for output.",
}

func (p *parser) openStatement() statement {
	type opening struct {
		file *programFile
		mode string
	}
	var list []opening
	for p.is("INPUT", "OUTPUT", "EXTEND", "I-O") {
		mode := p.next().text
		if mode == "I-O" {
			p.lacks("OPEN I-O")
		}
		for ok := true; ok; ok = p.operandAhead() {
			list = append(list, opening{p.fileName(), mode})
		}
	}
	if len(list) == 0 {
		p.wrong("INPUT, OUTPUT or EXTEND is expected")
	}
	return func(m *machine) signal {
		for _, o := range list {
			dd := m.files[o.file.dd]
			state := &m.open[o.file.index]
			code := "00"
			switch {
			case state.mode != "":
				code = "41"
			case dd == nil && o.file.optional && o.mode == "INPUT":
				*state, code = openFile{file: &file{}, mode: o.mode}, "05"
			case dd == nil:
				code = "35"
			case !dd.open(o.file.length):
				code = "39"
			default:
				*state = openFile{file: dd, mode: o.mode}
				if o.mode != "INPUT" {
					m.rewrite(dd, o.mode == "EXTEND")
				}
			}
			m.ended(o.file, code, false, "OPEN")
		}
		return onward
	}
}

func (p *parser) closeStatement() statement {
	var list []*programFile
	for ok := true; ok; ok = p.operandAhead() {
		list = append(list, p.fileName())
	}
	return func(m *machine) signal {
		for _, f := range list {
			code := "00"
			if m.open[f.index].mode == "" {
				code = "42"
			}
			m.open[f.index] = openFile{}
			m.ended(f, code, false, "CLOSE")
		}
		return onward
	}
}

func (p *parser) read() statement {
	f := p.fileName()
	p.accept("NEXT")
	p.accept("RECORD")
	var into *operand
	if p.accept("INTO") {
		into = p.receiver(false)
		p.movable(&operand{at: into.at, ref: &reference{it: f.records[0]}}, into)
	}
	end, not := p.handlers("AT", "END")
	p.accept("END-READ")
	record := &operand{ref: &reference{it: f.records[0]}}
	return func(m *machine) signal {
		state := &m.open[f.index]
		switch {
		case state.mode != "INPUT":
			m.ended(f, "47", false, "READ")
			return onward
		case state.ended:
			m.ended(f, "46", false, "READ")
			return onward
		}
		data := state.next.next(state.file.contents())
		if data == nil {
			state.ended = true
			m.ended(f, "10", end != nil, "READ")
			return m.block(end)
		}
		area := m.storage[f.records[0].area.slot]
		m.moved(len(area))
		copy(area, data)
		m.ended(f, "00", false, "READ")
		if into != nil {
			into.assign(m, record.sent(m)(into))
		}
		return m.block(not)
	}
}

func (p *parser) write() statement {
	at := p.peek().at
	r := p.reference()
	f := p.recordOf[r.it]
	if f == nil {
		refuse(at, "%s is not a record of a file.", r.it.name)
	}
	record := &operand{at: at, ref: r}
	var from *operand
	if p.accept("FROM") {
		from = p.operand()
		p.movable(from, record)
	}
	lines, page := (*operand)(nil), false
	if p.is("BEFORE") {
		p.lacks("WRITE BEFORE ADVANCING")
	}
	if p.accept("AFTER") {
		p.accept("ADVANCING")
		if page = p.accept("PAGE"); !page {
			lines = p.numericOperand()
			p.accept("LINE", "LINES")
		}
	}
	p.accept("END-WRITE")
	return func(m *machine) signal {
		if from != nil {
			record.assign(m, from.sent(m)(record))
		}
		state := m.open[f.index]
		if state.mode != "OUTPUT" && state.mode != "EXTEND" {
			m.ended(f, "48", false, "WRITE")
			return onward
		}
		if (page || lines != nil) && !state.file.sysout && !state.file.dummy {
			raise("U4038", "The simulator supports ADVANCING for SYSOUT only; DD %s is a data set.", f.dd)
		}
		if state.file.sysout {
			if page {
				m.print("\f")
			}
			if lines != nil {
				for n := lines.number(m); n.Cmp(whole(1)) > 0; n = new(big.Rat).Sub(n, whole(1)) {
					m.print("")
				}
			}
		}
		m.write(state.file, m.storage[r.it.area.slot][:f.length])
		m.ended(f, "00", false, "WRITE")
		return onward
	}
}
