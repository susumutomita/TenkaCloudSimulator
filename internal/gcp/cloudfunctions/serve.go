package cloudfunctions

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/eventarc"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

const (
	maxBody    = 64 << 10
	maxHeaders = 32 << 10
	maxURL     = 8 << 10
	// A run ends after this time with the start of the interpreter.
	maxRun = 30 * time.Second
	// The interpreter is shared, so a run waits for its turn, for a while.
	maxWait    = 10 * time.Second
	maxWaiting = 10
	// The server cuts a request after 30 seconds. The reply must be on its way
	// by then, also the one of a run that had to wait.
	maxAnswer = 25 * time.Second
)

// Request is an HTTP request to a function.
type Request struct {
	Method, Path, Query, RemoteAddr string
	Headers                         [][2]string
	Body                            []byte
}

// Reply is what a function answered, or what Cloud Run would answer for it.
type Reply struct {
	Status  int
	Headers [][2]string
	Body    []byte
	// Failed says why the function did not answer itself.
	Failed string
}

// refusal is a run that did not return a value.
type refusal struct {
	status int
	why    string
}

func (r *refusal) Error() string { return r.why }

// deployment is the refusal of a function that could not be loaded.
func (r *refusal) deployment() error {
	if r.status == http.StatusTooManyRequests {
		return rest.Exhausted("The function could not be loaded: %s", r.why)
	}
	return rest.Invalid("The function could not be loaded: %s", r.why)
}

var errBusy = errors.New("the interpreter is busy")

// run calls guest.py with an event for r and decodes what it returns.
func (e *Engine) run(caller context.Context, r *record, event map[string]any, into any) error {
	defer e.waiting.Add(-1)
	if e.waiting.Add(1) > maxWaiting {
		return &refusal{http.StatusTooManyRequests, "The simulator runs one function at a time and too many requests wait."}
	}
	names := []string{cmp.Or(r.entry, r.BuildConfig.EntryPoint, r.id)}
	if r.entry == "" {
		names = append(names, "function")
	}
	event["names"], event["kind"] = names, r.kind
	raw, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if len(raw) > pythonruntime.MaxOutputBytes {
		return &refusal{http.StatusRequestEntityTooLarge, "The request does not fit into the interpreter of the simulator."}
	}
	python, err := e.config.Python(caller)
	if errors.Is(caller.Err(), context.DeadlineExceeded) {
		return &refusal{http.StatusTooManyRequests, "The interpreter of the simulator is still starting."}
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(caller)
	defer cancel()
	turn := time.AfterFunc(e.wait, cancel)
	defer turn.Stop()
	limit := time.Duration(r.ServiceConfig.TimeoutSeconds) * time.Second
	began := false
	result, err := python.Run(ctx, pythonruntime.Invocation{Code: r.code, Handler: guestHandler, Event: raw, Environment: r.variables(), Timeout: maxRun, Answer: limit, Background: true,
		Begin: func() error {
			if !turn.Stop() {
				return errBusy
			}
			began = true
			return nil
		}})
	switch {
	case err != nil && began && errors.Is(caller.Err(), context.DeadlineExceeded):
		return &refusal{http.StatusGatewayTimeout, fmt.Sprintf("The function did not answer within %s, the limit of the simulator for a request with its wait for the interpreter.", e.answer)}
	case err != nil && caller.Err() != nil && !errors.Is(caller.Err(), context.DeadlineExceeded):
		return caller.Err()
	case err != nil && !began && (ctx.Err() != nil || errors.Is(err, errBusy)):
		return &refusal{http.StatusTooManyRequests, "The interpreter of the simulator was busy with other runs."}
	case err != nil && !began:
		return err
	case errors.Is(err, pythonruntime.ErrAnswer), errors.Is(err, context.DeadlineExceeded):
		return &refusal{http.StatusGatewayTimeout, fmt.Sprintf("The function did not answer within %s.", limit)}
	case err != nil:
		return &refusal{http.StatusInternalServerError, "The function ended without an answer: " + cut(err.Error())}
	case result.FunctionError:
		var failed struct{ ErrorType, ErrorMessage string }
		_ = json.Unmarshal(result.Payload, &failed) // What is not there stays empty.
		return &refusal{http.StatusInternalServerError, cut(failed.ErrorType + ": " + failed.ErrorMessage)}
	case json.Unmarshal(result.Payload, into) != nil:
		return &refusal{http.StatusInternalServerError, "The function returned something that is not a response."}
	}
	return nil
}

func cut(text string) string {
	if len(text) > 2000 {
		text = text[:2000]
	}
	return strings.ToValidUTF8(text, "?")
}

// variables is the environment of the function.
func (r *record) variables() map[string]string {
	all := map[string]string{"FUNCTION_TARGET": cmp.Or(r.entry, r.BuildConfig.EntryPoint, r.id), "FUNCTION_SIGNATURE_TYPE": "http", "K_SERVICE": r.id, "K_CONFIGURATION": r.id, "K_REVISION": r.ServiceConfig.Revision, "PORT": "8080"}
	if r.kind == "cloudevent" {
		all["FUNCTION_SIGNATURE_TYPE"] = "event"
	}
	for name, value := range r.ServiceConfig.EnvironmentVariables {
		all[name] = value
	}
	return all
}

// Invoke sends a request to a function. The error is one of the store or that
// there is no such function.
func (e *Engine) Invoke(ctx context.Context, location, id string, q Request) (Reply, error) {
	r, err := e.one(ctx, location, id)
	if err != nil {
		return Reply{}, err
	}
	var given struct {
		Status  int         `json:"status"`
		Headers [][2]string `json:"headers"`
		Body    []byte      `json:"body"`
	}
	err = e.run(ctx, &r, map[string]any{"method": q.Method, "path": q.Path, "query": q.Query, "url": r.URL + (&url.URL{Path: q.Path}).EscapedPath(), "scheme": "https", "host": e.host(location),
		"remoteAddr": q.RemoteAddr, "headers": q.Headers, "body": base64.StdEncoding.EncodeToString(q.Body)}, &given)
	var refused *refusal
	switch {
	case errors.As(err, &refused):
		return Reply{Status: refused.status, Failed: refused.why}, nil
	case err != nil:
		return Reply{}, err
	case given.Status < 200 || given.Status > 599:
		return Reply{Status: http.StatusInternalServerError, Failed: "The function returned an invalid status."}, nil
	}
	return Reply{Status: given.Status, Headers: given.Headers, Body: given.Body}, nil
}

// Receive sends an event to a function.
func (e *Engine) Receive(ctx context.Context, location, id string, event eventarc.Event) eventarc.Outcome {
	reply, err := e.Invoke(ctx, location, id, Request{Method: http.MethodPost, Path: "/", Headers: event.Headers(), Body: event.Data})
	var refused *rest.Error
	switch {
	case errors.As(err, &refused):
		return eventarc.Outcome{Code: refused.Status, Problem: refused.Message}
	case err != nil:
		return eventarc.Outcome{Code: "INTERNAL", Problem: "the simulator could not run the function."}
	case reply.Failed != "" && reply.Status == http.StatusTooManyRequests:
		return eventarc.Outcome{Busy: true}
	case reply.Status > 299:
		return eventarc.Outcome{Code: "UNKNOWN", Problem: fmt.Sprintf("the function answered with %d. %s", reply.Status, reply.Failed)}
	}
	return eventarc.Outcome{}
}

// host is the name of the server that has the functions of a location.
func (e *Engine) host(location string) string {
	return location + "-" + e.config.Project + ".cloudfunctions.net"
}

// returned are the headers that a function may set. Cookies, caching and the
// security policy stay with the simulator.
var returned = map[string]bool{"content-type": true, "content-language": true, "content-disposition": true, "etag": true, "last-modified": true, "vary": true}

var headerName = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]{1,128}$")

// serve sends a request of the project owner to a deployed function.
func (e *Engine) serve(w http.ResponseWriter, r *http.Request) {
	dataplane.Protect(w.Header())
	w.Header().Set("Cache-Control", "no-store")
	plain := func(code int, message string) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, message+"\n")
	}
	subject, ok := e.config.Subject(r.Context())
	if !ok || subject == "" {
		plain(http.StatusUnauthorized, "An authenticated simulator session is required.")
		return
	}
	if subject != e.config.Owner {
		plain(http.StatusForbidden, "Permission run.routes.invoke denied: only the owner of the local project can call its functions.")
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.EscapedPath(), ServePrefix), "/", 3)
	location := ""
	for _, one := range e.config.Locations {
		if parts[0] == e.host(one) {
			location = one
		}
	}
	if location == "" || len(parts) < 2 || !validID("functions", parts[1]) {
		plain(http.StatusNotFound, "There is no such function. Its address is "+ServePrefix+" and the url of the function without https://.")
		return
	}
	path := ""
	if len(parts) == 3 {
		var err error
		if path, err = url.PathUnescape(parts[2]); err != nil {
			plain(http.StatusBadRequest, "The path of the request is not valid.")
			return
		}
	}
	if len(path)+len(r.URL.RawQuery) > maxURL {
		plain(http.StatusRequestURITooLong, fmt.Sprintf("The path and the query are larger than the limit of the simulator, %d bytes.", maxURL))
		return
	}
	q := Request{Method: r.Method, Path: "/" + path, Query: r.URL.RawQuery, RemoteAddr: dataplane.Client(r).String(), Headers: [][2]string{}}
	headers, size := dataplane.Headers(r), 0
	headers.Del("Authorization")
	for name, values := range headers {
		for _, value := range values {
			q.Headers = append(q.Headers, [2]string{name, value})
			size += len(name) + len(value)
		}
	}
	if size > maxHeaders {
		plain(http.StatusRequestHeaderFieldsTooLarge, fmt.Sprintf("The headers are larger than the limit of the simulator, %d bytes.", maxHeaders))
		return
	}
	var err error
	if q.Body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody)); err != nil {
		plain(http.StatusRequestEntityTooLarge, fmt.Sprintf("The body is larger than the limit of the simulator, %d bytes, or could not be read.", maxBody))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), e.answer)
	defer cancel()
	reply, err := e.Invoke(ctx, location, parts[1], q)
	var refused *rest.Error
	switch {
	case errors.As(err, &refused):
		plain(refused.Code, refused.Message)
		return
	case err != nil:
		plain(http.StatusInternalServerError, "The simulator could not run the function.")
		return
	case reply.Failed != "":
		plain(reply.Status, reply.Failed)
		return
	}
	for _, header := range reply.Headers {
		if headerName.MatchString(header[0]) && !strings.ContainsAny(header[1], "\r\n\x00") && returned[strings.ToLower(header[0])] {
			w.Header().Add(header[0], header[1])
		}
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	}
	w.WriteHeader(reply.Status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(reply.Body)
	}
}
