package catalog

import (
	"bytes"
	"database/sql"
	"errors"
	"net/http"
	"strings"
)

// aossPathPrefix begins the endpoint BatchGetCollection returns:
// /_aoss/{region}/{collection ID}/{OpenSearch path}.
const aossPathPrefix = "/_aoss/"

// aossOperation is one OpenSearch operation of the developer guide page
// "Supported operations and permissions in Amazon OpenSearch Serverless": the
// data access policy permission it needs and the code that serves it.
type aossOperation struct {
	permission string
	serve      func(*Engine, http.ResponseWriter, *http.Request, openSearchTarget) error
}

// aossOperations is keyed by the method and what follows the index name.
var aossOperations = map[string]aossOperation{
	"PUT ":           {"aoss:CreateIndex", (*Engine).aossIndex},
	"GET ":           {"aoss:DescribeIndex", (*Engine).aossIndex},
	"HEAD ":          {"aoss:DescribeIndex", (*Engine).aossIndex},
	"DELETE ":        {"aoss:DeleteIndex", (*Engine).aossIndex},
	"GET _mapping":   {"aoss:DescribeIndex", (*Engine).aossIndex},
	"GET _mappings":  {"aoss:DescribeIndex", (*Engine).aossIndex},
	"PUT _mapping":   {"aoss:UpdateIndex", (*Engine).aossIndex},
	"PUT _mappings":  {"aoss:UpdateIndex", (*Engine).aossIndex},
	"POST _mapping":  {"aoss:UpdateIndex", (*Engine).aossIndex},
	"POST _mappings": {"aoss:UpdateIndex", (*Engine).aossIndex},
	"PUT _doc/ID":    {"aoss:WriteDocument", (*Engine).openSearchIndex},
	"DELETE _doc/ID": {"aoss:WriteDocument", (*Engine).openSearchDelete},
	"GET _doc/ID":    {"aoss:ReadDocument", (*Engine).openSearchGet},
	"GET _search":    {"aoss:ReadDocument", (*Engine).openSearchSearch},
	"POST _search":   {"aoss:ReadDocument", (*Engine).openSearchSearch},
}

func aossRoute(method string, path []string) aossOperation {
	if len(path) == 0 || path[0] == "" || path[0][0] == '_' {
		return aossOperation{}
	}
	rest := strings.Join(path[1:], "/")
	if len(path) == 3 && path[1] == "_doc" && path[2] != "" {
		rest = "_doc/ID"
	}
	return aossOperations[method+" "+rest]
}

// aossEndpoint reports a request for a collection endpoint. The service is a
// JSON protocol one, so its signing name alone does not route a path.
func aossEndpoint(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, aossPathPrefix) && restService(r) == "aoss"
}

func (e *Engine) serveOpenSearchCollection(w http.ResponseWriter, r *http.Request) bool {
	b := e.byTarget["OpenSearchServerless"]
	if b == nil || r.Header.Get("X-Amz-Target") != "" || !strings.HasPrefix(r.URL.Path, aossPathPrefix) {
		return false
	}
	if err := e.aossServe(w, r, b); err != nil {
		var f *openSearchRefusal
		if !errors.As(err, &f) {
			f = &openSearchRefusal{status: http.StatusInternalServerError, reason: "The local OpenSearch operation could not be completed."}
		}
		openSearchWriteRefusal(w, f)
	}
	return true
}

// aossServe asks IAM first, so that a caller without a permission does not
// learn which collections exist, then the network policies and then, for the
// operation of the request, the data access policies.
func (e *Engine) aossServe(w http.ResponseWriter, r *http.Request, b *binding) error {
	parts, err := openSearchPath(r, aossPathPrefix)
	if err != nil {
		return err
	}
	region, err := e.region(r, b)
	if err != nil || !aossEndpoint(r) {
		return openSearchRefuse(http.StatusForbidden, "", "Sign the request for the service aoss with the dummy TCSIM credentials in a supported Region.")
	}
	target := openSearchTarget{region: region, collection: true}
	if len(parts) < 2 || parts[0] != region {
		return target.missing()
	}
	target.domain, target.path = parts[1], parts[2:]
	if n := len(target.path); n > 1 && target.path[n-1] == "" {
		// The guide lists PUT <index>/_mapping and PUT <index>/_mappings/ alike.
		target.path = target.path[:n-1]
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	decision, err := e.cfg.Authorize(r.Context(), principal, "aoss:APIAccessAll", "arn:aws:aoss:"+region+":"+e.cfg.Account+":collection/"+target.domain)
	if err != nil {
		return err
	}
	w.Header().Set("X-Simulator-IAM-Decision", decision)
	if decision != "allowed" {
		return openSearchRefuse(http.StatusForbidden, "", "IAM evaluation: %s", decision)
	}
	reader := mskReader{r.Context(), e.store.db}
	collection, err := aossFind(reader, region, target.domain)
	var absent *fault
	if errors.As(err, &absent) {
		return target.missing()
	}
	if err != nil {
		return err
	}
	target.seq = collection.Seq
	policies, err := aossStored(reader, region, aossNetwork, "")
	if err != nil {
		return err
	}
	if !aossCovered(policies, "collection", []string{"collection", collection.Name}, "", nil) {
		w.Header().Set("X-Aoss-Response-Hint", "X01:network-policy-deny")
		return openSearchRefuse(http.StatusUnauthorized, "", "No network policy opens the collection %s to public networks.", collection.Name)
	}
	operation := aossRoute(r.Method, target.path)
	if operation.serve == nil {
		return openSearchRefuse(http.StatusNotImplemented, "", "The simulator serves PUT, GET, HEAD and DELETE of /{index}, GET, PUT and POST of /{index}/_mapping, PUT, GET and DELETE of /{index}/_doc/{id} and GET and POST of /{index}/_search on a collection endpoint; %s /%s is not implemented.", r.Method, strings.Join(target.path, "/"))
	}
	if policies, err = aossStored(reader, region, aossAccess, ""); err != nil {
		return err
	}
	caller := func(named string) bool { return latticeCallerIs(named, e.cfg.Account, principal) }
	if !aossCovered(policies, "index", []string{"index", collection.Name, target.path[0]}, operation.permission, caller) {
		w.Header().Set("X-Aoss-Response-Hint", "X01:gw-helper-deny")
		return openSearchRefuse(http.StatusForbidden, "", "No data access policy grants %s on the index %s of the collection %s to the caller.", operation.permission, target.path[0], collection.Name)
	}
	return operation.serve(e, w, r, target)
}

// aossIndex creates, describes and deletes an index and changes its mapping.
func (e *Engine) aossIndex(w http.ResponseWriter, r *http.Request, target openSearchTarget) error {
	if err := openSearchParameters(r, target, false); err != nil {
		return err
	}
	index, extend := target.path[0], len(target.path) == 2
	write := r.Method == http.MethodPut || r.Method == http.MethodPost
	var mapping openSearchMapping
	if write {
		raw, err := openSearchBody(w, r)
		if err != nil {
			return err
		}
		body, ok := openSearchObject(raw)
		if len(bytes.TrimSpace(raw)) == 0 && !extend {
			ok = true // PUT /{index} needs no body
		}
		if !ok {
			return openSearchRefuse(http.StatusBadRequest, "parse_exception", "The request body must be one JSON object that repeats no member.")
		}
		if extend {
			body = map[string]any{"mappings": body}
		}
		if mapping, err = openSearchParseSchema(body, extend); err != nil {
			return aossRefusal(err, index)
		}
	}
	tx, err := e.store.db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := openSearchOwned(tx, target); err != nil {
		return err
	}
	answer := map[string]any{"acknowledged": true}
	switch {
	case write:
		err = openSearchStoreIndex(r.Context(), tx, target.region, target.seq, index, mapping, extend)
		if !extend {
			answer["index"] = index
		}
	case r.Method == http.MethodDelete:
		err = openSearchDropIndex(r.Context(), tx, target.region, target.seq, index)
	default:
		mapping, err = openSearchLoadMapping(r.Context(), tx, target.region, target.seq, index)
		answer = map[string]any{index: mapping.schema()}
	}
	if err != nil {
		return aossRefusal(err, index)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if r.Method == http.MethodDelete {
		openSearchKick(e.store.db)
	}
	openSearchWrite(w, http.StatusOK, answer)
	return nil
}

// aossRefusal gives a refusal of the index store its OpenSearch form.
func aossRefusal(err error, index string) error {
	var f *fault
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return openSearchRefuse(http.StatusNotFound, "index_not_found_exception", "no such index [%s]", index)
	case errors.Is(err, errOpenSearchIndexExists):
		return openSearchRefuse(http.StatusBadRequest, "resource_already_exists_exception", "index [%s] already exists", index)
	case errors.As(err, &f):
		return openSearchRefuse(http.StatusBadRequest, "illegal_argument_exception", "%s", f.message)
	}
	return err
}
