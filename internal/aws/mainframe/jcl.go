package mainframe

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Header is what a job says about itself before it runs.
type Header struct{ Name, Class string }

type parameter struct{ key, value string }

// dd is one DD statement. more holds the data sets concatenated to it.
type dd struct {
	name, where      string
	dataSet          string
	status           string // NEW, OLD, SHR or MOD
	normal, abnormal string // KEEP, DELETE, CATLG or PASS
	length           int
	sysout, dummy    bool
	cards            *DataSet // in-stream data
	more             []*dd
}

type step struct {
	name, program, parm, where string
	conditions                 []stepCondition
	even, only                 bool
	dds                        []*dd
	branches                   []branch // the IF statements around the step
}

type branch struct {
	test    func(*run) bool
	negated bool // the step is behind ELSE
	abend   bool // the expression asks about abends, so it decides after one
}

// stepCondition is one COND test: the step is bypassed when it holds.
type stepCondition struct {
	code     int
	operator string
	step     string
}

type jobDeck struct {
	Header
	conditions []stepCondition
	steps      []*step
}

var (
	jclName      = regexp.MustCompile(`^[A-Z$#@][A-Z0-9$#@]{0,7}$`)
	dataSetName  = regexp.MustCompile(`^[A-Z$#@][A-Z0-9$#@-]{0,7}(\.[A-Z$#@][A-Z0-9$#@-]{0,7})*$`)
	jclSymbol    = regexp.MustCompile(`&&?[A-Z$#@][A-Z0-9$#@]{0,7}\.?`)
	sysoutClass  = regexp.MustCompile(`^[A-Z0-9*]$`)
	jclCondition = regexp.MustCompile(`^\((\d{1,4}),(EQ|NE|LT|LE|GT|GE)(?:,([A-Z0-9$#@]{1,8}))?\)$`)
)

// ValidName reports whether name can name a cataloged data set.
func ValidName(name string) bool { return len(name) <= 44 && dataSetName.MatchString(name) }

// ParseHeader reads the JOB statement of a member, and reports what is wrong
// with the member as a whole.
func ParseHeader(ctx context.Context, jcl string, symbols map[string]string) (Header, error) {
	var deck *jobDeck
	err := caught(func() { deck = parseJCL(&meter{ctx: ctx, left: MaxWork}, jcl, symbols) })
	if err != nil {
		return Header{}, err
	}
	return deck.Header, nil
}

type jclReader struct {
	*meter
	lines   []string
	next    int
	symbols map[string]string
	deck    *jobDeck
	ifs     []branch
}

func parseJCL(m *meter, source string, symbols map[string]string) *jobDeck {
	if len(source) > MaxSource {
		refuse("", "The JCL is larger than %d bytes.", MaxSource)
	}
	r := &jclReader{meter: m, lines: strings.Split(strings.ReplaceAll(source, "\r\n", "\n"), "\n"), symbols: map[string]string{}}
	for name, value := range symbols {
		r.symbols[strings.ToUpper(name)] = value
	}
	for r.next < len(r.lines) {
		if !r.statement() {
			break
		}
	}
	if r.deck == nil {
		refuse("", "The member has no JOB statement.")
	}
	if len(r.ifs) > 0 {
		refuse("", "An IF statement has no ENDIF.")
	}
	if len(r.deck.steps) == 0 {
		refuse("", "The job has no EXEC statement.")
	}
	return r.deck
}

// card returns columns 1 to 72 of a line; the rest is the sequence field.
func (r *jclReader) card(line int) string {
	text := r.lines[line]
	if len(text) > 72 {
		text = text[:72]
	}
	return strings.TrimRight(text, " ")
}

// statement reads one statement with its continuations. It reports false at
// the null statement, which ends the job.
func (r *jclReader) statement() bool {
	first := r.next
	where := fmt.Sprintf("JCL line %d", first+1)
	card := r.card(first)
	r.next++
	r.spend(1)
	switch {
	case card == "" || strings.HasPrefix(card, "//*") || card == "/*":
		return true
	case card == "//":
		return false
	case !strings.HasPrefix(card, "//"):
		refuse(where, "The line is neither a JCL statement nor in-stream data of a DD statement.")
	}
	r.hold(512) // of the statement and its step, data set or symbol
	name, rest, _ := strings.Cut(card[2:], " ")
	operation, operands, _ := strings.Cut(strings.TrimLeft(rest, " "), " ")
	operands = strings.TrimLeft(operands, " ")
	if name != "" && !jclName.MatchString(name) {
		refuse(where, "%s is not a statement name. The simulator has no procedures, so no step stands in front of a DD name.", name)
	}
	if operation == "IF" {
		if len(r.ifs) == 15 {
			refuse(where, "IF statements are nested more than 15 deep.")
		}
		r.conditional(where, operands)
		return true
	}
	text, open := operandField(where, operands)
	var joined strings.Builder
	joined.WriteString(text)
	for open {
		r.spend(1)
		if r.next >= len(r.lines) || !strings.HasPrefix(r.card(r.next), "// ") {
			refuse(where, "The statement ends with a comma and is not continued.")
		}
		following := strings.TrimLeft(r.card(r.next)[2:], " ")
		var more string
		more, open = operandField(where, following)
		if joined.WriteString(more); joined.Len() > maxText {
			break // substitute refuses it
		}
		r.next++
	}
	field := r.substitute(where, joined.String())
	if r.deck == nil && operation != "JOB" {
		refuse(where, "The first statement must be JOB.")
	}
	switch operation {
	case "JOB":
		r.job(where, name, field)
	case "EXEC":
		r.exec(where, name, field)
	case "DD":
		r.dd(where, name, field)
	case "SET":
		for _, p := range parameters(where, field) {
			if !jclName.MatchString(p.key) {
				refuse(where, "SET needs symbol=value.")
			}
			r.symbols[p.key] = unquote(p.value)
		}
	case "ELSE", "ENDIF":
		if len(r.ifs) == 0 {
			refuse(where, "%s has no IF statement.", operation)
		}
		last := &r.ifs[len(r.ifs)-1]
		if operation == "ENDIF" {
			r.ifs = r.ifs[:len(r.ifs)-1]
		} else if last.negated {
			refuse(where, "The IF statement has two ELSE statements.")
		} else {
			last.negated = true
		}
	default:
		refuse(where, "The simulator does not support the JCL statement %s.", operation)
	}
	return true
}

// operandField cuts the comment from an operand field, and reports whether the
// field goes on in the next line.
func operandField(where, text string) (string, bool) {
	quoted := false
	for i := 0; i < len(text); i++ {
		if text[i] == '\'' {
			quoted = !quoted
		} else if text[i] == ' ' && !quoted {
			text = text[:i]
			break
		}
	}
	if quoted {
		refuse(where, "The simulator does not support a quoted string that goes on in the next line.")
	}
	return text, strings.HasSuffix(text, ",")
}

// substitute gives the symbols of a statement their values, and bounds and holds
// what comes out: a symbol of two bytes can stand for 255.
func (r *jclReader) substitute(where, field string) string {
	size := len(field)
	fits := func() {
		if size > maxText {
			refuse(where, "The statement is longer than %d bytes with the values of its symbols.", maxText)
		}
	}
	fits()
	field = jclSymbol.ReplaceAllStringFunc(field, func(found string) string {
		if strings.HasPrefix(found, "&&") {
			return found
		}
		name := strings.TrimSuffix(found[1:], ".")
		value, ok := r.symbols[name]
		if !ok {
			refuse(where, "The JCL symbol &%s has no value.", name)
		} else if len(value) > 255 {
			refuse(where, "The value of the JCL symbol &%s is longer than 255 characters.", name)
		}
		size += len(value) - len(found)
		fits()
		return value
	})
	r.hold(20 * size) // An IF statement makes this much of each byte, and no other statement makes more.
	return field
}

// split cuts text at the commas that are outside quotes and parentheses.
func split(where, text string) []string {
	var parts []string
	depth, start, quoted := 0, 0, false
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c == '\'':
			quoted = !quoted
		case quoted:
		case c == '(':
			depth++
		case c == ')':
			depth--
		case c == ',' && depth == 0:
			parts = append(parts, text[start:i])
			start = i + 1
		}
	}
	if quoted || depth != 0 {
		refuse(where, "Quotes or parentheses do not match in %s.", text)
	}
	return append(parts, text[start:])
}

func parameters(where, field string) []parameter {
	if field == "" {
		return nil
	}
	var out []parameter
	for _, part := range split(where, field) {
		key, value, found := strings.Cut(part, "=")
		if !found || strings.ContainsAny(key, "'(") {
			key, value = "", part
		}
		out = append(out, parameter{key, value})
	}
	return out
}

func unquote(text string) string {
	if len(text) >= 2 && text[0] == '\'' && text[len(text)-1] == '\'' {
		return strings.ReplaceAll(text[1:len(text)-1], "''", "'")
	}
	return text
}

// inside returns the parts of (a,b) or the single part of a.
func inside(where, text string) []string {
	if strings.HasPrefix(text, "(") && strings.HasSuffix(text, ")") {
		text = text[1 : len(text)-1]
	}
	return split(where, text)
}

func conditions(where, text string) (list []stepCondition, even, only bool) {
	parts := []string{text}
	if !jclCondition.MatchString(text) {
		parts = inside(where, text)
	}
	for _, part := range parts {
		switch match := jclCondition.FindStringSubmatch(part); {
		case part == "EVEN":
			even = true
		case part == "ONLY":
			only = true
		case match == nil:
			refuse(where, "COND=%s is not (code,operator) or (code,operator,step).", text)
		default:
			code, _ := strconv.Atoi(match[1])
			list = append(list, stepCondition{code, match[2], match[3]})
		}
	}
	return list, even, only
}

func (r *jclReader) job(where, name, field string) {
	if r.deck != nil {
		refuse(where, "A member holds one job; this is a second JOB statement.")
	}
	if name == "" {
		refuse(where, "The JOB statement has no name.")
	}
	r.deck = &jobDeck{Header: Header{Name: name, Class: "A"}}
	for _, p := range parameters(where, field) {
		switch p.key {
		case "", "MSGCLASS", "MSGLEVEL", "NOTIFY", "REGION", "TIME":
			// Accounting, the programmer's name and the parameters of the host
			// change nothing that the simulator has.
		case "CLASS":
			if len(p.value) != 1 || !strings.Contains("ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", p.value) {
				refuse(where, "CLASS must be one letter or digit.")
			}
			r.deck.Class = p.value
		case "COND":
			list, even, only := conditions(where, p.value)
			if even || only {
				refuse(where, "COND of a JOB statement takes no EVEN or ONLY.")
			}
			r.deck.conditions = list
		default:
			refuse(where, "The simulator does not support the JOB parameter %s.", p.key)
		}
	}
}

func (r *jclReader) exec(where, name, field string) {
	s := &step{name: name, where: where, branches: append([]branch(nil), r.ifs...)}
	for _, p := range parameters(where, field) {
		switch p.key {
		case "PGM":
			s.program = p.value
		case "PARM":
			s.parm = unquote(p.value)
			if strings.HasPrefix(p.value, "(") {
				parts := inside(where, p.value)
				for i := range parts {
					parts[i] = unquote(parts[i])
				}
				s.parm = strings.Join(parts, ",")
			}
			if len(s.parm) > 100 {
				refuse(where, "PARM is longer than 100 characters.")
			}
		case "COND":
			s.conditions, s.even, s.only = conditions(where, p.value)
		case "REGION", "TIME":
		case "", "PROC":
			refuse(where, "The simulator does not run JCL procedures, such as %s; use EXEC PGM=.", p.value)
		default:
			refuse(where, "The simulator does not support the EXEC parameter %s.", p.key)
		}
	}
	if !jclName.MatchString(s.program) {
		refuse(where, "The EXEC statement names no program with PGM=.")
	}
	if len(r.deck.steps) == maxSteps {
		refuse(where, "The job has more than %d steps.", maxSteps)
	}
	r.deck.steps = append(r.deck.steps, s)
}

func (r *jclReader) dd(where, name, field string) {
	if len(r.deck.steps) == 0 {
		refuse(where, "A DD statement must follow an EXEC statement.")
	}
	s := r.deck.steps[len(r.deck.steps)-1]
	d := &dd{name: name, where: where, status: "NEW"}
	given := parameters(where, field)
	if len(given) == 0 {
		refuse(where, "The DD statement has no parameters.")
	}
	attributes := func(p parameter) {
		switch p.key {
		case "RECFM":
			if p.value != "F" && p.value != "FB" {
				refuse(where, "The simulator supports RECFM F and FB, not %s.", p.value)
			}
		case "LRECL":
			d.length, _ = strconv.Atoi(p.value)
			if d.length < 1 || d.length > MaxRecord {
				refuse(where, "LRECL must be a number from 1 to %d.", MaxRecord)
			}
		case "BLKSIZE", "DSORG", "BUFNO":
			if p.key == "DSORG" && p.value != "PS" {
				refuse(where, "The simulator supports DSORG=PS, not %s.", p.value)
			}
		default:
			refuse(where, "The simulator does not support the DCB parameter %s.", p.key)
		}
	}
	for _, p := range given {
		switch p.key {
		case "":
			switch p.value {
			case "*", "DATA":
				d.cards = &DataSet{Length: 80, Data: r.cards(p.value == "DATA")}
			case "DUMMY":
				d.dummy = true
			default:
				refuse(where, "The simulator does not support the DD parameter %s.", p.value)
			}
		case "DSN", "DSNAME":
			d.dataSet = p.value
			if !ValidName(strings.TrimPrefix(p.value, "&&")) {
				refuse(where, "%s is not a data set name. The simulator does not support members, generations and references to other steps.", p.value)
			}
		case "DISP":
			r.disposition(where, d, inside(where, p.value))
		case "DCB":
			for _, inner := range parameters(where, strings.Join(inside(where, p.value), ",")) {
				attributes(inner)
			}
		case "RECFM", "LRECL", "BLKSIZE", "DSORG":
			attributes(p)
		case "SYSOUT":
			if class := inside(where, p.value); len(class) != 1 || !sysoutClass.MatchString(class[0]) {
				refuse(where, "The simulator supports SYSOUT=* and SYSOUT=class, not %s: it has no writers and forms.", p.value)
			}
			d.sysout = true
		case "SPACE", "UNIT", "HOLD", "OUTLIM":
			// A data set takes the space it needs, on no device.
		default:
			refuse(where, "The simulator does not support the DD parameter %s.", p.key)
		}
	}
	switch {
	case d.cards != nil && (d.sysout || d.dummy || d.dataSet != ""), d.sysout && d.dataSet != "":
		refuse(where, "The simulator supports only one of in-stream data, SYSOUT and DSN in a DD statement.")
	case d.cards != nil && d.length != 0 && d.length != d.cards.Length:
		refuse(where, "In-stream data has records of %d bytes, not %d.", d.cards.Length, d.length)
	}
	if d.normal == "" {
		d.normal = map[bool]string{true: "DELETE", false: "KEEP"}[d.status == "NEW"]
	}
	if d.abnormal == "" {
		d.abnormal = d.normal
	}
	if d.dataSet == "NULLFILE" {
		d.dummy = true
	}
	if d.dummy {
		d.dataSet = "" // The data set that a dummy names is neither read nor written, kept or deleted.
	} else if d.dataSet == "" && !d.sysout && d.cards == nil {
		d.dataSet = "&&" + where // a data set for the length of the step
		d.normal, d.abnormal = "DELETE", "DELETE"
	}
	if d.normal == "PASS" && !d.dummy && !strings.HasPrefix(d.dataSet, "&&") {
		refuse(where, "The simulator passes only temporary data sets (&&name) to later steps; use CATLG.")
	}
	if name == "" {
		if len(s.dds) == 0 {
			refuse(where, "The DD statement has no name.")
		}
		first := s.dds[len(s.dds)-1]
		first.more = append(first.more, d)
		return
	}
	r.spend(len(s.dds))
	for _, other := range s.dds {
		if other.name == name {
			refuse(where, "The step has two DD statements named %s.", name)
		}
	}
	s.dds = append(s.dds, d)
}

func (r *jclReader) disposition(where string, d *dd, parts []string) {
	allowed := []string{"NEW OLD SHR MOD", "KEEP DELETE CATLG PASS", "KEEP DELETE CATLG"}
	targets := []*string{&d.status, &d.normal, &d.abnormal}
	if len(parts) > 3 {
		refuse(where, "DISP has more than three parts.")
	}
	for i, part := range parts {
		if part == "" {
			continue
		}
		if !strings.Contains(" "+allowed[i]+" ", " "+part+" ") {
			refuse(where, "The simulator supports %s as part %d of DISP, not %s.", strings.ReplaceAll(allowed[i], " ", ", "), i+1, part)
		}
		*targets[i] = part
	}
}

// cards reads in-stream data up to /* or, for DD *, the next statement.
func (r *jclReader) cards(all bool) []byte {
	var records []byte
	for ; r.next < len(r.lines); r.next++ {
		line := strings.TrimRight(r.lines[r.next], "\r")
		if strings.HasPrefix(line, "/*") {
			r.next++
			break
		}
		if !all && strings.HasPrefix(line, "//") || r.next == len(r.lines)-1 && line == "" {
			break
		}
		r.hold(80)
		records = appendFixed(records, []byte(line), 80)
	}
	return records
}

// appendFixed adds one record of length bytes, which it cuts or fills with blanks.
func appendFixed(records, data []byte, length int) []byte {
	records = append(records, data[:min(len(data), length)]...)
	for i := len(data); i < length; i++ {
		records = append(records, ' ')
	}
	return records
}

var jclIfToken = regexp.MustCompile(`\s*(\(|\)|&|\||<=|>=|¬=|!=|<|>|=|¬|!|[A-Z0-9$#@]+(?:\.[A-Z0-9$#@]+)?|\S)`)

// conditional reads IF expression THEN.
func (r *jclReader) conditional(where, text string) {
	expression, rest, found := strings.Cut(r.substitute(where, text)+" ", " THEN ")
	if !found || strings.TrimSpace(rest) != "" {
		refuse(where, "An IF statement must be IF expression THEN on one line.")
	}
	p := &ifParser{where: where}
	for _, match := range jclIfToken.FindAllStringSubmatch(expression, -1) {
		p.tokens = append(p.tokens, match[1])
	}
	test := p.either()
	if p.peek() != "" {
		refuse(where, "The IF expression is not understood at %s.", p.peek())
	}
	r.ifs = append(r.ifs, branch{test: test, abend: p.abend})
}

type ifParser struct {
	where  string
	tokens []string
	depth  int
	abend  bool
}

func (p *ifParser) peek() string {
	if len(p.tokens) == 0 {
		return ""
	}
	return p.tokens[0]
}

func (p *ifParser) take(options ...string) bool {
	for _, option := range options {
		if len(p.tokens) > 0 && p.peek() == option {
			p.tokens = p.tokens[1:]
			return true
		}
	}
	return false
}

func (p *ifParser) either() func(*run) bool {
	left := p.both()
	for p.take("|", "OR") {
		a, b := left, p.both()
		left = func(r *run) bool { return a(r) || b(r) }
	}
	return left
}

func (p *ifParser) both() func(*run) bool {
	left := p.single()
	for p.take("&", "AND") {
		a, b := left, p.single()
		left = func(r *run) bool { return a(r) && b(r) }
	}
	return left
}

func (p *ifParser) single() func(*run) bool {
	if p.depth++; p.depth > 50 {
		refuse(p.where, "The IF expression is nested too deeply.")
	}
	defer func() { p.depth-- }()
	if p.take("¬", "!", "NOT") {
		inner := p.single()
		return func(r *run) bool { return !inner(r) }
	}
	if p.take("(") {
		inner := p.either()
		if !p.take(")") {
			refuse(p.where, "The IF expression lacks a closing parenthesis.")
		}
		return inner
	}
	name, subject := "", p.peek()
	p.take(subject)
	if before, after, found := strings.Cut(subject, "."); found {
		name, subject = before, after
	}
	switch subject {
	case "ABEND":
		p.abend = true
		return p.truth(func(r *run) bool { return r.abended(name) })
	case "RUN":
		return p.truth(func(r *run) bool { _, ran := r.codes[name]; return ran })
	case "RC":
	default:
		refuse(p.where, "The simulator supports RC, ABEND and step.RUN in an IF expression, not %s.", subject)
	}
	operator := p.peek()
	p.take(operator)
	if p.peek() == "=" && (operator == "<" || operator == ">") {
		p.take("=")
		operator += "="
	}
	code, err := strconv.Atoi(p.peek())
	names := map[string]string{"=": "EQ", "¬=": "NE", "!=": "NE", "<": "LT", ">": "GT", "<=": "LE", ">=": "GE"}
	if long, ok := names[operator]; ok {
		operator = long
	}
	if err != nil || !strings.Contains(" EQ NE LT GT LE GE ", " "+operator+" ") {
		refuse(p.where, "The IF expression needs RC, an operator and a number.")
	}
	p.take(p.peek())
	return func(r *run) bool {
		actual, ran := r.code(name)
		return ran && compares(actual, operator, code)
	}
}

// truth reads the optional = TRUE or = FALSE behind ABEND and RUN.
func (p *ifParser) truth(test func(*run) bool) func(*run) bool {
	if !p.take("=", "EQ") {
		return test
	}
	expected := p.peek() == "TRUE"
	if !p.take("TRUE", "FALSE") {
		refuse(p.where, "ABEND and RUN can be compared with TRUE and FALSE.")
	}
	return func(r *run) bool { return test(r) == expected }
}

func compares(a int, operator string, b int) bool {
	switch operator {
	case "EQ":
		return a == b
	case "NE":
		return a != b
	case "LT":
		return a < b
	case "LE":
		return a <= b
	case "GT":
		return a > b
	}
	return a >= b
}
