// Package registry is the data plane of Azure Container Registry: the registry
// API of the OCI Distribution Specification and the API for the attributes of
// repositories, manifests and tags. The registries themselves are resources of
// the resource catalog.
package registry

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

const (
	// ResourceType is the type of a registry in the resource catalog.
	ResourceType = "Microsoft.ContainerRegistry/registries"
	// APIVersion is the version of the API for attributes.
	APIVersion = "2021-07-01"
)

// Config binds the registries to their owner and to the resource catalog.
type Config = dataplane.Config

// Handler serves all registries below "/{registry}/".
type Handler struct {
	db  *sql.DB
	cfg Config
}

// New creates the tables. Those of the resource catalog must exist.
func New(db *sql.DB, cfg Config) (*Handler, error) {
	cfg, err := cfg.Ready(db)
	if err == nil && cfg.Resource == nil {
		err = errors.New("the registries are in the resource catalog")
	}
	if err == nil {
		_, err = db.Exec(schema)
	}
	return &Handler{db, cfg}, err
}

// request is one request to a registry.
type request struct {
	*http.Request
	h        *Handler
	tx       *sql.Tx
	host     string // the name of the registry in Azure
	registry string // its key in the resource catalog
	asked    string // its name in the path
	path     string // the path below the registry
	query    url.Values
	now      int64
	// name is a repository, and reference a tag, a digest or an upload.
	name, reference string
}

// operation runs in a transaction, unless it reads a body: then it takes one
// for each step, so that no slow client holds the state file.
type operation struct {
	dataplane.Operation
	run  func(*request) (*response, error)
	form *regexp.Regexp
}

func op(id, method, path string, query []string, body any, run func(*request) (*response, error)) operation {
	form := strings.NewReplacer("{name}", "(.+)", "{reference}", "([^/]+)", "{digest}", "([^/]+)", "{uuid}", "([^/]+)").Replace(path)
	if strings.HasPrefix(path, "/acr/") {
		query = append([]string{"api-version"}, query...)
	}
	return operation{dataplane.Operation{ID: id, Method: method, Path: path, Query: query, Body: body}, run, regexp.MustCompile("^" + form + "$")}
}

// within runs an operation in one transaction.
func within(run func(*request) (*response, error)) func(*request) (*response, error) {
	return func(q *request) (out *response, err error) {
		err = q.in(func() error {
			out, err = run(q)
			return err
		})
		return out, err
	}
}

var (
	pages     = []string{"last", "n"}
	flags     = map[string]any{"writeEnabled": false, "deleteEnabled": false}
	emptyList = map[string]any{"schemaVersion": 2, "mediaType": ociIndex, "manifests": []any{}}
)

// operations are tried in their order, because a repository name has slashes.
var operations = []operation{
	op("CheckDockerV2Support", "GET", "/v2/", nil, nil, within(func(*request) (*response, error) { return answer(http.StatusOK, map[string]any{}), nil })),
	op("GetCatalog", "GET", "/v2/_catalog", pages, nil, within((*request).catalog)),
	op("StartBlobUpload", "POST", "/v2/{name}/blobs/uploads/", []string{"mount", "from", "digest"}, nil, (*request).startUpload),
	op("GetUploadStatus", "GET", "/v2/{name}/blobs/uploads/{uuid}", nil, nil, within((*request).uploadStatus)),
	op("UploadChunk", "PATCH", "/v2/{name}/blobs/uploads/{uuid}", nil, nil, (*request).uploadChunk),
	op("CompleteUpload", "PUT", "/v2/{name}/blobs/uploads/{uuid}", []string{"digest"}, nil, (*request).completeUpload),
	op("CancelUpload", "DELETE", "/v2/{name}/blobs/uploads/{uuid}", nil, nil, within((*request).cancelUpload)),
	op("CheckBlobExists", "HEAD", "/v2/{name}/blobs/{digest}", nil, nil, within((*request).getBlob)),
	op("GetBlob", "GET", "/v2/{name}/blobs/{digest}", nil, nil, within((*request).getBlob)),
	op("DeleteBlob", "DELETE", "/v2/{name}/blobs/{digest}", nil, nil, within((*request).deleteBlob)),
	op("CheckManifestExists", "HEAD", "/v2/{name}/manifests/{reference}", nil, nil, within((*request).getManifest)),
	op("GetManifest", "GET", "/v2/{name}/manifests/{reference}", nil, nil, within((*request).getManifest)),
	op("CreateManifest", "PUT", "/v2/{name}/manifests/{reference}", nil, emptyList, (*request).putManifest),
	op("DeleteManifest", "DELETE", "/v2/{name}/manifests/{reference}", nil, nil, within((*request).deleteManifest)),
	op("GetReferrers", "GET", "/v2/{name}/referrers/{digest}", []string{"artifactType", "last"}, nil, within((*request).referrers)),
	op("GetTagList", "GET", "/v2/{name}/tags/list", pages, nil, within((*request).tagList)),
	op("GetRepositories", "GET", "/acr/v1/_catalog", pages, nil, within((*request).catalog)),
	op("GetTags", "GET", "/acr/v1/{name}/_tags", []string{"last", "n", "orderby", "digest"}, nil, within((*request).getTags)),
	op("GetTagProperties", "GET", "/acr/v1/{name}/_tags/{reference}", nil, nil, within((*request).getTag)),
	op("UpdateTagAttributes", "PATCH", "/acr/v1/{name}/_tags/{reference}", nil, flags, (*request).updateTag),
	op("DeleteTag", "DELETE", "/acr/v1/{name}/_tags/{reference}", nil, nil, within((*request).deleteTag)),
	op("GetManifests", "GET", "/acr/v1/{name}/_manifests", []string{"last", "n", "orderby"}, nil, within((*request).getManifests)),
	op("GetManifestProperties", "GET", "/acr/v1/{name}/_manifests/{digest}", nil, nil, within((*request).manifestProperties)),
	op("UpdateManifestProperties", "PATCH", "/acr/v1/{name}/_manifests/{digest}", nil, flags, (*request).updateManifest),
	op("GetProperties", "GET", "/acr/v1/{name}", nil, nil, within((*request).properties)),
	op("UpdateProperties", "PATCH", "/acr/v1/{name}", nil, flags, (*request).updateRepository),
	op("DeleteRepository", "DELETE", "/acr/v1/{name}", nil, nil, within((*request).deleteRepository)),
}

// Reference is the OpenAPI document of the operations, for a registry below base.
func Reference(base string) map[string]any {
	list := make([]dataplane.Operation, 0, len(operations))
	for _, o := range operations {
		if o.ID == "CreateManifest" {
			o.Media = ociIndex
		}
		list = append(list, o.Operation)
	}
	return dataplane.Reference("Container Registry", APIVersion, base+"/{registry}",
		"The registry API of the OCI Distribution Specification 1.1 below /v2/, and the API of Azure for attributes below /acr/v1/. Replace {registry} with the name of a registry that was created through Azure Resource Manager.", list)
}

// Operations are the names of the operations.
func Operations() []string {
	names := []string{}
	for _, o := range operations {
		names = append(names, o.ID)
	}
	return names
}

func newID() string {
	data := make([]byte, 16)
	_, _ = rand.Read(data)
	return hex.EncodeToString(data)
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
	w.Header().Set("X-Ms-Correlation-Request-Id", newID())
	out, err := h.serve(r)
	if err != nil {
		var p *problem
		if !errors.As(err, &p) {
			p = refuse(http.StatusInternalServerError, "UNKNOWN", "Local storage operation failed.")
		}
		out = &response{status: p.status, header: p.header, body: map[string]any{"errors": []any{map[string]any{"code": p.code, "message": p.message}}}}
	}
	if out.write(w, r, h) != nil {
		panic(http.ErrAbortHandler) // the answer has begun, and only its end can show that it is not whole
	}
}

func (h *Handler) serve(r *http.Request) (*response, error) {
	if status := h.cfg.Refused(r); status != 0 {
		return nil, refuse(status, map[int]string{401: "UNAUTHORIZED", 403: "DENIED"}[status], "Only the configured local Azure owner may use this registry.")
	}
	if len(r.URL.Path) > maxPath {
		return nil, refuse(http.StatusBadRequest, "NAME_INVALID", "The path is too long.")
	}
	name, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	q := &request{Request: r, h: h, asked: name, host: strings.ToLower(name) + ".azurecr.io", path: path, now: h.cfg.Now().UnixMilli()}
	path = "/" + path
	if path == "/v2" || strings.HasPrefix(path, "/v2/") && strings.HasSuffix(path, "/blobs/uploads") {
		path += "/"
	}
	known := false
	for _, o := range operations {
		parts := o.form.FindStringSubmatch(path)
		if parts == nil {
			continue
		}
		if known = true; o.Method != r.Method {
			continue
		}
		if len(parts) > 1 {
			if q.name = parts[1]; len(parts) > 2 {
				q.reference = parts[2]
			}
			if err := checkRepository(q.name); err != nil {
				return nil, err
			}
		}
		if err := q.readQuery(o.Query); err != nil {
			return nil, err
		}
		return o.run(q)
	}
	if known {
		return nil, refuse(http.StatusMethodNotAllowed, "UNSUPPORTED", "The operation is unsupported.")
	}
	return nil, refuse(http.StatusNotFound, "UNSUPPORTED", "The simulator serves /v2/ and /acr/v1/ of a registry. It issues no tokens.")
}

func (q *request) readQuery(known []string) error {
	values, err := url.ParseQuery(q.URL.RawQuery)
	if err != nil {
		return refuse(http.StatusBadRequest, "UNSUPPORTED", "The query cannot be read.")
	}
	for name, list := range values {
		if !slices.Contains(known, name) && name != "api-version" || len(list) != 1 {
			return refuse(http.StatusBadRequest, "UNSUPPORTED", "The query parameter %.64q is not known here, or appears more than once.", name)
		}
	}
	if version := values.Get("api-version"); version != "" && version != APIVersion {
		return refuse(http.StatusBadRequest, "UNSUPPORTED", "The simulator serves the API version %s.", APIVersion)
	}
	q.query = values
	return nil
}

var closed = refuse(http.StatusForbidden, "DENIED", "The network settings of the registry (publicNetworkAccess or networkRuleSet) refuse every address, and the simulator has no private endpoint.")

// in runs one step of the request in a transaction. The registry is looked up
// in each, because it can be deleted between them.
func (q *request) in(step func() error) error {
	tx, err := q.h.db.BeginTx(q.Context(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	key, document, err := q.h.cfg.Resource(tx, q.asked)
	if err != nil {
		return missing(err, http.StatusNotFound, "NAME_UNKNOWN", "There is no such registry. Create it through Azure Resource Manager as %s.", ResourceType)
	}
	private, _ := dataplane.Network(document)
	properties, _ := document["properties"].(map[string]any)
	rules, _ := properties["networkRuleSet"].(map[string]any)
	if action, _ := rules["defaultAction"].(string); private || strings.EqualFold(action, "Deny") {
		return closed
	}
	q.tx, q.registry = tx, key
	if err := step(); err != nil {
		return err
	}
	return tx.Commit()
}
