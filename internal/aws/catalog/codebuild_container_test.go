package catalog

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// shellHost runs the scripts of a build with the shells of this machine, in a
// private directory that stands for /codebuild/output.
type shellHost struct {
	order   BuildOrder
	root    string
	objects map[string][]byte
	secrets map[string]string
	refuse  error
	// broken makes the engine fail after it wrote the archive of the files.
	broken error
	// block, when set, holds every command until the build ends.
	block chan struct{}

	mu     sync.Mutex
	lines  []string
	hidden []string
	stored map[string][]byte
	closed int
	shared *sharedShell
}

// sharedShell runs scripts one after the other, with the loop of the agent in a
// container: a line on descriptor 9 starts one, and descriptor 8 tells its status.
type sharedShell struct {
	command *exec.Cmd
	name    string
	start   io.WriteCloser
	status  *bufio.Reader
	read    int64
}

func (h *shellHost) here(text string) string {
	return strings.ReplaceAll(text, "/codebuild/output", h.root)
}

func (h *shellHost) Open(context.Context) (map[string]string, error) {
	return map[string]string{"AWS_REGION": h.order.Region, "OVERRIDDEN": "host"}, h.refuse
}
func (h *shellHost) Log(line string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lines = append(h.lines, line)
}
func (h *shellHost) Hide(value string) { h.hidden = append(h.hidden, value) }
func (h *shellHost) Object(_ context.Context, bucket, key string) ([]byte, error) {
	if data, found := h.objects[bucket+"/"+key]; found {
		return data, nil
	}
	return nil, &BuildFailure{"ACCESS_DENIED", "s3:GetObject: AccessDenied"}
}
func (h *shellHost) Store(_ context.Context, bucket, key string, data []byte, metadata map[string]string) error {
	if metadata["codebuild-buildarn"] != h.order.ARN {
		return errors.New("no build ARN")
	}
	h.stored[bucket+"/"+key] = data
	return nil
}
func (h *shellHost) Parameter(_ context.Context, name string) (string, error) {
	if value, found := h.secrets[name]; found {
		return value, nil
	}
	return "", &BuildFailure{"ACCESS_DENIED", "ssm:GetParameter: AccessDeniedException"}
}
func (h *shellHost) Secret(ctx context.Context, id, stage, version string) (string, error) {
	return h.Parameter(ctx, strings.Join([]string{id, stage, version}, "|"))
}
func (h *shellHost) Place(_ context.Context, files []BuildFile) error {
	for _, file := range files {
		path := h.here(file.Path)
		dir := path
		if !file.Directory {
			dir = filepath.Dir(path)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if !file.Directory {
			if err := os.WriteFile(path, file.Data, os.FileMode(file.Mode)); err != nil {
				return err
			}
		}
	}
	return nil
}
func (h *shellHost) Run(ctx context.Context, shell, script string, env map[string]string, output io.Writer) (int, error) {
	if h.block != nil && env == nil && output == nil {
		close(h.block)
		<-ctx.Done()
		return 0, context.Cause(ctx)
	}
	if output == nil {
		return h.share(ctx, shell, script, env)
	}
	command := exec.CommandContext(ctx, shell, "-c", h.here(script))
	command.Dir, command.Env = h.root, h.environment(env)
	var text bytes.Buffer
	command.Stdout, command.Stderr = output, &text
	err := command.Run()
	h.print(text.String())
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return 0, err
}
func (h *shellHost) environment(env map[string]string) []string {
	all := []string{"PATH=" + os.Getenv("PATH")}
	for name, value := range env {
		all = append(all, name+"="+h.here(value))
	}
	return all
}
func (h *shellHost) print(text string) {
	for line := range strings.Lines(text) {
		h.Log(strings.TrimSuffix(line, "\n"))
	}
}
func (h *shellHost) share(ctx context.Context, shell, script string, env map[string]string) (int, error) {
	file, log := filepath.Join(h.root, "script.sh"), filepath.Join(h.root, "log")
	if err := os.WriteFile(file, []byte(h.here(script)), 0o600); err != nil {
		return 0, err
	}
	if h.shared != nil && (env != nil || h.shared.name != shell) {
		h.shared.end()
		h.shared = nil
	}
	if h.shared == nil {
		text, err := os.Create(log)
		if err != nil {
			return 0, err
		}
		status, told, err := os.Pipe()
		if err != nil {
			return 0, err
		}
		wait, start, err := os.Pipe()
		if err != nil {
			return 0, err
		}
		agent, err := os.ReadFile("../build_agent.cjs")
		loop := regexp.MustCompile(`(?m)^const loop = '(.*)';$`).FindSubmatch(agent)
		if err != nil || loop == nil {
			return 0, errors.Join(errors.New("the agent has no loop"), err)
		}
		command := exec.Command(shell, "-c", string(loop[1]), file)
		command.Dir, command.Env, command.ExtraFiles = h.root, h.environment(env), []*os.File{8 - 3: told, 9 - 3: wait}
		command.Stdout, command.Stderr = text, text
		err = command.Start()
		_, _, _ = text.Close(), told.Close(), wait.Close()
		if err != nil {
			return 0, err
		}
		h.shared = &sharedShell{command: command, name: shell, start: start, status: bufio.NewReader(status)}
	}
	s := h.shared
	defer context.AfterFunc(ctx, func() { _ = s.command.Process.Kill() })()
	_, _ = io.WriteString(s.start, "\n")
	line, ended := s.status.ReadString('\n')
	text, err := os.ReadFile(log)
	if err != nil {
		return 0, err
	}
	h.print(string(text[s.read:]))
	s.read = int64(len(text))
	if ended == nil {
		return strconv.Atoi(strings.TrimSpace(line))
	}
	h.shared = nil
	return s.end(), nil
}
func (s *sharedShell) end() int {
	_ = s.start.Close()
	_ = s.command.Wait()
	return s.command.ProcessState.ExitCode()
}
func (h *shellHost) Files(_ context.Context, dir string) (io.ReadCloser, error) {
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	err := errors.Join(w.AddFS(os.DirFS(h.here(dir))), w.Close())
	return archiveStream{&out, h.broken}, err
}

type archiveStream struct {
	io.Reader
	err error
}

func (s archiveStream) Close() error { return s.err }
func (h *shellHost) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed++
	if h.shared != nil {
		h.shared.end()
		h.shared = nil
	}
}

func (h *shellHost) said(text string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.ContainsFunc(h.lines, func(line string) bool { return strings.Contains(line, text) })
}

func containerTest(t *testing.T) (*cbTest, *shellHost) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the commands need a POSIX shell")
	}
	c := newCBTest(t)
	h := &shellHost{root: t.TempDir(), objects: map[string][]byte{}, secrets: map[string]string{}, stored: map[string][]byte{}}
	c.engine.cfg.BuildContainers = NewBuildContainers([]string{"aws/codebuild/standard:7.0"}, func(order BuildOrder) BuildHost {
		h.order = order
		return h
	})
	t.Cleanup(func() { c.engine.cfg.BuildContainers.Close() })
	return c, h
}

// run starts a build and returns it once it has ended.
func (c *cbTest) run(name string, extra map[string]any) map[string]any {
	c.t.Helper()
	build := c.start(name, extra)
	if build["buildStatus"] != "IN_PROGRESS" || build["buildComplete"] != false {
		c.t.Fatalf("StartBuild waited for the build: %v", build["buildStatus"])
	}
	for deadline := time.Now().Add(20 * time.Second); build["buildComplete"] != true; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			c.t.Fatal("the build does not end: " + cbPhases(build))
		}
		build = c.get(str(build["id"]))
	}
	return build
}

func statuses(build map[string]any) string {
	var words []string
	for _, item := range build["phases"].([]any) {
		phase := item.(map[string]any)
		words = append(words, str(phase["phaseType"])+"="+str(phase["phaseStatus"]))
	}
	return str(build["buildStatus"]) + ": " + strings.Join(words, " ")
}

const cbBefore = "SUBMITTED=SUCCEEDED QUEUED=SUCCEEDED PROVISIONING=SUCCEEDED "

func TestContainerBuildKeepsOneShellAndExports(t *testing.T) {
	for _, shell := range []string{"bash", "/bin/sh"} {
		c, h := containerTest(t)
		c.project("ledger", `version: 0.2
env:
  shell: `+shell+`
  variables: {FROM_SPEC: spec, OVERRIDDEN: spec}
  exported-variables: [TOTAL, PLACE, OVERRIDDEN, NEVER_SET, LINES]
phases:
  build:
    commands: |-
      set -eu
      printf '4\n5\n' > numbers.txt
      . ./add.sh
  pre_build:
    commands:
      - printf 'TOTAL=0\nwhile read n; do TOTAL=$((TOTAL + n)); done < numbers.txt\n' > add.sh
      - mkdir deeper && cd deeper
      - cd .. && test -z "${GONE-}" && GONE=1
      - unset FROM_SPEC GONE
  post_build:
    commands:
      - trap 'echo replaced' EXIT; cd /; PLACE="$PWD ${FROM_SPEC-unset} ${GONE-unset} $CODEBUILD_BUILD_SUCCEEDING"
      - |-
        LINES="it's
        \"two\" lines"; exit 0
`)
		build := c.run("ledger", map[string]any{"environmentVariablesOverride": []any{map[string]any{"name": "OVERRIDDEN", "value": "request"}}})
		exported, _ := json.Marshal(build["exportedEnvironmentVariables"])
		want := `[{"name":"TOTAL","value":"9"},{"name":"PLACE","value":"/ unset unset 1"},{"name":"OVERRIDDEN","value":"request"},{"name":"NEVER_SET","value":""},{"name":"LINES","value":"it's\n\"two\" lines"}]`
		if statuses(build) != "SUCCEEDED: "+cbBefore+"DOWNLOAD_SOURCE=SUCCEEDED INSTALL=SUCCEEDED PRE_BUILD=SUCCEEDED BUILD=SUCCEEDED POST_BUILD=SUCCEEDED UPLOAD_ARTIFACTS=SUCCEEDED FINALIZING=SUCCEEDED COMPLETED=" || string(exported) != want {
			t.Errorf("%s: %s\n%s\n%s", shell, statuses(build), exported, strings.Join(h.lines, "\n"))
		}
		if !h.said("replaced") || h.closed == 0 {
			t.Errorf("%s: closed %d times\n%s", shell, h.closed, strings.Join(h.lines, "\n"))
		}
	}
}

// Version 0.2 runs all commands in the same shell, so that one can use what
// another one defined.
func TestContainerBuildCommandsShareTheirShell(t *testing.T) {
	for _, shell := range []string{"bash", "/bin/sh"} {
		c, h := containerTest(t)
		c.project("shared", `version: 0.2
env: {shell: `+shell+`}
phases:
  install:
    commands:
      - |-
        say() { echo "said $1 $count"; }
        exec 3>>notes
        trap 'echo "tidied $count $?"' EXIT
      - set -u
  pre_build:
    commands: [count=2, say hello, 'echo noted >&3; cat notes', 'echo "options $-"']
  build:
    commands:
      - set -e
      - |-
        count=3
        false
        echo published
  post_build:
    commands: ['echo "after $count $-"; trap "echo tidied last" EXIT']
`)
		build := c.run("shared", nil)
		if got := statuses(build); !strings.Contains(got, "PRE_BUILD=SUCCEEDED BUILD=FAILED POST_BUILD=SUCCEEDED") {
			t.Errorf("%s: %s", shell, got)
		}
		var said []string
		for _, line := range h.lines {
			if word, _, _ := strings.Cut(line, " "); slices.Contains([]string{"said", "noted", "published", "tidied"}, word) {
				said = append(said, line)
			}
		}
		if want := []string{"said hello 2", "noted", "tidied 3 1", "tidied last"}; !slices.Equal(said, want) {
			t.Errorf("%s: %q", shell, said)
		}
		for before, option := range map[string]string{"options ": "u", "after 3 ": "e"} {
			if !slices.ContainsFunc(h.lines, func(line string) bool {
				options, found := strings.CutPrefix(line, before)
				return found && strings.Contains(options, option)
			}) {
				t.Errorf("%s: no option %s\n%s", shell, option, strings.Join(h.lines, "\n"))
			}
		}
	}
}

// The file of the first command ends the export of all variables.
func TestContainerBuildExportsAfterAnotherCommandEndedIt(t *testing.T) {
	for _, shell := range []string{"bash", "/bin/sh"} {
		c, h := containerTest(t)
		c.project("dotenv", `version: 0.2
env: {shell: `+shell+`, exported-variables: [STAGE, VERSION]}
phases:
  build:
    commands: [echo STAGE=beta >.env, set -a; . ./.env; set +a, VERSION=1.2.3, "sh -c 'echo child $VERSION'"]
`)
		build := c.run("dotenv", nil)
		if exported, _ := json.Marshal(build["exportedEnvironmentVariables"]); string(exported) != `[{"name":"STAGE","value":"beta"},{"name":"VERSION","value":"1.2.3"}]` || !h.said("child 1.2.3") {
			t.Errorf("%s: %s, %s\n%s", shell, statuses(build), exported, strings.Join(h.lines, "\n"))
		}
	}
}

func TestContainerBuildReportsAnErrorOnceToItsTrap(t *testing.T) {
	c, h := containerTest(t)
	c.project("trapped", `version: 0.2
env: {shell: bash}
phases:
  pre_build:
    commands:
      - trap 'echo "oops $?"' ERR
      - echo no error
  build:
    commands:
      - (exit 6)
  post_build:
    commands:
      - env | grep __build || echo clean
`)
	build := c.run("trapped", nil)
	oops := 0
	for _, line := range h.lines {
		if line == "oops 6" {
			oops++
		}
	}
	if oops != 1 || !h.said("COMMAND_EXECUTION_ERROR Message: Error while executing command: (exit 6). Reason: exit status 6") || !slices.Contains(h.lines, "clean") || build["buildStatus"] != "FAILED" {
		t.Errorf("%s, %d errors\n%s", statuses(build), oops, strings.Join(h.lines, "\n"))
	}
}

func TestContainerBuildPhaseTransitions(t *testing.T) {
	after := cbBefore + "DOWNLOAD_SOURCE=SUCCEEDED "
	for name, tc := range map[string]struct{ phases, want, said, silent string }{
		"install fails": {"install: {commands: ['false', echo later], finally: [echo cleanup]}\n  build: {commands: [echo built]}",
			"FAILED: " + after + "INSTALL=FAILED FINALIZING=SUCCEEDED COMPLETED=", "cleanup", "later"},
		"pre_build fails": {"pre_build: {commands: [exit 3]}\n  build: {commands: [echo built]}",
			"FAILED: " + after + "INSTALL=SUCCEEDED PRE_BUILD=FAILED FINALIZING=SUCCEEDED COMPLETED=", "exit status 3", "built"},
		"build fails": {"build: {commands: ['false', echo later]}\n  post_build: {commands: ['echo succeeding=$CODEBUILD_BUILD_SUCCEEDING']}",
			"FAILED: " + after + "INSTALL=SUCCEEDED PRE_BUILD=SUCCEEDED BUILD=FAILED POST_BUILD=SUCCEEDED UPLOAD_ARTIFACTS=SUCCEEDED FINALIZING=SUCCEEDED COMPLETED=", "succeeding=0", "later"},
		"finally fails": {"build: {commands: [echo built], finally: ['false', echo later]}",
			"FAILED: " + after + "INSTALL=SUCCEEDED PRE_BUILD=SUCCEEDED BUILD=FAILED POST_BUILD=SUCCEEDED UPLOAD_ARTIFACTS=SUCCEEDED FINALIZING=SUCCEEDED COMPLETED=", "built", "later"},
		"build aborts": {"build: {on-failure: ABORT, commands: ['false']}\n  post_build: {commands: [echo later]}",
			"FAILED: " + after + "INSTALL=SUCCEEDED PRE_BUILD=SUCCEEDED BUILD=FAILED UPLOAD_ARTIFACTS=SUCCEEDED FINALIZING=SUCCEEDED COMPLETED=", "exit status 1", "later"},
		"install continues": {"install: {on-failure: CONTINUE, commands: ['false']}\n  build: {commands: [echo built]}",
			"FAILED: " + after + "INSTALL=FAILED PRE_BUILD=SUCCEEDED BUILD=SUCCEEDED POST_BUILD=SUCCEEDED UPLOAD_ARTIFACTS=SUCCEEDED FINALIZING=SUCCEEDED COMPLETED=", "built", "nothing"},
	} {
		t.Run(name, func(t *testing.T) {
			c, h := containerTest(t)
			c.project("steps", "version: 0.2\nphases:\n  "+tc.phases+"\n")
			build := c.run("steps", nil)
			h.mu.Lock()
			h.lines = slices.DeleteFunc(h.lines, func(line string) bool { return strings.Contains(line, "Running command") })
			h.mu.Unlock()
			if statuses(build) != tc.want || !h.said(tc.said) || h.said(tc.silent) {
				t.Errorf("%s\n%s", statuses(build), strings.Join(h.lines, "\n"))
			}
		})
	}
	c, _ := containerTest(t)
	c.project("steps", "version: 0.2\nphases:\n  build:\n    commands: ['exit 3']\n")
	for _, item := range c.run("steps", nil)["phases"].([]any) {
		if phase := item.(map[string]any); phase["phaseType"] == "BUILD" {
			if got, _ := json.Marshal(phase["contexts"]); string(got) != `[{"message":"Error while executing command: exit 3. Reason: exit status 3","statusCode":"COMMAND_EXECUTION_ERROR"}]` {
				t.Errorf("%s", got)
			}
		}
	}
}

func TestContainerBuildVariables(t *testing.T) {
	c, h := containerTest(t)
	h.secrets = map[string]string{"/ledger/key": "parameter-value", "ledger||": `{"user":"clerk","pin":7}`, "arn:aws:secretsmanager:us-east-1:000000000000:secret:ledger-abcdef|AWSPREVIOUS|": "whole"}
	project := cbProject("ledger", `version: 0.2
env:
  parameter-store: {KEY: /ledger/key}
  secrets-manager: {USER_NAME: "ledger:user", PIN: "ledger:pin", OLD: "arn:aws:secretsmanager:us-east-1:000000000000:secret:ledger-abcdef::AWSPREVIOUS"}
phases:
  build:
    commands:
      - test "$KEY $USER_NAME $PIN $OLD $KIND" = "parameter-value clerk 7 whole parameter-value"
      - test "$CODEBUILD_BUILD_ID $CODEBUILD_BUILD_NUMBER $AWS_REGION" = "`+"$CODEBUILD_BUILD_ID"+` 1 us-east-1" && test -n "$CODEBUILD_BUILD_ID"
`, func(p map[string]any) {
		p["environment"].(map[string]any)["environmentVariables"] = []any{map[string]any{"name": "KIND", "value": "/ledger/key", "type": "PARAMETER_STORE"}}
	})
	expect(t, c.call("CreateProject", project), 200, "")
	if build := c.run("ledger", nil); build["buildStatus"] != "SUCCEEDED" {
		t.Fatalf("%s\n%s", statuses(build), strings.Join(h.lines, "\n"))
	}
	for _, secret := range []string{"parameter-value", "clerk", "7", "whole"} {
		if !slices.Contains(h.hidden, secret) {
			t.Errorf("%s is not hidden from the log", secret)
		}
	}
	// A variable that the role cannot read ends the build before a command.
	delete(h.secrets, "/ledger/key")
	if got := statuses(c.run("ledger", nil)); got != "FAILED: "+cbBefore+"DOWNLOAD_SOURCE=FAILED COMPLETED=" {
		t.Error(got)
	}
	// The value of a secret must not leave through an exported variable.
	h.secrets["/ledger/key"] = "parameter-value"
	export := map[string]any{"buildspecOverride": "version: 0.2\nenv: {exported-variables: [KIND]}\nphases: {build: {commands: [true]}}\n"}
	if build := c.run("ledger", export); build["buildStatus"] != "FAILED" || len(build["exportedEnvironmentVariables"].([]any)) != 0 {
		t.Error(statuses(build))
	}
	// Only the definition that counts decides whether a variable is a secret.
	h.secrets["ledger||"] = `{"user":"clerk"}`
	for name, reference := range map[string]string{"KEY": "parameter-store: {KEY: /ledger/key}", "USER_NAME": `secrets-manager: {USER_NAME: "ledger:user"}`} {
		export["buildspecOverride"] = "version: 0.2\nenv:\n  " + reference + "\n  exported-variables: [" + name + "]\nphases: {build: {commands: [true]}}\n"
		delete(export, "environmentVariablesOverride")
		if build := c.run("ledger", export); build["buildStatus"] != "FAILED" || len(build["exportedEnvironmentVariables"].([]any)) != 0 {
			t.Errorf("%s: %s", name, statuses(build))
		}
		export["environmentVariablesOverride"] = []any{map[string]any{"name": name, "value": "plain", "type": "PLAINTEXT"}}
		build := c.run("ledger", export)
		if got, _ := json.Marshal(build["exportedEnvironmentVariables"]); build["buildStatus"] != "SUCCEEDED" || string(got) != `[{"name":"`+name+`","value":"plain"}]` {
			t.Errorf("%s: %s, exported %s", name, statuses(build), got)
		}
	}
}

func TestContainerBuildReadsOnlyTheVariablesThatCount(t *testing.T) {
	c, h := containerTest(t)
	h.secrets = map[string]string{"/ledger/unused": "overridden", "/ledger/key": "parameter-value"}
	expect(t, c.call("CreateProject", cbProject("ledger", `version: 0.2
env:
  parameter-store: {REGION_NAME: /ledger/missing, KEY: /ledger/missing}
  secrets-manager: {PIN: "missing:pin", MODE: "missing:mode"}
phases:
  build:
    commands:
      - test "$REGION_NAME $KEY $PIN $MODE" = "north parameter-value 7 fast"
`, func(p map[string]any) {
		p["environment"].(map[string]any)["environmentVariables"] = []any{
			map[string]any{"name": "REGION_NAME", "value": "/ledger/missing", "type": "PARAMETER_STORE"},
			map[string]any{"name": "KEY", "value": "/ledger/key", "type": "PARAMETER_STORE"},
			map[string]any{"name": "PIN", "value": "/ledger/unused", "type": "PARAMETER_STORE"},
			map[string]any{"name": "MODE", "value": "fast"},
		}
	})), 200, "")
	override := map[string]any{"environmentVariablesOverride": []any{map[string]any{"name": "REGION_NAME", "value": "north"}, map[string]any{"name": "PIN", "value": "7", "type": "PLAINTEXT"}}}
	if build := c.run("ledger", override); build["buildStatus"] != "SUCCEEDED" || !slices.Equal(h.hidden, []string{"parameter-value"}) {
		t.Errorf("%s, hidden %q\n%s", statuses(build), h.hidden, strings.Join(h.lines, "\n"))
	}
	// Without the request, the project's reference counts and cannot be read.
	if got := statuses(c.run("ledger", nil)); got != "FAILED: "+cbBefore+"DOWNLOAD_SOURCE=FAILED COMPLETED=" {
		t.Error(got)
	}
}

func TestContainerBuildSourceAndArtifacts(t *testing.T) {
	c, h := containerTest(t)
	h.objects["inbox/source.zip"] = sourceArchive(t, "ci/build.yml", `version: 0.2
phases:
  build:
    commands:
      - mkdir -p dist/one/deep dist/two
      - cp data.txt dist/one/a.txt; cp data.txt dist/one/deep/b.txt; cp data.txt dist/two/c.log; echo no > outside.txt
artifacts:
  files: ['**/*']
  exclude-paths: ['**/*.log']
  base-directory: dist
  name: report-$CODEBUILD_BUILD_NUMBER
`, "data.txt", "seven")
	project := func(name string, change func(artifacts map[string]any)) {
		t.Helper()
		artifacts := map[string]any{"type": "S3", "location": "outbox", "path": "/reports/", "name": "fixed", "packaging": "NONE"}
		change(artifacts)
		expect(t, c.call("CreateProject", cbProject(name, "ci/build.yml", func(p map[string]any) {
			p["source"] = map[string]any{"type": "S3", "location": "inbox/source.zip", "buildspec": "ci/build.yml"}
			p["artifacts"] = artifacts
		})), 200, "")
	}
	stored := func() string {
		names := []string{}
		for name := range h.stored {
			names = append(names, name)
		}
		slices.Sort(names)
		return strings.Join(names, " ")
	}
	project("plain", func(a map[string]any) { a["namespaceType"] = "NONE" })
	if build := c.run("plain", nil); build["buildStatus"] != "SUCCEEDED" || stored() != "outbox/reports/fixed/one/a.txt outbox/reports/fixed/one/deep/b.txt" || string(h.stored["outbox/reports/fixed/one/a.txt"]) != "seven" {
		t.Fatalf("%s\n%s\n%s", statuses(build), stored(), strings.Join(h.lines, "\n"))
	}
	clear(h.stored)
	h.root = t.TempDir()
	project("packed", func(a map[string]any) {
		a["packaging"], a["namespaceType"], a["overrideArtifactName"] = "ZIP", "BUILD_ID", true
	})
	build := c.run("packed", nil)
	_, uuid, _ := strings.Cut(str(build["id"]), ":")
	if key := "outbox/reports/" + uuid + "/report-1"; stored() != key || build["artifacts"].(map[string]any)["location"] != "arn:aws:s3:::"+key || str(build["artifacts"].(map[string]any)["sha256sum"]) == "" {
		t.Fatalf("%s: %v, %v", statuses(build), stored(), build["artifacts"])
	}
	for _, data := range h.stored {
		archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil || len(archive.File) != 2 || archive.File[0].Name != "one/a.txt" {
			t.Fatalf("%v, %v", archive, err)
		}
	}
	// An unreadable source and an archive without the buildspec fail the build.
	good := h.objects["inbox/source.zip"]
	delete(h.objects, "inbox/source.zip")
	if got := statuses(c.run("plain", nil)); got != "FAILED: "+cbBefore+"DOWNLOAD_SOURCE=FAILED COMPLETED=" {
		t.Error(got)
	}
	h.objects["inbox/source.zip"] = sourceArchive(t, "other.yml", "version: 0.2")
	if got := statuses(c.run("plain", nil)); got != "FAILED: "+cbBefore+"DOWNLOAD_SOURCE=FAILED COMPLETED=" {
		t.Error(got)
	}
	h.objects["inbox/source.zip"], h.root, h.broken = good, t.TempDir(), errors.New("the engine failed")
	clear(h.stored)
	if got := statuses(c.run("plain", nil)); !strings.Contains(got, "UPLOAD_ARTIFACTS=FAILED") || len(h.stored) != 0 {
		t.Error(got, stored())
	}
	h.root, h.broken = t.TempDir(), nil
	missing := map[string]any{"buildspecOverride": "version: 0.2\nphases: {build: {commands: [echo built]}}\nartifacts: {files: [absent.txt]}\n"}
	if got := statuses(c.run("plain", missing)); !strings.Contains(got, "UPLOAD_ARTIFACTS=FAILED") || !strings.HasPrefix(got, "FAILED") {
		t.Error(got)
	}
}

// linkHost archives the files as a container engine does: a further name of a
// file is a hard link to the first one. The names are sorted.
type linkHost struct{ *shellHost }

func (h linkHost) Files(_ context.Context, dir string) (io.ReadCloser, error) {
	args := []string{"-C", h.here(dir), "-cf", "-"}
	err := fs.WalkDir(os.DirFS(h.here(dir)), ".", func(name string, entry fs.DirEntry, err error) error {
		if !entry.IsDir() {
			args = append(args, "./"+name)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	out, err := exec.Command("tar", args...).Output()
	return io.NopCloser(bytes.NewReader(out)), err
}

func TestContainerBuildStoresHardLinks(t *testing.T) {
	c, h := containerTest(t)
	c.engine.cfg.BuildContainers = NewBuildContainers([]string{"aws/codebuild/standard:7.0"}, func(order BuildOrder) BuildHost {
		h.order = order
		return linkHost{h}
	})
	expect(t, c.call("CreateProject", cbProject("links", `version: 0.2
phases:
  build:
    commands:
      - mkdir -p dist/a; echo out >all.txt; cd dist
      - ln ../all.txt outside; echo cut >a/cut; ln a/cut excluded; echo two >b1; ln b1 b2; ln b1 b3; touch c1; ln c1 c2; ln -s b1 d1; ln d1 d2
artifacts: {files: ['**/*'], exclude-paths: ['a/*'], base-directory: dist}
`, func(p map[string]any) {
		p["artifacts"] = map[string]any{"type": "S3", "location": "outbox", "name": "out", "packaging": "NONE"}
	})), 200, "")
	build := c.run("links", nil)
	got := map[string]string{}
	for name, data := range h.stored {
		got[strings.TrimPrefix(name, "outbox/out/")] = string(data)
	}
	if want := map[string]string{"outside": "out\n", "excluded": "cut\n", "b1": "two\n", "b2": "two\n", "b3": "two\n", "c1": "", "c2": ""}; build["buildStatus"] != "SUCCEEDED" || !maps.Equal(got, want) {
		t.Errorf("%s: %q\n%s", statuses(build), got, strings.Join(h.lines, "\n"))
	}
}

func TestContainerBuildReadsALongBuildspecOfItsSource(t *testing.T) {
	c, h := containerTest(t)
	expect(t, c.call("CreateProject", cbProject("long", "", func(p map[string]any) {
		p["source"] = map[string]any{"type": "S3", "location": "inbox/source.zip"}
	})), 200, "")
	spec := "version: 0.2\nphases: {build: {commands: [echo built]}}\n#"
	for size, want := range map[int]string{
		cbMaxContainerSpec:     "SUCCEEDED: " + cbBefore + "DOWNLOAD_SOURCE=SUCCEEDED INSTALL=SUCCEEDED PRE_BUILD=SUCCEEDED BUILD=SUCCEEDED POST_BUILD=SUCCEEDED UPLOAD_ARTIFACTS=SUCCEEDED FINALIZING=SUCCEEDED COMPLETED=",
		cbMaxContainerSpec + 1: "FAILED: " + cbBefore + "DOWNLOAD_SOURCE=FAILED COMPLETED=",
	} {
		h.objects["inbox/source.zip"] = sourceArchive(t, "buildspec.yml", spec+strings.Repeat("x", size-len(spec)))
		if got := statuses(c.run("long", nil)); got != want {
			t.Errorf("a buildspec of %d bytes: %s", size, got)
		}
	}
}

func TestContainerBuildInterruptions(t *testing.T) {
	spec := "version: 0.2\nphases: {build: {commands: [echo begun]}, post_build: {commands: [echo later]}}\n"
	for status, end := range map[string]func(*cbTest, string){
		"STOPPED": func(c *cbTest, id string) { expect(c.t, c.call("StopBuild", map[string]any{"id": id}), 200, "") },
		"TIMED_OUT": func(c *cbTest, id string) {
			containers := c.engine.cfg.BuildContainers
			containers.mu.Lock()
			defer containers.mu.Unlock()
			containers.active[id].cancel(errBuildTimeout)
		},
		"FAULT": func(c *cbTest, _ string) { c.engine.cfg.BuildContainers.Close() },
	} {
		c, h := containerTest(t)
		c.project("wait", spec)
		h.block = make(chan struct{})
		id := str(c.start("wait", nil)["id"])
		<-h.block
		if got := statuses(c.get(id)); got != "IN_PROGRESS: "+cbBefore+"DOWNLOAD_SOURCE=SUCCEEDED INSTALL=SUCCEEDED PRE_BUILD=SUCCEEDED BUILD=IN_PROGRESS" {
			t.Errorf("%s: %s", status, got)
		}
		end(c, id)
		c.engine.cfg.BuildContainers.work.Wait()
		if got := statuses(c.get(id)); got != status+": "+cbBefore+"DOWNLOAD_SOURCE=SUCCEEDED INSTALL=SUCCEEDED PRE_BUILD=SUCCEEDED BUILD="+status+" COMPLETED=" || h.closed == 0 {
			t.Errorf("%s, closed %d times", got, h.closed)
		}
	}
}

// goneLater is a host whose container needs time to disappear.
type goneLater struct {
	*shellHost
	gone chan struct{}
}

func (h goneLater) Close() { <-h.gone }

func TestContainerBuildStopsAtAnyTime(t *testing.T) {
	c, h := containerTest(t)
	c.project("wait", "version: 0.2\nphases: {build: {commands: [echo begun]}}\n")
	containers := c.engine.cfg.BuildContainers
	// The host is made after the row is visible and before the build runs.
	factory := containers.host
	containers.host = func(order BuildOrder) BuildHost {
		expect(t, c.call("StopBuild", map[string]any{"id": order.ID}), 200, "")
		return factory(order)
	}
	id := str(c.start("wait", nil)["id"])
	containers.work.Wait()
	if got := statuses(c.get(id)); got != "STOPPED: SUBMITTED=SUCCEEDED QUEUED=SUCCEEDED COMPLETED=" || len(h.lines) != 0 {
		t.Errorf("%s\n%s", got, strings.Join(h.lines, "\n"))
	}

	// Stopped builds count until their containers are gone, so others wait. A
	// build beyond the queue is refused and leaves nothing behind.
	gone := make(chan struct{})
	leave := sync.OnceFunc(func() { close(gone) })
	defer leave()
	containers.host = func(order BuildOrder) BuildHost { return goneLater{h, gone} }
	for range cbMaxWorking {
		expect(t, c.call("StopBuild", map[string]any{"id": c.start("wait", nil)["id"]}), 200, "")
	}
	var waiting []any
	for range cbMaxQueued {
		build := c.start("wait", nil)
		if got := statuses(build); got != cbWaiting {
			t.Fatal(got)
		}
		waiting = append(waiting, build["id"])
	}
	before := c.dump()
	expect(t, c.call("StartBuild", map[string]any{"projectName": "wait"}), 400, "AccountLimitExceededException")
	if c.dump() != before {
		t.Error("a refused build left a row")
	}
	for _, id := range waiting {
		expect(t, c.call("StopBuild", map[string]any{"id": id}), 200, "")
	}
	leave()
	containers.work.Wait()
	containers.host = factory
	if _, err := c.db.Exec("CREATE TRIGGER refused BEFORE INSERT ON aws_codebuild_builds BEGIN SELECT RAISE(ABORT, 'no row'); END"); err != nil {
		t.Fatal(err)
	}
	for range cbMaxWorking + cbMaxQueued + 1 {
		if r := c.call("StartBuild", map[string]any{"projectName": "wait"}); r.status == 200 {
			t.Fatal("a build started without a row")
		}
	}
	if _, err := c.db.Exec("DROP TRIGGER refused"); err != nil {
		t.Fatal(err)
	}
	if build := c.run("wait", nil); build["buildStatus"] != "SUCCEEDED" {
		t.Error(statuses(build))
	}

	// Nobody would end a build that starts after Close.
	containers.Close()
	before = c.dump()
	if r := c.call("StartBuild", map[string]any{"projectName": "wait"}); r.status != 500 || c.dump() != before {
		t.Errorf("a build after Close: HTTP %d", r.status)
	}
}

const cbWaiting = "IN_PROGRESS: SUBMITTED=SUCCEEDED QUEUED=IN_PROGRESS"

// heldHost is a host whose container opens when the test lets it.
type heldHost struct {
	*shellHost
	open <-chan struct{}
}

func (h heldHost) Open(ctx context.Context) (map[string]string, error) {
	select {
	case <-h.open:
		return h.shellHost.Open(ctx)
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// queueTest starts builds whose containers open when the test lets them. A clock
// that is ahead by a duration tells what the builds become.
type queueTest struct {
	*cbTest
	containers *BuildContainers
	ahead      atomic.Int64
	mu         sync.Mutex
	gates      map[string]chan struct{}
}

const (
	cbWorks = "IN_PROGRESS: SUBMITTED=SUCCEEDED QUEUED=SUCCEEDED PROVISIONING=IN_PROGRESS"
	cbDone  = "SUCCEEDED: "
)

func newQueueTest(t *testing.T) *queueTest {
	c, _ := containerTest(t)
	q := &queueTest{cbTest: c, containers: c.engine.cfg.BuildContainers, gates: map[string]chan struct{}{}}
	now := c.now
	c.engine.cfg.Now = func() time.Time { return now.Add(time.Duration(q.ahead.Load())) }
	q.containers.host = func(order BuildOrder) BuildHost {
		return heldHost{&shellHost{root: t.TempDir(), stored: map[string][]byte{}}, q.gate(order.ID)}
	}
	c.project("wait", "version: 0.2\nphases: {build: {commands: [echo begun]}}\n")
	return q
}

func (q *queueTest) gate(id string) chan struct{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.gates[id] == nil {
		q.gates[id] = make(chan struct{})
	}
	return q.gates[id]
}

// starts asks for a build of a project as another build, or as the operator.
func (q *queueTest) starts(project, parent string) reply {
	ctx := context.Background()
	if _, uuid, ok := strings.Cut(parent, ":"); ok {
		ctx = WithRoleSession(ctx, CodeBuildSession+uuid)
	}
	return q.sendCtx(ctx, "us-east-1", "StartBuild", map[string]any{"projectName": project})
}

func (q *queueTest) begin(parent string) string {
	q.t.Helper()
	r := q.starts("wait", parent)
	expect(q.t, r, 200, "")
	return str(r.body["build"].(map[string]any)["id"])
}

func (q *queueTest) becomes(id, want string) map[string]any {
	q.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		build := q.get(id)
		if got := statuses(build); strings.HasPrefix(got, want) {
			return build
		} else if time.Now().After(deadline) {
			q.t.Fatalf("%s, want %s", got, want)
		}
	}
}

// fill starts as many builds as can work at once.
func (q *queueTest) fill() []string {
	q.t.Helper()
	var ids []string
	for range cbMaxWorking {
		ids = append(ids, q.begin(""))
		q.becomes(ids[len(ids)-1], cbWorks)
	}
	return ids
}

func TestContainerBuildsWaitForTheirTurn(t *testing.T) {
	q := newQueueTest(t)
	first := q.fill()
	stopped, second, third := q.begin(""), q.begin(""), q.begin("")
	if build := q.becomes(second, cbWaiting); build["currentPhase"] != "QUEUED" || build["buildComplete"] != false {
		t.Errorf("a waiting build: %v", build)
	}
	expect(t, q.call("StopBuild", map[string]any{"id": stopped}), 200, "")
	q.becomes(stopped, "STOPPED: SUBMITTED=SUCCEEDED QUEUED=STOPPED COMPLETED=")

	// The builds that fill the limit start one build each and could wait for
	// it. A second one of the same build has to wait, like those before it.
	var children []string
	for _, parent := range first {
		children = append(children, q.begin(parent))
		q.becomes(children[len(children)-1], cbWorks)
	}
	again := q.begin(first[0])
	for _, id := range []string{second, third, again} {
		q.becomes(id, cbWaiting)
	}

	// The end of a child gives its place back to the build that started it, so
	// only the next child of that build can begin.
	close(q.gate(children[0]))
	q.becomes(children[0], cbDone)
	q.becomes(again, cbWorks)
	q.becomes(second, cbWaiting)

	// The timeout of a build begins with its turn.
	q.ahead.Store(int64(2 * time.Hour))
	close(q.gate(children[1]))
	q.becomes(children[1], "TIMED_OUT: ")
	close(q.gate(first[1]))
	q.becomes(second, cbWorks)
	q.becomes(third, cbWaiting)
	close(q.gate(second))
	if build := q.becomes(second, cbDone); build["phases"].([]any)[1].(map[string]any)["durationInSeconds"] != json.Number("7200") {
		t.Errorf("the build waited for %v", build["phases"].([]any)[1])
	}
	close(q.gate(third))
	q.becomes(third, cbDone)
	q.containers.Close()
	if len(q.containers.active) != 0 || len(q.containers.queue) != 0 {
		t.Errorf("%d builds and %d waiting ones are left", len(q.containers.active), len(q.containers.queue))
	}
}

// A build in the middle that ends first leaves its child to the build that
// started it, so the limit holds and no build waits for ever.
func TestContainerBuildLeavesItsChildrenBehind(t *testing.T) {
	q := newQueueTest(t)
	first := q.fill()
	middle := q.begin(first[0])
	q.becomes(middle, cbWorks)
	last := q.begin(middle)
	q.becomes(last, cbWorks)
	close(q.gate(middle))
	q.becomes(middle, cbDone)
	other := q.begin("")
	q.becomes(other, cbWaiting)
	for _, parent := range first[1:] {
		q.becomes(q.begin(parent), cbWorks)
	}
	q.becomes(other, cbWaiting)
	close(q.gate(last))
	q.becomes(last, cbDone)
	close(q.gate(first[0]))
	q.becomes(first[0], cbDone)
	q.becomes(other, cbWorks)
}

// Its project says how long a build can wait. One that waited too long stays
// ended when its turn comes.
func TestContainerBuildWaitsTooLong(t *testing.T) {
	q := newQueueTest(t)
	expect(t, q.call("CreateProject", cbProject("hasty", cbSpec("build", "true"), func(p map[string]any) { p["queuedTimeoutInMinutes"] = 5 })), 200, "")
	first := q.fill()
	r := q.starts("hasty", "")
	expect(t, r, 200, "")
	hasty, patient := str(r.body["build"].(map[string]any)["id"]), q.begin("")
	q.ahead.Store(int64(5*time.Minute - time.Second))
	q.becomes(hasty, cbWaiting)
	q.ahead.Store(int64(5 * time.Minute))
	const late = "TIMED_OUT: SUBMITTED=SUCCEEDED QUEUED=TIMED_OUT COMPLETED="
	q.becomes(hasty, late)
	close(q.gate(first[0]))
	q.becomes(patient, cbWorks) // so the turn of the hasty build is over
	q.becomes(hasty, late)
}

// The answer of StartBuild describes the build as it was admitted, also when its
// turn comes before the answer is written. So the build has phases of its own.
func TestContainerBuildKeepsItsPhasesToItself(t *testing.T) {
	q := newQueueTest(t)
	q.containers.host = func(BuildOrder) BuildHost { return &shellHost{refuse: errors.New("no container")} }
	const id = "wait:11111111-2222-4333-8444-555555555555"
	if _, err := q.containers.reserve(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	now := q.now.UnixMilli()
	build := &cbBuild{id: id, project: "wait", start: now, end: now + 60000, timeout: 5, snapshot: map[string]any{},
		run: &cbRun{Phases: []cbRunPhase{{Kind: "SUBMITTED", Status: "SUCCEEDED"}, {Kind: "QUEUED", Status: "IN_PROGRESS", Start: now}}}}
	(&request{e: q.engine, region: "us-east-1"}).cbLaunch(&cbAdmission{build: build, container: &cbContainerJob{}})
	q.containers.work.Wait()
	if got := build.run.Phases; len(got) != 2 || got[1].Status != "IN_PROGRESS" {
		t.Errorf("the build changed the answer: %+v", got)
	}
}

// Builds that start each other without an end wait at last.
func TestNestedContainerBuildsAreLimited(t *testing.T) {
	c := NewBuildContainers(nil, nil)
	ctx := context.Background()
	for i := range cbMaxContainers + 1 {
		id := "chain:" + strconv.Itoa(i)
		if queued, err := c.reserve(ctx, id); err != nil || queued != (i == cbMaxContainers) {
			t.Fatal(i, queued, err)
		}
		ctx = WithRoleSession(ctx, CodeBuildSession+strconv.Itoa(i))
	}
	c.release("chain:0")
	if len(c.queue) != 0 {
		t.Error("the last build still waits")
	}
	for i := range cbMaxContainers + 1 {
		c.release("chain:" + strconv.Itoa(i))
	}
	c.Close()
}

func TestContainerBuildGivesUpItsPlaceInTheQueue(t *testing.T) {
	c, h := containerTest(t)
	run := cbContainerRun{q: &request{e: c.engine}, host: h, end: 1, timeout: 60000,
		state: cbRun{Phases: []cbRunPhase{{Kind: "QUEUED", Status: "IN_PROGRESS"}}}}
	ctx, stop := run.wait(context.Background(), make(chan struct{}))
	defer stop()
	if got := cbInterrupted(ctx); got != "TIMED_OUT" || run.end != 1 {
		t.Errorf("%q at %d", got, run.end)
	}
	turn := make(chan struct{})
	close(turn)
	run.end, run.timeout = c.now.UnixMilli()+1000, 1
	ctx, stop = run.wait(context.Background(), turn)
	defer stop()
	<-ctx.Done()
	if got := cbInterrupted(ctx); got != "TIMED_OUT" || run.end != c.now.UnixMilli()+1 {
		t.Errorf("%q at %d after its turn", got, run.end)
	}
	for minutes, code := range map[int]int{4: 400, 5: 200, 480: 200, 481: 400} {
		name := "queue" + strconv.Itoa(minutes)
		r := c.call("CreateProject", cbProject(name, cbSpec("build", "true"), func(p map[string]any) { p["queuedTimeoutInMinutes"] = minutes }))
		if r.status != code {
			t.Errorf("a queued timeout of %d minutes: HTTP %d", minutes, r.status)
		}
	}
}

func TestContainerBuildOfAnEarlierProcess(t *testing.T) {
	c, h := containerTest(t)
	c.project("wait", "version: 0.2\nphases: {build: {commands: [echo begun]}}\n")
	done := c.run("wait", nil)
	h.block = make(chan struct{})
	id := str(c.start("wait", nil)["id"])
	<-h.block
	if _, err := c.db.Exec("INSERT INTO aws_codebuild_builds SELECT region,'wait:damaged',project,project_seq,9,start_ms,end_ms,stop_ms,timeout_min,'{',snapshot,'',fingerprint FROM aws_codebuild_builds WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.Exec("INSERT INTO aws_codebuild_builds SELECT region,'wait:11111111-2222-4333-8444-555555555555',project,project_seq,8,start_ms,start_ms+300*60000,stop_ms,timeout_min,?,snapshot,'',fingerprint FROM aws_codebuild_builds WHERE id=?",
		`{"phases":[{"kind":"SUBMITTED","status":"SUCCEEDED"},{"kind":"QUEUED","status":"IN_PROGRESS"}]}`, id); err != nil {
		t.Fatal(err)
	}
	c.restart()
	if got := statuses(c.get("wait:11111111-2222-4333-8444-555555555555")); got != "FAULT: SUBMITTED=SUCCEEDED QUEUED=FAULT COMPLETED=" {
		t.Error(got)
	}
	if got := statuses(c.get(id)); !strings.HasPrefix(got, "FAULT: ") || !strings.HasSuffix(got, "BUILD=FAULT COMPLETED=") {
		t.Error(got)
	}
	if got := c.get(str(done["id"])); got["buildStatus"] != "SUCCEEDED" {
		t.Errorf("a finished build changed to %v", got["buildStatus"])
	}
}

func TestBuildImageOptionPrefersTheClosestName(t *testing.T) {
	options := []string{"aws/codebuild/standard:*", "aws/codebuild/*", "aws/codebuild/standard:7.0", "aws/codebuild/standard:7*", "tide*", "harbor"}
	for image, want := range map[string]string{
		"aws/codebuild/standard:7.0":      "aws/codebuild/standard:7.0",
		"aws/codebuild/standard:7.0-24":   "aws/codebuild/standard:7*",
		"aws/codebuild/standard:6.0":      "aws/codebuild/standard:*",
		"aws/codebuild/amazonlinux2:5":    "aws/codebuild/*",
		"tide":                            "tide*",
		"harbor":                          "harbor",
		"harbor:2":                        "",
		"example.test/aws/codebuild/tide": "",
	} {
		// The options come from a map, so no order may matter.
		for range 2 {
			slices.Reverse(options)
			if name, ok := BuildImageOption(slices.Values(options), image); name != want || ok != (want != "") {
				t.Errorf("%s: %q %t, want %q", image, name, ok, want)
			}
		}
	}
}

func TestContainerBuildAdmission(t *testing.T) {
	c, h := containerTest(t)
	good := "version: 0.2\nphases: {build: {commands: [echo built]}}\n"
	for name, tc := range map[string]struct {
		reason string
		change func(map[string]any)
	}{
		"image":   {"--build-image other:1=", func(p map[string]any) { p["environment"].(map[string]any)["image"] = "other:1" }},
		"windows": {"environment.type", func(p map[string]any) { p["environment"].(map[string]any)["type"] = "WINDOWS_CONTAINER" }},
		"vpc":     {"vpcConfig", func(p map[string]any) { p["vpcConfig"] = map[string]any{"vpcId": "vpc-1"} }},
		"cache": {"cache/region", func(p map[string]any) {
			p["source"].(map[string]any)["buildspec"] = good + "cache: {region: x}\n"
		}},
		"source": {"source.type", func(p map[string]any) {
			p["source"] = map[string]any{"type": "GITHUB", "location": "https://example.test/a.git"}
		}},
		"artifacts": {"artifacts.type", func(p map[string]any) { p["artifacts"] = map[string]any{"type": "CODEPIPELINE"} }},
		"s3 logs": {"s3Logs", func(p map[string]any) {
			p["logsConfig"] = map[string]any{"s3Logs": map[string]any{"status": "ENABLED", "location": "logs/x"}}
		}},
		"reports": {`"reports"`, func(p map[string]any) { p["source"].(map[string]any)["buildspec"] = good + "reports: {}\n" }},
		"run-as": {"run-as", func(p map[string]any) {
			p["source"].(map[string]any)["buildspec"] = "version: 0.2\nphases: {build: {run-as: clerk, commands: [echo a]}}\n"
		}},
		"retry": {"on-failure", func(p map[string]any) {
			p["source"].(map[string]any)["buildspec"] = "version: 0.2\nphases: {build: {on-failure: RETRY, commands: [echo a]}}\n"
		}},
		"version": {"version must be 0.2", func(p map[string]any) {
			p["source"].(map[string]any)["buildspec"] = "version: 0.1\nphases: {build: {commands: [echo a]}}\n"
		}},
		"export of AWS": {"AWS_REGION", func(p map[string]any) {
			p["source"].(map[string]any)["buildspec"] = good + "env: {exported-variables: [AWS_REGION]}\n"
		}},
	} {
		expect(t, c.call("CreateProject", cbProject("refused-"+strings.ReplaceAll(name, " ", "-"), good, tc.change)), 200, "")
		before := c.dump()
		r := c.call("StartBuild", map[string]any{"projectName": "refused-" + strings.ReplaceAll(name, " ", "-")})
		expect(t, r, 400, "InvalidInputException")
		if !strings.Contains(strings.ReplaceAll(r.raw, `\"`, `"`), tc.reason) || c.dump() != before {
			t.Errorf("%s: %s", name, r.raw)
		}
	}
	// Default logs are delivered, so the build names their group and stream.
	expect(t, c.call("CreateProject", cbProject("logged", good, func(p map[string]any) { delete(p, "logsConfig") })), 200, "")
	build := c.run("logged", nil)
	_, uuid, _ := strings.Cut(str(build["id"]), ":")
	if h.order.LogGroup != "/aws/codebuild/logged" || h.order.LogStream != uuid || build["logs"].(map[string]any)["streamName"] != uuid {
		t.Errorf("%+v, %v", h.order, build["logs"])
	}
	named := map[string]any{"logsConfigOverride": map[string]any{"cloudWatchLogs": map[string]any{"status": "ENABLED", "groupName": "ledgers", "streamName": "daily"}}}
	build = c.run("logged", named)
	_, uuid, _ = strings.Cut(str(build["id"]), ":")
	if h.order.LogGroup != "ledgers" || h.order.LogStream != "daily/"+uuid {
		t.Errorf("%+v", h.order)
	}
	expect(t, c.call("CreateProject", cbProject("quiet", good, func(p map[string]any) { p["environment"].(map[string]any)["privilegedMode"] = true })), 200, "")
	if c.run("quiet", nil); h.order.LogGroup != "" {
		t.Errorf("disabled logs went to %s", h.order.LogGroup)
	}
	if !h.said("privilegedMode has no effect") || h.order.Privileged {
		t.Error("the log hides that the container is not privileged")
	}
	h.lines = nil
	expect(t, c.call("CreateProject", cbProject("cached", good+"cache: {key: deps, fallback-keys: [d], action: restore, paths: ['deps/**/*']}\n", func(p map[string]any) {
		p["cache"] = map[string]any{"type": "S3", "location": "caches/deps"}
	})), 200, "")
	if build := c.run("cached", nil); build["buildStatus"] != "SUCCEEDED" || !h.said("cache has no effect") {
		t.Errorf("a build with a cache: %v", build["buildStatus"])
	}
	c.engine.cfg.BuildContainers.Privileged = true
	h.lines = nil
	if c.run("quiet", nil); !h.order.Privileged || h.said("privilegedMode") {
		t.Error("the project does not use its privileged mode")
	}
	if c.run("logged", named); h.order.Privileged {
		t.Error("another project is privileged")
	}
	h.refuse = &BuildFailure{"ACCESS_DENIED", "the role is not available"}
	if got := statuses(c.run("quiet", nil)); got != "FAILED: SUBMITTED=SUCCEEDED QUEUED=SUCCEEDED PROVISIONING=FAILED COMPLETED=" {
		t.Error(got)
	}
}

func TestArtifactLocations(t *testing.T) {
	for pattern, names := range map[string][2]string{
		"**/*":     {"a.txt one/a.txt .hidden", ""},
		"*":        {"a.txt .hidden", "one/a.txt"},
		"one/*":    {"one/a.txt", "a.txt one/two/a.txt"},
		"one/**/*": {"one/a.txt one/two/a.txt", "a.txt"},
		"./a.txt":  {"a.txt", "abtxt one/a.txt"},
		"**/.*":    {".hidden one/.hidden", "a.txt"},
	} {
		for i, list := range names {
			for name := range strings.FieldsSeq(list) {
				if cbArtifactPattern(pattern).MatchString(name) != (i == 0) {
					t.Errorf("%s matches %s: %v", pattern, name, i != 0)
				}
			}
		}
	}
}
