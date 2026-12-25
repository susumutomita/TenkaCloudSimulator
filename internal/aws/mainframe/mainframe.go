// Package mainframe runs the batch jobs of AWS Mainframe Modernization
// applications: a subset of JCL, of COBOL and of the usual batch utilities.
//
// It is an interpreter inside the simulator, not the Rocket Software or AWS
// Transform runtime. A job reads and writes only the data sets that its caller
// hands over: the package opens no file, socket or process, so a program that a
// participant uploads cannot reach the host. Work, storage and output are
// bounded, and what the subset lacks is refused by name instead of being skipped.
package mainframe

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Limits of one job. All of them are simulator choices.
const (
	MaxWork    = 5_000_000 // units that meter counts
	MaxMemory  = 32 << 20  // bytes that meter counts
	MaxOutput  = 256 << 10 // bytes of SYSOUT
	MaxDataSet = 1 << 20   // bytes of one data set
	MaxStorage = 1 << 20   // bytes of the data items of one program
	MaxSource  = 256 << 10 // bytes of one JCL or COBOL member
	MaxRecord  = 32760     // bytes of one record, the z/OS maximum LRECL
	maxSteps   = 100
	maxText    = 16 << 10 // bytes of one JCL statement with its continuations
	maxMessage = 500
)

// Limits of the programs of one Library together. A COPY member counts each
// time it is copied.
const (
	MaxLibrary = 2 << 20 // bytes
	MaxWords   = 50_000
	wordMemory = 512 // bytes of a word with what the parser makes of it
)

// DataSet is a sequential data set of fixed-length records in ASCII.
type DataSet struct {
	Name   string
	Length int    // LRECL
	Data   []byte // the records, one behind the other
}

// Job is one submission.
type Job struct {
	JCL      string
	Programs *Library
	Aliases  map[string]string // program name in the JCL -> program that runs
	Symbols  map[string]string // values of JCL symbols that the job does not set
	Now      time.Time         // what ACCEPT FROM DATE reads
	// Load returns a cataloged data set, or nil. It is called at most once a name.
	Load func(name string) (*DataSet, error)
}

// Result is how a job ended. Changed holds the data sets that the job left in
// the catalog with new contents, and nil for those it deleted.
type Result struct {
	Code    int    // highest return code of the steps that ran
	Failure string // why the job ended abnormally: an abend, a JCL error, a refusal
	Output  string
	Changed map[string]*DataSet
	Read    []string
}

// Unsupported is a refusal of something that the subset does not have, or of
// source that is wrong.
type Unsupported struct {
	Where   string
	Message string
}

func (u *Unsupported) Error() string {
	if u.Where == "" {
		return u.Message
	}
	return u.Where + ": " + u.Message
}

// abend ends a step abnormally. Codes that start with S or U are those of the
// same event on z/OS; the text is the simulator's own.
type abend struct{ code, message string }

func (a *abend) Error() string { return "ABEND " + a.code + ": " + a.message }

// raise and refuse unwind an interpreter that is deep in nested statements;
// caught turns them back into an error at the boundary of the interpreter.
func raise(code, format string, args ...any)   { panic(&abend{code, says(format, args)}) }
func refuse(where, format string, args ...any) { panic(&Unsupported{where, says(format, args)}) }

// says cuts a message, which can quote a long statement of a participant.
func says(format string, args []any) string {
	text := fmt.Sprintf(format, args...)
	if len(text) > maxMessage {
		text = strings.ToValidUTF8(text[:maxMessage], "") + "..."
	}
	return text
}

// unread carries an error of Load through the interpreter.
type unread struct{ error }

func caught(run func()) (err error) {
	defer func() {
		switch thrown := recover().(type) {
		case nil:
		case *abend:
			err = thrown
		case *Unsupported:
			err = thrown
		case *unread:
			err = thrown
		default:
			// A defect of the interpreter must end the job, not the simulator
			// that a program of a participant runs in.
			err = &Unsupported{Message: fmt.Sprintf("The simulator failed on this program: %v", thrown)}
		}
	}()
	run()
	return nil
}

// meter is the one account of what a job takes, or the translation of a Library.
// Every loop whose length a participant decides spends work, and everything that
// stays in memory is held: that is what makes the limits and a cancellation hold.
type meter struct {
	ctx     context.Context
	left    int
	check   int
	held    int // bytes until the end of the job
	scratch int // bytes until the end of the step
	output  strings.Builder
}

func (m *meter) spend(work int) {
	m.left -= work
	m.check -= work
	if m.left < 0 {
		raise("S322", "The job did more than %d units of work, the limit of the simulator.", MaxWork)
	}
	if m.check <= 0 {
		m.check = 4096
		if errors.Is(m.ctx.Err(), context.DeadlineExceeded) {
			raise("S322", "The job ran longer than the simulator lets a job run.")
		} else if m.ctx.Err() != nil {
			raise("S222", "The job was cancelled.")
		}
	}
}

// moved charges for handling n bytes.
func (m *meter) moved(n int) { m.spend(1 + n/64) }

// hold charges for n bytes that stay until the end of the job, and borrow for
// those that stay until the end of the step.
func (m *meter) hold(n int) {
	m.held += n
	m.room(n)
}

func (m *meter) borrow(n int) {
	m.scratch += n
	m.room(n)
}

func (m *meter) room(n int) {
	m.moved(n)
	if m.held+m.scratch > MaxMemory {
		raise("S878", "The job needs more than %d bytes of memory, the limit of the simulator.", MaxMemory)
	}
}

func (m *meter) print(line string) {
	line = strings.TrimRight(line, " ")
	if m.output.Len()+len(line)+1 > MaxOutput {
		raise("S722", "The job wrote more than %d bytes of SYSOUT.", MaxOutput)
	}
	m.hold(len(line))
	m.output.WriteString(line + "\n")
}
