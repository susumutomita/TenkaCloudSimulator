package cloudrun

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/container"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

const (
	// maxReply bounds the answer of a program. It crosses the sandbox in Base64
	// and shares its 256 KiB with the output.
	maxReply = 128 << 10
	// A run ends after this time with the start of the interpreter.
	maxRun = 30 * time.Second
	// The interpreter is shared, so a run waits for its turn, for a while.
	maxWait    = 10 * time.Second
	maxWaiting = 10
	// The server cuts a request after 30 seconds. The reply must be on its way
	// by then, also the one of a run that had to wait.
	maxAnswer = 25 * time.Second
)

// newInstance reads the program of a revision.
func newInstance(r *revision, service, id string, archive []byte) (*instance, error) {
	c := &r.Containers[0]
	program, err := c.program("template.containers[0]")
	if err != nil {
		return nil, err
	}
	run := &instance{program: program, archive: archive, port: c.Ports[0].ContainerPort, limit: time.Duration(r.Timeout)}
	run.environment = c.environment(map[string]string{"PORT": strconv.Itoa(run.port), "K_SERVICE": service, "K_REVISION": id, "K_CONFIGURATION": service})
	return run, nil
}

// refusal is a run that gave no answer of the program.
type refusal struct {
	status int
	why    string
}

func (r *refusal) Error() string { return r.why }

var errBusy = errors.New("the interpreter is busy")

// start runs the program until it accepts connections. It returns why it does
// not, or an error when that could not be found out.
func (e *Engine) start(ctx context.Context, run *instance) (string, error) {
	served, logs, err := e.visit(ctx, run, pythonruntime.Visit{Port: run.port, Limit: maxReply}, maxSeconds*time.Second)
	var refused *refusal
	switch {
	case errors.As(err, &refused) && refused.status == http.StatusTooManyRequests:
		return "", rest.Exhausted("The container could not be started: %s", refused.why)
	case errors.As(err, &refused):
		served.Note = refused.why
	case err != nil:
		return "", err
	case served.Healthy:
		return "", nil
	}
	problem := fmt.Sprintf("The user-provided container failed to start and listen on the port defined provided by the PORT=%d environment variable within the allocated timeout. %s", run.port, served.Note)
	if logs = tail(logs); logs != "" {
		problem += " The end of its output: " + logs
	}
	return problem, nil
}

// tail is the end of the output of a program, for the one who deploys it.
func tail(output string) string {
	if output = strings.TrimSpace(output); len(output) > 1000 {
		output = output[len(output)-1000:]
	}
	return strings.ToValidUTF8(output, "?")
}

// visit runs the program for one visit. A refusal says why it has no result.
func (e *Engine) visit(caller context.Context, run *instance, visit pythonruntime.Visit, limit time.Duration) (pythonruntime.Served, string, error) {
	var served pythonruntime.Served
	defer e.waiting.Add(-1)
	if e.waiting.Add(1) > maxWaiting {
		return served, "", &refusal{http.StatusTooManyRequests, "The simulator runs few requests at a time and too many wait."}
	}
	answer, end := context.WithTimeout(caller, e.answer)
	defer end()
	python, err := e.config.Python(answer)
	if err != nil {
		if errors.Is(answer.Err(), context.DeadlineExceeded) {
			return served, "", &refusal{http.StatusTooManyRequests, "The interpreter of the simulator is still starting."}
		}
		return served, "", err
	}
	directory, workspace := "/tmp", pythonruntime.NewFiles(container.MaxFiles)
	if run.archive != nil {
		directory = container.Workspace
		if workspace, err = container.Unpack(run.archive); err != nil {
			return served, "", err
		}
	}
	in, err := run.program.Runs(directory).Serve(visit)
	if err != nil {
		return served, "", err
	}
	ctx, cancel := context.WithCancel(answer)
	defer cancel()
	turn := time.AfterFunc(e.wait, cancel)
	defer turn.Stop()
	began := false
	in.Files, in.Environment, in.Timeout, in.Answer = container.Files(workspace), run.environment, maxRun, limit
	in.Begin = func() error {
		if !turn.Stop() {
			return errBusy
		}
		began = true
		return nil
	}
	result, err := python.Run(ctx, in)
	_, exited := pythonruntime.ExitCode(err)
	switch {
	case err == nil:
		if served, err = pythonruntime.ReadServed(result); err != nil {
			return served, result.Logs, &refusal{http.StatusBadGateway, err.Error()}
		}
		return served, result.Logs, nil
	case caller.Err() != nil:
		return served, "", caller.Err()
	case !began && (ctx.Err() != nil || errors.Is(err, errBusy)):
		return served, "", &refusal{http.StatusTooManyRequests, "The interpreter of the simulator was busy with other runs."}
	case !began:
		return served, "", err
	case errors.Is(answer.Err(), context.DeadlineExceeded):
		return served, result.Logs, &refusal{http.StatusGatewayTimeout, fmt.Sprintf("The container did not answer within %s, the limit of the simulator for a request with its wait for the interpreter.", e.answer)}
	case errors.Is(err, pythonruntime.ErrAnswer), errors.Is(err, context.DeadlineExceeded):
		return served, result.Logs, &refusal{http.StatusGatewayTimeout, fmt.Sprintf("The container did not answer within %s.", limit)}
	case exited:
		return served, result.Logs, &refusal{http.StatusServiceUnavailable, "The container ended the interpreter."}
	}
	return served, result.Logs, &refusal{http.StatusServiceUnavailable, "The sandbox stopped the container, which has 128 MiB of memory and 256 KiB for its output and answer."}
}

// Hosts reports whether a host can be the one of a service of this project.
func (e *Engine) Hosts(host string) bool {
	_, _, _, ok := e.parse(host)
	return ok
}

// parse reads the location, the service and the tag in the name of a server.
func (e *Engine) parse(host string) (location, id, tag string, ok bool) {
	for _, one := range e.config.Locations {
		if name, ours := strings.CutSuffix(host, "-"+e.config.ProjectNumber+"."+one+".run.app"); ours {
			if before, after, tagged := strings.Cut(name, tagEnd); tagged {
				name, tag = after, before
			}
			return one, name, tag, validID("services", name) && (tag == "" || len(tag) <= 46 && tagName.MatchString(tag))
		}
	}
	return "", "", "", false
}

// find reads the program that a request to a host reaches.
func (e *Engine) find(ctx context.Context, host string) (run *instance, id string, err error) {
	missing := &refusal{http.StatusNotFound, "There is no such service, or it has no such tag. Its address is " + ServePrefix + " and its URL without https://."}
	location, id, tag, ok := e.parse(host)
	if !ok {
		return nil, "", missing
	}
	err = e.region.Transact(ctx, func(tx *sql.Tx) error {
		s, err := e.loadService(tx, location, id)
		if isNotFound(err) || err == nil && tag == "" && s.DefaultURIDisabled {
			return missing
		}
		if err != nil {
			return err
		}
		chosen := s.choose(tag)
		if chosen == nil {
			return missing
		}
		name := chosen.Revision
		if chosen.Type == toLatest {
			name = short(s.LatestReadyRevision)
		}
		if name == "" {
			return &refusal{http.StatusServiceUnavailable, "The service has no revision that is ready."}
		}
		r, err := e.loadRevision(tx, location, id, name)
		if err != nil {
			return err
		}
		run, err = e.load(tx, location, id, &r)
		return err
	})
	return run, run.revision(), err
}

func (run *instance) revision() string {
	if run == nil {
		return ""
	}
	return run.environment["K_REVISION"]
}

// choose returns the target of a tag, or draws one by the percents.
func (s *service) choose(tag string) *target {
	point := int64(-1)
	if tag == "" {
		drawn, err := rand.Int(rand.Reader, big.NewInt(100))
		if err != nil {
			return nil
		}
		point = drawn.Int64()
	}
	for i := range s.Traffic {
		t := &s.Traffic[i]
		if tag != "" {
			if t.Tag == tag {
				return t
			}
			continue
		}
		if point -= int64(t.Percent); point < 0 {
			return t
		}
	}
	return nil
}

// Send sends a request to the service at a host and returns its reply, with the
// revision that gave it.
func (e *Engine) Send(ctx context.Context, host string, q dataplane.Request) (dataplane.Reply, string, error) {
	run, name, err := e.find(ctx, host)
	var refused *refusal
	if errors.As(err, &refused) {
		return dataplane.Fail(refused.status, "%s", refused.why), "", nil
	}
	if err != nil {
		return dataplane.Reply{}, "", err
	}
	request, wire, err := forward(host, q)
	if err != nil {
		return dataplane.Fail(http.StatusBadRequest, "The request cannot be forwarded."), "", nil
	}
	served, _, err := e.visit(ctx, run, pythonruntime.Visit{Port: run.port, Request: wire, Limit: maxReply}, run.limit)
	switch {
	case errors.As(err, &refused):
		return dataplane.Fail(refused.status, "%s", refused.why), name, nil
	case err != nil:
		return dataplane.Reply{}, name, err
	case len(served.Answer) == 0:
		return dataplane.Fail(http.StatusServiceUnavailable, "The container gave no answer. %s", served.Note), name, nil
	}
	answer, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(served.Answer)), request)
	if err == nil && answer.StatusCode >= 200 && answer.StatusCode <= 599 {
		var body []byte
		if body, err = io.ReadAll(answer.Body); err == nil {
			return dataplane.Reply{Status: answer.StatusCode, Headers: answer.Header, Body: body}, name, nil
		}
	}
	return dataplane.Fail(http.StatusBadGateway, "The answer of the container is not a complete HTTP response."), name, nil
}

// forward writes the request as the container gets it, over HTTP/1.
func forward(host string, q dataplane.Request) (*http.Request, []byte, error) {
	address := "http://" + host + q.Path
	if q.Query != "" {
		address += "?" + q.Query
	}
	request, err := http.NewRequest(q.Method, address, bytes.NewReader(q.Body))
	if err != nil {
		return nil, nil, err
	}
	request.Header["User-Agent"] = nil // Without one of the caller, Go would send its own.
	for name, values := range q.Headers {
		request.Header[http.CanonicalHeaderKey(name)] = values
	}
	request.Header.Del("Expect") // The body is there already.
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("X-Forwarded-For", q.Client)
	request.Close = true
	var wire bytes.Buffer
	err = request.Write(&wire)
	return request, wire.Bytes(), err
}

// serve sends a request of the project owner to a service.
func (e *Engine) serve(w http.ResponseWriter, r *http.Request) {
	subject, ok := e.config.Subject(r.Context())
	if !ok || subject == "" {
		dataplane.Fail(http.StatusUnauthorized, "An authenticated simulator session is required.").Write(w, r)
		return
	}
	if subject != e.config.Owner {
		dataplane.Fail(http.StatusForbidden, "Permission run.routes.invoke denied: only the owner of the local project can call its services.").Write(w, r)
		return
	}
	host, path, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), ServePrefix), "/")
	if _, err := url.PathUnescape(host); err != nil || len(host) > 253 {
		dataplane.Fail(http.StatusNotFound, "There is no such service.").Write(w, r)
		return
	}
	q, reply := dataplane.Read(w, r, "/"+path)
	if reply.Status == 0 {
		var name string
		var err error
		if reply, name, err = e.Send(r.Context(), host, q); err != nil {
			reply = dataplane.Fail(http.StatusInternalServerError, "The simulator could not run the service.")
		}
		if name != "" {
			w.Header().Set("X-Simulator-Cloud-Run-Revision", name)
		}
	}
	reply.Write(w, r)
}
