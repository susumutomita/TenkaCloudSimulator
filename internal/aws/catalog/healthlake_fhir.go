package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The FHIR R4 endpoint of a HealthLake data store. AWS serves it at
// https://healthlake.{region}.amazonaws.com/datastore/{datastoreId}/r4/, signed
// for healthlake; the simulator serves the same path on its own HTTP port.
// It is not part of the botocore model.

const (
	healthLakeModel = "healthlake"
	// healthLakeResources bounds the resource ids of one data store, deleted
	// ones included, and the resources one import job reads (a simulator
	// choice).
	healthLakeResources = 1000
	// healthLakeResourceBytes bounds a resource as it is stored, which is also
	// how it is read and exported; the digits of its version do not count. A
	// request body or an import line may be twice as long, so whatever a data
	// store returns can be sent back (simulator choices).
	healthLakeResourceBytes = 32 << 10
	healthLakeBodyBytes     = 2 * healthLakeResourceBytes
	// healthLakeActiveAfter is how long a new data store stays CREATING on the
	// engine clock (a simulator choice; AWS gives no duration).
	healthLakeActiveAfter = time.Second
)

// healthLakeSchema keeps the current version of each resource as it is served.
// A deleted resource keeps its row without a body, because its id is remembered
// (HTTP 410) and its versions continue when it is created again.
const healthLakeSchema = `CREATE TABLE IF NOT EXISTS aws_healthlake_resources(
 datastore TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 type TEXT NOT NULL, id TEXT NOT NULL, version INTEGER NOT NULL CHECK(version > 0), body TEXT,
 PRIMARY KEY(datastore, type, id));`

// healthLakeAt makes a data store ACTIVE once its creation time has passed,
// also one that an earlier simulator version stored as CREATING.
func healthLakeAt(document map[string]any, now time.Time) {
	created, err := time.Parse(time.RFC3339Nano, dataText(document["CreatedAt"]))
	if document["DatastoreStatus"] == "CREATING" && err == nil && !now.Before(created.Add(healthLakeActiveAfter)) {
		document["DatastoreStatus"] = "ACTIVE"
	}
}

func healthLakeBase(ctx context.Context, secure bool, id string) (string, bool) {
	base, ok := openSearchListener(ctx, secure)
	return base + "/datastore/" + id + "/r4/", ok
}

// healthLakeDatastores adds the address of the local FHIR endpoint to the
// generic data store operations. A request that did not arrive on a numeric
// loopback socket has no address to report.
func healthLakeDatastores(q *request) (map[string]any, error) {
	out, err := q.executeKind()
	if err != nil {
		return nil, err
	}
	stores := []any{out, out["DatastoreProperties"]}
	if list, ok := out["DatastorePropertiesList"].([]any); ok {
		stores = list
	}
	for _, item := range stores {
		if store, ok := item.(map[string]any); ok && store["DatastoreId"] != nil {
			if endpoint, ok := healthLakeBase(q.ctx, q.tls, dataText(store["DatastoreId"])); ok {
				store["DatastoreEndpoint"] = endpoint
			}
		}
	}
	return out, nil
}

// healthLakeActive returns the data store when it can take FHIR requests and
// jobs. It is read in the transaction that uses it.
func healthLakeActive(tx querier, arn string, now time.Time) (row, error) {
	store, err := findARN(tx, healthLakeModel, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, fhirRefuse(http.StatusNotFound, "not-found", "The data store does not exist.")
	}
	if err != nil {
		return row{}, err
	}
	healthLakeAt(store.Document, now)
	if store.Document["DatastoreStatus"] != "ACTIVE" {
		return row{}, fhirRefuse(http.StatusConflict, "conflict", "The data store is %s, not ACTIVE.", store.Document["DatastoreStatus"])
	}
	return store, nil
}

// fhirStored is the current state of one resource id: version 0 when it was
// never used, no body when it is deleted.
type fhirStored struct {
	version int64
	body    sql.NullString
}

func fhirLoad(tx querier, datastore, kind, id string) (fhirStored, error) {
	var stored fhirStored
	err := tx.QueryRow("SELECT version, body FROM aws_healthlake_resources WHERE datastore=? AND type=? AND id=?", datastore, kind, id).Scan(&stored.version, &stored.body)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return stored, err
}

var errFHIRFull = fhirRefuse(http.StatusBadRequest, "too-costly", "The simulator keeps at most %d resource ids per data store, deleted ones included.", healthLakeResources)

// fhirStore writes the version after stored: resource with its server-assigned
// id and metadata, or nil to delete it.
func fhirStore(tx *sql.Tx, datastore, kind, id string, stored fhirStored, resource map[string]any, now time.Time) (fhirStored, error) {
	next := fhirStored{version: stored.version + 1}
	if stored.version == 0 {
		var ids int
		if err := tx.QueryRow("SELECT count(*) FROM aws_healthlake_resources WHERE datastore=?", datastore).Scan(&ids); err != nil {
			return next, err
		}
		if ids >= healthLakeResources {
			return next, errFHIRFull
		}
	}
	if resource != nil {
		meta, _ := resource["meta"].(map[string]any)
		if meta == nil {
			meta = map[string]any{}
		}
		version := strconv.FormatInt(next.version, 10)
		meta["versionId"], meta["lastUpdated"] = version, now.Format("2006-01-02T15:04:05.000Z")
		resource["id"], resource["meta"] = id, meta
		body, err := lexEncode(resource)
		if err != nil {
			return next, err
		}
		if len(body)-len(version) > healthLakeResourceBytes {
			return next, fhirRefuse(http.StatusRequestEntityTooLarge, "too-long", "The simulator keeps a resource of at most %d bytes, its id and meta included.", healthLakeResourceBytes)
		}
		next.body = sql.NullString{String: body, Valid: true}
	}
	return next, exactlyOne(tx.Exec(`INSERT INTO aws_healthlake_resources VALUES(?,?,?,?,?)
		ON CONFLICT(datastore, type, id) DO UPDATE SET version=excluded.version, body=excluded.body`, datastore, kind, id, next.version, next.body))
}

// fhirRequest is one authorized interaction with a data store. Action is its
// IAM action, which also names the interaction.
type fhirRequest struct {
	action, kind, id string
	base             string
	header           http.Header
	params           url.Values
	resource         map[string]any
	now              time.Time
}

type fhirReply struct {
	status int
	header map[string]string
	body   []byte
}

var healthLakePath = regexp.MustCompile(`^/datastore/([A-Za-z0-9]{1,32})/r4/(.*)$`)

// healthLakeFHIR is the HealthLake binding when r addresses a FHIR endpoint.
func (e *Engine) healthLakeFHIR(r *http.Request) *binding {
	if r.Header.Get("X-Amz-Target") != "" || restService(r) != healthLakeModel || !strings.HasPrefix(r.URL.Path, "/datastore/") {
		return nil
	}
	return e.byTarget["HealthLake"]
}

// serveHealthLake answers requests to the FHIR endpoints of data stores.
func (e *Engine) serveHealthLake(w http.ResponseWriter, r *http.Request) bool {
	b := e.healthLakeFHIR(r)
	if b == nil {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	reply, err := e.fhirServe(w, r, b)
	if err != nil {
		var refusal *fhirFault
		var denied *fault
		switch {
		case errors.As(err, &refusal):
		case errors.As(err, &denied) && denied.kind == "denied":
			refusal = fhirRefuse(http.StatusForbidden, "forbidden", "%s", denied.message)
			w.Header().Set("X-Amzn-ErrorType", "AccessDeniedException")
		case errors.As(err, &denied):
			refusal = fhirRefuse(http.StatusBadRequest, "invalid", "%s", denied.message)
		default:
			refusal = fhirRefuse(http.StatusInternalServerError, "exception", "The local FHIR interaction could not be completed.")
		}
		body, _ := json.Marshal(refusal.outcome())
		reply = fhirReply{status: refusal.status, body: body}
	}
	for name, value := range reply.header {
		w.Header().Set(name, value)
	}
	if reply.body != nil {
		w.Header().Set("Content-Type", "application/fhir+json")
	}
	w.WriteHeader(reply.status)
	_, _ = w.Write(reply.body)
	return true
}

// fhirRoute names the interaction of a method and a path below r4/.
func fhirRoute(method, path string) (fhirRequest, bool) {
	kind, rest, item := strings.Cut(path, "/")
	if _, served := fhirSearches[kind]; !served {
		return fhirRequest{}, false
	}
	action := ""
	switch {
	case !item:
		action = map[string]string{http.MethodGet: "SearchWithGet", http.MethodPost: "CreateResource"}[method]
	case rest == "_search":
		action, rest = map[string]string{http.MethodPost: "SearchWithPost"}[method], ""
	case fhirID.MatchString(rest):
		action = map[string]string{http.MethodGet: "ReadResource", http.MethodPut: "UpdateResource", http.MethodDelete: "DeleteResource"}[method]
	}
	return fhirRequest{action: action, kind: kind, id: rest}, action != ""
}

// fhirHeaders lists the headers that change what an interaction does, with
// the interactions the simulator applies them to. Elsewhere they are refused.
var fhirHeaders = map[string][]string{
	"If-Match":                   {"UpdateResource", "DeleteResource"},
	"If-None-Match":              {"UpdateResource"},
	"If-None-Exist":              nil,
	"If-Modified-Since":          nil,
	"X-Amz-Fhir-Idempotency-Key": nil,

	"X-Amzn-Healthlake-Fhir-Validation-Level": nil,
}

func (e *Engine) fhirServe(w http.ResponseWriter, r *http.Request, b *binding) (fhirReply, error) {
	match := healthLakePath.FindStringSubmatch(r.URL.Path)
	if match == nil {
		return fhirReply{}, fhirRefuse(http.StatusNotFound, "not-found", "A FHIR endpoint has the path /datastore/{datastoreId}/r4/.")
	}
	region, err := e.region(r, b)
	if err != nil {
		return fhirReply{}, err
	}
	request, served := fhirRoute(r.Method, match[2])
	if !served {
		return fhirReply{}, fhirRefuse(http.StatusNotImplemented, "not-supported", "The simulator serves create, read, update, delete and search of %s only.", strings.Join(fhirServed(), ", "))
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	datastore := "arn:aws:healthlake:" + region + ":" + e.cfg.Account + ":datastore/fhir/" + match[1]
	decision, err := e.cfg.Authorize(r.Context(), principal, "healthlake:"+request.action, datastore)
	if err != nil {
		return fhirReply{}, err
	}
	w.Header().Set("X-Simulator-IAM-Decision", decision)
	if decision != "allowed" {
		return fhirReply{}, &fault{kind: "denied", message: "IAM evaluation: " + decision}
	}
	for name, actions := range fhirHeaders {
		if r.Header.Get(name) != "" && !slices.Contains(actions, request.action) {
			return fhirReply{}, fhirRefuse(http.StatusNotImplemented, "not-supported", "The simulator does not support the header %s on this interaction.", name)
		}
	}
	request.base, _ = healthLakeBase(r.Context(), r.TLS != nil, match[1])
	request.header, request.now = r.Header, e.cfg.Now().UTC()
	if err := request.read(w, r); err != nil {
		return fhirReply{}, err
	}
	tx, err := e.store.db.BeginTx(r.Context(), nil)
	if err != nil {
		return fhirReply{}, err
	}
	defer tx.Rollback()
	store, err := healthLakeActive(tx, datastore, request.now)
	if err != nil {
		return fhirReply{}, err
	}
	if strategy := lookupPath(store.Document, "IdentityProviderConfiguration.AuthorizationStrategy"); strategy != nil && strategy != "AWS_AUTH" {
		return fhirReply{}, fhirRefuse(http.StatusNotImplemented, "not-supported", "This data store authorizes FHIR requests with SMART on FHIR tokens, which the simulator does not validate.")
	}
	reply, err := request.run(r.Context(), tx, datastore)
	if err != nil {
		return fhirReply{}, err
	}
	return reply, tx.Commit()
}

// read takes the parameters and the resource of the request.
func (f *fhirRequest) read(w http.ResponseWriter, r *http.Request) error {
	var err error
	if f.params, err = url.ParseQuery(r.URL.RawQuery); err != nil {
		return fhirInvalid("invalid", "The query string is malformed.")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, healthLakeBodyBytes))
	if err != nil {
		return fhirRefuse(http.StatusRequestEntityTooLarge, "too-long", "The simulator accepts a request body of at most %d bytes.", healthLakeBodyBytes)
	}
	switch f.action {
	case "SearchWithGet":
	case "SearchWithPost":
		if len(body) == 0 {
			return nil
		}
		media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if media != "application/x-www-form-urlencoded" || len(f.params) > 0 {
			return fhirInvalid("invalid", "Send the parameters of _search either in the URL or in an application/x-www-form-urlencoded body.")
		}
		if f.params, err = url.ParseQuery(string(body)); err != nil {
			return fhirInvalid("invalid", "The form body is malformed.")
		}
		return nil
	case "CreateResource", "UpdateResource":
		kind, resource, err := fhirDecode(body)
		if err != nil {
			return err
		}
		if kind != f.kind {
			return fhirInvalid("invalid", "The body holds a %s, but the URL names %s.", kind, f.kind)
		}
		if f.action == "UpdateResource" && resource["id"] != f.id {
			return fhirInvalid("invalid", "The body must carry the id of the URL.")
		}
		f.resource = resource
		body = nil
	}
	if f.action != "SearchWithGet" {
		if format, ok := f.params["_format"]; ok {
			if err := fhirFormat(format[0]); err != nil {
				return err
			}
			delete(f.params, "_format")
		}
		if len(f.params) > 0 {
			return fhirRefuse(http.StatusNotImplemented, "not-supported", "The simulator does not support conditional interactions: only _format may be a parameter here.")
		}
	}
	if len(body) > 0 {
		return fhirInvalid("invalid", "This interaction takes no request body.")
	}
	return nil
}

func (f *fhirRequest) run(ctx context.Context, tx *sql.Tx, datastore string) (fhirReply, error) {
	if strings.HasPrefix(f.action, "SearchWith") {
		search, err := fhirSearchOf(f.kind, f.params)
		if err != nil {
			return fhirReply{}, err
		}
		bundle, err := search.run(ctx, tx, datastore, f.kind, f.base)
		if err != nil {
			return fhirReply{}, err
		}
		body, err := lexEncode(bundle)
		return fhirReply{status: http.StatusOK, body: []byte(body)}, err
	}
	if f.action == "CreateResource" {
		// The server assigns the id; one in the body is ignored, as R4 defines.
		var err error
		if f.id, err = newID("uuid", ""); err != nil {
			return fhirReply{}, err
		}
	}
	stored, err := fhirLoad(tx, datastore, f.kind, f.id)
	if err != nil {
		return fhirReply{}, err
	}
	if err := fhirPrecondition(f.header, stored); err != nil {
		return fhirReply{}, err
	}
	switch f.action {
	case "ReadResource", "DeleteResource":
		if stored.version == 0 {
			return fhirReply{}, fhirRefuse(http.StatusNotFound, "not-found", "%s/%s does not exist.", f.kind, f.id)
		}
		if f.action == "DeleteResource" {
			if stored.body.Valid {
				_, err = fhirStore(tx, datastore, f.kind, f.id, stored, nil, f.now)
			}
			return fhirReply{status: http.StatusNoContent}, err
		}
		if !stored.body.Valid {
			return fhirReply{}, fhirRefuse(http.StatusGone, "deleted", "%s/%s was deleted.", f.kind, f.id)
		}
		return f.reply(http.StatusOK, stored), nil
	}
	written, err := fhirStore(tx, datastore, f.kind, f.id, stored, f.resource, f.now)
	if err != nil {
		return fhirReply{}, err
	}
	if stored.body.Valid {
		return f.reply(http.StatusOK, written), nil
	}
	return f.reply(http.StatusCreated, written), nil
}

// reply answers with one resource, its version as ETag and, when it is new,
// its Location.
func (f *fhirRequest) reply(status int, stored fhirStored) fhirReply {
	version := strconv.FormatInt(stored.version, 10)
	header := map[string]string{"ETag": `W/"` + version + `"`}
	if status == http.StatusCreated {
		header["Location"] = f.base + f.kind + "/" + f.id + "/_history/" + version
	}
	return fhirReply{status, header, []byte(stored.body.String)}
}

// fhirPrecondition applies If-Match and If-None-Match to the current resource.
func fhirPrecondition(header http.Header, stored fhirStored) error {
	if none := header.Get("If-None-Match"); none != "" {
		if none != "*" {
			return fhirInvalid("value", "If-None-Match takes only * on an update.")
		}
		if stored.body.Valid {
			return fhirRefuse(http.StatusPreconditionFailed, "conflict", "The resource exists.")
		}
	}
	current := strconv.FormatInt(stored.version, 10)
	if match := header.Get("If-Match"); match != "" && (!stored.body.Valid || strings.TrimPrefix(match, "W/") != `"`+current+`"`) {
		return fhirRefuse(http.StatusPreconditionFailed, "conflict", "If-Match does not name the current version of the resource.")
	}
	return nil
}
