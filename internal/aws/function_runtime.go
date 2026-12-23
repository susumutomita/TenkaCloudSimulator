package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	runtimePath    = "/2018-06-01/runtime/"
	extensionPath  = "/2020-01-01/extension/"
	extensionToken = "Lambda-Extension-Identifier"
	// functionPayloadLimit is Lambda's limit for a synchronous answer.
	functionPayloadLimit = 6<<20 + 100
)

// functionRuntime offers the Lambda Runtime API and Extensions API to one
// container, which handles one event at a time.
type functionRuntime struct {
	function hostedFunction
	handler  string // the first word of the command that the container runs

	mu         sync.Mutex
	change     chan struct{} // closed when anything below changes
	expected   int           // extensions of the image, which must register
	waiting    bool          // the runtime asks for an event
	extensions map[string]*runtimeExtension
	current    *functionEvent
	fault      *functionFault // why the container can serve no more events
}

type runtimeExtension struct {
	name    string
	invokes bool // it asked for INVOKE events
	waiting bool
	event   *functionEvent // what it still has to get
}

// functionEvent is one invocation and its result.
type functionEvent struct {
	ID       string          `json:"id"`
	Event    json.RawMessage `json:"event"`
	Deadline int64           `json:"deadline"` // milliseconds since 1970
	ARN      string          `json:"arn"`
	Trace    string          `json:"trace"`
	Client   json.RawMessage `json:"client"`
	Identity json.RawMessage `json:"identity"`

	given   bool
	done    chan struct{}
	payload []byte
	fault   *functionFault
}

// functionFault is an error of a function in the terms of Lambda.
type functionFault struct {
	Type    string   `json:"type"`
	Message string   `json:"message"`
	Trace   []string `json:"trace"`
	request bool     // Lambda puts the request ID before the message
}

func (f *functionFault) Error() string { return f.Type + ": " + f.Message }

func (f *functionFault) of(id string) *functionFault {
	copied := *f
	if copied.Trace == nil {
		copied.Trace = []string{}
	}
	if f.request {
		copied.Message = "RequestId: " + id + " Error: " + f.Message
	}
	return &copied
}

func newFunctionRuntime(function hostedFunction) *functionRuntime {
	return &functionRuntime{function: function, change: make(chan struct{}), extensions: map[string]*runtimeExtension{}}
}

// changed wakes everyone who waits. The caller holds the lock.
func (r *functionRuntime) changed() {
	close(r.change)
	r.change = make(chan struct{})
}

// until waits for a state. done runs with the lock held.
func (r *functionRuntime) until(ctx context.Context, done func() bool) bool {
	for {
		r.mu.Lock()
		if done() {
			r.mu.Unlock()
			return true
		}
		change := r.change
		r.mu.Unlock()
		select {
		case <-change:
		case <-ctx.Done():
			return false
		}
	}
}

// ready waits until the runtime and every extension ask for an event.
func (r *functionRuntime) ready(ctx context.Context) (fault *functionFault, ok bool) {
	ok = r.until(ctx, func() bool {
		fault = r.fault
		return fault != nil || r.current == nil && r.waiting && r.registered()
	})
	return fault, ok && fault == nil
}

func (r *functionRuntime) registered() bool {
	for _, extension := range r.extensions {
		if !extension.waiting || extension.event != nil {
			return false
		}
	}
	return len(r.extensions) >= r.expected
}

// expect says how many extensions of the image have to register.
func (r *functionRuntime) expect(count int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.expected = count
	r.changed()
}

// invoke gives one event to a container that is ready. It returns false if
// the context ends before the answer.
func (r *functionRuntime) invoke(ctx context.Context, event *functionEvent) bool {
	event.done = make(chan struct{})
	r.mu.Lock()
	if r.fault != nil {
		r.finish(event, nil, r.fault)
	} else {
		r.current = event
		for _, extension := range r.extensions {
			if extension.invokes {
				extension.event = event // The runtime can be faster than an extension.
			}
		}
	}
	r.changed()
	r.mu.Unlock()
	select {
	case <-event.done:
		return true
	case <-ctx.Done():
		return false
	}
}

// finish stores a result. The caller holds the lock.
func (r *functionRuntime) finish(event *functionEvent, payload []byte, fault *functionFault) {
	event.payload, event.fault = payload, fault
	close(event.done)
	r.current = nil
	r.changed()
}

// fail ends the container's service. The first reason counts.
func (r *functionRuntime) fail(fault functionFault) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fault != nil {
		return
	}
	r.fault = &fault
	if r.current != nil {
		r.finish(r.current, nil, r.fault)
	}
	r.changed()
}

func (r *functionRuntime) failed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fault != nil
}

func runtimeAnswer(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func runtimeRefusal(w http.ResponseWriter, status int, kind, message string) {
	runtimeAnswer(w, status, map[string]string{"errorType": kind, "errorMessage": message})
}

func (r *functionRuntime) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	body, err := io.ReadAll(io.LimitReader(request.Body, functionPayloadLimit+1))
	if err != nil {
		return
	}
	action, isRuntime := strings.CutPrefix(request.URL.Path, runtimePath)
	extension, isExtension := strings.CutPrefix(request.URL.Path, extensionPath)
	switch {
	case isRuntime && request.Method == http.MethodGet && action == "invocation/next":
		r.next(w, request)
	case isRuntime && request.Method == http.MethodPost && action == "init/error":
		r.fail(*reportedFault(request, body))
		runtimeAnswer(w, http.StatusAccepted, map[string]string{"status": "OK"})
	case isRuntime && request.Method == http.MethodPost:
		r.result(w, request, action, body)
	case isExtension && request.Method == http.MethodPost && extension == "register":
		r.register(w, request, body)
	case isExtension && request.Method == http.MethodGet && extension == "event/next":
		r.nextFor(w, request)
	case isExtension && request.Method == http.MethodPost && (extension == "init/error" || extension == "exit/error"):
		kind := request.Header.Get("Lambda-Extension-Function-Error-Type")
		if kind == "" {
			kind = "Extension.Crash"
		}
		r.fail(functionFault{Type: kind, Message: "An extension reported an error", request: true})
		runtimeAnswer(w, http.StatusAccepted, map[string]string{"status": "OK"})
	default:
		runtimeRefusal(w, http.StatusNotImplemented, "TenkaCloudSimulator.Unsupported", "TenkaCloud Simulator does not offer "+request.Method+" "+request.URL.Path+" to a container image.")
	}
}

// reportedFault reads the error that a runtime reports.
func reportedFault(request *http.Request, body []byte) *functionFault {
	var report struct {
		ErrorType, ErrorMessage string
		StackTrace              []json.RawMessage
	}
	_ = json.Unmarshal(body, &report)
	fault := &functionFault{Type: report.ErrorType, Message: report.ErrorMessage}
	if fault.Type == "" {
		fault.Type = request.Header.Get("Lambda-Runtime-Function-Error-Type")
	}
	if fault.Type == "" {
		fault.Type = "Runtime.Unknown"
	}
	for _, line := range report.StackTrace {
		var text string
		if json.Unmarshal(line, &text) != nil {
			text = string(line)
		}
		fault.Trace = append(fault.Trace, text)
	}
	return fault
}

func (r *functionRuntime) next(w http.ResponseWriter, request *http.Request) {
	r.mu.Lock()
	r.waiting = true
	r.changed()
	r.mu.Unlock()
	var event *functionEvent
	if !r.until(request.Context(), func() bool {
		if r.current == nil || r.current.given {
			return false
		}
		event = r.current
		event.given, r.waiting = true, false
		r.changed()
		return true
	}) {
		return
	}
	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("Lambda-Runtime-Aws-Request-Id", event.ID)
	header.Set("Lambda-Runtime-Deadline-Ms", strconv.FormatInt(event.Deadline, 10))
	header.Set("Lambda-Runtime-Invoked-Function-Arn", event.ARN)
	for name, value := range map[string]string{"Lambda-Runtime-Trace-Id": event.Trace, "Lambda-Runtime-Client-Context": string(event.Client), "Lambda-Runtime-Cognito-Identity": string(event.Identity)} {
		if value != "" && value != "null" {
			header.Set(name, value)
		}
	}
	_, _ = w.Write(event.Event)
}

// result takes the answer or the error of the current event.
func (r *functionRuntime) result(w http.ResponseWriter, request *http.Request, action string, body []byte) {
	id, kind, _ := strings.Cut(strings.TrimPrefix(action, "invocation/"), "/")
	r.mu.Lock()
	defer r.mu.Unlock()
	event := r.current
	if kind != "response" && kind != "error" || event == nil || !event.given || event.ID != id {
		runtimeRefusal(w, http.StatusBadRequest, "InvalidRequestID", "Invalid request ID")
		return
	}
	switch {
	case kind == "error":
		r.finish(event, nil, reportedFault(request, body))
	case strings.EqualFold(request.Header.Get("Lambda-Runtime-Function-Response-Mode"), "streaming"):
		r.finish(event, nil, &functionFault{Type: "TenkaCloudSimulator.Unsupported", Message: "TenkaCloud Simulator does not support response streaming of a container image"})
	case len(body) > functionPayloadLimit:
		r.finish(event, nil, &functionFault{Type: "Function.ResponseSizeTooLarge", Message: "Response payload size exceeded maximum allowed payload size (" + strconv.Itoa(functionPayloadLimit) + " bytes)."})
		runtimeRefusal(w, http.StatusRequestEntityTooLarge, "RequestEntityTooLarge", "Exceeded maximum allowed payload size")
		return
	default:
		r.finish(event, body, nil)
	}
	runtimeAnswer(w, http.StatusAccepted, map[string]string{"status": "OK"})
}

func (r *functionRuntime) register(w http.ResponseWriter, request *http.Request, body []byte) {
	var input struct{ Events []string }
	name := request.Header.Get("Lambda-Extension-Name")
	if name == "" || len(bytes.TrimSpace(body)) != 0 && json.Unmarshal(body, &input) != nil {
		runtimeRefusal(w, http.StatusBadRequest, "InvalidRequestFormat", "An extension needs a name and a list of events")
		return
	}
	token := randomID()
	r.mu.Lock()
	if len(r.extensions) >= maxExtensions {
		r.mu.Unlock()
		runtimeRefusal(w, http.StatusForbidden, "TooManyExtensions", "An execution environment can have at most "+strconv.Itoa(maxExtensions)+" extensions")
		return
	}
	r.extensions[token] = &runtimeExtension{name: name, invokes: slices.Contains(input.Events, "INVOKE")}
	r.changed()
	r.mu.Unlock()
	w.Header().Set(extensionToken, token)
	runtimeAnswer(w, http.StatusOK, map[string]string{"functionName": r.function.name, "functionVersion": r.function.version, "handler": r.handler, "accountId": r.function.account})
}

func (r *functionRuntime) nextFor(w http.ResponseWriter, request *http.Request) {
	token := request.Header.Get(extensionToken)
	r.mu.Lock()
	extension := r.extensions[token]
	if extension != nil {
		extension.waiting = true
		r.changed()
	}
	r.mu.Unlock()
	if extension == nil {
		runtimeRefusal(w, http.StatusForbidden, "InvalidExtensionIdentifier", "Invalid extension identifier")
		return
	}
	var event *functionEvent
	if !r.until(request.Context(), func() bool {
		if extension.event == nil {
			return false
		}
		event = extension.event
		extension.event, extension.waiting = nil, false
		return true
	}) {
		return
	}
	w.Header().Set("Lambda-Extension-Event-Identifier", randomID())
	runtimeAnswer(w, http.StatusOK, map[string]any{"eventType": "INVOKE", "deadlineMs": event.Deadline, "requestId": event.ID, "invokedFunctionArn": event.ARN,
		"tracing": map[string]string{"type": "X-Amzn-Trace-Id", "value": event.Trace}})
}

// functionLog keeps the output of a container until an answer carries it.
type functionLog struct {
	mu   sync.Mutex
	data []byte
	lost bool
}

const functionLogLimit = 256 << 10

func (l *functionLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	room := functionLogLimit - len(l.data)
	if len(p) > room {
		l.lost = true
	}
	l.data = append(l.data, p[:max(0, min(len(p), room))]...)
	return len(p), nil
}

func (l *functionLog) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	text := strings.ToValidUTF8(string(l.data), "\uFFFD")
	if l.lost {
		text += "\nTenkaCloud Simulator: the output was longer than 256 KiB, and the rest is lost\n"
	}
	l.data, l.lost = nil, false
	return text
}

// grace is how long an answer waits for the output that belongs to it.
const grace = 100 * time.Millisecond
