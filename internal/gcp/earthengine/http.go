// Package earthengine serves a bounded native subset of the Earth Engine REST
// API v1. An image asset holds the pixels of a GeoTIFF object of the simulated
// Cloud Storage, and expressions are really evaluated over those pixels. There
// is no public catalogue, no reprojection, no image pyramid and no rendering:
// what would need one is refused.
package earthengine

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
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

// Prefix is the provider-relative path of the API.
const Prefix = "/earthengine/"

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Environment    string // of the simulated Cloud Storage
	Project, Owner string
	Endpoint       string // the path of the API on the listener, without v1
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
}

// Engine serves the API.
type Engine struct {
	db     *sql.DB
	config Config
	turn   chan struct{} // held by the one computation that runs
}

// object is a JSON object of a reply.
type object = map[string]any

// array is a reply in the NPY format.
type array []byte

type apiError struct {
	code            int
	status, message string
}

func (e *apiError) Error() string { return e.message }

func invalid(message string) error  { return &apiError{400, "INVALID_ARGUMENT", message} }
func unserved(message string) error { return &apiError{501, "UNIMPLEMENTED", message} }

func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil || config.Environment == "" || config.Project == "" || config.Owner == "" || config.Endpoint == "" || config.Subject == nil {
		return nil, errors.New("Earth Engine requires a database, environment, project, owner, endpoint and authenticated subject")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	_, err := db.Exec(schema)
	return &Engine{db: db, config: config, turn: make(chan struct{}, 1)}, err
}

func (e *Engine) stamp() string { return e.config.Now().UTC().Format("2006-01-02T15:04:05.000000Z") }

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply, err := e.handle(w, r)
	if raw, ok := reply.(array); ok && err == nil {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(raw)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	if err != nil {
		var refusal *apiError
		if !errors.As(err, &refusal) {
			refusal = &apiError{500, "INTERNAL", "The local Earth Engine operation did not complete."}
		}
		w.WriteHeader(refusal.code)
		reply = object{"error": object{"code": refusal.code, "status": refusal.status, "message": refusal.message}}
	}
	_ = json.NewEncoder(w).Encode(reply)
}

// request is an authorized request to a served method.
type request struct {
	ctx   context.Context
	path  string // the name in the collection of the method
	query url.Values
	body  []byte
}

// method is a served method, as the discovery document of Google has it. The
// same path routes a request and describes the method to a client.
type method struct {
	id, verb, path string // path holds {+parameter}
	collection     string // of the resource that the parameter names, empty for the project
	permission     string
	query          []string // the query parameters it reads
	body           int64    // the most bytes of a body, 0 for none
	serve          func(*Engine, *request) (any, error)
	route          *regexp.Regexp // captures the project and the name in the collection
}

// parameter is the pattern of the resource in the path, with its two parts.
func (m *method) parameter() string {
	if m.collection == "" {
		return `projects/([^/]+)`
	}
	return `projects/([^/]+)/` + m.collection + `/(.*)`
}

// methods is in the order of the match: a custom verb before the plain name.
var methods []method

func init() {
	paging := []string{"pageSize", "pageToken"}
	listing := append(slices.Clone(paging), "view", "filter")
	methods = []method{
		{id: "projects.assets.create", verb: "POST", path: "v1/{+parent}/assets", permission: "assets.create", query: []string{"assetId", "overwrite"}, body: smallBody, serve: (*Engine).createAsset},
		{id: "projects.listAssets", verb: "GET", path: "v1/{+parent}:listAssets", permission: "assets.list", query: listing, serve: (*Engine).listAssets},
		{id: "projects.assets.listAssets", verb: "GET", path: "v1/{+parent}:listAssets", collection: "assets", permission: "assets.list", query: listing, serve: (*Engine).listAssets},
		{id: "projects.assets.getPixels", verb: "POST", path: "v1/{+name}:getPixels", collection: "assets", permission: "assets.get", body: smallBody, serve: (*Engine).getPixels},
		{id: "projects.assets.get", verb: "GET", path: "v1/{+name}", collection: "assets", permission: "assets.get", serve: (*Engine).getAsset},
		{id: "projects.assets.patch", verb: "PATCH", path: "v1/{+name}", collection: "assets", permission: "assets.update", body: smallBody, serve: (*Engine).patchAsset},
		{id: "projects.assets.delete", verb: "DELETE", path: "v1/{+name}", collection: "assets", permission: "assets.delete", serve: (*Engine).deleteAsset},
		{id: "projects.image.import", verb: "POST", path: "v1/{+project}/image:import", permission: "imports.create", body: smallBody, serve: (*Engine).importImage},
		{id: "projects.image.computePixels", verb: "POST", path: "v1/{+project}/image:computePixels", permission: "computations.create", body: maxExpression, serve: (*Engine).computePixels},
		{id: "projects.value.compute", verb: "POST", path: "v1/{+project}/value:compute", permission: "computations.create", body: maxExpression, serve: (*Engine).computeValue},
		{id: "projects.algorithms.list", verb: "GET", path: "v1/{+parent}/algorithms", permission: "computations.create", serve: (*Engine).listAlgorithms},
		{id: "projects.operations.get", verb: "GET", path: "v1/{+name}", collection: "operations", permission: "operations.get", serve: (*Engine).getOperation},
		{id: "projects.operations.list", verb: "GET", path: "v1/{+name}/operations", permission: "operations.list", query: paging, serve: (*Engine).listOperations},
	}
	parameter := regexp.MustCompile(`\{\+\w+\}`)
	for i, m := range methods {
		at := parameter.FindStringIndex(m.path)
		methods[i].route = regexp.MustCompile("^" + regexp.QuoteMeta(m.path[:at[0]]) + m.parameter() + regexp.QuoteMeta(m.path[at[1]:]) + "$")
	}
}

// Methods returns the names of the served methods of earthengine.v1.
func Methods() []string {
	names := []string{}
	for _, m := range methods {
		names = append(names, m.id)
	}
	return names
}

const smallBody = 64 << 10

var (
	ungrouped  = strings.NewReplacer("(", "", ")", "")
	exports    = regexp.MustCompile(`:export$`)
	renderings = regexp.MustCompile(`/(?:maps|thumbnails|filmstripThumbnails|videoThumbnails|featureViews?|tables)(?:[/:]|$)`)
)

// match finds the served method of a request, its project and the name of its
// resource in the collection of the method. A path of no served method has a
// project only below projects/.
func match(verb, path string) (m *method, project, name string) {
	for i := range methods {
		if found := methods[i].route.FindStringSubmatch(path); methods[i].verb == verb && found != nil {
			return &methods[i], found[1], strings.Join(found[2:], "")
		}
	}
	rest, below := strings.CutPrefix(path, "v1/projects/")
	if !below {
		return nil, "", ""
	}
	project, _, inside := strings.Cut(rest, "/")
	if !inside { // A custom verb can follow the project.
		project, _, _ = strings.Cut(project, ":")
	}
	return nil, project, ""
}

func (e *Engine) handle(w http.ResponseWriter, r *http.Request) (any, error) {
	path := strings.TrimPrefix(r.URL.Path, Prefix)
	subject, known := e.config.Subject(r.Context())
	m, project, name := match(r.Method, path)
	if !known || subject != e.config.Owner || project != "" && project != e.config.Project {
		message := "The local project owner is required."
		if m != nil {
			w.Header().Set("X-Simulator-GCP-Permission", "earthengine."+m.permission)
			message = "Permission earthengine." + m.permission + " denied on the project: " + message
		}
		return nil, &apiError{403, "PERMISSION_DENIED", message}
	}
	switch {
	case m != nil:
	case r.Method == http.MethodGet && path == "$discovery/rest":
		return e.discovery(r), nil
	case exports.MatchString(path):
		return nil, unserved("The simulator does not export. image:computePixels returns pixels and value:compute a value.")
	case renderings.MatchString(path):
		return nil, unserved("The simulator renders no maps, tiles, thumbnails, videos or tables. image:computePixels returns the values of pixels.")
	default:
		return nil, unserved("The simulator does not serve this Earth Engine method.")
	}
	q := &request{ctx: r.Context(), path: name}
	var err error
	if q.query, err = readQuery(r, m.query); err != nil {
		return nil, err
	}
	if q.body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, m.body)); err != nil {
		return nil, invalid("The request body is larger than " + strconv.FormatInt(m.body, 10) + " bytes or could not be read.")
	}
	if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); m.body > 0 && (err != nil || kind != "application/json") {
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
		if len(given) != 1 || !common && !slices.Contains(known, name) {
			return nil, invalid("Query parameter " + strconv.Quote(name[:min(len(name), 64)]) + " is repeated or not supported by this method of the simulator.")
		}
	}
	return values, nil
}

// decode reads a message of the API into target, a pointer to a struct.
func decode(raw []byte, name string, target any) error {
	const why = "the simulator serves a part of the API and does not read this member."
	err := jsonwire.ShapeOf(reflect.TypeOf(target).Elem()).Decode(bytes.TrimSpace(raw), name, why, target)
	var refusal jsonwire.Refusal
	if errors.As(err, &refusal) {
		return invalid(string(refusal))
	}
	return err
}

// page reads the size of a page and what the page before it ended with, which
// is empty for the first page. A token belongs to its list. The reader is the
// owner, so a changed token shows nothing new.
func (q *request) page(list string, most int) (size int, last string, err error) {
	size = most
	if text := q.query.Get("pageSize"); text != "" {
		n, err := strconv.Atoi(text)
		if err != nil || n < 0 {
			return 0, "", invalid("pageSize must be a whole number that is not negative.")
		}
		if n > 0 {
			size = min(n, most)
		}
	}
	if text := q.query.Get("pageToken"); text != "" {
		raw, err := base64.RawURLEncoding.DecodeString(text)
		after, same := strings.CutPrefix(string(raw), list+"\n")
		if err != nil || !same || after == "" {
			return 0, "", invalid("The page token is not one of this list.")
		}
		last = after
	}
	return size, last, nil
}

func pageToken(list, last string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(list + "\n" + last))
}

// discovery describes the served methods in the form of a Google discovery
// document. The official Python client reads it before its first call. A client
// sends and gets plain JSON objects; only the token of a next page is declared,
// because the client makes the calls for more pages from it.
func (e *Engine) discovery(r *http.Request) object {
	document := object{"kind": "discovery#restDescription", "discoveryVersion": "v1", "id": "earthengine:v1", "name": "earthengine", "version": "v1", "protocol": "rest",
		"title": "Earth Engine methods of the simulator", "description": "Written by the simulator from the methods that it serves. It is not the document of Google.",
		"rootUrl": "http://" + r.Host + "/", "servicePath": strings.TrimPrefix(e.config.Endpoint, "/") + "/", "batchPath": "batch",
		"parameters": object{"alt": object{"type": "string", "location": "query", "enum": []string{"json"}, "default": "json"}, "prettyPrint": object{"type": "boolean", "location": "query"}},
		"schemas": object{"Message": object{"id": "Message", "type": "object", "additionalProperties": object{"type": "any"}},
			"Page": object{"id": "Page", "type": "object", "properties": object{"nextPageToken": object{"type": "string"}}, "additionalProperties": object{"type": "any"}}}, "resources": object{}}
	for _, m := range methods {
		_, name, _ := strings.Cut(m.path, "{+")
		name, _, _ = strings.Cut(name, "}")
		parameters := object{name: object{"type": "string", "location": "path", "required": true, "pattern": "^" + ungrouped.Replace(m.parameter()) + "$"}}
		for _, key := range m.query {
			parameters[key] = object{"type": "string", "location": "query"}
		}
		description := object{"id": "earthengine." + m.id, "httpMethod": m.verb, "path": m.path, "parameters": parameters, "parameterOrder": []string{name}, "response": object{"$ref": "Message"}}
		if slices.Contains(m.query, "pageToken") {
			description["response"] = object{"$ref": "Page"}
		}
		if m.body > 0 {
			description["request"] = object{"$ref": "Message"}
		}
		at := document
		steps := strings.Split(m.id, ".")
		for _, step := range steps[:len(steps)-1] {
			at = child(child(at, "resources"), step)
		}
		child(at, "methods")[steps[len(steps)-1]] = description
	}
	return document
}

// child returns the object at key of parent, which it adds if there is none.
func child(parent object, key string) object {
	if _, exists := parent[key]; !exists {
		parent[key] = object{}
	}
	return parent[key].(object)
}
