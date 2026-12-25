// Package binaryauthorization serves a bounded native subset of the Binary
// Authorization API v1 and, for attestations only, of the Container Analysis
// API v1: the rules for container images, the public keys that must have signed
// them, the signatures, and the evaluation of a Kubernetes resource.
//
// Signatures are really verified. No other service of the simulator asks for a
// decision before it runs an image.
package binaryauthorization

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

// The provider-relative paths of the two APIs.
const (
	Prefix         = "/binaryauthorization/v1/"
	AnalysisPrefix = "/containeranalysis/v1/"
)

// Documented limits: https://docs.cloud.google.com/binary-authorization/quotas
const (
	maxAttestors  = 200
	maxReferences = 200 // of a policy, to attestors
	maxProjects   = 10  // of a check, with attestations
)

// Local bounds.
const (
	maxPolicies    = 100
	maxNotes       = 200
	maxOccurrences = 5000
	maxBody        = 256 << 10
	maxKindBytes   = 16 << 20 // of all resources of a kind
	maxPage        = 100
	maxKeys        = 100 // of an attestor or a check; Google allows 1000 for an attestor
	maxKeyText     = 4 << 10
	maxText        = 1024 // characters of a description or a name for people
	maxURI         = 1024
	maxPayload     = 32 << 10
	maxSignature   = 2 << 10
	maxSignatures  = 10  // of an attestation
	maxRules       = 200 // of a policy, for clusters, namespaces or identities
	maxPatterns    = 500 // of a list
	maxChecks      = 50  // of a platform policy, in all its check sets
	maxImages      = 100 // of an evaluated resource
	maxPods        = 100
	maxVerified    = 2000    // signatures that one request verifies
	maxBytes       = 8 << 20 // attestations and keys that one request looks at, and results that it makes
	maxEvaluation  = 10 * time.Second
)

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
}

// Engine serves both APIs.
type Engine struct {
	db            *sql.DB
	config        rest.Config
	api, analysis rest.API
}

// validID is a choice of the simulator: Google publishes no rule for these IDs.
var validID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$`)

func isID(id string) bool { return len(id) <= 100 && validID.MatchString(id) }

// New prepares the table of the resources.
func New(db *sql.DB, config Config) (*Engine, error) {
	if config.Now == nil {
		config.Now = time.Now
	}
	e := &Engine{db: db, config: rest.Config{Project: config.Project, Owner: config.Owner, Subject: config.Subject, Now: config.Now}}
	e.api = rest.API{Name: "Binary Authorization", Prefix: Prefix, Config: e.config, Methods: e.methods(),
		ValidID: func(collection, id string) bool { return isID(id) && (collection != "platforms" || id == "gke") }}
	e.analysis = rest.API{Name: "Container Analysis", Prefix: AnalysisPrefix, Config: e.config, Methods: e.analysisMethods(), Unserved: unserved,
		ValidID: func(_, id string) bool { return isID(id) }}
	for _, api := range []*rest.API{&e.api, &e.analysis} {
		if err := api.Check(); err != nil {
			return nil, err
		}
	}
	_, err := db.Exec(schema)
	return e, err
}

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The guides of Google write a collection with a slash at its end.
	if strings.HasSuffix(r.URL.Path, "/") {
		r = r.Clone(r.Context())
		r.URL = &url.URL{Path: strings.TrimSuffix(r.URL.Path, "/"), RawPath: strings.TrimSuffix(r.URL.RawPath, "/"), RawQuery: r.URL.RawQuery}
	}
	if strings.HasPrefix(r.URL.EscapedPath(), AnalysisPrefix) {
		e.analysis.ServeHTTP(w, r)
		return
	}
	e.api.ServeHTTP(w, r)
}

// Methods lists the served methods of Binary Authorization.
func Methods() []string { return (&rest.API{Methods: (&Engine{}).methods()}).IDs() }

// AnalysisMethods lists the served methods of Container Analysis.
func AnalysisMethods() []string { return (&rest.API{Methods: (&Engine{}).analysisMethods()}).IDs() }

func (e *Engine) methods() map[string]rest.Method {
	page := []string{"pageSize", "pageToken"}
	return map[string]rest.Method{
		"GET policy":      {ID: "projects.getPolicy", Permission: "binaryauthorization.policy.get", Serve: e.getPolicy},
		"PUT policy":      {ID: "projects.updatePolicy", Permission: "binaryauthorization.policy.update", Body: maxBody, Serve: e.updatePolicy},
		"POST attestors":  {ID: "projects.attestors.create", Permission: "binaryauthorization.attestors.create", Body: maxBody, Query: []string{"attestorId"}, Serve: e.createAttestor},
		"GET attestors":   {ID: "projects.attestors.list", Permission: "binaryauthorization.attestors.list", Query: page, Serve: e.listAttestors},
		"GET attestors/*": {ID: "projects.attestors.get", Permission: "binaryauthorization.attestors.get", Serve: e.getAttestor},
		"PUT attestors/*": {ID: "projects.attestors.update", Permission: "binaryauthorization.attestors.update", Body: maxBody, Serve: e.updateAttestor},
		"DELETE attestors/*": {ID: "projects.attestors.delete", Permission: "binaryauthorization.attestors.delete",
			Serve: func(q *rest.Request) (any, error) { return e.remove(q, attestors, q.IDs[0], "") }},
		"POST attestors/*:validateAttestationOccurrence": {ID: "projects.attestors.validateAttestationOccurrence", Permission: "binaryauthorization.attestors.verifyImageAttested", Body: maxBody, Serve: e.validate},
		"POST platforms/*/policies":                      {ID: "projects.platforms.policies.create", Permission: "binaryauthorization.platformPolicies.create", Body: maxBody, Query: []string{"policyId"}, Serve: e.createPlatformPolicy},
		"GET platforms/*/policies":                       {ID: "projects.platforms.policies.list", Permission: "binaryauthorization.platformPolicies.list", Query: page, Serve: e.listPlatformPolicies},
		"GET platforms/*/policies/*":                     {ID: "projects.platforms.policies.get", Permission: "binaryauthorization.platformPolicies.get", Serve: e.getPlatformPolicy},
		"PUT platforms/*/policies/*":                     {ID: "projects.platforms.policies.replacePlatformPolicy", Permission: "binaryauthorization.platformPolicies.replace", Body: maxBody, Serve: e.replacePlatformPolicy},
		"DELETE platforms/*/policies/*": {ID: "projects.platforms.policies.delete", Permission: "binaryauthorization.platformPolicies.delete", Query: []string{"etag"},
			Serve: func(q *rest.Request) (any, error) {
				return e.remove(q, platformPolicies, q.IDs[1], q.Query.Get("etag"))
			}},
		"POST platforms/*/policies/*:evaluate": {ID: "projects.platforms.gke.policies.evaluate", Permission: "binaryauthorization.platformPolicies.evaluatePolicy", Body: maxBody, Serve: e.evaluate},
	}
}

func (e *Engine) analysisMethods() map[string]rest.Method {
	page := []string{"filter", "pageSize", "pageToken"}
	return map[string]rest.Method{
		"POST notes":  {ID: "projects.notes.create", Permission: "containeranalysis.notes.create", Body: maxBody, Query: []string{"noteId"}, Serve: e.createNote},
		"GET notes":   {ID: "projects.notes.list", Permission: "containeranalysis.notes.list", Query: page, Serve: e.listNotes},
		"GET notes/*": {ID: "projects.notes.get", Permission: "containeranalysis.notes.get", Serve: e.getNote},
		"DELETE notes/*": {ID: "projects.notes.delete", Permission: "containeranalysis.notes.delete",
			Serve: func(q *rest.Request) (any, error) { return e.remove(q, notes, q.IDs[0], "") }},
		"GET notes/*/occurrences": {ID: "projects.notes.occurrences.list", Permission: "containeranalysis.notes.listOccurrences", Query: page, Serve: e.listNoteOccurrences},
		"POST occurrences":        {ID: "projects.occurrences.create", Permission: "containeranalysis.occurrences.create", Body: maxBody, Serve: e.createOccurrence},
		"GET occurrences":         {ID: "projects.occurrences.list", Permission: "containeranalysis.occurrences.list", Query: page, Serve: e.listOccurrences},
		"GET occurrences/*":       {ID: "projects.occurrences.get", Permission: "containeranalysis.occurrences.get", Serve: e.getOccurrence},
		"GET occurrences/*/notes": {ID: "projects.occurrences.getNotes", Permission: "containeranalysis.occurrences.get", Serve: e.getOccurrenceNote},
		"DELETE occurrences/*": {ID: "projects.occurrences.delete", Permission: "containeranalysis.occurrences.delete",
			Serve: func(q *rest.Request) (any, error) { return e.remove(q, occurrences, q.IDs[0], "") }},
	}
}

var unserved = map[string]string{
	"PATCH occurrences/*":                  "An attestation is a signature, so the simulator does not change one. Delete it and create another one.",
	"PATCH notes/*":                        "The simulator does not change a note. Delete it and create another one.",
	"POST notes:batchCreate":               "The simulator creates one note for each request.",
	"POST occurrences:batchCreate":         "The simulator creates one occurrence for each request.",
	"GET occurrences:vulnerabilitySummary": "The simulator does not scan images, so it has no vulnerabilities.",
}

// original finds a member whose name is written as in the protobuf definition.
// Google reads both forms, and its guides about attestations use this one. In
// valid JSON only the name of a member ends with a quote and a colon.
var original = regexp.MustCompile(`"[a-z]+(?:_[a-z]+)+"\s*:`)

// decode reads the body into a message of these APIs.
func decode(q *rest.Request, name string, target any) error {
	q.Body = original.ReplaceAllFunc(q.Body, func(member []byte) []byte {
		out := make([]byte, 0, len(member))
		for i := 0; i < len(member); i++ {
			if member[i] == '_' {
				i++
				out = append(out, member[i]-'a'+'A')
			} else {
				out = append(out, member[i])
			}
		}
		return out
	})
	return q.Decode(name, notServed, target)
}

// notServed completes the refusal of a member that no message here has.
const notServed = "the simulator does not serve this part of Binary Authorization. /_simulator/docs/gcp-binary-authorization.html says what it serves."

// checkText refuses texts for people that are too long.
func checkText(member string, texts ...string) error {
	if slices.ContainsFunc(texts, func(text string) bool { return len(text) > maxText }) {
		return rest.Invalid("%s must have at most %d bytes.", member, maxText)
	}
	return nil
}
