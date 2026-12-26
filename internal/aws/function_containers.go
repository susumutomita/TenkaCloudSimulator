package aws

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	environmentsPerFunction = 2
	environmentsInAll       = 8
	environmentIdle         = 10 * time.Minute
	environmentAge          = time.Hour
	environmentStart        = 5 * time.Minute  // with the copy of a large image
	imageUnused             = time.Hour        // how long the engine keeps an image that no function runs
	imageAnswerTime         = 38 * time.Second // With the way there and back, this fills eight polls of the stand-in. It has 256 calls for 15 minutes.
	// imageMargin is what an answer needs to reach the function before Lambda
	// ends it.
	imageMargin = 700 * time.Millisecond
	// imageEventTime is the longest timeout of a function in Lambda.
	imageEventTime    = 15 * time.Minute
	eventsPerFunction = 64 // at once
	eventsInAll       = 256
	standInLimit      = 1 << 20
)

// FunctionOptions is the operator's choice to run Lambda functions with a
// container image in local containers. The zero value runs none.
type FunctionOptions struct {
	// Engine is the absolute path of a Docker-compatible command.
	Engine string
	// AgentImage is a local image with node. It connects a function's container
	// to the simulator.
	AgentImage string
	// Build prepares an image if AgentImage is empty. It can be nil.
	Build ImageBuilder
	// Later lets the simulator start before Build has ended.
	Later bool
	// Network is the container network, none unless the operator names one.
	Network string
}

// FunctionContainers runs the images of functions whose stand-ins are in the
// AWS Emulator. The emulator keeps the functions, their permissions and their
// invocations. A stand-in passes its event on and returns the answer.
type FunctionContainers struct {
	engine, network, agent string
	later                  *laterImage // instead of agent, if it is not nil
	architecture           string      // of the engine
	routes                 *ServiceRoutes
	runtimePort            int
	servicesPort           int    // of the services by their names in AWS
	tools                  string // where the agent's image has its programs
	address, ca            string // the simulator's own endpoint, set by Attach
	port                   int

	ctx     context.Context
	stop    context.CancelFunc
	workers sync.WaitGroup
	// copying keeps the copy and the removal of one image apart.
	copying sync.Mutex

	mu           sync.Mutex
	change       chan struct{} // closed when an environment changes its state
	environments []*functionEnvironment
	calls        map[string]*imageCall
	slots        chan struct{}            // for the requests of stand-ins
	standIns     map[string]standIn       // by the ARN of the function
	resolved     map[string]resolvedImage // likewise
	copies       map[string]*imageCopy    // by digest
}

// standIn is what the code of a function says.
type standIn struct {
	key, image string
	config     provision.ImageConfig
}

type resolvedImage struct {
	key   string
	image *functionImage
}

type imageCopy struct {
	name string
	done chan struct{}
	err  error
	used time.Time
}

// hostedFunction is what the AWS Emulator knows about a function.
type hostedFunction struct {
	region, account, name, version, arn, role string
	architecture, image                       string
	config                                    provision.ImageConfig
	memory, storage                           int // MiB
	timeout                                   time.Duration
	variables                                 map[string]string
	key                                       string // changes with every update
	read                                      time.Time
}

// HasFunctionImages reports whether an engine can get the images of functions.
func (r *ServiceRoutes) HasFunctionImages() bool {
	return r != nil && r.external["ecr"] && r.roles != nil
}

// NewFunctionContainers checks the options. It returns nil when no engine is
// named.
func NewFunctionContainers(options FunctionOptions, routes *ServiceRoutes) (*FunctionContainers, error) {
	if options.Engine == "" {
		if options.AgentImage != "" || options.Network != "" {
			return nil, errors.New("--aws-lambda-agent-image and --aws-lambda-network require --aws-lambda-engine")
		}
		return nil, nil
	}
	if !containerEngine(options.Engine) {
		return nil, errors.New("--aws-lambda-engine must be the absolute path of a Docker-compatible command")
	}
	if !routes.HasFunctionImages() || !routes.provisioner.provisions("AWS::Lambda::Function") {
		return nil, errors.New("--aws-lambda-engine requires a policy that lets tenka provision AWS::Lambda::Function, and Amazon ECR and role sessions in the same AWS Emulator")
	}
	var later *laterImage
	if options.AgentImage == "" && options.Build != nil && options.Later {
		later = prepareLater(options.Engine, agentImageTarget, options.Build)
	} else if options.AgentImage == "" && options.Build != nil {
		var err error
		if options.AgentImage, err = options.Build(options.Engine, agentImageTarget); err != nil {
			return nil, err
		}
	}
	if later == nil && options.AgentImage == "" || strings.HasPrefix(options.AgentImage, "-") {
		return nil, errors.New("--aws-lambda-engine requires --aws-lambda-agent-image, a local image with node, or --aws-support-dir to build one")
	}
	c := &FunctionContainers{engine: options.Engine, later: later, network: "none", routes: routes, runtimePort: 9001, servicesPort: 443, tools: "/usr/bin/", change: make(chan struct{}),
		calls: map[string]*imageCall{}, slots: make(chan struct{}, 2*eventsInAll), standIns: map[string]standIn{}, resolved: map[string]resolvedImage{}, copies: map[string]*imageCopy{}}
	if options.Network != "" {
		if !containerNetwork(options.Network) {
			return nil, errors.New("--aws-lambda-network must name a network of the container engine other than host")
		}
		c.network = options.Network
	}
	var err error
	if later == nil {
		if c.agent, err = localImage(options.Engine, options.AgentImage); err != nil {
			return nil, err
		}
	}
	c.ctx, c.stop = context.WithCancel(context.Background())
	ctx, cancel := context.WithTimeout(c.ctx, buildEngineWait)
	defer cancel()
	architecture, err := c.command(ctx, "version", "--format", "{{.Server.Arch}}")
	if err != nil {
		return nil, fmt.Errorf("the container engine is not available: %w", err)
	}
	c.architecture = strings.TrimSpace(architecture)
	routes.provisioner.images = c
	return c, nil
}

// Attach names the endpoint that the containers use, as for builds.
func (c *FunctionContainers) Attach(address string, ca []byte) error {
	if c == nil {
		return nil
	}
	port, _, err := ownEndpoint(address, ca)
	if err != nil {
		return err
	}
	c.address, c.port, c.ca = address, port, string(ca)
	c.workers.Go(c.tidy)
	return nil
}

// Close ends every container and removes the copies of the images.
func (c *FunctionContainers) Close() {
	if c == nil {
		return
	}
	c.stop()
	c.mu.Lock()
	for _, e := range slices.Clone(c.environments) {
		c.retire(e)
	}
	c.mu.Unlock()
	c.workers.Wait()
	for _, one := range c.copies {
		c.remove(one)
	}
}

// changed wakes everyone who waits for an environment. The caller holds mu.
func (c *FunctionContainers) changed() {
	close(c.change)
	c.change = make(chan struct{})
}

// command runs the engine and returns its output or its own error message.
func (c *FunctionContainers) command(ctx context.Context, args ...string) (string, error) {
	process := exec.CommandContext(ctx, c.engine, args...)
	var reason tailWriter
	process.Stderr = &reason
	out, err := process.Output()
	if err != nil {
		if text := reason.String(); text != "" {
			err = errors.New(text)
		}
		return "", err
	}
	return string(out), nil
}

// imageInvocation is what a stand-in sends for one event.
type imageInvocation struct {
	functionEvent
	Group       string `json:"group"`
	Stream      string `json:"stream"`
	Credentials struct {
		Key    string `json:"key"`
		Secret string `json:"secret"`
		Token  string `json:"token"`
	} `json:"credentials"`
}

type imageAnswer struct {
	Running bool            `json:"running,omitempty"` // ask again with /wait
	Expired bool            `json:"expired,omitempty"`
	Log     string          `json:"log,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Error   *functionFault  `json:"error,omitempty"`
}

// imageCall is an event from its request until its answer is taken. It counts
// for eventsInAll all the time, though several requests can wait for it.
type imageCall struct {
	done, taken chan struct{}
	answer      imageAnswer
}

func containerFault(format string, values ...any) *functionFault {
	return &functionFault{Type: "TenkaCloudSimulator.ContainerError", Message: "TenkaCloud Simulator: " + fmt.Sprintf(format, values...)}
}

// serve answers a stand-in. SQS has named the caller, so a function reaches
// only its own image and its own events. An event may take 15 minutes, which is
// longer than one request may wait: ctx says how long.
func (c *FunctionContainers) serve(ctx context.Context, region string, caller roleCaller, request functionRequest, path string) functionReply {
	var in imageInvocation
	if request.Method != http.MethodPost || path != "/invoke" && path != "/wait" || json.Unmarshal(request.Body, &in) != nil || in.ID == "" {
		return refusedReply("failed", "invalid request for a container image")
	}
	function := strings.Join([]string{region, caller.id, caller.session, ""}, " ")
	key := function + in.ID
	c.mu.Lock()
	call := c.calls[key]
	if call == nil && path == "/invoke" && c.ctx.Err() == nil {
		waiting := 0
		for other := range c.calls {
			if strings.HasPrefix(other, function) {
				waiting++
			}
		}
		if waiting >= eventsPerFunction {
			c.mu.Unlock()
			return refusedReply("failed", "%d events of this container image wait already", waiting)
		}
		if inAll := len(c.calls); inAll >= eventsInAll {
			c.mu.Unlock()
			return refusedReply("failed", "%d events of container images wait already", inAll)
		}
		call = &imageCall{done: make(chan struct{}), taken: make(chan struct{})}
		c.calls[key] = call
		c.workers.Go(func() {
			c.run(call, region, caller, in)
			select {
			case <-c.ctx.Done():
			case <-call.taken:
			case <-time.After(time.Minute): // for a request that got no answer
			}
			c.dismiss(key, call)
		})
	}
	c.mu.Unlock()
	if call == nil {
		return refusedReply("failed", "unknown event of a container image")
	}
	answer := imageAnswer{Running: true}
	select {
	case <-call.done:
	case <-ctx.Done():
	}
	select {
	case <-call.done:
		answer = call.answer
		c.dismiss(key, call)
	default:
	}
	data, err := json.Marshal(answer)
	if err != nil {
		return refusedReply("failed", "cannot write the answer of a container image")
	}
	return functionReply{Status: http.StatusOK, Reason: "OK", Headers: [][2]string{{"content-type", "application/json"}}, Body: data}
}

// dismiss makes room for another event.
func (c *FunctionContainers) dismiss(key string, call *imageCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.calls[key] == call {
		delete(c.calls, key)
		close(call.taken)
	}
}

// run handles one event.
func (c *FunctionContainers) run(call *imageCall, region string, caller roleCaller, in imageInvocation) {
	defer close(call.done)
	begun := time.Now()
	limit := func(longest time.Duration) (context.Context, context.CancelFunc) {
		// The image has the credentials of the stand-in, and could state any time.
		if latest := begun.Add(longest).UnixMilli(); in.Deadline > latest {
			in.Deadline = latest
		}
		return context.WithDeadline(c.ctx, time.UnixMilli(in.Deadline).Add(-imageMargin))
	}
	ctx, cancel := limit(imageEventTime)
	defer cancel()
	function, err := c.lookup(ctx, region, caller)
	if err != nil {
		call.answer.Error = containerFault("%v", err).of(in.ID)
		return
	}
	ctx, cancel = limit(function.timeout)
	defer cancel()
	e, failed := c.take(ctx, function, caller, in)
	if failed != nil {
		call.answer = imageAnswer{Error: failed.fault.of(in.ID), Log: failed.log.take()}
		return
	}
	if c.ctx.Err() != nil {
		call.answer.Error = containerFault("the simulator stops").of(in.ID)
		return
	}
	if e == nil {
		call.answer = imageAnswer{Expired: true, Log: "TenkaCloud Simulator: the container was not ready before the timeout of the function. It keeps starting for the next event.\n"}
		return
	}
	event := in.functionEvent
	finished := e.runtime.invoke(ctx, &event)
	if finished {
		time.Sleep(grace)
	}
	call.answer.Log = e.log.take()
	switch {
	case !finished && c.ctx.Err() != nil:
		call.answer.Error = containerFault("the simulator stops").of(in.ID)
	case !finished:
		call.answer.Expired = true
	case event.fault != nil:
		call.answer.Error = event.fault.of(in.ID)
	case len(event.payload) != 0 && !json.Valid(event.payload):
		call.answer.Error = containerFault("the container image did not answer with JSON").of(in.ID)
	default:
		call.answer.Payload = event.payload
	}
	c.workers.Go(func() { c.reuse(e, finished, time.UnixMilli(in.Deadline)) })
}

// reuse offers an environment to the next event once its runtime and all of its
// extensions ask for one. The answer does not wait for that. As in Lambda, the
// timeout of the function includes the work of the extensions.
func (c *FunctionContainers) reuse(e *functionEnvironment, finished bool, deadline time.Time) {
	if finished {
		ctx, cancel := context.WithDeadline(c.ctx, deadline)
		defer cancel()
		_, finished = e.runtime.ready(ctx)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.state != environmentBusy {
		return // Close was faster.
	}
	// Lambda, too, starts again after a timeout.
	if e.state, e.used = environmentWaiting, time.Now(); !finished {
		c.retire(e)
	}
	c.changed()
}

// lookup reads the function of a session from the AWS Emulator. The name of a
// session is free, so the function must also have the role of the session.
func (c *FunctionContainers) lookup(ctx context.Context, region string, caller roleCaller) (hostedFunction, error) {
	none, begun := hostedFunction{}, time.Now()
	data, status, err := c.routes.emulator.rest(ctx, region, "lambda", http.MethodGet, "/2015-03-31/functions/"+url.PathEscape(caller.session), nil, nil)
	if err != nil {
		return none, err
	}
	var out struct {
		Configuration struct {
			FunctionName, FunctionArn, Role, Version string
			RevisionId, CodeSha256                   string
			MemorySize, Timeout                      int
			Architectures                            []string
			EphemeralStorage                         struct{ Size int }
			Environment                              struct{ Variables map[string]string }
		}
		Code struct{ Location string }
	}
	if status != http.StatusOK || json.Unmarshal(data, &out) != nil {
		return none, errors.New("the AWS Emulator does not describe the function " + caller.session)
	}
	f := out.Configuration
	if f.Role != caller.role || len(f.Architectures) != 1 || f.MemorySize <= 0 || f.Timeout <= 0 {
		return none, errors.New("the function " + caller.session + " is not the stand-in of a container image")
	}
	key := strings.Join([]string{f.FunctionArn, f.RevisionId, f.CodeSha256}, " ")
	c.mu.Lock()
	code := c.standIns[f.FunctionArn]
	c.mu.Unlock()
	if code.key != key {
		if code, err = c.routes.emulator.standIn(ctx, out.Code.Location, f.CodeSha256); err != nil {
			return none, fmt.Errorf("the function %s %w", caller.session, err)
		}
		code.key = key
		c.mu.Lock()
		c.standIns[f.FunctionArn] = code
		c.mu.Unlock()
	}
	return hostedFunction{region: region, account: caller.account, name: f.FunctionName, version: f.Version, arn: f.FunctionArn, role: f.Role, architecture: f.Architectures[0],
		image: code.image, config: code.config, memory: f.MemorySize, storage: max(512, f.EphemeralStorage.Size), timeout: time.Duration(f.Timeout) * time.Second, variables: f.Environment.Variables, key: key, read: begun}, nil
}

// standIn reads the image from the code of a function. location is a signed
// address in the emulator.
func (e *localEmulator) standIn(ctx context.Context, location, digest string) (standIn, error) {
	unreadable := errors.New("has code that the simulator cannot read")
	target, err := url.Parse(location)
	if err != nil || target.Scheme != "https" || target.Host != e.host || target.User != nil {
		return standIn{}, unreadable
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return standIn{}, unreadable
	}
	response, err := e.transport.RoundTrip(request)
	data, status, err := readEmulatorObject(response, err, standInLimit)
	if err != nil || status != http.StatusOK {
		return standIn{}, unreadable
	}
	if sum := sha256.Sum256(data); base64.StdEncoding.EncodeToString(sum[:]) != digest {
		return standIn{}, errors.New("changed while the simulator read it")
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return standIn{}, unreadable
	}
	var code []byte
	if file, err := archive.Open("index.js"); err == nil {
		code, _ = io.ReadAll(io.LimitReader(file, standInLimit))
		_ = file.Close()
	}
	image, config, ok := provision.ParseStandIn(string(code))
	if !ok {
		return standIn{}, errors.New("is not the stand-in of a container image")
	}
	return standIn{image: image, config: config}, nil
}

// take returns an environment for one event. It returns the environment that
// could not start, or neither one if the time is over.
func (c *FunctionContainers) take(ctx context.Context, f hostedFunction, caller roleCaller, in imageInvocation) (ready, failed *functionEnvironment) {
	var awaited *functionEnvironment
	c.mu.Lock()
	defer c.mu.Unlock()
	defer func() {
		if awaited != nil {
			awaited.waiters--
			c.changed() // Others may use it now.
		}
	}()
	for ctx.Err() == nil {
		if awaited != nil && awaited.fault != nil {
			return nil, awaited
		}
		for _, e := range slices.Clone(c.environments) {
			if e.state != environmentWaiting || e.function.arn != f.arn || e.waiters != 0 && e != awaited {
				continue // It is not ready, or another event waits for it.
			}
			// An event from before an update can use the new version.
			outdated := e.function.key != f.key && !e.function.read.After(f.read)
			if outdated || time.Since(e.created) > environmentAge || e.runtime.failed() {
				c.retire(e)
				continue
			}
			e.state = environmentBusy
			return e, nil
		}
		if awaited != nil && awaited.state != environmentStarting {
			awaited.waiters-- // It ended before this event had it.
			awaited = nil
		}
		if awaited == nil {
			if awaited = c.starting(f); awaited == nil && c.room(f) {
				awaited = c.add(f, caller, in)
			}
			if awaited != nil {
				awaited.waiters++
			}
		}
		change := c.change
		c.mu.Unlock()
		select {
		case <-change:
		case <-ctx.Done():
		}
		c.mu.Lock()
	}
	return nil, nil
}

// starting finds an environment whose event ran out of time.
func (c *FunctionContainers) starting(f hostedFunction) *functionEnvironment {
	for _, e := range c.environments {
		if e.state == environmentStarting && e.function.key == f.key && e.waiters == 0 {
			return e
		}
	}
	return nil
}

// room reports whether one more environment may start. It ends the one that
// was idle for the longest time if there are too many, but not one that an event
// waits for. One that is ending already makes the room.
func (c *FunctionContainers) room(f hostedFunction) bool {
	own, ending := 0, false
	var oldest *functionEnvironment
	for _, e := range c.environments {
		if e.function.arn == f.arn {
			own++
		}
		ending = ending || e.state == environmentClosing
		if e.state == environmentWaiting && e.waiters == 0 && (oldest == nil || e.used.Before(oldest.used)) {
			oldest = e
		}
	}
	if own >= environmentsPerFunction {
		return false
	}
	if len(c.environments) < environmentsInAll {
		return true
	}
	if oldest != nil && !ending {
		c.retire(oldest)
	}
	return false
}

func (c *FunctionContainers) add(f hostedFunction, caller roleCaller, in imageInvocation) *functionEnvironment {
	e := newFunctionEnvironment(c, f, caller, in)
	c.environments = append(c.environments, e)
	c.workers.Go(func() {
		ctx, cancel := context.WithTimeout(c.ctx, environmentStart)
		defer cancel()
		fault := e.start(ctx)
		c.mu.Lock()
		defer c.mu.Unlock()
		if e.fault = fault; e.state == environmentStarting {
			if e.state, e.used = environmentWaiting, time.Now(); fault != nil {
				c.retire(e)
			}
		}
		close(e.started)
		c.changed()
	})
	return e
}

// retire ends an environment. The caller holds mu.
func (c *FunctionContainers) retire(e *functionEnvironment) {
	if e.state == environmentClosing {
		return
	}
	e.state = environmentClosing
	c.workers.Go(func() {
		<-e.started
		e.close()
		c.mu.Lock()
		defer c.mu.Unlock()
		c.environments = slices.DeleteFunc(c.environments, func(one *functionEnvironment) bool { return one == e })
		c.changed()
	})
}

// tidy ends what nobody used for some time.
func (c *FunctionContainers) tidy() {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case now := <-tick.C:
			c.sweep(now)
		}
	}
}

func (c *FunctionContainers) sweep(now time.Time) {
	c.mu.Lock()
	var unused []*imageCopy
	for _, e := range slices.Clone(c.environments) {
		if e.state == environmentWaiting && (now.Sub(e.used) > environmentIdle || now.Sub(e.created) > environmentAge || e.runtime.failed()) {
			c.retire(e)
		}
		if one := c.copies[e.digest]; one != nil {
			one.used = now
		}
	}
	for digest, one := range c.copies {
		if now.Sub(one.used) > imageUnused {
			delete(c.copies, digest)
			unused = append(unused, one)
		}
	}
	c.mu.Unlock()
	for _, one := range unused {
		c.remove(one)
	}
}

// image returns the image of a function once the engine has a copy. The stand-in
// names the image by a digest. If it cannot, a tag is looked up once for each
// update of the function.
func (c *FunctionContainers) image(ctx context.Context, f hostedFunction) (*functionImage, error) {
	c.mu.Lock()
	known := c.resolved[f.arn]
	c.mu.Unlock()
	image := known.image
	if known.key != f.key {
		var err error
		if image, err = c.routes.emulator.findImage(ctx, f.image, f.account, f.architecture); err != nil {
			return nil, fmt.Errorf("cannot use the container image %s: %w", f.image, err)
		}
		c.mu.Lock()
		c.resolved[f.arn] = resolvedImage{f.key, image}
		c.mu.Unlock()
	}
	one := c.copy(image)
	select {
	case <-one.done:
		if one.err != nil {
			return nil, fmt.Errorf("cannot copy the container image %s: %w", f.image, one.err)
		}
		return image, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("the copy of the container image %s takes too long", f.image)
	}
}

// copy starts to copy an image to the engine, or joins a copy that runs.
func (c *FunctionContainers) copy(image *functionImage) *imageCopy {
	c.mu.Lock()
	defer c.mu.Unlock()
	one := c.copies[image.digest]
	if one != nil {
		one.used = time.Now()
		return one
	}
	one = &imageCopy{name: image.name(), done: make(chan struct{}), used: time.Now()}
	if c.ctx.Err() != nil {
		one.err = errors.New("the simulator stops")
		close(one.done)
		return one
	}
	c.copies[image.digest] = one
	c.workers.Go(func() {
		c.copying.Lock()
		defer c.copying.Unlock()
		defer close(one.done)
		if _, err := c.command(c.ctx, "image", "inspect", "--format", "{{.Id}}", one.name); err == nil {
			return // from an earlier process
		}
		if one.err = image.load(c.ctx, c.engine); one.err != nil {
			c.forget(image.digest)
		}
	})
	return one
}

// forget makes the next event copy the image again.
func (c *FunctionContainers) forget(digest string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.copies, digest)
}

// remove deletes a copy. The engine refuses while another simulator uses it.
func (c *FunctionContainers) remove(one *imageCopy) {
	c.copying.Lock()
	defer c.copying.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), buildEngineWait)
	defer cancel()
	_, _ = c.command(ctx, "image", "rm", one.name)
}

// identity asks the issuer whose credentials these are.
func (e *localEmulator) identity(ctx context.Context, region string, as signer) (string, error) {
	form := url.Values{"Action": {"GetCallerIdentity"}, "Version": {routeVersions["sts"]}}
	data, status, err := readEmulator(e.signedWith(ctx, as, region, "sts", http.MethodPost, "/", nil, http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}, []byte(form.Encode())))
	var out struct {
		User string `xml:"GetCallerIdentityResult>UserId"`
	}
	if err != nil || status != http.StatusOK || xml.Unmarshal(data, &out) != nil {
		return "", errors.New("the AWS Emulator does not accept the credentials of the function")
	}
	return out.User, nil
}

// imageFunctions finds the functions of a template with a container image, and
// the images that they have in the present one. The emulator takes the value
// that a parameter has now, if an update does not state another one.
func (s *stackProvisioner) imageFunctions(ctx context.Context, region, account, stack string, template *provision.Template, present []byte, input stackInput) ([]provision.ImageFunction, error) {
	if present == nil {
		return template.ImageFunctions(s.types, template.Values(input.given, input.kept).In(account))
	}
	values, unknown, err := s.parameters(ctx, region, stack)
	if err != nil {
		return nil, err
	}
	maps.Copy(values, input.given)
	unknown = slices.DeleteFunc(append(unknown, input.kept...), func(name string) bool { _, known := values[name]; return known })
	functions, err := template.ImageFunctions(s.types, template.Values(values, unknown).In(account))
	if old, unread := provision.Parse(present, region); unread == nil {
		for i := range functions {
			functions[i].Keep(old)
		}
	}
	return functions, err
}

// prepareImages gives every function with a container image a stand-in, which
// keeps the digest of the image. The request still fails early if an image is
// missing, as it does in AWS.
func (s *stackProvisioner) prepareImages(ctx context.Context, region, account string, functions []provision.ImageFunction) (bool, error) {
	changed := false
	for _, f := range functions {
		if f.URI != "" && f.Architecture != "" {
			name := f.URI
			if f.Pin.Name == name {
				name = f.Pin.Image
			}
			image, err := s.emulator.findImage(ctx, name, account, f.Architecture)
			if err != nil && name != f.URI {
				// The registry lost it, or the function has another architecture now.
				image, err = s.emulator.findImage(ctx, f.URI, account, f.Architecture)
			}
			if err != nil && f.Certain {
				return false, fmt.Errorf("the source image %s is not usable: %w", f.URI, err)
			}
			if err == nil {
				f.Pin = provision.ImagePin{Name: f.URI, Image: image.pinned}
			}
			if f.Certain {
				s.images.copy(image)
			}
		}
		if err := s.egress.open(ctx, region); err != nil {
			return false, err
		}
		layer, err := s.supply(ctx, region, provision.EgressLayer)
		if err != nil {
			return false, err
		}
		f.StandIn(layer)
		changed = true
	}
	return changed, nil
}
