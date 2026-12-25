package search

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
)

const (
	api        = "?api-version=" + APIVersion
	management = "2026-11-01"
	hotels     = "/svc-1/indexes('hotels')"
	fields     = `{"name":"id","type":"Edm.String","key":true},
 {"name":"name","type":"Edm.String"},
 {"name":"description","type":"Edm.String","filterable":false,"sortable":false,"facetable":false},
 {"name":"category","type":"Edm.String","searchable":false,"normalizer":"lowercase"},
 {"name":"tags","type":"Collection(Edm.String)"},
 {"name":"rating","type":"Edm.Double"},
 {"name":"rooms","type":"Edm.Int32"},
 {"name":"open","type":"Edm.Boolean"},
 {"name":"built","type":"Edm.DateTimeOffset"},
 {"name":"place","type":"Edm.GeographyPoint"},
 {"name":"secret","type":"Edm.String","retrievable":false},
 {"name":"address","type":"Edm.ComplexType","fields":[{"name":"city","type":"Edm.String"},{"name":"code","type":"Edm.String","retrievable":false}]},
 {"name":"offers","type":"Collection(Edm.ComplexType)","fields":[{"name":"kind","type":"Edm.String"},{"name":"price","type":"Edm.Double"}]}`
)

func newHost(t *testing.T) *datatest.Host {
	t.Helper()
	h := datatest.New(t, ResourceType, func(db *sql.DB, cfg dataplane.Config) (http.Handler, error) { return New(db, cfg) })
	h.Resource(management, "svc-1", service(nil))
	return h
}

func service(properties map[string]any) map[string]any {
	return map[string]any{"location": "eastus", "sku": map[string]any{"name": "basic"}, "properties": properties}
}

func definitionOf(name, fields, more string) string {
	return `{"name":"` + name + `","fields":[` + fields + `]` + more + `}`
}

// newHotels has the index hotels with five documents.
func newHotels(t *testing.T) *datatest.Host {
	t.Helper()
	h := newHost(t)
	h.Want("POST /svc-1/indexes"+api, definitionOf("hotels", fields, `,"suggesters":[{"name":"sg","searchMode":"analyzingInfixMatching","sourceFields":["name","tags"]}],
 "scoringProfiles":[{"name":"byName","text":{"weights":{"name":50}}}]`), 201)
	h.Want("POST "+hotels+"/docs/search.index"+api, `{"value":[
 {"id":"1","name":"Purple Palace","description":"A quiet hotel near the river. The pool is warm! Breakfast is free.","category":"Budget","tags":["pool","view"],"rating":4.5,"rooms":10,"open":true,
  "built":"2020-02-10T00:00:00Z","place":{"type":"Point","coordinates":[139.7,35.7]},"secret":"x","address":{"city":"Tokyo","code":"100"},"offers":[{"kind":"single","price":80},{"kind":"suite","price":300}]},
 {"id":"2","name":"River Inn","description":"The river river river runs by. No pool here.","category":"budget","tags":["view"],"rating":3,"rooms":200,"open":false,
  "built":"2020-08-01T00:00:00Z","place":{"type":"Point","coordinates":[135.5,34.7]},"address":{"city":"Osaka"},"offers":[{"kind":"suite","price":90}]},
 {"id":"3","name":"Purple Hotel","description":"Near the station, a hotel with a warm pool.","category":"Luxury","tags":[],"rating":5,"rooms":35,"open":true,"built":"2021-01-01T00:00:00+09:00"},
 {"id":"4","name":"Old Mill","description":"A mill.","category":null,"rooms":35,"open":null},
 {"id":"5","name":"Pure Air Lodge","description":"Mountain lodge.","category":"Lodge","tags":["pool party"],"rating":2.5,"rooms":8}]}`, 200)
	return h
}

// keys sends a search and returns the keys of its results, in their order.
func keys(t *testing.T, h *datatest.Host, body string) string {
	t.Helper()
	var out struct {
		Value []struct{ ID string }
	}
	w := h.Want("POST "+hotels+"/docs/search.post.search"+api, body, 200)
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	list := []string{}
	for _, item := range out.Value {
		list = append(list, item.ID)
	}
	return strings.Join(list, " ")
}

func bodyOf(t *testing.T, members map[string]any) string {
	t.Helper()
	data, err := json.Marshal(members)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestIndexes(t *testing.T) {
	h := newHotels(t)
	const path = "/svc-1/indexes('small')" + api
	field := `{"name":"id","type":"Edm.String","key":true}`
	created := h.Want("PUT "+path, definitionOf("small", field, ""), 201, `"analyzers":[]`, `"scoringProfiles":[]`, `"k1":1.2`)
	etag := created.Header().Get("ETag")
	h.Want("POST /svc-1/indexes"+api, definitionOf("small", field, ""), 409)
	datatest.Check(t, "old ETag", h.Call("PUT "+path, definitionOf("small", field, ""), `If-Match: "0x1"`), 412)
	datatest.Check(t, "must be new", h.Call("PUT "+path, definitionOf("small", field, ""), "If-None-Match: *"), 412)
	datatest.Check(t, "same ETag", h.Call("PUT "+path, definitionOf("small", field+`,{"name":"later","type":"Edm.String"}`, ""), "If-Match: "+etag), 200)
	for what, body := range map[string]string{
		"a field is gone":         definitionOf("small", field, ""),
		"a type changed":          definitionOf("small", field+`,{"name":"later","type":"Edm.Int32"}`, ""),
		"k1 changed":              definitionOf("small", field+`,{"name":"later","type":"Edm.String"}`, `,"similarity":{"@odata.type":"#Microsoft.Azure.Search.BM25Similarity","k1":2}`),
		"a language":              definitionOf("small", field+`,{"name":"later","type":"Edm.String"},{"name":"ja","type":"Edm.String","analyzer":"ja.lucene"}`, ""),
		"a vector":                definitionOf("small", field+`,{"name":"later","type":"Edm.String"},{"name":"v","type":"Collection(Edm.Single)","dimensions":3}`, ""),
		"another name":            definitionOf("other", field, ""),
		"no key":                  definitionOf("small", `{"name":"id","type":"Edm.String"}`, ""),
		"CORS":                    definitionOf("small", field+`,{"name":"later","type":"Edm.String"}`, `,"corsOptions":{"allowedOrigins":["*"]}`),
		"a filter as a tokenizer": definitionOf("small", field+`,{"name":"later","type":"Edm.String"}`, `,"tokenizers":[{"@odata.type":"#Microsoft.Azure.Search.LengthTokenFilter","name":"x"}]`),
	} {
		datatest.Check(t, what, h.Call("PUT "+path, body), 400)
	}
	h.Want("PUT "+path+"&allowIndexDowntime=true", definitionOf("small", field+`,{"name":"later","type":"Edm.String"}`, `,"similarity":{"@odata.type":"#Microsoft.Azure.Search.BM25Similarity","k1":2}`), 200, `"k1":2`)
	h.Want("PUT "+path, definitionOf("small", field+`,{"name":"later","type":"Edm.String"}`, ""), 200, `"k1":2`)
	h.Want("GET /svc-1/indexes"+api+"&$select=name&search=ho", "", 200, `{"name":"hotels"}]`)
	h.Want("GET "+hotels+"/search.stats"+api, "", 200, `"documentCount":5`)
	h.Want("GET /svc-1/servicestats"+api, "", 200, `"documentCount":{"quota":30000,"usage":5}`, `"indexesCount":{"quota":3,"usage":2}`)
	h.Want("POST /svc-1/indexes"+api, definitionOf("third", field, ""), 201)
	h.Want("POST /svc-1/indexes"+api, definitionOf("fourth", field, ""), 429)
	h.Want("DELETE "+path, "", 204)
	h.Want("DELETE "+path, "", 404)
	h.Want("GET /svc-1/indexers"+api, "", 501)
	h.Want("GET /svc-1/indexes?api-version=2024-07-01", "", 400)
}

func TestDocuments(t *testing.T) {
	h := newHotels(t)
	const batch = "POST " + hotels + "/docs/search.index" + api
	h.Want(batch, `{"value":[
 {"@search.action":"merge","id":"1","rating":1,"tags":["new"],"address":{"city":"Kyoto"}},
 {"@search.action":"merge","id":"9","rating":1},
 {"@search.action":"mergeOrUpload","id":"6","name":"Six"},
 {"id":"2","none":[{"x":1}],"rooms":"x","@search.action":"delete"},
 {"@search.action":"delete","id":"none"}]}`, 207,
		`"key":"1","status":true,"statusCode":200`, `"errorMessage":"Document not found.","key":"9","status":false,"statusCode":404`, `"statusCode":201`, `"key":"2","status":true,"statusCode":200`, `"key":"none","status":true`)
	h.Restart()
	// What the merge did not name stays, also in a complex field.
	h.Want("GET "+hotels+"/docs('1')"+api, "", 200, `"name":"Purple Palace"`, `"tags":["new"]`, `"rating":1`, `"built":"2020-02-10T00:00:00Z"`, `"address":{"city":"Kyoto"}`, `"price":80`)
	h.Want("GET "+hotels+"/docs('6')"+api+"&$select=id,tags,rating", "", 200, `"id":"6","tags":[],"rating":null}`)
	h.Want("GET "+hotels+"/docs('2')"+api, "", 404)
	h.Want("GET "+hotels+"/docs/$count"+api, "", 200, "5")
	if got := keys(t, h, `{"filter":"address/code eq '100'"}`); got != "1" {
		t.Fatalf("the merge lost a field that is not retrievable: %s", got)
	}
	for what, body := range map[string]string{
		"unknown field":  `{"value":[{"id":"7","none":1}]}`,
		"wrong type":     `{"value":[{"id":"7","rooms":1.5}]}`,
		"null in a list": `{"value":[{"id":"7","tags":[null]}]}`,
		"wrong key":      `{"value":[{"id":"_7"}]}`,
		"no key":         `{"value":[{"name":"x"}]}`,
		"repeated":       `{"value":[{"id":"7","rooms":1,"rooms":2}]}`,
		"empty":          `{"value":[]}`,
	} {
		datatest.Check(t, what, h.Call(batch, body), 400)
	}
	h.Want(batch, `{"value":[{"id":"7","name":"`+strings.Repeat("x", maxTerm+1)+`"},{"id":"8"}]}`, 207, `"key":"7","status":false,"statusCode":400`, `"key":"8","status":true,"statusCode":201`)
	h.Want("POST /svc-1/indexes"+api, definitionOf("grams", `{"name":"id","type":"Edm.String","key":true},{"name":"text","type":"Edm.String","analyzer":"all"}`,
		`,"analyzers":[{"@odata.type":"#Microsoft.Azure.Search.CustomAnalyzer","name":"all","tokenizer":"all"}],"tokenizers":[{"@odata.type":"#Microsoft.Azure.Search.NGramTokenizer","name":"all","minGram":1,"maxGram":300}]`), 201)
	h.Want("POST /svc-1/indexes('grams')/docs/search.index"+api, `{"value":[{"id":"1","text":"`+strings.Repeat("a", 5000)+`"},{"id":"2","text":"a"}]}`, 207, `"key":"1","status":false,"statusCode":400`, `"key":"2","status":true,"statusCode":201`)
}

func TestSearch(t *testing.T) {
	h := newHotels(t)
	for _, c := range []struct{ text, more, want string }{
		// The simple syntax.
		{"", "", "1 2 3 4 5"},
		{"warm pool", "searchFields=name,description", "3 1 2"},
		{"warm pool", "searchFields=description;searchMode=all", "3 1"},
		{"warm + river", "searchFields=description", "1"},
		{`"warm pool"`, "", "3"},
		{"pur*", "searchFields=name", "1 3 5"},
		{"Pur*", "searchFields=name", ""},
		{"pool -warm", "searchMode=all;searchFields=description", "2"},
		{"(mill | station) + near", "searchFields=description", "3"},
		{"nothing", "", ""},
		// The full syntax.
		{"name:purple AND NOT hotel", "queryType=full;searchFields=name", "1"},
		{"river^0.01 mill", "queryType=full;searchFields=description", "4 2 1"},
		{`"hotel river"~2`, "queryType=full;searchFields=description", "1"},
		{`"hotel river"~1`, "queryType=full;searchFields=description", ""},
		{"PURPEL~1", "queryType=full;searchFields=name", "1 3"},
		{"/pur(pl)?e/", "queryType=full;searchFields=name", "1 3 5"},
		{"offers/kind:suite", "queryType=full", "2 1"},
		// Filters.
		{"", "filter=rating gt 2.5 and rooms lt 100", "1 3"},
		{"", "filter=rating le 3 or category eq null", "2 4 5"},
		{"", "filter=not (rating gt 2.5)", "4 5"},
		{"", "filter=category eq 'BUDGET'", "1 2"},
		{"", "filter=open", "1 3"},
		{"", "filter=open eq false", "2"},
		{"", "filter=tags/any(t: t eq 'view')", "1 2"},
		{"", "filter=tags/any()", "1 2 5"},
		{"", "filter=not tags/any(t: search.in(t, 'pool, view'))", "3 4 5"},
		{"", "filter=tags/any(t: search.in(t, 'pool party|x', '|'))", "5"},
		{"", "filter=offers/any(o: o/kind eq 'suite' and o/price lt 100)", "2"},
		{"", "filter=offers/all(o: o/price ge 90)", "2 3 4 5"},
		{"", "filter=built ge 2020-12-31T15:00:00Z", "3"},
		{"", "filter=geo.distance(place, geography'POINT(139.7 35.6)') le 12", "1"},
		{"", "filter=search.ismatch('river', 'description') and rooms gt 100", "2"},
		{"", "filter=search.ismatchscoring('river', 'description')", "2 1"},
		// The order: null is first, and without a point is the farthest.
		{"", "orderby=rating", "4 5 2 1 3"},
		{"", "orderby=rooms desc, name desc", "2 3 4 1 5"},
		{"", "orderby=geo.distance(place, geography'POINT(135 34)')", "2 1 3 4 5"},
		{"river", "orderby=search.score() asc;searchFields=description", "1 2"},
	} {
		body := map[string]any{"search": c.text}
		for part := range strings.SplitSeq(c.more, ";") {
			if name, value, ok := strings.Cut(part, "="); ok {
				body[name] = value
			}
		}
		if got := keys(t, h, bodyOf(t, body)); got != c.want {
			t.Errorf("%s with %s: %s, want %s", c.text, c.more, got, c.want)
		}
	}
	for _, body := range []string{
		`{"filter":"description eq 'x'"}`, `{"filter":"rating eq 'x'"}`, `{"filter":"name gt 'x'"}`, `{"filter":"tags eq 'x'"}`, `{"filter":"tags/any(t: t ne 'x')"}`, `{"filter":"rating eq 1 and"}`,
		`{"filter":"` + strings.Repeat("(", maxDepth+1) + `"}`, `{"orderby":"tags"}`, `{"orderby":"description"}`, `{"select":"secret"}`, `{"searchFields":"rooms"}`, `{"highlight":"rooms"}`, `{"skip":100001}`,
		`{"queryType":"semantic"}`, `{"vectorQueries":[{"kind":"vector"}]}`, `{"queryType":"full","search":"\"open"}`, `{"queryType":"full","search":"/a&b/"}`, `{"queryType":"full","search":"/(abcdefghijklmno){1000}/"}`, `{"scoringProfile":"none"}`, `{"none":1}`,
		`{"facets":["place"]}`, `{"facets":["rooms,interval:10,count:3"]}`, `{"facets":["rooms,values:5|2"]}`,
	} {
		h.Want("POST "+hotels+"/docs/search.post.search"+api, body, 400, `"code":"InvalidRequestParameter"`)
	}
}

// The score is the published formula of BM25 with the logarithm of Apache
// Lucene, times the weight of the field.
func TestScore(t *testing.T) {
	h := newHotels(t)
	// "purple" is in 2 of 5 names. Their lengths are 2, 2, 2, 2 and 3 terms.
	want := math.Log(1+(5-2+0.5)/(2+0.5)) * 2.2 / (1 + 1.2*(1-0.75+0.75*2/2.2))
	for body, weight := range map[string]float64{`{"search":"purple","searchFields":"name"}`: 1, `{"search":"purple","searchFields":"name","scoringProfile":"byName"}`: 50,
		`{"search":"name:purple^2","queryType":"full"}`: 2} {
		var out struct{ Value []map[string]any }
		if err := json.Unmarshal(h.Want("POST "+hotels+"/docs/search.post.search"+api, body, 200).Body.Bytes(), &out); err != nil || len(out.Value) != 2 {
			t.Fatal(err, out)
		}
		if got, _ := out.Value[0]["@search.score"].(float64); math.Abs(got-want*weight) > 1e-9 {
			t.Errorf("%s: %v, want %v", body, got, want*weight)
		}
	}
}

func TestSearchResults(t *testing.T) {
	h := newHotels(t)
	const post = "POST " + hotels + "/docs/search.post.search" + api
	h.Want(post, `{"search":"warm pool","searchFields":"description","highlight":"description-1","highlightPreTag":"<b>","highlightPostTag":"</b>","select":"id,address/city","top":2}`, 200,
		`"@search.highlights":{"description":["Near the station, a hotel with a \u003cb\u003ewarm\u003c/b\u003e \u003cb\u003epool\u003c/b\u003e."]},"id":"3","address":null}`,
		`"@search.highlights":{"description":["The \u003cb\u003epool\u003c/b\u003e is \u003cb\u003ewarm\u003c/b\u003e!"]},"id":"1","address":{"city":"Tokyo"}}`)
	w := h.Want(post, `{"count":true,"facets":["category","tags,sort:value,count:1","rooms,values:10|35","rooms,interval:100","built,interval:year,timeoffset:+09:00"]}`, 400)
	datatest.Check(t, "a field twice", w, 400, "named twice")
	h.Want(post, `{"count":true,"facets":["category","tags,sort:value,count:1","rooms,values:10|35","built,interval:quarter,timeoffset:+09:00"],"top":0}`, 200, `"@odata.count":5`,
		`"built":[{"count":1,"value":"2019-12-31T15:00:00Z"},{"count":1,"value":"2020-06-30T15:00:00Z"},{"count":1,"value":"2020-12-31T15:00:00Z"}]`,
		`"category":[{"count":2,"value":"budget"},{"count":1,"value":"lodge"},{"count":1,"value":"luxury"}]`,
		`"rooms":[{"count":1,"to":10},{"count":1,"from":10,"to":35},{"count":3,"from":35}]`, `"tags":[{"count":1,"value":"pool"}]`, `"value":[]`)
	h.Want(post, `{"facets":["rooms,interval:100"]}`, 200, `"rooms":[{"count":4,"value":0},{"count":1,"value":200}]`)
	// The GET form is the same search.
	h.Want("GET "+hotels+"/docs"+api+"&search=pool&searchFields=description&$filter=rooms%20gt%2020&$orderby=rooms&$top=1&$count=true&facet=open", "", 200, `"@odata.count":2`, `"id":"3"`)

	var batch []string
	for i := range 60 {
		batch = append(batch, fmt.Sprintf(`{"id":"n%02d"}`, i))
	}
	h.Want("POST "+hotels+"/docs/search.index"+api, `{"value":[`+strings.Join(batch, ",")+`]}`, 200)
	var page struct {
		Link string          `json:"@odata.nextLink"`
		Next json.RawMessage `json:"@search.nextPageParameters"`
	}
	if err := json.Unmarshal(h.Want(post, `{"search":"*"}`, 200).Body.Bytes(), &page); err != nil || page.Link != "https://svc-1.search.windows.net/indexes('hotels')/docs/search.post.search?api-version="+APIVersion {
		t.Fatal(err, page.Link)
	}
	if got := strings.Fields(keys(t, h, string(page.Next))); len(got) != 15 || got[0] != "n45" {
		t.Fatalf("the second page: %v", got)
	}
}

func TestJapanese(t *testing.T) {
	h := newHost(t)
	h.Want("POST /svc-1/indexes"+api, definitionOf("hotels", `{"name":"id","type":"Edm.String","key":true},{"name":"text","type":"Edm.String","analyzer":"ja"}`,
		`,"analyzers":[{"@odata.type":"#Microsoft.Azure.Search.CustomAnalyzer","name":"ja","tokenizer":"standard_v2","tokenFilters":["cjk_width","lowercase","cjk_bigram"]}]`), 201)
	h.Want("POST "+hotels+"/search.analyze"+api, `{"text":"東京都のﾎﾃﾙ𠮷 ＡＢＣ","analyzer":"ja"}`, 200,
		`{"endOffset":2,"position":0,"startOffset":0,"token":"東京"},{"endOffset":3,"position":1,"startOffset":1,"token":"京都"}`, `"token":"都の"`, `"token":"ホテ"`, `"token":"abc"`)
	h.Want("POST "+hotels+"/search.analyze"+api, `{"text":"𠮷 a","tokenizer":"whitespace","tokenFilters":["uppercase"]}`, 200, `{"endOffset":2,"position":0,"startOffset":0`, `{"endOffset":4,"position":1,"startOffset":3,"token":"A"}`)
	h.Want("POST "+hotels+"/docs/search.index"+api, `{"value":[{"id":"1","text":"東京都の静かなホテル。朝食は無料です。"},{"id":"2","text":"京都のホテル"},{"id":"3","text":"東の都"}]}`, 200)
	for text, want := range map[string]string{"京都": "2 1", `\"東京都\"`: "1", "ﾎﾃﾙ": "2 1", "朝食": "1"} {
		if got := keys(t, h, `{"search":"`+text+`"}`); got != want {
			t.Errorf("%s: %s, want %s", text, got, want)
		}
	}
	h.Want("POST "+hotels+"/docs/search.post.search"+api, `{"search":"\"東京都\"","highlight":"text"}`, 200, `["\u003cem\u003e東京都\u003c/em\u003eの静かなホテル。"]`)
}

func TestSuggestions(t *testing.T) {
	h := newHotels(t)
	const suggest, complete = "POST " + hotels + "/docs/search.post.suggest" + api, "POST " + hotels + "/docs/search.post.autocomplete" + api
	h.Want(suggest, `{"search":"pur","suggesterName":"sg","highlightPreTag":"[","highlightPostTag":"]","filter":"rooms lt 20","select":"id,rooms"}`, 200,
		`"value":[{"@search.text":"[Pur]ple Palace","id":"1","rooms":10},{"@search.text":"[Pur]e Air Lodge","id":"5","rooms":8}]`)
	h.Want(suggest, `{"search":"hotel purp","suggesterName":"sg"}`, 200, `"value":[{"@search.text":"Purple Hotel","id":"3"}]`)
	h.Want(suggest, `{"search":"parple","suggesterName":"sg"}`, 200, `"value":[]`)
	h.Want(suggest, `{"search":"parple","suggesterName":"sg","fuzzy":true}`, 200, `"id":"1"`, `"id":"3"`)
	h.Want("GET "+hotels+"/docs/search.suggest"+api+"&search=inn&suggesterName=sg&$top=1", "", 200, `"@search.text":"River Inn"`)
	h.Want(complete, `{"search":"quiet pu","suggesterName":"sg","highlightPreTag":"[","highlightPostTag":"]"}`, 200, `[{"queryPlusText":"quiet [purple]","text":"purple"},{"queryPlusText":"quiet [pure]","text":"pure"}]`)
	h.Want(complete, `{"search":"pur","suggesterName":"sg","autocompleteMode":"twoTerms"}`, 200, `"text":"pure air"`, `"text":"purple hotel"`, `"text":"purple palace"`)
	h.Want(complete, `{"search":"purple h","suggesterName":"sg","autocompleteMode":"oneTermWithContext"}`, 200, `[{"queryPlusText":"purple hotel","text":"purple hotel"}]`)
	h.Want(suggest, `{"search":"pur","suggesterName":"none"}`, 400)
	h.Want(suggest, `{"search":"pur","suggesterName":"sg","searchFields":"description"}`, 400)
	h.Want(complete, `{"search":"pur","suggesterName":"sg","filter":"search.ismatch('x')"}`, 400)
}

func TestSynonyms(t *testing.T) {
	h := newHotels(t)
	const with = `{"name":"later","type":"Edm.String","synonymMaps":["words"]}`
	h.Want("PUT "+hotels+api, definitionOf("hotels", fields+","+with, `,"suggesters":[{"name":"sg","searchMode":"analyzingInfixMatching","sourceFields":["name","tags"]}]`), 400)
	h.Want("PUT /svc-1/synonymmaps('words')"+api, `{"name":"words","format":"solr","synonyms":"usa, united states\nbig => large, huge"}`, 201)
	h.Want("PUT "+hotels+api, definitionOf("hotels", fields+","+with, `,"suggesters":[{"name":"sg","searchMode":"analyzingInfixMatching","sourceFields":["name","tags"]}]`), 200)
	h.Want("POST "+hotels+"/docs/search.index"+api, `{"value":[{"id":"a","later":"The United States"},{"id":"b","later":"USA"},{"id":"c","later":"a huge house"},{"id":"d","later":"big"},{"id":"e","later":"united we stand"}]}`, 200)
	for text, want := range map[string]string{"usa": "a b", "big": "c", "huge": "c"} {
		got := strings.Fields(keys(t, h, `{"search":"`+text+`"}`))
		slices.Sort(got)
		if strings.Join(got, " ") != want {
			t.Errorf("%s: %s, want %s", text, got, want)
		}
	}
	h.Want("GET /svc-1/synonymmaps"+api, "", 200, `"name":"words"`)
	h.Want("DELETE /svc-1/synonymmaps('words')"+api, "", 204)
	h.Want("POST "+hotels+"/docs/search.post.search"+api, `{"search":"usa","searchFields":"later"}`, 404)
	h.Want("POST "+hotels+"/docs/search.post.search"+api, `{"search":"pool","searchFields":"description"}`, 200)
}

// Work stops when the budget is spent, the client is gone, or others work.
func TestLimits(t *testing.T) {
	h := newHotels(t)
	const post = "POST " + hotels + "/docs/search.post.search" + api
	h.Want("POST "+hotels+"/docs/search.index"+api, `{"value":[{"id":"long","name":"`+strings.Repeat("x", 3000)+`"}]}`, 200)
	steps, made, wait, answer := maxSteps, maxMade, maxWait, maxResponse
	defer func() { maxSteps, maxMade, maxWait, maxResponse = steps, made, wait, answer }()
	maxSteps = 20000
	h.Want(post, `{"search":"/.*o.*o.*l.*/","queryType":"full"}`, 400, "RequestTooExpensive")
	maxSteps, maxMade = steps, 1500
	h.Want(post, `{"highlight":"description","search":"pool"}`, 400, "RequestTooExpensive")
	h.Want(post, `{"search":"none* none* none*"}`, 400, "RequestTooExpensive") // a part for each field
	maxMade = 3000
	h.Want(post, `{"select":"id"}`, 200)
	h.Want(post, `{"select":"id","orderby":"name"}`, 400, "RequestTooExpensive")
	maxMade, maxResponse = made, 3000
	h.Want(post, `{"select":"id"}`, 200)
	h.Want(post, `{"select":"name"}`, 400, "RequestTooExpensive")
	maxResponse = answer

	// A tag takes six times its memory as JSON. The request ends before that.
	h.Want("POST "+hotels+"/docs/search.index"+api, `{"value":[{"id":"long","name":"`+strings.Repeat("x ", 16000)+`"}]}`, 200)
	tags := `"search":"x","highlightPostTag":"<","highlightPreTag":"` + strings.Repeat("<", 999) + `"`
	for path, body := range map[string]string{post: `{"highlight":"name",` + tags + `}`, "POST " + hotels + "/docs/search.post.suggest" + api: `{"suggesterName":"sg",` + tags + `}`} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		h.Want(path, body, 400, "RequestTooExpensive")
		if runtime.ReadMemStats(&after); after.TotalAlloc-before.TotalAlloc > 64<<20 {
			t.Errorf("%s makes %d MiB", path, (after.TotalAlloc-before.TotalAlloc)>>20)
		}
	}

	b := newBudget(context.Background())
	if _, err := within(func() ([]token, error) { return grams(1, 300)(b, []token{{text: strings.Repeat("a", 5000)}}), nil }); err == nil {
		t.Error("n-grams have no limit")
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := within(func() (int, error) { newBudget(gone).work(1 << 20); return 0, nil }); err != context.Canceled {
		t.Errorf("work goes on without a client: %v", err)
	}

	maxWait = time.Millisecond
	handler := &Handler{working: make(chan struct{}, 1)}
	handler.working <- struct{}{}
	if _, err := (&request{Handler: handler, ctx: context.Background()}).work(func(*budget) (*response, error) { return nil, nil }); failureOf(err).status != 503 {
		t.Errorf("a third request does not wait: %v", err)
	}
}

func TestAccess(t *testing.T) {
	h := newHotels(t)
	h.Resource(management, "svc-2", service(nil))
	h.Want("GET /svc-2/indexes('hotels')"+api, "", 404)
	h.Want("GET /svc-9/indexes"+api, "", 404)
	datatest.Check(t, "a key", h.Call("GET /svc-1/indexes"+api, "", "api-key: x"), 403)
	h.Subject = "other"
	h.Want("GET /svc-1/indexes"+api, "", 403)
	h.Subject = ""
	h.Want("GET /svc-1/indexes"+api, "", 401)
	h.Subject = "owner"
	for _, closed := range []map[string]any{{"publicNetworkAccess": "Disabled"}, {"networkRuleSet": map[string]any{"ipRules": []any{map[string]any{"value": "192.0.2.1"}}}}} {
		h.Resource(management, "svc-1", service(closed))
		h.Want("GET /svc-1/indexes"+api, "", 403)
	}
	h.Delete(management, "svc-1")
	var rows int
	if err := h.DB().QueryRow("SELECT (SELECT count(*) FROM azure_search_indexes)+(SELECT count(*) FROM azure_search_documents)").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("%d rows outlive their service: %v", rows, err)
	}
}
