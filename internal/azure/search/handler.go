// Package search serves the data plane of Azure AI Search: the indexes, the
// documents and the synonym maps of the search services that the resource
// catalog holds, and full-text search over them. Only the configured local
// owner may call it. No API key, Microsoft Entra token or role is checked.
//
// A request reads what it needs in a short transaction. The work on texts is
// done afterwards, because the state file has one connection, and it is done
// with a budget.
package search

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// ResourceType is the type of a search service in the resource catalog.
const ResourceType = "Microsoft.Search/searchServices"

// APIVersion is the only served version of the protocol.
const APIVersion = "2026-10-01"

// The bounds of a request body. That of a batch and its number of documents
// are those of Azure.
const (
	maxBatch           = 1000
	maxBatchBytes      = 16 << 20
	maxDefinitionBytes = 1 << 20
	maxQueryBytes      = 2 << 20
)

// atOnce is the number of requests that work on texts at the same time, and
// maxWait is how long the next one waits. With maxTime, that is less than the
// time that the server has for a response. A client that sends a batch slowly
// keeps its turn meanwhile, for no longer than the server reads a request.
const atOnce = 2

var maxWait = 10 * time.Second

// Config names the owner, and how a service is found in the resource catalog.
type Config = dataplane.Config

// Handler serves the search services below "/<service>/".
type Handler struct {
	db      *sql.DB
	cfg     Config
	working chan struct{}
}

// New creates the tables. The tables of the resource catalog must exist.
func New(db *sql.DB, cfg Config) (*Handler, error) {
	cfg, err := cfg.Ready(db)
	if err == nil && cfg.Resource == nil {
		err = errors.New("the services of AI Search are in the resource catalog")
	}
	if err == nil {
		_, err = db.Exec(schema)
	}
	return &Handler{db, cfg, make(chan struct{}, atOnce)}, err
}

// failure is an answer other than success. Azure documents the statuses, but
// not the codes, which are a choice of the simulator. A message can hold a name
// from the request, but never a value of a document.
type failure struct {
	status        int
	code, message string
}

func (f *failure) Error() string { return f.code + ": " + f.message }

func bad(format string, args ...any) error {
	return &failure{400, "InvalidRequestParameter", fmt.Sprintf(format, args...)}
}

func notAllowed(format string, args ...any) error {
	return &failure{400, "OperationNotAllowed", fmt.Sprintf(format, args...)}
}

func full(format string, args ...any) error {
	return &failure{429, "QuotaExceeded", fmt.Sprintf(format, args...)}
}

func missing(what, name string) error {
	return &failure{404, "ResourceNotFound", fmt.Sprintf("No %s with the name '%.128s' was found in the service.", what, name)}
}

// failureOf returns the answer for an error. An error without one is a problem
// of the simulator and says nothing about the request.
func failureOf(err error) *failure {
	var f *failure
	switch {
	case errors.As(err, &f):
		return f
	case errors.Is(err, dataplane.ErrTooLarge):
		return &failure{413, "RequestEntityTooLarge", "The request body is too large."}
	}
	return &failure{500, "InternalServerError", "The request failed in the simulator."}
}

// request is one operation for one service.
type request struct {
	*Handler
	*operation
	ctx                       context.Context
	http                      *http.Request
	service, index, name, key string
	query                     url.Values
	header                    http.Header
	body                      []byte
}

// response has a body, which is JSON, or a text.
type response struct {
	status int
	etag   string
	body   any
	text   string
}

type operation struct {
	dataplane.Operation
	limit int64 // of the body
	run   func(*request) (*response, error)
}

var searchQuery = []string{"search", "$count", "facet", "$filter", "highlight", "highlightPostTag", "highlightPreTag", "minimumCoverage", "$orderby", "queryType", "scoringParameter",
	"scoringProfile", "scoringStatistics", "searchFields", "searchMode", "sessionId", "$select", "$skip", "$top"}

var operations = []operation{
	{dataplane.Operation{ID: "Indexes_Create", Method: "POST", Path: "/indexes", Body: map[string]any{"name": "hotels", "fields": []any{
		map[string]any{"name": "id", "type": "Edm.String", "key": true}, map[string]any{"name": "description", "type": "Edm.String"}}}}, maxDefinitionBytes, (*request).createIndex},
	{dataplane.Operation{ID: "Indexes_List", Method: "GET", Path: "/indexes", Query: []string{"$select", "search", "searchType"}}, 0, func(q *request) (*response, error) { return q.list(indexTable) }},
	{dataplane.Operation{ID: "Indexes_Get", Method: "GET", Path: "/indexes('{indexName}')"}, 0, (*request).getIndex},
	{dataplane.Operation{ID: "Indexes_CreateOrUpdate", Method: "PUT", Path: "/indexes('{indexName}')", Query: []string{"allowIndexDowntime"}, Body: map[string]any{"name": "hotels", "fields": []any{
		map[string]any{"name": "id", "type": "Edm.String", "key": true}, map[string]any{"name": "description", "type": "Edm.String"}}}}, maxDefinitionBytes, (*request).putIndex},
	{dataplane.Operation{ID: "Indexes_Delete", Method: "DELETE", Path: "/indexes('{indexName}')"}, 0, func(q *request) (*response, error) { return q.remove(indexTable, q.index) }},
	{dataplane.Operation{ID: "Indexes_GetStatistics", Method: "GET", Path: "/indexes('{indexName}')/search.stats"}, 0, (*request).statistics},
	{dataplane.Operation{ID: "Indexes_Analyze", Method: "POST", Path: "/indexes('{indexName}')/search.analyze", Body: map[string]any{"text": "A quiet hotel", "analyzer": "standard.lucene"}}, maxDefinitionBytes, (*request).analyze},
	{dataplane.Operation{ID: "Documents_Index", Method: "POST", Path: "/indexes('{indexName}')/docs/search.index", Body: map[string]any{"value": []any{
		map[string]any{"@search.action": "upload", "id": "1", "description": "A quiet hotel near the river"}}}}, maxBatchBytes, (*request).upload},
	{dataplane.Operation{ID: "Documents_Count", Method: "GET", Path: "/indexes('{indexName}')/docs/$count"}, 0, (*request).count},
	{dataplane.Operation{ID: "Documents_SearchPost", Method: "POST", Path: "/indexes('{indexName}')/docs/search.post.search", Body: map[string]any{"search": "hotel", "count": true}}, maxQueryBytes, (*request).search},
	{dataplane.Operation{ID: "Documents_SearchGet", Method: "GET", Path: "/indexes('{indexName}')/docs", Query: searchQuery}, 0, (*request).search},
	{dataplane.Operation{ID: "Documents_SuggestPost", Method: "POST", Path: "/indexes('{indexName}')/docs/search.post.suggest", Body: map[string]any{"search": "ho", "suggesterName": "sg"}}, maxQueryBytes, (*request).suggest},
	{dataplane.Operation{ID: "Documents_SuggestGet", Method: "GET", Path: "/indexes('{indexName}')/docs/search.suggest", Query: []string{"search", "suggesterName", "$filter", "fuzzy", "highlightPostTag", "highlightPreTag",
		"minimumCoverage", "$orderby", "searchFields", "$select", "$top"}}, 0, (*request).suggest},
	{dataplane.Operation{ID: "Documents_AutocompletePost", Method: "POST", Path: "/indexes('{indexName}')/docs/search.post.autocomplete", Body: map[string]any{"search": "ho", "suggesterName": "sg"}}, maxQueryBytes, (*request).complete},
	{dataplane.Operation{ID: "Documents_AutocompleteGet", Method: "GET", Path: "/indexes('{indexName}')/docs/search.autocomplete", Query: []string{"search", "suggesterName", "autocompleteMode", "$filter", "fuzzy",
		"highlightPostTag", "highlightPreTag", "minimumCoverage", "searchFields", "$top"}}, 0, (*request).complete},
	{dataplane.Operation{ID: "Documents_Get", Method: "GET", Path: "/indexes('{indexName}')/docs('{key}')", Query: []string{"$select"}}, 0, (*request).document},
	{dataplane.Operation{ID: "SynonymMaps_Create", Method: "POST", Path: "/synonymmaps", Body: map[string]any{"name": "words", "format": "solr", "synonyms": "hotel, inn"}}, maxDefinitionBytes, (*request).createSynonyms},
	{dataplane.Operation{ID: "SynonymMaps_List", Method: "GET", Path: "/synonymmaps", Query: []string{"$select", "search", "searchType"}}, 0, func(q *request) (*response, error) { return q.list(synonymTable) }},
	{dataplane.Operation{ID: "SynonymMaps_Get", Method: "GET", Path: "/synonymmaps('{synonymMapName}')"}, 0, func(q *request) (*response, error) { return q.get(synonymTable, q.name) }},
	{dataplane.Operation{ID: "SynonymMaps_CreateOrUpdate", Method: "PUT", Path: "/synonymmaps('{synonymMapName}')", Body: map[string]any{"name": "words", "format": "solr", "synonyms": "hotel, inn"}}, maxDefinitionBytes, (*request).putSynonyms},
	{dataplane.Operation{ID: "SynonymMaps_Delete", Method: "DELETE", Path: "/synonymmaps('{synonymMapName}')"}, 0, func(q *request) (*response, error) { return q.remove(synonymTable, q.name) }},
	{dataplane.Operation{ID: "GetServiceStatistics", Method: "GET", Path: "/servicestats"}, 0, (*request).serviceStatistics},
	{dataplane.Operation{ID: "GetIndexStatsSummary", Method: "GET", Path: "/indexstats", Query: []string{"search", "searchType"}}, 0, (*request).indexStatistics},
}

// Reference is the OpenAPI document of the operations, for a service below base.
func Reference(base string) map[string]any {
	list := []dataplane.Operation{}
	for _, o := range operations {
		o.Query = append([]string{"api-version"}, o.Query...)
		list = append(list, o.Operation)
	}
	return dataplane.Reference("AI Search", APIVersion, base+"/{service}",
		"Send api-version="+APIVersion+". Replace {service} with the name of a search service that was created through Azure Resource Manager. Do not send an API key.", list)
}

// Operations are the names of the served operations.
func Operations() []string {
	names := []string{}
	for _, o := range operations {
		names = append(names, o.ID)
	}
	return names
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("request-id", newID())
	header.Set("Cache-Control", "no-store")
	header.Set("OData-Version", "4.0")
	out, err := h.serve(r)
	if err != nil {
		f := failureOf(err)
		out = &response{status: f.status, body: map[string]any{"error": map[string]any{"code": f.code, "message": f.message}}}
	}
	if out.etag != "" {
		header.Set("ETag", out.etag)
	}
	switch {
	case out.text != "":
		header.Set("Content-Type", "text/plain; charset=utf-8")
	case out.body != nil:
		header.Set("Content-Type", "application/json; charset=utf-8")
	}
	w.WriteHeader(out.status)
	if ready, ok := out.body.(json.RawMessage); ok {
		_, _ = w.Write(ready)
	} else if out.body != nil {
		_ = json.NewEncoder(w).Encode(out.body)
	} else if out.text != "" {
		_, _ = w.Write([]byte(out.text))
	}
}

func (h *Handler) serve(r *http.Request) (*response, error) {
	if status := h.cfg.Refused(r); status != 0 {
		code := "Forbidden"
		if status == http.StatusUnauthorized {
			code = "Unauthorized"
		}
		return nil, &failure{status, code, "Only the configured local Azure owner may use the search services."}
	}
	if len(r.Header.Values("api-key")) > 0 {
		return nil, &failure{403, "Forbidden", "The simulator has no API keys and checks none. Send the request without the header api-key."}
	}
	for _, name := range []string{"x-ms-query-source-authorization", "x-ms-enable-elevated-read"} {
		if len(r.Header.Values(name)) > 0 {
			return nil, bad("The simulator does not have the access control for documents that the header %s is for.", name)
		}
	}
	q, err := route(r)
	if err != nil {
		return nil, err
	}
	q.Handler, q.ctx, q.header, q.http = h, r.Context(), r.Header, r
	if q.limit > 0 && !strings.Contains(r.Header.Get("Content-Type"), "json") {
		return nil, &failure{415, "UnsupportedMediaType", "The request body must be JSON."}
	}
	// A batch waits for its turn first, so that few of its size are in memory.
	if q.limit != maxBatchBytes {
		if q.body, err = dataplane.Body(r, q.limit); err != nil {
			return nil, err
		}
	}
	return q.run(q)
}

// quoted is the form of a name in a path, such as indexes('hotels'). In the
// name, two quotation marks stand for one.
var quoted = regexp.MustCompile(`^([a-z]+)\('((?:[^']|'')*)'\)$`)

// split returns the parts of a path. A name in quotation marks keeps the first
// of them, so that it is never taken for the word of an operation. The
// documentation also has paths without them, such as indexes/hotels/docs/search.
func split(r *http.Request) ([]string, error) {
	var out []string
	for part := range strings.SplitSeq(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/") {
		part, err := url.PathUnescape(part)
		if err != nil || len(out) > 8 || len(part) > 4096 {
			return nil, bad("The path cannot be read.")
		}
		if m := quoted.FindStringSubmatch(part); m != nil && len(out) > 0 {
			out = append(out, m[1], "'"+strings.ReplaceAll(m[2], "''", "'"))
			continue
		}
		out = append(out, part)
	}
	return out, nil
}

// route finds the service and the operation of a request and checks its query.
func route(r *http.Request) (*request, error) {
	parts, err := split(r)
	if err != nil {
		return nil, err
	}
	q, known := &request{service: parts[0]}, false
	for i := range operations {
		if o := &operations[i]; q.operation == nil && q.match(o, parts[1:]) {
			if known = true; o.Method == r.Method {
				q.operation = o
			}
		}
	}
	first := ""
	if len(parts) > 1 {
		first = parts[1]
	}
	switch {
	case !known && slices.Contains([]string{"indexers", "datasources", "skillsets", "aliases", "knowledgebases", "knowledgesources"}, first):
		return nil, &failure{501, "NotImplemented", "The simulator has no " + first + "."}
	case !known:
		return nil, &failure{404, "NotFound", "There is no such operation."}
	case q.operation == nil:
		return nil, &failure{405, "MethodNotAllowed", "The method is not allowed here."}
	}
	if q.query, err = url.ParseQuery(r.URL.RawQuery); err != nil {
		return nil, bad("The query cannot be read.")
	}
	for name, values := range q.query {
		if name != "api-version" && !slices.Contains(q.Query, name) || len(values) != 1 && name != "facet" {
			return nil, bad("The operation %s does not have the query parameter %.64q, or it is given twice.", q.ID, name)
		}
	}
	if q.query.Get("api-version") != APIVersion {
		return nil, bad("The query parameter api-version must be %s.", APIVersion)
	}
	return q, nil
}

// match compares a path with that of an operation and reads its names.
func (q *request) match(o *operation, parts []string) bool {
	names := map[string]string{}
	at := 0
	for word := range strings.SplitSeq(strings.TrimPrefix(o.Path, "/"), "/") {
		word, name, named := strings.Cut(word, "('")
		if at == len(parts) || parts[at] != word && parts[at] != strings.TrimPrefix(strings.TrimPrefix(word, "search."), "post.") {
			return false
		}
		if at++; !named {
			continue
		}
		if at == len(parts) {
			return false
		}
		names[strings.TrimSuffix(name, "')")] = strings.TrimPrefix(parts[at], "'")
		at++
	}
	if at != len(parts) {
		return false
	}
	q.index, q.name, q.key = names["{indexName}"], names["{synonymMapName}"], names["{key}"]
	return true
}

// session is a transaction for one service.
type session struct {
	tx      *sql.Tx
	service string // its key in the resource catalog
}

// in runs work in a transaction. The service must exist and be open.
func (q *request) in(run func(*session) error) error {
	tx, err := q.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	key, document, err := q.cfg.Resource(tx, q.service)
	if errors.Is(err, sql.ErrNoRows) {
		err = &failure{404, "ServiceNotFound", "There is no such search service. Create it through Azure Resource Manager as " + ResourceType + "."}
	}
	if err != nil {
		return err
	}
	properties, _ := document["properties"].(map[string]any)
	rules, _ := properties["networkRuleSet"].(map[string]any)
	addresses, _ := rules["ipRules"].([]any)
	if private, _ := dataplane.Network(document); private || len(addresses) > 0 {
		return &failure{403, "Forbidden", "The network settings of the search service let no local caller in."}
	}
	if err := run(&session{tx, key}); err != nil {
		return err
	}
	return tx.Commit()
}

// work waits for its turn and runs work with a budget. The answer is written
// before the turn ends: all that stays after it is a text of a bounded length.
func (q *request) work(run func(*budget) (*response, error)) (*response, error) {
	wait := time.NewTimer(maxWait)
	defer wait.Stop()
	select {
	case q.working <- struct{}{}:
		defer func() { <-q.working }()
	case <-wait.C:
		return nil, &failure{503, "ServiceUnavailable", "The simulator works on other requests. Try again later."}
	case <-q.ctx.Done():
		return nil, q.ctx.Err()
	}
	b := newBudget(q.ctx)
	return within(func() (*response, error) {
		out, err := run(b)
		if err != nil {
			return nil, err
		}
		text, err := json.Marshal(out.body)
		b.answer(len(text))
		out.body = json.RawMessage(text)
		return out, err
	})
}

// context is the member @odata.context of an answer, unless the client does
// not want it.
func (q *request) context(rest string) string {
	if strings.Contains(q.header.Get("Accept"), "odata.metadata=none") {
		return ""
	}
	return "https://" + q.service + ".search.windows.net/" + rest
}

// answer is a JSON object with the context, if there is one.
func (q *request) answer(rest string, members map[string]any) map[string]any {
	if c := q.context(rest); c != "" {
		members["@odata.context"] = c
	}
	return members
}

// shown is a definition as clients read it.
func (o *object) shown() (map[string]any, error) {
	out := map[string]any{}
	err := json.Unmarshal([]byte(o.text), &out)
	out["@odata.etag"] = o.etag
	return out, err
}

func (q *request) object(t table, o *object, status int) (*response, error) {
	body, err := o.shown()
	if err != nil {
		return nil, err
	}
	return &response{status: status, etag: o.etag, body: q.answer("$metadata#"+t.set+"/$entity", body)}, nil
}

func (q *request) get(t table, name string) (*response, error) {
	var o *object
	if err := q.in(func(s *session) (err error) { o, err = s.find(t, name); return err }); err != nil {
		return nil, err
	}
	if o == nil {
		return nil, missing(t.what, name)
	}
	return q.object(t, o, 200)
}

// listed returns the test for the names that a listing is asked for.
func (q *request) listed() (func(name string) bool, error) {
	if kind := q.query.Get("searchType"); kind != "" && kind != "prefix" {
		return nil, bad("searchType must be prefix.")
	}
	return func(name string) bool { return strings.HasPrefix(name, q.query.Get("search")) }, nil
}

func (q *request) list(t table) (*response, error) {
	wanted, err := q.listed()
	if err != nil {
		return nil, err
	}
	members, err := list("$select", q.query.Get("$select"))
	if err != nil {
		return nil, err
	}
	var all []object
	if err := q.in(func(s *session) (err error) { all, err = s.objects(t); return err }); err != nil {
		return nil, err
	}
	out := []any{}
	for _, o := range all {
		if !wanted(o.name) {
			continue
		}
		shown, err := o.shown()
		if err != nil {
			return nil, err
		}
		if len(members) > 0 && !slices.Contains(members, "*") {
			for name := range shown {
				if !slices.Contains(members, name) {
					delete(shown, name)
				}
			}
		}
		out = append(out, shown)
	}
	return &response{status: 200, body: q.answer("$metadata#"+t.set, map[string]any{"value": out})}, nil
}

// allowed checks If-Match and If-None-Match. old is nil if there is no object.
func (q *request) allowed(old *object) error {
	match, none := q.header.Get("If-Match"), q.header.Get("If-None-Match")
	has := func(tags string) bool {
		return old != nil && (strings.TrimSpace(tags) == "*" || slices.ContainsFunc(strings.Split(tags, ","), func(tag string) bool { return strings.TrimSpace(tag) == old.etag }))
	}
	if match != "" && !has(match) || none != "" && has(none) {
		return &failure{412, "PreconditionFailed", "The condition of the request for the ETag of the object is not met."}
	}
	return nil
}

func (q *request) remove(t table, name string) (*response, error) {
	err := q.in(func(s *session) error {
		old, err := s.find(t, name)
		if err == nil {
			err = q.allowed(old)
		}
		if err == nil && old == nil {
			err = missing(t.what, name)
		}
		if err != nil {
			return err
		}
		return one(s.tx.Exec("DELETE FROM "+t.name+" WHERE id=?", old.id))
	})
	return &response{status: 204}, err
}

// put creates an object, or changes it unless it must be new. check is asked
// before the write.
func (q *request) put(t table, name string, definition any, mustBeNew bool, check func(*session, *object) error) (*response, error) {
	var saved *object
	status := 201
	err := q.in(func(s *session) error {
		old, err := s.find(t, name)
		if err != nil {
			return err
		}
		if old != nil && mustBeNew {
			return &failure{409, "ResourceNameAlreadyInUse", fmt.Sprintf("There is already an object of the kind %s with the name '%s'.", t.what, name)}
		}
		if err := errors.Join(q.allowed(old), check(s, old)); err != nil {
			return err
		}
		if old != nil {
			status = 200
		}
		saved, err = s.save(t, old, name, definition)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.object(t, saved, status)
}

func (q *request) createIndex() (*response, error) {
	x, err := readIndex(q.body)
	if err != nil {
		return nil, err
	}
	return q.put(indexTable, x.Name, x.definition, true, func(s *session, _ *object) error { return s.knows(x) })
}

func (q *request) putIndex() (*response, error) {
	downtime := q.query.Get("allowIndexDowntime")
	if !slices.Contains([]string{"", "true", "false"}, downtime) {
		return nil, bad("allowIndexDowntime must be true or false.")
	}
	x, err := readIndex(q.body)
	if err != nil {
		return nil, err
	}
	if x.Name != q.index {
		return nil, bad("The name in the path and the name of the index are different.")
	}
	return q.put(indexTable, x.Name, x.definition, false, func(s *session, old *object) error {
		if err := s.knows(x); err != nil || old == nil {
			return err
		}
		before, err := old.index()
		if err != nil {
			return err
		}
		return x.follows(before, downtime == "true")
	})
}

// index reads a stored definition.
func (o *object) index() (*index, error) {
	d := &definition{}
	if err := json.Unmarshal([]byte(o.text), d); err != nil {
		return nil, err
	}
	x, err := d.ready()
	if err != nil {
		return nil, fmt.Errorf("a stored index cannot be read: %s", err)
	}
	return x, nil
}

// knows checks that the synonym maps of an index exist.
func (s *session) knows(x *index) error {
	maps, err := s.objects(synonymTable)
	if err != nil {
		return err
	}
	for _, f := range x.searchable {
		for _, name := range f.SynonymMaps {
			if !slices.ContainsFunc(maps, func(m object) bool { return m.name == name }) {
				return bad("The field %s: there is no synonym map %.128q.", f.path, name)
			}
		}
	}
	return nil
}

func (q *request) getIndex() (*response, error) { return q.get(indexTable, q.index) }

func (q *request) createSynonyms() (*response, error) {
	m, err := readSynonyms(q.body)
	if err != nil {
		return nil, err
	}
	return q.put(synonymTable, m.Name, m, true, func(*session, *object) error { return nil })
}

func (q *request) putSynonyms() (*response, error) {
	m, err := readSynonyms(q.body)
	if err != nil {
		return nil, err
	}
	if m.Name != q.name {
		return nil, bad("The name in the path and the name of the synonym map are different.")
	}
	return q.put(synonymTable, m.Name, m, false, func(*session, *object) error { return nil })
}

// found returns the index of the request.
func (q *request) found(s *session) (*object, error) {
	o, err := s.find(indexTable, q.index)
	if err == nil && o == nil {
		err = missing("index", q.index)
	}
	return o, err
}

func (q *request) statistics() (*response, error) {
	var u usage
	if err := q.in(func(s *session) error {
		o, err := q.found(s)
		if err == nil {
			u, err = s.usage(o.id)
		}
		return err
	}); err != nil {
		return nil, err
	}
	return &response{status: 200, body: q.answer("$metadata#Microsoft.Azure.Search.V2026_10_01.IndexStatistics", map[string]any{"documentCount": u.documents, "storageSize": u.bytes, "vectorIndexSize": 0})}, nil
}

func (q *request) count() (*response, error) {
	var u usage
	err := q.in(func(s *session) error {
		o, err := q.found(s)
		if err == nil {
			u, err = s.usage(o.id)
		}
		return err
	})
	return &response{status: 200, text: strconv.Itoa(u.documents)}, err
}

// summary returns the use of each index, and the synonym maps.
func (q *request) summary() (names []string, all []usage, maps int, err error) {
	err = q.in(func(s *session) error {
		indexes, err := s.objects(indexTable)
		if err != nil {
			return err
		}
		for _, o := range indexes {
			u, err := s.usage(o.id)
			if err != nil {
				return err
			}
			names, all = append(names, o.name), append(all, u)
		}
		list, err := s.objects(synonymTable)
		maps = len(list)
		return err
	})
	return names, all, maps, err
}

func (q *request) indexStatistics() (*response, error) {
	wanted, err := q.listed()
	if err != nil {
		return nil, err
	}
	names, all, _, err := q.summary()
	if err != nil {
		return nil, err
	}
	list := []any{}
	for i, u := range all {
		if !wanted(names[i]) {
			continue
		}
		list = append(list, map[string]any{"name": names[i], "documentCount": u.documents, "storageSize": u.bytes, "vectorIndexSize": 0})
	}
	return &response{status: 200, body: q.answer("$metadata#Collection(Microsoft.Azure.Search.V2026_10_01.IndexStatisticsSummary)", map[string]any{"value": list})}, nil
}

func (q *request) serviceStatistics() (*response, error) {
	_, all, maps, err := q.summary()
	if err != nil {
		return nil, err
	}
	var sum usage
	for _, u := range all {
		sum.documents, sum.bytes = sum.documents+u.documents, sum.bytes+u.bytes
	}
	counter := func(used, quota int) map[string]any { return map[string]any{"usage": used, "quota": quota} }
	return &response{status: 200, body: q.answer("$metadata#Microsoft.Azure.Search.V2026_10_01.ServiceStatistics", map[string]any{
		"counters": map[string]any{"documentCount": counter(sum.documents, maxIndexes*maxDocuments), "indexesCount": counter(len(all), maxIndexes), "storageSize": counter(sum.bytes, maxStoredBytes),
			"synonymMaps": counter(maps, maxSynonymMaps), "indexersCount": counter(0, 0), "dataSourcesCount": counter(0, 0), "skillsetCount": counter(0, 0), "aliasesCount": counter(0, 0), "vectorIndexSize": counter(0, 0)},
		"limits": map[string]any{"maxFieldsPerIndex": maxFields, "maxFieldNestingDepthPerIndex": maxFieldDepth, "maxComplexCollectionFieldsPerIndex": maxComplexes, "maxComplexObjectsInCollectionsPerDocument": maxObjects,
			"maxStoragePerIndex": maxIndexBytes},
	})}, nil
}

// load reads the index of the request, and what run needs besides it.
func (q *request) load(run func(*session, *object) error) (*index, error) {
	var o *object
	if err := q.in(func(s *session) (err error) {
		if o, err = q.found(s); err != nil {
			return err
		}
		return run(s, o)
	}); err != nil {
		return nil, err
	}
	return o.index()
}

func (q *request) analyze() (*response, error) {
	var r struct {
		Text       string   `json:"text"`
		Analyzer   string   `json:"analyzer"`
		Tokenizer  string   `json:"tokenizer"`
		Normalizer string   `json:"normalizer"`
		Filters    []string `json:"tokenFilters"`
		Chars      []string `json:"charFilters"`
	}
	if dataplane.Object(q.body, &r) != nil {
		return nil, bad("The request must have the member text and one of analyzer, tokenizer and normalizer.")
	}
	x, err := q.load(func(*session, *object) error { return nil })
	if err != nil {
		return nil, err
	}
	given := 0
	for _, name := range []string{r.Analyzer, r.Tokenizer, r.Normalizer} {
		given += truth(name != "")
	}
	if given != 1 || r.Tokenizer == "" && len(r.Filters) > 0 || len(r.Chars) > 0 {
		return nil, bad("Set one of analyzer, tokenizer and normalizer. tokenFilters can only be set with a tokenizer, and the simulator has no character filters.")
	}
	if r.Tokenizer != "" {
		// The tokenizer and its filters are an analyzer of this request only.
		r.Analyzer = "request"
		x.Analyzers = []*component{{Type: "#Microsoft.Azure.Search.CustomAnalyzer", Name: r.Analyzer, Tokenizer: &r.Tokenizer, TokenFilters: r.Filters}}
	}
	parts, err := x.components()
	if err != nil {
		return nil, err
	}
	a := parts.analyzers[r.Analyzer]
	if normalize := parts.normalizers[r.Normalizer]; normalize != nil {
		a = &analyzer{split: whole(0), filters: []func(*budget, []token) []token{change(normalize)}}
	}
	if a == nil {
		return nil, bad("The simulator does not have the analyzer or normalizer. Analyzers: %s. Normalizers: %s.", known(parts.analyzers), known(parts.normalizers))
	}
	return q.work(func(b *budget) (*response, error) {
		// The offsets are in UTF-16 units, as those of Azure.
		units, sum := make([]int, len(r.Text)+1), 0
		for i, c := range r.Text {
			units[i], sum = sum, sum+utf16.RuneLen(c)
		}
		units[len(r.Text)] = sum
		out := []any{}
		for _, t := range a.tokens(b, r.Text) {
			b.keep(512 + len(t.text))
			b.say(64 + len(t.text))
			out = append(out, map[string]any{"token": t.text, "startOffset": units[t.start], "endOffset": units[t.end], "position": t.position})
		}
		return &response{status: 200, body: q.answer("$metadata#Microsoft.Azure.Search.V2026_10_01.AnalyzeResult", map[string]any{"tokens": out})}, nil
	})
}

func (q *request) document() (*response, error) {
	var e *entry
	x, err := q.load(func(s *session, o *object) (err error) {
		e, err = s.entry(o.id, q.key)
		return err
	})
	if err != nil {
		return nil, err
	}
	if !e.exists {
		return nil, &failure{404, "ResourceNotFound", "The index has no document with this key."}
	}
	shown, err := (&query{x: x}).selection(q.query.Get("$select"))
	if err != nil {
		return nil, err
	}
	return q.work(func(b *budget) (*response, error) {
		out := &bytes.Buffer{}
		out.WriteByte('{')
		c := q.context("indexes('" + x.Name + "')/$metadata#docs(*)/$entity")
		if c != "" {
			data, err := json.Marshal(c)
			if err != nil {
				return nil, err
			}
			out.WriteString(`"@odata.context":` + string(data))
		}
		writeMembers(b, out, x.root, x.decode(b, e.body), shown, true, c == "")
		out.WriteByte('}')
		return &response{status: 200, body: json.RawMessage(out.Bytes())}, nil
	})
}

// upload runs an indexing batch. The definition and the documents are read in
// transactions of their own and the results are written in another one, with the
// work between them. If the index changed in the meantime, the work is done
// again.
func (q *request) upload() (*response, error) {
	return q.work(func(b *budget) (_ *response, err error) {
		if q.body, err = dataplane.Body(q.http, q.limit); err != nil {
			return nil, err
		}
		b.until = time.Now().Add(maxTime) // the time of the client does not count
		for range 3 {
			b.made = maxMade // nothing is left of the attempt before
			if out, err := q.attempt(b); !errors.Is(err, errChanged) {
				return out, err
			}
		}
		return nil, &failure{503, "ServiceUnavailable", "The index was changed by other requests at the same time. Try again."}
	})
}

var errChanged = errors.New("the index was changed by another request")

func (q *request) attempt(b *budget) (*response, error) {
	var id, revision int64
	x, err := q.load(func(s *session, o *object) error {
		id = o.id
		return s.tx.QueryRow("SELECT revision FROM azure_search_indexes WHERE id=?", id).Scan(&revision)
	})
	if err != nil {
		return nil, err
	}
	actions, err := x.batch(b, q.body)
	if err != nil {
		return nil, err
	}
	var u usage
	entries, order := map[string]*entry{}, []string{}
	if err := q.in(func(s *session) (err error) {
		for _, a := range actions {
			if entries[a.key] == nil {
				if entries[a.key], err = s.entry(id, a.key); err != nil {
					return err
				}
				order = append(order, a.key)
			}
		}
		u, err = s.usage(id)
		return err
	}); err != nil {
		return nil, err
	}
	results, status := []any{}, 200
	for _, a := range actions {
		code, err := x.apply(b, a, entries[a.key], &u)
		result := map[string]any{"key": a.key, "status": err == nil, "errorMessage": nil, "statusCode": code}
		if err != nil {
			f := failureOf(err)
			result["errorMessage"], result["statusCode"], status = f.message, f.status, 207
		}
		results = append(results, result)
	}
	if err := q.in(func(s *session) error {
		// The revision is that of the definition and of the documents that were
		// read: another write changed it.
		changed, err := s.tx.Exec("UPDATE azure_search_indexes SET revision=revision+1 WHERE id=? AND revision=?", id, revision)
		if err != nil {
			return err
		}
		if n, err := changed.RowsAffected(); err != nil || n == 0 {
			return errors.Join(err, errChanged)
		}
		for _, key := range order {
			switch e := entries[key]; {
			case !e.changed:
			case e.exists:
				err = one(s.tx.Exec("INSERT INTO azure_search_documents(owner,key,size,terms,body) VALUES(?,?,?,?,?) ON CONFLICT(owner,key) DO UPDATE SET size=excluded.size,terms=excluded.terms,body=excluded.body",
					id, key, e.size, e.terms, e.body))
			case e.was:
				err = one(s.tx.Exec("DELETE FROM azure_search_documents WHERE owner=? AND key=?", id, key))
			}
			if err != nil {
				return err
			}
		}
		return s.fits()
	}); err != nil {
		return nil, err
	}
	return &response{status: status, body: q.answer("indexes('"+x.Name+"')/$metadata#Collection(Microsoft.Azure.Search.V2026_10_01.IndexResult)", map[string]any{"value": results})}, nil
}

// apply runs one action on a document and returns its status.
func (x *index) apply(b *budget, a *action, e *entry, u *usage) (int, error) {
	document := a.document
	switch {
	case a.kind == "delete":
		if e.exists {
			u.documents, u.bytes, u.terms = u.documents-1, u.bytes-e.size, u.terms-e.terms
			*e = entry{was: e.was, changed: true}
		}
		return 200, nil
	case a.kind == "merge" && !e.exists:
		return 0, &failure{404, "ResourceNotFound", "Document not found."}
	case a.kind != "upload" && e.exists:
		document = merge(x.root, x.decode(b, e.body), document)
	}
	body, size, terms, err := x.weigh(b, document)
	if err != nil {
		return 0, err
	}
	next := usage{u.documents + truth(!e.exists), u.bytes + size - e.size, u.terms + terms - e.terms}
	if next.documents > maxDocuments && !e.exists || next.bytes > maxIndexBytes && size > e.size || next.terms > maxIndexTerms && terms > e.terms {
		return 0, full("An index has at most %d documents with %d bytes and %d terms.", maxDocuments, maxIndexBytes, maxIndexTerms)
	}
	status := 201
	if e.exists {
		status = 200
	}
	*u, *e = next, entry{exists: true, was: e.was, changed: true, size: size, terms: terms, body: body}
	return status, nil
}

// querying reads the index, its synonym maps and its documents, and runs a
// query on them.
func (q *request) querying(run func(*budget, *query, []string) (*response, error)) (*response, error) {
	return q.work(func(b *budget) (*response, error) {
		var maps []object
		var documents []string
		x, err := q.load(func(s *session, o *object) (err error) {
			if maps, err = s.objects(synonymTable); err == nil {
				documents, err = s.documents(o.id)
			}
			return err
		})
		if err != nil {
			return nil, err
		}
		all := &query{x: x, synonyms: map[string][]rule{}}
		for _, o := range maps {
			m := &synonymMap{}
			if err := json.Unmarshal([]byte(o.text), m); err != nil {
				return nil, err
			}
			b.work(len(o.text))
			if all.synonyms[o.name], err = m.rules(); err != nil {
				return nil, err
			}
		}
		return run(b, all, documents)
	})
}

func (q *request) search() (*response, error) {
	r := &searchRequest{}
	if q.Method == "GET" {
		if err := q.parameters(r, map[string]string{"$count": "count", "$filter": "filter", "$orderby": "orderby", "$select": "select", "$skip": "skip", "$top": "top",
			"facet": "facets", "scoringParameter": "scoringParameters"}); err != nil {
			return nil, err
		}
	} else if dataplane.Object(q.body, r) != nil {
		return nil, errQuery
	}
	if err := r.check(); err != nil {
		return nil, err
	}
	return q.querying(func(b *budget, all *query, documents []string) (*response, error) {
		found, err := all.run(b, r, documents)
		if err != nil {
			return nil, err
		}
		body := q.answer("indexes('"+all.x.Name+"')/$metadata#docs(*)", map[string]any{"value": found.items})
		if r.Count != nil && *r.Count {
			body["@odata.count"] = found.count
		}
		if r.MinimumCoverage != nil {
			body["@search.coverage"] = 100.0
		}
		if found.facets != nil {
			body["@search.facets"] = found.facets
		}
		if found.more != nil {
			// As in Azure, the link needs the same method as this request, and the
			// parameters for the next page are the body of a POST.
			path := "https://" + q.service + ".search.windows.net/indexes('" + all.x.Name + "')/docs"
			query := url.Values{}
			if q.Method == "GET" {
				for name, values := range q.query {
					query[name] = values
				}
				query.Set("$skip", strconv.Itoa(*found.more.Skip))
				if found.more.Top != nil {
					query.Set("$top", strconv.Itoa(*found.more.Top))
				}
			} else {
				path += "/search.post.search"
				query.Set("api-version", APIVersion)
			}
			body["@odata.nextLink"], body["@search.nextPageParameters"] = path+"?"+query.Encode(), found.more
		}
		return &response{status: 200, body: body}, nil
	})
}

var errQuery = bad("The query must be one JSON object. It has an unknown or repeated member, or a value of the wrong type.")

// parameters reads the query parameters of a GET into the body of a POST.
func (q *request) parameters(target any, names map[string]string) error {
	members := map[string]any{}
	for name, values := range q.query {
		member, value := name, any(values[0])
		if names[name] != "" {
			member = names[name]
		}
		switch member {
		case "api-version":
			continue
		case "facets", "scoringParameters":
			value = values
		case "count", "fuzzy":
			flag, err := strconv.ParseBool(values[0])
			if err != nil {
				return bad("%s must be true or false.", name)
			}
			value = flag
		case "skip", "top", "minimumCoverage":
			if !json.Valid([]byte(values[0])) {
				return bad("%s must be a number.", name)
			}
			value = json.Number(values[0])
		}
		members[member] = value
	}
	data, err := json.Marshal(members)
	if err != nil || dataplane.Object(data, target) != nil {
		return errQuery
	}
	return nil
}

func (q *request) typing() (*suggestRequest, error) {
	r := &suggestRequest{}
	if q.Method == "GET" {
		if err := q.parameters(r, map[string]string{"$filter": "filter", "$orderby": "orderby", "$select": "select", "$top": "top"}); err != nil {
			return nil, err
		}
	} else if dataplane.Object(q.body, r) != nil {
		return nil, errQuery
	}
	return r, r.check()
}

func (q *request) suggest() (*response, error) {
	r, err := q.typing()
	if err == nil && r.Mode != "" {
		err = errQuery
	}
	if err != nil {
		return nil, err
	}
	return q.querying(func(b *budget, all *query, documents []string) (*response, error) {
		items, err := all.suggest(b, r, documents)
		return q.covered(r, "indexes('"+all.x.Name+"')/$metadata#docs(*)", items), err
	})
}

func (q *request) complete() (*response, error) {
	r, err := q.typing()
	if err == nil && r.OrderBy+r.Select != "" {
		err = errQuery
	}
	if err != nil {
		return nil, err
	}
	return q.querying(func(b *budget, all *query, documents []string) (*response, error) {
		items, err := all.complete(b, r, documents)
		return q.covered(r, "indexes('"+all.x.Name+"')/$metadata#Collection(Microsoft.Azure.Search.V2026_10_01.AutocompleteItem)", items), err
	})
}

func (q *request) covered(r *suggestRequest, context string, items any) *response {
	body := q.answer(context, map[string]any{"value": items})
	if r.MinimumCoverage != nil {
		body["@search.coverage"] = 100.0
	}
	return &response{status: 200, body: body}
}

func newID() string {
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

func newETag() string {
	id := make([]byte, 8)
	_, _ = rand.Read(id)
	return fmt.Sprintf(`"0x%X"`, id)
}
