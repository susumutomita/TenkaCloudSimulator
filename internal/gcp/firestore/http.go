// Package firestore serves the documents of Firestore in Native mode, Standard
// edition: the REST mapping of the Firestore API v1. The catalog holds the
// databases and their composite indexes; a document hangs on the row of its
// database there and goes with it. Security rules and Google IAM are not
// evaluated, and the streams of the API, which need gRPC, are not served.
package firestore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/budget"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// Prefix is the provider-relative path of the API.
const Prefix = "/firestore/v1/"

// Local bounds of a request body. Firestore takes 18 MiB.
const (
	maxBody  = 4 << 20
	maxQuery = 1 << 20
)

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
}

type Engine struct {
	db  *sql.DB
	api rest.API
	// writing is held by the one request that writes. The documents then stay
	// the same between its reading and its writing, with no SQLite transaction
	// open while it works out what to write.
	writing budget.Turn
	// querying is held by the requests that read many documents at once.
	querying budget.Turn

	transactions sync.Mutex
	open         map[string]*transaction
}

func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil {
		return nil, errors.New("Firestore requires a database")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	e := &Engine{db: db, writing: make(budget.Turn, 1), querying: make(budget.Turn, 2), open: map[string]*transaction{}}
	e.api = rest.API{Name: "Firestore", Prefix: Prefix, ValidID: validID, Unserved: unserved, Methods: e.methods(),
		Config: rest.Config{Project: config.Project, Owner: config.Owner, Subject: config.Subject, Now: config.Now}}
	if err := e.api.Check(); err != nil {
		return nil, err
	}
	_, err := db.Exec(schema)
	return e, err
}

func (e *Engine) methods() map[string]rest.Method {
	methods := map[string]rest.Method{
		"GET databases/*/documents/*":    {ID: "projects.databases.documents.get", Permission: "datastore.entities.get", Query: []string{maskQuery, "transaction"}, Serve: e.get},
		"PATCH databases/*/documents/*":  {ID: "projects.databases.documents.patch", Permission: "datastore.entities.update", Query: []string{updateMaskQuery, maskQuery, existsQuery, timeQuery}, Body: maxBody, Serve: e.patch},
		"DELETE databases/*/documents/*": {ID: "projects.databases.documents.delete", Permission: "datastore.entities.delete", Query: []string{existsQuery, timeQuery}, Serve: e.delete},
		"GET databases/*/collections/*":  {ID: "projects.databases.documents.list", Permission: "datastore.entities.list", Query: []string{"pageSize", "pageToken", "orderBy", maskQuery, "showMissing", "recursive", "transaction"}, Serve: e.list},
		"POST databases/*/collections/*": {ID: "projects.databases.documents.createDocument", Permission: "datastore.entities.create", Query: []string{"documentId", maskQuery}, Body: maxBody, Serve: e.create},

		"POST databases/*/documents:batchGet":         {ID: "projects.databases.documents.batchGet", Permission: "datastore.entities.get", Body: maxBody, Serve: e.batchGet},
		"POST databases/*/documents:batchWrite":       {ID: "projects.databases.documents.batchWrite", Permission: "datastore.entities.update", Body: maxBody, Serve: e.batchWrite},
		"POST databases/*/documents:beginTransaction": {ID: "projects.databases.documents.beginTransaction", Permission: "datastore.databases.get", Body: maxQuery, Serve: e.beginTransaction},
		"POST databases/*/documents:commit":           {ID: "projects.databases.documents.commit", Permission: "datastore.entities.update", Body: maxBody, Serve: e.commit},
		"POST databases/*/documents:rollback":         {ID: "projects.databases.documents.rollback", Permission: "datastore.databases.get", Body: maxQuery, Serve: e.rollback},
	}
	// These methods have the root of the documents or one document as parent.
	for verb, m := range map[string]rest.Method{
		"listCollectionIds":   {ID: "projects.databases.documents.listCollectionIds", Permission: "datastore.entities.list", Body: maxQuery, Serve: e.listCollectionIDs},
		"runQuery":            {ID: "projects.databases.documents.runQuery", Permission: "datastore.entities.get", Body: maxQuery, Serve: e.runQuery},
		"runAggregationQuery": {ID: "projects.databases.documents.runAggregationQuery", Permission: "datastore.entities.get", Body: maxQuery, Serve: e.runAggregationQuery},
	} {
		methods["POST databases/*/documents:"+verb] = m
		methods["POST databases/*/documents/*:"+verb] = m
	}
	return methods
}

// Methods lists the served methods.
func Methods() []string {
	api := rest.API{Methods: new(Engine).methods()}
	return slices.Compact(api.IDs())
}

const partition = "The simulator does not split queries. Run the whole query with runQuery."

var unserved = map[string]string{
	"POST databases/*/documents:listen":           "Listen is a stream that Google serves only over gRPC and WebChannel. The simulator serves HTTP and JSON.",
	"POST databases/*/documents:write":            "Write is a stream that Google serves only over gRPC and WebChannel. Use commit or batchWrite.",
	"POST databases/*/documents:executePipeline":  "Pipelines belong to the Enterprise edition. The simulator serves the Standard edition: use runQuery or runAggregationQuery.",
	"POST databases/*/documents:partitionQuery":   partition,
	"POST databases/*/documents/*:partitionQuery": partition,
}

var databaseID = regexp.MustCompile(`^(\(default\)|[a-z][a-z0-9-]{2,61}[a-z0-9])$`)

func validID(collection, id string) bool {
	if collection == "databases" {
		return databaseID.MatchString(id)
	}
	path, ok := parsePath(id)
	return ok && isDocumentPath(path) == (collection == "documents")
}

// inDocuments matches the paths of this API after its prefix: the database,
// then what follows "documents".
var inDocuments = regexp.MustCompile(`^(projects/[^/]+/databases/[^/]+/)documents((?:[/:].*)?)$`)

// Owns reports whether a request is about documents. The catalog serves the
// databases and their indexes under the same prefix.
func Owns(r *http.Request) bool {
	path, ours := strings.CutPrefix(r.URL.EscapedPath(), Prefix)
	return ours && inDocuments.MatchString(path)
}

// The query parameters with dots, as the discovery document names them.
const (
	maskQuery       = "mask.fieldPaths"
	updateMaskQuery = "updateMask.fieldPaths"
	existsQuery     = "currentDocument.exists"
	timeQuery       = "currentDocument.updateTime"
)

// ServeHTTP gives the path the form that package rest reads. That is a chain of
// collections with one ID each, while the path below "documents" is as deep as
// the documents are. All of it becomes one ID, of the collection "documents" if
// it names a document and otherwise of "collections". Field paths, which can be
// repeated in a query, become one JSON list.
func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := inDocuments.FindStringSubmatch(strings.TrimPrefix(r.URL.EscapedPath(), Prefix))
	r = r.WithContext(r.Context()) // a copy, whose URL can change
	at := *r.URL
	r.URL = &at
	if parts != nil && strings.HasPrefix(parts[2], "/") {
		name, verb := parts[2][1:], ""
		// An ID can hold a colon, so only the verbs that Firestore has end one.
		if i := strings.LastIndex(name, ":"); i >= 0 && r.Method == http.MethodPost && parentVerbs[name[i+1:]] {
			name, verb = name[:i], name[i:]
		}
		if path, err := url.PathUnescape(name); err == nil {
			kind := "collections/"
			if strings.Count(path, "/")%2 == 1 {
				kind = "documents/"
			}
			database, _ := url.PathUnescape(parts[1]) // valid, as it is a part of a parsed URL
			at.RawPath = Prefix + parts[1] + kind + strings.ReplaceAll(url.PathEscape(path), ":", "%3A") + verb
			at.Path = Prefix + database + kind + path + verb
		}
	}
	if values, err := url.ParseQuery(at.RawQuery); err == nil {
		for _, name := range []string{maskQuery, updateMaskQuery} {
			if paths := values[name]; paths != nil {
				list, _ := json.Marshal(paths) // cannot fail: these are texts
				values.Set(name, string(list))
			}
		}
		at.RawQuery = values.Encode()
	}
	e.api.ServeHTTP(unended{w}, r)
}

// unended leaves out the line break that json.Encoder writes after a reply, in
// one Write. Google's Python client refuses all that follows the list of a
// stream, such as the one of runQuery.
type unended struct{ http.ResponseWriter }

func (w unended) Write(reply []byte) (int, error) {
	_, err := w.ResponseWriter.Write(bytes.TrimSuffix(reply, []byte("\n")))
	return len(reply), err
}

var parentVerbs = map[string]bool{"listCollectionIds": true, "runQuery": true, "runAggregationQuery": true, "partitionQuery": true}

// queryMask reads a mask of the query, nil when it is absent.
func queryMask(q *rest.Request, parameter string) ([]string, error) {
	text := q.Query.Get(parameter)
	if text == "" {
		return nil, nil
	}
	paths := []string{}
	err := json.Unmarshal([]byte(text), &paths) // the list that ServeHTTP wrote
	return paths, err
}

// unread completes the refusal of a member.
const unread = "the simulator reads only the members in its Firestore reference."

func aborted(message string) error {
	return &rest.Error{Code: http.StatusConflict, Status: "ABORTED", Message: message}
}
