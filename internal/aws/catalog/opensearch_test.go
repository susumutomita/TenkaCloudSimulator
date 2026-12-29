package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// identityStatements is the Authorizer of the product for one identity policy
// that every caller but the administrator has.
func identityStatements(t *testing.T, statements string) Authorizer {
	t.Helper()
	policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[` + statements + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	return func(_ context.Context, principal, action, resource string) (string, error) {
		if principal == core.Administrator {
			return "allowed", nil
		}
		return core.Evaluate(policy, action, resource), nil
	}
}

// ownSession is an unrelated Allow whose variable needs context that the
// catalog does not have, so nothing in the policy of the caller is granted.
const ownSession = `{"Effect":"Allow","Action":"ssm:TerminateSession","Resource":"arn:aws:ssm:*:*:session/${aws:userid}-*"}`

const osDomainARN = "arn:aws:es:us-east-1:000000000000:domain/"

// osCall sends one request signed for es that arrived on the numeric loopback
// listener 127.0.0.1:4510.
func (h *harness) osCall(method, region, target, body string) reply {
	h.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	sign(req, "es", region)
	req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, csLoopback))
	return h.do(req)
}

func (h *harness) osAPI(method, path string, input any) reply {
	h.t.Helper()
	body := ""
	if input != nil {
		data, _ := json.Marshal(input)
		body = string(data)
	}
	return h.osCall(method, "us-east-1", path, body)
}

// osDomain creates a domain in the Region and returns the path of its endpoint.
func (h *harness) osDomain(region, name string) string {
	h.t.Helper()
	r := h.osCall("POST", region, "/2021-01-01/opensearch/domain", `{"DomainName":"`+name+`","EngineVersion":"OpenSearch_2.19"}`)
	if r.status != 200 {
		h.t.Fatalf("create domain %d %s", r.status, r.raw)
	}
	endpoint, _ := r.body["DomainStatus"].(map[string]any)["Endpoint"].(string)
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Host != "127.0.0.1:4510" || !strings.HasPrefix(u.Path, "/_opensearch/"+region+"/"+name+"/") {
		h.t.Fatalf("endpoint %q is not the accepted numeric loopback socket", endpoint)
	}
	return u.Path
}

func osSchema(fields ...string) map[string]any {
	properties := map[string]any{}
	for i := 0; i+1 < len(fields); i += 2 {
		properties[fields[i]] = map[string]any{"type": fields[i+1]}
	}
	return map[string]any{"mappings": map[string]any{"properties": properties}}
}

func (h *harness) osIndex(domain, index string, fields ...string) {
	h.t.Helper()
	r := h.osAPI("POST", "/2021-01-01/opensearch/domain/"+domain+"/index", map[string]any{"IndexName": index, "IndexSchema": osSchema(fields...)})
	if r.status != 200 || r.body["Status"] != "CREATED" {
		h.t.Fatalf("create index %d %s", r.status, r.raw)
	}
}

// osMovies creates the domain movies with the index films (title text, genre
// keyword) and returns the endpoint path.
func (h *harness) osMovies() string {
	h.t.Helper()
	ep := h.osDomain("us-east-1", "movies")
	h.osIndex("movies", "films", "title", "text", "genre", "keyword")
	return ep
}

func (h *harness) osPut(ep, index, id, source string) reply {
	h.t.Helper()
	return h.osCall("PUT", "us-east-1", ep+"/"+index+"/_doc/"+id, source)
}

func (h *harness) osSearch(ep, index, body string) reply {
	h.t.Helper()
	return h.osCall("POST", "us-east-1", ep+"/"+index+"/_search", body)
}

func osHits(t *testing.T, r reply) (string, []string) {
	t.Helper()
	if r.status != 200 {
		t.Fatalf("search %d %s", r.status, r.raw)
	}
	hits := r.body["hits"].(map[string]any)
	var ids []string
	for _, item := range hits["hits"].([]any) {
		ids = append(ids, item.(map[string]any)["_id"].(string))
	}
	return fmt.Sprint(hits["total"].(map[string]any)["value"]), ids
}

func osType(r reply) string {
	failure, _ := r.body["error"].(map[string]any)
	kind, _ := failure["type"].(string)
	return kind
}

func osRows(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out []string
	for _, table := range []string{"aws_opensearch_indexes", "aws_opensearch_documents", "aws_opensearch_terms", "aws_opensearch_reclaim", "aws_catalog_resources"} {
		probe, err := db.Query("SELECT * FROM " + table + " LIMIT 0")
		if err != nil {
			t.Fatal(err)
		}
		columns, _ := probe.Columns()
		probe.Close()
		order := make([]string, len(columns))
		for i := range columns {
			order[i] = fmt.Sprint(i + 1)
		}
		rows, err := db.Query("SELECT * FROM " + table + " ORDER BY " + strings.Join(order, ","))
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprint(table, values))
		}
		rows.Close()
	}
	return strings.Join(out, "\n")
}

func osRestart(t *testing.T, h *harness) {
	t.Helper()
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{openSearch})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
}

func osHarnessOn(t *testing.T, db *sql.DB) *harness {
	t.Helper()
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)}
	osRestart(t, h)
	return h
}

func TestOpenSearchIndexLifecycleOverTheWire(t *testing.T) {
	h := newHarness(t, openSearch)
	h.osDomain("us-east-1", "movies")
	base := "/2021-01-01/opensearch/domain/movies/index"

	created := h.osAPI("POST", base, map[string]any{"IndexName": "films", "IndexSchema": map[string]any{"mappings": map[string]any{"dynamic": "strict", "properties": map[string]any{"title": map[string]any{"type": "text"}}}}})
	if created.status != 200 || created.raw != `{"Status":"CREATED"}`+"\n" && created.raw != `{"Status":"CREATED"}` {
		t.Fatalf("create %d %q", created.status, created.raw)
	}
	expect(t, h.osAPI("POST", base, map[string]any{"IndexName": "films", "IndexSchema": osSchema()}), 409, "ResourceAlreadyExistsException")

	got := h.osAPI("GET", base+"/films", nil)
	want := `{"IndexSchema":{"mappings":{"dynamic":"strict","properties":{"title":{"type":"text"}}}}}`
	if got.status != 200 || strings.TrimSpace(got.raw) != want {
		t.Fatalf("get %d %s", got.status, got.raw)
	}

	// UpdateIndex changes only the fields it names; the others stay.
	updated := h.osAPI("PUT", base+"/films", map[string]any{"IndexSchema": osSchema("genre", "keyword", "title", "text")})
	if updated.status != 200 || updated.body["Status"] != "UPDATED" {
		t.Fatalf("update %d %s", updated.status, updated.raw)
	}
	want = `{"IndexSchema":{"mappings":{"dynamic":"strict","properties":{"genre":{"type":"keyword"},"title":{"type":"text"}}}}}`
	if got := h.osAPI("GET", base+"/films", nil); strings.TrimSpace(got.raw) != want {
		t.Fatalf("after update %s", got.raw)
	}
	before := osRows(t, h.db)
	expect(t, h.osAPI("PUT", base+"/films", map[string]any{"IndexSchema": osSchema("title", "keyword")}), 400, "ValidationException")
	settings := h.osAPI("PUT", base+"/films", map[string]any{"IndexSchema": map[string]any{"settings": map[string]any{"number_of_shards": 1}}})
	expect(t, settings, 400, "ValidationException")
	if !strings.Contains(settings.raw, "Index settings cannot be updated") {
		t.Fatalf("settings %s", settings.raw)
	}
	expect(t, h.osAPI("PUT", base+"/absent", map[string]any{"IndexSchema": osSchema()}), 409, "ResourceNotFoundException")
	expect(t, h.osAPI("GET", base+"/absent", nil), 409, "ResourceNotFoundException")
	expect(t, h.osAPI("DELETE", base+"/absent", nil), 409, "ResourceNotFoundException")
	for _, r := range []reply{
		h.osAPI("POST", "/2021-01-01/opensearch/domain/nothing/index", map[string]any{"IndexName": "films", "IndexSchema": osSchema()}),
		h.osAPI("GET", "/2021-01-01/opensearch/domain/nothing/index/films", nil),
		h.osAPI("PUT", "/2021-01-01/opensearch/domain/nothing/index/films", map[string]any{"IndexSchema": osSchema()}),
		h.osAPI("DELETE", "/2021-01-01/opensearch/domain/nothing/index/films", nil),
	} {
		expect(t, r, 409, "ResourceNotFoundException")
	}
	if after := osRows(t, h.db); after != before {
		t.Fatalf("a refused index call changed state:\n%s\n%s", before, after)
	}

	deleted := h.osAPI("DELETE", base+"/films", nil)
	if deleted.status != 200 || deleted.body["Status"] != "DELETED" {
		t.Fatalf("delete %d %s", deleted.status, deleted.raw)
	}
	expect(t, h.osAPI("GET", base+"/films", nil), 409, "ResourceNotFoundException")
	// An index without a mapping is an index with no field.
	h.osAPI("POST", base, map[string]any{"IndexName": "empty", "IndexSchema": map[string]any{}})
	if got := h.osAPI("GET", base+"/empty", nil); strings.TrimSpace(got.raw) != `{"IndexSchema":{"mappings":{"properties":{}}}}` {
		t.Fatalf("empty %s", got.raw)
	}
	h.osAPI("POST", base, map[string]any{"IndexName": "bare", "IndexSchema": map[string]any{"mappings": map[string]any{}}})
	if got := h.osAPI("GET", base+"/bare", nil); got.status != 200 {
		t.Fatalf("bare %s", got.raw)
	}
}

func TestOpenSearchRefusesIndexSchemasAndNamesItWouldIgnore(t *testing.T) {
	h := newHarness(t, openSearch)
	h.osDomain("us-east-1", "movies")
	before := osRows(t, h.db)
	base := "/2021-01-01/opensearch/domain/movies/index"
	field := func(name string, body any) map[string]any {
		return map[string]any{"mappings": map[string]any{"properties": map[string]any{name: body}}}
	}
	for name, schema := range map[string]any{
		"settings":            map[string]any{"settings": map[string]any{"number_of_shards": 1}},
		"aliases":             map[string]any{"aliases": map[string]any{}},
		"mappings type":       map[string]any{"mappings": "x"},
		"dynamic true":        map[string]any{"mappings": map[string]any{"dynamic": true}},
		"dynamic false text":  map[string]any{"mappings": map[string]any{"dynamic": "false"}},
		"mapping member":      map[string]any{"mappings": map[string]any{"_source": map[string]any{"enabled": false}}},
		"properties type":     map[string]any{"mappings": map[string]any{"properties": []any{}}},
		"field not an object": field("title", "text"),
		"field without type":  field("title", map[string]any{}),
		"numeric type":        field("year", map[string]any{"type": "integer"}),
		"type not a string":   field("title", map[string]any{"type": 1}),
		"analyzer":            field("title", map[string]any{"type": "text", "analyzer": "english"}),
		"semantic enrichment": field("title", map[string]any{"type": "text", "semantic_enrichment": map[string]any{"status": "ENABLED"}}),
		"dotted name":         field("a.b", map[string]any{"type": "text"}),
		"metadata name":       field("_id", map[string]any{"type": "keyword"}),
		"empty name":          field("", map[string]any{"type": "keyword"}),
		"space in name":       field("a b", map[string]any{"type": "keyword"}),
		"long name":           field(strings.Repeat("a", 65), map[string]any{"type": "keyword"}),
	} {
		r := h.osAPI("POST", base, map[string]any{"IndexName": "films", "IndexSchema": schema})
		if r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if r := h.osAPI("POST", base, map[string]any{"IndexName": "films", "IndexSchema": field(strings.Repeat("a", 64), map[string]any{"type": "keyword"})}); r.status != 200 {
		t.Fatalf("a 64 character field name %s", r.raw)
	}
	h.osAPI("DELETE", base+"/films", nil)
	openSearchReclaimWait(h.db)

	// The official pattern uses a lookahead RE2 cannot compile; every rule of
	// it is restored, and control characters are refused as well.
	for _, name := range []string{".", "..", "_a", "-a", "A", "aB", "a b", "a,b", "a:b", `a"b`, "a+b", "a*b", `a\b`, "a|b", "a?b", "a#b", "a>b", "a<b", "a\x00b", "a\nb", "a\u0085b", strings.Repeat("a", 256)} {
		r := h.osAPI("POST", base, map[string]any{"IndexName": name, "IndexSchema": osSchema()})
		if r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("index name %q: %d %s", name, r.status, r.raw)
		}
	}
	for _, name := range []string{"a\x00b", "A", "a b", "..", "_a"} {
		if r := h.osAPI("GET", base+"/"+url.PathEscape(name), nil); r.status != 400 {
			t.Fatalf("get %q: %d %s", name, r.status, r.raw)
		}
	}
	for _, domain := range []string{"ab", "Movies", "mo_vies", "1movies", strings.Repeat("a", 29)} {
		if r := h.osAPI("POST", "/2021-01-01/opensearch/domain/"+domain+"/index", map[string]any{"IndexName": "films", "IndexSchema": osSchema()}); r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("domain name %q: %d %s", domain, r.status, r.raw)
		}
	}
	if after := osRows(t, h.db); after != before {
		t.Fatalf("a refused request stored something:\n%s", after)
	}
	// A process that does not serve OpenSearch Service has no domain endpoint.
	if other := newHarness(t, cloudSearch); other.engine.serveOpenSearchDomain(httptest.NewRecorder(), httptest.NewRequest("GET", "/_opensearch/us-east-1/movies/1/films/_search", nil)) {
		t.Fatal("the endpoint was served without the service")
	}
	for _, name := range []string{"a", "a_b-c", "...", ".a", "9", "é", strings.Repeat("a", 255)} {
		if r := h.osAPI("POST", base, map[string]any{"IndexName": name, "IndexSchema": osSchema()}); r.status != 200 {
			t.Fatalf("index name %q: %d %s", name, r.status, r.raw)
		}
	}
}

func TestOpenSearchIndexAndFieldLimitsAreCountedInTheWrite(t *testing.T) {
	h := newHarness(t, openSearch)
	h.osDomain("us-east-1", "movies")
	h.osDomain("us-east-1", "books")
	base := "/2021-01-01/opensearch/domain/movies/index"
	for i := 0; i < openSearchMaxIndexes; i++ {
		h.osIndex("movies", fmt.Sprint("i", i))
	}
	over := h.osAPI("POST", base, map[string]any{"IndexName": "over", "IndexSchema": osSchema()})
	expect(t, over, 400, "ValidationException")
	if !strings.Contains(over.raw, "at most 16 indexes") {
		t.Fatalf("limit %s", over.raw)
	}
	// The limit is per domain, and a deleted index frees a place.
	h.osIndex("books", "over")
	h.osAPI("DELETE", base+"/i0", nil)
	h.osIndex("movies", "over")
	openSearchReclaimWait(h.db) // The deleted rows go in the background; the test compares all rows below.

	var fields []string
	for i := 0; i < openSearchMaxFields; i++ {
		fields = append(fields, fmt.Sprint("f", i), "keyword")
	}
	h.osIndex("books", "wide", fields...)
	expect(t, h.osAPI("POST", "/2021-01-01/opensearch/domain/books/index", map[string]any{"IndexName": "wider", "IndexSchema": osSchema(append(fields, "extra", "text")...)}), 400, "ValidationException")
	before := osRows(t, h.db)
	expect(t, h.osAPI("PUT", "/2021-01-01/opensearch/domain/books/index/wide", map[string]any{"IndexSchema": osSchema("extra", "text")}), 400, "ValidationException")
	if after := osRows(t, h.db); after != before {
		t.Fatal("a refused update changed the mapping")
	}
	// Naming a mapped field again adds nothing.
	if r := h.osAPI("PUT", "/2021-01-01/opensearch/domain/books/index/wide", map[string]any{"IndexSchema": osSchema("f0", "keyword")}); r.status != 200 {
		t.Fatalf("idempotent update %s", r.raw)
	}
}

func TestOpenSearchIndexAuthorizationPrecedesDisclosure(t *testing.T) {
	h := newHarness(t, openSearch)
	h.osDomain("us-east-1", "movies")
	h.osDomain("us-east-1", "books")
	h.osIndex("movies", "films", "title", "text")
	before := osRows(t, h.db)
	calls := map[string][3]string{
		"CreateIndex": {"POST", "/index", `{"IndexName":"more","IndexSchema":{}}`},
		"GetIndex":    {"GET", "/index/films", ""},
		"UpdateIndex": {"PUT", "/index/films", `{"IndexSchema":{"mappings":{"properties":{"genre":{"type":"keyword"}}}}}`},
		"DeleteIndex": {"DELETE", "/index/films", ""},
	}
	for action, call := range calls {
		// A denial of the action, and an explicit denial of this one domain.
		for _, key := range []string{"es:" + action, "es:" + action + " " + osDomainARN + "movies"} {
			h.policy.deny[key] = true
			for _, domain := range []string{"movies", "nothing"} {
				if key != "es:"+action && domain == "nothing" {
					continue
				}
				r := h.osCall(call[0], "us-east-1", "/2021-01-01/opensearch/domain/"+domain+call[1], call[2])
				if r.status != 403 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
					t.Fatalf("%s on %s with %s: %d %s", action, domain, key, r.status, r.raw)
				}
			}
			delete(h.policy.deny, key)
		}
		if last := h.policy.calls[len(h.policy.calls)-1]; last != "simulator-admin es:"+action+" "+osDomainARN+"movies" {
			t.Fatalf("%s was authorized as %q", action, last)
		}
	}
	if after := osRows(t, h.db); after != before {
		t.Fatal("a denied call changed state")
	}
	// A denial on one domain leaves the other domain usable.
	h.policy.deny["es:CreateIndex "+osDomainARN+"movies"] = true
	h.osIndex("books", "more")
	// An implicit denial is refused the same way.
	implicit, err := New(h.db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "participant", Authorize: func(context.Context, string, string, string) (string, error) {
		return "implicit-deny", nil
	}}, []*Service{openSearch})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = implicit
	r := h.osAPI("GET", "/2021-01-01/opensearch/domain/movies/index/films", nil)
	if r.status != 403 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != "implicit-deny" {
		t.Fatalf("implicit denial %d %s", r.status, r.raw)
	}
	if r := h.osCall("GET", "us-east-1", "/_opensearch/us-east-1/movies/1/films/_search", ""); r.status != 403 || r.raw != `{"Message":"IAM evaluation: implicit-deny"}`+"\n" {
		t.Fatalf("implicit endpoint denial %d %q", r.status, r.raw)
	}
}

func TestOpenSearchDocumentsAreIndexedReadSearchedAndDeleted(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	created := h.osPut(ep, "films", "1", ` {"title": "Star Wars", "genre": ["Sci-Fi", "Adventure"]} `)
	if created.status != 201 || strings.TrimSpace(created.raw) != `{"_id":"1","_index":"films","_version":1,"result":"created"}` {
		t.Fatalf("created %d %s", created.status, created.raw)
	}
	updated := h.osCall("POST", "us-east-1", ep+"/films/_doc/1?refresh=true", `{"title":"Star Wars: A New Hope","genre":"Sci-Fi"}`)
	if updated.status != 200 || strings.TrimSpace(updated.raw) != `{"_id":"1","_index":"films","_version":2,"result":"updated"}` {
		t.Fatalf("updated %d %s", updated.status, updated.raw)
	}
	for _, refresh := range []string{"refresh", "refresh=false", "refresh=wait_for"} {
		if r := h.osCall("PUT", "us-east-1", ep+"/films/_doc/2?"+refresh, `{"title":"The Empire strikes back","genre":"Sci-Fi"}`); r.status != 200 && r.status != 201 {
			t.Fatalf("%s: %d %s", refresh, r.status, r.raw)
		}
	}
	// The stored source is returned as it was sent, numbers and all.
	h.osPut(ep, "films", "3", `{"title":"Heat","genre":"Crime"}`)
	got := h.osCall("GET", "us-east-1", ep+"/films/_doc/1", "")
	if got.status != 200 || strings.TrimSpace(got.raw) != `{"_id":"1","_index":"films","_source":{"title":"Star Wars: A New Hope","genre":"Sci-Fi"},"_version":2,"found":true}` {
		t.Fatalf("get %d %s", got.status, got.raw)
	}
	if total, ids := osHits(t, h.osSearch(ep, "films", "")); total != "3" || strings.Join(ids, ",") != "1,2,3" {
		t.Fatalf("match all %s %v", total, ids)
	}
	if total, ids := osHits(t, h.osCall("GET", "us-east-1", ep+"/films/_search", `{"query":{"constant_score":{"filter":{"match":{"title":"STAR"}}}}}`)); total != "1" || ids[0] != "1" {
		t.Fatalf("match %s %v", total, ids)
	}

	deleted := h.osCall("DELETE", "us-east-1", ep+"/films/_doc/1?refresh=true", "")
	if deleted.status != 200 || strings.TrimSpace(deleted.raw) != `{"_id":"1","_index":"films","_version":3,"result":"deleted"}` {
		t.Fatalf("deleted %d %s", deleted.status, deleted.raw)
	}
	if r := h.osCall("GET", "us-east-1", ep+"/films/_doc/1", ""); r.status != 404 || strings.TrimSpace(r.raw) != `{"_id":"1","_index":"films","found":false}` {
		t.Fatalf("get after delete %d %s", r.status, r.raw)
	}
	if r := h.osCall("DELETE", "us-east-1", ep+"/films/_doc/1", ""); r.status != 404 || strings.TrimSpace(r.raw) != `{"_id":"1","_index":"films","result":"not_found"}` {
		t.Fatalf("delete again %d %s", r.status, r.raw)
	}
	if total, ids := osHits(t, h.osSearch(ep, "films", `{"query":{"match_all":{}}}`)); total != "2" || strings.Join(ids, ",") != "2,3" {
		t.Fatalf("after delete %s %v", total, ids)
	}
	// A document indexed again after its deletion starts at version 1.
	if r := h.osPut(ep, "films", "1", `{}`); r.status != 201 || fmt.Sprint(r.body["_version"]) != "1" {
		t.Fatalf("recreated %d %s", r.status, r.raw)
	}
	// Deleting the index removes its documents.
	h.osAPI("DELETE", "/2021-01-01/opensearch/domain/movies/index/films", nil)
	var left int
	openSearchReclaimWait(h.db)
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_opensearch_documents) + (SELECT count(*) FROM aws_opensearch_terms) + (SELECT count(*) FROM aws_opensearch_reclaim)").Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d documents outlived their index (%v)", left, err)
	}
	if r := h.osSearch(ep, "films", ""); r.status != 404 || osType(r) != "index_not_found_exception" {
		t.Fatalf("deleted index %d %s", r.status, r.raw)
	}
}

func TestOpenSearchSearchMatchesByFieldTypeWithoutRelevanceScores(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	for id, source := range map[string]string{
		"a": `{"title":"The Quick brown-fox","genre":"Comedy"}`,
		"b": `{"title":["Slow fox","Lazy dog"],"genre":["Drama","comedy"]}`,
		"c": `{"title":"quickly","genre":"Comedy Drama"}`,
		"d": `{"genre":"Drama"}`,
	} {
		if r := h.osPut(ep, "films", id, source); r.status != 201 {
			t.Fatalf("%s %s", id, r.raw)
		}
	}
	filter := func(clause string) string { return `{"query":{"bool":{"filter":` + clause + `}}}` }
	for query, want := range map[string]string{
		// match on a text field: any lowercased word of the query.
		filter(`{"match":{"title":"QUICK"}}`):           "a",
		filter(`{"match":{"title":"fox, dog!"}}`):       "a,b",
		filter(`{"match":{"title":{"query":"brown"}}}`): "a",
		filter(`{"match":{"title":"quick-ly"}}`):        "a",
		filter(`{"match":{"title":"!!"}}`):              "",
		filter(`{"match":{"title":"qui"}}`):             "",
		// term on a text field: one indexed word, compared as given.
		filter(`{"term":{"title":"quick"}}`):    "a",
		filter(`{"term":{"title":"Quick"}}`):    "",
		filter(`{"term":{"title":"slow fox"}}`): "",
		// keyword fields hold whole values, case and all.
		filter(`{"term":{"genre":"Comedy"}}`):           "a",
		filter(`{"term":{"genre":{"value":"comedy"}}}`): "b",
		filter(`{"term":{"genre":"Drama"}}`):            "b,d",
		filter(`{"match":{"genre":"Comedy Drama"}}`):    "c",
		filter(`{"match":{"genre":"drama"}}`):           "",
		// A field the index does not map matches nothing.
		filter(`{"term":{"year":"1999"}}`): "",
		// Every filter clause must match.
		filter(`[{"match":{"title":"fox"}},{"term":{"genre":"Drama"}}]`): "b",
		filter(`[{"match":{"title":"fox"}},{"term":{"genre":"Crime"}}]`): "",
		filter(`[{"match_all":{}},{"term":{"genre":"Drama"}}]`):          "b,d",
		filter(`[]`): "a,b,c,d",
		`{"query":{"constant_score":{"filter":{"term":{"genre":"Drama"}}}}}`: "b,d",
		`{"query":{"match_all":{}}}`:                                         "a,b,c,d",
		`{}`:                                                                 "a,b,c,d",
	} {
		if _, ids := osHits(t, h.osSearch(ep, "films", query)); strings.Join(ids, ",") != want {
			t.Fatalf("%s: got %v, want %s", query, ids, want)
		}
	}
	// The scores are the constants OpenSearch gives queries that do not score.
	all := h.osSearch(ep, "films", `{"query":{"match_all":{}},"size":1}`)
	if strings.TrimSpace(all.raw) != `{"hits":{"hits":[{"_id":"a","_index":"films","_score":1.0,"_source":{"title":"The Quick brown-fox","genre":"Comedy"}}],"max_score":1.0,"total":{"relation":"eq","value":4}},"timed_out":false}` {
		t.Fatalf("match_all body %s", all.raw)
	}
	if r := h.osSearch(ep, "films", `{"query":{"constant_score":{"filter":{"term":{"genre":"Drama"}}}}}`); !strings.Contains(r.raw, `"_score":1.0`) || !strings.Contains(r.raw, `"max_score":1.0`) {
		t.Fatalf("constant_score %s", r.raw)
	}
	if r := h.osSearch(ep, "films", filter(`{"term":{"genre":"Drama"}}`)); !strings.Contains(r.raw, `"_score":0.0`) || !strings.Contains(r.raw, `"max_score":0.0`) {
		t.Fatalf("bool filter %s", r.raw)
	}
	if r := h.osSearch(ep, "films", filter(`{"term":{"genre":"Crime"}}`)); !strings.Contains(r.raw, `"max_score":null`) || !strings.Contains(r.raw, `"hits":[]`) {
		t.Fatalf("no hit %s", r.raw)
	}
	// from and size page the hits in id order; the total counts every match.
	for window, want := range map[string]string{`"from":1,"size":2`: "b,c", `"from":3`: "d", `"from":4`: "", `"size":0`: "", `"from":0,"size":10000`: "a,b,c,d", `"from":10000,"size":0`: ""} {
		total, ids := osHits(t, h.osSearch(ep, "films", `{`+window+`}`))
		if total != "4" || strings.Join(ids, ",") != want {
			t.Fatalf("%s: %s %v", window, total, ids)
		}
	}
	if r := h.osSearch(ep, "films", `{"size":0}`); !strings.Contains(r.raw, `"max_score":null`) {
		t.Fatalf("size 0 %s", r.raw)
	}
}

// A search answers from the stored terms and reads only the sources of the
// page it returns, so its cost follows the page and not the stored data. A
// damaged source outside the page is never read; one inside it fails the
// search with 500.
func TestOpenSearchSearchReadsOnlyThePageItReturns(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	for id, source := range map[string]string{"a": `{"title":"red fox","genre":"x"}`, "b": `{"title":"blue fox","genre":"y"}`, "c": `{"title":"red dog","genre":"x"}`, "d": `{"title":"red cat","genre":"x"}`} {
		if r := h.osPut(ep, "films", id, source); r.status != 201 {
			t.Fatalf("%s %d %s", id, r.status, r.raw)
		}
	}
	inject(t, h.db, `UPDATE aws_opensearch_documents SET source='{' WHERE id IN ('c','d')`)
	for query, want := range map[string]string{
		`{"size":2}`: "4 a,b",
		`{"query":{"bool":{"filter":{"match":{"title":"red"}}}},"size":1}`:                              "3 a",
		`{"query":{"bool":{"filter":[{"term":{"genre":"x"}},{"match":{"title":"fox cat"}}]}},"size":1}`: "2 a",
		`{"query":{"constant_score":{"filter":{"term":{"genre":"x"}}}},"size":0}`:                       "3 ",
		`{"query":{"bool":{"filter":{"match":{"title":"dog"}}}},"from":1}`:                              "1 ",
	} {
		total, ids := osHits(t, h.osSearch(ep, "films", query))
		if got := total + " " + strings.Join(ids, ","); got != want {
			t.Fatalf("%s: got %q, want %q", query, got, want)
		}
	}
	if r := h.osSearch(ep, "films", `{"query":{"bool":{"filter":{"match":{"title":"dog"}}}}}`); r.status != 500 {
		t.Fatalf("a damaged source in the page %d %s", r.status, r.raw)
	}
}

// The terms of a document are replaced when it is written again and removed
// with it, and a keyword value is matched byte for byte, NUL included.
func TestOpenSearchTermsFollowTheStoredDocument(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	count := func(query string) string {
		total, ids := osHits(t, h.osSearch(ep, "films", `{"query":{"bool":{"filter":`+query+`}}}`))
		return total + " " + strings.Join(ids, ",")
	}
	h.osPut(ep, "films", "1", `{"title":"fox fox Fox","genre":["a\u0000b","a"]}`)
	if got := count(`{"match":{"title":"fox"}}`); got != "1 1" {
		t.Fatalf("written %q", got)
	}
	if got := count(`{"term":{"genre":"a\u0000b"}}`) + "|" + count(`{"term":{"genre":"a\u0000"}}`) + "|" + count(`{"term":{"genre":"a"}}`); got != "1 1|0 |1 1" {
		t.Fatalf("keyword with NUL %q", got)
	}
	h.osPut(ep, "films", "1", `{"title":"dog"}`)
	if got := count(`{"match":{"title":"fox"}}`) + "|" + count(`{"term":{"genre":"a"}}`) + "|" + count(`{"match":{"title":"dog"}}`); got != "0 |0 |1 1" {
		t.Fatalf("rewritten %q", got)
	}
	var terms int
	if err := h.db.QueryRow(`SELECT count(*) FROM aws_opensearch_terms`).Scan(&terms); err != nil || terms != 1 {
		t.Fatalf("%d terms after the rewrite (%v)", terms, err)
	}
	// A text value without a word and an empty array store no term.
	h.osPut(ep, "films", "1", `{"title":"!! ?","genre":[]}`)
	if got := count(`{"match":{"title":"dog"}}`) + "|" + count(`{"match_all":{}}`); got != "0 |1 1" {
		t.Fatalf("no terms %q", got)
	}
	h.osCall("DELETE", "us-east-1", ep+"/films/_doc/1", "")
	if err := h.db.QueryRow(`SELECT count(*) FROM aws_opensearch_terms`).Scan(&terms); err != nil || terms != 0 {
		t.Fatalf("%d terms outlived their document (%v)", terms, err)
	}
}

// A search looks up at most 16 terms (a simulator bound) and a bool filter
// holds at most 1024 clauses (the default indices.query.bool.max_clause_count
// of OpenSearch), so the cost of one search cannot grow with the size of its
// body. Both refusals are 400 and change nothing.
func TestOpenSearchSearchBoundsItsTermsAndClauses(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	h.osPut(ep, "films", "a", `{"title":"w1 w16","genre":"g"}`)
	words := func(from, to int) string {
		var out []string
		for i := from; i <= to; i++ {
			out = append(out, fmt.Sprint("w", i))
		}
		return strings.Join(out, " ")
	}
	clauses := func(n int, clause string) string {
		return `{"query":{"bool":{"filter":[` + strings.TrimSuffix(strings.Repeat(clause+",", n), ",") + `]}}}`
	}
	filter := func(clause string) string { return `{"query":{"bool":{"filter":` + clause + `}}}` }
	before := osRows(t, h.db)
	for query, want := range map[string]string{
		filter(`{"match":{"title":"` + words(1, 16) + `"}}`):                                             "1",
		filter(`{"match":{"title":"` + words(1, 16) + " " + words(1, 16) + `"}}`):                        "1",
		filter(`[{"match":{"title":"` + words(1, 8) + `"}},{"match":{"title":"` + words(9, 16) + `"}}]`): "1",
		filter(`{"match":{"genre":"` + words(1, 500) + `"}}`):                                            "0",
		clauses(16, `{"term":{"genre":"g"}}`):                                                            "1",
		clauses(1024, `{"match_all":{}}`):                                                                "1",
		clauses(1024, `{"match":{"title":"!"}}`):                                                         "0",
	} {
		if total, _ := osHits(t, h.osSearch(ep, "films", query)); total != want {
			t.Fatalf("%.80s: total %s, want %s", query, total, want)
		}
	}
	for name, query := range map[string]string{
		"17 words":          filter(`{"match":{"title":"` + words(1, 17) + `"}}`),
		"17 words in two":   filter(`[{"match":{"title":"` + words(1, 9) + `"}},{"match":{"title":"` + words(9, 16) + `"}}]`),
		"17 term clauses":   clauses(17, `{"term":{"genre":"g"}}`),
		"900 term clauses":  clauses(900, `{"term":{"genre":"g"}}`),
		"1025 clauses":      clauses(1025, `{"match_all":{}}`),
		"1100 term clauses": clauses(1100, `{"term":{"genre":"g"}}`),
		"8000 words":        filter(`{"match":{"title":"` + words(1, 8000) + `"}}`),
	} {
		r := h.osSearch(ep, "films", query)
		if r.status != 400 || osType(r) != "illegal_argument_exception" {
			t.Fatalf("%s: %d %.300s", name, r.status, r.raw)
		}
	}
	if after := osRows(t, h.db); after != before {
		t.Fatal("a search changed state")
	}
}

// One search returns at most 1 MiB of stored sources (a simulator bound,
// checked from the stored lengths before any source is read), so a large
// size cannot make one request read every document of a full index.
func TestOpenSearchSearchReturnsAtMost1MiBOfSources(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	value := strings.Repeat("x", 60000)
	for i := 0; i < 18; i++ {
		if r := h.osPut(ep, "films", fmt.Sprintf("d%02d", i), `{"genre":"`+value+`"}`); r.status != 201 {
			t.Fatalf("put %d %s", r.status, r.raw)
		}
	}
	// 17 sources of 60,012 bytes fit; 18 do not, whatever the query.
	if total, ids := osHits(t, h.osSearch(ep, "films", `{"size":17}`)); total != "18" || len(ids) != 17 {
		t.Fatalf("17 hits: %s %d", total, len(ids))
	}
	if total, ids := osHits(t, h.osSearch(ep, "films", `{"from":1,"size":9999}`)); total != "18" || len(ids) != 17 {
		t.Fatalf("from 1: %s %d", total, len(ids))
	}
	for _, query := range []string{`{"size":18}`, `{"size":10000}`, `{"query":{"bool":{"filter":{"term":{"genre":"` + value + `"}}}},"size":100}`} {
		r := h.osSearch(ep, "films", query)
		if r.status != 400 || osType(r) != "illegal_argument_exception" || !strings.Contains(r.raw, "at most 1048576 bytes of _source") {
			t.Fatalf("%.60s: %d %.300s", query, r.status, r.raw)
		}
	}
	// A size that counts only (size 0) and a short page are not limited.
	if total, ids := osHits(t, h.osSearch(ep, "films", `{"size":0}`)); total != "18" || len(ids) != 0 {
		t.Fatalf("size 0: %s %d", total, len(ids))
	}
}

// A document stores at most 1024 distinct terms (a simulator bound), counted
// over its fields after analysis: repeated words count once.
func TestOpenSearchDocumentsHoldAtMost1024DistinctTerms(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	distinct := func(n int) string {
		var out []string
		for i := 0; i < n; i++ {
			out = append(out, fmt.Sprint("w", i))
		}
		return strings.Join(out, " ")
	}
	if r := h.osPut(ep, "films", "1", `{"title":"`+distinct(1023)+" W0 w0 "+`","genre":["a","a"]}`); r.status != 201 {
		t.Fatalf("1024 terms %d %s", r.status, r.raw)
	}
	before := osRows(t, h.db)
	for name, source := range map[string]string{
		"text":    `{"title":"` + distinct(1025) + `"}`,
		"keyword": `{"title":"` + distinct(1023) + `","genre":["a","b"]}`,
	} {
		r := h.osPut(ep, "films", "1", source)
		if r.status != 400 || osType(r) != "illegal_argument_exception" || !strings.Contains(r.raw, "at most 1024 distinct terms") {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if after := osRows(t, h.db); after != before {
		t.Fatal("a refused document changed state")
	}
}

// Removing an index row leaves its documents and terms unreachable; they are
// deleted in steps of at most 1024 term rows and then 32 documents, each its
// own statement, and an index created again under the same name gets a new
// key and starts empty while the old rows are still being removed.
func TestOpenSearchRemovedIndexesAreReclaimedInBoundedSteps(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	for i := 0; i < 70; i++ {
		if r := h.osPut(ep, "films", fmt.Sprint("d", i), `{"title":"`+words100(i)+`","genre":"g"}`); r.status != 201 {
			t.Fatalf("put %d %s", r.status, r.raw)
		}
	}
	count := func(table string) int {
		var n int
		if err := h.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	terms := count("aws_opensearch_terms")
	if terms <= openSearchReclaimTerms {
		t.Fatalf("only %d terms", terms)
	}
	// Remove the row without the operation, so no loop runs and every step is
	// observed here.
	inject(t, h.db, `DELETE FROM aws_opensearch_indexes WHERE name='films'`)
	h.osIndex("movies", "films", "title", "text", "genre", "keyword")
	if total, _ := osHits(t, h.osSearch(ep, "films", "")); total != "0" {
		t.Fatalf("a recreated index sees %s old documents", total)
	}
	var steps []string
	for {
		more, err := openSearchReclaimStep(context.Background(), h.db)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			break
		}
		steps = append(steps, fmt.Sprint(count("aws_opensearch_terms"), "/", count("aws_opensearch_documents"), "/", count("aws_opensearch_reclaim")))
	}
	var want []string
	for left := terms - openSearchReclaimTerms; ; left -= openSearchReclaimTerms {
		want = append(want, fmt.Sprint(max(left, 0), "/70/1"))
		if left <= 0 {
			break
		}
	}
	for left := 70 - openSearchReclaimDocuments; ; left -= openSearchReclaimDocuments {
		want = append(want, fmt.Sprint("0/", max(left, 0), "/1"))
		if left <= 0 {
			break
		}
	}
	want = append(want, "0/0/0")
	if strings.Join(steps, " ") != strings.Join(want, " ") {
		t.Fatalf("steps %v, want %v", steps, want)
	}

	// The operations start the loop themselves; a restart resumes one left
	// over by a stopped process.
	h.osPut(ep, "films", "n", `{"title":"new"}`)
	expect(t, h.osAPI("DELETE", "/2021-01-01/opensearch/domain/movies/index/films", nil), 200, "")
	openSearchReclaimWait(h.db)
	if n := count("aws_opensearch_terms") + count("aws_opensearch_documents") + count("aws_opensearch_reclaim"); n != 0 {
		t.Fatalf("%d rows left after DeleteIndex", n)
	}
	h.osIndex("movies", "films", "title", "text")
	h.osPut(ep, "films", "n", `{"title":"new"}`)
	inject(t, h.db, `DELETE FROM aws_opensearch_indexes WHERE name='films'`)
	osRestart(t, h)
	openSearchReclaimWait(h.db)
	if n := count("aws_opensearch_terms") + count("aws_opensearch_documents") + count("aws_opensearch_reclaim"); n != 0 {
		t.Fatalf("%d rows left after a restart", n)
	}
	h.osIndex("movies", "films", "title", "text")
	h.osPut(ep, "films", "n", `{"title":"new"}`)
	if r := h.osAPI("DELETE", "/2021-01-01/opensearch/domain/movies", nil); r.status != 200 {
		t.Fatalf("delete domain %d %s", r.status, r.raw)
	}
	openSearchReclaimWait(h.db)
	if n := count("aws_opensearch_indexes") + count("aws_opensearch_terms") + count("aws_opensearch_documents") + count("aws_opensearch_reclaim"); n != 0 {
		t.Fatalf("%d rows left after DeleteDomain", n)
	}
}

// words100 returns 100 distinct words for document i.
func words100(i int) string {
	var out []string
	for j := 0; j < 100; j++ {
		out = append(out, fmt.Sprintf("t%dx%d", i, j))
	}
	return strings.Join(out, " ")
}

func TestOpenSearchEndpointRefusesWhatItWouldNotAnswerCorrectly(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	h.osPut(ep, "films", "1", `{"title":"Heat"}`)
	before := osRows(t, h.db)
	type want struct {
		status int
		kind   string
	}
	check := func(name string, r reply, w want) {
		t.Helper()
		if r.status != w.status || osType(r) != w.kind || w.kind != "" && fmt.Sprint(r.body["status"]) != fmt.Sprint(w.status) {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
		if w.kind == "" && r.status != 404 {
			if message, _ := r.body["Message"].(string); message == "" {
				t.Fatalf("%s has no Message: %s", name, r.raw)
			}
		}
	}
	doc := ep + "/films/_doc/"
	for name, source := range map[string]string{
		"not JSON":         `{"title":`,
		"an array":         `["title"]`,
		"empty":            ``,
		"null":             `null`,
		"repeated member":  `{"title":"a","title":"b"}`,
		"trailing content": `{"title":"a"}]`,
		"second object":    `{"title":"a"}{"title":"b"}`,
		"invalid UTF-8":    "{\"title\":\"\xff\"}",
	} {
		check(name, h.osCall("PUT", "us-east-1", doc+"2", source), want{400, "mapper_parsing_exception"})
	}
	for name, source := range map[string]string{
		"a number":              `{"title":1}`,
		"a boolean":             `{"title":true}`,
		"null value":            `{"title":null}`,
		"an object":             `{"title":{"en":"a"}}`,
		"a mixed array":         `{"title":["a",1]}`,
		"a nested array":        `{"genre":[["a"]]}`,
		"a number in a keyword": `{"genre":7}`,
	} {
		check(name, h.osCall("PUT", "us-east-1", doc+"2", source), want{400, "mapper_parsing_exception"})
	}
	unmapped := h.osCall("PUT", "us-east-1", doc+"2", `{"title":"a","year":"1999"}`)
	check("unmapped field", unmapped, want{400, "strict_dynamic_mapping_exception"})
	if !strings.Contains(unmapped.raw, "dynamic introduction of [year] within [_doc] is not allowed") || !strings.Contains(unmapped.raw, `"root_cause":[{"reason"`) {
		t.Fatalf("unmapped %s", unmapped.raw)
	}
	check("oversize", h.osCall("PUT", "us-east-1", doc+"2", `{"title":"`+strings.Repeat("a", openSearchMaxSourceBytes)+`"}`), want{413, ""})
	if r := h.osCall("PUT", "us-east-1", doc+"2", `{"title":"`+strings.Repeat("a", openSearchMaxSourceBytes-12)+`"}`); r.status != 201 {
		t.Fatalf("a body of exactly the limit %d", r.status)
	}
	h.osCall("DELETE", "us-east-1", doc+"2", "")
	check("long id", h.osCall("PUT", "us-east-1", doc+strings.Repeat("i", 513), `{}`), want{400, "action_request_validation_exception"})
	if r := h.osCall("PUT", "us-east-1", doc+strings.Repeat("i", 512), `{}`); r.status != 201 {
		t.Fatalf("a 512 byte id %d %s", r.status, r.raw)
	}
	h.osCall("DELETE", "us-east-1", doc+strings.Repeat("i", 512), "")
	check("control character in id", h.osCall("PUT", "us-east-1", doc+"a%00b", `{}`), want{400, ""})
	check("control character in index", h.osCall("PUT", "us-east-1", ep+"/fi%0Alms/_doc/1", `{}`), want{400, ""})
	check("bad escape", h.osCall("GET", "us-east-1", ep+"/films/_doc/%ff", ""), want{400, ""})
	check("invalid index name", h.osCall("PUT", "us-east-1", ep+"/Films/_doc/1", `{}`), want{400, "invalid_index_name_exception"})
	check("unknown index", h.osCall("PUT", "us-east-1", ep+"/absent/_doc/1", `{}`), want{404, "index_not_found_exception"})
	check("unknown index get", h.osCall("GET", "us-east-1", ep+"/absent/_doc/1", ""), want{404, "index_not_found_exception"})
	check("unknown index delete", h.osCall("DELETE", "us-east-1", ep+"/absent/_doc/1", ""), want{404, "index_not_found_exception"})
	for _, target := range []string{"PUT " + doc + "2?routing=a", "PUT " + doc + "2?refresh=maybe", "PUT " + doc + "2?refresh=true&refresh=true", "PUT " + doc + "2?%zz", "GET " + doc + "1?refresh=true", "GET " + doc + "1?_source=false",
		"DELETE " + doc + "1?version=1", "POST " + ep + "/films/_search?q=heat", "POST " + ep + "/films/_search?size=1"} {
		method, path, _ := strings.Cut(target, " ")
		check(target, h.osCall(method, "us-east-1", path, `{}`), want{400, "illegal_argument_exception"})
	}
	if r := h.osCall("PUT", "us-east-1", doc+"2?routing=a", `{}`); !strings.Contains(r.raw, "request [/films/_doc/2] contains unrecognized parameter: [routing]") {
		t.Fatalf("parameter %s", r.raw)
	}
	for _, body := range []string{
		`{"query":{"match":{"title":"heat"}}}`, `{"query":{"term":{"title":"heat"}}}`, `{"query":{"match_phrase":{"title":"heat"}}}`,
		`{"query":{"bool":{"must":{"match":{"title":"heat"}}}}}`, `{"query":{"bool":{"filter":{"match_all":{}},"must_not":{"match_all":{}}}}}`, `{"query":{"bool":{}}}`, `{"query":{"bool":[]}}`,
		`{"query":{"bool":{"filter":{"range":{"title":{"gte":"a"}}}}}}`, `{"query":{"bool":{"filter":{"match":{"title":"a"},"term":{"title":"a"}}}}}`, `{"query":{"bool":{"filter":"x"}}}`,
		`{"query":{"bool":{"filter":{"match":{"title":1}}}}}`, `{"query":{"bool":{"filter":{"match":{"title":{"query":"a","operator":"and"}}}}}}`, `{"query":{"bool":{"filter":{"term":{"title":{"query":"a"}}}}}}`,
		`{"query":{"bool":{"filter":{"term":{}}}}}`, `{"query":{"bool":{"filter":{"term":"x"}}}}`, `{"query":{"bool":{"filter":{"match_all":{"boost":2}}}}}`, `{"query":{"bool":{"filter":{"match_all":1}}}}`,
		`{"query":{"constant_score":{"filter":{"match_all":{}},"boost":2}}}`, `{"query":{"constant_score":{}}}`, `{"query":{"match_all":{"boost":2}}}`, `{"query":{}}`, `{"query":[]}`,
		`{"query":{"match_all":{}},"sort":["_doc"]}`, `{"aggs":{}}`, `{"_source":false}`, `{"size":-1}`, `{"size":1.5}`, `{"size":"1"}`, `{"from":-1}`, `{"from":1e2}`,
		`{"size":1,"size":2}`, `{"query":{"match_all":{}}}]`, `[]`, `{`,
	} {
		check(body, h.osSearch(ep, "films", body), want{400, "parsing_exception"})
	}
	for _, body := range []string{`{"from":9999,"size":2}`, `{"size":10001}`, `{"from":10001,"size":0}`, `{"from":9223372036854775807,"size":9223372036854775807}`} {
		check(body, h.osSearch(ep, "films", body), want{400, "illegal_argument_exception"})
	}
	check("oversize search", h.osSearch(ep, "films", `{"query":{"bool":{"filter":{"term":{"title":"`+strings.Repeat("a", openSearchMaxSourceBytes)+`"}}}}}`), want{413, ""})
	// Everything else on the endpoint is refused, not answered.
	for _, target := range []string{"POST /_bulk", "POST /films/_doc", "PUT /films", "GET /films", "DELETE /films", "GET /", "GET /_cat/indices", "GET /_search", "POST /films/_update/1", "PUT /films/_create/1",
		"HEAD /films/_doc/1", "PATCH /films/_doc/1", "PUT /films/_search", "DELETE /films/_search", "GET /films/_doc/1/extra", "GET /films/_doc/"} {
		method, path, _ := strings.Cut(target, " ")
		if r := h.osCall(method, "us-east-1", ep+path, `{}`); r.status != 501 || method != "HEAD" && !strings.Contains(r.raw, "is not implemented") {
			t.Fatalf("%s: %d %s", target, r.status, r.raw)
		}
	}
	check("method", h.osCall("OPTIONS", "us-east-1", doc+"1", ""), want{405, ""})
	if after := osRows(t, h.db); after != before {
		t.Fatalf("a refused request changed state:\n%s\n%s", before, after)
	}
}

func TestOpenSearchIndexHoldsAtMost1024Documents(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	h.osIndex("movies", "other")
	for i := 0; i < openSearchMaxDocuments; i++ {
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_opensearch_documents(ix,id,source,version,bytes) SELECT ix, 'd%04d', '{}', 1, 2 FROM aws_opensearch_indexes WHERE name='films'`, i))
	}
	before := osRows(t, h.db)
	r := h.osPut(ep, "films", "one-more", `{}`)
	if r.status != 400 || osType(r) != "illegal_argument_exception" || !strings.Contains(r.raw, "at most 1024 documents") {
		t.Fatalf("over the limit %d %s", r.status, r.raw)
	}
	if after := osRows(t, h.db); after != before {
		t.Fatal("the refused document was stored")
	}
	// Replacing a stored document, and another index, are not over the limit.
	if r := h.osPut(ep, "films", "d0000", `{"title":"x"}`); r.status != 200 {
		t.Fatalf("replace at the limit %d %s", r.status, r.raw)
	}
	if r := h.osPut(ep, "other", "one-more", `{}`); r.status != 201 {
		t.Fatalf("another index %d %s", r.status, r.raw)
	}
	if total, ids := osHits(t, h.osSearch(ep, "films", `{"from":1020}`)); total != "1024" || len(ids) != 4 {
		t.Fatalf("page at the end %s %v", total, ids)
	}
}

func TestOpenSearchEndpointIsBoundToItsDomainCreationAndRegion(t *testing.T) {
	h := newHarness(t, openSearch)
	east := h.osMovies()
	west := h.osDomain("ap-northeast-1", "movies")
	if r := h.osCall("POST", "ap-northeast-1", "/2021-01-01/opensearch/domain/movies/index", `{"IndexName":"films","IndexSchema":{"mappings":{"properties":{"title":{"type":"text"}}}}}`); r.status != 200 {
		t.Fatalf("index in the other Region %s", r.raw)
	}
	h.osPut(east, "films", "e", `{"title":"east"}`)
	if r := h.osCall("PUT", "ap-northeast-1", west+"/films/_doc/w", `{"title":"west"}`); r.status != 201 {
		t.Fatalf("west %d %s", r.status, r.raw)
	}
	// Each Region sees only its own index and documents.
	if _, ids := osHits(t, h.osSearch(east, "films", "")); strings.Join(ids, ",") != "e" {
		t.Fatalf("east %v", ids)
	}
	if _, ids := osHits(t, h.osCall("GET", "ap-northeast-1", west+"/films/_search", "")); strings.Join(ids, ",") != "w" {
		t.Fatalf("west %v", ids)
	}
	if r := h.osCall("GET", "ap-northeast-1", "/2021-01-01/opensearch/domain/movies/index/films", ""); strings.Contains(r.raw, "genre") {
		t.Fatalf("the mapping crossed Regions: %s", r.raw)
	}
	before := osRows(t, h.db)
	// An endpoint is refused when the request is signed for another Region,
	// names another creation or an unknown domain, or is malformed.
	for _, call := range [][2]string{{"ap-northeast-1", east}, {"us-east-1", west}, {"us-east-1", "/_opensearch/us-east-1/movies/99"}, {"us-east-1", "/_opensearch/us-east-1/nothing/1"},
		{"us-east-1", "/_opensearch/us-east-1/movies/0"}, {"us-east-1", "/_opensearch/us-east-1/movies/01"}, {"us-east-1", "/_opensearch/us-east-1/movies/x"}, {"us-east-1", "/_opensearch/us-east-1/Movies/1"}, {"us-east-1", "/_opensearch/us-east-1"}} {
		r := h.osCall("PUT", call[0], call[1]+"/films/_doc/x", `{"title":"x"}`)
		if r.status != 404 || strings.TrimSpace(r.raw) != `{"Message":"The OpenSearch domain endpoint does not exist."}` {
			t.Fatalf("%v: %d %s", call, r.status, r.raw)
		}
	}
	if r := h.osCall("GET", "eu-west-9", east+"/films/_search", ""); r.status != 403 {
		t.Fatalf("an unsupported Region %d", r.status)
	}
	req := httptest.NewRequest("GET", east+"/films/_search", nil)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAREAL/20261106/us-east-1/es/aws4_request, SignedHeaders=host, Signature=0")
	if r := h.do(req); r.status != 403 {
		t.Fatalf("foreign credentials %d", r.status)
	}
	if after := osRows(t, h.db); after != before {
		t.Fatal("a refused endpoint request changed state")
	}
	// Unsigned first-party requests select the service and Region by header.
	req = httptest.NewRequest("GET", east+"/films/_search", nil)
	req.Header.Set("X-Simulator-Service", "es")
	if _, ids := osHits(t, h.do(req)); strings.Join(ids, ",") != "e" {
		t.Fatalf("unsigned %v", ids)
	}

	// The endpoint names the accepting loopback socket, never the Host header,
	// and is not reported for a request that arrived any other way.
	req = httptest.NewRequest("GET", "/2021-01-01/opensearch/domain/movies", nil)
	req.Host = "evil.example"
	req.Header.Set("X-Forwarded-Host", "evil.example")
	sign(req, "es", "us-east-1")
	req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, csLoopback))
	if r := h.do(req); strings.Contains(r.raw, "evil.example") || !strings.Contains(r.raw, `"Endpoint":"http://127.0.0.1:4510`+east+`"`) {
		t.Fatalf("endpoint %s", r.raw)
	}
	for _, addr := range []*net.TCPAddr{nil, {IP: net.ParseIP("192.0.2.1"), Port: 80}, {IP: net.ParseIP("127.0.0.1")}} {
		req := httptest.NewRequest("GET", "/2021-01-01/opensearch/domain/movies", nil)
		sign(req, "es", "us-east-1")
		if addr != nil {
			req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, addr))
		}
		if r := h.do(req); r.status != 200 || strings.Contains(r.raw, "Endpoint\"") || strings.Contains(r.raw, "_opensearch") {
			t.Fatalf("a non-loopback listener %d %s", r.status, r.raw)
		}
	}

	// A deleted domain takes its indexes and documents with it, and a domain
	// created again under the same name starts empty behind a new endpoint.
	deleted := h.osAPI("DELETE", "/2021-01-01/opensearch/domain/movies", nil)
	if deleted.status != 200 || strings.Contains(deleted.raw, "Endpoint\"") {
		t.Fatalf("deleted %d %s", deleted.status, deleted.raw)
	}
	var left int
	openSearchReclaimWait(h.db)
	if err := h.db.QueryRow(`SELECT (SELECT count(*) FROM aws_opensearch_indexes WHERE region='us-east-1') + (SELECT count(*) FROM aws_opensearch_reclaim)
		+ (SELECT count(*) FROM aws_opensearch_documents WHERE ix NOT IN (SELECT ix FROM aws_opensearch_indexes))
		+ (SELECT count(*) FROM aws_opensearch_terms WHERE ix NOT IN (SELECT ix FROM aws_opensearch_indexes))`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d rows outlived the domain (%v)", left, err)
	}
	if _, ids := osHits(t, h.osCall("GET", "ap-northeast-1", west+"/films/_search", "")); strings.Join(ids, ",") != "w" {
		t.Fatal("deleting a domain reached another Region")
	}
	if r := h.osSearch(east, "films", ""); r.status != 404 || r.body["Message"] == nil {
		t.Fatalf("deleted domain %d %s", r.status, r.raw)
	}
	fresh := h.osDomain("us-east-1", "movies")
	if fresh == east {
		t.Fatal("a recreated domain reuses its endpoint")
	}
	if r := h.osPut(east, "films", "x", `{}`); r.status != 404 || r.body["Message"] == nil {
		t.Fatalf("the earlier endpoint %d %s", r.status, r.raw)
	}
	expect(t, h.osAPI("GET", "/2021-01-01/opensearch/domain/movies/index/films", nil), 409, "ResourceNotFoundException")
	h.osIndex("movies", "films", "title", "text")
	if total, _ := osHits(t, h.osSearch(fresh, "films", "")); total != "0" {
		t.Fatal("the recreated domain inherited documents")
	}
}

func TestOpenSearchEndpointAuthorizationIsPerMethodAndPath(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	h.osPut(ep, "films", "1", `{"title":"Heat"}`)
	before := osRows(t, h.db)
	arn := osDomainARN + "movies/"
	for _, call := range [][4]string{
		{"PUT", "/films/_doc/1", "es:ESHttpPut", arn + "films/_doc/1"},
		{"POST", "/films/_doc/1", "es:ESHttpPost", arn + "films/_doc/1"},
		{"GET", "/films/_doc/1", "es:ESHttpGet", arn + "films/_doc/1"},
		{"DELETE", "/films/_doc/1", "es:ESHttpDelete", arn + "films/_doc/1"},
		{"GET", "/films/_search", "es:ESHttpGet", arn + "films/_search"},
		{"POST", "/films/_search", "es:ESHttpPost", arn + "films/_search"},
		{"HEAD", "/films", "es:ESHttpHead", arn + "films"},
		{"PATCH", "/_bulk", "es:ESHttpPatch", arn + "_bulk"},
		{"GET", "/a%2Fb/_doc/%2a", "es:ESHttpGet", arn + "a/b/_doc/*"},
	} {
		for _, key := range []string{call[2], call[2] + " " + call[3]} {
			h.policy.deny[key] = true
			r := h.osCall(call[0], "us-east-1", ep+call[1], `{}`)
			if r.status != 403 || r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || call[0] != "HEAD" && strings.TrimSpace(r.raw) != `{"Message":"IAM evaluation: explicit-deny"}` {
				t.Fatalf("%v with %s: %d %s", call, key, r.status, r.raw)
			}
			delete(h.policy.deny, key)
		}
		if last := h.policy.calls[len(h.policy.calls)-1]; last != "simulator-admin "+call[2]+" "+call[3] {
			t.Fatalf("%v was authorized as %q", call, last)
		}
	}
	if after := osRows(t, h.db); after != before {
		t.Fatal("a denied request changed state")
	}
	// A denial of one method or one path leaves the others usable.
	h.policy.deny["es:ESHttpPut"] = true
	h.policy.deny["es:ESHttpGet "+arn+"films/_doc/1"] = true
	if r := h.osCall("POST", "us-east-1", ep+"/films/_doc/1", `{"title":"Heat 2"}`); r.status != 200 {
		t.Fatalf("POST while PUT is denied %d", r.status)
	}
	if r := h.osCall("GET", "us-east-1", ep+"/films/_search", ""); r.status != 200 {
		t.Fatalf("search while one document is denied %d", r.status)
	}
	// Authorization precedes disclosure: a denied caller cannot tell a stale
	// endpoint, an unknown domain or an unknown index from a real one.
	h.policy.deny["es:ESHttpGet"] = true
	for _, path := range []string{"/_opensearch/us-east-1/movies/99/films/_search", "/_opensearch/us-east-1/nothing/1/films/_search", ep + "/absent/_search", ep + "/films/_search"} {
		if r := h.osCall("GET", "us-east-1", path, ""); r.status != 403 {
			t.Fatalf("%s: %d", path, r.status)
		}
	}
	delete(h.policy.deny, "es:ESHttpGet")
	h.policy.err = fmt.Errorf("policy store down")
	if r := h.osCall("GET", "us-east-1", ep+"/films/_search", ""); r.status != 500 || r.body["Message"] == nil {
		t.Fatalf("authorization failure %d %s", r.status, r.raw)
	}
	h.policy.err = nil
	req := httptest.NewRequest("GET", ep+"/films/_search", nil)
	sign(req, "es", "us-east-1")
	req.Header.Set("X-Simulator-Principal", "participant")
	h.do(req)
	if last := h.policy.calls[len(h.policy.calls)-1]; last != "participant es:ESHttpGet "+arn+"films/_search" {
		t.Fatalf("the selected principal was not authorized: %q", last)
	}
}

// A changed access policy decides the next request to the endpoint, and every
// other option is a stored record with an honest status.
func TestOpenSearchConfigurationIsChangedAndDecidesTheEndpoint(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	h.osPut(ep, "films", "1", `{"title":"Heat"}`)
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if principal == "reader" {
			return "implicitDeny", nil
		}
		return h.policy.authorize(ctx, principal, action, resource)
	}
	endpoint := func(principal, method string, status int, message string) {
		t.Helper()
		req := httptest.NewRequest(method, ep+"/films/_doc/1", strings.NewReader(`{"title":"Heat"}`)) // from 192.0.2.1
		sign(req, "es", "us-east-1")
		req.Header.Set("X-Simulator-Principal", principal)
		if r := h.do(req); r.status != status || !strings.Contains(r.raw, message) {
			t.Fatalf("%s %s: %d %s", principal, method, r.status, r.raw)
		}
	}
	const path = "/2021-01-01/opensearch/domain/movies/config"
	update := func(input map[string]any) reply { t.Helper(); return h.osAPI("POST", path, input) }
	option := func(r reply, name string) (any, map[string]any) {
		t.Helper()
		expect(t, r, 200, "")
		entry, _ := r.body["DomainConfig"].(map[string]any)[name].(map[string]any)
		status, _ := entry["Status"].(map[string]any)
		return entry["Options"], status
	}
	statement := func(effect, principal, action, resource, more string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"` + effect + `","Principal":` + principal + `,"Action":"` + action + `","Resource":"` + resource + `"` + more + `}]}`
	}
	const reader, all = `{"AWS":"arn:aws:iam::000000000000:role/reader"}`, osDomainARN + "movies/*"

	first := h.osAPI("GET", path, nil)
	if version, status := option(first, "EngineVersion"); version != "OpenSearch_2.19" || fmt.Sprint(status["UpdateVersion"]) != "1" || status["State"] != "Active" || status["CreationDate"] == nil {
		t.Fatalf("configuration of a new domain %s", first.raw)
	}
	endpoint("reader", "GET", 403, "IAM evaluation: implicitDeny")
	from := func(block string) string { return `,"Condition":{"IpAddress":{"aws:SourceIp":["` + block + `"]}}` }
	expect(t, update(map[string]any{"AccessPolicies": statement("Allow", reader, "es:ESHttpGet", all, from("198.51.100.0/24"))}), 200, "")
	endpoint("reader", "GET", 403, "implicitDeny")
	allowed := statement("Allow", reader, "es:ESHttpGet", osDomainARN+"movies/films/*", from("192.0.2.0/24"))
	h.now = h.now.Add(time.Hour)
	changed := update(map[string]any{"AccessPolicies": allowed, "ClusterConfig": map[string]any{"InstanceCount": 2}})
	if policy, status := option(changed, "AccessPolicies"); policy != allowed || fmt.Sprint(status["UpdateVersion"]) != "2" || status["UpdateDate"] == status["CreationDate"] {
		t.Fatalf("changed policy %s", changed.raw)
	}
	endpoint("reader", "GET", 200, "Heat")
	endpoint("reader", "PUT", 403, "implicitDeny")

	// The request names changes: the count stays when only the type is sent.
	merged := update(map[string]any{"ClusterConfig": map[string]any{"InstanceType": "r6g.large.search"}, "NodeToNodeEncryptionOptions": map[string]any{"Enabled": true}, "EncryptionAtRestOptions": map[string]any{"Enabled": true}})
	if cluster, _ := option(merged, "ClusterConfig"); fmt.Sprint(cluster) != "map[InstanceCount:2 InstanceType:r6g.large.search]" || !strings.Contains(h.osAPI("GET", "/2021-01-01/opensearch/domain/movies", nil).raw, `"InstanceCount":2`) {
		t.Fatalf("merged %s", merged.raw)
	}
	before := osRows(t, h.db)
	for wanted, input := range map[string]map[string]any{
		"None":          {"DryRun": true, "AccessPolicies": allowed},
		"DynamicUpdate": {"DryRun": true, "AccessPolicies": ""},
		"<nil>":         {"DryRun": true, "ClusterConfig": map[string]any{"InstanceCount": 3}},
	} {
		if r := update(input); r.status != 200 || fmt.Sprint(r.body["DryRunResults"].(map[string]any)["DeploymentType"]) != wanted {
			t.Fatalf("dry run %v: %s", input, r.raw)
		}
	}
	for _, policy := range []string{"{}", statement("Allow", `"*"`, "es:*", all, ""), statement("Allow", `"*"`, "es:*", all, from("0.0.0.0/0")), statement("Allow", reader, "es:*", osDomainARN+"movies", ""),
		statement("Allow", reader, "es:DescribeDomain", all, ""), statement("Deny", `{"AWS":"arn:aws:iam::111111111111:role/reader"}`, "es:*", all, ""), statement("Deny", `"*"`, "es:*", all, `,"Condition":{"StringEquals":{"aws:PrincipalTag/a":"b"}}`)} {
		expect(t, update(map[string]any{"AccessPolicies": policy}), 400, "ValidationException")
		expect(t, h.osAPI("POST", "/2021-01-01/opensearch/domain", map[string]any{"DomainName": "movies", "AccessPolicies": policy}), 400, "ValidationException")
	}
	for _, input := range []map[string]any{{"VPCOptions": map[string]any{}}, {"DryRun": true, "DryRunMode": "Verbose"}, {"AdvancedOptions": map[string]any{"invented": "1"}},
		{"NodeToNodeEncryptionOptions": map[string]any{"Enabled": false}}, {"EncryptionAtRestOptions": map[string]any{"KmsKeyId": "other"}}} {
		expect(t, update(input), 400, "ValidationException")
	}
	h.policy.deny["es:UpdateDomainConfig"] = true
	expect(t, update(map[string]any{"AccessPolicies": ""}), 403, "AccessDeniedException")
	delete(h.policy.deny, "es:UpdateDomainConfig")
	if after := osRows(t, h.db); after != before {
		t.Fatal("a dry run or a refused request changed state")
	}

	expect(t, update(map[string]any{"AccessPolicies": statement("Deny", `"*"`, "es:ESHttpDelete", all, "")}), 200, "")
	endpoint("simulator-admin", "DELETE", 403, "Domain access policy evaluation: explicitDeny")
	endpoint("simulator-admin", "GET", 200, "Heat")
	if policy, status := option(update(map[string]any{"AccessPolicies": ""}), "AccessPolicies"); policy != "" || fmt.Sprint(status["UpdateVersion"]) != "4" {
		t.Fatalf("removed policy %v %v", policy, status)
	}
	endpoint("simulator-admin", "DELETE", 200, "deleted")

	// A domain of an earlier release has no dates, and a policy it stored
	// without reading it decides nothing.
	inject(t, h.db, `UPDATE aws_catalog_resources SET document='{"DomainName":"movies","AccessPolicies":"not a policy"}' WHERE name='movies'`)
	if policy, status := option(h.osAPI("GET", path, nil), "AccessPolicies"); policy != "not a policy" || status["CreationDate"] != nil || status["State"] != "Active" {
		t.Fatalf("earlier release %v %v", policy, status)
	}
	endpoint("simulator-admin", "PUT", 201, "created")
}

// The access policy of the domain cannot override a Deny of the caller's own
// policy, whatever else that policy holds.
func TestOpenSearchAccessPolicyNeverOverridesAnIdentityDeny(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	h.osPut(ep, "films", "1", `{"title":"Heat"}`)
	expect(t, h.osAPI("POST", "/2021-01-01/opensearch/domain/movies/config", map[string]any{"AccessPolicies": `{"Version":"2012-10-17","Statement":[{"Effect":"Allow",` +
		`"Principal":{"AWS":"arn:aws:iam::000000000000:role/reader"},"Action":"es:ESHttpGet","Resource":"` + osDomainARN + `movies/*"}]}`}), 200, "")
	for _, c := range []struct {
		statements string
		status     int
		text       string
	}{
		{ownSession, 200, "Heat"},
		{ownSession + `,{"Effect":"Deny","Action":"es:*","Resource":"*"}`, 403, "IAM evaluation: explicitDeny"},
		{`{"Effect":"Deny","Action":"es:*","Resource":"*","Condition":{"StringEquals":{"aws:userid":"a"}}}`, 403, "IAM evaluation: explicitDeny"},
	} {
		h.engine.cfg.Authorize = identityStatements(t, c.statements)
		req := httptest.NewRequest("GET", ep+"/films/_doc/1", nil)
		sign(req, "es", "us-east-1")
		req.Header.Set("X-Simulator-Principal", "reader")
		if r := h.do(req); r.status != c.status || !strings.Contains(r.raw, c.text) {
			t.Errorf("%s: %d %s", c.statements, r.status, r.raw)
		}
	}
	// A permissions boundary limits what the access policy gives to the role, but
	// not what it gives to everyone.
	named := []latticeStatement{{principals: []string{"*", "arn:aws:iam::000000000000:role/reader"}}, {deny: true, principals: []string{"arn:aws:iam::000000000000:role/reader"}}}
	if counted := beyondBoundary(core.BoundaryDeny, named); len(counted[0].principals) != 1 || counted[0].principals[0] != "*" || len(counted[1].principals) != 1 || len(named[0].principals) != 2 {
		t.Fatal(counted, named)
	}
	h.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return core.BoundaryDeny, nil }
	for principal, status := range map[string]int{`{"AWS":"arn:aws:iam::000000000000:role/reader"}`: 403, `"*","Condition":{"IpAddress":{"aws:SourceIp":"192.0.2.0/24"}}`: 200} {
		inject(t, h.db, fmt.Sprintf(`UPDATE aws_catalog_resources SET document=json_set(document,'$.AccessPolicies','{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":%s,"Action":"es:ESHttpGet","Resource":"%smovies/*"}]}') WHERE name='movies'`, principal, osDomainARN))
		req := httptest.NewRequest("GET", ep+"/films/_doc/1", nil)
		sign(req, "es", "us-east-1")
		req.Header.Set("X-Simulator-Principal", "reader")
		if r := h.do(req); r.status != status {
			t.Errorf("%s: %d %s", principal, r.status, r.raw)
		}
	}
}

func TestOpenSearchDomainsAcceptOnlyListedEngineVersions(t *testing.T) {
	h := newHarness(t, openSearch)
	for _, version := range []string{"OpenSearch_9.9", "OpenSearch_2.4", "OpenSearch_1.4", "Elasticsearch_7.10"} {
		r := h.osAPI("POST", "/2021-01-01/opensearch/domain", map[string]any{"DomainName": "movies", "EngineVersion": version})
		expect(t, r, 400, "ValidationException")
	}
	if r := h.osAPI("POST", "/2021-01-01/opensearch/domain", map[string]any{"DomainName": "movies", "EngineVersion": "Elasticsearch_7.10"}); !strings.Contains(r.raw, "Legacy Elasticsearch") {
		t.Fatalf("legacy engine %s", r.raw)
	}
	if rows := osRows(t, h.db); rows != "" {
		t.Fatalf("a refused domain was stored: %s", rows)
	}
	for i, version := range []string{"OpenSearch_3.9", "OpenSearch_2.19", "OpenSearch_1.0"} {
		r := h.osAPI("POST", "/2021-01-01/opensearch/domain", map[string]any{"DomainName": fmt.Sprint("domain-", i), "EngineVersion": version})
		if r.status != 200 || r.body["DomainStatus"].(map[string]any)["EngineVersion"] != version {
			t.Fatalf("%s: %d %s", version, r.status, r.raw)
		}
	}
	// A domain without EngineVersion reports none and is served.
	r := h.osAPI("POST", "/2021-01-01/opensearch/domain", map[string]any{"DomainName": "plain"})
	status := r.body["DomainStatus"].(map[string]any)
	if _, has := status["EngineVersion"]; has || status["Endpoint"] == nil {
		t.Fatalf("plain %s", r.raw)
	}
	// Every other official operation is not implemented.
	expect(t, h.osAPI("GET", "/2021-01-01/opensearch/domain/plain/progress", nil), 501, "UnknownOperationException")
	expect(t, h.osAPI("GET", "/2021-01-01/tags/?arn="+osDomainARN+"plain", nil), 501, "UnknownOperationException")
	expect(t, h.osAPI("POST", "/2021-01-01/opensearch/domain-info", map[string]any{"DomainNames": []string{"plain"}}), 501, "UnknownOperationException")
}

func TestOpenSearchStateSurvivesRestartAndRowsOfThePreviousReleaseLoad(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	h.osPut(ep, "films", "1", `{"title":"Heat","genre":"Crime"}`)
	osRestart(t, h)
	if _, ids := osHits(t, h.osSearch(ep, "films", `{"query":{"bool":{"filter":{"term":{"genre":"Crime"}}}}}`)); strings.Join(ids, ",") != "1" {
		t.Fatalf("after restart %v", ids)
	}
	if r := h.osAPI("GET", "/2021-01-01/opensearch/domain/movies/index/films", nil); !strings.Contains(r.raw, `"genre":{"type":"keyword"}`) {
		t.Fatalf("mapping after restart %s", r.raw)
	}
	if r := h.osAPI("GET", "/2021-01-01/opensearch/domain/movies", nil); !strings.Contains(r.raw, `"Endpoint":"http://127.0.0.1:4510`+ep+`"`) {
		t.Fatalf("endpoint after restart %s", r.raw)
	}

	// A database written by the release before this one has domain rows and
	// none of the index tables. That release accepted every version the model
	// pattern allows, so one of its rows names a version that is now refused.
	for _, statement := range []string{"DROP TRIGGER aws_opensearch_domain_removed", "DROP TRIGGER aws_opensearch_index_removed", "DROP TABLE aws_opensearch_reclaim", "DROP TABLE aws_opensearch_terms", "DROP TABLE aws_opensearch_documents", "DROP TABLE aws_opensearch_indexes"} {
		if _, err := h.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('opensearch','us-east-1','domain','','old','old','arn:aws:es:us-east-1:000000000000:domain/old',
		'{"ARN":"arn:aws:es:us-east-1:000000000000:domain/old","Created":true,"Deleted":false,"DomainId":"000000000000/old","DomainName":"old","DomainProcessingStatus":"Active","EngineType":"OpenSearch","EngineVersion":"OpenSearch_9.9","Processing":false,"UpgradeProcessing":false,"ClusterConfig":{"InstanceCount":1}}','{"team":"a"}',900,1)`)
	osRestart(t, h)
	legacy := h.osAPI("GET", "/2021-01-01/opensearch/domain/movies", nil)
	if legacy.status != 200 || !strings.Contains(legacy.raw, `"Endpoint":"http://127.0.0.1:4510`+ep+`"`) {
		t.Fatalf("legacy domain %d %s", legacy.status, legacy.raw)
	}
	expect(t, h.osAPI("GET", "/2021-01-01/opensearch/domain/movies/index/films", nil), 409, "ResourceNotFoundException")
	h.osIndex("movies", "films", "title", "text")
	if r := h.osPut(ep, "films", "1", `{"title":"Heat"}`); r.status != 201 {
		t.Fatalf("legacy domain document %d %s", r.status, r.raw)
	}
	// The row with the refused version is reported as stored, gets no
	// endpoint or index, and can still be deleted.
	old := h.osAPI("GET", "/2021-01-01/opensearch/domain/old", nil)
	if old.status != 200 || !strings.Contains(old.raw, `"EngineVersion":"OpenSearch_9.9"`) || strings.Contains(old.raw, "Endpoint\"") {
		t.Fatalf("old row %d %s", old.status, old.raw)
	}
	refused := h.osAPI("POST", "/2021-01-01/opensearch/domain/old/index", map[string]any{"IndexName": "films", "IndexSchema": osSchema()})
	expect(t, refused, 400, "ValidationException")
	if !strings.Contains(refused.raw, "engine version the simulator does not serve") {
		t.Fatalf("old row index %s", refused.raw)
	}
	if r := h.osCall("GET", "us-east-1", "/_opensearch/us-east-1/old/900/films/_search", ""); r.status != 404 || r.body["Message"] == nil {
		t.Fatalf("old row endpoint %d %s", r.status, r.raw)
	}
	if r := h.osAPI("DELETE", "/2021-01-01/opensearch/domain/old", nil); r.status != 200 {
		t.Fatalf("delete old row %d %s", r.status, r.raw)
	}
}

func TestOpenSearchDamagedStoredRowsFailWithoutBeingChanged(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	h.osPut(ep, "films", "1", `{"title":"Heat"}`)
	for name, statement := range map[string]string{
		"mapping text":   `UPDATE aws_opensearch_indexes SET mappings='{'`,
		"mapping null":   `UPDATE aws_opensearch_indexes SET mappings='{"strict":true}'`,
		"mapping type":   `UPDATE aws_opensearch_indexes SET mappings='{"fields":{"title":"integer"}}'`,
		"mapping field":  `UPDATE aws_opensearch_indexes SET mappings='{"fields":{"a.b":"text"}}'`,
		"document":       `UPDATE aws_opensearch_documents SET source='{'`,
		"document array": `UPDATE aws_opensearch_documents SET source='[]'`,
	} {
		t.Run(name, func(t *testing.T) {
			var mappings, source string
			if err := h.db.QueryRow(`SELECT mappings, (SELECT source FROM aws_opensearch_documents) FROM aws_opensearch_indexes`).Scan(&mappings, &source); err != nil {
				t.Fatal(err)
			}
			inject(t, h.db, statement)
			before := osRows(t, h.db)
			replies := []reply{h.osSearch(ep, "films", "")}
			if strings.HasPrefix(name, "mapping") {
				replies = append(replies, h.osAPI("GET", "/2021-01-01/opensearch/domain/movies/index/films", nil), h.osPut(ep, "films", "2", `{}`), h.osCall("GET", "us-east-1", ep+"/films/_doc/1", ""),
					h.osAPI("PUT", "/2021-01-01/opensearch/domain/movies/index/films", map[string]any{"IndexSchema": osSchema()}))
			} else if name == "document" {
				replies = append(replies, h.osCall("GET", "us-east-1", ep+"/films/_doc/1", ""))
			}
			for i, r := range replies {
				if r.status != 500 {
					t.Fatalf("request %d: %d %s", i, r.status, r.raw)
				}
			}
			if after := osRows(t, h.db); after != before {
				t.Fatal("a damaged row was changed")
			}
			inject(t, h.db, `UPDATE aws_opensearch_indexes SET mappings='`+mappings+`'`)
			inject(t, h.db, `UPDATE aws_opensearch_documents SET source='`+source+`'`)
		})
	}
	inject(t, h.db, `UPDATE aws_catalog_resources SET document='{' WHERE name='movies'`)
	if r := h.osSearch(ep, "films", ""); r.status != 500 {
		t.Fatalf("damaged domain row %d %s", r.status, r.raw)
	}
	if r := h.osAPI("GET", "/2021-01-01/opensearch/domain/movies/index/films", nil); r.status != 500 {
		t.Fatalf("damaged domain row %d %s", r.status, r.raw)
	}
}

func TestOpenSearchConcurrentRequestsNeverFail(t *testing.T) {
	h := newHarness(t, openSearch)
	ep := h.osMovies()
	var wg sync.WaitGroup
	failures := make(chan string, 64)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var r reply
			ok := map[int]bool{200: true}
			switch i % 6 {
			case 0:
				r = h.osAPI("PUT", "/2021-01-01/opensearch/domain/movies/index/films", map[string]any{"IndexSchema": osSchema(fmt.Sprint("f", i%12), "keyword")})
			case 1:
				r = h.osPut(ep, "films", "shared", `{"title":"alpha"}`)
				ok[201] = true
			case 2:
				r = h.osPut(ep, "films", fmt.Sprint("d", i), `{"title":"alpha"}`)
				ok = map[int]bool{201: true}
			case 3:
				r = h.osSearch(ep, "films", `{"query":{"bool":{"filter":{"match":{"title":"alpha"}}}}}`)
			case 4:
				r = h.osCall("DELETE", "us-east-1", ep+"/films/_doc/shared", "")
				ok[404] = true
			default:
				r = h.osAPI("GET", "/2021-01-01/opensearch/domain/movies/index/films", nil)
			}
			if !ok[r.status] {
				failures <- fmt.Sprint(i, " ", r.status, " ", r.raw)
			}
		}(i)
	}
	wg.Wait()
	close(failures)
	for raw := range failures {
		t.Fatalf("concurrent request failed: %s", raw)
	}
	// Every concurrent mapping update was kept.
	if r := h.osAPI("GET", "/2021-01-01/opensearch/domain/movies/index/films", nil); !strings.Contains(r.raw, `"f0"`) || !strings.Contains(r.raw, `"f6"`) || !strings.Contains(r.raw, `"title"`) {
		t.Fatalf("mapping after concurrent updates %s", r.raw)
	}
}

func TestOpenSearchStorageFaultsLeaveNoPartialWrite(t *testing.T) {
	status := func(r reply, want ...int) error {
		for _, code := range want {
			if r.status == code {
				return nil
			}
		}
		return fmt.Errorf("status %d %s", r.status, r.raw)
	}
	for name, operate := range map[string]func(*harness, string) error{
		"CreateIndex": func(h *harness, _ string) error {
			return status(h.osAPI("POST", "/2021-01-01/opensearch/domain/movies/index", map[string]any{"IndexName": "more", "IndexSchema": osSchema("a", "text")}), 200)
		},
		"UpdateIndex": func(h *harness, _ string) error {
			return status(h.osAPI("PUT", "/2021-01-01/opensearch/domain/movies/index/films", map[string]any{"IndexSchema": osSchema("a", "text")}), 200)
		},
		"DeleteIndex": func(h *harness, _ string) error {
			return status(h.osAPI("DELETE", "/2021-01-01/opensearch/domain/movies/index/films", nil), 200)
		},
		"index a document": func(h *harness, ep string) error {
			return status(h.osPut(ep, "films", "2", `{"title":"b"}`), 201, 200)
		},
		"replace a document": func(h *harness, ep string) error {
			return status(h.osPut(ep, "films", "1", `{"title":"b"}`), 200)
		},
		"delete a document": func(h *harness, ep string) error {
			return status(h.osCall("DELETE", "us-east-1", ep+"/films/_doc/1", ""), 200)
		},
		"DeleteDomain": func(h *harness, _ string) error {
			return status(h.osAPI("DELETE", "/2021-01-01/opensearch/domain/movies", nil), 200)
		},
	} {
		t.Run(name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := osHarnessOn(t, db)
				ep := h.osMovies()
				h.osPut(ep, "films", "1", `{"title":"a"}`)
				return func(context.Context) error { return operate(h, ep) }
			}
			sweepFaultsMode(t, faultAtomic, setup)
			if name != "DeleteIndex" && name != "delete a document" && name != "DeleteDomain" && name != "CreateIndex" {
				sweepFaultsMode(t, faultRecover, setup)
			}
		})
	}
	for name, operate := range map[string]func(*harness, string) reply{
		"search":         func(h *harness, ep string) reply { return h.osSearch(ep, "films", "") },
		"get a document": func(h *harness, ep string) reply { return h.osCall("GET", "us-east-1", ep+"/films/_doc/1", "") },
		"GetIndex": func(h *harness, _ string) reply {
			return h.osAPI("GET", "/2021-01-01/opensearch/domain/movies/index/films", nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := osHarnessOn(t, db)
				ep := h.osMovies()
				h.osPut(ep, "films", "1", `{"title":"a"}`)
				return func(context.Context) error { return status(operate(h, ep), 200) }
			})
		})
	}
}
