package aws

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// BuildOptions is the operator's choice to run CodeBuild builds in local
// containers. The zero value runs none.
type BuildOptions struct {
	// Engine is the absolute path of a Docker-compatible command.
	Engine string
	// Images holds <CodeBuild image name>=<local image>.
	Images []string
	// Network is the container network, none unless the operator names one.
	Network string
	// Hosts holds <host name>=https://127.0.0.1:<port>,<CA file>.
	Hosts []string
	// Build prepares an image if Images is empty. It can be nil.
	Build ImageBuilder
	// Later lets the simulator start before Build has ended.
	Later bool
	// Privileged gives the container of a project in privileged mode control
	// over the host of the engine.
	Privileged bool
}

// buildHostTarget is a local service. Without a CA it is the local Entra.
type buildHostTarget struct{ address, ca string }

// ContainerBuilds runs CodeBuild builds with a local container engine.
type ContainerBuilds struct {
	engine, network string
	images          map[string]string
	later           map[string]*laterImage // instead of an empty image
	hosts           map[string]buildHostTarget
	routes          *ServiceRoutes
	catalog         *catalog.BuildContainers
	// The simulator's own endpoint, set by Attach.
	port  int
	ca    string
	front *localEmulator
}

var (
	buildNetwork  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	buildHostName = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
	buildImageID  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

func containerEngine(path string) bool {
	info, err := os.Stat(path)
	return filepath.IsAbs(path) && err == nil && info.Mode().IsRegular()
}

// containerNetwork accepts the name of a network of the engine. The network of
// the host would expose the services of the host, and "container:" those of
// another container.
func containerNetwork(name string) bool { return buildNetwork.MatchString(name) && name != "host" }

// BuildsInContainers reports whether an engine can run the builds of the routes.
func (r *ServiceRoutes) BuildsInContainers() bool {
	return r.enabled("codebuild") && !r.external["codebuild"] && r.emulator != nil && r.roles != nil
}

// NewContainerBuilds checks the options and that every image is present. It
// returns nil when no engine is named.
func NewContainerBuilds(options BuildOptions, routes *ServiceRoutes) (*ContainerBuilds, error) {
	if options.Engine == "" {
		if len(options.Images) != 0 || len(options.Hosts) != 0 || options.Network != "" || options.Privileged {
			return nil, errors.New("--build-image, --build-network, --build-host and --build-privileged require --build-engine")
		}
		return nil, nil
	}
	if !containerEngine(options.Engine) {
		return nil, errors.New("--build-engine must be the absolute path of a Docker-compatible command")
	}
	if !routes.BuildsInContainers() {
		return nil, errors.New("--build-engine requires CodeBuild builds in tenka, and IAM, STS and role sessions in the same AWS Emulator")
	}
	b := &ContainerBuilds{engine: options.Engine, network: "none", routes: routes, images: map[string]string{}, later: map[string]*laterImage{}, hosts: map[string]buildHostTarget{}}
	if options.Network != "" {
		if !containerNetwork(options.Network) {
			return nil, errors.New("--build-network must name a network of the container engine other than host")
		}
		b.network = options.Network
	}
	for _, option := range options.Hosts {
		name, rest, _ := strings.Cut(option, "=")
		location, ca, _ := strings.Cut(rest, ",")
		target, err := url.Parse(location)
		if err != nil || !buildHostName.MatchString(name) || b.hosts[name].address != "" || !filepath.IsAbs(ca) || location != "https://"+target.Host {
			return nil, errors.New("--build-host must be <host name>=https://127.0.0.1:<port>,<absolute path of a CA file>, once for each name")
		}
		address, err := netip.ParseAddrPort(target.Host)
		if err != nil || address.Addr() != netip.AddrFrom4([4]byte{127, 0, 0, 1}) || address.Port() == 0 {
			return nil, errors.New("--build-host must lead to a service on 127.0.0.1")
		}
		b.hosts[name] = buildHostTarget{target.Host, ca}
	}
	if routes.entra.path != "" {
		for _, name := range entraHosts {
			if b.hosts[name].address == "" {
				b.hosts[name] = buildHostTarget{address: name}
			}
		}
	}
	if len(options.Images) == 0 && options.Build != nil {
		for _, name := range slices.Sorted(maps.Keys(buildImageTargets)) {
			if options.Later {
				b.later[name], b.images[name] = prepareLater(options.Engine, buildImageTargets[name], options.Build), ""
				continue
			}
			image, err := options.Build(options.Engine, buildImageTargets[name])
			if err != nil {
				return nil, err
			}
			options.Images = append(options.Images, name+"="+image)
		}
	}
	if len(options.Images) == 0 && len(b.images) == 0 {
		return nil, errors.New("--build-engine requires at least one --build-image, or --aws-support-dir to build an image")
	}
	for _, option := range options.Images {
		name, image, _ := strings.Cut(option, "=")
		if name == "" || image == "" || strings.HasPrefix(image, "-") || b.images[name] != "" {
			return nil, errors.New("--build-image must be <CodeBuild image name>=<local image>, once for each name")
		}
		id, err := localImage(b.engine, image)
		if err != nil {
			return nil, err
		}
		b.images[name] = id
	}
	b.catalog = catalog.NewBuildContainers(slices.Sorted(maps.Keys(b.images)), b.open)
	b.catalog.Privileged = options.Privileged
	return b, nil
}

// localImage pins an image that is present. Nothing is pulled, now or later.
func localImage(engine, image string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), buildEngineWait)
	defer cancel()
	command := exec.CommandContext(ctx, engine, "image", "inspect", "--format", "{{.Id}}", image)
	var reason tailWriter
	command.Stderr = &reason
	out, err := command.Output()
	id := strings.TrimSpace(string(out))
	if err != nil || !buildImageID.MatchString(id) {
		return "", fmt.Errorf("the container engine has no local image %q: %s", image, reason.String())
	}
	return id, nil
}

// image returns the local image for a CodeBuild image that the catalog has
// admitted.
func (b *ContainerBuilds) image(ctx context.Context, name string) (string, error) {
	option, _ := catalog.BuildImageOption(maps.Keys(b.images), name)
	if later := b.later[option]; later != nil {
		return later.wait(ctx)
	}
	return b.images[option], nil
}

func (b *ContainerBuilds) hostNames() []string { return slices.Sorted(maps.Keys(b.hosts)) }

// Attach names the endpoint that the containers use: the simulator's own
// HTTPS listener and the CA that certifies it.
func (b *ContainerBuilds) Attach(address string, ca []byte) error {
	if b == nil {
		return nil
	}
	port, roots, err := ownEndpoint(address, ca)
	if err != nil {
		return err
	}
	b.port, b.ca = port, string(ca)
	b.front = &localEmulator{host: address, transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DisableCompression: true, TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 10 * time.Second, MaxResponseHeaderBytes: 32 << 10}}
	return nil
}

// ownEndpoint reads the address and the CA of the simulator's HTTPS listener. In
// a container, the listener has the same port, or 20443 if the container needs it
// for something else. No function URL of the emulator has 20443 (see listenApart).
func ownEndpoint(address string, ca []byte) (port int, roots *x509.CertPool, err error) {
	listener, err := netip.ParseAddrPort(address)
	roots = x509.NewCertPool()
	if err != nil || listener.Addr() != netip.AddrFrom4([4]byte{127, 0, 0, 1}) || !roots.AppendCertsFromPEM(ca) {
		return 0, nil, errors.New("containers require the HTTPS endpoint of --aws-sdk-dir")
	}
	if port = int(listener.Port()); port == 443 || port == 9001 { // the names of AWS and the Runtime API
		port = 20443
	}
	return port, roots, nil
}

// dialer opens connections to one address of this machine.
func dialer(address string) agentTarget {
	return func(ctx context.Context) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "tcp", address)
	}
}

// Configure makes the catalog run every build in a container.
func (b *ContainerBuilds) Configure(cfg *catalog.Config) {
	if b != nil {
		cfg.BuildContainers = b.catalog
	}
}

// Close ends every build and waits until the engine has removed its container.
func (b *ContainerBuilds) Close() {
	if b == nil {
		return
	}
	b.catalog.Close()
	if b.front != nil {
		b.front.transport.CloseIdleConnections()
	}
}

// BuildError is an error answer of the CodeBuild API.
type BuildError struct{ Code, Message string }

func (e *BuildError) Error() string { return e.Code + ": " + e.Message }

// StartBuild starts a build for another service of the simulator and returns
// its ID. The caller has already decided that its own caller may start it.
// The input has the members of the StartBuild API, with or without a capital
// first letter as Step Functions writes them.
func (g *Gateway) StartBuild(ctx context.Context, region string, input map[string]any) (string, error) {
	var out struct{ Build struct{ ID string } }
	if err := g.callBuilds(ctx, region, "StartBuild", renameMembers(input, strings.ToLower), &out); err != nil {
		return "", err
	}
	return out.Build.ID, nil
}

// WaitBuild returns a build once it has ended. The members have the names of
// the Build type with a capital first letter, such as BuildStatus, as Step
// Functions reports them. Times are seconds since 1970.
func (g *Gateway) WaitBuild(ctx context.Context, region, id string) (map[string]any, error) {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		var out struct{ Builds []map[string]any }
		if err := g.callBuilds(ctx, region, "BatchGetBuilds", map[string]any{"ids": []string{id}}, &out); err != nil {
			return nil, err
		}
		if len(out.Builds) != 1 {
			return nil, &BuildError{"ResourceNotFoundException", "The build " + id + " does not exist."}
		}
		if out.Builds[0]["buildComplete"] == true {
			return renameMembers(out.Builds[0], strings.ToUpper).(map[string]any), nil
		}
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-tick.C:
		}
	}
}

// renameMembers changes the first letter of every member name. No CodeBuild
// type has members that a caller names.
func renameMembers(value any, letter func(string) string) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for name, member := range v {
			if name != "" {
				name = letter(name[:1]) + name[1:]
			}
			out[name] = renameMembers(member, letter)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = renameMembers(item, letter)
		}
		return out
	}
	return value
}

type buildReply struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (w *buildReply) Header() http.Header         { return w.header }
func (w *buildReply) WriteHeader(code int)        { w.code = code }
func (w *buildReply) Write(p []byte) (int, error) { return w.body.Write(p) }

func (g *Gateway) callBuilds(ctx context.Context, region, operation string, input, output any) error {
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	// Projects of the AWS Emulator are read for a verified local operator.
	ctx = context.WithValue(ctx, routedSignatureKey{}, sdkSignature{key: "TCSIMOPERATOR", service: "codebuild", region: region})
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://simulator.invalid/", bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/x-amz-json-1.1")
	r.Header.Set("X-Amz-Target", routeTargets["codebuild"]+operation)
	r.Header.Set("X-Simulator-Region", region)
	w := &buildReply{header: http.Header{}, code: http.StatusOK}
	g.Catalog.ServeHTTP(w, r)
	if w.code != http.StatusOK {
		var failure struct {
			Type    string `json:"__type"`
			Message string `json:"message"`
		}
		if json.Unmarshal(w.body.Bytes(), &failure) != nil || failure.Type == "" {
			failure.Type, failure.Message = "InternalFailure", "HTTP "+strconv.Itoa(w.code)
		}
		return &BuildError{failure.Type[strings.LastIndex(failure.Type, "#")+1:], failure.Message}
	}
	return json.Unmarshal(w.body.Bytes(), output)
}
