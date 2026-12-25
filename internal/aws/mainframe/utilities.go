package mainframe

import (
	"bytes"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// utilities are the programs that every application can run. Each reports its
// return code.
var utilities = map[string]func(*run, *step, map[string]*file) int{
	"IEFBR14":  func(*run, *step, map[string]*file) int { return 0 },
	"IEBGENER": generate, "ICEGENER": generate,
	"SORT": sortRecords, "DFSORT": sortRecords, "SYNCSORT": sortRecords, "ICEMAN": sortRecords,
	"IDCAMS": accessMethod,
}

// IsUtility reports whether a JCL can run the program without the application
// having it.
func IsUtility(name string) bool { return utilities[name] != nil }

func need(files map[string]*file, name string) *file {
	f := files[name]
	if f == nil {
		raise("U0016", "The step has no DD statement %s.", name)
	}
	return f
}

// report prints what a utility did.
func (r *run) report(format string, args ...any) { r.print(fmt.Sprintf(format, args...)) }

// controls returns the control statements of a DD, without their sequence field.
func controls(r *run, f *file) []string {
	var lines []string
	if f != nil {
		parts, at := f.contents(), cursor{}
		for record := at.next(parts); record != nil; record = at.next(parts) {
			r.borrow(32 + len(record))
			lines = append(lines, strings.TrimRight(string(record[:min(len(record), 72)]), " "))
		}
	}
	return lines
}

// copyRecords copies a whole data set, whose records keep their length.
func copyRecords(r *run, in, out *file) int {
	if !out.open(in.length) {
		raise("U0016", "The records of DD %s have %d bytes and those of DD %s have %d. The simulator copies without changing the length.", in.name, in.length, out.name, out.length)
	}
	parts, at, count := in.contents(), cursor{}, 0
	r.rewrite(out, false)
	for record := at.next(parts); record != nil; record = at.next(parts) {
		r.write(out, record)
		count++
	}
	return count
}

func generate(r *run, _ *step, files map[string]*file) int {
	for _, line := range controls(r, files["SYSIN"]) {
		if line != "" {
			refuse("SYSIN", "The simulator runs IEBGENER without control statements only.")
		}
	}
	r.report("IEBGENER copied %d records.", copyRecords(r, need(files, "SYSUT1"), need(files, "SYSUT2")))
	return 0
}

// sortField is one (position,length,format,order) or a compared constant.
type sortField struct {
	at, length int
	format     string
	descending bool
}

type sortTest struct {
	field, other *sortField
	text         []byte
	number       *big.Rat
	operator     string
}

type sortControl struct {
	fields    []sortField
	copies    bool
	sums      []sortField
	unique    bool // SUM FIELDS=NONE
	groups    [][]sortTest
	omit      bool
	hasFilter bool
}

var (
	sortStatement = regexp.MustCompile(`^(SORT|SUM|INCLUDE|OMIT|OPTION|END)\b\s*(.*)$`)
	sortText      = regexp.MustCompile(`^C'(.*)'$`)
)

func (r *run) sortControls(lines []string) sortControl {
	c := sortControl{}
	seen := map[string]bool{}
	for i := 0; i < len(lines); i++ {
		text := strings.TrimSpace(lines[i])
		if text == "" || strings.HasPrefix(lines[i], "*") {
			continue
		}
		for strings.HasSuffix(text, ",") && i+1 < len(lines) {
			i++
			r.moved(len(text))
			text += strings.TrimSpace(lines[i])
		}
		if seen["END"] {
			refuse("SYSIN", "The sort control statement %q is behind END, where SORT reads nothing.", text)
		}
		match := sortStatement.FindStringSubmatch(text)
		if match == nil {
			refuse("SYSIN", "The simulator does not support the sort control statement %q.", text)
		}
		verb, operand := match[1], strings.ReplaceAll(match[2], " ", "")
		if strings.Contains(match[2], "'") {
			operand = match[2]
		}
		if seen[verb] || (verb == "INCLUDE" && seen["OMIT"]) || (verb == "OMIT" && seen["INCLUDE"]) {
			refuse("SYSIN", "The sort control statement %s is given twice or together with its opposite.", verb)
		}
		seen[verb] = true
		value, isFields := strings.CutPrefix(operand, "FIELDS=")
		switch {
		case verb == "END":
		case verb == "OPTION" && operand == "COPY", verb == "SORT" && value == "COPY" && isFields:
			c.copies = true
		case verb == "OPTION" && operand == "EQUALS":
		case verb == "SORT" && isFields:
			c.fields = r.sortFields(value, true)
		case verb == "SUM" && operand == "FIELDS=NONE":
			c.unique = true
		case verb == "SUM" && isFields:
			c.sums = r.sortFields(value, false)
			for _, f := range c.sums {
				if f.format == "CH" {
					refuse("SYSIN", "SUM needs numeric fields.")
				}
			}
		case (verb == "INCLUDE" || verb == "OMIT") && strings.HasPrefix(operand, "COND="):
			c.hasFilter, c.omit = true, verb == "OMIT"
			c.groups = r.sortFilter(strings.TrimPrefix(operand, "COND="))
		default:
			refuse("SYSIN", "The simulator does not support the sort control statement %q.", text)
		}
	}
	if !c.copies && len(c.fields) == 0 {
		refuse("SYSIN", "The step has no SORT FIELDS= statement.")
	}
	if (c.unique || len(c.sums) > 0) && len(c.fields) == 0 {
		refuse("SYSIN", "SUM needs SORT FIELDS=.")
	}
	return c
}

func (r *run) sortFields(text string, ordered bool) []sortField {
	text, format, _ := strings.Cut(text, ",FORMAT=")
	parts := inside("SYSIN", text)
	r.borrow(64 * len(parts)) // of the parts and the fields made of them
	width := 3
	if ordered {
		width++
	}
	if format != "" {
		width--
	}
	if len(parts)%width != 0 {
		refuse("SYSIN", "The fields %s are not groups of %d values.", text, width)
	}
	var fields []sortField
	for group := range slices.Chunk(parts, width) {
		of, order := format, "A"
		if format == "" {
			of = group[2]
		}
		if ordered {
			order = group[width-1]
		}
		if order != "A" && order != "D" {
			refuse("SYSIN", "The order must be A or D, not %s.", order)
		}
		f := newSortField(group[0], group[1], of)
		f.descending = order == "D"
		fields = append(fields, f)
	}
	return fields
}

func newSortField(position, length, format string) sortField {
	at, err1 := strconv.Atoi(position)
	n, err2 := strconv.Atoi(length)
	if err1 != nil || err2 != nil || at < 1 || n < 1 || at+n-1 > MaxRecord {
		refuse("SYSIN", "%s,%s is not a position and a length.", position, length)
	}
	if format != "CH" && format != "ZD" && format != "PD" && format != "BI" {
		refuse("SYSIN", "The simulator supports the sort formats CH, ZD, PD and BI, not %s.", format)
	}
	if (format == "ZD" || format == "PD") && n > 18 {
		refuse("SYSIN", "A numeric sort field has at most 18 bytes.")
	}
	return sortField{at: at - 1, length: n, format: format}
}

// sortFilter reads (p,l,f,op,value[,AND|OR,...]). AND binds tighter than OR.
func (r *run) sortFilter(text string) [][]sortTest {
	parts := inside("SYSIN", text)
	r.borrow(64 * len(parts))
	groups := [][]sortTest{nil}
	for {
		if len(parts) < 5 {
			refuse("SYSIN", "The condition %s is not understood.", text)
		}
		f := newSortField(parts[0], parts[1], parts[2])
		test := sortTest{field: &f, operator: parts[3]}
		if !strings.Contains(" EQ NE LT LE GT GE ", " "+test.operator+" ") {
			refuse("SYSIN", "The comparison %s is not understood.", test.operator)
		}
		used := 5
		literal := sortText.FindStringSubmatch(parts[4])
		number, isNumber := constant(parts[4])
		switch {
		case literal != nil && (f.format == "CH" || f.format == "BI"):
			test.text = []byte(strings.ReplaceAll(literal[1], "''", "'"))
		case len(parts) >= 7 && isNumber && (parts[6] == "CH" || parts[6] == "ZD" || parts[6] == "PD" || parts[6] == "BI"):
			other := newSortField(parts[4], parts[5], parts[6])
			if (other.format == "ZD" || other.format == "PD") != (f.format == "ZD" || f.format == "PD") {
				refuse("SYSIN", "The simulator does not compare a numeric field with a character field.")
			}
			test.other, used = &other, 7
		case isNumber && (f.format == "ZD" || f.format == "PD"):
			test.number = number.number
		default:
			refuse("SYSIN", "The constant %s does not fit the format %s.", parts[4], f.format)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], test)
		parts = parts[used:]
		if len(parts) == 0 {
			return groups
		}
		switch parts[0] {
		case "AND", "&":
		case "OR", "|":
			groups = append(groups, nil)
		default:
			refuse("SYSIN", "The condition goes on with %s instead of AND or OR.", parts[0])
		}
		parts = parts[1:]
	}
}

func (f *sortField) of(record []byte) []byte { return record[f.at : f.at+f.length] }

func (f *sortField) number(record []byte) *big.Rat {
	n := zoned(f.of(record), 0)
	if f.format == "PD" {
		n = packed(f.of(record), 0)
	}
	if n == nil {
		raise("S0C7", "Bytes %d to %d of a record are not a %s number.", f.at+1, f.at+f.length, f.format)
	}
	return n
}

func (f *sortField) compare(a, b []byte) int {
	order := 0
	if f.format == "CH" || f.format == "BI" {
		order = bytes.Compare(f.of(a), f.of(b))
	} else {
		order = f.number(a).Cmp(f.number(b))
	}
	if f.descending {
		return -order
	}
	return order
}

func (t *sortTest) holds(record []byte) bool {
	order := 0
	switch {
	case t.number != nil:
		order = t.field.number(record).Cmp(t.number)
	case t.other != nil && t.field.format != "CH" && t.field.format != "BI":
		order = t.field.number(record).Cmp(t.other.number(record))
	case t.other != nil:
		order = comparePadded(t.field.of(record), t.other.of(record))
	default:
		order = comparePadded(t.field.of(record), t.text)
	}
	return compares(order, t.operator, 0)
}

// comparePadded compares text as if the shorter one ended in blanks.
func comparePadded(a, b []byte) int {
	for i := range max(len(a), len(b)) {
		x, y := byte(' '), byte(' ')
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			return int(x) - int(y)
		}
	}
	return 0
}

func (c *sortControl) keeps(r *run, record []byte) bool {
	if !c.hasFilter {
		return true
	}
	matched := slices.ContainsFunc(c.groups, func(group []sortTest) bool {
		return !slices.ContainsFunc(group, func(t sortTest) bool { r.moved(t.field.length); return !t.holds(record) })
	})
	return matched != c.omit
}

func sortRecords(r *run, _ *step, files map[string]*file) int {
	in, out := need(files, "SORTIN"), need(files, "SORTOUT")
	c := r.sortControls(controls(r, need(files, "SYSIN")))
	reach := 0
	for _, f := range slices.Concat(c.fields, c.sums) {
		reach = max(reach, f.at+f.length)
	}
	for _, group := range c.groups {
		for _, t := range group {
			reach = max(reach, t.field.at+t.field.length)
			if t.other != nil {
				reach = max(reach, t.other.at+t.other.length)
			}
		}
	}
	parts, at, count := in.contents(), cursor{}, 0
	if reach > in.length && at.next(parts) != nil {
		raise("U0016", "A sort field reaches byte %d, and the records of SORTIN have %d.", reach, in.length)
	}
	var kept [][]byte
	at = cursor{}
	for record := at.next(parts); record != nil; record = at.next(parts) {
		count++
		r.moved(len(record))
		if c.keeps(r, record) {
			r.borrow(48) // the slice, and as much again where it grows
			kept = append(kept, record)
		}
	}
	key := func(a, b []byte) int {
		for i := range c.fields {
			r.moved(c.fields[i].length)
			if order := c.fields[i].compare(a, b); order != 0 {
				return order
			}
		}
		return 0
	}
	if len(c.fields) > 0 {
		slices.SortStableFunc(kept, key)
	}
	if c.unique || len(c.sums) > 0 {
		kept = r.sumRecords(kept, c.sums, key)
	}
	if !out.open(in.length) {
		raise("U0016", "The records of SORTIN have %d bytes and those of SORTOUT have %d.", in.length, out.length)
	}
	r.rewrite(out, false)
	for _, record := range kept {
		r.write(out, record)
	}
	r.report("SORT read %d records and wrote %d.", count, len(kept))
	return 0
}

// sumRecords joins sorted records of equal key into the first one. When a sum
// does not fit its field, the record stays apart, as DFSORT leaves it.
func (r *run) sumRecords(records [][]byte, sums []sortField, key func(a, b []byte) int) [][]byte {
	var out [][]byte
	r.borrow(48 * len(records))
	for _, record := range records {
		if len(out) == 0 || key(out[len(out)-1], record) != 0 {
			out = append(out, record)
			continue
		}
		r.borrow(len(record))
		total := bytes.Clone(out[len(out)-1])
		fits := true
		for i := range sums {
			f := &sums[i]
			r.moved(f.length)
			if f.format == "BI" {
				a, b := new(big.Int).SetBytes(f.of(total)), new(big.Int).SetBytes(f.of(record))
				if a.Add(a, b); a.BitLen() > 8*f.length {
					fits = false
					break
				}
				a.FillBytes(f.of(total))
				continue
			}
			sum := new(big.Rat).Add(f.number(total), f.number(record))
			digits := f.length
			if f.format == "PD" {
				digits = 2*f.length - 1
			}
			if fits = new(big.Int).Abs(sum.Num()).Cmp(tenTo(digits)) < 0; !fits {
				break
			}
			if f.format == "PD" {
				putPacked(f.of(total), sum.Num(), true)
			} else {
				putZoned(f.of(total), sum.Num(), true)
			}
		}
		if fits {
			out[len(out)-1] = total
		} else {
			out = append(out, record)
		}
	}
	return out
}

var (
	idcamsDelete = regexp.MustCompile(`^DELETE (?:\(([A-Z0-9$#@. -]+)\)|([A-Z0-9$#@.-]+))(?: PURGE| NONVSAM| CLUSTER)*$`)
	idcamsRepro  = regexp.MustCompile(`^REPRO (INFILE|IFILE|INDATASET|IDS)\(([A-Z0-9$#@.-]+)\) (OUTFILE|OFILE|OUTDATASET|ODS)\(([A-Z0-9$#@.-]+)\)$`)
	idcamsSet    = regexp.MustCompile(`^SET (MAXCC|LASTCC) ?(?:=|EQ) ?(\d{1,2})$`)
	idcamsIf     = regexp.MustCompile(`^IF (MAXCC|LASTCC) ?(=|EQ|NE|LT|LE|GT|GE|<|>|<=|>=) ?(\d{1,2}) THEN (.+)$`)
	idcamsSpaces = regexp.MustCompile(`\s+`)
	idcamsNote   = regexp.MustCompile(`/\*.*?\*/`)
)

// idcams is one command: a deletion, a copy, or a new value of a condition code.
type idcams struct {
	test     string // MAXCC or LASTCC, for a command behind IF
	operator string
	expected int
	names    []string // DELETE
	in, out  string   // REPRO
	set      string   // MAXCC or LASTCC
	code     int
}

// accessMethod runs the commands of IDCAMS for sequential data sets. It reads
// all of them first: a command that the simulator does not have must not leave
// the work of those before it.
func accessMethod(r *run, _ *step, files map[string]*file) int {
	var commands []idcams
	lines := controls(r, need(files, "SYSIN"))
	for i := 0; i < len(lines); i++ {
		text := strings.TrimSpace(idcamsNote.ReplaceAllString(lines[i], ""))
		for strings.HasSuffix(text, "-") && i+1 < len(lines) {
			i++
			r.moved(len(text))
			text = strings.TrimSuffix(text, "-") + " " + strings.TrimSpace(idcamsNote.ReplaceAllString(lines[i], ""))
		}
		text = strings.ReplaceAll(strings.TrimSpace(idcamsSpaces.ReplaceAllString(text, " ")), " (", "(")
		if text = strings.Replace(text, "DELETE(", "DELETE (", 1); text != "" {
			r.borrow(256 + 8*len(text))
			commands = append(commands, readCommand(text))
		}
	}
	codes := map[string]int{"MAXCC": 0, "LASTCC": 0}
	for _, c := range commands {
		if c.test != "" && !compares(codes[c.test], c.operator, c.expected) {
			continue
		}
		if c.set == "MAXCC" {
			codes["MAXCC"] = c.code
		} else {
			if c.set == "" {
				c.code = r.command(c, files)
			}
			codes["LASTCC"], codes["MAXCC"] = c.code, max(codes["MAXCC"], c.code)
		}
		if codes["MAXCC"] == 16 {
			break // 16 ends the processing
		}
	}
	return codes["MAXCC"]
}

func readCommand(text string) idcams {
	c, rest := idcams{}, text
	if match := idcamsIf.FindStringSubmatch(text); match != nil {
		names := map[string]string{"=": "EQ", "<": "LT", ">": "GT", "<=": "LE", ">=": "GE"}
		c.test, c.operator, rest = match[1], match[2], match[4]
		if long, ok := names[c.operator]; ok {
			c.operator = long
		}
		c.expected, _ = strconv.Atoi(match[3])
	}
	if match := idcamsSet.FindStringSubmatch(rest); match != nil {
		c.set = match[1]
		c.code, _ = strconv.Atoi(match[2])
		c.code = min(c.code, 16)
	} else if match := idcamsDelete.FindStringSubmatch(rest); match != nil {
		c.names = strings.Fields(match[1] + match[2])
		for _, name := range c.names {
			if !ValidName(name) {
				refuse("SYSIN", "%s is not the name of a data set.", name)
			}
		}
	} else if match := idcamsRepro.FindStringSubmatch(rest); match != nil {
		if strings.HasSuffix(match[1], "DATASET") || match[1] == "IDS" || strings.HasSuffix(match[3], "DATASET") || match[3] == "ODS" {
			refuse("SYSIN", "The simulator supports REPRO with INFILE and OUTFILE, which name DD statements.")
		}
		c.in, c.out = match[2], match[4]
	} else {
		refuse("SYSIN", "The simulator does not support the IDCAMS command %q. It has DELETE, REPRO, SET, and IF with one of them behind THEN, in the same line or after a hyphen.", text)
	}
	return c
}

// command runs a deletion or a copy.
func (r *run) command(c idcams, files map[string]*file) int {
	if c.in != "" {
		r.report("IDCAMS REPRO copied %d records.", copyRecords(r, need(files, c.in), need(files, c.out)))
		return 0
	}
	code := 0
	for _, name := range c.names {
		if r.find(name) == nil {
			r.report("IDCAMS DELETE %s: the data set does not exist.", name)
			code = 8
			continue
		}
		r.catalog[name], r.changed[name] = nil, true
		r.report("IDCAMS DELETE %s: deleted.", name)
	}
	return code
}
