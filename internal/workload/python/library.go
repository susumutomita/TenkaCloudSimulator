package python

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
)

// The mounted standard library is source text, and every run starts a new
// interpreter, which compiles all that it imports: for urllib.request that takes
// twice as long as the start itself. So the pinned interpreter compiles the usual
// modules once for the process, in a sandbox that has the library and nothing
// else: no guest code, input, environment or capability. Later runs find the
// bytecode in __pycache__ of the read-only mount, where CPython compares it with
// the size and the time of the source as it always does. A module that is not
// there is compiled from its source.

//go:embed compile_library.py
var compileLibrary string

// maxCompiledBytes bounds what the compiling interpreter may print. For the
// present list that is 3.7 MB, the bytecode of 100 modules in base64.
const maxCompiledBytes = 8 << 20

var compiledModule = regexp.MustCompile(`^([a-z0-9_]+/)*__pycache__/[A-Za-z0-9_]+\.cpython-312\.pyc$`)

// library is one for the process, as the compilation cache is: both hold only
// what follows from the embedded assets.
var library struct {
	sync.Mutex
	started bool
	files   fs.FS // the standard library with its bytecode, once there is any
}

// files returns the library that a run mounts.
func (r *Runtime) files() fs.FS {
	library.Lock()
	defer library.Unlock()
	if library.files != nil {
		return library.files
	}
	return r.stdlib
}

// libraryTimeout bounds the compilation, which waits for nothing outside.
const libraryTimeout = time.Minute

// prepareLibrary starts the compilation once for the process. It is called when a
// run ends, so that it takes no time from the limit of the first one, which has
// already waited for the interpreter. Runs do not wait for it. When this Runtime
// closes first, the next one starts again; after a failure nobody does.
func (r *Runtime) prepareLibrary() {
	library.Lock()
	defer library.Unlock()
	// Close waits for the sandbox to end, and none starts once it waits.
	if library.started || !r.active.TryRLock() {
		return
	}
	library.started = true
	go func() {
		defer r.active.RUnlock()
		ctx, cancel := context.WithTimeout(r.lifetime, libraryTimeout)
		defer cancel()
		files, err := r.compiledLibrary(ctx)
		library.Lock()
		defer library.Unlock()
		if err == nil {
			library.files = files
		} else if r.lifetime.Err() != nil {
			library.started = false
		}
	}()
}

type limitedOutput struct {
	bytes.Buffer
	limit int
}

func (b *limitedOutput) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.Len() {
		return 0, io.ErrShortBuffer
	}
	return b.Buffer.Write(p)
}

// compiledLibrary returns the standard library with the bytecode beside the
// sources.
func (r *Runtime) compiledLibrary(ctx context.Context) (fs.FS, error) {
	output := limitedOutput{limit: maxCompiledBytes}
	config := wazero.NewModuleConfig().WithName("").WithArgs("python", "-I", "-B", "-c", compileLibrary).WithStdout(&output).WithRandSource(rand.Reader).
		WithFSConfig(wazero.NewFSConfig().WithFSMount(r.stdlib, "/python/lib/python3.12"))
	if _, err := r.runtime.InstantiateModule(ctx, r.module, config); err != nil {
		return nil, err
	}
	return withBytecode(r.stdlib, output.String())
}

// withBytecode adds the modules that compile_library.py printed.
func withBytecode(stdlib *zip.Reader, printed string) (fs.FS, error) {
	var bundle bytes.Buffer
	w := zip.NewWriter(&bundle)
	for _, file := range stdlib.File {
		if err := w.Copy(file); err != nil {
			return nil, err
		}
	}
	for line := range strings.Lines(printed) {
		name, encoded, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		code, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(code) == 0 || !compiledModule.MatchString(name) {
			return nil, errors.New("the interpreter printed something that is not a compiled module")
		}
		f, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err != nil {
			return nil, err
		}
		if _, err = f.Write(code); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return zip.NewReader(bytes.NewReader(bundle.Bytes()), int64(bundle.Len()))
}
