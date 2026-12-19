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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var csLoopback = &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 4510}

// csQuery sends one CloudSearch configuration action as if it arrived on a
// numeric loopback socket.
func (h *harness) csQuery(region, action string, pairs ...string) queryReply {
	h.t.Helper()
	form := url.Values{"Action": {action}, "Version": {"2013-01-01"}}
	for i := 0; i+1 < len(pairs); i += 2 {
		form.Add(pairs[i], pairs[i+1])
	}
	req := httptest.NewRequest("POST", "/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	sign(req, "cloudsearch", region)
	req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, csLoopback))
	return h.send(req)
}

func (h *harness) cs(action string, pairs ...string) queryReply {
	h.t.Helper()
	return h.csQuery("us-east-1", action, pairs...)
}

func csFieldPairs(name string, options ...string) []string {
	pairs := []string{"DomainName", "movies", "IndexField.IndexFieldName", name, "IndexField.IndexFieldType", "text"}
	for i := 0; i+1 < len(options); i += 2 {
		pairs = append(pairs, "IndexField.TextOptions."+options[i], options[i+1])
	}
	return pairs
}

func (h *harness) csDomain(region, name string) *xnode {
	h.t.Helper()
	list := h.csQuery(region, "DescribeDomains", "DomainNames.member.1", name).result(h.t, "DescribeDomains").get("DomainStatusList").all("member")
	if len(list) != 1 {
		h.t.Fatalf("domain %s: %d statuses", name, len(list))
	}
	return list[0]
}

// csEndpoint returns the URL path of an endpoint reported by DescribeDomains.
func csEndpointPath(t *testing.T, endpoint string) string {
	t.Helper()
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Host != "127.0.0.1:4510" {
		t.Fatalf("endpoint %q is not the accepted numeric loopback socket", endpoint)
	}
	return u.Path
}

type csEndpoints struct{ doc, search string }

func (h *harness) csDeploy(region, name string) csEndpoints {
	h.t.Helper()
	h.csQuery(region, "IndexDocuments", "DomainName", name).result(h.t, "IndexDocuments")
	domain := h.csDomain(region, name)
	return csEndpoints{
		csEndpointPath(h.t, domain.get("DocService", "Endpoint").text),
		csEndpointPath(h.t, domain.get("SearchService", "Endpoint").text),
	}
}

func (h *harness) csData(method, region, path, query, contentType, body string) reply {
	h.t.Helper()
	target := path
	if query != "" {
		target += "?" + query
	}
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	sign(req, "cloudsearch", region)
	return h.do(req)
}

func (h *harness) upload(endpoints csEndpoints, body string) reply {
	h.t.Helper()
	return h.csData("POST", "us-east-1", endpoints.doc+"/2013-01-01/documents/batch", "format=sdk", "application/json", body)
}

func (h *harness) find(endpoints csEndpoints, query string) reply {
	h.t.Helper()
	return h.csData("GET", "us-east-1", endpoints.search+"/2013-01-01/search", "format=sdk&pretty=true&"+query, "", "")
}

func csBatch(ops ...map[string]any) string {
	data, _ := json.Marshal(ops)
	return string(data)
}

func csAdd(id string, fields map[string]any) map[string]any {
	return map[string]any{"type": "add", "id": id, "fields": fields}
}

func csDelete(id string) map[string]any { return map[string]any{"type": "delete", "id": id} }

func csHitIDs(t *testing.T, r reply) (int, []string) {
	t.Helper()
	if r.status != 200 {
		t.Fatalf("search %d %s", r.status, r.raw)
	}
	hits := r.body["hits"].(map[string]any)
	found, _ := strconv.Atoi(fmt.Sprint(hits["found"]))
	var ids []string
	for _, item := range hits["hit"].([]any) {
		ids = append(ids, item.(map[string]any)["id"].(string))
	}
	return found, ids
}

func csRows(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out []string
	for _, table := range []string{"aws_cloudsearch_fields", "aws_cloudsearch_indexed", "aws_cloudsearch_documents", "aws_catalog_resources"} {
		rows, err := db.Query("SELECT * FROM " + table + " ORDER BY 1,2,3")
		if err != nil {
			t.Fatal(err)
		}
		columns, _ := rows.Columns()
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

func TestCloudSearchIndexFieldLifecycle(t *testing.T) {
	h := newHarness(t, cloudSearch)
	h.cs("CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
	if d := h.csDomain("us-east-1", "movies"); d.get("RequiresIndexDocuments").text != "false" || d.get("DocService") != nil {
		t.Fatalf("a new domain %v", d)
	}

	defined := h.cs("DefineIndexField", csFieldPairs("title")...).result(t, "DefineIndexField").get("IndexField")
	status := defined.get("Status")
	if defined.get("Options", "IndexFieldName").text != "title" || defined.get("Options", "IndexFieldType").text != "text" ||
		defined.get("Options", "TextOptions", "ReturnEnabled").text != "true" || status.get("State").text != "RequiresIndexDocuments" ||
		status.get("PendingDeletion").text != "false" || status.get("UpdateVersion").text != "1" ||
		status.get("CreationDate").text != "2026-11-06T12:00:00Z" {
		t.Fatalf("defined %v", defined)
	}
	if d := h.csDomain("us-east-1", "movies"); d.get("RequiresIndexDocuments").text != "true" || d.get("DocService") != nil || d.get("SearchService") != nil {
		t.Fatalf("pending configuration %v", d)
	}
	pending := h.cs("DescribeIndexFields", "DomainName", "movies").result(t, "DescribeIndexFields").get("IndexFields").all("member")
	deployed := h.cs("DescribeIndexFields", "DomainName", "movies", "Deployed", "true").result(t, "DescribeIndexFields").get("IndexFields").all("member")
	if len(pending) != 1 || len(deployed) != 0 {
		t.Fatalf("pending %d deployed %d", len(pending), len(deployed))
	}

	h.now = h.now.Add(time.Hour)
	changed := h.cs("DefineIndexField", csFieldPairs("title", "ReturnEnabled", "false")...).result(t, "DefineIndexField").get("IndexField")
	if changed.get("Status", "UpdateVersion").text != "2" || changed.get("Status", "CreationDate").text != "2026-11-06T12:00:00Z" ||
		changed.get("Status", "UpdateDate").text != "2026-11-06T13:00:00Z" || changed.get("Options", "TextOptions", "ReturnEnabled").text != "false" {
		t.Fatalf("redefined %v", changed)
	}
	h.cs("DefineIndexField", csFieldPairs("synopsis")...).result(t, "DefineIndexField")

	indexed := h.cs("IndexDocuments", "DomainName", "movies").result(t, "IndexDocuments").get("FieldNames").all("member")
	if len(indexed) != 2 || indexed[0].text != "synopsis" || indexed[1].text != "title" {
		t.Fatalf("indexed %v", indexed)
	}
	domain := h.csDomain("us-east-1", "movies")
	doc := domain.get("DocService", "Endpoint").text
	search := domain.get("SearchService", "Endpoint").text
	if domain.get("RequiresIndexDocuments").text != "false" || !strings.HasPrefix(doc, "http://127.0.0.1:4510/_cloudsearch/us-east-1/movies/") ||
		!strings.HasSuffix(doc, "/doc") || !strings.HasSuffix(search, "/search") {
		t.Fatalf("deployed domain %v", domain)
	}
	if again := h.cs("IndexDocuments", "DomainName", "movies").result(t, "IndexDocuments").get("FieldNames").all("member"); len(again) != 0 {
		t.Fatalf("a second IndexDocuments reindexed %v", again)
	}
	active := h.cs("DescribeIndexFields", "DomainName", "movies", "FieldNames.member.1", "title").result(t, "DescribeIndexFields").get("IndexFields").all("member")
	if len(active) != 1 || active[0].get("Status", "State").text != "Active" || active[0].get("Options", "TextOptions", "ReturnEnabled").text != "false" {
		t.Fatalf("active %v", active)
	}

	// A new definition is pending; the deployed copy stays until IndexDocuments.
	h.cs("DefineIndexField", csFieldPairs("title", "ReturnEnabled", "true")...).result(t, "DefineIndexField")
	if live := h.cs("DescribeIndexFields", "DomainName", "movies", "Deployed", "true", "FieldNames.member.1", "title").result(t, "DescribeIndexFields").get("IndexFields").all("member"); len(live) != 1 ||
		live[0].get("Options", "TextOptions", "ReturnEnabled").text != "false" || live[0].get("Status", "State").text != "Active" {
		t.Fatalf("deployed copy %v", live)
	}

	removed := h.cs("DeleteIndexField", "DomainName", "movies", "IndexFieldName", "synopsis").result(t, "DeleteIndexField").get("IndexField")
	if removed.get("Status", "PendingDeletion").text != "true" || removed.get("Status", "State").text != "RequiresIndexDocuments" || removed.get("Options", "IndexFieldName").text != "synopsis" {
		t.Fatalf("removed %v", removed)
	}
	again := h.cs("DeleteIndexField", "DomainName", "movies", "IndexFieldName", "synopsis").result(t, "DeleteIndexField").get("IndexField")
	if again.get("Status", "UpdateVersion").text != removed.get("Status", "UpdateVersion").text {
		t.Fatalf("a repeated delete changed the field: %v", again)
	}
	if all := h.cs("DescribeIndexFields", "DomainName", "movies").result(t, "DescribeIndexFields").get("IndexFields").all("member"); len(all) != 2 {
		t.Fatalf("pending deletion is still described: %d", len(all))
	}
	h.cs("IndexDocuments", "DomainName", "movies").result(t, "IndexDocuments")
	if all := h.cs("DescribeIndexFields", "DomainName", "movies").result(t, "DescribeIndexFields").get("IndexFields").all("member"); len(all) != 1 || all[0].get("Options", "IndexFieldName").text != "title" {
		t.Fatalf("after deployment %d", len(all))
	}
	expectFault(t, h.cs("DeleteIndexField", "DomainName", "movies", "IndexFieldName", "synopsis"), 409, "ResourceNotFound")

	// A field that was never deployed is removed at once: nothing is left to
	// deploy, so it is reported Active, not pending deletion, and the domain
	// needs no IndexDocuments for it.
	h.cs("DefineIndexField", csFieldPairs("draft")...).result(t, "DefineIndexField")
	if d := h.csDomain("us-east-1", "movies"); d.get("RequiresIndexDocuments").text != "true" {
		t.Fatal("a defined draft field does not require IndexDocuments")
	}
	if gone := h.cs("DeleteIndexField", "DomainName", "movies", "IndexFieldName", "draft").result(t, "DeleteIndexField").get("IndexField"); gone.get("Status", "PendingDeletion").text != "false" ||
		gone.get("Status", "State").text != "Active" || gone.get("Options", "IndexFieldName").text != "draft" {
		t.Fatalf("a field that was never deployed is removed at once: %v", gone)
	}
	if d := h.csDomain("us-east-1", "movies"); d.get("RequiresIndexDocuments").text != "false" {
		t.Fatal("a removed draft field still requires IndexDocuments")
	}
	if all := h.cs("DescribeIndexFields", "DomainName", "movies").result(t, "DescribeIndexFields").get("IndexFields").all("member"); len(all) != 1 {
		t.Fatalf("draft field kept: %d", len(all))
	}
}

func TestCloudSearchRefusesWhatItWouldIgnore(t *testing.T) {
	h := newHarness(t, cloudSearch)
	h.cs("CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
	before := csRows(t, h.db)
	for name, pairs := range map[string][]string{
		"short name":     csFieldPairs("ab"),
		"uppercase":      csFieldPairs("Title"),
		"leading digit":  csFieldPairs("1title"),
		"reserved":       csFieldPairs("score"),
		"dynamic suffix": csFieldPairs("title_*"),
		"sort":           csFieldPairs("title", "SortEnabled", "true"),
		"highlight":      csFieldPairs("title", "HighlightEnabled", "false"),
		"analysis":       csFieldPairs("title", "AnalysisScheme", "_en_default_"),
		"default":        csFieldPairs("title", "DefaultValue", "x"),
		"source":         csFieldPairs("title", "SourceField", "other"),
		"literal":        {"DomainName", "movies", "IndexField.IndexFieldName", "title", "IndexField.IndexFieldType", "literal"},
		"array":          {"DomainName", "movies", "IndexField.IndexFieldName", "title", "IndexField.IndexFieldType", "text-array"},
		"literal option": {"DomainName", "movies", "IndexField.IndexFieldName", "title", "IndexField.IndexFieldType", "text", "IndexField.LiteralOptions.FacetEnabled", "true"},
		"no name":        {"DomainName", "movies", "IndexField.IndexFieldType", "text"},
	} {
		if r := h.cs("DefineIndexField", pairs...); r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%s: %d %s %s", name, r.status, r.code(), r.raw)
		}
	}
	expectFault(t, h.cs("DefineIndexField", "DomainName", "Bad_Name", "IndexField.IndexFieldName", "title", "IndexField.IndexFieldType", "text"), 400, "ValidationException")
	expectFault(t, h.cs("DeleteIndexField", "DomainName", "movies", "IndexFieldName", "*"), 400, "ValidationException")
	expectFault(t, h.cs("DefineIndexField", append([]string{"DomainName", "missing"}, csFieldPairs("title")[2:]...)...), 409, "ResourceNotFound")
	expectFault(t, h.cs("DescribeIndexFields", "DomainName", "missing"), 409, "ResourceNotFound")
	expectFault(t, h.cs("IndexDocuments", "DomainName", "missing"), 409, "ResourceNotFound")
	expectFault(t, h.cs("DeleteIndexField", "DomainName", "missing", "IndexFieldName", "title"), 409, "ResourceNotFound")
	expectFault(t, h.cs("DeleteIndexField", "DomainName", "movies", "IndexFieldName", "missing_field"), 409, "ResourceNotFound")
	if after := csRows(t, h.db); after != before {
		t.Fatalf("a refused call changed state:\n%s\n---\n%s", before, after)
	}

	for i := 0; i < cloudSearchMaxFields; i++ {
		h.cs("DefineIndexField", csFieldPairs(fmt.Sprintf("field_%d", i))...).result(t, "DefineIndexField")
	}
	full := csRows(t, h.db)
	expectFault(t, h.cs("DefineIndexField", csFieldPairs("one_more")...), 409, "LimitExceeded")
	if csRows(t, h.db) != full {
		t.Fatal("the refused ninth field changed state")
	}
	// Redefining an existing field is not a new field.
	h.cs("DefineIndexField", csFieldPairs("field_0", "ReturnEnabled", "false")...).result(t, "DefineIndexField")

	// Every other official operation stays unbound.
	for _, action := range []string{"DefineExpression", "DefineSuggester", "DefineAnalysisScheme", "BuildSuggesters", "DescribeExpressions", "UpdateServiceAccessPolicies", "DescribeScalingParameters", "ListDomainNames", "DeleteExpression"} {
		expectFault(t, h.cs(action, "DomainName", "movies"), 501, "UnknownOperationException")
	}
}

func TestCloudSearchConfigurationAuthorizationPrecedesDisclosure(t *testing.T) {
	h := newHarness(t, cloudSearch)
	h.cs("CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
	before := csRows(t, h.db)
	arn := "arn:aws:cloudsearch:us-east-1:000000000000:domain/"
	for _, action := range []string{"DefineIndexField", "DescribeIndexFields", "DeleteIndexField", "IndexDocuments"} {
		for _, domain := range []string{"movies", "missing"} {
			h.policy.deny["cloudsearch:"+action+" "+arn+domain] = true
			pairs := csFieldPairs("title")
			pairs[1] = domain
			if action == "DeleteIndexField" {
				pairs = []string{"DomainName", domain, "IndexFieldName", "title"}
			}
			if action == "DescribeIndexFields" || action == "IndexDocuments" {
				pairs = []string{"DomainName", domain}
			}
			expectFault(t, h.cs(action, pairs...), 403, "AccessDenied")
			delete(h.policy.deny, "cloudsearch:"+action+" "+arn+domain)
		}
	}
	if csRows(t, h.db) != before {
		t.Fatal("a denied call changed state")
	}
	// The allow decision is for the exact action on the exact domain ARN.
	h.cs("DefineIndexField", csFieldPairs("title")...).result(t, "DefineIndexField")
	last := h.policy.calls[len(h.policy.calls)-1]
	if last != "simulator-admin cloudsearch:DefineIndexField "+arn+"movies" {
		t.Fatalf("authorization was %q", last)
	}
}

func TestCloudSearchDocumentsAreUploadedSearchedAndDeleted(t *testing.T) {
	h := newHarness(t, cloudSearch)
	h.cs("CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
	h.cs("DefineIndexField", csFieldPairs("title")...).result(t, "DefineIndexField")
	h.cs("DefineIndexField", csFieldPairs("plot", "ReturnEnabled", "false")...).result(t, "DefineIndexField")
	// Nothing is reachable before the first IndexDocuments.
	ep := csEndpoints{"/_cloudsearch/us-east-1/movies/1/doc", "/_cloudsearch/us-east-1/movies/1/search"}
	if r := h.upload(ep, csBatch(csAdd("a", map[string]any{"title": "x"}))); r.status != 404 {
		t.Fatalf("pre-index upload %d %s", r.status, r.raw)
	}
	ep = h.csDeploy("us-east-1", "movies")

	ok := h.upload(ep, csBatch(
		csAdd("m2", map[string]any{"title": "The Matrix Reloaded", "plot": "Neo returns"}),
		csAdd("m1", map[string]any{"title": "The Matrix"}),
		csAdd("m3", map[string]any{"title": "Heat", "plot": "A matrix of heists"}),
		csAdd("m4", map[string]any{"title": "Matrix-like"}),
	))
	if ok.status != 200 || ok.body["status"] != "success" || fmt.Sprint(ok.body["adds"]) != "4" || fmt.Sprint(ok.body["deletes"]) != "0" {
		t.Fatalf("upload %d %s", ok.status, ok.raw)
	}
	found, ids := csHitIDs(t, h.find(ep, "q=MATRIX"))
	if found != 4 || strings.Join(ids, ",") != "m1,m2,m3,m4" {
		t.Fatalf("ties are ordered by id, got %d %v", found, ids)
	}
	// Only returnable fields are returned, as lists of strings.
	hit := h.find(ep, "q=heat").body["hits"].(map[string]any)["hit"].([]any)[0].(map[string]any)
	fields := hit["fields"].(map[string]any)
	if hit["id"] != "m3" || len(fields) != 1 || fields["title"].([]any)[0] != "Heat" {
		t.Fatalf("hit %v", hit)
	}
	// Whole words only, case-insensitively, over every deployed text field.
	for query, want := range map[string]int{"matri": 0, "reload": 0, "neo": 1, "NEO": 1, "heists": 1, "like": 1, "the": 2, "nothing": 0} {
		if found, _ := csHitIDs(t, h.find(ep, "q="+query)); found != want {
			t.Fatalf("query %s found %d, want %d", query, found, want)
		}
	}
	// Paging reports found for the whole result set.
	for query, want := range map[string]string{"size=2": "m1,m2", "size=2&start=2": "m3,m4", "size=2&start=3": "m4", "start=9": "", "size=0": ""} {
		found, ids := csHitIDs(t, h.find(ep, "q=matrix&"+query))
		if found != 4 || strings.Join(ids, ",") != want {
			t.Fatalf("%s: %d %v", query, found, ids)
		}
	}
	if start := h.find(ep, "q=matrix&start=2").body["hits"].(map[string]any)["start"]; fmt.Sprint(start) != "2" {
		t.Fatalf("start %v", start)
	}
	// return selects among the returnable fields.
	if got := h.find(ep, "q=heat&return=_no_fields").body["hits"].(map[string]any)["hit"].([]any)[0].(map[string]any); got["fields"] != nil {
		t.Fatalf("_no_fields %v", got)
	}
	if got := h.find(ep, "q=heat&return=title").body["hits"].(map[string]any)["hit"].([]any)[0].(map[string]any)["fields"].(map[string]any); got["title"] == nil {
		t.Fatalf("return=title %v", got)
	}

	// Replace: add with an existing id replaces every field.
	h.mustUpload(ep, csBatch(csAdd("m3", map[string]any{"title": "Heat"})))
	if found, _ := csHitIDs(t, h.find(ep, "q=heists")); found != 0 {
		t.Fatalf("a replaced document kept its old field")
	}
	// Operations apply in order: add then delete of the same id leaves nothing.
	multi := h.upload(ep, csBatch(csAdd("z1", map[string]any{"title": "zebra"}), csDelete("z1"), csDelete("never_existed"), csAdd("z2", map[string]any{"title": "zebra"}), csAdd("z2", map[string]any{"title": "giraffe"})))
	if fmt.Sprint(multi.body["adds"]) != "3" || fmt.Sprint(multi.body["deletes"]) != "2" {
		t.Fatalf("multi %s", multi.raw)
	}
	if found, _ := csHitIDs(t, h.find(ep, "q=zebra")); found != 0 {
		t.Fatal("deleted or replaced document is searchable")
	}
	if found, ids := csHitIDs(t, h.find(ep, "q=giraffe")); found != 1 || ids[0] != "z2" {
		t.Fatalf("last add wins: %v", ids)
	}
	h.upload(ep, csBatch(csDelete("m1"), csDelete("m2")))
	if found, ids := csHitIDs(t, h.find(ep, "q=matrix")); found != 1 || ids[0] != "m4" {
		t.Fatalf("after delete %d %v", found, ids)
	}

	// The deployed configuration decides what is searchable and returnable.
	h.cs("DefineIndexField", csFieldPairs("plot", "ReturnEnabled", "true")...).result(t, "DefineIndexField")
	if got := h.find(ep, "q=neo"); got.status != 200 {
		t.Fatalf("still deployed %d", got.status)
	}
	if got := h.find(ep, "q=heist"); got.body["hits"].(map[string]any)["hit"].([]any) == nil {
		t.Fatal("hit list missing")
	}
	h.cs("DeleteIndexField", "DomainName", "movies", "IndexFieldName", "plot").result(t, "DeleteIndexField")
	h.cs("IndexDocuments", "DomainName", "movies").result(t, "IndexDocuments")
	if found, _ := csHitIDs(t, h.find(ep, "q=neo")); found != 0 {
		t.Fatal("a field removed from the index is still searched")
	}
	if got := h.find(ep, "q=heat&return=plot"); got.status != 400 {
		t.Fatalf("a removed field is returnable: %d", got.status)
	}
	if got := h.upload(ep, csBatch(csAdd("p1", map[string]any{"plot": "x"}))); got.status != 400 {
		t.Fatalf("a removed field accepted a value: %d %s", got.status, got.raw)
	}
}

func TestCloudSearchOnlyDeployedFieldsAreAcceptedSearchedAndReturned(t *testing.T) {
	h := newHarness(t, cloudSearch)
	h.cs("CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
	h.cs("DefineIndexField", csFieldPairs("title")...).result(t, "DefineIndexField")
	h.cs("DefineIndexField", csFieldPairs("plot")...).result(t, "DefineIndexField")
	ep := h.csDeploy("us-east-1", "movies")
	h.mustUpload(ep, csBatch(csAdd("d1", map[string]any{"title": "alpha", "plot": "neo"})))
	hits := func(query string) int {
		found, _ := csHitIDs(t, h.find(ep, query))
		return found
	}
	if hits("q=neo") != 1 || h.find(ep, "q=neo&return=plot").status != 200 {
		t.Fatal("a deployed field is not searched and returned")
	}

	// A field defined after the last IndexDocuments is pending: nothing may use it.
	h.cs("DefineIndexField", csFieldPairs("extra")...).result(t, "DefineIndexField")
	before := csRows(t, h.db)
	if r := h.upload(ep, csBatch(csAdd("d2", map[string]any{"extra": "pendingword"}))); r.status != 400 || !strings.Contains(r.raw, "not a deployed index field") {
		t.Fatalf("upload with a pending field %d %s", r.status, r.raw)
	}
	if r := h.upload(ep, csBatch(csAdd("d3", map[string]any{"title": "ok", "extra": "pendingword"}))); r.status != 400 {
		t.Fatalf("a mixed document with a pending field %d", r.status)
	}
	if csRows(t, h.db) != before || hits("q=pendingword") != 0 {
		t.Fatal("a pending field stored or matched a value")
	}
	if r := h.find(ep, "q=alpha&return=extra"); r.status != 400 {
		t.Fatalf("a pending field is returnable: %d", r.status)
	}

	// A field being removed stays searchable until IndexDocuments deploys the removal.
	h.cs("DeleteIndexField", "DomainName", "movies", "IndexFieldName", "plot").result(t, "DeleteIndexField")
	if hits("q=neo") != 1 || h.find(ep, "q=neo&return=plot").status != 200 {
		t.Fatal("a field pending deletion left the index before IndexDocuments")
	}
	h.cs("IndexDocuments", "DomainName", "movies").result(t, "IndexDocuments")
	var stored int
	if err := h.db.QueryRow(`SELECT count(*) FROM aws_cloudsearch_documents WHERE fields LIKE '%neo%'`).Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("the document must keep its value: %d %v", stored, err)
	}
	if hits("q=neo") != 0 {
		t.Fatal("a removed field is still searched although its document exists")
	}
	if r := h.find(ep, "q=alpha&return=plot"); r.status != 400 {
		t.Fatalf("a removed field is returnable: %d", r.status)
	}
	if found, ids := csHitIDs(t, h.find(ep, "q=alpha")); found != 1 || ids[0] != "d1" || h.find(ep, "q=alpha").body["hits"].(map[string]any)["hit"].([]any)[0].(map[string]any)["fields"].(map[string]any)["plot"] != nil {
		t.Fatalf("a removed field is returned: %v", ids)
	}

	// Defining it again is pending as well, until it is deployed.
	h.cs("DefineIndexField", csFieldPairs("plot")...).result(t, "DefineIndexField")
	if hits("q=neo") != 0 || h.upload(ep, csBatch(csAdd("d4", map[string]any{"plot": "neo"}))).status != 400 {
		t.Fatal("a redefined field is used before it is deployed")
	}
	h.cs("IndexDocuments", "DomainName", "movies").result(t, "IndexDocuments")
	if hits("q=neo") != 1 {
		t.Fatal("a deployed field is not searched")
	}
}

func TestCloudSearchRefusesBadBatchesWithoutStoringAnything(t *testing.T) {
	h := newHarness(t, cloudSearch)
	h.cs("CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
	h.cs("DefineIndexField", csFieldPairs("title")...).result(t, "DefineIndexField")
	ep := h.csDeploy("us-east-1", "movies")
	h.mustUpload(ep, csBatch(csAdd("keep", map[string]any{"title": "kept"}), csAdd("a=b;c?d@e&f", map[string]any{"title": "kept"})))
	before := csRows(t, h.db)
	good := csAdd("good", map[string]any{"title": "fine"})
	long := strings.Repeat("a", cloudSearchMaxFieldBytes+1)
	many := make([]map[string]any, cloudSearchMaxBatchOps+1)
	for i := range many {
		many[i] = csDelete(fmt.Sprint("d", i))
	}
	for name, body := range map[string]string{
		"empty array":         "[]",
		"object":              `{"type":"add"}`,
		"not json":            "x",
		"trailing":            csBatch(good) + " []",
		"bom":                 "\ufeff" + csBatch(good),
		"unknown type":        csBatch(good, map[string]any{"type": "update", "id": "x"}),
		"unknown member":      csBatch(good, map[string]any{"type": "add", "id": "x", "version": 1, "fields": map[string]any{"title": "a"}}),
		"repeated member":     `[{"type":"add","type":"add","id":"x","fields":{"title":"a"}}]`,
		"repeated field":      `[{"type":"add","id":"x","fields":{"title":"a","title":"b"}}]`,
		"bad id":              csBatch(good, csAdd("a b", map[string]any{"title": "a"})),
		"empty id":            csBatch(good, csAdd("", map[string]any{"title": "a"})),
		"long id":             csBatch(good, csAdd(strings.Repeat("i", 129), map[string]any{"title": "a"})),
		"no fields":           csBatch(good, csAdd("x", map[string]any{})),
		"missing fields":      csBatch(good, map[string]any{"type": "add", "id": "x"}),
		"delete with fields":  csBatch(good, map[string]any{"type": "delete", "id": "x", "fields": map[string]any{"title": "a"}}),
		"undefined field":     csBatch(good, csAdd("x", map[string]any{"nothing": "a"})),
		"bad field name":      csBatch(good, csAdd("x", map[string]any{"Title": "a"})),
		"array value":         csBatch(good, csAdd("x", map[string]any{"title": []string{"a"}})),
		"number value":        csBatch(good, csAdd("x", map[string]any{"title": 4})),
		"null value":          csBatch(good, csAdd("x", map[string]any{"title": nil})),
		"nul":                 csBatch(good, csAdd("x", map[string]any{"title": "a\u0000b"})),
		"long value":          csBatch(good, csAdd("x", map[string]any{"title": long})),
		"too many operations": csBatch(many...),
		"invalid utf8":        "[{\"type\":\"add\",\"id\":\"x\",\"fields\":{\"title\":\"\xff\"}}]",
		"missing id":          `[{"type":"delete"}]`,
		"too many fields": csBatch(csAdd("x", map[string]any{"title": "a", "f1": "a", "f2": "a", "f3": "a", "f4": "a",
			"f5": "a", "f6": "a", "f7": "a", "f8": "a"})),
	} {
		if r := h.upload(ep, body); r.status != 400 || r.header.Get("X-Amzn-ErrorType") != "DocumentServiceException" || r.body["status"] != "error" || r.body["message"] == nil {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if csRows(t, h.db) != before {
		t.Fatal("a refused batch stored a document")
	}
	// The refusal of an id names every punctuation character an id may hold.
	if r := h.upload(ep, csBatch(csAdd("a b", map[string]any{"title": "a"}))); r.status != 400 || !strings.Contains(str(r.body["message"]), "1 to 128 characters") {
		t.Fatalf("bad id: %d %s", r.status, r.raw)
	} else {
		for _, c := range strings.Split("_ / # : = ; ? @ & -", " ") {
			if !strings.Contains(str(r.body["message"]), " "+c) {
				t.Fatalf("the id refusal does not name %q: %s", c, r.raw)
			}
		}
	}
	if r := h.csData("POST", "us-east-1", ep.doc+"/2013-01-01/documents/batch", "format=sdk", "application/xml", "<batch/>"); r.status != 400 {
		t.Fatalf("xml %d", r.status)
	}
	if r := h.csData("POST", "us-east-1", ep.doc+"/2013-01-01/documents/batch", "format=sdk", "", csBatch(good)); r.status != 400 {
		t.Fatalf("no content type %d", r.status)
	}
	if r := h.csData("POST", "us-east-1", ep.doc+"/2013-01-01/documents/batch", "format=sdk&x=1", "application/json", csBatch(good)); r.status != 400 {
		t.Fatalf("extra query %d", r.status)
	}
	if r := h.csData("POST", "us-east-1", ep.doc+"/2013-01-01/documents/batch", "", "application/json; charset=utf-8", csBatch(good)); r.status != 200 {
		t.Fatalf("charset and no query %d %s", r.status, r.raw)
	}
	big := csBatch(csAdd("big", map[string]any{"title": strings.Repeat("a", cloudSearchMaxFieldBytes)}), csAdd("big2", map[string]any{"title": strings.Repeat("b", cloudSearchMaxFieldBytes)}))
	for len(big) <= cloudSearchMaxBatchBytes {
		big += " "
	}
	if r := h.upload(ep, big); r.status != 413 {
		t.Fatalf("an oversize body %d", r.status)
	}
	// The document limit is atomic: a batch that would pass it stores nothing.
	h.csData("POST", "us-east-1", ep.doc+"/2013-01-01/documents/batch", "", "application/json", csBatch(csDelete("good")))
	for start := 0; start < cloudSearchMaxDocuments-2; start += cloudSearchMaxBatchOps {
		var ops []map[string]any
		for i := start; i < start+cloudSearchMaxBatchOps && i < cloudSearchMaxDocuments-2; i++ {
			ops = append(ops, csAdd(fmt.Sprint("n", i), map[string]any{"title": "n"}))
		}
		if r := h.upload(ep, csBatch(ops...)); r.status != 200 {
			t.Fatalf("filling %d: %s", start, r.raw)
		}
	}
	// two kept documents plus 1022 filler documents: exactly at the limit.
	if found, _ := csHitIDs(t, h.find(ep, "q=n&size=1")); found != cloudSearchMaxDocuments-2 {
		t.Fatalf("filler found %d", found)
	}
	atLimit := csRows(t, h.db)
	if r := h.upload(ep, csBatch(csAdd("one", map[string]any{"title": "x"}), csAdd("two", map[string]any{"title": "x"}))); r.status != 400 || !strings.Contains(r.raw, "1024") {
		t.Fatalf("over the limit %d %s", r.status, r.raw)
	}
	if csRows(t, h.db) != atLimit {
		t.Fatal("a batch over the limit stored part of itself")
	}
	if r := h.upload(ep, csBatch(csAdd("one", map[string]any{"title": "x"}), csDelete("n1"))); r.status != 200 {
		t.Fatalf("a batch that stays within the limit %d %s", r.status, r.raw)
	}
}

func TestCloudSearchRefusesSearchesItWouldNotAnswerCorrectly(t *testing.T) {
	h := newHarness(t, cloudSearch)
	h.cs("CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
	h.cs("DefineIndexField", csFieldPairs("title")...).result(t, "DefineIndexField")
	h.cs("DefineIndexField", csFieldPairs("hidden", "ReturnEnabled", "false")...).result(t, "DefineIndexField")
	ep := h.csDeploy("us-east-1", "movies")
	for name, query := range map[string]string{
		"no query":       "size=1",
		"empty":          "q=",
		"phrase":         "q=two+words",
		"quoted":         "q=%22two%22",
		"wildcard":       "q=mat*",
		"operator":       "q=%2Bmatrix",
		"unicode":        "q=caf%C3%A9",
		"long":           "q=" + strings.Repeat("a", 129),
		"structured":     "q=matrix&q.parser=structured",
		"lucene":         "q=matrix&q.parser=lucene",
		"parser repeat":  "q=matrix&q.parser=simple&q.parser=simple",
		"query repeat":   "q=a&q=b",
		"cursor":         "q=matrix&cursor=initial",
		"sort":           "q=matrix&sort=title+asc",
		"filter":         "q=matrix&fq=title:'a'",
		"facet":          "q=matrix&facet.title=%7B%7D",
		"highlight":      "q=matrix&highlight.title=%7B%7D",
		"expr":           "q=matrix&expr.x=1",
		"options":        "q=matrix&q.options=%7B%7D",
		"partial":        "q=matrix&partial=true",
		"stats":          "q=matrix&stats.title=%7B%7D",
		"unknown":        "q=matrix&what=1",
		"format":         "q=matrix&format=json",
		"pretty":         "q=matrix&pretty=false",
		"size text":      "q=matrix&size=x",
		"size negative":  "q=matrix&size=-1",
		"size over":      "q=matrix&size=101",
		"size padded":    "q=matrix&size=05",
		"start negative": "q=matrix&start=-1",
		"start over":     "q=matrix&start=1025",
		"return score":   "q=matrix&return=_score",
		"return unknown": "q=matrix&return=nothing",
		"return hidden":  "q=matrix&return=hidden",
		"return repeat":  "q=matrix&return=title,title",
		"return empty":   "q=matrix&return=title,",
	} {
		r := h.csData("GET", "us-east-1", ep.search+"/2013-01-01/search", query, "", "")
		if r.status != 400 || r.header.Get("X-Amzn-ErrorType") != "SearchException" || r.body["message"] == nil {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if r := h.csData("GET", "us-east-1", ep.search+"/2013-01-01/search", "q=matrix", "", ""); r.status != 200 {
		t.Fatalf("a request without the SDK format parameters %d", r.status)
	}
}

func TestCloudSearchSearchAcceptsTheFormPostTheSDKSends(t *testing.T) {
	h := newHarness(t, cloudSearch)
	h.cs("CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
	h.cs("DefineIndexField", csFieldPairs("title")...).result(t, "DefineIndexField")
	ep := h.csDeploy("us-east-1", "movies")
	h.mustUpload(ep, csBatch(csAdd("a", map[string]any{"title": "alpha beta"})))
	post := func(path, query, media, body string) reply {
		return h.csData("POST", "us-east-1", path, query, media, body)
	}
	form := "application/x-www-form-urlencoded"
	if found, ids := csHitIDs(t, post(ep.search+"/2013-01-01/search", "", form, "format=sdk&pretty=true&q=beta&size=5&return=title")); found != 1 || ids[0] != "a" {
		t.Fatalf("form search %v", ids)
	}
	for name, r := range map[string]reply{
		"query string": post(ep.search+"/2013-01-01/search", "q=beta", form, ""),
		"json body":    post(ep.search+"/2013-01-01/search", "", "application/json", "q=beta"),
		"bad form":     post(ep.search+"/2013-01-01/search", "", form, "q=%zz"),
		"unsupported":  post(ep.search+"/2013-01-01/search", "", form, "q=beta&sort=title+asc"),
		"large":        post(ep.search+"/2013-01-01/search", "", form, "q=beta&x="+strings.Repeat("a", 17<<10)),
	} {
		if r.status != 400 {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
}

func TestCloudSearchEndpointsAreBoundToTheirDomainRegionAndPurpose(t *testing.T) {
	h := newHarness(t, cloudSearch)
	create := func(region string) csEndpoints {
		h.csQuery(region, "CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
		pairs := csFieldPairs("title")
		h.csQuery(region, "DefineIndexField", pairs...).result(t, "DefineIndexField")
		return h.csDeploy(region, "movies")
	}
	east, tokyo := create("us-east-1"), create("ap-northeast-1")
	if east == tokyo {
		t.Fatal("two Regions share endpoints")
	}
	h.mustUpload(east, csBatch(csAdd("e1", map[string]any{"title": "east"})))
	if r := h.csData("POST", "ap-northeast-1", tokyo.doc+"/2013-01-01/documents/batch", "", "application/json", csBatch(csAdd("t1", map[string]any{"title": "tokyo"}))); r.status != 200 {
		t.Fatalf("tokyo upload %d %s", r.status, r.raw)
	}
	if found, ids := csHitIDs(t, h.find(east, "q=east")); found != 1 || ids[0] != "e1" {
		t.Fatalf("east %v", ids)
	}
	if found, _ := csHitIDs(t, h.find(east, "q=tokyo")); found != 0 {
		t.Fatal("a document crossed Regions")
	}
	// An endpoint used with another Region's signature is refused.
	for _, r := range []reply{
		h.csData("GET", "ap-northeast-1", east.search+"/2013-01-01/search", "q=east", "", ""),
		h.csData("POST", "ap-northeast-1", east.doc+"/2013-01-01/documents/batch", "", "application/json", csBatch(csDelete("e1"))),
		h.csData("GET", "eu-central-1", east.search+"/2013-01-01/search", "q=east", "", ""),
	} {
		if r.status != 400 && r.status != 403 {
			t.Fatalf("cross-Region use %d %s", r.status, r.raw)
		}
	}
	if found, _ := csHitIDs(t, h.find(east, "q=east")); found != 1 {
		t.Fatal("a cross-Region delete removed a document")
	}
	// A search endpoint cannot upload and a document endpoint cannot search.
	for _, r := range []reply{
		h.csData("POST", "us-east-1", east.search+"/2013-01-01/documents/batch", "", "application/json", csBatch(csDelete("e1"))),
		h.csData("GET", "us-east-1", east.doc+"/2013-01-01/search", "q=east", "", ""),
		h.csData("GET", "us-east-1", east.search+"/2013-01-01/documents/batch", "", "", ""),
		h.csData("POST", "us-east-1", east.search+"/2013-01-01/search", "q=east", "", ""),
		h.csData("PUT", "us-east-1", east.doc+"/2013-01-01/documents/batch", "", "application/json", "[]"),
		h.csData("GET", "us-east-1", east.search+"/2013-01-02/search", "q=east", "", ""),
		h.csData("GET", "us-east-1", east.search+"/2013-01-01/suggest", "q=east", "", ""),
		h.csData("GET", "us-east-1", east.search+"/2013-01-01/search/extra", "q=east", "", ""),
		h.csData("GET", "us-east-1", "/_cloudsearch/us-east-1/movies/0/search/2013-01-01/search", "q=east", "", ""),
		h.csData("GET", "us-east-1", "/_cloudsearch/us-east-1/movies/01/search/2013-01-01/search", "q=east", "", ""),
		h.csData("GET", "us-east-1", "/_cloudsearch/us-east-1/MOVIES/1/search/2013-01-01/search", "q=east", "", ""),
		h.csData("GET", "us-east-1", "/_cloudsearch/", "q=east", "", ""),
	} {
		if r.status < 400 || r.status > 405 {
			t.Fatalf("misused endpoint %d %s", r.status, r.raw)
		}
	}
	if found, _ := csHitIDs(t, h.find(east, "q=east")); found != 1 {
		t.Fatal("a misused endpoint changed state")
	}
	// A client cannot choose the endpoint host: the address of the accepted
	// socket decides it, never a Host or forwarded header.
	var req *http.Request
	for _, scheme := range []string{"http", "https"} {
		req = httptest.NewRequest("POST", scheme+"://example.invalid/", strings.NewReader("Action=DescribeDomains&Version=2013-01-01"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Forwarded-Host", "evil.example")
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Host = "evil.example"
		sign(req, "cloudsearch", "us-east-1")
		req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, csLoopback))
		if got := h.send(req); strings.Contains(got.raw, "evil.example") || strings.Count(got.raw, scheme+"://127.0.0.1:4510/") != 2 {
			t.Fatalf("endpoint scheme and host %s", got.raw)
		}
	}
	for _, addr := range []*net.TCPAddr{nil, {IP: net.ParseIP("192.0.2.1"), Port: 80}, {IP: net.ParseIP("127.0.0.1")}} {
		req := httptest.NewRequest("POST", "/", strings.NewReader("Action=DescribeDomains&Version=2013-01-01"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		sign(req, "cloudsearch", "us-east-1")
		if addr != nil {
			req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, addr))
		}
		if got := h.send(req); got.status != 400 || strings.Contains(got.raw, "_cloudsearch") {
			t.Fatalf("a non-loopback listener %d %s", got.status, got.raw)
		}
	}
	// Unsigned and non-dummy credentials are refused before anything is read.
	req = httptest.NewRequest("GET", east.search+"/2013-01-01/search?q=east", nil)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAREAL/20261106/us-east-1/cloudsearch/aws4_request, SignedHeaders=host, Signature=0")
	if r := h.do(req); r.status != 403 {
		t.Fatalf("real credentials %d", r.status)
	}
}

func TestCloudSearchDataPlaneAuthorizationIsPerActionAndDomain(t *testing.T) {
	h := newHarness(t, cloudSearch)
	h.cs("CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
	h.cs("CreateDomain", "DomainName", "books").result(t, "CreateDomain")
	for _, name := range []string{"movies", "books"} {
		h.cs("DefineIndexField", append([]string{"DomainName", name}, csFieldPairs("title")[2:]...)...).result(t, "DefineIndexField")
	}
	movies, books := h.csDeploy("us-east-1", "movies"), h.csDeploy("us-east-1", "books")
	h.mustUpload(movies, csBatch(csAdd("m", map[string]any{"title": "alpha"})))
	h.mustUpload(books, csBatch(csAdd("b", map[string]any{"title": "alpha"})))
	before := csRows(t, h.db)
	arn := "arn:aws:cloudsearch:us-east-1:000000000000:domain/"

	h.policy.deny["cloudsearch:document "+arn+"movies"] = true
	if r := h.upload(movies, csBatch(csDelete("m"))); r.status != 403 || r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || r.header.Get("X-Amzn-ErrorType") != "AccessDeniedException" {
		t.Fatalf("denied upload %d %s", r.status, r.raw)
	}
	if found, _ := csHitIDs(t, h.find(movies, "q=alpha")); found != 1 {
		t.Fatal("search is not an upload action")
	}
	if r := h.upload(books, csBatch(csDelete("b"))); r.status != 200 {
		t.Fatalf("another domain %d", r.status)
	}
	delete(h.policy.deny, "cloudsearch:document "+arn+"movies")

	h.policy.deny["cloudsearch:search"] = true
	if r := h.find(books, "q=alpha"); r.status != 403 {
		t.Fatalf("denied search %d", r.status)
	}
	if r := h.upload(books, csBatch(csDelete("b"))); r.status != 200 {
		t.Fatalf("upload is not a search action %d", r.status)
	}
	// Authorization precedes disclosure: a denied caller cannot tell a stale or
	// unknown endpoint from a real one.
	for _, path := range []string{"/_cloudsearch/us-east-1/movies/99/search/2013-01-01/search", "/_cloudsearch/us-east-1/nothing/1/search/2013-01-01/search", movies.search + "/2013-01-01/search"} {
		if r := h.csData("GET", "us-east-1", path, "q=alpha", "", ""); r.status != 403 {
			t.Fatalf("%s: %d", path, r.status)
		}
	}
	delete(h.policy.deny, "cloudsearch:search")
	h.policy.err = fmt.Errorf("policy store down")
	if r := h.find(movies, "q=alpha"); r.status != 500 {
		t.Fatalf("authorization failure %d", r.status)
	}
	h.policy.err = nil
	_ = before
	if r := h.csData("GET", "us-east-1", "/_cloudsearch/us-east-1/movies/99/search/2013-01-01/search", "q=alpha", "", ""); r.status != 404 {
		t.Fatalf("a stale endpoint %d", r.status)
	}
	if last := h.policy.calls[len(h.policy.calls)-1]; last != "simulator-admin cloudsearch:search "+arn+"movies" {
		t.Fatalf("authorization was %q", last)
	}
}

func TestCloudSearchRecreatedDomainStartsEmptyAndOldEndpointsFail(t *testing.T) {
	h := newHarness(t, cloudSearch)
	h.cs("CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
	h.cs("DefineIndexField", csFieldPairs("title")...).result(t, "DefineIndexField")
	old := h.csDeploy("us-east-1", "movies")
	h.mustUpload(old, csBatch(csAdd("m", map[string]any{"title": "alpha"})))

	deleted := h.cs("DeleteDomain", "DomainName", "movies").result(t, "DeleteDomain").get("DomainStatus")
	if deleted.get("Deleted").text != "true" || deleted.get("RequiresIndexDocuments").text != "false" || deleted.get("DocService") != nil {
		t.Fatalf("deleted %v", deleted)
	}
	var left int
	for _, table := range []string{"aws_cloudsearch_fields", "aws_cloudsearch_indexed", "aws_cloudsearch_documents"} {
		var n int
		if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		left += n
	}
	if left != 0 {
		t.Fatalf("%d index rows outlived the domain", left)
	}
	if r := h.find(old, "q=alpha"); r.status != 404 {
		t.Fatalf("deleted domain %d", r.status)
	}
	h.cs("CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
	if all := h.cs("DescribeIndexFields", "DomainName", "movies").result(t, "DescribeIndexFields").get("IndexFields").all("member"); len(all) != 0 {
		t.Fatal("the recreated domain inherited fields")
	}
	h.cs("DefineIndexField", csFieldPairs("title")...).result(t, "DefineIndexField")
	fresh := h.csDeploy("us-east-1", "movies")
	if fresh == old {
		t.Fatal("a recreated domain reuses its endpoint")
	}
	if r := h.find(old, "q=alpha"); r.status != 404 {
		t.Fatalf("the endpoint of the earlier domain %d", r.status)
	}
	if r := h.upload(old, csBatch(csAdd("x", map[string]any{"title": "x"}))); r.status != 404 {
		t.Fatalf("upload to the earlier domain %d", r.status)
	}
	if found, _ := csHitIDs(t, h.find(fresh, "q=alpha")); found != 0 {
		t.Fatal("the recreated domain inherited documents")
	}
}

func TestCloudSearchStateSurvivesRestartAndLegacyRowsStillLoad(t *testing.T) {
	h := newHarness(t, cloudSearch)
	h.cs("CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
	h.cs("DefineIndexField", csFieldPairs("title")...).result(t, "DefineIndexField")
	ep := h.csDeploy("us-east-1", "movies")
	h.cs("DefineIndexField", csFieldPairs("later")...).result(t, "DefineIndexField")
	h.mustUpload(ep, csBatch(csAdd("m", map[string]any{"title": "alpha"})))

	restart := func() {
		engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{cloudSearch})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
	}
	restart()
	if found, ids := csHitIDs(t, h.find(ep, "q=alpha")); found != 1 || ids[0] != "m" {
		t.Fatalf("after restart %v", ids)
	}
	if d := h.csDomain("us-east-1", "movies"); d.get("RequiresIndexDocuments").text != "true" || d.get("DocService", "Endpoint").text == "" {
		t.Fatalf("after restart %v", d)
	}
	if deployed := h.cs("DescribeIndexFields", "DomainName", "movies", "Deployed", "true").result(t, "DescribeIndexFields").get("IndexFields").all("member"); len(deployed) != 1 {
		t.Fatalf("deployed after restart %d", len(deployed))
	}

	// A database written by the release before this one has the domain row and
	// none of the index tables; start-up and every operation must accept it.
	for _, statement := range []string{"DROP TRIGGER aws_cloudsearch_domain_removed", "DROP TABLE aws_cloudsearch_fields", "DROP TABLE aws_cloudsearch_indexed", "DROP TABLE aws_cloudsearch_documents"} {
		if _, err := h.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	restart()
	legacy := h.csDomain("us-east-1", "movies")
	if legacy.get("RequiresIndexDocuments").text != "false" || legacy.get("DocService") != nil || legacy.get("DomainId").text != "000000000000/movies" {
		t.Fatalf("legacy domain %v", legacy)
	}
	h.cs("DefineIndexField", csFieldPairs("title")...).result(t, "DefineIndexField")
	deployed := h.csDeploy("us-east-1", "movies")
	if r := h.upload(deployed, csBatch(csAdd("m", map[string]any{"title": "alpha"}))); r.status != 200 {
		t.Fatalf("legacy domain upload %d %s", r.status, r.raw)
	}
	h.cs("DeleteDomain", "DomainName", "movies").result(t, "DeleteDomain")
}

func TestCloudSearchConcurrentRequestsNeverFail(t *testing.T) {
	h := newHarness(t, cloudSearch)
	h.cs("CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
	h.cs("DefineIndexField", csFieldPairs("title")...).result(t, "DefineIndexField")
	ep := h.csDeploy("us-east-1", "movies")
	var wg sync.WaitGroup
	failures := make(chan string, 64)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 4 {
			case 0:
				if r := h.csQuery("us-east-1", "DefineIndexField", csFieldPairs("title", "ReturnEnabled", strconv.FormatBool(i%8 == 0))...); r.status != 200 {
					failures <- r.raw
				}
			case 1:
				if r := h.csQuery("us-east-1", "IndexDocuments", "DomainName", "movies"); r.status != 200 {
					failures <- r.raw
				}
			case 2:
				if r := h.upload(ep, csBatch(csAdd(fmt.Sprint("d", i), map[string]any{"title": "alpha"}))); r.status != 200 {
					failures <- r.raw
				}
			default:
				if r := h.find(ep, "q=alpha"); r.status != 200 {
					failures <- r.raw
				}
			}
		}(i)
	}
	wg.Wait()
	close(failures)
	for raw := range failures {
		t.Fatalf("concurrent request failed: %s", raw)
	}
}

func TestCloudSearchStorageFaultsLeaveNoPartialWrite(t *testing.T) {
	for name, operate := range map[string]func(*harness) error{
		"DefineIndexField": func(h *harness) error {
			return csFailure(h.csQuery("us-east-1", "DefineIndexField", csFieldPairs("plot")...))
		},
		"DeleteIndexField": func(h *harness) error {
			return csFailure(h.csQuery("us-east-1", "DeleteIndexField", "DomainName", "movies", "IndexFieldName", "title"))
		},
		"IndexDocuments": func(h *harness) error {
			return csFailure(h.csQuery("us-east-1", "IndexDocuments", "DomainName", "movies"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := newHarnessOn(t, db)
				h.csQuery("us-east-1", "CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
				h.csQuery("us-east-1", "DefineIndexField", csFieldPairs("title")...).result(t, "DefineIndexField")
				if name != "DefineIndexField" {
					h.csQuery("us-east-1", "IndexDocuments", "DomainName", "movies").result(t, "IndexDocuments")
				}
				if name == "IndexDocuments" {
					h.csQuery("us-east-1", "DefineIndexField", csFieldPairs("plot")...).result(t, "DefineIndexField")
				}
				return func(context.Context) error { return operate(h) }
			}
			sweepFaultsMode(t, faultAtomic, setup)
			sweepFaultsMode(t, faultRecover, setup)
		})
	}
	t.Run("UploadDocuments", func(t *testing.T) {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			h := newHarnessOn(t, db)
			h.csQuery("us-east-1", "CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
			h.csQuery("us-east-1", "DefineIndexField", csFieldPairs("title")...).result(t, "DefineIndexField")
			ep := h.csDeploy("us-east-1", "movies")
			return func(context.Context) error {
				r := h.upload(ep, csBatch(csAdd("a", map[string]any{"title": "x"}), csDelete("b"), csAdd("c", map[string]any{"title": "y"})))
				if r.status != 200 {
					return fmt.Errorf("status %d", r.status)
				}
				return nil
			}
		}
		sweepFaultsMode(t, faultAtomic, setup)
		sweepFaultsMode(t, faultRecover, setup)
	})
	t.Run("Search", func(t *testing.T) {
		sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
			h := newHarnessOn(t, db)
			h.csQuery("us-east-1", "CreateDomain", "DomainName", "movies").result(t, "CreateDomain")
			h.csQuery("us-east-1", "DefineIndexField", csFieldPairs("title")...).result(t, "DefineIndexField")
			ep := h.csDeploy("us-east-1", "movies")
			h.upload(ep, csBatch(csAdd("a", map[string]any{"title": "x"})))
			return func(context.Context) error {
				if r := h.find(ep, "q=x"); r.status != 200 {
					return fmt.Errorf("status %d", r.status)
				}
				return nil
			}
		})
	})
}

func csFailure(r queryReply) error {
	if r.status != 200 {
		return fmt.Errorf("status %d %s", r.status, r.raw)
	}
	return nil
}

// newHarnessOn serves CloudSearch from an already open database.
func newHarnessOn(t *testing.T, db *sql.DB) *harness {
	t.Helper()
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)}
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{cloudSearch})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	return h
}

func (h *harness) mustUpload(ep csEndpoints, body string) {
	h.t.Helper()
	if r := h.upload(ep, body); r.status != 200 {
		h.t.Fatalf("upload %d %s", r.status, r.raw)
	}
}
