package coderepo

import (
	"archive/zip"
	"bytes"
	"errors"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// served is a Git server with the repository tide/pools, which needs a token.
func served(t *testing.T) (address string, git func(args ...string) string) {
	t.Helper()
	root, work := t.TempDir(), t.TempDir()
	git = func(args ...string) string {
		t.Helper()
		command := exec.Command("git", args...)
		command.Dir = work
		command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=Ama", "GIT_AUTHOR_EMAIL=ama@example.test",
			"GIT_COMMITTER_NAME=Ama", "GIT_COMMITTER_EMAIL=ama@example.test", "GIT_AUTHOR_DATE=2026-01-02T03:04:05+09:00")
		out, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	bare := filepath.Join(root, "tide", "pools.git")
	git("init", "--quiet", "--bare", "-b", "main", bare)
	git("init", "--quiet", "-b", "main")
	git("remote", "add", "origin", bare)
	backend := &cgi.Handler{Path: filepath.Join(git("--exec-path"), "git-http-backend"), Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, token, _ := r.BasicAuth(); user != "x-access-token" || token != "shell" {
			w.Header().Set("WWW-Authenticate", "Basic")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL, git
}

func token(t *testing.T, text string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestRepositoriesReadCommitsBranchesAndTags(t *testing.T) {
	address, git := served(t)
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(git("rev-parse", "--show-toplevel"), name), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("run.sh", "one")
	git("add", ".")
	git("commit", "--quiet", "-m", "First tide")
	first := git("rev-parse", "HEAD")
	git("tag", "-a", "v1", "-m", "release")
	if err := os.Symlink("run.sh", filepath.Join(git("rev-parse", "--show-toplevel"), "start")); err != nil {
		t.Fatal(err)
	}
	write("run.sh", "two")
	git("add", ".")
	git("commit", "--quiet", "-m", "Second tide\n\nHigher.")
	second := git("rev-parse", "HEAD")
	git("push", "--quiet", "origin", "main", "v1")

	r, err := New([]string{"tides=" + address + "," + token(t, "shell\n"), "closed=" + address})
	if err != nil {
		t.Fatal(err)
	}
	if !r.Connected("tides", "GitHub") || r.Connected("tides", "Bitbucket") || r.Connected("other", "GitHub") {
		t.Error("the handshake belongs to other connections")
	}
	refs, err := r.Refs(t.Context(), "tides", "tide/pools")
	if err != nil || len(refs) != 2 || refs["refs/heads/main"] != second || refs["refs/tags/v1"] != first {
		t.Fatalf("%v %v", refs, err)
	}

	commit, err := r.Commit(t.Context(), "tides", "tide/pools", second, true)
	if err != nil || commit.Message != "Second tide\n\nHigher." || commit.Authored.UTC().Format("2006-01-02T15:04:05Z") != "2026-01-01T18:04:05Z" {
		t.Fatalf("%+v %v", commit, err)
	}
	archive, err := zip.NewReader(bytes.NewReader(commit.Archive), int64(len(commit.Archive)))
	if err != nil || len(archive.File) != 2 || archive.File[0].Name != "run.sh" || archive.File[0].Mode().Perm()&0o100 == 0 {
		t.Fatalf("%v %v", archive, err)
	}

	// A clone at an earlier commit has the whole history.
	files, err := r.Clone(t.Context(), "tides", "tide/pools", first)
	if err != nil {
		t.Fatal(err)
	}
	copied := t.TempDir()
	for _, file := range files {
		place := filepath.Join(copied, file.Path)
		if file.Directory {
			err = os.Mkdir(place, os.FileMode(file.Mode))
		} else {
			err = os.WriteFile(place, file.Data, os.FileMode(file.Mode))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if head := git("-C", copied, "rev-parse", "HEAD"); head != first || git("-C", copied, "rev-parse", "origin/main") != second || git("-C", copied, "status", "--porcelain") != "" {
		t.Errorf("the clone is at %s", head)
	}
	if origin := git("-C", copied, "remote", "get-url", "origin"); origin != address+"/tide/pools.git" {
		t.Errorf("the clone comes from %s", origin)
	}
	if files, err = r.Clone(t.Context(), "tides", "tide/pools", second); err != nil || !slices.ContainsFunc(files, func(f catalog.BuildFile) bool { return f.Path == "start" && f.Link == "run.sh" }) {
		t.Errorf("the clone has no symbolic link: %v", err)
	}
	for _, file := range files {
		if bytes.Contains(file.Data, []byte("x-access-token")) || strings.HasSuffix(file.Path, ".git/config") && bytes.Contains(file.Data, []byte("xtraHeader")) {
			t.Errorf("%s holds the token", file.Path)
		}
	}

	for name, call := range map[string]func() error{
		"another token":      func() error { _, err := r.Refs(t.Context(), "closed", "tide/pools"); return err },
		"another repository": func() error { _, err := r.Refs(t.Context(), "tides", "tide/other"); return err },
		"another connection": func() error { _, err := r.Refs(t.Context(), "other", "tide/pools"); return err },
		"a path":             func() error { _, err := r.Refs(t.Context(), "tides", "tide/.."); return err },
		"an option":          func() error { _, err := r.Clone(t.Context(), "tides", "tide/pools", "--upload-pack=x"); return err },
		"an unknown commit": func() error {
			_, err := r.Commit(t.Context(), "tides", "tide/pools", strings.Repeat("0", 40), false)
			return err
		},
	} {
		var refusal *catalog.RepositoryRefusal
		if err := call(); !errors.As(err, &refusal) || strings.Contains(refusal.Message, "shell") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestConnectionsNeedAnEncryptedAddress(t *testing.T) {
	if r, err := New(nil); r != nil || err != nil {
		t.Errorf("%v %v", r, err)
	}
	for _, option := range []string{"", "tides", "tides=", "=https://git.example.test", "tides=http://git.example.test", "tides=ssh://git.example.test", "tides=https://a:b@git.example.test",
		"tides=https://git.example.test?a=b", "tides=https://git.example.test,/missing", "tides=https://git.example.test," + token(t, "\n"), "tides=https://git.example.test," + token(t, "a\nb")} {
		if _, err := New([]string{option}); err == nil {
			t.Errorf("%q was accepted", option)
		}
	}
	if _, err := New([]string{"tides=https://git.example.test", "tides=https://git.example.test"}); err == nil {
		t.Error("one name was accepted twice")
	}
}
