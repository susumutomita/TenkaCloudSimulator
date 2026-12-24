// Package bigtable serves a bounded native subset of the Bigtable Admin API v2
// and of the REST mapping of the Bigtable Data API v2. Instances, clusters and
// app profiles are configuration: no node runs and nothing is replicated.
// Tables hold real rows. The gRPC protocol of the Data API is not served.
package bigtable

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

// The provider-relative paths of the two APIs are named after their hosts.
const (
	AdminPrefix = "/bigtableadmin/v2/"
	DataPrefix  = "/bigtable/v2/"
)

// Local bounds of a request.
const (
	maxAdminBody = 64 << 10
	maxDataBody  = 1 << 20
	maxPage      = 100 // resources in a page of a list, also the default
)

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Zones          []string // the zones that a cluster can name
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
}

// Engine serves the two APIs.
type Engine struct {
	db     *sql.DB
	config Config
	// changes is held by one changing request at a time. It keeps a row the
	// same from its reading to its writing, with no transaction open while a
	// filter or a mutation is worked out.
	changes sync.Mutex
}

func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil || config.Project == "" || config.Owner == "" || len(config.Zones) == 0 || config.Subject == nil {
		return nil, errors.New("Bigtable requires a database, project, owner, zones and authenticated subject")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	_, err := db.Exec(schema)
	return &Engine{db: db, config: config}, err
}

// code is a canonical status: its number in gRPC, in HTTP, and its name.
type code struct {
	grpc, http int
	name       string
}

type apiError struct {
	code
	message string
}

func (e *apiError) Error() string { return e.message }

func invalid(message string) error { return &apiError{code{3, 400, "INVALID_ARGUMENT"}, message} }
func notFound(what string) error {
	return &apiError{code{5, 404, "NOT_FOUND"}, what + " was not found."}
}
func alreadyExists(name string) error {
	return &apiError{code{6, 409, "ALREADY_EXISTS"}, name + " already exists."}
}
func denied(message string) error { return &apiError{code{7, 403, "PERMISSION_DENIED"}, message} }
func exhausted(message string) error {
	return &apiError{code{8, 429, "RESOURCE_EXHAUSTED"}, message}
}
func failedPrecondition(message string) error {
	return &apiError{code{9, 400, "FAILED_PRECONDITION"}, message}
}

// refusalOf is the error that the caller sees.
func refusalOf(err error) *apiError {
	var refusal *apiError
	var wire jsonwire.Refusal
	switch {
	case errors.As(err, &refusal):
	case errors.As(err, &wire):
		return refusalOf(invalid(string(wire)))
	default:
		return &apiError{code{13, 500, "INTERNAL"}, "The local Bigtable operation did not complete."}
	}
	return refusal
}

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply, err := e.handle(w, r)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err != nil {
		refusal := refusalOf(err)
		w.WriteHeader(refusal.http)
		reply = map[string]any{"error": map[string]any{"code": refusal.http, "status": refusal.name, "message": refusal.message}}
	}
	_ = json.NewEncoder(w).Encode(reply)
}

// request is an authorized request to a served method.
type request struct {
	ctx   context.Context
	name  string // the resource or the parent in the path, without the project
	query url.Values
	body  []byte
}

type handler func(*Engine, *request) (any, error)

// method is a served method with the IAM permissions that Google names for it.
type method struct {
	name, permission string
	query            []string // the query parameters it reads
	limit            int64    // of the body; 0 if it has none
	changes          bool
	serve            handler
}

// methods holds the served methods by their HTTP method and path.
var methods = map[string]method{
	"POST bigtableadmin/v2/projects/*/instances":                                 {"projects.instances.create", "bigtable.instances.create, bigtable.clusters.create", nil, maxAdminBody, true, taking((*Engine).createInstance)},
	"GET bigtableadmin/v2/projects/*/instances":                                  {"projects.instances.list", "bigtable.instances.list", unpaged, 0, false, listAll[instance]("instances")},
	"GET bigtableadmin/v2/projects/*/instances/*":                                {"projects.instances.get", "bigtable.instances.get", nil, 0, false, get[instance]},
	"PATCH bigtableadmin/v2/projects/*/instances/*":                              {"projects.instances.partialUpdateInstance", "bigtable.instances.update", masked, maxAdminBody, true, taking((*Engine).patchInstance)},
	"DELETE bigtableadmin/v2/projects/*/instances/*":                             {"projects.instances.delete", "bigtable.instances.delete", nil, 0, true, (*Engine).deleteInstance},
	"POST bigtableadmin/v2/projects/*/instances/*/clusters":                      {"projects.instances.clusters.create", "bigtable.clusters.create", []string{"clusterId"}, maxAdminBody, true, taking((*Engine).createCluster)},
	"GET bigtableadmin/v2/projects/*/instances/*/clusters":                       {"projects.instances.clusters.list", "bigtable.clusters.list", unpaged, 0, false, listAll[cluster]("clusters")},
	"GET bigtableadmin/v2/projects/*/instances/*/clusters/*":                     {"projects.instances.clusters.get", "bigtable.clusters.get", nil, 0, false, get[cluster]},
	"PATCH bigtableadmin/v2/projects/*/instances/*/clusters/*":                   {"projects.instances.clusters.partialUpdateCluster", "bigtable.clusters.update", masked, maxAdminBody, true, taking((*Engine).patchCluster)},
	"DELETE bigtableadmin/v2/projects/*/instances/*/clusters/*":                  {"projects.instances.clusters.delete", "bigtable.clusters.delete", nil, 0, true, (*Engine).deleteCluster},
	"POST bigtableadmin/v2/projects/*/instances/*/appProfiles":                   {"projects.instances.appProfiles.create", "bigtable.appProfiles.create", []string{"appProfileId", "ignoreWarnings"}, maxAdminBody, true, taking((*Engine).createAppProfile)},
	"GET bigtableadmin/v2/projects/*/instances/*/appProfiles":                    {"projects.instances.appProfiles.list", "bigtable.appProfiles.list", paged, 0, false, (*Engine).listAppProfiles},
	"GET bigtableadmin/v2/projects/*/instances/*/appProfiles/*":                  {"projects.instances.appProfiles.get", "bigtable.appProfiles.get", nil, 0, false, get[appProfile]},
	"PATCH bigtableadmin/v2/projects/*/instances/*/appProfiles/*":                {"projects.instances.appProfiles.patch", "bigtable.appProfiles.update", append(masked, "ignoreWarnings"), maxAdminBody, true, taking((*Engine).patchAppProfile)},
	"DELETE bigtableadmin/v2/projects/*/instances/*/appProfiles/*":               {"projects.instances.appProfiles.delete", "bigtable.appProfiles.delete", []string{"ignoreWarnings"}, 0, true, (*Engine).deleteAppProfile},
	"POST bigtableadmin/v2/projects/*/instances/*/tables":                        {"projects.instances.tables.create", "bigtable.tables.create", nil, maxAdminBody, true, taking((*Engine).createTable)},
	"GET bigtableadmin/v2/projects/*/instances/*/tables":                         {"projects.instances.tables.list", "bigtable.tables.list", append(paged, "view"), 0, false, (*Engine).listTables},
	"GET bigtableadmin/v2/projects/*/instances/*/tables/*":                       {"projects.instances.tables.get", "bigtable.tables.get", []string{"view"}, 0, false, (*Engine).getTable},
	"PATCH bigtableadmin/v2/projects/*/instances/*/tables/*":                     {"projects.instances.tables.patch", "bigtable.tables.update", append(masked, "ignoreWarnings"), maxAdminBody, true, taking((*Engine).patchTable)},
	"DELETE bigtableadmin/v2/projects/*/instances/*/tables/*":                    {"projects.instances.tables.delete", "bigtable.tables.delete", nil, 0, true, (*Engine).deleteTable},
	"POST bigtableadmin/v2/projects/*/instances/*/tables/*:modifyColumnFamilies": {"projects.instances.tables.modifyColumnFamilies", "bigtable.tables.update", nil, maxAdminBody, true, taking((*Engine).modifyColumnFamilies)},
	"POST bigtableadmin/v2/projects/*/instances/*/tables/*:dropRowRange":         {"projects.instances.tables.dropRowRange", "bigtable.tables.mutateRows", nil, maxAdminBody, true, taking((*Engine).dropRowRange)},
	"GET bigtableadmin/v2/operations/projects/*/operations":                      {"operations.projects.operations.list", "", paged, 0, false, (*Engine).listOperations},
	"GET bigtableadmin/v2/operations/projects/*/instances/*/operations/*":        {"operations.get", "", nil, 0, false, (*Engine).getOperation},

	"POST bigtable/v2/projects/*/instances/*/tables/*:readRows":           {"projects.instances.tables.readRows", "bigtable.tables.readRows", nil, maxDataBody, false, taking((*Engine).readRows)},
	"GET bigtable/v2/projects/*/instances/*/tables/*:sampleRowKeys":       {"projects.instances.tables.sampleRowKeys", "bigtable.tables.sampleRowKeys", []string{"appProfileId"}, 0, false, (*Engine).sampleRowKeys},
	"POST bigtable/v2/projects/*/instances/*/tables/*:mutateRow":          {"projects.instances.tables.mutateRow", "bigtable.tables.mutateRows", nil, maxDataBody, true, taking((*Engine).mutateRow)},
	"POST bigtable/v2/projects/*/instances/*/tables/*:mutateRows":         {"projects.instances.tables.mutateRows", "bigtable.tables.mutateRows", nil, maxDataBody, true, taking((*Engine).mutateRows)},
	"POST bigtable/v2/projects/*/instances/*/tables/*:checkAndMutateRow":  {"projects.instances.tables.checkAndMutateRow", "bigtable.tables.readRows, bigtable.tables.mutateRows", nil, maxDataBody, true, taking((*Engine).checkAndMutateRow)},
	"POST bigtable/v2/projects/*/instances/*/tables/*:readModifyWriteRow": {"projects.instances.tables.readModifyWriteRow", "bigtable.tables.readRows, bigtable.tables.mutateRows", nil, maxDataBody, true, taking((*Engine).readModifyWriteRow)},
}

var (
	paged   = []string{"pageSize", "pageToken"}
	unpaged = paged[1:] // The reference calls pageToken unused and ignored here.
	masked  = []string{"updateMask"}
)

// Methods returns the names of the served methods of the API with that prefix.
func Methods(prefix string) []string {
	names := []string{}
	for path, m := range maps.All(methods) {
		if strings.Contains(path, " "+prefix[1:]) {
			names = append(names, m.name)
		}
	}
	slices.Sort(names)
	return names
}

func (e *Engine) handle(w http.ResponseWriter, r *http.Request) (any, error) {
	unknown := &apiError{code{12, 501, "UNIMPLEMENTED"}, "The simulator does not serve this Bigtable method."}
	parts := strings.Split(r.URL.EscapedPath(), "/")
	if len(parts) < 5 {
		return nil, unknown
	}
	key, parts := r.Method+" "+parts[1]+"/"+parts[2], parts[3:]
	if parts[0] == "operations" {
		key, parts = key+"/operations", parts[1:]
	}
	for i, part := range parts {
		if key += "/"; i%2 == 0 {
			key += part
			continue
		}
		id, verb, custom := strings.Cut(part, ":")
		if key += "*"; custom {
			key += ":" + verb
		}
		var err error
		if parts[i], err = url.PathUnescape(id); err != nil || strings.Contains(parts[i], "/") {
			return nil, unknown
		}
	}
	m, served := methods[key]
	if !served {
		return nil, unknown
	}
	// The owner of the configured project holds every permission of it, any
	// other identity none.
	w.Header().Set("X-Simulator-GCP-Permission", m.permission)
	if subject, ok := e.config.Subject(r.Context()); !ok || subject != e.config.Owner || parts[1] != e.config.Project {
		return nil, denied("The caller needs " + cmp.Or(m.permission, "access") + " on the project. Only the owner of the local project has its permissions.")
	}
	q := &request{ctx: r.Context(), name: strings.Join(parts[2:len(parts)/2*2], "/")}
	var err error
	if q.query, err = readQuery(r, m.query); err != nil {
		return nil, err
	}
	limit := max(m.limit, 1<<10)
	if q.body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, limit)); err != nil {
		return nil, invalid("The request body is larger than " + strconv.FormatInt(limit>>10, 10) + " KiB or could not be read.")
	}
	if q.body = bytes.TrimSpace(q.body); len(q.body) > 0 {
		if m.limit == 0 {
			return nil, invalid("The request body must be empty.")
		}
		if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || kind != "application/json" {
			return nil, invalid("The request body must be application/json.")
		}
	}
	if m.changes {
		e.changes.Lock()
		defer e.changes.Unlock()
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
			return nil, invalid("Query parameter " + strconv.Quote(name) + " is repeated or not supported by this method of the simulator.")
		}
	}
	return values, nil
}

// unread completes the refusal of a member.
const unread = "the simulator reads only the members in its Bigtable API reference."

// taking is a method that reads its body as a T.
func taking[T any](serve func(*Engine, *request, T) (any, error)) handler {
	shape := jsonwire.ShapeOf(reflect.TypeFor[T]())
	return func(e *Engine, q *request) (any, error) {
		if len(q.body) == 0 {
			q.body = []byte("{}")
		}
		var message T
		if err := shape.Decode(q.body, "request", unread, &message); err != nil {
			return nil, err
		}
		return serve(e, q, message)
	}
}

// same refuses a message that names another resource than the path.
func same(member, given, path string) error {
	if given != "" && given != path {
		return invalid(member + " must be " + path + ", as in the path, or absent.")
	}
	return nil
}

// byID is a map of messages. Each one is checked like the request itself.
type byID[T any] map[string]T

func (m *byID[T]) UnmarshalJSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	open, err := d.Token()
	if err != nil || open == nil {
		return err
	}
	if open != json.Delim('{') {
		return jsonwire.Refusal("clusters, columnFamilies and labels must be JSON objects.")
	}
	shape := jsonwire.ShapeOf(reflect.TypeFor[T]())
	for *m = (byID[T]{}); d.More(); {
		id, _ := d.Token()
		name, _ := id.(string)
		var one json.RawMessage
		if err := d.Decode(&one); err != nil {
			return err
		}
		if _, twice := (*m)[name]; twice || string(one) == "null" {
			return jsonwire.Refusal(strconv.Quote(name) + " appears twice or is null.")
		}
		var message T
		if err := shape.Decode(one, name, unread, &message); err != nil {
			return err
		}
		(*m)[name] = message
	}
	return nil
}

// page is a position in one list. Its token holds the last returned key; the
// reader is the owner, so a changed token shows nothing new.
type page struct {
	size        int
	list, after string
}

func (q *request) page(kind string) (page, error) {
	p := page{size: maxPage, list: q.name + "/" + kind + "\n"}
	if text := q.query.Get("pageSize"); text != "" {
		size, err := strconv.ParseInt(text, 10, 32)
		if err != nil || size < 0 {
			return p, invalid("Invalid pageSize.")
		}
		if size > 0 {
			p.size = min(int(size), maxPage)
		}
	}
	if text := q.query.Get("pageToken"); text != "" {
		raw, err := base64.RawURLEncoding.DecodeString(text)
		key, own := strings.CutPrefix(string(raw), p.list)
		if err != nil || !own || key == "" {
			return p, invalid("Invalid page token for this list.")
		}
		p.after = key
	}
	return p, nil
}

func (p page) next(key string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(p.list + key))
}
