// Package python executes real CPython bytecode in a bounded WASI sandbox.
// It has no cloud, identity, scoring or host-network knowledge.
package python

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/experimental/sysfs"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"
)

//go:embed assets/python.wasm.gz assets/stdlib.zip bootstrap.py
var assets embed.FS

const MaxCodeBytes = 256 << 10
const MaxExpandedBytes = 1 << 20
const MaxOutputBytes = 256 << 10
const MaxLogBytes = 64 << 10
const MaxLogTailBytes = 4 << 10

var compilationCache = wazero.NewCompilationCache()
var handlerName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)+$`)

type Runtime struct {
	runtime  wazero.Runtime
	module   wazero.CompiledModule
	stdlib   fs.FS
	slots    chan struct{}
	turn     chan struct{} // of background runs, taken before a slot
	lifetime context.Context
	cancel   context.CancelFunc
	active   sync.RWMutex
}

type Invocation struct {
	Exchange    Exchange
	Modules     fs.FS
	Code        []byte
	Handler     string
	Event       json.RawMessage
	Environment map[string]string
	Context     map[string]string
	// Timeout bounds the whole run, the start of the interpreter included.
	Timeout time.Duration
	// Answer, when positive, bounds the function alone: it runs from the
	// moment the started interpreter takes the event, and a run it ends fails
	// with ErrAnswer. It is for a caller with a latency limit shorter than the
	// interpreter's own start can be.
	Answer time.Duration
	// Background marks a run that no client waits for. Background runs together
	// hold at most one sandbox, which leaves one to the requests of clients, and
	// they take turns. The wait for the sandbox is not part of Timeout.
	Background bool
	// Files are directories in memory by the path at which the guest finds them,
	// such as /workspace.
	Files map[string]*Files
	// Begin, when set, is called when the run has its sandbox and before any
	// guest code. An error of Begin ends the run before it starts.
	Begin func() error
}

// ErrAnswer reports that a function did not finish within Invocation.Answer.
var ErrAnswer = errors.New("the function did not answer within the limit of its caller")

// errNoResult reports an interpreter that ended with exit status 0 before its
// function returned.
var errNoResult = errors.New("Python sandbox returned no result")

// ExitCode returns, given the error of Run, the status with which guest code
// ended the interpreter itself. A run whose function returned, or that a limit,
// the caller or a fault of the sandbox stopped, has none.
func ExitCode(err error) (int, bool) {
	var exit *sys.ExitError
	switch {
	case errors.Is(err, errNoResult):
		return 0, true
	case errors.As(err, &exit):
		return int(exit.ExitCode()), true
	}
	return 0, false
}

// eventInput starts the Answer limit when the guest first reads its input.
type eventInput struct {
	io.Reader
	once  sync.Once
	begin func()
}

func (in *eventInput) Read(p []byte) (int, error) {
	in.once.Do(in.begin)
	return in.Reader.Read(p)
}

type Result struct {
	Payload       json.RawMessage
	FunctionError bool
	// Logs is the start of the captured output, at most MaxLogBytes, stdout followed
	// by stderr. A run that ended without a result has it too.
	Logs string
	// LogTail contains the last captured bytes, stdout followed by stderr, not
	// chronological interleaving. It can begin inside a UTF-8 character. Reserved
	// protocol frames are excluded; unflushed guest buffers cannot be recovered.
	LogTail []byte
}

// PackageMetadata reports whether a ZIP path is inert metadata of a Python
// package: a pip requirements file, or a file of the *.dist-info directory that
// pip writes beside an installed package. The runtime never loads such a file.
func PackageMetadata(name string) bool {
	parts := strings.Split(name, "/")
	return parts[len(parts)-1] == "requirements.txt" ||
		slices.ContainsFunc(parts[:len(parts)-1], func(directory string) bool { return strings.HasSuffix(directory, ".dist-info") })
}

// FilesPath reports whether Invocation.Files can have a directory at a path: an
// absolute one that neither holds nor lies in a directory of the interpreter.
func FilesPath(at string) bool {
	return path.IsAbs(at) && at == path.Clean(at) && fs.ValidPath(at[1:]) && at != "/" &&
		!slices.ContainsFunc([]string{"/python", "/var/task", "/simulator"}, func(own string) bool {
			return strings.HasPrefix(own+"/", at+"/") || strings.HasPrefix(at, own+"/")
		})
}

func ValidateCode(code []byte, handler string) (*zip.Reader, error) {
	if len(code) == 0 || len(code) > MaxCodeBytes || !handlerName.MatchString(handler) {
		return nil, errors.New("Use a Python module.function handler and a ZIP of at most 256 KiB")
	}
	z, err := zip.NewReader(bytes.NewReader(code), int64(len(code)))
	if err != nil {
		return nil, errors.New("Invalid function ZIP")
	}
	seen := map[string]bool{}
	var expanded uint64
	for _, file := range z.File {
		name := strings.TrimSuffix(file.Name, "/")
		_, duplicate := seen[name]
		if name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\\\x00") || duplicate || file.Mode()&fs.ModeSymlink != 0 || !file.FileInfo().IsDir() && (!file.Mode().IsRegular() || !strings.HasSuffix(name, ".py") && !PackageMetadata(name)) {
			return nil, errors.New("ZIP may contain only regular Python sources, requirements.txt, *.dist-info package metadata and directories with safe unique paths")
		}
		seen[name] = !file.FileInfo().IsDir()
		if len(seen) > 64 || file.UncompressedSize64 > MaxExpandedBytes-expanded {
			return nil, errors.New("Function ZIP exceeds 64 entries or 1 MiB expanded")
		}
		expanded += file.UncompressedSize64
		if !file.FileInfo().IsDir() {
			r, e := file.Open()
			if e != nil {
				return nil, e
			}
			_, e = io.Copy(io.Discard, io.LimitReader(r, int64(MaxExpandedBytes)+1))
			_ = r.Close()
			if e != nil {
				return nil, e
			}
		}
	}
	parts := strings.Split(handler, ".")
	path := strings.Join(parts[:len(parts)-1], "/") + ".py"
	if !seen[path] {
		return nil, errors.New("Handler module is missing from the ZIP")
	}
	return z, nil
}

// WithModule returns the ZIP of guest code with one more file: a trusted
// provider's module that holds handler, the function to run. Guest code cannot
// take the module's place, because ValidateCode refuses a repeated name.
func WithModule(code []byte, file string, source []byte, handler string) ([]byte, error) {
	z, err := zip.NewReader(bytes.NewReader(code), int64(len(code)))
	if err != nil {
		return nil, errors.New("Invalid function ZIP")
	}
	var bundle bytes.Buffer
	w := zip.NewWriter(&bundle)
	for _, entry := range z.File {
		if err := w.Copy(entry); err != nil {
			return nil, err
		}
	}
	f, err := w.CreateHeader(&zip.FileHeader{Name: file, Method: zip.Deflate})
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(source); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	if _, err := ValidateCode(bundle.Bytes(), handler); err != nil {
		return nil, err
	}
	return bundle.Bytes(), nil
}

func New(ctx context.Context) (*Runtime, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	config := wazero.NewRuntimeConfig().WithMemoryLimitPages(2048).WithCloseOnContextDone(true).WithCompilationCache(compilationCache)
	rt := wazero.NewRuntimeWithConfig(ctx, config)
	fail := func(e error) (*Runtime, error) { _ = rt.Close(context.Background()); return nil, e }
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		return fail(err)
	}
	compressed, _ := assets.ReadFile("assets/python.wasm.gz")
	r, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return fail(err)
	}
	code, err := io.ReadAll(io.LimitReader(r, 32<<20))
	_ = r.Close()
	if err != nil {
		return fail(err)
	}
	module, err := rt.CompileModule(ctx, code)
	if err != nil {
		return fail(err)
	}
	if err = ctx.Err(); err != nil {
		return fail(err)
	}
	data, _ := assets.ReadFile("assets/stdlib.zip")
	stdlib, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return fail(err)
	}
	lifetime, cancel := context.WithCancel(context.Background())
	return &Runtime{runtime: rt, module: module, stdlib: stdlib, slots: make(chan struct{}, 2), turn: make(chan struct{}, 1), lifetime: lifetime, cancel: cancel}, nil
}

func (r *Runtime) Close(ctx context.Context) error {
	r.cancel()
	r.active.Lock()
	defer r.active.Unlock()
	return r.runtime.Close(ctx)
}

type cappedOutput struct {
	bytes.Buffer
	exceeded bool
}

func (b *cappedOutput) Write(p []byte) (int, error) {
	if len(p) > MaxOutputBytes-b.Len() {
		b.exceeded = true
		return 0, io.ErrShortBuffer
	}
	return b.Buffer.Write(p)
}

func (r *Runtime) Run(ctx context.Context, in Invocation) (Result, error) {
	r.active.RLock()
	defer r.active.RUnlock()
	if err := r.lifetime.Err(); err != nil {
		return Result{}, err
	}
	code, err := ValidateCode(in.Code, in.Handler)
	if err != nil {
		return Result{}, err
	}
	if !json.Valid(in.Event) || len(in.Event) > MaxOutputBytes {
		return Result{}, errors.New("Event must be JSON of at most 256 KiB")
	}
	if in.Timeout <= 0 || in.Timeout > 30*time.Second {
		return Result{}, errors.New("Use a function timeout from greater than zero through thirty seconds")
	}
	if len(in.Environment) > 64 || len(in.Context) > 32 {
		return Result{}, errors.New("Too many function environment or context entries")
	}
	size := 0
	for key, value := range in.Environment {
		size += len(key) + len(value)
	}
	for key, value := range in.Context {
		size += len(key) + len(value)
	}
	if size > 8192 {
		return Result{}, errors.New("Function environment and context exceed 8 KiB")
	}
	ctx, expire := context.WithCancelCause(ctx)
	defer expire(nil)
	stop := context.AfterFunc(r.lifetime, func() { expire(nil) })
	defer stop()
	queues := []chan struct{}{r.slots}
	if in.Background {
		queues = []chan struct{}{r.turn, r.slots}
	} else {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, in.Timeout)
		defer cancel()
	}
	for _, queue := range queues {
		select {
		case queue <- struct{}{}:
			defer func() { <-queue }()
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
	}
	if err = ctx.Err(); err != nil {
		return Result{}, err
	}
	if in.Begin != nil {
		if err = in.Begin(); err != nil {
			return Result{}, err
		}
	}
	if in.Background {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, in.Timeout)
		defer cancel()
	}
	envelope, _ := json.Marshal(map[string]any{"handler": in.Handler, "event": in.Event, "context": in.Context, "capabilities": in.Exchange != nil})
	bootstrap, _ := assets.ReadFile("bootstrap.py")
	var output, stderr cappedOutput
	envelope = append(envelope, '\n')
	var input io.Reader = bytes.NewReader(envelope)
	var stdout io.Writer = &output
	fsConfig := wazero.NewFSConfig().WithFSMount(r.stdlib, "/python/lib/python3.12").WithFSMount(code, "/var/task")
	for at, files := range in.Files {
		if !FilesPath(at) {
			return Result{}, errors.New("A directory in memory needs an absolute path outside those of the interpreter")
		}
		fsConfig = fsConfig.(sysfs.FSConfig).WithSysFSMount(files, at)
	}
	var exchange *exchangeOutput
	if in.Exchange != nil {
		stream := &exchangeInput{context: ctx, initial: bytes.NewReader(envelope), replies: make(chan []byte, 1)}
		exchange = &exchangeOutput{context: ctx, call: in.Exchange, input: stream, output: &output}
		input, stdout = stream, exchange
		if in.Modules != nil {
			fsConfig = fsConfig.WithFSMount(in.Modules, "/simulator/modules")
		}
	}
	if in.Answer > 0 {
		input = &eventInput{Reader: input, begin: func() { time.AfterFunc(in.Answer, func() { expire(ErrAnswer) }) }}
	}
	config := wazero.NewModuleConfig().WithName("").WithArgs("python", "-I", "-B", "-c", string(bootstrap)).WithStdin(input).WithStdout(stdout).WithStderr(&stderr).WithRandSource(rand.Reader).WithSysWalltime().WithSysNanotime().WithNanosleep(func(ns int64) {
		timer := time.NewTimer(time.Duration(ns))
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
	}).WithFSConfig(fsConfig)
	for key, value := range in.Environment {
		if key == "" || strings.ContainsAny(key, "=\x00") || strings.ContainsRune(value, '\x00') {
			return Result{}, errors.New("Invalid function environment")
		}
		config = config.WithEnv(key, value)
	}
	_, err = r.runtime.InstantiateModule(ctx, r.module, config)
	// Capture before finish so a timeout or failed exchange retains bounded pending
	// guest output too. Protocol frames are never exposed through the tail.
	var pending []byte
	if exchange != nil {
		pending = exchange.pending[:min(len(exchange.pending), MaxOutputBytes-output.Len())]
	}
	tail := capturedLogTail(output.Bytes(), pending, stderr.Bytes())
	logs := func(stdout []byte) string {
		all := string(stdout) + stderr.String()
		return all[:min(len(all), MaxLogBytes)]
	}
	if ended := ctx.Err(); ended != nil {
		if context.Cause(ctx) == ErrAnswer {
			ended = ErrAnswer
		}
		return Result{Logs: logs(output.Bytes()), LogTail: tail}, ended
	}
	if exchange != nil {
		if e := exchange.finish(); e != nil {
			return Result{LogTail: tail}, errors.New("Local capability exchange exceeded its protocol limits")
		}
	}
	if output.exceeded || stderr.exceeded {
		return Result{Logs: logs(output.Bytes()), LogTail: tail}, errors.New("Function output exceeded 256 KiB")
	}
	if err != nil {
		return Result{Logs: logs(output.Bytes()), LogTail: tail}, fmt.Errorf("Python sandbox exited before returning: %w", err)
	}
	marker := []byte("\x1eTCSIM_RESULT ")
	index := bytes.LastIndex(output.Bytes(), marker)
	if index < 0 {
		return Result{Logs: logs(output.Bytes()), LogTail: tail}, errNoResult
	}
	var response struct {
		Payload json.RawMessage `json:"payload"`
		Error   bool            `json:"error"`
	}
	if json.Unmarshal(output.Bytes()[index+len(marker):], &response) != nil || response.Payload == nil {
		return Result{LogTail: tail}, errors.New("Python sandbox returned an invalid result")
	}
	return Result{Payload: response.Payload, FunctionError: response.Error, Logs: logs(output.Bytes()[:index]), LogTail: tail}, nil
}

// capturedLogTail uses the full bounded capture, never the legacy Logs prefix.
// Frame markers are reserved even when guest code prints them. Drop the marker
// and the remainder of that line, including incomplete frames on cancellation.
func capturedLogTail(stdout, pending, stderr []byte) []byte {
	output := append(append([]byte(nil), stdout...), pending...)
	var tail []byte
	for _, stream := range [][]byte{output, stderr} {
		for len(stream) > 0 {
			end := bytes.IndexByte(stream, '\n')
			if end < 0 {
				end = len(stream)
			} else {
				end++
			}
			line := stream[:end]
			stream = stream[end:]
			for _, marker := range [][]byte{exchangeMarker, []byte("\x1eTCSIM_RESULT ")} {
				if index := bytes.Index(line, marker); index >= 0 {
					line = line[:index]
				}
			}
			if len(line) >= MaxLogTailBytes {
				tail = append(tail[:0], line[len(line)-MaxLogTailBytes:]...)
			} else {
				if excess := len(tail) + len(line) - MaxLogTailBytes; excess > 0 {
					tail = tail[excess:]
				}
				tail = append(tail, line...)
			}
		}
	}
	return tail
}
