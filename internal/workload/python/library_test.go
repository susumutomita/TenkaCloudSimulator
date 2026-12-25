package python

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"testing"
	"time"
)

func forgetLibrary() {
	library.Lock()
	defer library.Unlock()
	library.started, library.files = false, nil
}

func awaitLibrary(t *testing.T, r *Runtime) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Minute); r.files() == fs.FS(r.stdlib); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the library was not compiled")
		}
	}
}

func TestRunsReadTheCompiledLibrary(t *testing.T) {
	first := Invocation{Handler: "index.handler", Event: json.RawMessage(`{}`), Timeout: 30 * time.Second, Code: sourceZIP(t, "def handler(event, context):\n    return 1\n")}
	// A Runtime that closes first leaves the work to the next one.
	closed, err := New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	forgetLibrary()
	if _, err = closed.Run(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	if err = closed.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	r, err := New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close(context.Background())
	if library.started {
		t.Fatal("the preparation competes with the first run")
	}
	if _, err = r.Run(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	awaitLibrary(t, r)
	result, err := r.Run(t.Context(), Invocation{Handler: "index.handler", Event: json.RawMessage(`{}`), Timeout: 30 * time.Second, Code: sourceZIP(t, `from importlib.machinery import SourceFileLoader
def refuse(self, data, path, **more):
    raise AssertionError('compiled again: ' + path)
def handler(event, context):
    SourceFileLoader.source_to_code = refuse
    import sqlite3, urllib.request, http.server
    cached = urllib.request.__cached__
    before, refused = open(cached, 'rb').read(), []
    for mode in ['wb', 'ab', 'r+b']:
        try:
            with open(cached, mode) as file:
                file.write(b'x')
        except OSError:
            refused.append(mode)
    return {'cached': cached, 'refused': refused, 'same': open(cached, 'rb').read() == before, 'quote': urllib.request.quote('a b')}
`)})
	if want := `{"cached": "/python/lib/python3.12/urllib/__pycache__/request.cpython-312.pyc", "refused": ["wb", "ab", "r+b"], "same": true, "quote": "a%20b"}`; err != nil || string(result.Payload) != want {
		t.Fatalf("%s %v", result.Payload, err)
	}
	// A module outside the list still comes from its source.
	result, err = r.Run(t.Context(), Invocation{Handler: "index.handler", Event: json.RawMessage(`{}`), Timeout: 30 * time.Second, Code: sourceZIP(t, "import colorsys\ndef handler(event, context):\n    return colorsys.rgb_to_hsv(1, 1, 1)\n")})
	if err != nil || string(result.Payload) != `[0.0, 0.0, 1]` {
		t.Fatalf("%s %v", result.Payload, err)
	}
}

func TestOnlyCompiledModulesJoinTheLibrary(t *testing.T) {
	data, _ := assets.ReadFile("assets/stdlib.zip")
	stdlib, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	files, err := withBytecode(stdlib, "json/__pycache__/decoder.cpython-312.pyc Y29kZQ==\n")
	if err != nil {
		t.Fatal(err)
	}
	if code, err := fs.ReadFile(files, "json/__pycache__/decoder.cpython-312.pyc"); err != nil || string(code) != "code" {
		t.Fatalf("%q %v", code, err)
	}
	for _, printed := range []string{
		"json/decoder.py Y29kZQ==\n",
		"../__pycache__/decoder.cpython-312.pyc Y29kZQ==\n",
		"/json/__pycache__/decoder.cpython-312.pyc Y29kZQ==\n",
		"json/__pycache__/decoder.cpython-312.pyc\n",
		"json/__pycache__/decoder.cpython-312.pyc !\n",
		"\n",
	} {
		if _, err := withBytecode(stdlib, printed); err == nil {
			t.Errorf("accepted %q", printed)
		}
	}
}
