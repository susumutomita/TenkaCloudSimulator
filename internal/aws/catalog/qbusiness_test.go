package catalog

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// qbHarness opens the Amazon Q Business catalog on a store file that a test
// can reopen to simulate a restart.
func qbHarness(t *testing.T) (*harness, func() *harness) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	open := func(clock time.Time, p *policy) *harness {
		store, err := core.New(path)
		if err != nil {
			t.Fatal(err)
		}
		if err = store.Close(); err != nil {
			t.Fatal(err)
		}
		faults := openFaultDB(t, path)
		p.faults = faults.faults
		h := &harness{t: t, db: faults.DB, faults: faults, busy: new(sync.RWMutex), policy: p, now: clock}
		engine, err := New(faults.DB, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: p.authorize, Now: func() time.Time { return h.now }}, []*Service{qBusiness})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
		return h
	}
	h := open(time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC), &policy{deny: map[string]bool{}})
	restart := func() *harness {
		_ = h.db.Close()
		return open(h.now, h.policy)
	}
	return h, restart
}

func (h *harness) qbIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "qbusiness", region)
	return h.do(req)
}

func (h *harness) qb(method, path string, input any) reply {
	h.t.Helper()
	return h.qbIn("us-east-1", method, path, input)
}

type qbScene struct{ app, index, retriever string }

func (s qbScene) docs() string {
	return "/applications/" + s.app + "/indices/" + s.index + "/documents"
}
func (s qbScene) list() string { return "/applications/" + s.app + "/index/" + s.index + "/documents" }
func (s qbScene) search() string {
	return "/applications/" + s.app + "/relevant-content"
}

func (h *harness) qbSceneIn(region string) qbScene {
	h.t.Helper()
	app := h.qbIn(region, "POST", "/applications", map[string]any{"displayName": "app", "identityType": "ANONYMOUS"})
	expect(h.t, app, 200, "")
	appID := str(app.body["applicationId"])
	index := h.qbIn(region, "POST", "/applications/"+appID+"/indices", map[string]any{"displayName": "idx"})
	expect(h.t, index, 200, "")
	indexID := str(index.body["indexId"])
	retriever := h.qbIn(region, "POST", "/applications/"+appID+"/retrievers", map[string]any{"type": "NATIVE_INDEX", "displayName": "r", "configuration": map[string]any{"nativeIndexConfiguration": map[string]any{"indexId": indexID}}})
	expect(h.t, retriever, 200, "")
	return qbScene{appID, indexID, str(retriever.body["retrieverId"])}
}

func qbBlob(text string) map[string]any {
	return map[string]any{"blob": base64.StdEncoding.EncodeToString([]byte(text))}
}

func qbDoc(id, title, text string, attributes ...any) map[string]any {
	doc := map[string]any{"id": id, "contentType": "PLAIN_TEXT", "content": qbBlob(text)}
	if title != "" {
		doc["title"] = title
	}
	if len(attributes) > 0 {
		doc["attributes"] = attributes
	}
	return doc
}

func qbAttr(name string, value map[string]any) map[string]any {
	return map[string]any{"name": name, "value": value}
}

func (h *harness) qbPut(s qbScene, docs ...any) reply {
	h.t.Helper()
	return h.qb("POST", s.docs(), map[string]any{"documents": docs})
}

func (h *harness) qbSearch(s qbScene, query string, extra map[string]any) reply {
	h.t.Helper()
	input := map[string]any{"queryText": query, "contentSource": map[string]any{"retriever": map[string]any{"retrieverId": s.retriever}}}
	for k, v := range extra {
		input[k] = v
	}
	return h.qb("POST", s.search(), input)
}

func qbIDs(t *testing.T, r reply) []string {
	t.Helper()
	out := []string{}
	for _, item := range items(t, r, "relevantContent") {
		out = append(out, str(item.(map[string]any)["documentId"]))
	}
	return out
}

// qbRows renders every Amazon Q Business catalog row and its generation.
func (h *harness) qbRows() string {
	h.t.Helper()
	rows, err := h.db.Query("SELECT arn, generation, document FROM aws_catalog_resources WHERE service='qbusiness' ORDER BY arn")
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var arn, document string
		var generation int64
		if err := rows.Scan(&arn, &generation, &document); err != nil {
			h.t.Fatal(err)
		}
		fmt.Fprintln(&out, arn, generation, document)
	}
	return out.String() + h.qbDocRows()
}

func (h *harness) qbDocRows() string {
	h.t.Helper()
	rows, err := h.db.Query("SELECT index_arn,document_id,seq,COALESCE(title,''),content_type,body,bytes,attributes,status,created_ms,updated_ms FROM aws_qbusiness_documents ORDER BY index_arn,document_id")
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		values := make([]any, 11)
		pointers := make([]any, 11)
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			h.t.Fatal(err)
		}
		fmt.Fprintln(&out, values...)
	}
	return out.String()
}

func TestQBusinessIngestsTextAndRetrievesSourceBackedPassages(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	put := h.qbPut(s,
		qbDoc("handbook", "Travel handbook", "Employees book flights through the travel portal.\n\nHotel stays are limited to three nights without approval.",
			qbAttr("_source_uri", map[string]any{"stringValue": "https://intranet.example.com/travel"}),
			qbAttr("department", map[string]any{"stringValue": "finance"})),
		qbDoc("menu", "", "The cafeteria serves soup on Fridays."),
		map[string]any{"id": "rates.csv", "contentType": "CSV", "content": qbBlob("city,rate\nTokyo,200 hotel\n")},
	)
	expect(t, put, 200, "")
	if failed, ok := put.body["failedDocuments"].([]any); !ok || len(failed) != 0 {
		t.Fatalf("put %s", put.raw)
	}

	found := h.qbSearch(s, "Hotel approval", nil)
	expect(t, found, 200, "")
	content := items(t, found, "relevantContent")
	if len(content) != 2 || found.body["nextToken"] != nil {
		t.Fatalf("search %s", found.raw)
	}
	first := content[0].(map[string]any)
	want := map[string]any{
		"content": "Hotel stays are limited to three nights without approval.", "documentId": "handbook", "documentTitle": "Travel handbook",
		"documentUri":     "https://intranet.example.com/travel",
		"scoreAttributes": map[string]any{"scoreConfidence": "NOT_AVAILABLE"},
		"documentAttributes": []any{
			map[string]any{"name": "_source_uri", "value": map[string]any{"stringValue": "https://intranet.example.com/travel"}},
			map[string]any{"name": "department", "value": map[string]any{"stringValue": "finance"}},
		},
	}
	if !reflect.DeepEqual(first, want) {
		t.Fatalf("first passage %#v", first)
	}
	second := content[1].(map[string]any)
	if second["documentId"] != "rates.csv" || second["content"] != "city,rate\nTokyo,200 hotel" && second["content"] != "city,rate Tokyo,200 hotel" {
		t.Fatalf("second passage %#v", second)
	}
	for _, key := range []string{"documentTitle", "documentUri", "documentAttributes"} {
		if _, ok := second[key]; ok {
			t.Fatalf("absent member %s returned: %#v", key, second)
		}
	}
	if none := h.qbSearch(s, "submarine", nil); len(items(t, none, "relevantContent")) != 0 || none.status != 200 {
		t.Fatalf("no match %s", none.raw)
	}

	listed := h.qb("GET", s.list(), nil)
	expect(t, listed, 200, "")
	details := items(t, listed, "documentDetailList")
	if len(details) != 3 || listed.body["nextToken"] != nil {
		t.Fatalf("list %s", listed.raw)
	}
	detail := details[0].(map[string]any)
	if detail["documentId"] != "handbook" || detail["status"] != "INDEXED" || detail["createdAt"] != json.Number("1793966400.123") || detail["updatedAt"] != json.Number("1793966400.123") {
		t.Fatalf("detail %s", listed.raw)
	}

	index := h.qb("GET", "/applications/"+s.app+"/indices/"+s.index, nil)
	expect(t, index, 200, "")
	stats := index.body["indexStatistics"].(map[string]any)["textDocumentStatistics"].(map[string]any)
	wantBytes := len("Employees book flights through the travel portal.\n\nHotel stays are limited to three nights without approval.") + len("The cafeteria serves soup on Fridays.") + len("city,rate\nTokyo,200 hotel\n")
	if stats["indexedTextDocumentCount"] != json.Number("3") || stats["indexedTextBytes"] != json.Number(fmt.Sprint(wantBytes)) || index.body["status"] != "ACTIVE" {
		t.Fatalf("index %s", index.raw)
	}
	if app := h.qb("GET", "/applications/"+s.app, nil); app.body["status"] != "ACTIVE" {
		t.Fatalf("application %s", app.raw)
	}
}

func TestQBusinessReservedAttributesWithTheirDocumentedTypesAreStored(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	expect(t, h.qbPut(s, qbDoc("typed", "", "typed reserved attributes",
		qbAttr("_created_at", map[string]any{"dateValue": "2026-01-02T03:04:05Z"}),
		qbAttr("_last_updated_at", map[string]any{"dateValue": "2026-01-03T03:04:05Z"}),
		qbAttr("_authors", map[string]any{"stringListValue": []any{"travel desk"}}),
		qbAttr("_view_count", map[string]any{"longValue": 3}),
		qbAttr("_category", map[string]any{"stringValue": "policy"}),
		qbAttr("_language_code", map[string]any{"stringValue": "en"}))), 200, "")
}

func TestQBusinessReplacingADocumentKeepsItsCreationAndChangesWhatIsFound(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	expect(t, h.qbPut(s, qbDoc("a", "A", "alpha text"), qbDoc("b", "", "beta text")), 200, "")
	h.now = h.now.Add(90*time.Second + 7*time.Millisecond)
	expect(t, h.qbPut(s, qbDoc("a", "", "gamma text")), 200, "")
	if ids := qbIDs(t, h.qbSearch(s, "alpha", nil)); len(ids) != 0 {
		t.Fatalf("old text still found: %v", ids)
	}
	found := h.qbSearch(s, "gamma", nil)
	if ids := qbIDs(t, found); !reflect.DeepEqual(ids, []string{"a"}) {
		t.Fatalf("new text %v", ids)
	}
	if _, ok := items(t, found, "relevantContent")[0].(map[string]any)["documentTitle"]; ok {
		t.Fatalf("a replacement without title kept the old title: %s", found.raw)
	}
	details := items(t, h.qb("GET", s.list(), nil), "documentDetailList")
	a, b := details[0].(map[string]any), details[1].(map[string]any)
	if a["documentId"] != "a" || a["status"] != "UPDATED" || a["createdAt"] != json.Number("1793966400.123") || a["updatedAt"] != json.Number("1793966490.13") || b["status"] != "INDEXED" {
		t.Fatalf("details %v", details)
	}
}

func TestQBusinessBatchDeleteDocumentRemovesAndReportsMissingDocuments(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	expect(t, h.qbPut(s, qbDoc("a", "", "alpha"), qbDoc("b", "", "alpha beta")), 200, "")
	deleted := h.qb("POST", s.docs()+"/delete", map[string]any{"documents": []any{map[string]any{"documentId": "a"}, map[string]any{"documentId": "zzz"}}})
	expect(t, deleted, 200, "")
	want := []any{map[string]any{"id": "zzz", "error": map[string]any{"errorCode": "ResourceNotFound", "errorMessage": "The document is not in the index."}}}
	if !reflect.DeepEqual(deleted.body["failedDocuments"], want) {
		t.Fatalf("delete %s", deleted.raw)
	}
	if ids := qbIDs(t, h.qbSearch(s, "alpha", nil)); !reflect.DeepEqual(ids, []string{"b"}) {
		t.Fatalf("after delete %v", ids)
	}
	expect(t, h.qb("POST", s.docs()+"/delete", map[string]any{"documents": []any{map[string]any{"documentId": "b"}}, "dataSourceSyncId": strings.Repeat("d", 36)}), 400, "ValidationException")
	if ids := qbIDs(t, h.qbSearch(s, "alpha", nil)); len(ids) != 1 {
		t.Fatalf("refused delete removed a document: %v", ids)
	}
}

func TestQBusinessRefusedBatchPutDocumentChangesNothing(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	expect(t, h.qbPut(s, qbDoc("kept", "Kept", "original words")), 200, "")
	before := h.qbDocRows()
	good := qbDoc("new", "", "fresh words")
	with := func(doc map[string]any, key string, value any) map[string]any {
		out := map[string]any{}
		for k, v := range doc {
			out[k] = v
		}
		out[key] = value
		return out
	}
	cases := map[string]map[string]any{
		"s3 content":        {"documents": []any{good, with(qbDoc("kept", "", "x"), "content", map[string]any{"s3": map[string]any{"bucket": "bucket-a", "key": "k"}})}},
		"unreadable object": {"documents": []any{good, with(qbDoc("kept", "", "x"), "content", map[string]any{"s3": map[string]any{"bucket": "bucket-a", "key": "k"}})}, "roleArn": "arn:aws:iam::000000000000:role/q"},
		"sync id":           {"documents": []any{good}, "dataSourceSyncId": strings.Repeat("s", 36)},
		"acl":               {"documents": []any{good, with(good, "accessConfiguration", map[string]any{"accessControls": []any{}})}},
		"enrichment":        {"documents": []any{with(good, "documentEnrichmentConfiguration", map[string]any{})}},
		"media":             {"documents": []any{with(good, "mediaExtractionConfiguration", map[string]any{})}},
		"pdf":               {"documents": []any{good, with(qbDoc("kept", "", "x"), "contentType", "PDF")}},
		"html":              {"documents": []any{with(good, "contentType", "HTML")}},
		"no type":           {"documents": []any{map[string]any{"id": "new", "content": qbBlob("x")}}},
		"no content":        {"documents": []any{map[string]any{"id": "new", "contentType": "PLAIN_TEXT"}}},
		"nul body":          {"documents": []any{good, qbDoc("kept", "", "bad\x00text")}},
		"delete char":       {"documents": []any{qbDoc("kept", "", "bad\x7ftext")}},
		"invalid utf8":      {"documents": []any{with(good, "content", map[string]any{"blob": base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe})})}},
		"nul title":         {"documents": []any{qbDoc("kept", "a\x00b", "x")}},
		"nul attribute":     {"documents": []any{qbDoc("kept", "", "x", qbAttr("k", map[string]any{"stringValue": "a\x00"}))}},
		"nul list item":     {"documents": []any{qbDoc("kept", "", "x", qbAttr("k", map[string]any{"stringListValue": []any{"ok", "a\x01"}}))}},
		"duplicate ids":     {"documents": []any{good, qbDoc("new", "", "again")}},
		"duplicate names":   {"documents": []any{qbDoc("kept", "", "x", qbAttr("k", map[string]any{"longValue": 1}), qbAttr("k", map[string]any{"longValue": 2}))}},
		"uri not url":       {"documents": []any{qbDoc("kept", "", "x", qbAttr("_source_uri", map[string]any{"stringValue": "intranet/travel"}))}},
		"uri with space":    {"documents": []any{qbDoc("kept", "", "x", qbAttr("_source_uri", map[string]any{"stringValue": "https://a b"}))}},
		"uri as list":       {"documents": []any{qbDoc("kept", "", "x", qbAttr("_source_uri", map[string]any{"stringListValue": []any{"https://a"}}))}},
		"created as text":   {"documents": []any{qbDoc("kept", "", "x", qbAttr("_created_at", map[string]any{"stringValue": "not a date"}))}},
		"updated as long":   {"documents": []any{qbDoc("kept", "", "x", qbAttr("_last_updated_at", map[string]any{"longValue": 1}))}},
		"views as text":     {"documents": []any{qbDoc("kept", "", "x", qbAttr("_view_count", map[string]any{"stringValue": "3"}))}},
		"authors as text":   {"documents": []any{qbDoc("kept", "", "x", qbAttr("_authors", map[string]any{"stringValue": "ann"}))}},
		"category as list":  {"documents": []any{qbDoc("kept", "", "x", qbAttr("_category", map[string]any{"stringListValue": []any{"a"}}))}},
		"language as date":  {"documents": []any{qbDoc("kept", "", "x", qbAttr("_language_code", map[string]any{"dateValue": "2026-01-01T00:00:00Z"}))}},
		"two values":        {"documents": []any{qbDoc("kept", "", "x", qbAttr("k", map[string]any{"longValue": 1, "stringValue": "a"}))}},
		"year zero in UTC":  {"documents": []any{qbDoc("kept", "", "x", qbAttr("k", map[string]any{"dateValue": "0001-01-01T00:30:00+01:00"}))}},
		"bad attribute key": {"documents": []any{qbDoc("kept", "", "x", qbAttr("has space", map[string]any{"longValue": 1}))}},
		"control id":        {"documents": []any{qbDoc("a\x00b", "", "x")}},
		"eleven documents":  {"documents": []any{good, good, good, good, good, good, good, good, good, good, good}},
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			got := h.qb("POST", s.docs(), input)
			expect(t, got, 400, "ValidationException")
			if got.body["reason"] == nil || got.body["message"] == nil {
				t.Fatalf("modeled members missing: %s", got.raw)
			}
			if after := h.qbDocRows(); after != before {
				t.Fatalf("refused batch changed documents:\n%s\n%s", before, after)
			}
		})
	}
	// The byte-order mark is not text: it is dropped, and the rest is indexed.
	expect(t, h.qbPut(s, map[string]any{"id": "bom", "contentType": "MD", "content": qbBlob("\ufeff# Heading words")}), 200, "")
	if found := items(t, h.qbSearch(s, "heading", nil), "relevantContent"); len(found) != 1 || found[0].(map[string]any)["content"] != "# Heading words" {
		t.Fatalf("bom %v", found)
	}
	// Tabs, line feeds and carriage returns are text.
	expect(t, h.qbPut(s, qbDoc("tabs", "T\tx", "a\tb\r\nc", qbAttr("k", map[string]any{"stringValue": "v\n"}))), 200, "")
}

func TestQBusinessDocumentLimitCountsLiveDocumentsInTheIndex(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	for batch := 0; batch < qbMaxDocuments/10; batch++ {
		docs := []any{}
		for i := 0; i < 10; i++ {
			docs = append(docs, qbDoc(fmt.Sprintf("d%04d", batch*10+i), "", "w"))
		}
		expect(t, h.qbPut(s, docs...), 200, "")
	}
	refused := h.qbPut(s, qbDoc("d0000", "", "replace"), qbDoc("over", "", "w"))
	expect(t, refused, 402, "ServiceQuotaExceededException")
	if refused.body["resourceId"] != s.index || refused.body["resourceType"] != "index" {
		t.Fatalf("quota members %s", refused.raw)
	}
	if ids := qbIDs(t, h.qbSearch(s, "replace", nil)); len(ids) != 0 {
		t.Fatalf("refused batch replaced a document: %v", ids)
	}
	// Replacing a document does not add one.
	expect(t, h.qbPut(s, qbDoc("d0000", "", "replace")), 200, "")
	expect(t, h.qb("POST", s.docs()+"/delete", map[string]any{"documents": []any{map[string]any{"documentId": "d0001"}}}), 200, "")
	expect(t, h.qbPut(s, qbDoc("over", "", "w")), 200, "")
	// Another index has its own count.
	other := h.qb("POST", "/applications/"+s.app+"/indices", map[string]any{"displayName": "idx2"})
	expect(t, other, 200, "")
	expect(t, h.qbPut(qbScene{s.app, str(other.body["indexId"]), ""}, qbDoc("x", "", "w")), 200, "")
}

func TestQBusinessUnknownResourcesAreNotFoundWithModeledMembers(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	otherApp := h.qbSceneIn("us-east-1")
	missing := strings.Repeat("a", 36)
	cases := []struct {
		name, kind, id string
		got            reply
	}{
		{"put unknown index", "index", missing, h.qbPut(qbScene{s.app, missing, ""}, qbDoc("a", "", "x"))},
		{"put index of another application", "index", otherApp.index, h.qbPut(qbScene{s.app, otherApp.index, ""}, qbDoc("a", "", "x"))},
		{"put unknown application", "index", s.index, h.qbPut(qbScene{missing, s.index, ""}, qbDoc("a", "", "x"))},
		{"delete unknown index", "index", missing, h.qb("POST", qbScene{s.app, missing, ""}.docs()+"/delete", map[string]any{"documents": []any{}})},
		{"list unknown index", "index", missing, h.qb("GET", qbScene{s.app, missing, ""}.list(), nil)},
		{"search unknown retriever", "retriever", missing, h.qbSearch(qbScene{s.app, s.index, missing}, "x", nil)},
		{"search retriever of another application", "retriever", otherApp.retriever, h.qbSearch(qbScene{s.app, s.index, otherApp.retriever}, "x", nil)},
		{"get unknown index", "", "", h.qb("GET", "/applications/"+s.app+"/indices/"+missing, nil)},
	}
	for _, c := range cases {
		expect(t, c.got, 404, "ResourceNotFoundException")
		if c.kind != "" && (c.got.body["resourceId"] != c.id || c.got.body["resourceType"] != c.kind) {
			t.Fatalf("%s: members %s", c.name, c.got.raw)
		}
	}
	// A retriever whose index was deleted names an index that is not found.
	expect(t, h.qb("DELETE", "/applications/"+s.app+"/indices/"+s.index, nil), 200, "")
	gone := h.qbSearch(s, "x", nil)
	expect(t, gone, 404, "ResourceNotFoundException")
	if gone.body["resourceId"] != s.index || gone.body["resourceType"] != "index" {
		t.Fatalf("deleted index %s", gone.raw)
	}
	kendra := h.qb("POST", "/applications/"+s.app+"/retrievers", map[string]any{"type": "KENDRA_INDEX", "displayName": "k", "configuration": map[string]any{"kendraIndexConfiguration": map[string]any{"indexId": missing}}})
	expect(t, kendra, 200, "")
	expect(t, h.qbSearch(qbScene{s.app, "", str(kendra.body["retrieverId"])}, "x", nil), 400, "ValidationException")
}

func TestQBusinessDeletingAnIndexOrApplicationDeletesItsDocuments(t *testing.T) {
	h, _ := qbHarness(t)
	a, b := h.qbSceneIn("us-east-1"), h.qbSceneIn("us-east-1")
	expect(t, h.qbPut(a, qbDoc("a", "", "x")), 200, "")
	expect(t, h.qbPut(b, qbDoc("b", "", "x")), 200, "")
	count := func() (n int) {
		if err := h.db.QueryRow("SELECT COUNT(*) FROM aws_qbusiness_documents").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	expect(t, h.qb("DELETE", "/applications/"+a.app+"/indices/"+a.index, nil), 200, "")
	if count() != 1 {
		t.Fatal("index delete left documents")
	}
	expect(t, h.qb("DELETE", "/applications/"+b.app, nil), 200, "")
	if count() != 0 {
		t.Fatal("application delete left documents")
	}
}

func TestQBusinessListDocumentsPagesWithTokensBoundToTheIndex(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	for _, id := range []string{"e", "d", "c", "b", "a"} {
		expect(t, h.qbPut(s, qbDoc(id, "", "x")), 200, "")
	}
	seen := []string{}
	token := ""
	for pages := 0; ; pages++ {
		path := s.list() + "?maxResults=2"
		if token != "" {
			path += "&nextToken=" + token
		}
		page := h.qb("GET", path, nil)
		expect(t, page, 200, "")
		for _, d := range items(t, page, "documentDetailList") {
			seen = append(seen, str(d.(map[string]any)["documentId"]))
		}
		token = str(page.body["nextToken"])
		if token == "" {
			if pages != 2 {
				t.Fatalf("pages %d", pages)
			}
			break
		}
	}
	if !reflect.DeepEqual(seen, []string{"e", "d", "c", "b", "a"}) {
		t.Fatalf("order %v", seen)
	}
	first := h.qb("GET", s.list()+"?maxResults=2", nil)
	token = str(first.body["nextToken"])
	other := h.qb("POST", "/applications/"+s.app+"/indices", map[string]any{"displayName": "idx2"})
	otherList := qbScene{s.app, str(other.body["indexId"]), ""}.list()
	expect(t, h.qb("GET", otherList+"?nextToken="+token, nil), 400, "ValidationException")
	expect(t, h.qb("GET", s.list()+"?nextToken=0."+strings.Split(token, ".")[1], nil), 400, "ValidationException")
	expect(t, h.qb("GET", s.list()+"?nextToken=x", nil), 400, "ValidationException")
	expect(t, h.qb("GET", s.list()+"?maxResults=101", nil), 400, "ValidationException")
	if filtered := h.qb("GET", s.list()+"?dataSourceIds="+strings.Repeat("d", 36), nil); filtered.status != 200 || len(items(t, filtered, "documentDetailList")) != 0 {
		t.Fatalf("data source filter %s", filtered.raw)
	}
	if all := h.qb("GET", s.list(), nil); len(items(t, all, "documentDetailList")) != 5 || all.body["nextToken"] != nil {
		t.Fatalf("default page %s", all.raw)
	}
}

func TestQBusinessSearchRanksPagesAndRefusesStaleTokens(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	expect(t, h.qbPut(s,
		qbDoc("one", "", "rocket"),
		qbDoc("two", "", "rocket rocket fuel"),
		qbDoc("three", "", "rocket launch pad rocket rocket"),
		qbDoc("four", "", "unrelated words only"),
	), 200, "")
	all := qbIDs(t, h.qbSearch(s, "ROCKET fuel", nil))
	if !reflect.DeepEqual(all, []string{"two", "three", "one"}) {
		t.Fatalf("ranking %v", all)
	}
	seen := []string{}
	token := ""
	for {
		extra := map[string]any{"maxResults": 1}
		if token != "" {
			extra["nextToken"] = token
		}
		page := h.qbSearch(s, "ROCKET fuel", extra)
		expect(t, page, 200, "")
		seen = append(seen, qbIDs(t, page)...)
		token = str(page.body["nextToken"])
		if token == "" {
			break
		}
	}
	if !reflect.DeepEqual(seen, all) {
		t.Fatalf("paged %v", seen)
	}
	first := h.qbSearch(s, "rocket", map[string]any{"maxResults": 1})
	token = str(first.body["nextToken"])
	expect(t, h.qbSearch(s, "rocket", map[string]any{"nextToken": token, "maxResults": 2}), 200, "")
	expect(t, h.qbSearch(s, "fuel", map[string]any{"nextToken": token}), 400, "ValidationException")
	expect(t, h.qbSearch(s, "rocket", map[string]any{"nextToken": token, "attributeFilter": map[string]any{"notFilter": map[string]any{"equalsTo": qbAttr("k", map[string]any{"longValue": 1})}}}), 400, "ValidationException")
	expect(t, h.qbSearch(s, "rocket", map[string]any{"nextToken": "9." + strings.Split(token, ".")[1]}), 400, "ValidationException")
	h.now = h.now.Add(time.Second)
	expect(t, h.qbPut(s, qbDoc("four", "", "rocket")), 200, "")
	expect(t, h.qbSearch(s, "rocket", map[string]any{"nextToken": token}), 400, "ValidationException")
	expect(t, h.qbSearch(s, "rocket", map[string]any{"maxResults": 0}), 400, "ValidationException")
	expect(t, h.qbSearch(s, "rocket", map[string]any{"maxResults": 101}), 400, "ValidationException")
	if got := h.qbSearch(s, "", nil); got.status != 200 || len(items(t, got, "relevantContent")) != 0 {
		t.Fatalf("empty query %s", got.raw)
	}
}

func TestQBusinessSearchFiltersOnDocumentAttributes(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	expect(t, h.qbPut(s,
		qbDoc("a", "", "policy", qbAttr("dept", map[string]any{"stringValue": "hr"}), qbAttr("year", map[string]any{"longValue": 2024}),
			qbAttr("tags", map[string]any{"stringListValue": []any{"x", "y"}}), qbAttr("_created_at", map[string]any{"dateValue": "2024-03-01T10:00:00.5+01:00"})),
		qbDoc("b", "", "policy", qbAttr("dept", map[string]any{"stringValue": "it"}), qbAttr("year", map[string]any{"longValue": 2025}),
			qbAttr("tags", map[string]any{"stringListValue": []any{"y"}}), qbAttr("_created_at", map[string]any{"dateValue": "2025-01-01T00:00:00Z"})),
		qbDoc("c", "", "policy"),
	), 200, "")
	eq := func(op, name string, value map[string]any) map[string]any {
		return map[string]any{op: qbAttr(name, value)}
	}
	cases := []struct {
		name   string
		filter map[string]any
		want   []string
	}{
		{"equals string", eq("equalsTo", "dept", map[string]any{"stringValue": "hr"}), []string{"a"}},
		{"equals long", eq("equalsTo", "year", map[string]any{"longValue": 2025}), []string{"b"}},
		{"equals list", eq("equalsTo", "tags", map[string]any{"stringListValue": []any{"y"}}), []string{"b"}},
		{"equals date in another zone", eq("equalsTo", "_created_at", map[string]any{"dateValue": "2024-03-01T09:00:00.500Z"}), []string{"a"}},
		{"type mismatch", eq("equalsTo", "year", map[string]any{"stringValue": "2024"}), []string{}},
		{"contains all", eq("containsAll", "tags", map[string]any{"stringListValue": []any{"x", "y"}}), []string{"a"}},
		{"contains any", eq("containsAny", "tags", map[string]any{"stringListValue": []any{"y", "z"}}), []string{"a", "b"}},
		{"contains any none", eq("containsAny", "tags", map[string]any{"stringListValue": []any{"z"}}), []string{}},
		{"contains on string", eq("containsAny", "dept", map[string]any{"stringListValue": []any{"hr"}}), []string{}},
		{"greater", eq("greaterThan", "year", map[string]any{"longValue": 2024}), []string{"b"}},
		{"greater or equal", eq("greaterThanOrEquals", "year", map[string]any{"longValue": 2024}), []string{"a", "b"}},
		{"less", eq("lessThan", "year", map[string]any{"longValue": 2025}), []string{"a"}},
		{"less or equal", eq("lessThanOrEquals", "year", map[string]any{"longValue": 2025}), []string{"a", "b"}},
		{"date greater", eq("greaterThan", "_created_at", map[string]any{"dateValue": "2024-06-01T00:00:00Z"}), []string{"b"}},
		{"long against date", eq("greaterThan", "_created_at", map[string]any{"longValue": 0}), []string{}},
		{"missing attribute", eq("equalsTo", "nothing", map[string]any{"longValue": 1}), []string{}},
		{"not", map[string]any{"notFilter": eq("equalsTo", "dept", map[string]any{"stringValue": "hr"})}, []string{"b", "c"}},
		{"and", map[string]any{"andAllFilters": []any{eq("equalsTo", "dept", map[string]any{"stringValue": "it"}), eq("lessThan", "year", map[string]any{"longValue": 2025})}}, []string{}},
		{"or", map[string]any{"orAllFilters": []any{eq("equalsTo", "dept", map[string]any{"stringValue": "it"}), eq("lessThan", "year", map[string]any{"longValue": 2025})}}, []string{"a", "b"}},
		{"empty and", map[string]any{"andAllFilters": []any{}}, []string{"a", "b", "c"}},
		{"empty or", map[string]any{"orAllFilters": []any{}}, []string{}},
	}
	for _, c := range cases {
		got := h.qbSearch(s, "policy", map[string]any{"attributeFilter": c.filter})
		expect(t, got, 200, "")
		if ids := qbIDs(t, got); !reflect.DeepEqual(ids, c.want) {
			t.Errorf("%s: %v, want %v", c.name, ids, c.want)
		}
	}
	refused := map[string]map[string]any{
		"two operators":     {"equalsTo": qbAttr("dept", map[string]any{"stringValue": "hr"}), "notFilter": eq("equalsTo", "dept", map[string]any{"stringValue": "hr"})},
		"no operator":       {},
		"contains string":   eq("containsAll", "dept", map[string]any{"stringValue": "hr"}),
		"greater string":    eq("greaterThan", "dept", map[string]any{"stringValue": "hr"}),
		"less list":         eq("lessThanOrEquals", "tags", map[string]any{"stringListValue": []any{"x"}}),
		"nested invalid":    {"andAllFilters": []any{map[string]any{"orAllFilters": []any{map[string]any{}}}}},
		"not invalid":       {"notFilter": map[string]any{}},
		"control character": eq("equalsTo", "dept", map[string]any{"stringValue": "h\x00r"}),
	}
	for name, filter := range refused {
		if got := h.qbSearch(s, "policy", map[string]any{"attributeFilter": filter}); got.status != 400 || got.code() != "ValidationException" {
			t.Errorf("%s: %s", name, got.raw)
		}
	}
	deep := map[string]any{"equalsTo": qbAttr("dept", map[string]any{"stringValue": "hr"})}
	for i := 0; i < 21; i++ {
		deep = map[string]any{"notFilter": deep}
	}
	expect(t, h.qbSearch(s, "policy", map[string]any{"attributeFilter": deep}), 400, "ValidationException")
}

func TestQBusinessDocumentOperationsAuthorizeBeforeDisclosure(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	expect(t, h.qbPut(s, qbDoc("a", "", "secret words")), 200, "")
	indexARN := "arn:aws:qbusiness:us-east-1:000000000000:application/" + s.app + "/index/" + s.index
	appARN := "arn:aws:qbusiness:us-east-1:000000000000:application/" + s.app
	missing := qbScene{s.app, strings.Repeat("m", 36), s.retriever}
	missingARN := "arn:aws:qbusiness:us-east-1:000000000000:application/" + s.app + "/index/" + missing.index
	type call struct {
		action    string
		resources []string
		run       func(qbScene) reply
	}
	both := []string{appARN, indexARN}
	calls := []call{
		{"qbusiness:BatchPutDocument", both, func(s qbScene) reply { return h.qbPut(s, qbDoc("b", "", "secret")) }},
		{"qbusiness:BatchDeleteDocument", both, func(s qbScene) reply {
			return h.qb("POST", s.docs()+"/delete", map[string]any{"documents": []any{map[string]any{"documentId": "a"}}})
		}},
		{"qbusiness:ListDocuments", both, func(s qbScene) reply { return h.qb("GET", s.list(), nil) }},
		{"qbusiness:SearchRelevantContent", []string{appARN}, func(s qbScene) reply { return h.qbSearch(s, "secret", nil) }},
		{"qbusiness:GetIndex", both, func(s qbScene) reply { return h.qb("GET", "/applications/"+s.app+"/indices/"+s.index, nil) }},
	}
	before := h.qbDocRows()
	for _, c := range calls {
		h.policy.calls = nil
		expect(t, c.run(s), 200, "")
		for _, resource := range c.resources {
			if !strings.Contains(strings.Join(h.policy.calls, "\n"), "simulator-admin "+c.action+" "+resource) {
				t.Fatalf("%s did not authorize %s: %v", c.action, resource, h.policy.calls)
			}
		}
		// Restore what the allowed write changed.
		switch c.action {
		case "qbusiness:BatchPutDocument":
			expect(t, h.qb("POST", s.docs()+"/delete", map[string]any{"documents": []any{map[string]any{"documentId": "b"}}}), 200, "")
		case "qbusiness:BatchDeleteDocument":
			expect(t, h.qbPut(s, qbDoc("a", "", "secret words")), 200, "")
		}
		before = h.qbDocRows()
		modes := []string{"explicit", "implicit"}
		for i := range c.resources {
			modes = append(modes, fmt.Sprintf("resource %d", i))
		}
		for _, mode := range modes {
			h.policy.deny = map[string]bool{}
			h.engine.cfg.Authorize = h.policy.authorize
			switch mode {
			case "explicit":
				h.policy.deny[c.action] = true
			case "implicit":
				h.bkImplicit(c.action)
			default:
				var i int
				fmt.Sscanf(mode, "resource %d", &i)
				h.policy.deny[c.action+" "+c.resources[i]] = true
			}
			denied := c.run(s)
			expect(t, denied, 403, "AccessDeniedException")
			if strings.Contains(denied.raw, "secret") {
				t.Fatalf("%s %s disclosed content: %s", c.action, mode, denied.raw)
			}
			if after := h.qbDocRows(); after != before {
				t.Fatalf("%s %s changed documents", c.action, mode)
			}
			if !strings.HasPrefix(mode, "resource") && c.action != "qbusiness:SearchRelevantContent" {
				// A denied caller learns nothing about whether the index exists.
				expect(t, c.run(missing), 403, "AccessDeniedException")
			}
		}
		h.policy.deny = map[string]bool{}
		h.engine.cfg.Authorize = h.policy.authorize
	}
	h.policy.deny["qbusiness:ListDocuments "+missingARN] = true
	expect(t, h.qb("GET", missing.list(), nil), 403, "AccessDeniedException")
}

// The service authorization reference lists the application and the index
// or retriever as resources of the child operations, so a Deny on the
// application ARN refuses them and changes nothing.
func TestQBusinessChildOperationsHonourADenyOnTheApplication(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	appARN := "arn:aws:qbusiness:us-east-1:000000000000:application/" + s.app
	index := "/applications/" + s.app + "/indices/" + s.index
	retriever := "/applications/" + s.app + "/retrievers/" + s.retriever
	for _, c := range []struct {
		action, method, path string
		input                any
	}{
		{"qbusiness:GetIndex", "GET", index, nil},
		{"qbusiness:UpdateIndex", "PUT", index, map[string]any{"displayName": "renamed"}},
		{"qbusiness:DeleteIndex", "DELETE", index, nil},
		{"qbusiness:GetRetriever", "GET", retriever, nil},
		{"qbusiness:UpdateRetriever", "PUT", retriever, map[string]any{"displayName": "renamed"}},
		{"qbusiness:DeleteRetriever", "DELETE", retriever, nil},
	} {
		h.policy.deny = map[string]bool{c.action + " " + appARN: true}
		before := h.qbRows()
		expect(t, h.qb(c.method, c.path, c.input), 403, "AccessDeniedException")
		if after := h.qbRows(); after != before {
			t.Fatalf("%s changed state under a deny on the application", c.action)
		}
		h.policy.deny = map[string]bool{}
		h.policy.calls = nil
		if c.method == "GET" {
			expect(t, h.qb(c.method, c.path, c.input), 200, "")
			if !strings.Contains(strings.Join(h.policy.calls, "\n"), c.action+" "+appARN) {
				t.Fatalf("%s did not authorize the application: %v", c.action, h.policy.calls)
			}
		}
	}
}

func TestQBusinessDocumentsAreIsolatedByRegion(t *testing.T) {
	h, _ := qbHarness(t)
	east := h.qbSceneIn("us-east-1")
	tokyo := h.qbSceneIn("ap-northeast-1")
	expect(t, h.qbPut(east, qbDoc("shared", "", "east words")), 200, "")
	putTokyo := func(s qbScene) reply {
		return h.qbIn("ap-northeast-1", "POST", s.docs(), map[string]any{"documents": []any{qbDoc("shared", "", "tokyo words")}})
	}
	expect(t, putTokyo(tokyo), 200, "")
	expect(t, putTokyo(east), 404, "ResourceNotFoundException")
	expect(t, h.qbIn("ap-northeast-1", "GET", east.list(), nil), 404, "ResourceNotFoundException")
	search := func(region string, s qbScene, query string) reply {
		return h.qbIn(region, "POST", s.search(), map[string]any{"queryText": query, "contentSource": map[string]any{"retriever": map[string]any{"retrieverId": s.retriever}}})
	}
	expect(t, search("ap-northeast-1", east, "east"), 404, "ResourceNotFoundException")
	if got := qbIDs(t, search("us-east-1", east, "tokyo")); len(got) != 0 {
		t.Fatalf("east found tokyo text: %v", got)
	}
	if got := qbIDs(t, search("ap-northeast-1", tokyo, "tokyo")); !reflect.DeepEqual(got, []string{"shared"}) {
		t.Fatalf("tokyo %v", got)
	}
	expect(t, h.qbIn("ap-northeast-1", "POST", east.docs()+"/delete", map[string]any{"documents": []any{map[string]any{"documentId": "shared"}}}), 404, "ResourceNotFoundException")
	if got := qbIDs(t, search("us-east-1", east, "east")); len(got) != 1 {
		t.Fatalf("cross-Region delete removed a document: %v", got)
	}
}

func TestQBusinessDocumentsSurviveARestart(t *testing.T) {
	h, restart := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	expect(t, h.qbPut(s, qbDoc("a", "Title", "persistent words", qbAttr("_source_uri", map[string]any{"stringValue": "file:///docs/a.txt"}))), 200, "")
	before := h.qbSearch(s, "persistent", nil)
	h = restart()
	after := h.qbSearch(s, "persistent", nil)
	expect(t, after, 200, "")
	if before.raw != after.raw || len(items(t, after, "relevantContent")) != 1 {
		t.Fatalf("restart changed search:\n%s\n%s", before.raw, after.raw)
	}
	expect(t, h.qbPut(s, qbDoc("b", "", "more")), 200, "")
	if details := items(t, h.qb("GET", s.list(), nil), "documentDetailList"); len(details) != 2 {
		t.Fatalf("after restart %v", details)
	}
}

// Rows written by the earlier catalog release stored applications and
// indexes in status CREATING. They are reported ACTIVE and accept documents.
func TestQBusinessRowsOfTheEarlierReleaseAreActiveAndIndexable(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	for _, kind := range []string{"application", "index"} {
		if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=json_set(document,'$.status','CREATING') WHERE service='qbusiness' AND kind=?", kind); err != nil {
			t.Fatal(err)
		}
	}
	var stored string
	if err := h.db.QueryRow("SELECT json_extract(document,'$.status') FROM aws_catalog_resources WHERE kind='index'").Scan(&stored); err != nil || stored != "CREATING" {
		t.Fatalf("legacy row %q %v", stored, err)
	}
	if got := h.qb("GET", "/applications/"+s.app+"/indices/"+s.index, nil); got.body["status"] != "ACTIVE" {
		t.Fatalf("index %s", got.raw)
	}
	apps := items(t, h.qb("GET", "/applications", nil), "applications")
	if len(apps) != 1 || apps[0].(map[string]any)["status"] != "ACTIVE" {
		t.Fatalf("applications %v", apps)
	}
	indices := items(t, h.qb("GET", "/applications/"+s.app+"/indices", nil), "indices")
	if len(indices) != 1 || indices[0].(map[string]any)["status"] != "ACTIVE" {
		t.Fatalf("indices %v", indices)
	}
	expect(t, h.qbPut(s, qbDoc("a", "", "legacy words")), 200, "")
	if ids := qbIDs(t, h.qbSearch(s, "legacy", nil)); len(ids) != 1 {
		t.Fatalf("legacy search %v", ids)
	}
	// Other statuses are reported as stored.
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=json_set(document,'$.status','FAILED') WHERE kind='index'"); err != nil {
		t.Fatal(err)
	}
	if got := h.qb("GET", "/applications/"+s.app+"/indices/"+s.index, nil); got.body["status"] != "FAILED" {
		t.Fatalf("index %s", got.raw)
	}
}

func TestQBusinessConcurrentBatchPutDocumentNeverFails(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	var wg sync.WaitGroup
	statuses := make([]int, 16)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses[i] = h.qbPut(s, qbDoc(fmt.Sprintf("d%d", i), "", "same words"), qbDoc("shared", "", fmt.Sprint("version ", i))).status
		}(i)
	}
	wg.Wait()
	for i, status := range statuses {
		if status != 200 {
			t.Fatalf("request %d answered %d", i, status)
		}
	}
	var n, seqs int
	if err := h.db.QueryRow("SELECT COUNT(*), COUNT(DISTINCT seq) FROM aws_qbusiness_documents").Scan(&n, &seqs); err != nil || n != 17 || seqs != 17 {
		t.Fatalf("documents %d %d %v", n, seqs, err)
	}
}

func TestQBusinessConversationsAndOtherDataPlaneOperationsAreUnbound(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	conversation := "/applications/" + s.app + "/conversations"
	for _, c := range []struct{ method, path string }{
		{"POST", conversation + "?sync"},
		{"POST", conversation},
		{"GET", conversation},
		{"GET", conversation + "/" + strings.Repeat("c", 36)},
		{"DELETE", conversation + "/" + strings.Repeat("c", 36)},
		{"GET", "/applications/" + s.app + "/index/" + s.index + "/documents/a/content"},
		{"GET", "/applications/" + s.app + "/index/" + s.index + "/users/u/documents/a/check-document-access"},
		{"POST", "/applications/" + s.app + "/indices/" + s.index + "/datasources/" + strings.Repeat("c", 36) + "/stopsync"},
	} {
		expect(t, h.qb(c.method, c.path, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestQBusinessPassagesAndTerms(t *testing.T) {
	if got := slices.Collect(qbTerms("Hello, WORLD! 東京-2024 x_y 宿泊データ3日")); !reflect.DeepEqual(got, []string{"hello", "world", "東京", "2024", "x", "y", "宿泊", "泊デ", "デー", "ータ", "3", "日"}) {
		t.Fatalf("terms %v", got)
	}
	if got := qbPassages("first line\nsame paragraph\r\n  \r\nsecond\n\n\n"); !reflect.DeepEqual(got, []string{"first line same paragraph", "second"}) {
		t.Fatalf("paragraphs %q", got)
	}
	long := strings.Repeat("word ", 450)
	parts := qbPassages(long)
	if len(parts) != 3 {
		t.Fatalf("parts %d", len(parts))
	}
	for _, part := range parts {
		if n := len([]rune(part)); n > qbPassageRunes || n == 0 {
			t.Fatalf("passage of %d runes", n)
		}
	}
	if strings.Join(parts, " ") != strings.TrimSpace(long) {
		t.Fatal("passages lost words")
	}
	if exact := qbPassages(strings.Repeat("x", 2*qbPassageRunes) + " y"); len(exact) != 3 || exact[2] != "y" {
		t.Fatalf("exact %d", len(exact))
	}
	huge := strings.Repeat("語", 2500)
	pieces := qbPassages("a " + huge)
	if len(pieces) != 4 || pieces[0] != "a" || len([]rune(pieces[1])) != qbPassageRunes || len([]rune(pieces[3])) != 500 {
		t.Fatalf("pieces %d", len(pieces))
	}
	for _, text := range []string{"tab\tok", "line\nok", "cr\rok"} {
		if qbPlainText(text, "x") != nil {
			t.Fatalf("%q refused", text)
		}
	}
	for _, text := range []string{"nul\x00", "bell\x07", "del\x7f", "esc\x1b", string([]byte{0xc3})} {
		if qbPlainText(text, "x") == nil {
			t.Fatalf("%q accepted", text)
		}
	}
}

func TestQBusinessRefusesAnAuthorizerFailureWithoutWriting(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	h.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) {
		return "", fmt.Errorf("policy store unavailable")
	}
	if got := h.qbPut(s, qbDoc("a", "", "x")); got.status != 500 {
		t.Fatalf("authorizer failure %s", got.raw)
	}
	if rows := h.qbDocRows(); rows != "" {
		t.Fatalf("rows %s", rows)
	}
}

func TestQBusinessDamagedDocumentRowFailsSearchWithoutChangingIt(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	expect(t, h.qbPut(s, qbDoc("a", "", "words")), 200, "")
	if _, err := h.db.Exec("UPDATE aws_qbusiness_documents SET attributes='{broken'"); err != nil {
		t.Fatal(err)
	}
	before := h.qbDocRows()
	expect(t, h.qbSearch(s, "words", nil), 500, "")
	if after := h.qbDocRows(); after != before {
		t.Fatal("search changed a damaged row")
	}
}

func TestQBusinessValidationExceptionCarriesReason(t *testing.T) {
	h, _ := qbHarness(t)
	got := h.qb("POST", "/applications", map[string]any{"displayName": "app", "identityType": "AWS_IAM_IDC"})
	expect(t, got, 400, "ValidationException")
	if got.body["reason"] != "FIELD_VALIDATION_FAILED" {
		t.Fatalf("reason %s", got.raw)
	}
	for i := 0; i < 50; i++ {
		expect(t, h.qb("POST", "/applications", map[string]any{"displayName": "app", "identityType": "ANONYMOUS"}), 200, "")
	}
	expect(t, h.qb("POST", "/applications", map[string]any{"displayName": "app", "identityType": "ANONYMOUS"}), 402, "ServiceQuotaExceededException")
}
