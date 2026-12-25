package firestore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/catalog"
)

const (
	parent    = "/firestore/v1/projects/local-project/databases/"
	database  = "projects/local-project/databases/(default)"
	documents = database + "/documents"
	root      = "/firestore/v1/" + documents
)

// bench is a simulator with the databases of the catalog.
type bench struct {
	*testing.T
	path    string
	store   *core.Store
	engine  *Engine
	catalog http.Handler
	subject string
	now     time.Time
}

func newBench(t *testing.T) *bench {
	b := &bench{T: t, path: filepath.Join(t.TempDir(), "state.db"), subject: "owner", now: time.UnixMicro(1_800_000_000_000_000)}
	b.open()
	t.Cleanup(func() { b.store.Close() })
	b.call("POST", parent+"?databaseId=(default)", `{"locationId":"nam5","type":"FIRESTORE_NATIVE"}`, 200)
	return b
}

func (b *bench) open() {
	b.Helper()
	var err error
	if b.store, err = core.New(b.path); err != nil {
		b.Fatal(err)
	}
	subject := func(context.Context) (string, bool) { return b.subject, true }
	db := b.store.Database()
	if b.catalog, err = catalog.New(db, catalog.Config{Project: "local-project", ProjectNumber: "100000000001", Owner: "owner", Locations: []string{"global"}, Subject: subject}, catalog.APIs()); err != nil {
		b.Fatal(err)
	}
	if b.engine, err = New(db, Config{Project: "local-project", Owner: "owner", Subject: subject, Now: func() time.Time { return b.now }}); err != nil {
		b.Fatal(err)
	}
}

// call sends a request and looks for the parts in the reply, in this order.
func (b *bench) call(method, path, body string, code int, parts ...string) string {
	b.Helper()
	b.now = b.now.Add(time.Second)
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	if Owns(r) {
		b.engine.ServeHTTP(w, r)
	} else {
		b.catalog.ServeHTTP(w, r)
	}
	reply := w.Body.String()
	if w.Code != code || Owns(r) && strings.HasSuffix(reply, "\n") { // a client refuses what follows a stream
		b.Fatalf("%s %s %s: %d %s", method, path, body, w.Code, reply)
	}
	rest := reply
	for _, part := range parts {
		_, after, found := strings.Cut(rest, part)
		if !found {
			b.Fatalf("%s %s %s: %q is not at its place in %s", method, path, body, part, reply)
		}
		rest = after
	}
	return reply
}

func member(reply, name string) string {
	return regexp.MustCompile(`"` + name + `":"([^"]+)"`).FindStringSubmatch(reply)[1]
}

// TestDocuments follows documents from their creation to the end of their database.
func TestDocuments(t *testing.T) {
	b := newBench(t)
	b.call("POST", root+"/cities?documentId=SF", `{"fields":{"name":{"stringValue":"San Francisco"},"n":{"integerValue":"1"},"in":{"mapValue":{"fields":{"a":{"nullValue":null},"b c":{"booleanValue":true}}}}}}`, 200,
		documents+`/cities/SF"`, `"in":{"mapValue":{"fields":{"a":{"nullValue":null},"b c":{"booleanValue":true}}}}`, `"createTime":"2027-01-15T08:00:02Z"`)
	b.call("POST", root+"/cities?documentId=SF", `{}`, 409, "ALREADY_EXISTS")
	b.call("POST", root+"/cities?documentId=a%2Fb", `{}`, 400, "documentId")
	if id := member(b.call("POST", root+"/cities/SF/landmarks", `{}`, 200), "name"); !regexp.MustCompile(`/landmarks/[A-Za-z0-9]{20}$`).MatchString(id) {
		t.Error(id)
	}
	b.call("GET", root+"/cities/SF?mask.fieldPaths=n&mask.fieldPaths=in.%60b%20c%60", "", 200, `"fields":{"in":{"mapValue":{"fields":{"b c":{"booleanValue":true}}}},"n":{"integerValue":"1"}}`)
	b.call("GET", root+"/cities/LA", "", 404, "NOT_FOUND")

	// The mask of an update names what changes: n goes, in.a changes, the rest stays.
	changed := b.call("PATCH", root+"/cities/SF?updateMask.fieldPaths=n&updateMask.fieldPaths=in.a", `{"fields":{"in":{"mapValue":{"fields":{"a":{"doubleValue":"NaN"},"x":{"nullValue":null}}}}}}`, 200,
		`"in":{"mapValue":{"fields":{"a":{"doubleValue":"NaN"},"b c":{"booleanValue":true}}}},"name"`)
	if strings.Contains(changed, `"n":`) {
		t.Error(changed)
	}
	at := member(changed, "updateTime")
	b.call("PATCH", root+"/cities/SF?updateMask.fieldPaths=in.a", `{"fields":{"in":{"mapValue":{"fields":{"a":{"doubleValue":"NaN"}}}}}}`, 200, at) // no change, no new time
	b.call("PATCH", root+"/cities/LA?currentDocument.exists=true", `{}`, 404, "No document to update")
	b.call("DELETE", root+"/cities/SF?currentDocument.updateTime=2020-01-01T00:00:00Z", "", 400, "FAILED_PRECONDITION")

	// A commit makes all of its writes or none, in their order.
	b.call("POST", root+":commit", `{"writes":[{"update":{"name":"`+documents+`/cities/LA"}},{"delete":"`+documents+`/cities/SF","currentDocument":{"exists":false}}]}`, 409, "ALREADY_EXISTS")
	b.call("GET", root+"/cities/LA", "", 404)
	transform := func(what string) string {
		return `{"transform":{"document":"` + documents + `/cities/LA","fieldTransforms":[` + what + `]}}`
	}
	b.call("POST", root+":commit", `{"writes":[{"update":{"name":"`+documents+`/cities/LA","fields":{"n":{"integerValue":"9223372036854775807"},"tags":{"arrayValue":{"values":[{"integerValue":"1"},{"stringValue":"a"}]}}}}},`+
		transform(`{"fieldPath":"n","increment":{"integerValue":"1"}},{"fieldPath":"max","maximum":{"doubleValue":2.5}},{"fieldPath":"at","setToServerValue":"REQUEST_TIME"},`+
			`{"fieldPath":"tags","appendMissingElements":{"values":[{"doubleValue":1},{"stringValue":"b"},{"stringValue":"b"}]}},{"fieldPath":"tags","removeAllFromArray":{"values":[{"stringValue":"a"}]}}`)+`]}`, 200,
		`"transformResults":[{"integerValue":"9223372036854775807"},{"doubleValue":2.5},{"timestampValue":"2027-01-15T08:00:14Z"},{"nullValue":null},{"nullValue":null}]`, `"commitTime"`)
	b.call("GET", root+"/cities/LA", "", 200, `"tags":{"arrayValue":{"values":[{"integerValue":"1"},{"stringValue":"b"}]}}`)

	// In a batch each write stands for itself.
	b.call("POST", root+":batchWrite", `{"writes":[{"delete":"`+documents+`/cities/none","currentDocument":{"exists":true}},{"update":{"name":"`+documents+`/teams/A/members/1"}}]}`, 200, `"status":[{"code":5`, `{}]`, `"writeResults":[{},{"updateTime"`)
	b.call("POST", root+":batchWrite", `{"writes":[{"delete":"`+documents+`/a/b"},{"delete":"`+documents+`/a/b"}]}`, 400, "at most one write")

	b.call("POST", root+":batchGet", `{"documents":["`+documents+`/cities/none","`+documents+`/cities/LA","`+documents+`/cities/none"],"mask":{"fieldPaths":["max"]}}`, 200, `[{"missing":"`, `"found":{"name"`, `"fields":{"max"`, "}]")
	b.call("POST", root+":listCollectionIds", `{"pageSize":1}`, 200, `"collectionIds":["cities"]`, "nextPageToken")
	b.call("POST", root+"/cities/SF:listCollectionIds", `{}`, 200, `["landmarks"]}`)
	b.call("GET", root+"/teams?showMissing=true", "", 200, `{"documents":[{"name":"`+documents+`/teams/A"}]}`)
	first := b.call("GET", root+"/cities?pageSize=1&orderBy=__name__%20desc", "", 200, "/cities/SF")
	b.call("GET", root+"/cities?pageSize=1&orderBy=__name__%20desc&pageToken="+member(first, "nextPageToken"), "", 200, "/cities/LA")

	// What a document cannot hold, what is not served, and who is not the owner.
	deep := strings.Repeat(`{"mapValue":{"fields":{"a":`, 21) + `{"nullValue":null}` + strings.Repeat(`}}}`, 21)
	for body, reason := range map[string]string{
		`{"fields":{"a":` + deep + `}}`: "levels deep", `{"fields":{"__a__":{"nullValue":null}}}`: "reserved", `{"fields":{"a":{"stringValue":"` + strings.Repeat("a", 1<<20) + `"}}}`: "bytes",
		`{"fields":{"a":{"arrayValue":{"values":[{"arrayValue":{}}]}}}}`: "another array", `{"fields":{"a":{"stringValue":"b","nullValue":null}}}`: "exactly one type", `{"other":1}`: "Document.other",
	} {
		b.call("PATCH", root+"/a/b", body, 400, reason)
	}
	b.call("GET", root+"/a", "", 200, "{}")
	b.call("POST", root+":listen", "{}", 501, "gRPC")
	b.call("GET", parent+"other/documents/a/b", "", 404, "projects.databases.create")
	b.call("GET", "/firestore/v1/projects/other/databases/(default)/documents/a/b", "", 403)
	b.subject = "someone"
	b.call("GET", root+"/cities/LA", "", 403, "datastore.entities.get")
	b.subject = "owner"

	b.store.Close()
	b.open()
	b.call("GET", root+"/cities/LA", "", 200)
	b.call("DELETE", parent+"(default)", "", 200)
	b.call("GET", root+"/cities/LA", "", 404, "database")
	b.call("POST", parent+"?databaseId=(default)", `{"locationId":"nam5","type":"FIRESTORE_NATIVE"}`, 200)
	b.call("GET", root+"/cities/LA", "", 404, "/cities/LA")
	var left int
	if err := b.store.Database().QueryRow("SELECT count(*) FROM gcp_firestore_documents").Scan(&left); err != nil || left != 0 {
		t.Error(left, err)
	}
}

// TestTransactions changes what a transaction read, and what it did not.
func TestTransactions(t *testing.T) {
	b := newBench(t)
	begin := func() string {
		return member(b.call("POST", root+":beginTransaction", `{}`, 200), "transaction")
	}
	set := func(path, value string) string {
		return `{"update":{"name":"` + documents + path + `","fields":{"v":{"integerValue":"` + value + `"}}}}`
	}
	commit := func(id, writes string, code int, parts ...string) {
		t.Helper()
		b.call("POST", root+":commit", `{"transaction":"`+id+`","writes":[`+writes+`]}`, code, parts...)
	}
	query := func(id string) string {
		return `{"transaction":"` + id + `","structuredQuery":{"from":[{"collectionId":"c"}],"where":{"fieldFilter":{"field":{"fieldPath":"v"},"op":"GREATER_THAN","value":{"integerValue":"5"}}}}}`
	}
	b.call("PATCH", root+"/c/a", `{}`, 200)
	for _, c := range []struct {
		read func(id string)
		code int
	}{
		{func(id string) {}, 200},
		{func(id string) { b.call("GET", root+"/c/a?transaction="+strings.ReplaceAll(id, "+", "%2B"), "", 200) }, 409},
		{func(id string) {
			b.call("POST", root+":batchGet", `{"transaction":"`+id+`","documents":["`+documents+`/c/other"]}`, 200, "missing")
		}, 200},
		{func(id string) { b.call("POST", root+":runQuery", query(id), 200) }, 409},
	} {
		id := begin()
		c.read(id)
		b.call("POST", root+":commit", `{"writes":[`+set("/c/a", fmt.Sprint(b.now.Unix()))+`]}`, 200)
		if c.code == 409 { // the next read tells it as well as the commit
			other := begin()
			c.read(other)
			b.call("PATCH", root+"/c/a", `{}`, 200)
			b.call("POST", root+":batchGet", `{"transaction":"`+other+`","documents":["`+documents+`/d/e"]}`, 409, "ABORTED")
		}
		commit(id, set("/c/b", "1"), c.code)
		commit(id, "", 409, "no longer valid")
		b.call("DELETE", root+"/c/b", "", 200)
	}

	// A new transaction announces itself first. It only reads unless told otherwise.
	reply := b.call("POST", root+":batchGet", `{"newTransaction":{},"documents":["`+documents+`/c/a"]}`, 200, `[{"transaction"`, `"found"`)
	commit(member(reply, "transaction"), set("/c/a", "1"), 400, "read-only")
	id := begin()
	b.call("POST", root+":rollback", `{"transaction":"`+id+`"}`, 200, "{}")
	commit(id, "", 409)
	id = begin()
	b.now = b.now.Add(transactionIdle)
	commit(id, "", 409)
	b.call("POST", root+":beginTransaction", `{"options":{"readWrite":{"concurrencyMode":"PESSIMISTIC"}}}`, 400, "OPTIMISTIC")
	for range maxTransactions {
		begin()
	}
	b.call("POST", root+":beginTransaction", `{}`, 429, "transactions open")
}

// TestBounds goes over the limits of a document, of a reply and of the store.
func TestBounds(t *testing.T) {
	b := newBench(t)
	half := `{"stringValue":"` + strings.Repeat("a", 600<<10) + `"}`
	b.call("PATCH", root+"/c/a", `{"fields":{"a":`+half+`,"b":`+half+`}}`, 400, "The most is 1048576")
	b.call("POST", root+":commit", `{"writes":[{"transform":{"document":"`+documents+`/c/a","fieldTransforms":[{"fieldPath":"`+strings.Repeat("a.", 19)+`a","appendMissingElements":{"values":[{"mapValue":{}}]}}]}}]}`, 400, "more than 20 levels")

	b.call("PATCH", root+"/c/a", `{"fields":{"a":{"integerValue":"1"}}}`, 200)
	db := b.store.Database()
	set := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	set("UPDATE gcp_firestore_databases SET documents=?", maxDocuments)
	b.call("PATCH", root+"/c/b", `{}`, 429, "RESOURCE_EXHAUSTED")
	b.call("PATCH", root+"/c/a", `{"fields":{"a":{"integerValue":"10"}}}`, 200)
	set("UPDATE gcp_firestore_databases SET documents=1, bytes=?", maxStoredBytes)
	b.call("PATCH", root+"/c/a", `{"fields":{"a":{"integerValue":"100"}}}`, 429, "RESOURCE_EXHAUSTED")
	b.call("PATCH", root+"/c/a", `{"fields":{"a":{"integerValue":"1"}}}`, 200)
	for i := range 17 {
		set("INSERT INTO gcp_firestore_documents SELECT base, ?, ?, ?, created, updated, ? FROM gcp_firestore_documents WHERE kind=?",
			[]byte("big"+separator+fmt.Sprint(i)), []byte("big"), []byte("big"), []byte(`{"a":{"stringValue":"`+strings.Repeat("a", 1<<20)+`"}}`), []byte("c"))
	}
	b.call("POST", root+":runQuery", `{"structuredQuery":{"from":[{"collectionId":"big"}]}}`, 429, "16 MiB")

	// A transaction belongs to one database, not to another with its name.
	begin := func() string {
		return member(b.call("POST", root+":beginTransaction", `{}`, 200), "transaction")
	}
	b.call("POST", parent+"?databaseId=other", `{"locationId":"nam5","type":"FIRESTORE_NATIVE"}`, 200)
	b.call("POST", parent+"other/documents:commit", `{"transaction":"`+begin()+`"}`, 400, "another database")
	id := begin()
	b.call("GET", root+"/c/none?transaction="+strings.ReplaceAll(id, "+", "%2B"), "", 404)
	b.call("DELETE", parent+"(default)", "", 200)
	b.call("POST", parent+"?databaseId=(default)", `{"locationId":"nam5","type":"FIRESTORE_NATIVE"}`, 200)
	b.call("POST", root+":commit", `{"transaction":"`+id+`"}`, 409, "was deleted")
	b.call("POST", parent+"?databaseId=older", `{"locationId":"nam5","type":"DATASTORE_MODE"}`, 200)
	b.call("GET", parent+"older/documents/c/a", "", 400, "FIRESTORE_NATIVE")
}

// TestValuesHaveOneOrder checks keys against the order in the documentation.
func TestValuesHaveOneOrder(t *testing.T) {
	reference := `{"referenceValue":"projects/p/databases/d/documents/`
	groups := [][]string{ // each group is equal, and less than the next one
		{`{"nullValue":null}`}, {`{"booleanValue":false}`}, {`{"booleanValue":true}`},
		{`{"doubleValue":"NaN"}`}, {`{"doubleValue":"-Infinity"}`}, {`{"integerValue":"-9223372036854775808"}`, `{"doubleValue":-9223372036854775808}`}, {`{"integerValue":"-9223372036854775807"}`},
		{`{"doubleValue":-1.5}`}, {`{"integerValue":"-1"}`}, {`{"integerValue":"0"}`, `{"doubleValue":-0.0}`}, {`{"doubleValue":5e-324}`}, {`{"integerValue":"3"}`, `{"doubleValue":3}`},
		{`{"integerValue":"9007199254740992"}`, `{"doubleValue":9007199254740992}`}, {`{"integerValue":"9007199254740993"}`}, {`{"integerValue":"9007199254740994"}`},
		{`{"integerValue":"9223372036854775806"}`}, {`{"integerValue":"9223372036854775807"}`}, {`{"doubleValue":9223372036854775808}`}, {`{"doubleValue":"Infinity"}`},
		{`{"timestampValue":"1969-12-31T23:59:59.999999Z"}`}, {`{"timestampValue":"1970-01-01T00:00:00Z"}`, `{"timestampValue":"1970-01-01T01:00:00.0000009+01:00"}`},
		{`{"stringValue":""}`}, {`{"stringValue":"\u0000"}`}, {`{"stringValue":"\u0001"}`}, {`{"stringValue":"a"}`}, {`{"stringValue":"a\u0000"}`}, {`{"stringValue":"aa"}`}, {`{"stringValue":"é"}`},
		{`{"bytesValue":""}`}, {`{"bytesValue":"AA=="}`, `{"bytesValue":"AA"}`}, {`{"bytesValue":"/w=="}`, `{"bytesValue":"_w"}`},
		{reference + `a/b"}`}, {reference + `a/b/c/d"}`}, {reference + `a/b!"}`}, {reference + `a!/b"}`},
		{`{"geoPointValue":{"latitude":-1,"longitude":9}}`}, {`{"geoPointValue":{}}`}, {`{"geoPointValue":{"longitude":1}}`},
		{`{"arrayValue":{}}`}, {`{"arrayValue":{"values":[{"integerValue":"1"}]}}`}, {`{"arrayValue":{"values":[{"integerValue":"1"},{"nullValue":null}]}}`}, {`{"arrayValue":{"values":[{"integerValue":"2"}]}}`},
		{`{"mapValue":{"fields":{"__type__":{"stringValue":"__vector__"},"value":{"arrayValue":{"values":[{"doubleValue":9}]}}}}}`}, {`{"mapValue":{"fields":{"__type__":{"stringValue":"__vector__"},"value":{"arrayValue":{"values":[{"doubleValue":1},{"doubleValue":1}]}}}}}`},
		{`{"mapValue":{}}`}, {`{"mapValue":{"fields":{"a":{"integerValue":"1"}}}}`}, {`{"mapValue":{"fields":{"a":{"integerValue":"1"},"b":{"nullValue":null}}}}`}, {`{"mapValue":{"fields":{"a":{"integerValue":"2"}}}}`}, {`{"mapValue":{"fields":{"b":{"nullValue":null}}}}`},
	}
	var before []byte
	for _, group := range groups {
		var first []byte
		for _, text := range group {
			var v, again value
			if err := json.Unmarshal([]byte(text), &v); err != nil {
				t.Fatal(text, err)
			}
			key := v.key(true)
			if first == nil {
				first = key
			}
			if !bytes.Equal(key, first) || bytes.Compare(before, key) >= 0 || before != nil && bytes.HasPrefix(key, before) {
				t.Errorf("%s is not at its place: %x after %x", text, key, before)
			}
			if err := json.Unmarshal(v.json(nil), &again); err != nil || !bytes.Equal(again.json(nil), v.json(nil)) || !bytes.Equal(again.key(false), v.key(false)) {
				t.Errorf("%s changes when it is stored: %s %v", text, v.json(nil), err)
			}
		}
		before = first
	}
	if got := (value{kind: double, f: math.Inf(1)}).size(); got != 8 {
		t.Error(got)
	}
	// The example of the documentation of storage sizes: 147 bytes.
	task := fields{"type": {kind: text, s: "Personal"}, "done": {kind: boolean}, "priority": {kind: integer, n: 1}, "description": {kind: text, s: "Learn Cloud Firestore"}}
	if got := nameSize("users/jeff/tasks/my_task_id") + task.size() + 32; got != 147 {
		t.Error(got)
	}
}

// TestQueries runs queries on a few cities. The result is the list of their IDs.
func TestQueries(t *testing.T) {
	b := newBench(t)
	writes := []string{}
	for id, fields := range map[string]string{
		"cities/BJ": `"state":{"nullValue":null},"pop":{"integerValue":"21500000"},"tags":{"arrayValue":{"values":[{"stringValue":"jingjinji"},{"stringValue":"hebei"}]}}`,
		"cities/DC": `"state":{"nullValue":null},"pop":{"integerValue":"680000"},"tags":{"arrayValue":{"values":[{"stringValue":"east_coast"}]}}`,
		"cities/LA": `"state":{"stringValue":"CA"},"pop":{"integerValue":"3900000"},"tags":{"arrayValue":{"values":[{"stringValue":"west_coast"},{"stringValue":"socal"}]}}`,
		"cities/SF": `"state":{"stringValue":"CA"},"pop":{"doubleValue":860000},"tags":{"arrayValue":{"values":[{"stringValue":"west_coast"},{"stringValue":"norcal"}]}}`,
		"cities/TK": `"pop":{"stringValue":"many"},"in":{"mapValue":{"fields":{"b c":{"integerValue":"1"}}}}`, "cities/SF/landmarks/bridge": `"pop":{"integerValue":"1"}`, "landmarks/tower": `"pop":{"integerValue":"2"}`,
	} {
		writes = append(writes, `{"update":{"name":"`+documents+`/`+id+`","fields":{`+fields+`}}}`)
	}
	b.call("POST", root+":commit", `{"writes":[`+strings.Join(writes, ",")+`]}`, 200)

	const cities = `"from":[{"collectionId":"cities"}]`
	filter := func(field, op, value string) string {
		return `{"fieldFilter":{"field":{"fieldPath":"` + field + `"},"op":"` + op + `","value":` + value + `}}`
	}
	both := func(op string, filters ...string) string {
		return `{"compositeFilter":{"op":"` + op + `","filters":[` + strings.Join(filters, ",") + `]}}`
	}
	where := func(filter string) string { return cities + `,"where":` + filter }
	order := func(orders ...string) string {
		list := []string{}
		for _, o := range orders {
			field, descending := strings.CutPrefix(o, "-")
			list = append(list, `{"field":{"fieldPath":"`+field+`"},"direction":"`+direction(descending)+`"}`)
		}
		return `,"orderBy":[` + strings.Join(list, ",") + `]`
	}
	integer := func(n string) string { return `{"integerValue":"` + n + `"}` }
	words := func(list ...string) string {
		return `{"arrayValue":{"values":[{"stringValue":"` + strings.Join(list, `"},{"stringValue":"`) + `"}]}}`
	}
	name := func(id string) string { return `{"referenceValue":"` + documents + `/cities/` + id + `"}` }
	begin, end := name("__id-9223372036854775808__"), strings.Replace(name("__id-9223372036854775808__"), "/cities/", `/cities\u0000/`, 1)
	const california, nothing = `{"stringValue":"CA"}`, `{"nullValue":null}`
	isCalifornia := filter("state", "EQUAL", california)
	found := regexp.MustCompile(`"document":\{"name":"[^"]*/([^"/]+)"`)
	run := func(at, query string, want string) {
		t.Helper()
		got := []string{}
		for _, match := range found.FindAllStringSubmatch(b.call("POST", root+at+":runQuery", `{"structuredQuery":{`+query+`}}`, 200), -1) {
			got = append(got, match[1])
		}
		if text := strings.Join(got, " "); text != want {
			t.Errorf("%s: got %q, want %q", query, text, want)
		}
	}
	for _, c := range [][2]string{
		{cities, "BJ DC LA SF TK"},
		{cities + order("-__name__") + `,"limit":2,"offset":1`, "SF LA"},
		{cities + order("pop"), "DC SF LA BJ TK"}, // numbers before texts
		{cities + order("-pop") + `,"startAt":{"values":[` + integer("3900000") + `],"before":true},"endAt":{"values":[{"doubleValue":680000}],"before":true}`, "LA SF"},
		{cities + order("pop") + `,"startAt":{"values":[` + integer("860000") + `]},"endAt":{"values":[` + integer("21500000") + `]}`, "LA BJ"},
		{cities + `,"startAt":{"values":[` + name("DC") + `]}` + order("__name__"), "LA SF TK"},
		{where(isCalifornia), "LA SF"},
		{where(filter("state", "NOT_EQUAL", `{"stringValue":"NY"}`)), "LA SF"}, // neither null nor missing
		{where(filter("state", "NOT_IN", words("CA"))), ""},
		{where(`{"unaryFilter":{"field":{"fieldPath":"state"},"op":"IS_NULL"}}`), "BJ DC"},
		{where(`{"unaryFilter":{"field":{"fieldPath":"state"},"op":"IS_NOT_NULL"}}`), "LA SF"},
		{where(filter("pop", "GREATER_THAN", integer("860000"))), "LA BJ"}, // only numbers, in their order
		{where(both("AND", filter("pop", "GREATER_THAN_OR_EQUAL", integer("860000")), filter("pop", "LESS_THAN", integer("21500000")))), "SF LA"},
		{where(filter("in.`b c`", "LESS_THAN_OR_EQUAL", integer("1"))), "TK"},
		{where(filter("state", "IN", words("CA", "NY"))), "LA SF"},
		{where(filter("tags", "ARRAY_CONTAINS", `{"stringValue":"socal"}`)), "LA"},
		{where(both("AND", isCalifornia, filter("tags", "ARRAY_CONTAINS_ANY", words("norcal", "hebei")))), "SF"},
		{where(both("OR", filter("pop", "EQUAL", integer("680000")), both("AND", isCalifornia, filter("tags", "ARRAY_CONTAINS", `{"stringValue":"norcal"}`)))), "DC SF"},
		{where(filter("tags", "EQUAL", words("east_coast"))), "DC"},
		{where(filter("__name__", "GREATER_THAN", name("LA"))), "SF TK"},
		{`"from":[{"collectionId":"landmarks","allDescendants":true}]`, "bridge tower"},
		{`"from":[{"allDescendants":true}],"limit":6`, "BJ DC LA SF bridge TK"},
		// How client libraries find a collection with all that is below it.
		{`"from":[{"allDescendants":true}],"startAt":{"values":[` + begin + `],"before":true},"endAt":{"values":[` + end + `]}` + order("__name__"), "BJ DC LA SF bridge TK"},
		{`"from":[{"allDescendants":true}],"where":` + both("AND", filter("__name__", "GREATER_THAN_OR_EQUAL", begin), filter("__name__", "LESS_THAN", end)), "BJ DC LA SF bridge TK"},
	} {
		run("", c[0], c[1])
	}
	run("/cities/SF", `"from":[{"collectionId":"landmarks"}]`, "bridge")
	b.call("POST", root+":runQuery", `{"structuredQuery":{`+cities+order("pop")+`,"offset":4,"select":{"fields":[{"fieldPath":"__name__"}]}}}`, 200, `/TK","createTime"`, `"skippedResults":4`)
	b.call("POST", root+":runQuery", `{"structuredQuery":{"from":[{"collectionId":"none"}]}}`, 200, `[{"readTime":"`, `"}]`)

	// An equality with another order needs a composite index. One serves both directions.
	needs := where(isCalifornia) + order("-pop")
	index := func(scope string, fields ...string) {
		list := []string{}
		for _, f := range fields {
			path, mode, _ := strings.Cut(f, " ")
			list = append(list, `{"fieldPath":"`+path+`",`+mode+`}`)
		}
		b.call("POST", parent+"(default)/collectionGroups/cities/indexes", `{"queryScope":"`+scope+`","fields":[`+strings.Join(list, ",")+`]}`, 200)
	}
	const up, down, contains = ` "order":"ASCENDING"`, ` "order":"DESCENDING"`, ` "arrayConfig":"CONTAINS"`
	index("COLLECTION_GROUP", "state"+up, "pop"+up)
	index("COLLECTION", "tags"+contains, "pop"+up)
	index("COLLECTION", "in"+up, "state"+up, "pop"+up)
	b.call("POST", root+":runQuery", `{"structuredQuery":{`+needs+`}}`, 400, "state ASCENDING, pop DESCENDING, __name__ DESCENDING", "FAILED_PRECONDITION")
	index("COLLECTION", "state"+down, "pop"+up)
	run("", needs, "LA SF")
	run("", where(isCalifornia)+order("pop"), "SF LA")
	b.call("POST", root+":runQuery", `{"structuredQuery":{`+where(isCalifornia)+order("pop", "-__name__")+`}}`, 400, "requires an index")
	run("", where(both("AND", isCalifornia, filter("tags", "ARRAY_CONTAINS", `{"stringValue":"socal"}`)))+order("pop"), "LA") // two indexes merged

	b.call("POST", root+":runQuery", `{"structuredQuery":{`+where(both("AND", isCalifornia, filter("name", "EQUAL", california)))+order("pop")+`}}`, 400, "requires an index") // one that covers a part

	for _, c := range [][2]string{
		{where(filter("a", "EQUAL", strings.Repeat(`{"mapValue":{"fields":{"a":`, 22)+nothing+strings.Repeat(`}}}`, 22))), "levels deep"},
		{where(both("OR", isCalifornia, filter("a", "NOT_IN", words("1")))), "NOT_IN cannot"},
		{`"from":[{"collectionId":"cities"},{"collectionId":"a"}]`, "one collection"},
		{where(filter("state", "NOT_IN", words(strings.Split("a b c d e f g h i j k", " ")...))), "at most 10"},
		{where(filter("state", "IN", words(strings.Split(strings.Repeat("a", 31), "")...))), ""}, // one value
		{where(both("AND", filter("a", "IN", words("1", "2", "3", "4", "5", "6")), filter("b", "IN", words("1", "2", "3", "4", "5", "6")))), "30 disjunctions"},
		{where(both("AND", filter("state", "NOT_EQUAL", california), filter("pop", "NOT_EQUAL", california))), "at most one of"},
		{where(both("AND", filter("a", "ARRAY_CONTAINS", california), filter("b", "ARRAY_CONTAINS", california))), "at most one ARRAY"},
		{where(filter("pop", "LESS_THAN", nothing)), "null or NaN"},
		{where(filter("pop", "LESS_THAN", integer("1"))) + order("__name__"), "orderBy must have the field"},
		{where(strings.Repeat(`{"compositeFilter":{"op":"AND","filters":[`, 21) + isCalifornia + strings.Repeat(`]}}`, 21)), "levels deep"},
		{where(both("OR", slices.Repeat([]string{isCalifornia}, 101)...)), "at most 100 filters"},
		{`"from":[{"allDescendants":true}],"where":` + isCalifornia, "every collection"},
		{cities + `,"startAt":{"values":[` + california + `]}`, "as many as orderBy"},
		{cities + `,"findNearest":{}`, "findNearest"},
		{where(filter("pop", "LESS_THAN", end)), "only with __name__"},
		{where(filter("__name__", "IN", `{"arrayValue":{"values":[`+begin+`]}}`)), "the name of a document"},
	} {
		if c[1] == "" {
			run("", c[0], "")
		} else {
			b.call("POST", root+":runQuery", `{"structuredQuery":{`+c[0]+`}}`, 400, c[1])
		}
	}

	total := func(query, aggregations string, code int, parts ...string) {
		t.Helper()
		b.call("POST", root+":runAggregationQuery", `{"structuredAggregationQuery":{"structuredQuery":{`+query+`},"aggregations":[`+aggregations+`]}}`, code, parts...)
	}
	const sum = `{"alias":"s","sum":{"field":{"fieldPath":"pop"}}}`
	total(cities, `{"count":{}},`+sum+`,{"alias":"a","avg":{"field":{"fieldPath":"pop"}}},{"count":{"upTo":"2"}}`, 200,
		`"a":{"doubleValue":6735000}`, `"field_1":{"integerValue":"5"}`, `"field_2":{"integerValue":"2"}`, `"s":{"doubleValue":26940000}`)
	total(where(filter("pop", "GREATER_THAN", integer("860000"))), sum, 200, `"s":{"integerValue":"25400000"}`)
	total(`"from":[{"collectionId":"none"}]`, sum+`,{"alias":"a","avg":{"field":{"fieldPath":"pop"}}}`, 200, `"a":{"nullValue":null}`, `"s":{"integerValue":"0"}`)
	total(cities, sum+","+sum, 400, "Two aggregations")
}
