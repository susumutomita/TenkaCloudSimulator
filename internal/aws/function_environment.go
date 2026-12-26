package aws

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type environmentState int

const (
	environmentStarting environmentState = iota
	environmentWaiting                   // for an event
	environmentBusy
	environmentClosing
)

const (
	// The user and the group of functions in Lambda.
	functionUser = "993:990"
	// functionReserve is memory beyond the function's own. The engine may have
	// to translate the instructions of another architecture, and counts /tmp.
	functionReserve = 256
	maxExtensions   = 10
	extensionsLimit = 2 << 30 // bytes
)

// functionEnvironment is one execution environment. It consists of two
// containers. The agent holds the network and the process namespace and
// connects them to the simulator. The function's own container joins both, so
// that it ends with the agent, even if the simulator is killed.
type functionEnvironment struct {
	owner    *FunctionContainers
	function hostedFunction
	caller   roleCaller
	event    imageInvocation // the one that started it
	name     string
	runtime  *functionRuntime
	log      functionLog
	created  time.Time
	started  chan struct{} // closed after start, whatever its result
	closing  atomic.Bool

	agent     *buildAgent
	server    *http.Server
	services  *http.Server // by their names in AWS
	release   func()       // the credentials of the function
	processes []chan struct{}

	// The owner's lock guards these.
	state   environmentState
	waiters int
	used    time.Time
	fault   *functionFault // why it did not start
	digest  string
}

func randomID() string {
	var id [16]byte
	_, _ = rand.Read(id[:]) // never fails
	return hex.EncodeToString(id[:])
}

func newFunctionEnvironment(owner *FunctionContainers, f hostedFunction, caller roleCaller, in imageInvocation) *functionEnvironment {
	return &functionEnvironment{owner: owner, function: f, caller: caller, event: in, name: "tenkacloud-function-" + randomID(), runtime: newFunctionRuntime(f),
		created: time.Now(), started: make(chan struct{})}
}

func (e *functionEnvironment) code() string { return e.name + "-code" }

// start returns when the function asks for its first event.
func (e *functionEnvironment) start(ctx context.Context) *functionFault {
	c := e.owner
	image, err := c.image(ctx, e.function)
	if err != nil {
		return containerFault("%v", err)
	}
	c.mu.Lock()
	e.digest = image.digest
	c.mu.Unlock()
	agent := c.agent
	if c.later != nil {
		if agent, err = c.later.wait(ctx); err != nil {
			return containerFault("%v", err)
		}
	}
	command, handler, err := commandLine(e.function, image)
	if err != nil {
		return &functionFault{Type: "Runtime.InvalidEntrypoint", Message: err.Error(), request: true}
	}
	e.runtime.handler = handler
	as := signer{e.event.Credentials.Key, e.event.Credentials.Secret, e.event.Credentials.Token}
	session := e.caller.id + ":" + e.caller.session
	if user, err := c.routes.emulator.identity(ctx, e.function.region, as); err != nil || user != session {
		return containerFault("the credentials do not belong to the function")
	}
	e.release = c.routes.roles.lend(as, session, time.Now().Add(environmentAge+time.Hour))
	server, runtime := pipeServer(e.runtime, nil)
	e.server = server
	hosts := serviceHosts(e.function.region, e.function.account)
	authority, secure, err := serviceCertificate(hosts)
	if err != nil {
		return containerFault("%v", err)
	}
	services, named := pipeServer(c.routes.named(hosts), secure)
	e.services = services
	args := []string{"run", "--interactive", "--rm", "--pull=never", "--name", e.name, "--network", c.network, "--user", "0", "--read-only", "--cap-drop", "ALL",
		"--cap-add", "NET_BIND_SERVICE", "--security-opt", "no-new-privileges"} // for the port of HTTPS
	for _, name := range slices.Sorted(maps.Keys(hosts)) {
		args = append(args, "--add-host", name+":127.0.0.1")
	}
	args = append(args, "--volume", "/codebuild")
	if c.network != "none" && c.routes.entra.path != "" {
		// The container has no way to the local Entra. Without one, a request with
		// synthetic credentials must not reach the real one.
		for _, name := range entraHosts {
			args = append(args, "--add-host", name+":127.0.0.1")
		}
	}
	args = append(args, "--entrypoint", "node", agent, "-e", buildAgentSource)
	if e.agent, err = startAgent(exec.Command(c.engine, args...), io.Discard, []agentTarget{dialer(c.address), runtime, named}); err != nil {
		return containerFault("%v", err)
	}
	ports, err := e.agent.configure(ctx, []int{c.port, c.runtimePort, c.servicesPort}, c.ca+authority, nil)
	if err != nil {
		reason := e.agent.errors.String()
		if reason == "" {
			reason = "it does not answer"
		}
		return containerFault("the agent of the container does not start: %s", reason)
	}
	if err := e.create(ctx, image, command, e.environment(ports[0], ports[1])); err != nil {
		c.forget(image.digest) // Somebody may have removed the copy.
		return containerFault("the container does not start: %v", err)
	}
	extensions, err := e.extensions(ctx)
	if err != nil {
		return containerFault("%v", err)
	}
	e.runtime.expect(len(extensions))
	main := e.watch(exitFault, "start", "--attach", e.code())
	if len(extensions) != 0 && e.running(ctx) {
		command := append([]string{"exec", e.code()}, e.interpreter(ctx, image.architecture)...)
		for _, name := range extensions {
			e.watch(func(err error) *functionFault {
				select {
				case <-main: // The end of the runtime ends its extensions, and is the reason.
				case <-time.After(time.Second):
				}
				_, _ = fmt.Fprintf(&e.log, "TenkaCloud Simulator: the extension %s ended\n", name)
				return &functionFault{Type: "Extension.Crash", Message: exitStatus(err), request: true}
			}, append(command, "/opt/extensions/"+name)...)
		}
	}
	fault, ready := e.runtime.ready(ctx)
	if fault == nil && !ready {
		fault = containerFault("the container image did not ask for an event in time. It needs a client of the Lambda Runtime API")
	}
	if fault != nil {
		time.Sleep(grace)
	}
	return fault
}

// commandLine is what the container runs. An override replaces only its part.
// The handler is the first word of the command.
func commandLine(f hostedFunction, image *functionImage) (line []string, handler string, err error) {
	entrypoint, command := image.entrypoint, image.command
	if f.config.EntryPoint != nil {
		entrypoint = f.config.EntryPoint
	}
	if f.config.Command != nil {
		command = f.config.Command
	}
	line = slices.Concat(entrypoint, command)
	if len(line) == 0 || line[0] == "" {
		return nil, "", errors.New("the container image has neither an ENTRYPOINT nor a CMD")
	}
	if len(command) != 0 {
		handler = command[0]
	}
	return line, handler, nil
}

// environment returns the variables of the function. Lambda reserves the names
// of the last group, and the function may choose the rest.
func (e *functionEnvironment) environment(endpoint, runtime int) map[string]string {
	f, own := e.function, e.event.Credentials
	env := map[string]string{
		"TZ": ":UTC", "AWS_ENDPOINT_URL": "https://127.0.0.1:" + strconv.Itoa(endpoint), "AWS_EC2_METADATA_DISABLED": "true",
		// The simulator reads whole requests, without checksum trailers.
		"AWS_REQUEST_CHECKSUM_CALCULATION": "when_required", "AWS_RESPONSE_CHECKSUM_VALIDATION": "when_required",
	}
	for _, name := range []string{"AWS_CA_BUNDLE", "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "GIT_SSL_CAINFO"} {
		env[name] = agentCABundle
	}
	maps.Copy(env, f.variables)
	maps.Copy(env, map[string]string{
		"AWS_REGION": f.region, "AWS_DEFAULT_REGION": f.region, "AWS_ACCESS_KEY_ID": own.Key, "AWS_SECRET_ACCESS_KEY": own.Secret, "AWS_SESSION_TOKEN": own.Token,
		"AWS_LAMBDA_RUNTIME_API": "127.0.0.1:" + strconv.Itoa(runtime), "AWS_LAMBDA_INITIALIZATION_TYPE": "on-demand",
		"AWS_LAMBDA_FUNCTION_NAME": f.name, "AWS_LAMBDA_FUNCTION_VERSION": f.version, "AWS_LAMBDA_FUNCTION_MEMORY_SIZE": strconv.Itoa(f.memory),
		"AWS_LAMBDA_LOG_GROUP_NAME": e.event.Group, "AWS_LAMBDA_LOG_STREAM_NAME": e.event.Stream, "LAMBDA_TASK_ROOT": "/var/task", "LAMBDA_RUNTIME_DIR": "/var/runtime",
	})
	return env
}

var variableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// engineVariables writes the variables as a file for the engine. A command line
// would show the values to every user of this machine, and the environment of
// the engine's client would let a function change how that client works.
func engineVariables(variables map[string]string) ([]byte, error) {
	var file []byte
	for _, name := range slices.Sorted(maps.Keys(variables)) {
		value := variables[name]
		if !variableName.MatchString(name) {
			return nil, errors.New("the function has a variable with an invalid name")
		}
		if strings.ContainsAny(value, "\r\n") {
			return nil, fmt.Errorf("the variable %s has more than one line, which the container engine cannot take", name)
		}
		file = append(file, name+"="+value+"\n"...)
	}
	return file, nil
}

func (e *functionEnvironment) create(ctx context.Context, image *functionImage, command []string, variables map[string]string) error {
	content, err := engineVariables(variables)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp("", "tenkacloud-function-") // readable only for this user
	if err != nil {
		return errors.New("cannot pass the variables of the function")
	}
	defer os.Remove(file.Name())
	_, err = file.Write(content)
	if errors.Join(err, file.Close()) != nil {
		return errors.New("cannot pass the variables of the function")
	}
	memory := strconv.Itoa(e.function.memory+functionReserve) + "m"
	args := []string{"create", "--rm", "--pull=never", "--name", e.code(), "--platform", "linux/" + image.architecture,
		"--network", "container:" + e.name, "--pid", "container:" + e.name, "--volumes-from", e.name + ":ro",
		"--read-only", "--tmpfs", "/tmp:rw,exec,mode=1777,size=" + strconv.Itoa(e.function.storage) + "m", "--user", functionUser,
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--pids-limit", "1024", "--memory", memory, "--memory-swap", memory,
		"--no-healthcheck", "--log-driver", "none", "--env-file", file.Name()}
	if directory := e.function.config.WorkingDirectory; directory != "" {
		args = append(args, "--workdir="+directory)
	}
	args = append(append(args, "--entrypoint="+command[0], image.name()), command[1:]...)
	_, err = e.owner.command(ctx, args...)
	return err
}

// extensions lists the external extensions of the image.
func (e *functionEnvironment) extensions(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	process := exec.CommandContext(ctx, e.owner.engine, "cp", e.code()+":/opt/extensions", "-")
	archive, err := process.StdoutPipe()
	if err == nil {
		err = process.Start()
	}
	if err != nil {
		return nil, errors.New("the container engine does not start")
	}
	defer func() {
		cancel()
		_ = process.Wait()
	}()
	var names []string
	// The image chooses the size of the files. Only their names stay in memory.
	limited := &io.LimitedReader{R: archive, N: extensionsLimit}
	for reader := tar.NewReader(limited); ; {
		entry, err := reader.Next()
		if err == io.EOF && limited.N > 0 {
			break // Also for an image without such a directory.
		}
		if err != nil {
			return nil, errors.New("the container engine cannot read the extensions of the image")
		}
		directory, name := path.Split(path.Clean(entry.Name))
		if directory == "extensions/" && entry.Typeflag != tar.TypeDir && (entry.Mode&0o111 != 0 || entry.Typeflag == tar.TypeSymlink) {
			if names = append(names, name); len(names) > maxExtensions {
				return nil, fmt.Errorf("the image has more than %d extensions", maxExtensions)
			}
		}
	}
	return names, nil
}

// interpreter returns the emulator that runs an extension of another
// architecture, if the agent's image has one. Without it, the emulator of the
// engine runs the extension, as it runs the image. That one may be too old for
// an extension that is compiled for the processors of Lambda.
func (e *functionEnvironment) interpreter(ctx context.Context, architecture string) []string {
	name := map[string]string{"amd64": "qemu-x86_64", "arm64": "qemu-aarch64"}[architecture]
	if architecture == e.owner.architecture || name == "" {
		return nil
	}
	const script = `for file in "$TOOL-static" "$TOOL"; do
  [ -x "$file" ] && exec cp "$file" "${0%/output/*}/qemu"
done
exit 1
`
	if code, err := e.agent.run(ctx, agentCommand{"/bin/sh", script, map[string]string{"TOOL": e.owner.tools + name}}, nil); err != nil || code != 0 {
		return nil
	}
	return []string{"/codebuild/qemu"}
}

// watch runs a process of the engine that lasts as long as the environment. The
// channel closes once the runtime knows about its end.
func (e *functionEnvironment) watch(ended func(error) *functionFault, args ...string) <-chan struct{} {
	process := exec.Command(e.owner.engine, args...)
	process.Stdout, process.Stderr = &e.log, &e.log
	process.WaitDelay = time.Second
	done := make(chan struct{})
	if err := process.Start(); err != nil {
		e.runtime.fail(*containerFault("the container engine does not start"))
		close(done)
		return done
	}
	e.processes = append(e.processes, done)
	go func() {
		defer close(done)
		err := process.Wait()
		if !e.closing.Load() {
			e.runtime.fail(*ended(err))
		}
	}()
	return done
}

// running waits until the engine has started the function's container.
func (e *functionEnvironment) running(ctx context.Context) bool {
	for ctx.Err() == nil && !e.runtime.failed() {
		if state, err := e.owner.command(ctx, "inspect", "--format", "{{.State.Running}}", e.code()); err == nil && strings.TrimSpace(state) == "true" {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// exitFault says how the main process ended, in the words of Lambda.
func exitFault(err error) *functionFault {
	fault := &functionFault{Type: "Runtime.ExitError", Message: "Runtime exited without providing a reason", request: true}
	if err != nil {
		fault.Message = "Runtime exited with error: " + exitStatus(err)
	}
	return fault
}

func exitStatus(err error) string {
	var exit *exec.ExitError
	switch {
	case err == nil:
		return "exit status 0"
	case !errors.As(err, &exit):
		return "the container engine lost the process"
	case exit.ExitCode() == 137: // 128 + SIGKILL, which is also what a lack of memory causes
		return "signal: killed"
	}
	return "exit status " + strconv.Itoa(exit.ExitCode())
}

// close removes both containers.
func (e *functionEnvironment) close() {
	e.closing.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), buildEngineWait)
	defer cancel()
	if e.agent != nil {
		_, _ = e.owner.command(ctx, "rm", "--force", "--volumes", e.code(), e.name)
		e.agent.close()
		for _, done := range append(slices.Clone(e.processes), e.agent.done) {
			select {
			case <-done:
			case <-ctx.Done():
			}
		}
	}
	for _, server := range []*http.Server{e.server, e.services} {
		if server != nil {
			_ = server.Close()
		}
	}
	if e.release != nil {
		e.release()
	}
}
