package appengine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// internalHeader begins the names of the headers with which App Engine marks a
// request of the project itself.
const internalHeader = "x-appengine-"

// reserved says whether only the project itself may send a header, so that an
// application can trust it. WSGI gives the application the names with dashes
// written as underscores. So a name that has an underscore could pass for any
// other, and is never sent.
func reserved(name string) bool {
	return strings.Contains(name, "_") || strings.HasPrefix(strings.ToLower(name), internalHeader)
}

// internalAddress is the address from which Cloud Tasks and Cloud Scheduler
// send, whether or not the default firewall rule allows it:
// https://docs.cloud.google.com/appengine/docs/standard/understanding-firewalls
var internalAddress = netip.MustParseAddr("0.1.0.2")

// ErrNoApplication reports that the project has no App Engine application.
var ErrNoApplication = errors.New("the project has no App Engine application")

// Target is an AppEngineHttpRequest of Cloud Tasks and an AppEngineHttpTarget
// of Cloud Scheduler, which have the same members.
type Target struct {
	HTTPMethod       Method     `json:"httpMethod,omitempty"`
	AppEngineRouting *Routing   `json:"appEngineRouting,omitempty"`
	RelativeURI      string     `json:"relativeUri,omitempty"`
	Headers          rest.Texts `json:"headers,omitempty"`
	Body             rest.Bytes `json:"body,omitempty"`
}

// Routing is an AppEngineRouting. An empty service or version is the default
// one at the time of the request. The host is output only.
type Routing struct {
	Service string `json:"service,omitempty"`
	Version string `json:"version,omitempty"`
	Host    string `json:"host,omitempty"`
}

// Method is an HttpMethod. JSON gives its name or its number.
type Method string

var methods = []string{"HTTP_METHOD_UNSPECIFIED", "POST", "GET", "HEAD", "PUT", "DELETE", "PATCH", "OPTIONS"}

func (m *Method) UnmarshalJSON(raw []byte) error {
	name, err := rest.Enum(raw, "httpMethod", methods)
	if err != nil {
		return jsonwire.Refusal("httpMethod must be one of " + strings.Join(methods, ", ") + ".")
	}
	if *m = Method(name); name == methods[0] {
		*m = ""
	}
	return nil
}

const (
	maxTargetURI     = 2083
	maxTargetHeaders = 16 << 10

	internalAgent = "AppEngine-Google; (+http://code.google.com/appengine)"
)

// Check checks a target, which its caller knows as member, and writes in it
// what a member that was not given stands for.
func (t *Target) Check(member string) error {
	if t.HTTPMethod == "" {
		t.HTTPMethod = http.MethodPost
	}
	if t.RelativeURI == "" {
		t.RelativeURI = "/"
	}
	if len(t.RelativeURI) > maxTargetURI || t.RelativeURI[0] != '/' || strings.Contains(t.RelativeURI, " ") {
		return rest.Invalid("%s.relativeUri must begin with a slash and have at most %d characters, without spaces.", member, maxTargetURI)
	}
	if _, err := url.ParseRequestURI(t.RelativeURI); err != nil {
		return rest.Invalid("%s.relativeUri is not a valid URI.", member)
	}
	if len(t.Body) > 0 && t.HTTPMethod != http.MethodPost && t.HTTPMethod != http.MethodPut {
		return rest.Invalid("%s.body is allowed only with the methods POST and PUT.", member)
	}
	if len(t.Body) > maxRequestBodyBytes {
		return rest.Invalid("%s.body is larger than %d bytes, the most that the simulated App Engine takes.", member, maxRequestBodyBytes)
	}
	seen, size := map[string]string{}, 0
	for name, value := range t.Headers {
		if size += len(name) + len(value); size > maxTargetHeaders {
			return rest.Invalid("%s.headers are larger than %d bytes.", member, maxTargetHeaders)
		}
		lower := strings.ToLower(name)
		if _, twice := seen[lower]; twice || !settable(lower) || strings.ContainsAny(value, "\r\n\x00") {
			return rest.Invalid("%s.headers: %.64q cannot be set, or appears twice.", member, name)
		}
		seen[lower] = name
	}
	if t.Headers == nil {
		t.Headers = rest.Texts{}
	}
	agent, given := seen["user-agent"]
	if !given {
		agent = "User-Agent"
	}
	if !strings.HasSuffix(t.Headers[agent], internalAgent) { // It does when the caller sends back what it read.
		t.Headers[agent] = strings.TrimSpace(t.Headers[agent] + " " + internalAgent)
	}
	if _, given := seen["content-type"]; !given && len(t.Body) > 0 {
		t.Headers["Content-Type"] = "application/octet-stream"
	}
	return t.AppEngineRouting.Check(member + ".appEngineRouting")
}

// settable says whether a caller may set a header. The others are of the
// connection, or App Engine sets them so that a handler can trust them.
func settable(lower string) bool {
	return len(lower) <= 256 && headerName.MatchString(lower) && !strings.HasPrefix(lower, "x-google-") && !reserved(lower) &&
		!slices.Contains([]string{"host", "content-length", "connection", "keep-alive", "te", "trailer", "transfer-encoding", "upgrade"}, lower)
}

// Check checks a routing, which its caller knows as member.
func (r *Routing) Check(member string) error {
	if r == nil {
		return nil
	}
	r.Host = ""
	for _, id := range []string{r.Service, r.Version} {
		if id != "" && (len(id) > 63 || !validID.MatchString(id)) {
			return rest.Invalid("%s must hold IDs of a service and a version of App Engine.", member)
		}
	}
	return nil
}

// Route returns the region of the application, and the routing with the name
// of the host that it reaches.
func (e *Engine) Route(ctx context.Context, r *Routing) (region string, full Routing, err error) {
	if r != nil {
		full = *r
	}
	result, err := e.read(ctx, func(tx *sql.Tx) (any, error) { return loadApplication(tx, e.cfg.Project) })
	if isNotFound(err) {
		return "", full, ErrNoApplication
	}
	if err != nil {
		return "", full, err
	}
	l, _ := findLocation(result.(application).Location)
	full.Host = e.cfg.Project + "." + l.RegionID + ".r.appspot.com"
	service := full.Service
	if full.Version != "" && service == "" {
		service = "default"
	}
	for _, part := range []string{service, full.Version} {
		if part != "" {
			full.Host = part + "-dot-" + full.Host
		}
	}
	return l.Region, full, nil
}

// Outcome is how an attempt to reach a target ended: the HTTP status and what
// a google.rpc.Status says about it.
type Outcome struct {
	HTTP int
	Status
}

// Status is a google.rpc.Status.
type Status struct {
	Code    int    `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// OK says whether the target took the request.
func (o Outcome) OK() bool { return o.HTTP >= 200 && o.HTTP <= 299 }

// rpcCodes are the google.rpc.Codes of the HTTP statuses that have one.
var rpcCodes = map[int]int{400: 3, 401: 16, 403: 7, 404: 5, 409: 10, 429: 8, 499: 1, 500: 13, 501: 12, 503: 14, 504: 4}

// NewOutcome is the outcome of an HTTP status with a text about it.
func NewOutcome(code int, text string) Outcome {
	o := Outcome{HTTP: code}
	if !o.OK() {
		if o.Code = rpcCodes[code]; o.Code == 0 {
			o.Code = 2 // UNKNOWN
		}
		o.Message = strings.ToValidUTF8(fmt.Sprintf("HTTP status code %d: %s", code, strings.TrimSpace(text)), "?")
	}
	return o
}

// Send sends a target that Check accepted to the application, with the headers
// that mark it. It runs as background work, which leaves a sandbox to the
// clients of the application. An error means that ctx ended first, or that the
// state could not be read.
func (e *Engine) Send(ctx context.Context, t *Target, marks [][2]string) (Outcome, error) {
	_, route, err := e.Route(ctx, t.AppEngineRouting)
	if errors.Is(err, ErrNoApplication) {
		return NewOutcome(http.StatusNotFound, err.Error()), nil
	}
	if err != nil {
		return Outcome{}, err
	}
	text, _, _ := strings.Cut(t.RelativeURI, "#")
	uri, err := url.ParseRequestURI(text)
	if err != nil {
		return Outcome{}, err
	}
	r := (&http.Request{Method: string(t.HTTPMethod), URL: uri, Host: route.Host, Header: http.Header{}}).WithContext(ctx)
	w := &statusWriter{header: http.Header{}}
	chosen, err := e.choose(r, internalAddress, allowedInternal, func(*sql.Tx, application) (target, bool, error) {
		service := route.Service
		if service == "" {
			service = "default"
		}
		return target{service, route.Version, route.Version != ""}, true, nil
	})
	var refused *status
	switch {
	case errors.As(err, &refused):
		plain(w, httpCodes[refused.code], refused.message)
	case err != nil:
		return Outcome{}, err
	default:
		headers := slices.Clone(marks)
		for name, value := range t.Headers {
			headers = append(headers, [2]string{name, value})
		}
		e.invoke(w, r, chosen.version, "", uri.Path, headers, t.Body, internalAddress, true)
	}
	if ctx.Err() != nil {
		return Outcome{}, ctx.Err()
	}
	return NewOutcome(w.code, w.text.String()), nil
}

// allowedInternal lets a request of the project pass the default rule. Any
// other rule can deny it.
func allowedInternal(rules []rule, address netip.Addr) bool {
	for _, r := range rules {
		if r.Priority != defaultRule && r.matches(address) {
			return r.Action == "ALLOW"
		}
	}
	return true
}

// maxReplyText is how much of the text of a reply an Outcome holds.
const maxReplyText = 256

// statusWriter keeps the status and the beginning of a response.
type statusWriter struct {
	header http.Header
	code   int
	text   strings.Builder
}

func (w *statusWriter) Header() http.Header { return w.header }

func (w *statusWriter) WriteHeader(code int) { w.code = code }

func (w *statusWriter) Write(data []byte) (int, error) {
	if left := maxReplyText - w.text.Len(); left > 0 {
		w.text.Write(data[:min(left, len(data))])
	}
	return len(data), nil
}
