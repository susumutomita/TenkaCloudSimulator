package appconfig

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
)

const (
	management = "2024-06-01"
	api        = "?api-version=" + APIVersion
)

func newHost(t *testing.T) *datatest.Host {
	t.Helper()
	h := datatest.New(t, ResourceType, func(db *sql.DB, cfg dataplane.Config) (http.Handler, error) { return New(db, cfg) })
	h.Resource(management, "settings-1", store("Standard"))
	return h
}

func store(tier string) map[string]any {
	return map[string]any{"location": "eastus", "sku": map[string]any{"name": tier}}
}

// put stores a key-value and returns its entity tag.
func put(h *datatest.Host, address, value string) string {
	w := h.Want("PUT /settings-1/kv/"+address, `{"value":"`+value+`"}`, 200, value)
	return w.Header().Get("ETag")
}

// Only the owner calls a store that exists, with the supported version.
func TestStoresBelongToTheOwner(t *testing.T) {
	h := newHost(t)
	put(h, "color"+api, "blue")
	for subject, status := range map[string]int{"": 401, "other": 403} {
		h.Subject = subject
		h.Want("GET /settings-1/kv/color"+api, "", status, "owner")
		h.Want("GET /none-1/kv/color"+api, "", status, "owner")
	}
	h.Subject = "owner"
	h.Want("GET /none-1/kv/color"+api, "", 404, "No such configuration store")
	h.Want("GET /settings-1/kv/color", "", 400, "API version is not specified")
	h.Want("GET /settings-1/kv/color?api-version=1.0", "", 400, "Unsupported API version")
	h.Want("GET /settings-1/kv/color"+api+"&why=1", "", 400, "why")
	h.Want("POST /settings-1/kv/color"+api, "", 405, "Method")
	h.Want("GET /settings-1/kv/a/b"+api, "", 404)
	h.Want("GET /configurationstores%2Fsettings-1/kv/color"+api, "", 404, "No such configuration store")
	h.Want("GET /SETTINGS-1/kv/color"+api, "", 200, "blue")
	h.Restart()
	h.Want("GET /settings-1/kv/color"+api, "", 200, "blue")
	h.Delete(management, "settings-1")
	h.Resource(management, "settings-1", store("Standard"))
	h.Want("GET /settings-1/revisions"+api, "", 200, `"items":[]`)
}

// The settings of the store that the simulator can apply shut callers out.
func TestStoreSettings(t *testing.T) {
	h := newHost(t)
	const address = "GET /settings-1/keys" + api
	set := func(properties map[string]any) {
		body := store("Standard")
		body["properties"] = properties
		h.Resource(management, "settings-1", body)
	}
	const signed = "Authorization: HMAC-SHA256 Credential=local&SignedHeaders=x&Signature=x"
	datatest.Check(t, "signed", h.Call(address, "", signed), 200)
	set(map[string]any{"disableLocalAuth": true})
	w := h.Call(address, "", signed)
	if datatest.Check(t, "access keys are off", w, 401); !strings.Contains(w.Header().Get("WWW-Authenticate"), "Invalid Credential") {
		t.Fatal(w.Header())
	}
	datatest.Check(t, "another scheme", h.Call(address, "", "Authorization: Bearer x"), 200)
	set(map[string]any{"publicNetworkAccess": "Disabled"})
	h.Want(address, "", 403, "publicNetworkAccess")
	set(map[string]any{"publicNetworkAccess": "Enabled"})
	h.Want(address, "", 200)
}

// A key-value is written, changed on a condition, locked and deleted.
func TestKeyValues(t *testing.T) {
	h := newHost(t)
	const address = "/settings-1/kv/app%2Fcolor" + api
	first := h.Want("PUT "+address+"&label=prod", `{"key":"app/color","label":"prod","value":"blue","content_type":"text/plain","tags":{"env":"p","none":null},"description":"d","locked":false,"etag":null,"last_modified":null}`,
		200, `"content_type":"text/plain"`, `"description":"d"`, `"key":"app/color"`, `"label":"prod"`, `"last_modified":"2027-01-15T08:00:00+00:00"`, `"locked":false`, `"none":null`, `"value":"blue"`)
	etag := first.Header().Get("ETag")
	if first.Header().Get("Last-Modified") != "Fri, 15 Jan 2027 08:00:00 GMT" || !strings.Contains(first.Header().Get("Sync-Token"), ";sn=1") {
		t.Fatal(first.Header())
	}
	h.Want("GET "+address, "", 404) // no label is another key-value
	h.Want("GET "+address+"&label=prod&$select=value,locked", "", 200, `{"locked":false,"value":"blue"}`)
	h.Want("GET "+address+"&label=prod&$select=color", "", 400, "$select")
	h.Want("GET "+address+"&label=prod&tags=env=x", "", 404)

	same := h.Call("GET "+address+"&label=prod", "", "If-None-Match: \"x\", "+etag)
	if datatest.Check(t, "unchanged", same, 304); same.Header().Get("ETag") != etag || same.Body.Len() != 0 || same.Header().Get("Content-Type") != "" {
		t.Fatal(same.Header(), same.Body)
	}
	for _, c := range []struct {
		request, header string
		status          int
	}{
		{"GET", "If-None-Match: " + etag, 304}, {"GET", "If-Match: \"x\"", 412}, {"HEAD", "If-Match: " + etag, 200},
		{"PUT", "If-None-Match: *", 412}, {"PUT", `If-None-Match: "*"`, 412}, {"GET", `If-Match: "*"`, 200}, {"PUT", "If-Match: \"x\"", 412}, {"DELETE", "If-Match: \"x\"", 412}, {"PUT", "If-Match: " + etag, 200}, {"PUT", "If-Match: " + etag, 412},
	} {
		body := ""
		if c.request == "PUT" {
			body = `{"value":"green"}`
		}
		request := c.request + " " + address + "&label=prod"
		datatest.Check(t, request+c.header, h.Call(request, body, c.header), c.status)
	}
	datatest.Check(t, "create on a condition", h.Call("PUT "+address, `{"value":"x"}`, "If-Match: *"), 412)
	datatest.Check(t, "delete on a condition", h.Call("DELETE "+address, "", "If-Match: *"), 412)

	lock := strings.Replace(address, "/kv/", "/locks/", 1) + "&label=prod"
	h.Want("PUT "+strings.Replace(lock, "prod", "test", 1), "", 404)
	h.Want("PUT "+lock, "", 200, `"locked":true`)
	h.Want("PUT "+address+"&label=prod", `{"value":"red"}`, 409, "key-locked", "app/color")
	h.Want("DELETE "+address+"&label=prod", "", 409, "key-locked")
	h.Want("DELETE "+lock, "", 200, `"locked":false`, "green")
	h.Want("DELETE "+address+"&label=prod", "", 200, "green")
	h.Want("DELETE "+address+"&label=prod", "", 204)

	long := strings.Repeat("é", 257)
	for request, body := range map[string]string{
		"/settings-1/kv/" + api: `{}`, "/settings-1/kv/.." + api: `{}`, "/settings-1/kv/a%25" + api: `{}`, "/settings-1/kv/" + long + api: `{}`,
		"/settings-1/kv/a" + api + "&label=" + long: `{}`, "/settings-1/kv/b" + api: `{"key":"a"}`, "/settings-1/kv/c" + api: `{"value":"a","Value":"b"}`,
		"/settings-1/kv/d" + api: `{"values":"a"}`, "/settings-1/kv/e" + api: `{"tags":{"` + long + `":"a"}}`, "/settings-1/kv/f" + api: `{} {}`, "/settings-1/kv/g" + api: `{"tags":{"a":"b","a":"c"}}`,
		"/settings-1/kv/h" + api: `{"tags":{},"tag\u017f":{}}`, // the decoder takes a long s for an s
	} {
		h.Want("PUT "+request, body, 400, "invalid-argument")
	}
	h.Want("PUT /settings-1/kv/k"+api, `{"tags":{"Env":"a","env":"b"}}`, 200, `"Env":"a","env":"b"`) // the names of tags are data
	h.Want("PUT /settings-1/kv/k"+api, `{"value":"`+strings.Repeat("v", maxKeyValueBytes)+`"}`, 413, "10 KB")
	h.Want("PUT /settings-1/kv/k"+api, `{"value":"`+strings.Repeat("v", maxKeyValueBytes-1)+`"}`, 200)
	h.Want("PUT /settings-1/kv/k"+api, strings.Repeat(" ", maxRequest+1), 413, "too large")
	datatest.Check(t, "text", h.Call("PUT /settings-1/kv/k"+api, "v", "Content-Type: text/plain"), 415)
}

// Filters choose key-values, keys and labels; long lists come in pages.
func TestListsAreFilteredAndPaged(t *testing.T) {
	h := newHost(t)
	for _, address := range []string{"app1/a", "app1/b&label=prod", "app1/b&label=test", "app2/a,b&label=prod", "x*"} {
		key, label, _ := strings.Cut(address, "&")
		h.Want("PUT /settings-1/kv/"+strings.NewReplacer("/", "%2F", ",", "%2C").Replace(key)+api+"&"+label, `{"value":"v","tags":{"n":null,"e":"","t":"a,b"}}`, 200)
	}
	found := func(path string) string {
		t.Helper()
		var list struct {
			Items []struct{ Key, Label, Name *string }
		}
		w := h.Want("GET /settings-1/"+strings.Replace(path, "?", api+"&", 1), "", 200)
		if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, item := range list.Items {
			words := []string{}
			for _, word := range []*string{item.Key, item.Label, item.Name} {
				if word != nil {
					words = append(words, *word)
				}
			}
			out = append(out, strings.Join(words, ":"))
		}
		return strings.Join(out, " ")
	}
	const all = "app1/a app1/b:prod app1/b:test app2/a,b:prod x*"
	for path, want := range map[string]string{
		"kv?": all, "kv?key=*&label=*": all, "kv?key=app1/*": "app1/a app1/b:prod app1/b:test", "kv?key=app1/a,x%5C*": "app1/a x*",
		"kv?key=app2/a%5C,b": "app2/a,b:prod", "kv?label=%00": "app1/a x*", "kv?label=prod,test": "app1/b:prod app1/b:test app2/a,b:prod", "kv?label=%00,te*": "app1/a app1/b:test x*",
		"kv?tags=n=%00&tags=e=&tags=t=a%5C,b": all, "keys?$select=name&name=x*": "x*", "kv?tags=n=": "", "kv?tags=e=%00": "", "kv?tags=t=a": "", "kv?tags=": all,
		"keys?": "app1/a app1/b app2/a,b x*", "keys?name=app*": "app1/a app1/b app2/a,b", "labels?": " prod test", "labels?name=t*": "test",
		"revisions?key=*b&label=prod": "app2/a,b:prod app1/b:prod", "revisions?key=*1*": "app1/b:test app1/b:prod app1/a",
	} {
		if got := found(path); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
	for _, path := range []string{"kv?key=*b", "kv?key=a*b", "kv?key=a%5C", "kv?key=a,b,c,d,e,f", "kv?key=" + strings.Repeat("a", 257), "kv?label=" + strings.Repeat("a,", 9000), "kv?tags=a",
		"kv?tags=a=b*", "kv?tags=a=1&tags=b=1&tags=c=1&tags=d=1&tags=e=1&tags=f=1", "kv?key=a&key=b", "kv?after=x", "kv?snapshot=s&key=a", "labels?$select=key"} {
		h.Want("GET /settings-1/"+strings.Replace(path, "?", api+"&", 1), "", 400, "invalid-argument")
	}
	h.Want("GET /settings-1/kv"+api+"&label="+strings.Repeat("a,", 9000), "", 400, "label is too long")
	list := h.Want("GET /settings-1/kv"+api, "", 200)
	datatest.Check(t, "same list", h.Call("GET /settings-1/kv"+api, "", "If-None-Match: "+list.Header().Get("ETag")), 304)

	for i := range 100 {
		put(h, fmt.Sprintf("page-%03d", i)+api, "v")
	}
	for path, last := range map[string]string{"kv": `"key":"x*"`, "keys": `"name":"x*"`, "revisions": `"key":"app1/a"`} {
		var page, rest struct {
			Items []json.RawMessage
			Next  string `json:"@nextLink"`
		}
		w := h.Want("GET /settings-1/"+path+api, "", 200)
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || page.Next == "" || !strings.Contains(w.Header().Get("Link"), page.Next) {
			t.Fatal(path, err, page.Next, w.Header())
		}
		same := h.Call("GET /settings-1/"+path+api, "", "If-None-Match: "+w.Header().Get("ETag"))
		if datatest.Check(t, "unchanged page", same, 304); same.Header().Get("Link") != w.Header().Get("Link") || same.Header().Get("ETag") != w.Header().Get("ETag") {
			t.Fatal(path, "a client cannot go on from an unchanged page:", same.Header())
		}
		put(h, "between-"+path+api, "v") // a write does not repeat or leave out an item of the next page
		w = h.Want("GET /settings-1"+page.Next, "", 200, last)
		if err := json.Unmarshal(w.Body.Bytes(), &rest); err != nil || rest.Next != "" || string(rest.Items[0]) == string(page.Items[len(page.Items)-1]) {
			t.Fatal(path, "has a third page or repeats an item:", err, w.Body)
		}
	}
	revisions := h.Call("GET /settings-1/revisions"+api, "", "Range: items=2-3")
	datatest.Check(t, "range", revisions, 206, "between", "page-099")
	if revisions.Header().Get("Content-Range") != "items 2-3/108" {
		t.Fatal(revisions.Header())
	}
	datatest.Check(t, "range", h.Call("GET /settings-1/revisions"+api, "", "Range: items=500-501"), 416)
	datatest.Check(t, "range", h.Call("GET /settings-1/revisions"+api, "", "Range: bytes=0-1"), 400)
	// The revisions of a page can be gone before the next page is read.
	var page struct {
		Next string `json:"@nextLink"`
	}
	if err := json.Unmarshal(h.Want("GET /settings-1/revisions"+api, "", 200).Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if _, err := h.DB().Exec("DELETE FROM azure_appconfig_revisions WHERE key LIKE 'page-%'"); err != nil {
		t.Fatal(err)
	}
	h.Want("GET /settings-1"+page.Next, "", 200, `"key":"x*"`, `"key":"app1/a"`)
}

// The state of a past time is served until the tier forgets it.
func TestHistory(t *testing.T) {
	h := newHost(t)
	put(h, "color"+api, "blue")
	h.Now = h.Now.Add(time.Hour + time.Second/2) // a time without a fraction means the end of its second
	put(h, "color"+api, "green")
	h.Now = h.Now.Add(time.Hour)
	h.Want("DELETE /settings-1/kv/color"+api, "", 200)
	for at, want := range map[string]string{"Fri, 15 Jan 2027 08:00:00 GMT": "blue", "2027-01-15T08:59:59Z": "blue", "2027-01-15 09:00:00+00:00": "green", "2027-01-15T18:59:59+09:00": "green"} {
		w := h.Call("GET /settings-1/kv/color"+api, "", "Accept-Datetime: "+at)
		datatest.Check(t, at, w, 200, want)
		if w.Header().Get("Memento-Datetime") == "" || !strings.Contains(w.Header().Get("Link"), `rel="original"`) {
			t.Fatal(w.Header())
		}
	}
	datatest.Check(t, "keys", h.Call("GET /settings-1/keys"+api, "", "Accept-Datetime: 2027-01-15T09:30:00Z"), 200, "color")
	datatest.Check(t, "deleted", h.Call("GET /settings-1/kv/color"+api, "", "Accept-Datetime: 2027-01-15T10:00:00Z"), 404)
	datatest.Check(t, "no time", h.Call("GET /settings-1/kv/color"+api, "", "Accept-Datetime: now"), 400)
	h.Want("GET /settings-1/revisions"+api, "", 200, "green", "blue")
	h.Now = h.Now.Add(freeRetention - time.Minute)
	h.Want("GET /settings-1/revisions"+api, "", 200, "green", "blue")
	h.Resource(management, "settings-1", store("Free"))
	if body := h.Want("GET /settings-1/revisions"+api, "", 200, "green").Body.String(); strings.Contains(body, "blue") {
		t.Fatal("the Free tier keeps history for more than 7 days")
	}
	h.Now = h.Now.Add(time.Minute)
	h.Want("GET /settings-1/revisions"+api, "", 200, `"items":[]`)
}

// A snapshot keeps its key-values, and disappears when its time is over.
func TestSnapshots(t *testing.T) {
	h := newHost(t)
	put(h, "color"+api, "none")
	put(h, "color"+api+"&label=prod", "blue")
	put(h, "color"+api+"&label=test", "green")
	create := func(name, body string, status int, parts ...string) http.Header {
		t.Helper()
		return h.Want("PUT /settings-1/snapshots/"+name+api, body, status, parts...).Header()
	}
	header := create("s1", `{"filters":[{"key":"c*","label":"prod"},{"key":"color","label":"test"}],"tags":{"a":"b"}}`, 201,
		`"composition_type":"key"`, `"expires":null`, `"items_count":1`, `"retention_period":2592000`, `"size":14`, `"status":"ready"`)
	if header.Get("Operation-Location") != "http://example.com/settings-1/operations?api-version="+APIVersion+"&snapshot=s1" || !strings.Contains(header.Get("Link"), `rel="items"`) {
		t.Fatal(header)
	}
	h.Want("GET /settings-1/operations"+api+"&snapshot=s1", "", 200, `"status":"Succeeded"`)
	create("s2", `{"filters":[{"key":"color","label":"prod,test"}],"composition_type":"key_label","retention_period":3600}`, 201, `"items_count":2`)
	whole := h.Want("PUT http://localhost:8080/settings-1/snapshots/s3"+api, `{"filters":[{"key":"color"}]}`, 201, `"items_count":1`)
	if at := whole.Header().Get("Operation-Location"); !strings.HasPrefix(at, "http://localhost:8080/settings-1/operations?") {
		t.Fatal(at)
	}
	create("s1", `{"filters":[{"key":"color"}]}`, 409, "already-exists")
	datatest.Check(t, "snapshot on a condition", h.Call("PUT /settings-1/snapshots/s1"+api, `{"filters":[{"key":"color"}]}`, `If-None-Match: "*"`), 412)
	datatest.Check(t, "unchanged snapshot", h.Call("GET /settings-1/snapshots/s1"+api, "", "If-None-Match: "+header.Get("ETag")), 304)
	for _, body := range []string{`{"filters":[]}`, `{}`, `{"filters":[{"key":""}]}`, `{"filters":[{"key":"a","label":"*"}]}`, `{"filters":[{"key":"a","label":"a,b"}]}`, `{"filters":[{"key":"a"}],"composition_type":"x"}`,
		`{"filters":[{"key":"a"}],"retention_period":3599}`, `{"filters":[{"key":"a"}],"retention_period":7776001}`, `{"filters":[{"key":"a"},{"key":"a"},{"key":"a"},{"key":"a"}]}`,
		`{"filters":[{"key":"a","tags":["a=1","b=1","c=1","d=1","e=1","f=1"]}]}`} {
		create("bad", body, 400, "invalid-argument")
	}
	h.Want("DELETE /settings-1/kv/color"+api+"&label=test", "", 200)
	h.Want("GET /settings-1/kv"+api+"&snapshot=s1", "", 200, "green")
	h.Want("GET /settings-1/kv"+api+"&snapshot=s2", "", 200, "blue", "green")
	h.Want("GET /settings-1/kv"+api+"&snapshot=none", "", 404)
	h.Want("GET /settings-1/snapshots"+api+"&name=s*&$select=name", "", 200, `{"name":"s1"},{"name":"s2"},{"name":"s3"}`)

	const s2 = "/settings-1/snapshots/s2" + api
	etag := h.Want("GET "+s2, "", 200).Header().Get("ETag")
	datatest.Check(t, "condition", h.Call("PATCH "+s2, `{"status":"archived"}`, "If-Match: \"x\""), 412)
	h.Want("PATCH "+s2, `{"status":"failed"}`, 400, "status")
	datatest.Check(t, "archive", h.Call("PATCH "+s2, `{"status":"archived"}`, "If-Match: "+etag), 200, `"expires":"2027-01-15T09:00:00+00:00"`, `"status":"archived"`)
	h.Want("GET /settings-1/snapshots"+api+"&status=archived", "", 200, `"name":"s2"`)
	h.Want("PATCH "+s2, `{"status":"ready"}`, 200, `"expires":null`)
	h.Want("PATCH "+s2, `{"status":"archived"}`, 200)
	h.Now = h.Now.Add(time.Hour - time.Second)
	h.Restart()
	h.Want("GET /settings-1/kv"+api+"&snapshot=s2", "", 200, "blue")
	h.Now = h.Now.Add(time.Second)
	h.Want("GET "+s2, "", 404)
	h.Want("GET /settings-1/snapshots/s1"+api, "", 200)
	h.Delete(management, "settings-1")
	var left int
	if err := h.DB().QueryRow("SELECT (SELECT count(*) FROM azure_appconfig_revisions)+(SELECT count(*) FROM azure_appconfig_snapshots)+(SELECT count(*) FROM azure_appconfig_snapshot_items)").Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
}

// The bounds hold, history makes room for itself, and a failure of the storage
// is not an answer about the data.
func TestBounds(t *testing.T) {
	h := newHost(t)
	put(h, "color"+api, "first")
	put(h, "color"+api, "last")
	fill := func(query string, args ...any) {
		t.Helper()
		if _, err := h.DB().Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const copies = `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO azure_appconfig_revisions(store,until,size,key,label,etag,locked,modified,tags) SELECT store,`
	const from = ` FROM n,azure_appconfig_revisions WHERE value='last'`
	fill(copies+`modified+i,1,'old','','h'||i,0,modified,'{}'`+from, maxHistory)
	put(h, "color"+api, "next")
	var history int
	if err := h.DB().QueryRow("SELECT count(*) FROM azure_appconfig_revisions WHERE until IS NOT NULL").Scan(&history); err != nil || history != maxHistory {
		t.Fatal(history, err)
	}
	fill("DELETE FROM azure_appconfig_revisions WHERE until IS NOT NULL")
	// The history of all stores makes room too, the oldest first.
	h.Resource(management, "settings-2", store("Standard"))
	h.Want("PUT /settings-2/kv/other"+api, `{}`, 200)
	fill(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO azure_appconfig_revisions(store,until,size,key,label,etag,locked,modified,tags) SELECT store,modified+i,10240,'big','','b'||i,0,modified,'{}' FROM n,azure_appconfig_revisions WHERE key='other'`, maxAllHistory/(10240+rowBytes)+1)
	h.Now = h.Now.Add(time.Hour)
	put(h, "color"+api, "next")
	var bytes, gone int64
	if err := h.DB().QueryRow("SELECT sum(size+256),min(until)-min(modified)-1 FROM azure_appconfig_revisions WHERE until IS NOT NULL").Scan(&bytes, &gone); err != nil || bytes > maxAllHistory || gone != 1 {
		t.Fatal(bytes, gone, err)
	}
	h.Delete(management, "settings-2")
	fill("DELETE FROM azure_appconfig_revisions WHERE until IS NOT NULL")
	fill(copies+`NULL,1,'k'||i,'','c'||i,0,modified,'{}'`+strings.Replace(from, "last", "next", 1), maxKeyValues-1)
	h.Want("PUT /settings-1/kv/more"+api, `{}`, 429, "too-many-requests", "Storage")
	h.Want("PUT /settings-1/kv/color"+api, `{}`, 200)
	fill("UPDATE azure_appconfig_revisions SET size=10240")
	fill(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<23)
 INSERT INTO azure_appconfig_snapshots(store,name,etag,created,modified,retention,size,items,cost,composition,filters,tags)
 SELECT store,'s'||i,'e',1,1,3600,0,0,1048576,'key','[]','{}' FROM n,azure_appconfig_revisions WHERE key='color' AND until IS NULL`)
	h.Want("PUT /settings-1/kv/color"+api, `{"value":"over the budget"}`, 429, "Storage")
	if h.Call("PUT /settings-1/kv/color"+api, `{"value":"over"}`).Header().Get("retry-after-ms") == "" {
		t.Fatal("429 does not say when to try again")
	}
	h.Want("PUT /settings-1/snapshots/big"+api, `{"filters":[{"key":"*"}]}`, 413, "1 MB")

	fill("ALTER TABLE azure_appconfig_revisions RENAME COLUMN value TO gone")
	for _, request := range []string{"GET /settings-1/kv/none" + api, "PUT /settings-1/kv/none" + api, "DELETE /settings-1/kv/none" + api, "GET /settings-1/kv" + api} {
		body := ""
		if strings.HasPrefix(request, "PUT") {
			body = `{"value":"secret-text"}`
		}
		if w := h.Want(request, body, 500, "Local storage operation failed"); strings.Contains(w.Body.String(), "column") {
			t.Fatal(w.Body)
		}
	}
}
