// Package apigateway serves the API Gateway API v1 and the gateways themselves.
// A gateway relays, inside the process, to the Cloud Run services and the App
// Engine application of the same project. It sends nothing out.
package apigateway

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/regional"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	// Prefix is the provider-relative path of the API.
	Prefix = "/apigateway/v1/"
	// ServePrefix begins the path of a gateway: the rest is its host name and a path.
	ServePrefix = "/gateway.dev/"
)

// The first three are limits of Google Cloud.
const (
	maxAPIs     = 50
	maxConfigs  = 100 // of an API
	maxGateways = 50  // of a region
	maxStored   = 16 << 20
	maxDisplay  = 256
	// The document is in Base64 and has room for texts that JSON writes with six bytes for one.
	maxConfigBody = 256 << 10
	maxBody       = 128 << 10
)

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, ProjectNumber, Owner string
	Regions                       []string
	Subject                       func(context.Context) (string, bool)
	Now                           func() time.Time
	// Backend returns the handler that serves a host of the project, and the
	// path at which it finds that host. It returns nil for any other host.
	Backend func(host string) (http.Handler, string)
}

// Engine serves the API and the gateways.
type Engine struct {
	config Config
	region *regional.Service
	api    *rest.API
}

// parent is empty, or the ID of the API of a config. used is, for a gateway,
// the API and the config, with a slash between them.
const schema = `CREATE TABLE IF NOT EXISTS gcp_apigateway_resources(project TEXT NOT NULL, kind TEXT NOT NULL, location TEXT NOT NULL, parent TEXT NOT NULL, id TEXT NOT NULL,
 used TEXT NOT NULL, body TEXT NOT NULL, document BLOB, routes TEXT NOT NULL, PRIMARY KEY(project, kind, location, parent, id))`

func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil || config.Backend == nil || config.ProjectNumber == "" || len(config.Regions) == 0 {
		return nil, errors.New("API Gateway requires a database, project number, regions and backends")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	common := rest.Config{Project: config.Project, Owner: config.Owner, Locations: append([]string{"global"}, config.Regions...), Subject: config.Subject, Now: config.Now}
	e := &Engine{config: config, region: &regional.Service{DB: db, Config: common, Name: "apigateway", Metadata: "google.cloud.apigateway.v1.OperationMetadata"}}
	page := []string{"pageSize", "pageToken"}
	e.api = &rest.API{Name: "API Gateway", Prefix: Prefix, Config: common, ValidID: validID, Methods: e.region.Methods(map[string]rest.Method{
		"POST locations/*/apis":               {ID: "projects.locations.apis.create", Permission: "apigateway.apis.create", Query: []string{"apiId"}, Body: maxBody, Serve: e.createAPI},
		"GET locations/*/apis":                {ID: "projects.locations.apis.list", Permission: "apigateway.apis.list", Query: page, Serve: e.list(apis, "apis")},
		"GET locations/*/apis/*":              {ID: "projects.locations.apis.get", Permission: "apigateway.apis.get", Serve: e.get(apis)},
		"PATCH locations/*/apis/*":            {ID: "projects.locations.apis.patch", Permission: "apigateway.apis.update", Query: []string{"updateMask"}, Body: maxBody, Serve: e.patch(apis)},
		"DELETE locations/*/apis/*":           {ID: "projects.locations.apis.delete", Permission: "apigateway.apis.delete", Serve: e.remove(apis)},
		"POST locations/*/apis/*/configs":     {ID: "projects.locations.apis.configs.create", Permission: "apigateway.apiconfigs.create", Query: []string{"apiConfigId"}, Body: maxConfigBody, Serve: e.createConfig},
		"GET locations/*/apis/*/configs":      {ID: "projects.locations.apis.configs.list", Permission: "apigateway.apiconfigs.list", Query: page, Serve: e.list(configs, "apiConfigs")},
		"GET locations/*/apis/*/configs/*":    {ID: "projects.locations.apis.configs.get", Permission: "apigateway.apiconfigs.get", Query: []string{"view"}, Serve: e.getConfig},
		"PATCH locations/*/apis/*/configs/*":  {ID: "projects.locations.apis.configs.patch", Permission: "apigateway.apiconfigs.update", Query: []string{"updateMask"}, Body: maxBody, Serve: e.patch(configs)},
		"DELETE locations/*/apis/*/configs/*": {ID: "projects.locations.apis.configs.delete", Permission: "apigateway.apiconfigs.delete", Serve: e.remove(configs)},
		"POST locations/*/gateways":           {ID: "projects.locations.gateways.create", Permission: "apigateway.gateways.create", Query: []string{"gatewayId"}, Body: maxBody, Serve: e.createGateway},
		"GET locations/*/gateways":            {ID: "projects.locations.gateways.list", Permission: "apigateway.gateways.list", Query: page, Serve: e.list(gateways, "gateways")},
		"GET locations/*/gateways/*":          {ID: "projects.locations.gateways.get", Permission: "apigateway.gateways.get", Serve: e.get(gateways)},
		"PATCH locations/*/gateways/*":        {ID: "projects.locations.gateways.patch", Permission: "apigateway.gateways.update", Query: []string{"updateMask"}, Body: maxBody, Serve: e.patch(gateways)},
		"DELETE locations/*/gateways/*":       {ID: "projects.locations.gateways.delete", Permission: "apigateway.gateways.delete", Serve: e.remove(gateways)},
	}), Unserved: map[string]string{
		"POST locations/*/operations/*:cancel": "Every operation of the simulator is done at once, so none can be cancelled.",
		"DELETE locations/*/operations/*":      "The simulator keeps the newest operations and deletes the others itself.",
	}}
	if err := e.api.Check(); err != nil {
		return nil, err
	}
	return e, e.region.Prepare(schema)
}

// Methods lists the served methods.
func (e *Engine) Methods() []string { return e.api.IDs() }

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, ServePrefix) {
		e.serve(w, r)
		return
	}
	e.api.ServeHTTP(w, r)
}

// The kinds of resources.
const (
	apis     = "Api"
	configs  = "ApiConfig"
	gateways = "Gateway"
)

type (
	state string
)

func (s *state) UnmarshalJSON(raw []byte) error {
	name, err := regional.Enum(raw, "state", "STATE_UNSPECIFIED", "CREATING", "ACTIVE", "FAILED", "DELETING", "UPDATING", "ACTIVATING")
	*s = state(name)
	return err
}

// resource is an Api, an ApiConfig or a Gateway. Which members a kind has is
// decided by the type that decodes a request.
type resource struct {
	Name            string      `json:"name,omitempty"`
	CreateTime      string      `json:"createTime,omitempty"`
	UpdateTime      string      `json:"updateTime,omitempty"`
	Labels          rest.Labels `json:"labels,omitempty"`
	DisplayName     string      `json:"displayName,omitempty"`
	State           state       `json:"state,omitempty"`
	ManagedService  string      `json:"managedService,omitempty"`
	ServiceConfigID string      `json:"serviceConfigId,omitempty"`
	APIConfig       string      `json:"apiConfig,omitempty"`
	DefaultHostname string      `json:"defaultHostname,omitempty"`
}

type configInput struct {
	Name             string            `json:"name,omitempty"`
	CreateTime       string            `json:"createTime,omitempty"`
	UpdateTime       string            `json:"updateTime,omitempty"`
	Labels           rest.Labels       `json:"labels,omitempty"`
	DisplayName      string            `json:"displayName,omitempty"`
	State            state             `json:"state,omitempty"`
	ServiceConfigID  string            `json:"serviceConfigId,omitempty"`
	OpenAPIDocuments []openAPIDocument `json:"openapiDocuments,omitempty"`
}

type openAPIDocument struct {
	Document file `json:"document,omitzero"`
}

type file struct {
	Path     string     `json:"path,omitempty"`
	Contents rest.Bytes `json:"contents,omitempty"`
}

const unknownMember = "The simulator has no service accounts, gRPC services or managed services of your own for a gateway."

var resourceID = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func validID(collection, id string) bool {
	switch collection {
	case "apis", "configs", "gateways":
		return len(id) <= 63 && resourceID.MatchString(id)
	case "operations":
		return regional.ValidOperation(id)
	}
	return false
}

// row is a stored resource with its place.
type row struct {
	resource
	kind, location, parent, id, used, routes string
	document                                 []byte
}

func (e *Engine) name(r *row) string {
	switch r.kind {
	case apis:
		return e.region.Resource(r.location, "apis", r.id)
	case configs:
		return e.region.Resource(r.location, "apis", r.parent) + "/configs/" + r.id
	}
	return e.region.Resource(r.location, "gateways", r.id)
}

// place reads where a resource is from the IDs of a path. The last ID is the
// one of the resource, or missing in a method of the collection.
func (e *Engine) place(kind string, ids []string) (row, error) {
	r := row{kind: kind, location: ids[0]}
	if (kind == gateways) == (r.location == "global") {
		return r, rest.Invalid("APIs and their configs are in the location global, and gateways in a region.")
	}
	ids = ids[1:]
	if kind == configs {
		r.parent, ids = ids[0], ids[1:]
	}
	if len(ids) > 0 {
		r.id = ids[0]
	}
	return r, nil
}

func (e *Engine) load(tx *sql.Tx, at row) (row, error) {
	var body string
	err := tx.QueryRow("SELECT used, body, routes, document FROM gcp_apigateway_resources WHERE project=? AND kind=? AND location=? AND parent=? AND id=?",
		e.config.Project, at.kind, at.location, at.parent, at.id).Scan(&at.used, &body, &at.routes, &at.document)
	if errors.Is(err, sql.ErrNoRows) {
		return at, rest.NotFound("Resource '%s' was not found.", e.name(&at))
	}
	if err != nil {
		return at, err
	}
	return at, json.Unmarshal([]byte(body), &at.resource)
}

func (e *Engine) save(tx *sql.Tx, r *row) error {
	body, err := json.Marshal(r.resource)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO gcp_apigateway_resources(project,kind,location,parent,id,used,body,document,routes) VALUES(?,?,?,?,?,?,?,?,?)
 ON CONFLICT(project,kind,location,parent,id) DO UPDATE SET used=excluded.used, body=excluded.body`, e.config.Project, r.kind, r.location, r.parent, r.id, r.used, string(body), r.document, r.routes); err != nil {
		return err
	}
	var stored int64
	if err := tx.QueryRow("SELECT TOTAL(length(CAST(body AS BLOB))+COALESCE(length(document),0)+length(CAST(routes AS BLOB))) FROM gcp_apigateway_resources WHERE project=?", e.config.Project).Scan(&stored); err != nil {
		return err
	}
	if stored > maxStored {
		return rest.Exhausted("The simulator keeps at most %d bytes of APIs, configs and gateways. Delete some configs.", maxStored)
	}
	return nil
}

func (e *Engine) done(tx *sql.Tx, r *row, verb, kind string, response any) (json.RawMessage, error) {
	return e.region.Done(tx, r.location, regional.Change{Verb: verb, Target: r.Name, Kind: kind, Response: response, More: map[string]any{"apiVersion": "v1", "requestedCancellation": false}})
}

// create stores a new resource. more completes it inside the transaction.
func (e *Engine) create(q *rest.Request, kind, parameter string, given resource, most int, more func(*sql.Tx, *row) error) (any, error) {
	r, err := e.place(kind, q.IDs)
	if err != nil {
		return nil, err
	}
	if r.id = q.Query.Get(parameter); !validID("apis", r.id) {
		return nil, rest.Invalid("%s is required and has at most 63 lowercase letters, digits and hyphens, begins with a letter and does not end with a hyphen.", parameter)
	}
	if err := display(given.DisplayName); err != nil {
		return nil, err
	}
	now := rest.Stamp(q.Now)
	r.resource = resource{Name: e.name(&r), CreateTime: now, UpdateTime: now, Labels: given.Labels, DisplayName: cmp.Or(given.DisplayName, r.id), State: "ACTIVE", APIConfig: given.APIConfig}
	var reply json.RawMessage
	err = e.region.Transact(q.Context, func(tx *sql.Tx) error {
		if _, err := e.load(tx, r); err == nil {
			return rest.Exists("Resource '%s' already exists.", r.Name)
		} else if !isNotFound(err) {
			return err
		}
		var count int
		if err := tx.QueryRow("SELECT COUNT(*) FROM gcp_apigateway_resources WHERE project=? AND kind=? AND location=? AND parent=?", e.config.Project, r.kind, r.location, r.parent).Scan(&count); err != nil {
			return err
		}
		if count >= most {
			return rest.Exhausted("The limit of %d resources of this kind is reached.", most)
		}
		if err := more(tx, &r); err != nil {
			return err
		}
		if err := e.save(tx, &r); err != nil {
			return err
		}
		reply, err = e.done(tx, &r, "create", "google.cloud.apigateway.v1."+kind, r.resource)
		return err
	})
	return reply, err
}

func isNotFound(err error) bool {
	var refusal *rest.Error
	return errors.As(err, &refusal) && refusal.Code == http.StatusNotFound
}

func display(name string) error {
	if len(name) > 4*maxDisplay || utf8.RuneCountInString(name) > maxDisplay {
		return rest.Invalid("displayName has more than %d characters, the limit of the simulator.", maxDisplay)
	}
	return nil
}

func (e *Engine) createAPI(q *rest.Request) (any, error) {
	given, err := decode(q, apis)
	if err != nil {
		return nil, err
	}
	if given.ManagedService != "" {
		return nil, rest.Invalid("managedService: %s", unknownMember)
	}
	return e.create(q, apis, "apiId", given, maxAPIs, func(_ *sql.Tx, r *row) error {
		r.ManagedService = fmt.Sprintf("%s-%s.apigateway.%s.cloud.goog", r.id, regional.Hex(13), e.config.Project)
		return nil
	})
}

func (e *Engine) createConfig(q *rest.Request) (any, error) {
	var given configInput
	if err := q.Decode("ApiConfig", unknownMember, &given); err != nil {
		return nil, err
	}
	if len(given.OpenAPIDocuments) != 1 {
		return nil, rest.Invalid("openapiDocuments must have one document.")
	}
	d := given.OpenAPIDocuments[0].Document
	if len(d.Path) > 255 || len(d.Contents) == 0 || len(d.Contents) > maxDocument {
		return nil, rest.Invalid("openapiDocuments[0].document needs contents of at most %d bytes, the limit of the simulator, and a path of at most 255.", maxDocument)
	}
	routes, err := read(d.Contents, e.unreachable)
	if err != nil {
		return nil, err
	}
	compiled, err := json.Marshal(routes)
	if err != nil {
		return nil, err
	}
	document, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	return e.create(q, configs, "apiConfigId", resource{Labels: given.Labels, DisplayName: given.DisplayName}, maxConfigs, func(tx *sql.Tx, r *row) error {
		if _, err := e.load(tx, row{kind: apis, location: r.location, id: r.parent}); err != nil {
			return err
		}
		r.document, r.routes, r.ServiceConfigID = document, string(compiled), fmt.Sprintf("%s-%s", r.id, regional.Hex(13))
		return nil
	})
}

// unreachable says why a gateway cannot send requests to a host.
func (e *Engine) unreachable(host string) string {
	if backend, _ := e.config.Backend(host); backend == nil {
		return "the simulator sends nothing out. A backend is a Cloud Run service or the App Engine application of the project, such as https://SERVICE-" + e.config.ProjectNumber + ".REGION.run.app or https://" + e.config.Project + ".appspot.com"
	}
	return ""
}

func (e *Engine) createGateway(q *rest.Request) (any, error) {
	given, err := decode(q, gateways)
	if err != nil {
		return nil, err
	}
	return e.create(q, gateways, "gatewayId", given, maxGateways, func(tx *sql.Tx, r *row) error {
		r.DefaultHostname = fmt.Sprintf("%s-%s.%s.gateway.dev", r.id, regional.Hex(8), regionCode(r.location))
		return e.bind(tx, r)
	})
}

// regionCode is the short name of a region in a host name, such as uc of us-central1.
func regionCode(region string) string {
	code := ""
	for _, part := range strings.Split(strings.TrimRight(region, "0123456789"), "-") {
		switch part {
		case "asia":
			code += "a"
		case "northeast":
			code += "n"
		default:
			code += part[:1]
		}
	}
	return code
}

// bind checks the config of a gateway and notes that it is in use.
func (e *Engine) bind(tx *sql.Tx, r *row) error {
	for _, project := range []string{e.config.Project, e.config.ProjectNumber} {
		parts := strings.Split(strings.TrimPrefix(r.APIConfig, "projects/"+project+"/locations/global/apis/"), "/")
		if len(parts) == 3 && parts[1] == "configs" && validID("apis", parts[0]) && validID("configs", parts[2]) {
			c, err := e.load(tx, row{kind: configs, location: "global", parent: parts[0], id: parts[2]})
			if isNotFound(err) {
				return rest.Invalid("apiConfig: %s", err.Error())
			}
			r.used, r.APIConfig = parts[0]+"/"+parts[2], c.Name
			return err
		}
	}
	return rest.Invalid("apiConfig must be projects/%s/locations/global/apis/API/configs/CONFIG.", e.config.Project)
}

// decode reads an Api or a Gateway.
func decode(q *rest.Request, kind string) (resource, error) {
	switch kind {
	case apis:
		var given struct {
			Name           string      `json:"name,omitempty"`
			CreateTime     string      `json:"createTime,omitempty"`
			UpdateTime     string      `json:"updateTime,omitempty"`
			Labels         rest.Labels `json:"labels,omitempty"`
			DisplayName    string      `json:"displayName,omitempty"`
			State          state       `json:"state,omitempty"`
			ManagedService string      `json:"managedService,omitempty"`
		}
		err := q.Decode("Api", unknownMember, &given)
		return resource{Labels: given.Labels, DisplayName: given.DisplayName, ManagedService: given.ManagedService}, err
	case configs:
		var given configInput
		err := q.Decode("ApiConfig", unknownMember, &given)
		return resource{Labels: given.Labels, DisplayName: given.DisplayName}, err
	}
	var given struct {
		Name            string      `json:"name,omitempty"`
		CreateTime      string      `json:"createTime,omitempty"`
		UpdateTime      string      `json:"updateTime,omitempty"`
		Labels          rest.Labels `json:"labels,omitempty"`
		DisplayName     string      `json:"displayName,omitempty"`
		APIConfig       string      `json:"apiConfig,omitempty"`
		State           state       `json:"state,omitempty"`
		DefaultHostname string      `json:"defaultHostname,omitempty"`
	}
	err := q.Decode("Gateway", unknownMember, &given)
	return resource{Labels: given.Labels, DisplayName: given.DisplayName, APIConfig: given.APIConfig}, err
}

// fields are what a patch can change. The others of a config are immutable.
var fields = map[string][]string{apis: {"displayName", "labels"}, configs: {"displayName", "labels"}, gateways: {"displayName", "labels", "apiConfig"}}

func (e *Engine) patch(kind string) func(*rest.Request) (any, error) {
	return func(q *rest.Request) (any, error) {
		at, err := e.place(kind, q.IDs)
		if err != nil {
			return nil, err
		}
		given, err := decode(q, kind)
		if err != nil {
			return nil, err
		}
		// Without a mask, a field changes when the message has it.
		mask := q.Query.Get("updateMask")
		if mask == "" {
			for _, field := range fields[kind] {
				if field == "displayName" && given.DisplayName != "" || field == "labels" && given.Labels != nil || field == "apiConfig" && given.APIConfig != "" {
					mask += "," + field
				}
			}
			mask = strings.TrimPrefix(mask, ",")
		}
		var reply json.RawMessage
		err = e.region.Transact(q.Context, func(tx *sql.Tx) error {
			r, err := e.load(tx, at)
			if err != nil {
				return err
			}
			var changed resource
			if err := rest.Merge(mask, fields[kind], &r.resource, &given, &changed); err != nil {
				return err
			}
			if err := display(changed.DisplayName); err != nil {
				return err
			}
			r.resource = changed
			r.UpdateTime = rest.Stamp(q.Now)
			if kind == gateways {
				if err := e.bind(tx, &r); err != nil {
					return err
				}
			}
			if err := e.save(tx, &r); err != nil {
				return err
			}
			reply, err = e.done(tx, &r, "update", "google.cloud.apigateway.v1."+kind, r.resource)
			return err
		})
		return reply, err
	}
}

func (e *Engine) one(q *rest.Request, kind string) (row, error) {
	at, err := e.place(kind, q.IDs)
	if err != nil {
		return at, err
	}
	err = e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		at, err = e.load(tx, at)
		return err
	})
	return at, err
}

func (e *Engine) get(kind string) func(*rest.Request) (any, error) {
	return func(q *rest.Request) (any, error) {
		r, err := e.one(q, kind)
		return r.resource, err
	}
}

func (e *Engine) getConfig(q *rest.Request) (any, error) {
	chosen, err := q.Enum("view", []string{"CONFIG_VIEW_UNSPECIFIED", "BASIC", "FULL"})
	if err != nil {
		return nil, err
	}
	r, err := e.one(q, configs)
	if err != nil || chosen != "FULL" {
		return r.resource, err
	}
	return struct {
		resource
		Documents []map[string]json.RawMessage `json:"openapiDocuments"`
	}{r.resource, []map[string]json.RawMessage{{"document": r.document}}}, nil
}

func (e *Engine) list(kind, member string) func(*rest.Request) (any, error) {
	return func(q *rest.Request) (any, error) {
		at, err := e.place(kind, q.IDs)
		if err != nil {
			return nil, err
		}
		if kind == configs {
			parent := *q
			parent.IDs = q.IDs[:2]
			if _, err := e.one(&parent, apis); err != nil {
				return nil, err
			}
		}
		rows, err := e.region.DB.QueryContext(q.Context, "SELECT body FROM gcp_apigateway_resources WHERE project=? AND kind=? AND location=? AND parent=? ORDER BY id", e.config.Project, kind, at.location, at.parent)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		all := []resource{}
		for rows.Next() {
			var body string
			var r resource
			if err := rows.Scan(&body); err != nil {
				return nil, err
			}
			if err := json.Unmarshal([]byte(body), &r); err != nil {
				return nil, err
			}
			all = append(all, r)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return rest.List(q, member, 100, all, func(r resource) string { return r.Name[strings.LastIndexByte(r.Name, '/')+1:] })
	}
}

func (e *Engine) remove(kind string) func(*rest.Request) (any, error) {
	return func(q *rest.Request) (any, error) {
		at, err := e.place(kind, q.IDs)
		if err != nil {
			return nil, err
		}
		var reply json.RawMessage
		err = e.region.Transact(q.Context, func(tx *sql.Tx) error {
			r, err := e.load(tx, at)
			if err != nil {
				return err
			}
			var needed bool
			switch kind {
			case apis:
				err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_apigateway_resources WHERE project=? AND kind=? AND parent=?)", e.config.Project, configs, r.id).Scan(&needed)
			case configs:
				err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_apigateway_resources WHERE project=? AND kind=? AND used=?)", e.config.Project, gateways, r.parent+"/"+r.id).Scan(&needed)
			}
			if err != nil {
				return err
			}
			if needed {
				return rest.FailedPrecondition("The resource is in use. Delete the configs of an API, and the gateways of a config, first.")
			}
			if _, err := tx.Exec("DELETE FROM gcp_apigateway_resources WHERE project=? AND kind=? AND location=? AND parent=? AND id=?", e.config.Project, kind, r.location, r.parent, r.id); err != nil {
				return err
			}
			reply, err = e.done(tx, &r, "delete", "google.protobuf.Empty", struct{}{})
			return err
		})
		return reply, err
	}
}
