// Package dlp serves a bounded native subset of the Cloud Data Loss Prevention
// API v2, the API of Sensitive Data Protection: it finds sensitive values in
// text and tables by rules and check digits, and changes them.
//
// The content of a request is neither stored nor logged, and no error names a
// part of it. Only templates are stored, and those cannot hold a key.
package dlp

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// Prefix is the provider-relative path of the API.
const Prefix = "/dlp/v2/"

// Documented limits: https://docs.cloud.google.com/sensitive-data-protection/limits
// and the reference of the messages.
const (
	maxContentBody     = 512 << 10
	maxValues          = 50_000 // of a table
	maxFindings        = 3000   // of a request
	maxTransformations = 100    // of a request
	maxInfoTypes       = 150    // built-in and custom ones together
	maxCustom          = 30
	maxDetectionRules  = 5 // of a custom infoType
	maxRuleSets        = 10
	maxRules           = 10 // of a set
	maxDictionaries    = 10
	maxDictionaryBytes = 128 << 10
	maxPhraseParts     = 40
	maxPattern         = 1000
	maxGroups          = 3
	maxWindow          = 1000
	maxQuote           = 4 << 10
	maxTemplateText    = 256 // characters of a display name or a description
)

// Local bounds.
const (
	maxTemplates     = 100     // of each kind
	maxTemplateBytes = 4 << 20 // of all configurations of a kind
	maxTemplateBody  = 256 << 10
	maxPage          = 1000
	maxColumns       = 1000
	maxBuckets       = 100
	maxProgram       = 5000    // instructions of a regular expression
	maxPrograms      = 20_000  // of all those of a request
	maxCandidates    = 100_000 // values that may be a finding, in one text
	maxAtOnce        = 4       // requests about content
	maxWait          = 5 * time.Second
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
	// infoTypes is the one collection of the API that is not in a project.
	infoTypes rest.API
	running   chan struct{}
}

var templateID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}$`)

// New prepares the table of the templates.
func New(db *sql.DB, config Config) (*Engine, error) {
	if config.Now == nil {
		config.Now = time.Now
	}
	e := &Engine{db: db, config: config, running: make(chan struct{}, maxAtOnce)}
	common := rest.Config{Project: config.Project, Owner: config.Owner, Locations: config.Locations, Subject: config.Subject, Now: config.Now}
	valid := func(_, id string) bool { return len(id) <= 100 && templateID.MatchString(id) }
	e.api = rest.API{Name: "Sensitive Data Protection", Prefix: Prefix, Config: common, Methods: e.methods(), Unserved: unserved(), ValidID: valid}
	e.infoTypes = rest.API{Name: e.api.Name, Prefix: Prefix, Config: common, Methods: e.infoTypeMethods(), ValidID: valid}
	for _, api := range []*rest.API{&e.api, &e.infoTypes} {
		if err := api.Check(); err != nil {
			return nil, err
		}
	}
	_, err := db.Exec(schema)
	return e, err
}

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.EscapedPath(), Prefix)
	if path != "infoTypes" && !strings.HasPrefix(path, "locations/") {
		e.api.ServeHTTP(w, r)
		return
	}
	// The shared entry reads paths below a project.
	inside := r.Clone(r.Context())
	inside.URL = &url.URL{Path: Prefix + "projects/" + e.config.Project + "/" + strings.TrimPrefix(r.URL.Path, Prefix), RawQuery: r.URL.RawQuery}
	e.infoTypes.ServeHTTP(w, inside)
}

// Methods lists the served methods.
func Methods() []string {
	e := &Engine{}
	ids := append((&rest.API{Methods: e.methods()}).IDs(), (&rest.API{Methods: e.infoTypeMethods()}).IDs()...)
	slices.Sort(ids)
	return ids
}

// methods has every method twice, as the API does: without a location, which
// means global, and with one.
func (e *Engine) methods() map[string]rest.Method {
	methods := map[string]rest.Method{}
	for _, base := range []string{"", "locations/*/"} {
		add := func(key, id, permission string, body int64, serve func(*rest.Request) (any, error), query ...string) {
			verb, path, _ := strings.Cut(key, " ")
			methods[verb+" "+base+path] = rest.Method{ID: "projects." + strings.ReplaceAll(base, "/*/", ".") + id, Permission: "dlp." + permission, Body: body, Serve: serve, Query: query}
		}
		add("POST content:inspect", "content.inspect", "content.inspect", maxContentBody, e.inspect)
		add("POST content:deidentify", "content.deidentify", "content.deidentify", maxContentBody, e.deidentify)
		add("POST content:reidentify", "content.reidentify", "content.reidentify", maxContentBody, e.reidentify)
		for _, k := range []*templateKind{&inspectTemplates, &deidentifyTemplates} {
			serve := func(method func(*Engine, *rest.Request, template) (any, error)) func(*rest.Request) (any, error) {
				return func(q *rest.Request) (any, error) { return method(e, q, k.named(base != "", q.IDs)) }
			}
			add("POST "+k.collection, k.collection+".create", k.collection+".create", maxTemplateBody, serve((*Engine).createTemplate))
			add("GET "+k.collection+"/*", k.collection+".get", k.collection+".get", 0, serve((*Engine).getTemplate))
			add("GET "+k.collection, k.collection+".list", k.collection+".list", 0, serve((*Engine).listTemplates), "pageSize", "pageToken")
			add("PATCH "+k.collection+"/*", k.collection+".patch", k.collection+".update", maxTemplateBody, serve((*Engine).patchTemplate))
			add("DELETE "+k.collection+"/*", k.collection+".delete", k.collection+".delete", 0, serve((*Engine).deleteTemplate))
		}
	}
	return methods
}

func (e *Engine) infoTypeMethods() map[string]rest.Method {
	// Google requires no permission of its own for this list.
	list := rest.Method{ID: "infoTypes.list", Permission: "serviceusage.services.use", Query: []string{"filter", "languageCode", "parent"}, Serve: listInfoTypes}
	regional := list
	regional.ID = "locations.infoTypes.list"
	return map[string]rest.Method{"GET infoTypes": list, "GET locations/*/infoTypes": regional}
}

func unserved() map[string]string {
	reasons := map[string]string{}
	for _, base := range []string{"", "locations/*/"} {
		reasons["POST "+base+"image:redact"] = "The simulator does not read images: that needs the recognition of characters."
		for _, collection := range []string{"dlpJobs", "jobTriggers", "storedInfoTypes", "discoveryConfigs"} {
			for _, method := range []string{"POST ", "GET "} {
				reasons[method+base+collection] = "The simulator inspects only the content of a request, not storage, so it has no jobs, triggers, stored infoTypes and discovery."
			}
		}
	}
	return reasons
}

// enter waits for one of the places for requests about content.
func (e *Engine) enter(ctx context.Context) (leave func(), err error) {
	wait := time.NewTimer(maxWait)
	defer wait.Stop()
	select {
	case e.running <- struct{}{}:
		return func() { <-e.running }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-wait.C:
		return nil, rest.Exhausted("The simulator already works on %d requests about content. Try again.", maxAtOnce)
	}
}
