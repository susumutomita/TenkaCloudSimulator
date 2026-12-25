package cosmos

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
)

const (
	management = "2026-03-15"
	orders     = "/acct/dbs/shop/colls/orders"
)

type host struct {
	*datatest.Host
	t *testing.T
}

// newHost has an account with the database "shop" and the container "orders",
// whose partition key is /city.
func newHost(t *testing.T) host {
	t.Helper()
	return openHost(t, func(db *sql.DB, cfg Config) (http.Handler, error) { return New(db, cfg) })
}

func openHost(t *testing.T, open func(*sql.DB, Config) (http.Handler, error)) host {
	t.Helper()
	h := host{datatest.New(t, ResourceType, open), t}
	h.account("acct", nil)
	h.Resource(management, "acct/sqlDatabases/shop", map[string]any{"properties": map[string]any{"resource": map[string]any{"id": "shop"}}})
	h.container("orders", "/city", nil)
	return h
}

func (h host) account(name string, more map[string]any) {
	h.t.Helper()
	properties := map[string]any{"databaseAccountOfferType": "Standard", "locations": []any{map[string]any{"locationName": "eastus", "failoverPriority": 0}}}
	for name, value := range more {
		properties[name] = value
	}
	h.Resource(management, name, map[string]any{"location": "eastus", "kind": "GlobalDocumentDB", "properties": properties})
}

func (h host) container(name, path string, ttl any) {
	h.t.Helper()
	resource := map[string]any{"id": name, "partitionKey": map[string]any{"paths": []any{path}, "kind": "Hash"}}
	if ttl != nil {
		resource["defaultTtl"] = ttl
	}
	h.Resource(management, "acct/sqlDatabases/shop/containers/"+name, map[string]any{"properties": map[string]any{"resource": resource}})
}

func in(partition string) string { return "x-ms-documentdb-partitionkey: [" + partition + "]" }

// want sends a request for documents of a partition and checks the answer.
func (h host) want(request, body, partition string, status int, parts ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	w := h.Call(request, body, in(partition))
	datatest.Check(h.t, request+" "+clip(body), w, status, parts...)
	return w
}

func (h host) add(documents ...string) {
	h.t.Helper()
	for _, document := range documents {
		var d struct{ City any }
		if err := json.Unmarshal([]byte(document), &d); err != nil {
			h.t.Fatal(err)
		}
		partition, _ := json.Marshal(d.City)
		h.want("POST "+orders+"/docs", document, string(partition), 201)
	}
}

func queryBody(query string, parameters ...any) string {
	list := []any{}
	for i := 0; i < len(parameters); i += 2 {
		list = append(list, map[string]any{"name": parameters[i], "value": parameters[i+1]})
	}
	body, _ := json.Marshal(map[string]any{"query": query, "parameters": list})
	return string(body)
}

// query sends a query across the partitions.
func (h host) query(body string, headers ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.Call("POST "+orders+"/docs", body, append([]string{"Content-Type: application/query+json", "x-ms-documentdb-isquery: True",
		"x-ms-documentdb-query-enablecrosspartition: true"}, headers...)...)
}

// results are the results of a page and the token of the next one.
func (h host) results(w *httptest.ResponseRecorder) (string, string) {
	h.t.Helper()
	var page struct {
		Documents json.RawMessage
		Count     int `json:"_count"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); w.Code != 200 || err != nil || w.Header().Get("x-ms-item-count") != fmt.Sprint(page.Count) {
		h.t.Fatalf("%d %.600s", w.Code, w.Body)
	}
	return string(page.Documents), w.Header().Get("x-ms-continuation")
}

// Only the owner calls an account, and without the credentials of Azure, which
// the simulator cannot check.
func TestAccess(t *testing.T) {
	h := newHost(t)
	for subject, status := range map[string]int{"": 401, "other": 403} {
		h.Subject = subject
		h.Want("GET /acct/", "", status, "code", "message")
		h.Want("GET /none/dbs", "", status)
	}
	h.Subject = "owner"
	for _, value := range []string{"type%3dmaster%26ver%3d1.0%26sig%3dabc", "type=aad&ver=1.0&sig=e", ""} {
		datatest.Check(t, "Authorization", h.Call("GET /acct/dbs", "", "Authorization: "+value), 401, "Unauthorized", "Send X-Simulator-Token")
	}
	h.Want("GET /none/dbs", "", 404, "NotFound")
	h.Want("GET /acct/dbs/Shop", "", 404) // a name has its case
	h.Want("GET /acct/dbs?$top=1", "", 400)
	h.Want("GET /acct/dbs//colls", "", 400)
	for header, status := range map[string]int{"x-ms-version: 2015-12-16": 400, "x-ms-version: 2020-07-15": 200, "x-ms-consistency-level: Eventual": 200, "x-ms-consistency-level: Strong": 400,
		"x-ms-cosmos-is-query-plan-request: True": 501, "x-ms-cosmos-is-batch-request: true": 501, "x-ms-documentdb-pre-trigger-include: t": 501, "A-IM: Incremental feed": 501,
		"x-ms-indexing-directive: Exclude": 501, "x-ms-documentdb-partitionkeyrangeid: 1": 400, "x-ms-cosmos-intended-collection-rid: other": 400} {
		datatest.Check(t, header, h.Call("GET "+orders+"/docs", "", header), status)
	}
	for request, status := range map[string]int{"POST /acct/dbs": 501, "DELETE " + orders: 501, "PATCH " + orders + "/docs/a": 501, "GET " + orders + "/sprocs": 501, "GET /acct/offers": 501,
		"PUT " + orders + "/docs": 405, "POST /acct/": 405} {
		h.Want(request, "{}", status)
	}

	h.account("private", map[string]any{"publicNetworkAccess": "Disabled"})
	h.account("rules", map[string]any{"ipRules": []any{map[string]any{"ipAddressOrRange": "127.0.0.1"}}})
	h.Want("GET /private/dbs", "", 403, "Forbidden")
	h.Want("GET /rules/dbs", "", 403, "Forbidden")
}

// The resources of the resource catalog as the protocol describes them.
func TestContainers(t *testing.T) {
	h := newHost(t)
	h.Want("GET /acct/", "", 200, `"databaseAccountEndpoint":"http://example.com/acct"`, `"name":"eastus"`, `"defaultConsistencyLevel":"Session"`)
	h.Want("GET http://localhost:8080/acct/", "", 200, `"databaseAccountEndpoint":"http://localhost:8080/acct"`)
	h.Want("GET /acct/dbs", "", 200, `{"_rid":"","Databases":[{`, `"id":"shop"`, `],"_count":1}`)
	h.Want("GET /acct/dbs/shop", "", 200, `"_colls":"colls/"`, `"_etag":"\"`, `"_rid":"`, `"_self":"dbs/`, `"_ts":1800000000`)
	h.container("second", "/a/b", nil)
	h.Want("GET /acct/dbs/shop/colls/", "", 200, "DocumentCollections", `"id":"orders"`, `"id":"second"`, `"_count":2`)
	w := h.Want("GET "+orders, "", 200, `"_docs":"docs/"`, `"id":"orders"`, `"paths":["/city"]`)
	if !strings.Contains(w.Body.String(), strings.ReplaceAll(w.Header().Get("etag"), `"`, `\"`)) {
		t.Fatal(w.Header())
	}
	w = h.Want("GET "+orders+"/pkranges", "", 200, "PartitionKeyRanges", `"id":"0"`, `"maxExclusive":"FF"`, `"minInclusive":""`, `"_count":1`)
	datatest.Check(t, "ranges", h.Call("GET "+orders+"/pkranges", "", "A-IM: Incremental feed", "If-None-Match: "+w.Header().Get("etag")), 304)
}

// The life of a document, its entity tag and its partition.
func TestDocuments(t *testing.T) {
	h := newHost(t)
	const docs, a = "POST " + orders + "/docs", orders + "/docs/a"
	w := h.want(docs, `{"id":"a","city":"Oslo","n":1.50,"t":"é<\u0000","_ts":5,"o":{"x":[]}}`, `"Oslo"`, 201,
		`{"id":"a","city":"Oslo","n":1.5,"t":"é<\u0000","o":{"x":[]},"_rid":"`, `","_self":"dbs/`, `/docs/`, `/","_etag":"\"`, `\"","_attachments":"attachments/","_ts":1800000000}`)
	first := w.Header().Get("etag")
	h.want("GET "+a, "", `"Oslo"`, 200, `"_ts":1800000000`)
	h.want("GET "+a, "", `"Rome"`, 404, "NotFound")
	h.want("GET "+orders+"/docs/A", "", `"Oslo"`, 404)
	datatest.Check(t, "no partition", h.Call("GET "+a, ""), 400, "x-ms-documentdb-partitionkey")
	datatest.Check(t, "not changed", h.Call("GET "+a, "", in(`"Oslo"`), "If-None-Match: "+first), 304)

	h.want(docs, `{"id":"a","city":"Oslo"}`, `"Oslo"`, 409, "Conflict")
	h.want(docs, `{"id":"a","city":"Rome"}`, `"Rome"`, 201) // an id is unique in its partition
	if w = h.want(docs, `{"id":"b","city":"Rome"}`, `"Oslo"`, 400); w.Header().Get("x-ms-substatus") != "1001" {
		t.Fatal(w.Header())
	}
	h.Now = h.Now.Add(time.Second)
	upsert := []string{in(`"Oslo"`), "x-ms-documentdb-is-upsert: True"}
	datatest.Check(t, "other tag", h.Call(docs, `{"id":"a","city":"Oslo"}`, append(upsert, `If-Match: "x"`)...), 412, "PreconditionFailed")
	w = h.Call(docs, `{"id":"a","city":"Oslo","n":2}`, append(upsert, "If-Match: "+first)...)
	datatest.Check(t, "upsert", w, 200, `"n":2`, `"_ts":1800000001`)
	datatest.Check(t, "old tag", h.Call("PUT "+a, `{"id":"a","city":"Oslo"}`, in(`"Oslo"`), "If-Match: "+first), 412)
	datatest.Check(t, "upsert of a new one", h.Call(docs, `{"id":"b","city":"Oslo"}`, upsert...), 201)

	h.want("PUT "+a, `{"id":"b","city":"Oslo"}`, `"Oslo"`, 409)
	h.want("PUT "+a, `{"id":"a","city":"Rome"}`, `"Oslo"`, 400)
	h.want("PUT "+orders+"/docs/none", `{"id":"none","city":"Oslo"}`, `"Oslo"`, 404)
	h.want("PUT "+a, `{"id":"c","city":"Oslo"}`, `"Oslo"`, 200, `"id":"c"`)
	h.want("GET "+a, "", `"Oslo"`, 404)
	if w = h.Call("PUT "+orders+"/docs/c", `{"id":"c","city":"Oslo"}`, in(`"Oslo"`), "Prefer: return=minimal"); w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("etag") == "" {
		t.Fatal(w.Code, w.Body)
	}
	datatest.Check(t, "old tag", h.Call("DELETE "+orders+"/docs/c", "", in(`"Oslo"`), "If-Match: "+first), 412)
	h.want("DELETE "+orders+"/docs/c", "", `"Oslo"`, 204)
	h.want("DELETE "+orders+"/docs/c", "", `"Oslo"`, 404)

	// The value of the partition key has a type, and can be absent.
	for partition, document := range map[string]string{"1": `"city":1.0`, `"1"`: `"city":"1"`, "true": `"city":true`, "null": `"city":null`, "{}": `"other":1`} {
		h.want(docs, `{"id":"k",`+document+`}`, partition, 201)
		h.want("GET "+orders+"/docs/k", "", partition, 200, document[:7])
	}
	for _, partition := range []string{"", "1,2", "[1]", `{"a":1}`, `"` + strings.Repeat("x", 2049) + `"`} {
		h.want("GET "+a, "", partition, 400)
	}

	for body, text := range map[string]string{`[]`: "object", `{"city":"Oslo"}`: "id", `{"id":1,"city":"Oslo"}`: "id", `{"id":"a/b"}`: "id", `{"id":"` + strings.Repeat("x", 1024) + `"}`: "id",
		`{"id":"x","id":"y"}`: "repeated", `{"id":"x"} 1`: "more than one", `{"id":"x"`: "not valid", `{"id":"x","n":1e999}`: "double", `{"id":"x","ttl":0}`: "ttl", `{"id":"x","ttl":"5"}`: "ttl",
		`{"id":"x","ttl":1.5}`: "ttl", `{"id":"x","v":` + strings.Repeat("[", 128) + strings.Repeat("]", 128) + `}`: "128 levels", `{"id":"x","v":[0` + strings.Repeat(",0", 100_000) + `]}`: "100,000",
		"{\"id\":\"\xff\"}": "UTF-8", `{"id":"x","city":[1]}`: "partition key value"} {
		h.want(docs, body, `"Oslo"`, 400, "BadRequest", text)
	}
	h.want(docs, `{"id":"x","city":"Oslo","v":"`+strings.Repeat("x", maxRequest)+`"}`, `"Oslo"`, 413, "RequestEntityTooLarge")
}

// A document ends with its lifetime, which only a container with a default has.
func TestLifetimes(t *testing.T) {
	h := newHost(t)
	h.container("short", "/city", 10)
	h.container("own", "/city", -1)
	path := func(container string) string { return "/acct/dbs/shop/colls/" + container + "/docs" }
	for _, container := range []string{"orders", "short", "own"} {
		for id, more := range map[string]string{"plain": "", "five": `,"ttl":5`, "never": `,"ttl":-1`} {
			h.want("POST "+path(container), `{"id":"`+id+`","city":"Oslo"`+more+`}`, `"Oslo"`, 201)
		}
	}
	count := func(container string, want int) {
		t.Helper()
		h.want("GET "+path(container), "", `"Oslo"`, 200, fmt.Sprintf(`"_count":%d`, want))
	}
	h.Now = h.Now.Add(4 * time.Second)
	count("short", 3)
	h.Now = h.Now.Add(time.Second)
	count("short", 2)
	h.want("GET "+path("short")+"/five", "", `"Oslo"`, 404)
	h.want("PUT "+path("short")+"/plain", `{"id":"plain","city":"Oslo"}`, `"Oslo"`, 200) // begins again
	h.Now = h.Now.Add(9 * time.Second)
	count("short", 2)
	h.Now = h.Now.Add(time.Second)
	count("short", 1)
	count("own", 2)
	count("orders", 3)
}

// The documents of all accounts have one limit, and documents at the end of
// their lifetime do not count.
func TestStorageLimit(t *testing.T) {
	h := newHost(t)
	h.container("short", "/city", 10)
	h.want("POST /acct/dbs/shop/colls/short/docs", `{"id":"a","city":"Oslo"}`, `"Oslo"`, 201)
	// One row that says it is as large as the limit allows.
	if _, err := h.DB().Exec("UPDATE azure_cosmos_documents SET size=?", maxStoredBytes-10); err != nil {
		t.Fatal(err)
	}
	h.want("POST "+orders+"/docs", `{"id":"a","city":"Oslo"}`, `"Oslo"`, 403, "Forbidden", "limit")
	h.want("GET "+orders+"/docs/a", "", `"Oslo"`, 404)
	h.Now = h.Now.Add(10 * time.Second)
	h.want("POST "+orders+"/docs", `{"id":"a","city":"Oslo"}`, `"Oslo"`, 201)
}

// A list goes over the partitions in the order of the creation, in pages.
func TestLists(t *testing.T) {
	h := newHost(t)
	h.add(`{"id":"1","city":"Oslo"}`, `{"id":"2","city":"Rome"}`, `{"id":"3","city":"Oslo"}`, `{"id":"4","city":"Oslo"}`)
	list := func(headers ...string) (ids, next string) {
		t.Helper()
		data, next := h.results(h.Call("GET "+orders+"/docs", "", headers...))
		var documents []struct{ ID string }
		if err := json.Unmarshal([]byte(data), &documents); err != nil {
			t.Fatal(err)
		}
		for _, d := range documents {
			ids += d.ID
		}
		return ids, next
	}
	if ids, next := list(); ids != "1234" || next != "" {
		t.Fatal(ids, next)
	}
	ids, next := list(in(`"Oslo"`), "x-ms-max-item-count: 2")
	if ids != "13" || next == "" {
		t.Fatal(ids, next)
	}
	before, _ := base64.RawURLEncoding.DecodeString(next)
	negative := base64.RawURLEncoding.EncodeToString([]byte(strings.Replace(string(before), `"d":`, `"d":-`, 1)))
	for _, headers := range [][]string{{next}, {next, in(`"Rome"`)}, {negative, in(`"Oslo"`)}} {
		headers[0] = "x-ms-continuation: " + headers[0]
		datatest.Check(t, "token of another list", h.Call("GET "+orders+"/docs", "", headers...), 400, "x-ms-continuation")
	}
	h.want("DELETE "+orders+"/docs/3", "", `"Oslo"`, 204) // the token does not need its document
	if ids, next = list(in(`"Oslo"`), "x-ms-max-item-count: 2", "x-ms-continuation: "+next); ids != "4" || next != "" {
		t.Fatal(ids, next)
	}
	for _, header := range []string{"x-ms-max-item-count: 0", "x-ms-max-item-count: x", "x-ms-continuation: x", "x-ms-continuation: e30x", "x-ms-continuation: e30"} {
		datatest.Check(t, header, h.Call("GET "+orders+"/docs", "", header), 400)
	}
	large := strings.Repeat("x", maxPageBytes*2/5)
	h.add(`{"id":"5","city":"Oslo","v":"`+large+`"}`, `{"id":"6","city":"Oslo","v":"`+large+`"}`, `{"id":"7","city":"Oslo","v":"`+large+`"}`)
	if ids, next = list(); ids != "12456" || next == "" {
		t.Fatal(ids, next)
	}
	if ids, next = list("x-ms-continuation: " + next); ids != "7" || next != "" {
		t.Fatal(ids, next)
	}
}

// The documents are there after a restart, and go with their container.
func TestRestartAndDeletion(t *testing.T) {
	h := newHost(t)
	h.add(`{"id":"1","city":"Oslo"}`)
	h.Restart()
	h.want("GET "+orders+"/docs/1", "", `"Oslo"`, 200, `"id":"1"`)
	old := h.Want("GET "+orders, "", 200).Body.String()
	h.Delete(management, "acct/sqlDatabases/shop/containers/orders")
	h.want("GET "+orders+"/docs/1", "", `"Oslo"`, 404)
	h.container("orders", "/city", nil)
	h.Want("GET "+orders+"/docs", "", 200, `"Documents":[]`)
	if h.Want("GET "+orders, "", 200).Body.String() == old {
		t.Fatal("a new container has the _rid of the old one")
	}
	h.add(`{"id":"1","city":"Oslo"}`)
	h.Delete(management, "acct")
	var rows int
	if err := h.DB().QueryRow("SELECT count(*) FROM azure_cosmos_documents").Scan(&rows); err != nil || rows != 0 {
		t.Fatal(rows, err)
	}
}
