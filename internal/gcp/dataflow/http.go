// Package dataflow serves a bounded native subset of the Dataflow v1b3 API.
// A job launched from the Google-provided classic template Word_Count really
// counts the words of objects in the simulated Cloud Storage and writes the
// result there. The pipeline is Go code of this package: there is no template
// file, job graph, container image or worker VM, and what needs one is refused.
package dataflow

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Prefix is the provider-relative path of the API.
const Prefix = "/dataflow/v1b3/"

// Methods lists the served methods of dataflow.v1b3.
var Methods = []string{"projects.locations.templates.launch", "projects.locations.templates.create", "projects.locations.jobs.list", "projects.locations.jobs.get",
	"projects.locations.jobs.update", "projects.locations.jobs.getMetrics", "projects.locations.jobs.messages.list",
	"projects.templates.launch", "projects.templates.create", "projects.jobs.list", "projects.jobs.aggregated", "projects.jobs.get",
	"projects.jobs.update", "projects.jobs.getMetrics", "projects.jobs.messages.list"}

// Local bounds.
const (
	maxBody     = 64 << 10
	maxPath     = 1200 // bytes of a gs:// path of a launch
	maxInput    = 16 << 20
	maxOutput   = 1 << 20
	shardBytes  = 16 << 10
	maxJobs     = 100 // stored jobs of the project
	maxActive   = 25  // the documented quota of concurrent jobs per project
	maxAttempts = 4   // runs of a job that the simulator did not finish
	maxPage     = 100
	runLimit    = time.Minute
)

// defaultRegion is the region of the methods without a location.
const defaultRegion = "us-central1"

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Environment    string // of the simulated Cloud Storage
	Project, Owner string
	Locations      []string
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
}

// Engine serves the API. Run, called once, runs the accepted jobs.
type Engine struct {
	db      *sql.DB
	config  Config
	wake    chan struct{}
	current atomic.Pointer[currentRun]
}

// object is a JSON object of a reply.
type object = map[string]any

type apiError struct {
	code            int
	status, message string
}

func (e *apiError) Error() string { return e.message }

func invalid(message string) error { return &apiError{400, "INVALID_ARGUMENT", message} }

func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil || config.Environment == "" || config.Project == "" || config.Owner == "" || config.Subject == nil || !slices.Contains(config.Locations, defaultRegion) {
		return nil, errors.New("Dataflow requires a database, environment, project, owner, locations with " + defaultRegion + " and authenticated subject")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	_, err := db.Exec(schema)
	return &Engine{db: db, config: config, wake: make(chan struct{}, 1)}, err
}

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply, err := e.handle(w, r)
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	if err != nil {
		var refusal *apiError
		if !errors.As(err, &refusal) {
			refusal = &apiError{500, "INTERNAL", "The local Dataflow operation did not complete."}
		}
		w.WriteHeader(refusal.code)
		reply = object{"error": object{"code": refusal.code, "status": refusal.status, "message": refusal.message}}
	}
	_ = json.NewEncoder(w).Encode(reply)
}

// request is an authorized request to a served method.
type request struct {
	ctx      context.Context
	location string // empty for jobs.aggregated
	id       string // the job in the path
	query    url.Values
	body     []byte
}

type method struct {
	permission string
	query      []string // the query parameters it reads
	body       bool
	serve      func(*Engine, *request) (object, error)
}

// methods holds the served methods by their HTTP method and the path after the
// project or the location.
var methods map[string]method

func init() {
	launch := []string{"gcsPath", "validateOnly", "dynamicTemplate.gcsPath", "dynamicTemplate.stagingLocation"}
	list := []string{"filter", "pageSize", "pageToken", "view", "name"}
	methods = map[string]method{
		"POST templates:launch": {"dataflow.jobs.create", launch, true, (*Engine).launchTemplate},
		"POST templates":        {"dataflow.jobs.create", nil, true, (*Engine).createFromTemplate},
		"GET jobs":              {"dataflow.jobs.list", list, false, (*Engine).listJobs},
		"GET jobs:aggregated":   {"dataflow.jobs.list", list, false, (*Engine).listJobs},
		"GET jobs/*":            {"dataflow.jobs.get", []string{"view"}, false, (*Engine).getJob},
		"PUT jobs/*":            {"dataflow.jobs.cancel", []string{"updateMask"}, true, (*Engine).updateJob},
		"GET jobs/*/messages":   {"dataflow.messages.list", []string{"minimumImportance", "pageSize", "pageToken", "startTime", "endTime"}, false, (*Engine).listMessages},
		"GET jobs/*/metrics":    {"dataflow.metrics.get", []string{"startTime"}, false, (*Engine).getMetrics},
	}
}

// unserved says why, for the methods that a caller is most likely to try.
var unserved = map[string]string{
	"POST jobs":                 "jobs.create takes the steps that a pipeline SDK made for worker VMs, and the simulator has none. Launch the template Word_Count instead.",
	"POST flexTemplates:launch": "A Flex Template starts a container image, and the simulator runs none. Launch the classic template Word_Count instead.",
	"GET templates:get":         "The simulator holds no template file to describe.",
	"POST jobs/*:snapshot":      "A snapshot saves the state of a streaming job, and the simulator runs only the batch template Word_Count.",
}

func (e *Engine) handle(w http.ResponseWriter, r *http.Request) (object, error) {
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), Prefix), "/")
	for i, part := range parts {
		text, err := url.PathUnescape(part)
		if err != nil || strings.Contains(text, "/") {
			return nil, invalid("Invalid path.")
		}
		parts[i] = text
	}
	q := &request{ctx: r.Context(), location: defaultRegion}
	key, project, regional := "", "", false
	if len(parts) > 2 && parts[0] == "projects" {
		project, parts = parts[1], parts[2:]
		if regional = len(parts) > 2 && parts[0] == "locations"; regional {
			q.location, parts = parts[1], parts[2:]
		}
		key = r.Method + " " + parts[0]
		for i, part := range parts[1:] {
			if i > 0 {
				key += "/" + part
				continue
			}
			id, verb, custom := strings.Cut(part, ":")
			q.id = id
			if key += "/*"; custom {
				key += ":" + verb
			}
		}
	}
	m, served := methods[key]
	served = served && !(regional && key == "GET jobs:aggregated")
	subject, ok := e.config.Subject(r.Context())
	if !ok || subject != e.config.Owner || project != "" && project != e.config.Project {
		message := "The local project owner is required."
		if served {
			w.Header().Set("X-Simulator-GCP-Permission", m.permission)
			message = "Permission " + m.permission + " denied on the project: " + message
		}
		return nil, &apiError{403, "PERMISSION_DENIED", message}
	}
	if !served {
		reason := unserved[key]
		if reason == "" {
			reason = "The simulator does not serve this Dataflow method."
		}
		return nil, &apiError{501, "UNIMPLEMENTED", reason}
	}
	known := m.query
	if key == "GET jobs:aggregated" {
		q.location = ""
	}
	if !regional {
		known = append(slices.Clone(known), "location")
	}
	var err error
	if q.query, err = readQuery(r, known); err != nil {
		return nil, err
	}
	if q.query.Has("location") && q.query.Get("location") != q.location {
		return nil, invalid("This method serves only the location " + defaultRegion + ", and jobs:aggregated no single one. Use the method under projects.locations.")
	}
	if q.location != "" && !slices.Contains(e.config.Locations, q.location) {
		return nil, invalid("The simulator serves Dataflow only in " + strings.Join(e.config.Locations, ", ") + ".")
	}
	if q.body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody)); err != nil {
		return nil, invalid("The request body is larger than 64 KiB or could not be read.")
	}
	if !m.body && len(bytes.TrimSpace(q.body)) > 0 {
		return nil, invalid("The request body must be empty.")
	}
	if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); m.body && (err != nil || kind != "application/json") {
		return nil, invalid("The request body must be application/json.")
	}
	return m.serve(e, q)
}

func readQuery(r *http.Request, known []string) (url.Values, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, invalid("Malformed query parameters.")
	}
	for name, given := range values {
		common := name == "prettyPrint" || name == "alt" && given[0] == "json"
		if !common && !slices.Contains(known, name) {
			return nil, invalid("Query parameter " + strconv.Quote(name[:min(len(name), 64)]) + " is not supported by this method of the simulator.")
		}
		if len(given) != 1 {
			return nil, invalid("Query parameter " + name + " must appear once.")
		}
	}
	return values, nil
}

// choice reads a query parameter that is one of names. It returns the index of
// the name, 0 when none is given.
func (q *request) choice(parameter string, names ...string) (int, error) {
	given := q.query.Get(parameter)
	at := slices.Index(names, given)
	if given == "" {
		at = 0
	}
	if at < 0 {
		return 0, invalid(parameter + " must be one of " + strings.Join(names, ", ") + ".")
	}
	return at, nil
}

// moment reads a query parameter that is a time, which is zero when absent.
func (q *request) moment(parameter string) (time.Time, error) {
	text := q.query.Get(parameter)
	if text == "" {
		return time.Time{}, nil
	}
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return at, invalid(parameter + " must be an RFC 3339 time.")
	}
	return at, nil
}

// page returns the part of all, which is sorted by order, that the request
// asks for, and the token of the next page. A token holds the list with its
// filters and the key of the last item. The reader is the owner, so a changed
// token shows nothing new.
func page[T any](q *request, list string, all []T, order func(a, b string) int, key func(T) string) ([]T, string, error) {
	size := maxPage
	if text := q.query.Get("pageSize"); text != "" {
		n, err := strconv.Atoi(text)
		if err != nil || n < 0 {
			return nil, "", invalid("pageSize must be a whole number that is not negative.")
		}
		if n > 0 {
			size = min(n, maxPage)
		}
	}
	if text := q.query.Get("pageToken"); text != "" {
		raw, err := base64.RawURLEncoding.DecodeString(text)
		last, same := strings.CutPrefix(string(raw), list+"\n")
		if err != nil || !same {
			return nil, "", invalid("The page token is not one of this list with these filters.")
		}
		// The item of the token may be gone: skip all that is not after it.
		all = slices.DeleteFunc(all, func(item T) bool { return order(key(item), last) <= 0 })
	}
	if len(all) <= size {
		return all, "", nil
	}
	return all[:size], base64.RawURLEncoding.EncodeToString([]byte(list + "\n" + key(all[size-1]))), nil
}
