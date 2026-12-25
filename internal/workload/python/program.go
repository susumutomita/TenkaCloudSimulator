package python

import (
	"archive/zip"
	"bytes"
	_ "embed"
	"encoding/json"
)

//go:embed run_program.py
var runProgram []byte

// Version is the CPython release of assets/python.wasm.gz.
const Version = "3.12.16"

// ProgramFile is where the source of a Program is mounted. A program that a
// caller names as a file has it as sys.argv[0].
const ProgramFile = "/var/task/script.py"

// Program is Python source that runs as a program, like `python file` or, with
// "-c" as Argv[0], `python -c`: it is __main__, and the interpreter ends with
// its exit status, which ExitCode reads from the error of Run.
type Program struct {
	Source string
	Argv   []string // sys.argv
	// Directory, when set, is the working directory, one of Invocation.Files.
	// Argv[0] can then also be a file, as in `python file`, or "-m" before the
	// name of a module, and there is no Source for these two.
	Directory string
}

// Invocation returns the run of the program. The caller adds the environment
// and the limits.
func (p Program) Invocation() (Invocation, error) {
	event, err := json.Marshal(p.Argv)
	if err != nil {
		return Invocation{}, err
	}
	return p.invocation("run_program.run", event)
}

type programFile struct {
	name string
	body []byte
}

// invocation is the run of a trusted handler that runs the program.
func (p Program) invocation(handler string, event []byte, more ...programFile) (Invocation, error) {
	var code bytes.Buffer
	archive := zip.NewWriter(&code)
	for _, file := range append([]programFile{{"run_program.py", runProgram}, {"script.py", []byte(p.Source)}}, more...) {
		w, err := archive.Create(file.name)
		if err != nil {
			return Invocation{}, err
		}
		if _, err := w.Write(file.body); err != nil {
			return Invocation{}, err
		}
	}
	if err := archive.Close(); err != nil {
		return Invocation{}, err
	}
	in := Invocation{Code: code.Bytes(), Handler: handler, Event: event}
	if p.Directory != "" {
		in.Context = map[string]string{"directory": p.Directory}
	}
	return in, nil
}
