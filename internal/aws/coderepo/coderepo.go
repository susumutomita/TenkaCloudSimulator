// Package coderepo reads the repositories behind AWS CodeConnections
// connections with the git command of the operator.
package coderepo

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// Simulator limits of one repository, in bytes.
const (
	maxArchive = catalog.MaxBuildObjectBytes
	maxClone   = 1 << 30
	maxOutput  = 16 << 20
	wait       = 5 * time.Minute
)

var (
	connectionName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)
	repositoryName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,99}/[A-Za-z0-9_.-]{1,100}$`)
	commitID       = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

type connection struct{ base, token string }

// Repositories holds the connections whose handshake the operator completed.
type Repositories struct {
	git         string
	connections map[string]connection
}

// New reads the connections: <connection name>=<URL of the provider>, and
// optionally a comma and the path of a file with an access token.
func New(options []string) (*Repositories, error) {
	if len(options) == 0 {
		return nil, nil
	}
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, errors.New("--code-connection needs the git command")
	}
	r := &Repositories{git: git, connections: map[string]connection{}}
	for _, option := range options {
		name, target, _ := strings.Cut(option, "=")
		base, file, private := strings.Cut(target, ",")
		u, err := url.Parse(base)
		if !connectionName.MatchString(name) || err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
			u.Scheme != "https" && (u.Scheme != "http" || !loopback(u.Hostname())) {
			return nil, errors.New("--code-connection needs <connection name>=https://<host>[,<token file>]; http is for a loopback address only")
		}
		if _, twice := r.connections[name]; twice {
			return nil, fmt.Errorf("--code-connection names the connection %s twice", name)
		}
		c := connection{base: strings.TrimRight(base, "/")}
		if private {
			data, err := os.ReadFile(file)
			if c.token = strings.TrimSpace(string(data)); err != nil || c.token == "" || strings.ContainsFunc(c.token, func(r rune) bool { return r <= ' ' || r > '~' }) {
				return nil, fmt.Errorf("--code-connection cannot read an access token for the connection %s", name)
			}
		}
		r.connections[name] = c
	}
	return r, nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Connected reports whether the operator completed the handshake of a
// connection to GitHub with this name.
func (r *Repositories) Connected(name, provider string) bool {
	_, ok := r.connections[name]
	return ok && provider == "GitHub"
}

func refuse(format string, args ...any) error {
	return &catalog.RepositoryRefusal{Message: fmt.Sprintf(format, args...)}
}

// run runs git without the configuration of the operator. The token reaches it
// in its environment, which other users cannot read.
func (r *Repositories) run(ctx context.Context, c connection, dir string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, r.git, args...)
	command.Dir = dir
	settings := [][2]string{{"http.followRedirects", "false"}, {"credential.helper", ""}, {"core.hooksPath", os.DevNull}, {"core.autocrlf", "false"}, {"core.symlinks", "true"}, {"protocol.allow", "never"},
		{"protocol.https.allow", "always"}, {"protocol.http.allow", "always"}, {"gc.auto", "0"}, {"advice.detachedHead", "false"}}
	if c.token != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + c.token))
		settings = append(settings, [2]string{"http." + c.base + "/.extraHeader", "Authorization: Basic " + basic})
	}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") || strings.HasPrefix(entry, "GIT_SSL_") {
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_LFS_SKIP_SMUDGE=1", "LC_ALL=C",
		fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(settings)))
	for i, setting := range settings {
		command.Env = append(command.Env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, setting[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, setting[1]))
	}
	var out, problem bounded
	out.limit, problem.limit = maxOutput, 4<<10
	command.Stdout, command.Stderr = &out, &problem
	command.WaitDelay = 5 * time.Second
	if err := command.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, refuse("The repository did not answer in time.")
		}
		return nil, refuse("The repository could not be read: %s", reason(problem.String()))
	}
	if out.over {
		return nil, refuse("The answer of the repository is larger than the simulator limit.")
	}
	return out.Bytes(), nil
}

// reason is the last line that git wrote about a failure.
func reason(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for _, line := range slices.Backward(lines) {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "fatal: ") || strings.HasPrefix(line, "error: ") || strings.HasPrefix(line, "remote: ") {
			return strings.Map(func(r rune) rune {
				if r < ' ' {
					return ' '
				}
				return r
			}, line)
		}
	}
	return "git gave no reason"
}

// bounded keeps the beginning of an output.
type bounded struct {
	bytes.Buffer
	limit int
	over  bool
}

func (b *bounded) Write(p []byte) (int, error) {
	if keep := b.limit - b.Len(); keep < len(p) {
		b.over = true
		_, _ = b.Buffer.Write(p[:keep])
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

func (r *Repositories) open(name, repository string) (connection, string, error) {
	c, ok := r.connections[name]
	if !ok {
		return c, "", refuse("The simulator was started without --code-connection for the connection %s.", name)
	}
	if !repositoryName.MatchString(repository) || strings.HasSuffix(repository, "/..") || strings.HasSuffix(repository, "/.") {
		return c, "", refuse("The repository ID %q is not <owner>/<repository>.", repository)
	}
	return c, c.base + "/" + repository + ".git", nil
}

// Refs returns the commits of the branches and tags by their full names.
func (r *Repositories) Refs(ctx context.Context, name, repository string) (map[string]string, error) {
	c, address, err := r.open(name, repository)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := r.run(ctx, c, os.TempDir(), "ls-remote", "--heads", "--tags", "--", address)
	if err != nil {
		return nil, err
	}
	refs, peeled := map[string]string{}, map[string]string{}
	for line := range strings.Lines(string(out)) {
		id, ref, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
		if !ok || !commitID.MatchString(id) {
			return nil, refuse("The repository gave an invalid list of branches and tags.")
		}
		if tag, annotated := strings.CutSuffix(ref, "^{}"); annotated {
			peeled[tag] = id
			continue
		}
		refs[ref] = id
	}
	// An annotated tag is an object of its own, which names the commit.
	for tag, id := range peeled {
		refs[tag] = id
	}
	return refs, nil
}

func (r *Repositories) within(ctx context.Context, name, repository, commit string, work func(ctx context.Context, git func(args ...string) ([]byte, error), dir, address string) error) error {
	c, address, err := r.open(name, repository)
	if err != nil {
		return err
	}
	if !commitID.MatchString(commit) {
		return refuse("The commit ID %q is not a full commit ID.", commit)
	}
	dir, err := os.MkdirTemp("", "tenka-repository-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	return work(ctx, func(args ...string) ([]byte, error) { return r.run(ctx, c, dir, args...) }, dir, address)
}

// Commit reads one commit, with a ZIP archive of its files if asked for.
func (r *Repositories) Commit(ctx context.Context, name, repository, commit string, archive bool) (found catalog.RepositoryCommit, err error) {
	err = r.within(ctx, name, repository, commit, func(_ context.Context, git func(...string) ([]byte, error), dir, address string) error {
		for _, args := range [][]string{{"init", "--quiet", "--bare"}, {"fetch", "--quiet", "--depth=1", "--no-tags", "--", address, commit}} {
			if _, err := git(args...); err != nil {
				return err
			}
		}
		text, err := git("show", "--no-patch", "--format=%aI%n%B", commit)
		if err != nil {
			return err
		}
		date, message, _ := strings.Cut(string(text), "\n")
		if found.Authored, err = time.Parse(time.RFC3339, date); err != nil {
			return refuse("The commit %s has an invalid date.", commit)
		}
		found.Message = strings.ToValidUTF8(strings.TrimRight(message, "\n"), "\uFFFD")
		if !archive {
			return nil
		}
		if _, err := git("archive", "--format=zip", "--output=source.zip", commit); err != nil {
			return err
		}
		file := filepath.Join(dir, "source.zip")
		if info, err := os.Stat(file); err != nil || info.Size() > maxArchive {
			return refuse("The archive of the repository is larger than the simulator limit of %d MiB.", maxArchive>>20)
		}
		found.Archive, err = os.ReadFile(file)
		return err
	})
	return found, err
}

// Clone returns a full clone whose HEAD is the commit. The files name their
// place below the top of the clone.
func (r *Repositories) Clone(ctx context.Context, name, repository, commit string) (files []catalog.BuildFile, err error) {
	err = r.within(ctx, name, repository, commit, func(ctx context.Context, git func(...string) ([]byte, error), dir, address string) error {
		top := filepath.Join(dir, "clone")
		if _, err := git("clone", "--quiet", "--no-checkout", "--template=", "--", address, top); err != nil {
			return err
		}
		if _, err := git("-C", top, "checkout", "--quiet", "--detach", commit); err != nil {
			return err
		}
		var total int64
		return filepath.WalkDir(top, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || path == top {
				return err
			}
			if ctx.Err() != nil {
				return refuse("The repository did not answer in time.")
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			place, err := filepath.Rel(top, path)
			if err != nil {
				return err
			}
			file := catalog.BuildFile{Path: filepath.ToSlash(place), Mode: int64(info.Mode().Perm()) | 0o600, Directory: entry.IsDir()}
			switch {
			case file.Directory:
				file.Mode |= 0o700
			case info.Mode()&fs.ModeSymlink != 0:
				if file.Link, err = os.Readlink(path); err != nil {
					return err
				}
			case info.Mode().IsRegular():
				if total += info.Size(); total > maxClone {
					return refuse("The clone of the repository is larger than the simulator limit of 1 GiB.")
				}
				if file.Data, err = os.ReadFile(path); err != nil {
					return err
				}
			default:
				return refuse("The repository has a file that is neither regular nor a link.")
			}
			files = append(files, file)
			return nil
		})
	})
	return files, err
}
