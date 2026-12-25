// Package privateca serves a bounded native subset of the Certificate Authority
// Service v1 API. The certificates and revocation lists are real: any X.509 tool
// verifies them. The key of an authority is plaintext in the state file and
// leaves it when the authority is deleted for good.
package privateca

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

// Prefix is the provider-relative path of the API.
const Prefix = "/privateca/v1/"

// Documented limits: the reference of the messages and the pages about
// issuance policies, revocation and the deletion of authorities.
const (
	maxBackdate    = 48 * time.Hour
	gracePeriod    = 30 * 24 * time.Hour // of a deleted authority, and of one that is not activated
	crlLifetime    = 7 * 24 * time.Hour
	crlInterval    = 24 * time.Hour
	keptCRLs       = 100     // of one authority
	minRSABits     = 2048    // the documented default
	maxRSABits     = 8192    // local
	maxPublicBytes = 8 << 10 // of a public key in PEM; local
)

// Local bounds.
const (
	maxPools        = 10
	maxTemplates    = 50
	maxAuthorities  = 20 // and as many deleted ones that wait for the end of the grace period
	maxCertificates = 1000
	maxIssuedBytes  = 16 << 20 // of the certificates and what was asked for them
	keptLists       = 500      // revocation lists of all authorities
	maxChain        = 10
	keptOperations  = 100
	maxPage         = 100
	maxBody         = 64 << 10
)

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Locations      []string
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
}

// Engine serves the API.
type Engine struct {
	db     *sql.DB
	config Config
	api    rest.API
	line   material.Line
}

var validID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,63}$`)

// New prepares the tables and removes the authorities whose grace period ended
// while the simulator did not run.
func New(db *sql.DB, config Config) (*Engine, error) {
	if config.Now == nil {
		config.Now = time.Now
	}
	e := &Engine{db: db, config: config, line: material.NewLine()}
	e.api = rest.API{Name: "Certificate Authority Service", Prefix: Prefix, Methods: e.methods(),
		Config:   rest.Config{Project: config.Project, Owner: config.Owner, Locations: config.Locations, Subject: config.Subject, Now: config.Now},
		ValidID:  func(_, id string) bool { return len(id) <= 63 && validID.MatchString(id) },
		Unserved: map[string]string{"POST locations/*/operations/*:cancel": "Every operation of the simulator is done when it is returned."}}
	if err := e.api.Check(); err != nil {
		return nil, err
	}
	return e, material.Transact(context.Background(), db, func(tx *sql.Tx) error {
		if _, err := tx.Exec(schema); err != nil {
			return err
		}
		return e.settle(tx)
	})
}

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) { e.api.ServeHTTP(w, r) }

// Methods lists the served methods.
func Methods() []string {
	api := rest.API{Methods: (&Engine{}).methods()}
	return api.IDs()
}

const (
	pools        = "locations/*/caPools"
	authorities  = pools + "/*/certificateAuthorities"
	crls         = authorities + "/*/certificateRevocationLists"
	certificates = pools + "/*/certificates"
	templates    = "locations/*/certificateTemplates"
	operations   = "locations/*/operations"
)

func (e *Engine) methods() map[string]rest.Method {
	read := func(id, permission string, serve func(*rest.Request) (any, error), query ...string) rest.Method {
		return rest.Method{ID: "projects.locations." + id, Permission: "privateca." + permission, Serve: serve, Query: query}
	}
	write := func(id, permission string, serve func(*rest.Request) (any, error), query ...string) rest.Method {
		m := read(id, permission, serve, query...)
		m.Body = maxBody
		return m
	}
	const authority, crl, certificate = "caPools.certificateAuthorities.", "caPools.certificateAuthorities.certificateRevocationLists.", "caPools.certificates."
	const update = "certificateAuthorities.update"
	return map[string]rest.Method{
		"POST " + pools:                     write("caPools.create", "caPools.create", e.create(poolKind), "caPoolId"),
		"GET " + pools + "/*":               read("caPools.get", "caPools.get", e.get(poolKind)),
		"GET " + pools:                      read("caPools.list", "caPools.list", e.list(poolKind), "pageSize", "pageToken"),
		"PATCH " + pools + "/*":             write("caPools.patch", "caPools.update", e.patch(poolKind), "updateMask"),
		"DELETE " + pools + "/*":            read("caPools.delete", "caPools.delete", e.remove(poolKind), "ignoreDependentResources"),
		"POST " + pools + "/*:fetchCaCerts": write("caPools.fetchCaCerts", "caPools.get", e.fetchCaCerts),

		"POST " + authorities:                 write(authority+"create", "certificateAuthorities.create", e.createAuthority, "certificateAuthorityId"),
		"GET " + authorities + "/*":           read(authority+"get", "certificateAuthorities.get", e.getAuthority),
		"GET " + authorities:                  read(authority+"list", "certificateAuthorities.list", e.listAuthorities, "pageSize", "pageToken"),
		"GET " + authorities + "/*:fetch":     read(authority+"fetch", "certificateAuthorities.get", e.fetchRequest),
		"PATCH " + authorities + "/*":         write(authority+"patch", update, e.patchAuthority, "updateMask"),
		"POST " + authorities + "/*:activate": write(authority+"activate", update, e.activateAuthority),
		"POST " + authorities + "/*:enable":   write(authority+"enable", update, e.enableAuthority),
		"POST " + authorities + "/*:disable":  write(authority+"disable", update, e.disableAuthority),
		"POST " + authorities + "/*:undelete": write(authority+"undelete", update, e.undeleteAuthority),
		"DELETE " + authorities + "/*":        read(authority+"delete", "certificateAuthorities.delete", e.deleteAuthority, "skipGracePeriod", "ignoreActiveCertificates", "ignoreDependentResources"),
		"GET " + crls + "/*":                  read(crl+"get", "certificateRevocationLists.get", e.getCRL),
		"GET " + crls:                         read(crl+"list", "certificateRevocationLists.list", e.listCRLs, "pageSize", "pageToken"),

		"POST " + certificates:               write(certificate+"create", "certificates.create", e.createCertificate, "certificateId", "issuingCertificateAuthorityId", "validateOnly"),
		"GET " + certificates + "/*":         read(certificate+"get", "certificates.get", e.getCertificate),
		"GET " + certificates:                read(certificate+"list", "certificates.list", e.listCertificates, "pageSize", "pageToken"),
		"PATCH " + certificates + "/*":       write(certificate+"patch", "certificates.update", e.patchCertificate, "updateMask"),
		"POST " + certificates + "/*:revoke": write(certificate+"revoke", "certificates.update", e.revokeCertificate),

		"POST " + templates:          write("certificateTemplates.create", "certificateTemplates.create", e.create(templateKind), "certificateTemplateId"),
		"GET " + templates + "/*":    read("certificateTemplates.get", "certificateTemplates.get", e.get(templateKind)),
		"GET " + templates:           read("certificateTemplates.list", "certificateTemplates.list", e.list(templateKind), "pageSize", "pageToken"),
		"PATCH " + templates + "/*":  write("certificateTemplates.patch", "certificateTemplates.update", e.patch(templateKind), "updateMask"),
		"DELETE " + templates + "/*": read("certificateTemplates.delete", "certificateTemplates.delete", e.remove(templateKind)),

		"GET " + operations + "/*": read("operations.get", "operations.get", e.getOperation),
		"GET " + operations:        read("operations.list", "operations.list", e.listOperations, "pageSize", "pageToken"),
	}
}

// name is the name of a resource of the project.
func (e *Engine) name(parts ...string) string {
	return "projects/" + e.config.Project + "/" + strings.Join(parts, "/")
}

// ids reads the IDs in the name of a resource of the project.
func (e *Engine) ids(name string, collections ...string) ([]string, bool) {
	if len(name) > 512 {
		return nil, false
	}
	parts, found := strings.Split(name, "/"), []string{}
	for i := 2; i+1 < len(parts); i += 2 {
		found = append(found, parts[i+1])
		parts[i+1] = "*"
	}
	want := []string{"projects", e.config.Project}
	for _, collection := range collections {
		want = append(want, collection, "*")
	}
	return found, slices.Equal(parts, want)
}

const unsupported = "The simulator does not support this member. It publishes nothing at a URL, uses no key of Cloud KMS and evaluates no CEL."

// newID reads the ID that a create method takes in its query.
func newID(q *rest.Request, parameter string) (string, error) {
	id := q.Query.Get(parameter)
	if len(id) > 63 || !validID.MatchString(id) {
		return "", rest.Invalid("%s must have 1 to 63 letters, digits, underscores and dashes.", parameter)
	}
	return id, nil
}

func flag(q *rest.Request, parameter string) (bool, error) {
	text := q.Query.Get(parameter)
	if text != "" && text != "true" && text != "false" {
		return false, rest.Invalid("%s must be true or false.", parameter)
	}
	return text == "true", nil
}
