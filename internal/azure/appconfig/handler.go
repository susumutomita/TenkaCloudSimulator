// Package appconfig serves the data plane of Azure App Configuration: the
// key-values, labels, locks, revisions and snapshots of the configuration
// stores that the resource catalog holds. Only the configured local owner may
// call it. No HMAC signature, Microsoft Entra token or role is checked.
package appconfig

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// ResourceType is the type of a store in the resource catalog.
const ResourceType = "Microsoft.AppConfiguration/configurationStores"

const (
	pageSize   = 100
	maxRequest = 128 << 10 // a key-value of 10 KB in the longest JSON spelling
	mediaType  = "application/vnd.microsoft.appconfig."
)

// Config names the owner, and how a store is found in the resource catalog.
type Config = dataplane.Config

// Handler serves the stores below "/<store>/".
type Handler struct {
	db  *sql.DB
	cfg Config
}

// New creates the tables. The tables of the resource catalog must exist.
func New(db *sql.DB, cfg Config) (*Handler, error) {
	cfg, err := cfg.Ready(db)
	if err == nil && cfg.Resource == nil {
		err = errors.New("the stores of App Configuration are in the resource catalog")
	}
	if err == nil {
		_, err = db.Exec(schema)
	}
	return &Handler{db, cfg}, err
}

// request is one operation in its transaction.
type request struct {
	*http.Request
	tx    *sql.Tx
	store string              // the key of its row in the resource catalog
	free  bool                // the store has the limits of the tiers Free and Developer
	base  string              // the URL of the store
	name  string              // the key or the snapshot in the path
	query map[string][]string // by names in lower case, as the official clients send them
	body  []byte
	now   time.Time
	at    int64 // the past time that Accept-Datetime asks for, or 0
}

type response struct {
	status  int
	kind    string // completes the media type
	body    any
	headers map[string]string
	// finish makes the answer from what was read, after the transaction.
	finish func() (*response, error)
}

// operation is one operation of the protocol. HEAD is served with GET.
type operation struct {
	dataplane.Operation
	run func(*request) (*response, error)
}

var keyValueExample = map[string]any{"value": "blue", "content_type": "text/plain", "tags": map[string]any{"env": "prod"}}

var operations = []operation{
	{dataplane.Operation{ID: "GetKeys", Method: "GET", Path: "/keys", Query: []string{"name", "$Select", "After"}}, (*request).names},
	{dataplane.Operation{ID: "GetKeyValues", Method: "GET", Path: "/kv", Query: []string{"key", "label", "tags", "snapshot", "$Select", "After"}}, (*request).keyValues},
	{dataplane.Operation{ID: "GetKeyValue", Method: "GET", Path: "/kv/{key}", Query: []string{"label", "tags", "$Select"}}, (*request).keyValue},
	{dataplane.Operation{ID: "PutKeyValue", Method: "PUT", Path: "/kv/{key}", Query: []string{"label"}, Body: keyValueExample}, (*request).putKeyValue},
	{dataplane.Operation{ID: "DeleteKeyValue", Method: "DELETE", Path: "/kv/{key}", Query: []string{"label"}}, (*request).deleteKeyValue},
	{dataplane.Operation{ID: "GetLabels", Method: "GET", Path: "/labels", Query: []string{"name", "$Select", "After"}}, (*request).names},
	{dataplane.Operation{ID: "PutLock", Method: "PUT", Path: "/locks/{key}", Query: []string{"label"}}, (*request).lock},
	{dataplane.Operation{ID: "DeleteLock", Method: "DELETE", Path: "/locks/{key}", Query: []string{"label"}}, (*request).lock},
	{dataplane.Operation{ID: "GetRevisions", Method: "GET", Path: "/revisions", Query: []string{"key", "label", "tags", "$Select", "After"}}, (*request).revisions},
	{dataplane.Operation{ID: "GetSnapshots", Method: "GET", Path: "/snapshots", Query: []string{"name", "status", "$Select", "After"}}, (*request).listSnapshots},
	{dataplane.Operation{ID: "GetSnapshot", Method: "GET", Path: "/snapshots/{name}", Query: []string{"$Select"}}, (*request).getSnapshot},
	{dataplane.Operation{ID: "CreateSnapshot", Method: "PUT", Path: "/snapshots/{name}",
		Body: map[string]any{"filters": []any{map[string]any{"key": "app1/*", "label": "prod"}}, "composition_type": "key", "retention_period": 3600}}, (*request).createSnapshot},
	{dataplane.Operation{ID: "UpdateSnapshot", Method: "PATCH", Path: "/snapshots/{name}", Body: map[string]any{"status": "archived"}}, (*request).updateSnapshot},
	{dataplane.Operation{ID: "GetOperationDetails", Method: "GET", Path: "/operations", Query: []string{"snapshot"}}, (*request).operation},
}

// Reference is the OpenAPI document of the operations, for a store below base.
func Reference(base string) map[string]any {
	list := make([]dataplane.Operation, 0, len(operations))
	for _, o := range operations {
		o.Query = append([]string{"api-version"}, o.Query...)
		list = append(list, o.Operation)
	}
	return dataplane.Reference("App Configuration", APIVersion, base+"/{store}",
		"Send api-version="+APIVersion+". Replace {store} with the name of a configuration store that was created through Azure Resource Manager.", list)
}

// Operations are the names of the operations in the official specification.
func Operations() []string {
	names := []string{}
	for _, o := range operations {
		names = append(names, o.ID)
	}
	return names
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("x-ms-request-id", newETag())
	out, sequence, err := h.serve(r)
	if err != nil {
		p := problemOf(err)
		out = &response{status: p.Status, body: p}
		header.Set("Content-Type", "application/problem+json; charset=utf-8")
		if p.Title == "" {
			out.body = nil
			header.Del("Content-Type")
		}
		if p.challenge != "" {
			header.Set("WWW-Authenticate", p.challenge)
		}
		if p.Status == http.StatusTooManyRequests {
			header.Set("retry-after-ms", "10")
		}
	} else {
		if out.body != nil {
			header.Set("Content-Type", mediaType+out.kind+"+json; charset=utf-8")
		}
		header.Set("Sync-Token", fmt.Sprintf("local=%s;sn=%d", base64.StdEncoding.EncodeToString([]byte(strconv.FormatInt(sequence, 10))), sequence))
		for name, value := range out.headers {
			header.Set(name, value)
		}
	}
	w.WriteHeader(out.status)
	if out.body != nil {
		_ = json.NewEncoder(w).Encode(out.body)
	}
}

// serve answers with the response and the sequence number of the store.
func (h *Handler) serve(r *http.Request) (*response, int64, error) {
	if status := h.cfg.Refused(r); status != 0 {
		return nil, 0, &problem{Status: status, Type: "about:blank", Title: http.StatusText(status), Detail: "Only the configured local Azure owner may use this store."}
	}
	store, run, q, err := h.route(r)
	if err != nil {
		return nil, 0, err
	}
	if q.body, err = dataplane.Body(r, maxRequest); err != nil {
		return nil, 0, err
	}
	if len(q.body) > 0 && !strings.Contains(r.Header.Get("Content-Type"), "json") {
		return nil, 0, &problem{Status: 415, Type: "about:blank", Title: "Unsupported Media Type", Detail: "The body must be JSON."}
	}
	if q.tx, err = h.db.BeginTx(r.Context(), nil); err != nil {
		return nil, 0, err
	}
	defer q.tx.Rollback()
	key, document, err := h.cfg.Resource(q.tx, store)
	if errors.Is(err, sql.ErrNoRows) {
		err = &problem{Status: 404, Type: "about:blank", Title: "No such configuration store", Detail: "Create it through Azure Resource Manager as " + ResourceType + "."}
	}
	if private, _ := dataplane.Network(document); err == nil && private {
		err = forbidden
	}
	settings, _ := document["properties"].(map[string]any)
	if scheme, _, _ := strings.Cut(r.Header.Get("Authorization"), " "); err == nil && settings["disableLocalAuth"] == true && strings.EqualFold(scheme, "HMAC-SHA256") {
		err = noKeys
	}
	if err != nil {
		return nil, 0, err
	}
	sku, _ := document["sku"].(map[string]any)
	tier, _ := sku["name"].(string)
	q.store, q.free = key, strings.EqualFold(tier, "Free") || strings.EqualFold(tier, "Developer")
	if err := q.expire(); err != nil {
		return nil, 0, err
	}
	out, err := run(q)
	if err != nil {
		return nil, 0, err
	}
	var sequence int64
	if err := q.tx.QueryRow("SELECT coalesce(max(seq),0) FROM azure_appconfig_revisions WHERE store=?", key).Scan(&sequence); err != nil {
		return nil, 0, err
	}
	if err = q.tx.Commit(); err == nil && out.finish != nil {
		out, err = out.finish()
	}
	return out, sequence, err
}

// route finds the operation of a request and checks its query.
func (h *Handler) route(r *http.Request) (string, func(*request) (*response, error), *request, error) {
	none := func(err error) (string, func(*request) (*response, error), *request, error) { return "", nil, nil, err }
	// The path is read as it was sent: a key can hold an encoded slash.
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	for i := range parts {
		part, err := url.PathUnescape(parts[i])
		if err != nil {
			return none(notFound)
		}
		parts[i] = part
	}
	if len(parts) < 2 || len(parts) > 3 {
		return none(notFound)
	}
	q := &request{Request: r, now: h.cfg.Now().UTC(), query: map[string][]string{}}
	path := "/" + parts[1]
	if len(parts) == 3 {
		q.name = parts[2]
		if path += "/{key}"; parts[1] == "snapshots" {
			path = "/snapshots/{name}"
		}
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	sent, err := url.ParseRequestURI(r.RequestURI) // a proxy gets the whole URL here
	if err != nil {
		sent = r.URL
	}
	q.base = scheme + "://" + r.Host + strings.TrimSuffix(sent.EscapedPath(), strings.TrimPrefix(r.URL.EscapedPath(), "/"+url.PathEscape(parts[0])))
	method, known := r.Method, false
	if method == http.MethodHead && path != "/operations" {
		method = http.MethodGet
	}
	var found *operation
	for i, o := range operations {
		if o.Path == path {
			if known = true; o.Method == method {
				found = &operations[i]
			}
		}
	}
	if !known {
		return none(notFound)
	}
	if found == nil {
		return none(&problem{Status: 405, Type: "about:blank", Title: "Method Not Allowed"})
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return none(invalid("query", "The query cannot be read."))
	}
	for name, list := range values {
		lower := strings.ToLower(name)
		if lower != "api-version" && !slices.ContainsFunc(found.Query, func(known string) bool { return strings.EqualFold(known, name) }) {
			return none(invalid(name, "The operation "+found.ID+" does not have this parameter here."))
		}
		if q.query[lower] != nil || len(list) > 1 && lower != "tags" {
			return none(invalid(name, "The parameter is given twice."))
		}
		q.query[lower] = list
	}
	switch version := q.param("api-version"); version {
	case APIVersion:
	case "":
		return none(&problem{Status: 400, Type: errorType + "invalid-argument", Title: "API version is not specified", Name: "api-version", Detail: "An API version is required, but was not specified."})
	default:
		return none(&problem{Status: 400, Type: errorType + "invalid-argument", Title: "Unsupported API version", Name: "api-version", Detail: "This simulator serves the API version " + APIVersion + "."})
	}
	if past := r.Header.Get("Accept-Datetime"); past != "" && method == http.MethodGet {
		if strings.HasPrefix(path, "/snapshots") || path == "/operations" || q.query["snapshot"] != nil {
			return none(invalid("Accept-Datetime", "A snapshot does not change with time."))
		}
		if q.at, err = pastTime(past); err != nil {
			return none(err)
		}
	}
	return parts[0], found.run, q, nil
}

func (q *request) param(name string) string {
	if list := q.query[name]; len(list) > 0 {
		return list[0]
	}
	return ""
}

// given is the value of a parameter, or nil when it is not given.
func (q *request) given(name string) *string {
	if list := q.query[name]; len(list) > 0 {
		return &list[0]
	}
	return nil
}

// selected returns a function that keeps the fields that $select names.
func (q *request) selected(fields ...string) (func(map[string]any) map[string]any, error) {
	list := q.param("$select")
	if list == "" || list == "*" {
		return func(item map[string]any) map[string]any { return item }, nil
	}
	if len(list) > maxFilter {
		return nil, invalid("$select", "The list of fields is too long.")
	}
	names := strings.Split(list, ",")
	for i := range names {
		if names[i] = strings.TrimSpace(names[i]); !slices.Contains(fields, names[i]) {
			return nil, invalid("$select", "The fields are "+strings.Join(fields, ", ")+".")
		}
	}
	return func(item map[string]any) map[string]any {
		out := map[string]any{}
		for _, name := range names {
			out[name] = item[name]
		}
		return out
	}, nil
}

var keyValueFields = []string{"key", "label", "content_type", "value", "last_modified", "tags", "description", "locked", "etag"}

// after reads the place after which the next page starts, or nil for the first.
func (q *request) after(n int) ([]string, error) {
	token := q.param("after")
	if token == "" {
		return nil, nil
	}
	var place []string
	data, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || json.Unmarshal(data, &place) != nil || len(place) != n {
		return nil, invalid("After", "The value must be that of the link to the next page.")
	}
	return place, nil
}

// page is one page of a list with the relative link to the next one, which
// starts after next. Its entity tag stands for exactly these items.
func (q *request) page(kind, list string, items []map[string]any, next []string) *response {
	return &response{finish: func() (*response, error) {
		if items == nil {
			items = []map[string]any{}
		}
		body := map[string]any{"items": items}
		out := &response{status: 200, kind: kind, body: body, headers: map[string]string{}}
		links := []string{}
		if next != nil {
			link := q.link(list, base64.RawURLEncoding.EncodeToString([]byte(encode(next))))
			body["@nextLink"] = link
			links = append(links, "<"+link+`>; rel="next"`)
		}
		sum := sha256.Sum256([]byte(encode(body)))
		etag := base64.RawURLEncoding.EncodeToString(sum[:])
		if kind == "kvset" {
			body["etag"] = etag
		}
		out.headers["ETag"] = `"` + etag + `"`
		return q.conditional(q.dated(out, list, links), etag)
	}}
}

// conditional applies the conditions of a request that only reads. When nothing
// changed, the headers stay: a client goes on to the next page with them.
func (q *request) conditional(out *response, etag string) (*response, error) {
	err := condition(q.Request, etag)
	if err == unchanged {
		return &response{status: http.StatusNotModified, headers: out.headers}, nil
	}
	return out, err
}

// link is the relative URI of the same list, from the place after.
func (q *request) link(list, after string) string {
	values := url.Values{}
	for name, given := range q.query {
		values[name] = given
	}
	if values.Del("after"); after != "" {
		values.Set("after", after)
	}
	return list + "?" + strings.ReplaceAll(values.Encode(), "+", "%20")
}

// dated adds the headers of a response that shows a past time, and the links.
func (q *request) dated(out *response, path string, links []string) *response {
	if q.at != 0 {
		out.headers["Memento-Datetime"] = time.UnixMilli(q.at).UTC().Format(http.TimeFormat)
		links = append(links, "<"+q.link(path, "")+`>; rel="original"`)
	}
	if len(links) > 0 {
		out.headers["Link"] = strings.Join(links, ", ")
	}
	return out
}

// keyValues lists the key-values of the store or of one snapshot.
func (q *request) keyValues() (*response, error) {
	from := q.current()
	if name := q.given("snapshot"); name != nil {
		if q.query["key"] != nil || q.query["label"] != nil || q.query["tags"] != nil {
			return nil, invalid("snapshot", "A snapshot is listed without other filters.")
		}
		s, err := q.snapshot(*name)
		if err != nil {
			return nil, err
		}
		from = source{"azure_appconfig_snapshot_items WHERE snapshot=?", []any{s.seq}}
	}
	match, err := newMatcher("", q.param("key"), q.given("label"), q.query["tags"], false)
	if err != nil {
		return nil, err
	}
	fields, err := q.selected(keyValueFields...)
	if err != nil {
		return nil, err
	}
	place, err := q.after(2)
	if err != nil {
		return nil, err
	}
	if place != nil {
		from.from += " AND (key,label)>(?,?)"
		from.args = append(from.args, place[0], place[1])
	}
	var items []map[string]any
	var last, next []string
	err = q.scan(from, "key,label", func(kv *keyValue) (bool, error) {
		if !match.matches(kv) {
			return true, nil
		}
		if len(items) == pageSize {
			next = last
			return false, nil
		}
		items, last = append(items, fields(kv.wire())), []string{kv.Key, kv.Label}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return q.page("kvset", "/kv", items, next), nil
}

// names lists the keys or the labels in use, each once.
func (q *request) names() (*response, error) {
	column, kind, list := "key", "keyset", "/keys"
	if strings.HasSuffix(q.URL.Path, "/labels") {
		column, kind, list = "label", "labelset", "/labels"
	}
	name := q.param("name")
	if name == "" {
		name = "*"
	}
	match, err := parseFilter("name", name, false)
	if err != nil {
		return nil, err
	}
	if _, err := q.selected("name"); err != nil {
		return nil, err
	}
	place, err := q.after(1)
	if err != nil {
		return nil, err
	}
	from := q.current()
	if place != nil {
		from.from += " AND " + column + ">?"
		from.args = append(from.args, place[0])
	}
	rows, err := q.tx.Query("SELECT DISTINCT "+column+" FROM "+from.from+" ORDER BY 1", from.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []map[string]any
	var last, next []string
	for next == nil && rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		switch {
		case !match.matches(value):
		case len(items) == pageSize:
			next = last
		default:
			items, last = append(items, map[string]any{"name": optional(value)}), []string{value}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return q.page(kind, list, items, next), nil
}

// revisions lists the states of key-values, the newest first.
func (q *request) revisions() (*response, error) {
	match, err := newMatcher("", q.param("key"), q.given("label"), q.query["tags"], true)
	if err != nil {
		return nil, err
	}
	fields, err := q.selected(keyValueFields...)
	if err != nil {
		return nil, err
	}
	place, err := q.after(1)
	if err != nil {
		return nil, err
	}
	from := source{"azure_appconfig_revisions WHERE store=?", []any{q.store}}
	if q.at != 0 {
		from.from += " AND modified<=?"
		from.args = append(from.args, q.at)
	}
	first, end, ranged, err := itemRange(q.Header.Get("Range"))
	if err != nil {
		return nil, err
	}
	if place != nil {
		if ranged {
			return nil, invalid("Range", "A range is of the whole list, not of a page.")
		}
		// The place is a number, because the revision itself can be gone by now.
		seq, err := strconv.ParseInt(place[0], 10, 64)
		if err != nil {
			return nil, invalid("After", "The value must be that of the link to the next page.")
		}
		from.from += " AND seq<?"
		from.args = append(from.args, seq)
	}
	var items []map[string]any
	var last, next []string
	total := 0
	err = q.scan(from, "seq DESC", func(kv *keyValue) (bool, error) {
		if !match.matches(kv) {
			return true, nil
		}
		total++
		if ranged {
			if total > first && total <= end+1 && len(items) < pageSize {
				items = append(items, fields(kv.wire()))
			}
			return true, nil
		}
		if len(items) == pageSize {
			next = last
			return false, nil
		}
		items, last = append(items, fields(kv.wire())), []string{kv.ETag}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if ranged && len(items) == 0 {
		return nil, &problem{Status: http.StatusRequestedRangeNotSatisfiable}
	}
	if next != nil {
		var seq int64
		if err := q.tx.QueryRow("SELECT seq FROM azure_appconfig_revisions WHERE etag=?", next[0]).Scan(&seq); err != nil {
			return nil, err
		}
		next = []string{strconv.FormatInt(seq, 10)}
	}
	page := q.page("kvset", "/revisions", items, next)
	return &response{finish: func() (*response, error) {
		out, err := page.finish()
		if err != nil {
			return nil, err
		}
		if out.headers["Accept-Ranges"] = "items"; ranged && out.status == http.StatusOK {
			out.status = http.StatusPartialContent
			out.headers["Content-Range"] = fmt.Sprintf("items %d-%d/%d", first, first+len(items)-1, total)
		}
		return out, nil
	}}, nil
}

// itemRange reads "items=first-last". A page is the most that a range returns.
func itemRange(header string) (first, end int, ranged bool, err error) {
	if header == "" {
		return 0, 0, false, nil
	}
	from, to, _ := strings.Cut(strings.TrimPrefix(header, "items="), "-")
	first, wrong := strconv.Atoi(from)
	if end = first + pageSize - 1; to != "" && wrong == nil {
		end, wrong = strconv.Atoi(to)
	}
	if wrong != nil || first < 0 || end < first || !strings.HasPrefix(header, "items=") {
		return 0, 0, false, invalid("Range", "The range must be items=first-last.")
	}
	return first, end, true, nil
}

// show is the answer with one key-value.
func (q *request) show(kv *keyValue) (*response, error) {
	fields, err := q.selected(keyValueFields...)
	if err != nil {
		return nil, err
	}
	out := &response{status: 200, kind: "kv", body: fields(kv.wire()),
		headers: map[string]string{"ETag": `"` + kv.ETag + `"`, "Last-Modified": time.UnixMilli(kv.Modified).UTC().Format(http.TimeFormat)}}
	return q.dated(out, "/kv/"+url.PathEscape(kv.Key), nil), nil
}

// addressed finds the key-value that the path and the label name, or nil.
func (q *request) addressed() (*keyValue, string, error) {
	if err := keyName(q.name); err != nil {
		return nil, "", err
	}
	label, err := labelName(q.param("label"))
	if err != nil {
		return nil, "", err
	}
	kv, err := q.find(q.name, label)
	return kv, label, err
}

// present is the key-value that the request names, if its conditions hold.
func (q *request) present() (*keyValue, error) {
	kv, _, err := q.addressed()
	if err == nil && kv == nil {
		err = notFound
	}
	if err == nil {
		err = condition(q.Request, kv.ETag)
	}
	return kv, err
}

func (q *request) keyValue() (*response, error) {
	match, err := newMatcher("", "", nil, q.query["tags"], false)
	if err != nil {
		return nil, err
	}
	kv, _, err := q.addressed()
	if err != nil {
		return nil, err
	}
	if kv == nil || !match.matches(kv) {
		return nil, notFound
	}
	out, err := q.show(kv)
	if err != nil {
		return nil, err
	}
	return q.conditional(out, kv.ETag)
}

func (q *request) putKeyValue() (*response, error) {
	old, label, err := q.addressed()
	if err != nil {
		return nil, err
	}
	etag := ""
	if old != nil {
		etag = old.ETag
	}
	if err := condition(q.Request, etag); err != nil {
		return nil, err
	}
	if old != nil && old.Locked {
		return nil, locked(old.Key)
	}
	// The official clients send the whole key-value. The key and the label of
	// the path are the ones that count, and the service sets the other three.
	var body struct {
		Key          *string            `json:"key"`
		Label        *string            `json:"label"`
		ETag         *string            `json:"etag"`
		LastModified *string            `json:"last_modified"`
		Locked       *bool              `json:"locked"`
		ContentType  *string            `json:"content_type"`
		Value        *string            `json:"value"`
		Tags         map[string]*string `json:"tags"`
		Description  *string            `json:"description"`
	}
	if len(q.body) > 0 {
		if err := dataplane.Object(q.body, &body); err != nil {
			return nil, invalid("entity", err.Error())
		}
	}
	if body.Key != nil && *body.Key != q.name || body.Label != nil && *body.Label != label {
		return nil, invalid("entity", "The key and the label must be those of the address.")
	}
	if err := checkTags(body.Tags); err != nil {
		return nil, err
	}
	if body.Tags == nil {
		body.Tags = map[string]*string{}
	}
	kv := &keyValue{Key: q.name, Label: label, ContentType: body.ContentType, Value: body.Value, Tags: body.Tags, Description: body.Description}
	if kv.bytes() > maxKeyValueBytes {
		return nil, &problem{Status: 413, Type: "about:blank", Title: "The key-value is too large", Name: "entity", Detail: "A key-value has at most 10 KB with its key, label, content type, tags and description."}
	}
	if err := q.save(old, kv); err != nil {
		return nil, err
	}
	return q.show(kv)
}

func (q *request) deleteKeyValue() (*response, error) {
	kv, _, err := q.addressed()
	if err != nil {
		return nil, err
	}
	if kv == nil {
		if err := condition(q.Request, ""); err != nil {
			return nil, err
		}
		return &response{status: http.StatusNoContent}, nil
	}
	if err := condition(q.Request, kv.ETag); err != nil {
		return nil, err
	}
	if kv.Locked {
		return nil, locked(kv.Key)
	}
	out, err := q.show(kv)
	if err == nil {
		err = q.end(kv)
	}
	return out, err
}

// lock makes a key-value read-only, or ends that. It is a change like any
// other: the key-value gets a new entity tag and a new revision.
func (q *request) lock() (*response, error) {
	kv, err := q.present()
	if err != nil {
		return nil, err
	}
	if on := q.Method == http.MethodPut; kv.Locked != on {
		changed := *kv
		changed.Locked = on
		if err := q.save(kv, &changed); err != nil {
			return nil, err
		}
		kv = &changed
	}
	return q.show(kv)
}

var snapshotFields = []string{"name", "status", "filters", "composition_type", "created", "expires", "retention_period", "size", "items_count", "tags", "description", "etag"}

func (q *request) describe(status int, s *snapshot) (*response, error) {
	fields, err := q.selected(snapshotFields...)
	if err != nil {
		return nil, err
	}
	items := "/kv?" + url.Values{"api-version": {APIVersion}, "snapshot": {s.Name}}.Encode()
	return &response{status: status, kind: "snapshot", body: fields(s.wire()), headers: map[string]string{"ETag": `"` + s.ETag + `"`,
		"Last-Modified": time.UnixMilli(s.Modified).UTC().Format(http.TimeFormat), "Link": "<" + strings.ReplaceAll(items, "+", "%20") + `>; rel="items"`}}, nil
}

func (q *request) listSnapshots() (*response, error) {
	filters := [2]filter{}
	for i, name := range []string{"name", "status"} {
		value := q.param(name)
		if value == "" {
			value = "*"
		}
		var err error
		if filters[i], err = parseFilter(name, value, false); err != nil {
			return nil, err
		}
	}
	fields, err := q.selected(snapshotFields...)
	if err != nil {
		return nil, err
	}
	place, err := q.after(1)
	if err != nil {
		return nil, err
	}
	if place == nil {
		place = []string{""}
	}
	list, err := q.snapshots("name>? ORDER BY name", place[0])
	if err != nil {
		return nil, err
	}
	var items []map[string]any
	for _, s := range list { // a store has at most one page of snapshots
		if filters[0].matches(s.Name) && filters[1].matches(s.status()) {
			items = append(items, fields(s.wire()))
		}
	}
	return q.page("snapshotset", "/snapshots", items, nil), nil
}

func (q *request) getSnapshot() (*response, error) {
	s, err := q.snapshot(q.name)
	if err != nil {
		return nil, err
	}
	out, err := q.describe(200, s)
	if err != nil {
		return nil, err
	}
	return q.conditional(out, s.ETag)
}

// createSnapshot copies the key-values at once, so the snapshot is ready in the
// response, and the operation that a client waits for has succeeded.
func (q *request) createSnapshot() (*response, error) {
	if q.name == "" {
		return nil, notFound
	}
	if err := text("name", q.name); err != nil {
		return nil, err
	}
	var body struct {
		// The service sets the first six members; the official clients send null.
		Name, Status, Created, Expires, ETag *string
		Size                                 *int64
		Items                                *int64             `json:"items_count"`
		Filters                              []snapshotFilter   `json:"filters"`
		Composition                          *string            `json:"composition_type"`
		Retention                            *int64             `json:"retention_period"`
		Tags                                 map[string]*string `json:"tags"`
		Description                          *string            `json:"description"`
	}
	if err := dataplane.Object(q.body, &body); err != nil {
		return nil, invalid("entity", err.Error())
	}
	etag := ""
	if old, err := q.snapshot(q.name); err == nil {
		etag = old.ETag
	} else if err != notFound {
		return nil, err
	}
	if err := condition(q.Request, etag); err != nil {
		return nil, err
	}
	if etag != "" {
		return nil, exists
	}
	if len(body.Filters) < 1 || len(body.Filters) > 3 {
		return nil, invalid("filters", "A snapshot has 1 to 3 filters.")
	}
	for _, f := range body.Filters {
		if f.Key == "" {
			return nil, invalid("filters", "Every filter needs a key.")
		}
	}
	now := q.now.UnixMilli()
	s := &snapshot{Name: q.name, ETag: newETag(), Created: now, Modified: now, Composition: "key", Filters: body.Filters, Tags: body.Tags, Description: body.Description}
	if s.Tags == nil {
		s.Tags = map[string]*string{}
	}
	if body.Composition != nil {
		s.Composition = *body.Composition
	}
	if s.Composition != "key" && s.Composition != "key_label" {
		return nil, invalid("composition_type", "The composition type is 'key' or 'key_label'.")
	}
	longest := maxPaidSnapshot
	if s.Retention = int64(paidRetention / time.Second); q.free {
		longest, s.Retention = freeRetention, int64(freeRetention/time.Second)
	}
	if body.Retention != nil {
		s.Retention = *body.Retention
	}
	if s.Retention < int64(minSnapshotPeriod/time.Second) || s.Retention > int64(longest/time.Second) {
		return nil, invalid("retention_period", fmt.Sprintf("The retention period is from 3600 to %d seconds in this tier.", int64(longest/time.Second)))
	}
	if err := checkTags(s.Tags); err != nil {
		return nil, err
	}
	if size := tagBytes(s.Tags); size > maxKeyValueBytes || s.Description != nil && size+len(*s.Description) > maxKeyValueBytes {
		return nil, invalid("entity", "The tags and the description have at most 10 KB.")
	}
	if err := q.capture(s); err != nil {
		return nil, err
	}
	out, err := q.describe(http.StatusCreated, s)
	if err == nil {
		out.headers["Operation-Location"] = q.base + "/operations?" + strings.ReplaceAll(url.Values{"api-version": {APIVersion}, "snapshot": {s.Name}}.Encode(), "+", "%20")
	}
	return out, err
}

// updateSnapshot archives a snapshot, which sets its end, or takes that back.
func (q *request) updateSnapshot() (*response, error) {
	s, err := q.snapshot(q.name)
	if err == nil {
		err = condition(q.Request, s.ETag)
	}
	if err != nil {
		return nil, err
	}
	var body struct{ Status string }
	if err := dataplane.Object(q.body, &body); err != nil {
		return nil, invalid("entity", err.Error())
	}
	switch {
	case body.Status != "ready" && body.Status != "archived":
		return nil, invalid("status", "The status is 'ready' or 'archived'.")
	case body.Status == s.status():
		return q.describe(200, s)
	}
	s.Expires = nil
	if body.Status == "archived" {
		s.Expires = new(q.now.UnixMilli() + s.Retention*1000)
	}
	s.ETag, s.Modified = newETag(), q.now.UnixMilli()
	if err := one(q.tx.Exec("UPDATE azure_appconfig_snapshots SET etag=?,modified=?,expires=? WHERE seq=?", s.ETag, s.Modified, s.Expires, s.seq)); err != nil {
		return nil, err
	}
	return q.describe(200, s)
}

func (q *request) operation() (*response, error) {
	s, err := q.snapshot(q.param("snapshot"))
	if err != nil {
		return nil, err
	}
	return &response{status: 200, kind: "operation", body: map[string]any{"id": strconv.FormatInt(s.seq, 10), "status": "Succeeded", "error": nil}, headers: map[string]string{}}, nil
}
