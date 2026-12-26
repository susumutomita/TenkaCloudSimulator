// Package secretmanager serves bounded native subsets of the Secret Manager v1
// API and of the Parameter Manager v1 API, which puts secrets into its values.
// Values are plaintext in the state file, as in the Secrets Manager of AWS here,
// and leave the file when their version is destroyed or deleted.
package secretmanager

import (
	"context"
	"database/sql"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/material"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// The provider-relative paths of the two APIs.
const (
	Prefix          = "/secretmanager/v1/"
	ParameterPrefix = "/parametermanager/v1/"
)

// Documented limits: https://docs.cloud.google.com/secret-manager/quotas, the
// reference of Secret and the pages of the features.
const (
	maxValue          = 64 << 10
	maxParameterValue = 1 << 20
	maxReferences     = 15 // to secrets in one version of a parameter
	maxAliases        = 50
	maxAnnotations    = 16 << 10
	minExpiry         = time.Minute
	minDestroyDelay   = 24 * time.Hour
	maxDestroyDelay   = 1000 * 24 * time.Hour
)

// Local bounds.
const (
	maxSecrets       = 100
	maxParameters    = 100
	maxValues        = 100      // versions of one secret, or of one parameter, with a value
	maxBytes         = 64 << 20 // of all values of secrets, and the same of parameters
	keptNumbers      = 1000     // behind the newest version of a secret, in which its destroyed versions stay listed
	maxPage          = 1000
	maxMetadataBody  = 256 << 10
	maxValueBody     = 128 << 10 // maxValue in base64
	maxParameterBody = 3 << 19   // maxParameterValue in base64
)

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Regions        []string // where secrets can be besides the global ones
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
}

// Engine serves both APIs.
type Engine struct {
	db         *sql.DB
	config     Config
	secrets    rest.API
	parameters rest.API
}

var (
	secretID    = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,255}$`)
	parameterID = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_-]{0,62}$`)
	aliasID     = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,62}$`)
	numberID    = regexp.MustCompile(`^[1-9][0-9]{0,8}$`)
)

// latest names the version of a secret or a parameter that was made last.
const latest = "latest"

// New prepares the tables and destroys what became due while the simulator did
// not run.
func New(db *sql.DB, config Config) (*Engine, error) {
	if config.Now == nil {
		config.Now = time.Now
	}
	e := &Engine{db: db, config: config}
	common := rest.Config{Project: config.Project, Owner: config.Owner, Locations: config.Regions, Subject: config.Subject, Now: config.Now}
	e.secrets = rest.API{Name: "Secret Manager", Prefix: Prefix, Config: common, Methods: e.secretMethods(), Unserved: map[string]string{},
		ValidID: func(collection, id string) bool {
			if collection == "versions" {
				return len(id) <= 63 && (numberID.MatchString(id) || aliasID.MatchString(id))
			}
			return len(id) <= 255 && secretID.MatchString(id)
		}}
	for _, base := range []string{"secrets", "locations/*/secrets"} {
		for _, verb := range []string{"enableManagedRotation", "rotateSecret"} {
			e.secrets.Unserved["POST "+base+"/*:"+verb] = "The simulator does not serve managed rotation: it changes the password of a Cloud SQL user, which the simulator does not run."
		}
	}
	common.Locations = append([]string{"global"}, config.Regions...)
	e.parameters = rest.API{Name: "Parameter Manager", Prefix: ParameterPrefix, Config: common, Methods: e.parameterMethods(),
		ValidID: func(_, id string) bool { return len(id) <= 63 && parameterID.MatchString(id) }}
	for _, api := range []*rest.API{&e.secrets, &e.parameters} {
		if err := api.Check(); err != nil {
			return nil, err
		}
	}
	return e, material.Transact(context.Background(), db, func(tx *sql.Tx) error {
		if _, err := tx.Exec(schema); err != nil {
			return err
		}
		return e.settle(tx)
	})
}

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.EscapedPath(), ParameterPrefix) {
		e.parameters.ServeHTTP(w, r)
		return
	}
	e.secrets.ServeHTTP(w, r)
}

// Methods lists the served methods of Secret Manager and of Parameter Manager.
func Methods() (secrets, parameters []string) {
	e := &Engine{}
	first, second := rest.API{Methods: e.secretMethods()}, rest.API{Methods: e.parameterMethods()}
	return slices.Compact(first.IDs()), slices.Compact(second.IDs())
}

// secretMethods has every method twice: for global secrets and for those of a
// region. A handler gets the location as the first ID, which is empty for global.
func (e *Engine) secretMethods() map[string]rest.Method {
	methods := map[string]rest.Method{}
	for _, base := range []string{"", "locations/*/"} {
		add := func(key, id, permission string, body int64, serve func(*rest.Request) (any, error), query ...string) {
			verb, path, _ := strings.Cut(key, " ")
			handler := serve
			if base == "" {
				handler = func(q *rest.Request) (any, error) {
					q.IDs = append([]string{""}, q.IDs...)
					return serve(q)
				}
			}
			methods[verb+" "+base+path] = rest.Method{ID: "projects." + strings.ReplaceAll(base, "/*/", ".") + id, Permission: "secretmanager." + permission,
				Body: body, Serve: handler, Query: query}
		}
		add("POST secrets", "secrets.create", "secrets.create", maxMetadataBody, e.createSecret, "secretId")
		add("GET secrets/*", "secrets.get", "secrets.get", 0, e.getSecret)
		add("GET secrets", "secrets.list", "secrets.list", 0, e.listSecrets, "pageSize", "pageToken")
		add("PATCH secrets/*", "secrets.patch", "secrets.update", maxMetadataBody, e.patchSecret, "updateMask")
		add("DELETE secrets/*", "secrets.delete", "secrets.delete", 0, e.deleteSecret, "etag")
		add("POST secrets/*:addVersion", "secrets.addVersion", "versions.add", maxValueBody, e.addVersion)
		add("GET secrets/*/versions/*:access", "secrets.versions.access", "versions.access", 0, e.accessVersion)
		add("GET secrets/*/versions/*", "secrets.versions.get", "versions.get", 0, e.getVersion)
		add("GET secrets/*/versions", "secrets.versions.list", "versions.list", 0, e.listVersions, "pageSize", "pageToken")
		add("POST secrets/*/versions/*:enable", "secrets.versions.enable", "versions.enable", maxMetadataBody, e.enableVersion)
		add("POST secrets/*/versions/*:disable", "secrets.versions.disable", "versions.disable", maxMetadataBody, e.disableVersion)
		add("POST secrets/*/versions/*:destroy", "secrets.versions.destroy", "versions.destroy", maxMetadataBody, e.destroyVersion)
	}
	return methods
}

func (e *Engine) parameterMethods() map[string]rest.Method {
	const all, versions = "locations/*/parameters", "locations/*/parameters/*/versions"
	method := func(id, permission string, body int64, serve func(*rest.Request) (any, error), query ...string) rest.Method {
		return rest.Method{ID: "projects.locations.parameters." + id, Permission: "parametermanager." + permission, Body: body, Serve: serve, Query: query}
	}
	return map[string]rest.Method{
		"POST " + all:                   method("create", "parameters.create", maxMetadataBody, e.createParameter, "parameterId"),
		"GET " + all + "/*":             method("get", "parameters.get", 0, e.getParameter),
		"GET " + all:                    method("list", "parameters.list", 0, e.listParameters, "pageSize", "pageToken"),
		"PATCH " + all + "/*":           method("patch", "parameters.update", maxMetadataBody, e.patchParameter, "updateMask"),
		"DELETE " + all + "/*":          method("delete", "parameters.delete", 0, e.deleteParameter),
		"POST " + versions:              method("versions.create", "parameterVersions.create", maxParameterBody, e.createParameterVersion, "parameterVersionId"),
		"GET " + versions + "/*":        method("versions.get", "parameterVersions.get", 0, e.getParameterVersion, "view"),
		"GET " + versions:               method("versions.list", "parameterVersions.list", 0, e.listParameterVersions, "pageSize", "pageToken"),
		"PATCH " + versions + "/*":      method("versions.patch", "parameterVersions.update", maxMetadataBody, e.patchParameterVersion, "updateMask"),
		"DELETE " + versions + "/*":     method("versions.delete", "parameterVersions.delete", 0, e.deleteParameterVersion),
		"GET " + versions + "/*:render": method("versions.render", "parameterVersions.render", 0, e.renderParameterVersion),
	}
}
