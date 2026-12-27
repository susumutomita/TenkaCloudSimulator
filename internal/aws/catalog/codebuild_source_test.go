package catalog

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"io"
	"strings"
	"testing"
)

func sourceArchive(t *testing.T, entries ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for i := 0; i < len(entries); i += 2 {
		w, err := z.CreateHeader(&zip.FileHeader{Name: entries[i], Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, entries[i+1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestCodeBuildRoutedS3Lifecycle(t *testing.T) {
	c := newCBTest(t)
	raw := sourceArchive(t, "buildspec.yml", "version: 0.2\nphases:\n  build:\n    commands:\n      - test -s dist/input.bin || exit 21\n", "dist/input.bin", strings.Repeat("a", 10<<20))
	calls := 0
	c.engine.cfg.CodeBuildSource = func(ctx context.Context, tx *sql.Tx, region, role, bucket, key string) ([]byte, bool, error) {
		if tx == nil || region != "us-east-1" || role != cbRole || bucket != "example" || key != "input.zip" {
			t.Fatal("wrong source or identity")
		}
		calls++
		return raw, raw != nil, nil
	}
	project := cbProject("zip-test", "", func(p map[string]any) { p["source"] = map[string]any{"type": "S3", "location": "example/input.zip"} })
	expect(t, c.call("CreateProject", project), 200, "")
	token := map[string]any{"idempotencyToken": "read-once"}
	build := c.start("zip-test", token)
	if build["buildStatus"] != "SUCCEEDED" || !strings.Contains(cbPhases(build), "DOWNLOAD_SOURCE=SUCCEEDED") {
		t.Fatal(cbPhases(build))
	}
	if strings.Contains(c.dump(), strings.Repeat("a", 1000)) {
		t.Fatal("archive content leaked into build history")
	}
	neg := c.start("zip-test", map[string]any{"buildspecOverride": cbSpec("build", "test -f missing.txt || exit 23")})
	if neg["buildStatus"] != "FAILED" || !strings.Contains(cbPhases(neg), "BUILD=FAILED") || !strings.Contains(c.dump(), "exit 23") {
		t.Fatal(cbPhases(neg))
	}
	runtime := c.start("zip-test", map[string]any{"buildspecOverride": "version: 0.2\nphases:\n  install:\n    runtime-versions:\n      nodejs: 24\n  build:\n    commands:\n      - node foo.js\n"})
	if runtime["buildStatus"] != "FAILED" || !strings.Contains(cbPhases(runtime), "INSTALL=FAILED") || strings.Contains(cbPhases(runtime), "BUILD=") {
		t.Fatal(cbPhases(runtime))
	}
	raw = nil
	if again := c.start("zip-test", token); again["id"] != build["id"] || calls != 3 {
		t.Fatal("idempotent retry downloaded again")
	}
	denied := c.start("zip-test", nil)
	if denied["buildStatus"] != "FAILED" || !strings.Contains(cbPhases(denied), "DOWNLOAD_SOURCE=FAILED") || strings.Contains(cbPhases(denied), "INSTALL=") {
		t.Fatal(cbPhases(denied))
	}
	if old := c.get(str(build["id"])); old["buildStatus"] != "SUCCEEDED" || calls != 4 {
		t.Fatal("read did not use the stored result")
	}
}

func TestCodeBuildSourceZIPBounds(t *testing.T) {
	for _, location := range []string{"other://wrong/key", "a/b", "example/../obj", "example/key//file", "example/", "example/key?other"} {
		if cbSourceLocation(location) {
			t.Errorf("accepted %q", location)
		}
	}
	for _, entries := range [][]string{{"../outside", "bad"}, {"/absolute", "bad"}, {"a", "one", "a", "two"}, {"a", "x", "a/b", "y"}, {"a/b", "y", "a", "x"}, {"a\\b", "x"}, {"buildspec.yml", strings.Repeat("x", cbMaxBuildspec+1)}} {
		spec := "version: 0.2\nphases: {}"
		if entries[0] == "buildspec.yml" {
			spec = ""
		}
		if _, _, err := cbUnpack(sourceArchive(t, entries...), spec, cbMaxBuildspec, cbWorkerLimits); err == nil {
			t.Error("invalid archive accepted")
		}
	}
	data := sourceArchive(t, "buildspec.yml", "version: 0.2\nphases: {}", "data", "test-content")
	data[bytes.Index(data, []byte("test-content"))] ^= 1
	if _, _, err := cbUnpack(data, "", cbMaxBuildspec, cbWorkerLimits); err == nil {
		t.Error("corrupt member accepted")
	}
	if _, _, err := cbUnpack(make([]byte, MaxBuildSourceBytes+1), "", cbMaxBuildspec, cbWorkerLimits); err == nil {
		t.Error("oversize source accepted")
	}
}
