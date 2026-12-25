package mainframe

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// run is the state of one job.
type run struct {
	*meter
	job     Job
	catalog map[string]*DataSet // cataloged data sets seen by the job; nil: known to be absent
	passed  map[string]*DataSet // temporary data sets
	changed map[string]bool
	read    map[string]bool
	codes   map[string]int
	aborted map[string]bool
	returns []int
	highest int
	ended   bool // a step ended abnormally
}

// file is a DD statement while its step runs.
type file struct {
	*dd
	input   []*DataSet // the concatenation when the step began
	length  int        // 0 until the first program that writes decides it
	written []byte     // what the step wrote, if it writes
	writes  bool
	fresh   bool // the data set did not exist when the step began
}

// contents is what a program reads now: what the step wrote takes the place of
// what the data set held before.
func (f *file) contents() []*DataSet {
	if f.writes {
		return []*DataSet{{Length: f.length, Data: f.written}}
	}
	return f.input
}

// cursor is a position in the records of a concatenation.
type cursor struct{ part, at int }

// next returns a record, or nil behind the last one.
func (c *cursor) next(parts []*DataSet) []byte {
	for ; c.part < len(parts); c.part, c.at = c.part+1, 0 {
		if d := parts[c.part]; d.Length > 0 && c.at+d.Length <= len(d.Data) {
			c.at += d.Length
			return d.Data[c.at-d.Length : c.at]
		}
	}
	return nil
}

func (r *run) code(step string) (int, bool) {
	if step == "" {
		return r.highest, true
	}
	code, ran := r.codes[step]
	return code, ran && !r.aborted[step]
}

func (r *run) abended(step string) bool {
	if step == "" {
		return r.ended
	}
	return r.aborted[step]
}

// Run runs the job to its end. A canceled ctx ends the job abnormally, like
// the operator's CANCEL. The error is one of Load; every other end is a Result.
func Run(ctx context.Context, job Job) (Result, error) {
	r := &run{
		meter: &meter{ctx: ctx, left: MaxWork}, job: job, catalog: map[string]*DataSet{}, passed: map[string]*DataSet{},
		changed: map[string]bool{}, read: map[string]bool{}, codes: map[string]int{}, aborted: map[string]bool{},
	}
	result := Result{Changed: map[string]*DataSet{}}
	var deck *jobDeck
	if err := caught(func() { deck = parseJCL(r.meter, job.JCL, job.Symbols) }); err != nil {
		result.Failure = "JCL ERROR: " + err.Error()
		return result, nil
	}
	err := caught(func() {
		for _, s := range deck.steps {
			failure := r.step(deck, s)
			if result.Failure == "" {
				result.Failure = failure
			}
			if strings.HasPrefix(failure, "JCL ERROR") || ctx.Err() != nil {
				break // The rest of the job does not run.
			}
		}
	})
	if broken := (*unread)(nil); errors.As(err, &broken) {
		return result, broken.error
	} else if err != nil {
		result.Failure = err.Error()
	}
	result.Code, result.Output = r.highest, r.output.String()
	for name := range r.changed {
		result.Changed[name] = r.catalog[name]
	}
	result.Read = slices.Sorted(maps.Keys(r.read))
	return result, nil
}

// note adds a line of the job log. It never fails: the log explains why a job
// ended, also when the job used up its output.
func (r *run) note(format string, args ...any) { fmt.Fprintf(&r.output, format+"\n", args...) }

// bypassed reports whether the step must not run.
func (r *run) bypassed(deck *jobDeck, s *step) bool {
	afterAbend := s.even || s.only
	for _, b := range s.branches {
		if b.test(r) == b.negated {
			return true
		}
		afterAbend = afterAbend || b.abend
	}
	if r.ended && !afterAbend || s.only && !r.ended {
		return true
	}
	for _, c := range append(slices.Clone(deck.conditions), s.conditions...) {
		r.spend(1 + len(r.returns))
		if c.step == "" {
			for _, code := range r.returns {
				if compares(c.code, c.operator, code) {
					return true
				}
			}
		} else if code, ran := r.code(c.step); ran && compares(c.code, c.operator, code) {
			return true
		}
	}
	return false
}

// step runs one step and applies the dispositions of its data sets. It returns
// why the step ended abnormally.
func (r *run) step(deck *jobDeck, s *step) string {
	label := s.name
	if label == "" {
		label = s.program
	}
	if r.bypassed(deck, s) {
		r.note("%s %s PGM=%s was bypassed.", deck.Name, label, s.program)
		return ""
	}
	r.scratch = 0
	files := map[string]*file{}
	err := caught(func() {
		for _, d := range s.dds {
			files[d.name] = r.allocate(d)
		}
	})
	if broken := (*unread)(nil); errors.As(err, &broken) {
		panic(broken)
	} else if refused := (*Unsupported)(nil); errors.As(err, &refused) {
		r.ended = true
		r.note("%s %s PGM=%s JCL ERROR: %s", deck.Name, label, s.program, refused.Message)
		return "JCL ERROR: step " + label + ", " + refused.Error()
	}
	program := s.program
	if alias, ok := r.job.Aliases[program]; ok {
		program = alias
	}
	code := 0
	if err == nil {
		err = caught(func() {
			if utility, ok := utilities[program]; ok {
				code = utility(r, s, files)
			} else if compiled := r.job.Programs.program(r.meter, program); compiled != nil {
				code = compiled.run(r, s, files)
			} else {
				raise("S806", "The application has no program %s, and it is not a utility that the simulator has.", program)
			}
		})
	}
	failure := ""
	if broken := (*unread)(nil); errors.As(err, &broken) {
		panic(broken)
	} else if stopped := (*abend)(nil); errors.As(err, &stopped) {
		failure = "ABEND " + stopped.code + " in step " + label + ", program " + s.program + ": " + stopped.message
	} else if err != nil {
		failure = "Step " + label + ", program " + s.program + ": " + err.Error()
	}
	if s.name != "" {
		r.codes[s.name] = code
		r.aborted[s.name] = failure != ""
	}
	if failure != "" {
		r.ended = true
		r.note("%s %s PGM=%s %s", deck.Name, label, s.program, failure)
	} else {
		r.highest = max(r.highest, code)
		r.returns = append(r.returns, code)
		r.note("%s %s PGM=%s RC=%04d", deck.Name, label, s.program, code)
	}
	for _, d := range s.dds {
		if f := files[d.name]; f != nil {
			r.dispose(f, failure != "")
		}
	}
	return failure
}

// find returns a data set, or nil when it does not exist.
func (r *run) find(name string) *DataSet {
	if strings.HasPrefix(name, "&&") {
		return r.passed[name]
	}
	found, known := r.catalog[name]
	if !known {
		var err error
		if found, err = r.job.Load(name); err != nil {
			panic(&unread{err})
		}
		if found != nil {
			r.hold(len(found.Data))
		}
		r.catalog[name] = found
	}
	return found
}

// allocate resolves a DD statement and those concatenated to it.
func (r *run) allocate(d *dd) *file {
	f, at := &file{dd: d, length: d.length}, d.where+", DD "+d.name
	for i, part := range append([]*dd{d}, d.more...) {
		r.borrow(256)
		found := part.cards
		switch {
		case part.dummy && len(d.more) > 0:
			refuse(at, "The simulator does not support DUMMY in a concatenation.")
		case part.dataSet != "":
			found = r.find(part.dataSet)
			if found == nil && (part.status == "OLD" || part.status == "SHR" || i > 0) {
				refuse(at, "The data set %s does not exist.", part.dataSet)
			}
			if found != nil && part.status == "NEW" {
				refuse(at, "The data set %s exists, and DISP asks for a new one.", part.dataSet)
			}
			if found == nil {
				f.fresh = true
				continue
			}
			if part.length != 0 && part.length != found.Length {
				refuse(at, "The data set %s has records of %d bytes, not %d.", part.dataSet, found.Length, part.length)
			}
			r.read[part.dataSet] = true
		case found == nil: // DUMMY or SYSOUT
			continue
		}
		if i > 0 && f.length != 0 && found.Length != f.length {
			refuse(at, "The concatenated data sets have records of %d and %d bytes.", f.length, found.Length)
		}
		f.length = found.Length
		f.input = append(f.input, found)
	}
	return f
}

// open prepares f for records of length bytes. It reports false when the
// record length of the data set is another one.
func (f *file) open(length int) bool {
	if f.dummy || f.sysout {
		return true
	}
	if f.length == 0 {
		f.length = length
	}
	return f.length == length
}

// rewrite begins the output of a program to f. Output to a data set with DISP=MOD
// and an extension go behind the records that are there.
func (r *run) rewrite(f *file, extend bool) {
	if len(f.more) > 0 {
		raise("U4038", "DD %s is a concatenation, which a program can only read.", f.name)
	}
	switch {
	case f.dummy || f.sysout:
		return
	case !extend && f.status != "MOD":
		f.written = nil
	case !f.writes:
		for _, part := range f.input {
			r.hold(len(part.Data))
			f.written = append(f.written, part.Data...)
		}
	}
	f.writes = true
}

func (r *run) write(f *file, record []byte) {
	r.moved(len(record))
	switch {
	case f.dummy:
		return
	case f.sysout:
		r.print(printable(record))
		return
	}
	if len(f.written)+f.length > MaxDataSet {
		raise("SB37", "The data set of DD %s would be larger than %d bytes.", f.name, MaxDataSet)
	}
	r.hold(f.length)
	f.written = appendFixed(f.written, record, f.length)
}

// dispose keeps or deletes the data sets of a DD statement at the end of a step.
func (r *run) dispose(f *file, abnormal bool) {
	for i, part := range append([]*dd{f.dd}, f.more...) {
		if part.dataSet == "" {
			continue
		}
		known, temporary := r.catalog, strings.HasPrefix(part.dataSet, "&&")
		if temporary {
			known = r.passed
		}
		existing := known[part.dataSet]
		left := existing
		if i == 0 && (f.writes || f.fresh) {
			left = &DataSet{Name: part.dataSet, Length: max(f.length, 1), Data: f.written}
			if !f.writes && f.length == 0 {
				left.Length = 80 // Nothing opened the new data set and its DD statement gives no LRECL.
			}
		}
		if !abnormal && part.normal == "DELETE" || abnormal && (part.abnormal == "DELETE" || part.abnormal == "PASS" && existing == nil) {
			left = nil // A data set that a failed step made is not passed on.
		}
		if known[part.dataSet] = left; left != existing && !temporary {
			r.changed[part.dataSet] = true
		}
	}
}

// printable shows a record in the job output, where only text can go.
func printable(record []byte) string {
	return strings.Map(func(c rune) rune {
		if c < ' ' || c > '~' {
			return '.'
		}
		return c
	}, string([]rune(latin(record))))
}

func latin(record []byte) string {
	var out strings.Builder
	for _, b := range record {
		out.WriteRune(rune(b))
	}
	return out.String()
}
