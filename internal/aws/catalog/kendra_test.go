package catalog

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

type kendraHarness struct{ *harness }

func newKendra(t *testing.T) kendraHarness {
	h := kendraHarness{newHarness(t, kendra)}
	h.now = time.Date(2026, 12, 11, 9, 30, 0, 456_000_000, time.UTC)
	return h
}

func (h kendraHarness) call(op string, input map[string]any) reply {
	h.t.Helper()
	return h.json1("kendra", op, input)
}

func (h kendraHarness) index(name string) string {
	h.t.Helper()
	r := h.call("CreateIndex", map[string]any{"Name": name, "RoleArn": "arn:aws:iam::000000000000:role/kendra"})
	expect(h.t, r, 200, "")
	return str(r.body["Id"])
}

func kendraDoc(id, title, text string) map[string]any {
	d := map[string]any{"Id": id, "ContentType": "PLAIN_TEXT", "Blob": base64.StdEncoding.EncodeToString([]byte(text))}
	if title != "" {
		d["Title"] = title
	}
	return d
}

func (h kendraHarness) put(index string, docs ...map[string]any) reply {
	h.t.Helper()
	list := make([]any, len(docs))
	for i, d := range docs {
		list[i] = d
	}
	return h.call("BatchPutDocument", map[string]any{"IndexId": index, "Documents": list})
}

func (h kendraHarness) count(index string) (int64, int64) {
	h.t.Helper()
	r := h.call("DescribeIndex", map[string]any{"Id": index})
	expect(h.t, r, 200, "")
	stats := r.body["IndexStatistics"].(map[string]any)["TextDocumentStatistics"].(map[string]any)
	docs, _ := stats["IndexedTextDocumentsCount"].(json.Number).Int64()
	bytes, _ := stats["IndexedTextBytes"].(json.Number).Int64()
	return docs, bytes
}

func resultIDs(r reply) []string {
	var ids []string
	items, _ := r.body["ResultItems"].([]any)
	for _, item := range items {
		ids = append(ids, str(item.(map[string]any)["DocumentId"]))
	}
	return ids
}

func TestKendraIngestsQueriesRetrievesAndDeletesDocuments(t *testing.T) {
	h := newKendra(t)
	index := h.index("handbook")
	expect(t, h.put(index,
		kendraDoc("vpn", "VPN setup", "Install the VPN client, then sign in with your badge number. The VPN client needs a restart after updates."),
		kendraDoc("leave", "Leave policy", "Request annual leave in the HR portal two weeks ahead."),
		kendraDoc("badge", "", "A lost badge is replaced at the front desk."),
	), 200, "")
	if docs, bytes := h.count(index); docs != 3 || bytes != int64(len("Install the VPN client, then sign in with your badge number. The VPN client needs a restart after updates.")+len("Request annual leave in the HR portal two weeks ahead.")+len("A lost badge is replaced at the front desk.")) {
		t.Fatalf("statistics %d documents %d bytes", docs, bytes)
	}
	q := h.call("Query", map[string]any{"IndexId": index, "QueryText": "vpn client"})
	expect(t, q, 200, "")
	if ids := resultIDs(q); strings.Join(ids, ",") != "vpn" {
		t.Fatalf("query vpn client: %v", ids)
	}
	if q.body["TotalNumberOfResults"] != json.Number("1") || len(str(q.body["QueryId"])) != 36 {
		t.Fatalf("query body %v", q.body)
	}
	item := q.body["ResultItems"].([]any)[0].(map[string]any)
	excerpt := item["DocumentExcerpt"].(map[string]any)
	text := str(excerpt["Text"])
	var marked []string
	for _, hl := range excerpt["Highlights"].([]any) {
		m := hl.(map[string]any)
		b, _ := m["BeginOffset"].(json.Number).Int64()
		e, _ := m["EndOffset"].(json.Number).Int64()
		marked = append(marked, text[b:e])
	}
	if strings.Join(marked, ",") != "VPN,client,VPN,client" || item["Type"] != "DOCUMENT" || item["Format"] != "TEXT" {
		t.Fatalf("excerpt %v highlights %v", excerpt, marked)
	}
	if title := item["DocumentTitle"].(map[string]any); title["Text"] != "VPN setup" {
		t.Fatalf("title %v", title)
	}
	if item["ScoreAttributes"].(map[string]any)["ScoreConfidence"] != "NOT_AVAILABLE" {
		t.Fatalf("score %v", item)
	}
	// The word "badge" is in two documents; the one where it weighs more ranks first.
	if ids := resultIDs(h.call("Query", map[string]any{"IndexId": index, "QueryText": "Badge"})); strings.Join(ids, ",") != "badge,vpn" {
		t.Fatalf("query badge: %v", ids)
	}
	if ids := resultIDs(h.call("Query", map[string]any{"IndexId": index, "QueryText": "payroll"})); len(ids) != 0 {
		t.Fatalf("query payroll: %v", ids)
	}
	if _, titled := h.call("Query", map[string]any{"IndexId": index, "QueryText": "front desk"}).body["ResultItems"].([]any)[0].(map[string]any)["DocumentTitle"]; titled {
		t.Fatal("a document without a title has a result title")
	}
	r := h.call("Retrieve", map[string]any{"IndexId": index, "QueryText": "annual leave"})
	expect(t, r, 200, "")
	passage := r.body["ResultItems"].([]any)[0].(map[string]any)
	if passage["DocumentId"] != "leave" || passage["Content"] != "Request annual leave in the HR portal two weeks ahead" || passage["DocumentTitle"] != "Leave policy" {
		t.Fatalf("retrieve %v", passage)
	}
	if _, total := r.body["TotalNumberOfResults"]; total {
		t.Fatal("Retrieve has no TotalNumberOfResults")
	}
	// Status, replacement and deletion.
	status := h.call("BatchGetDocumentStatus", map[string]any{"IndexId": index, "DocumentInfoList": []any{map[string]any{"DocumentId": "vpn"}, map[string]any{"DocumentId": "none"}}})
	expect(t, status, 200, "")
	list := status.body["DocumentStatusList"].([]any)
	if list[0].(map[string]any)["DocumentStatus"] != "INDEXED" || list[1].(map[string]any)["DocumentStatus"] != "NOT_FOUND" {
		t.Fatalf("status %v", status.body)
	}
	expect(t, h.put(index, kendraDoc("vpn", "VPN setup", "Use the payroll portal.")), 200, "")
	if ids := resultIDs(h.call("Query", map[string]any{"IndexId": index, "QueryText": "vpn client"})); strings.Join(ids, ",") != "" {
		t.Fatalf("replaced document still matches: %v", ids)
	}
	if docs, _ := h.count(index); docs != 3 {
		t.Fatalf("a replacement changed the count to %d", docs)
	}
	expect(t, h.call("BatchDeleteDocument", map[string]any{"IndexId": index, "DocumentIdList": []any{"vpn", "never"}}), 200, "")
	if ids := resultIDs(h.call("Query", map[string]any{"IndexId": index, "QueryText": "payroll"})); len(ids) != 0 {
		t.Fatalf("deleted document still matches: %v", ids)
	}
	if docs, _ := h.count(index); docs != 2 {
		t.Fatalf("after delete %d documents", docs)
	}
	// Deleting the index removes its documents.
	expect(t, h.call("DeleteIndex", map[string]any{"Id": index}), 200, "")
	var left int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_kendra_documents").Scan(&left); err != nil || left != 0 {
		t.Fatalf("documents left after DeleteIndex: %d %v", left, err)
	}
	expect(t, h.call("Query", map[string]any{"IndexId": index, "QueryText": "leave"}), 400, "ResourceNotFoundException")
}

func TestKendraQueryPagesAndBounds(t *testing.T) {
	h := newKendra(t)
	index := h.index("paged")
	for batch := 0; batch < 11; batch++ {
		var docs []map[string]any
		for i := 0; i < 10; i++ {
			n := batch*10 + i
			docs = append(docs, kendraDoc(fmt.Sprintf("d%03d", n), "", strings.Repeat("filler ", n)+"shared"))
		}
		expect(t, h.put(index, docs...), 200, "")
	}
	first := h.call("Query", map[string]any{"IndexId": index, "QueryText": "shared"})
	if ids := resultIDs(first); len(ids) != 10 || ids[0] != "d000" || first.body["TotalNumberOfResults"] != json.Number("100") {
		t.Fatalf("first page %v total %v", ids, first.body["TotalNumberOfResults"])
	}
	second := h.call("Query", map[string]any{"IndexId": index, "QueryText": "shared", "PageNumber": 2})
	if ids := resultIDs(second); len(ids) != 10 || ids[0] != "d010" {
		t.Fatalf("second page %v", ids)
	}
	big := h.call("Query", map[string]any{"IndexId": index, "QueryText": "shared", "PageSize": 500})
	if ids := resultIDs(big); len(ids) != 100 || ids[99] != "d099" {
		t.Fatalf("PageSize 500 returned %d", len(ids))
	}
	if ids := resultIDs(h.call("Query", map[string]any{"IndexId": index, "QueryText": "shared", "PageNumber": 11})); len(ids) != 0 {
		t.Fatalf("page past the 100 results: %v", ids)
	}
	if ids := resultIDs(h.call("Retrieve", map[string]any{"IndexId": index, "QueryText": "shared", "PageSize": 3, "PageNumber": 2})); strings.Join(ids, ",") != "d003,d004,d005" {
		t.Fatalf("retrieve page %v", ids)
	}
	for _, input := range []map[string]any{
		{"QueryText": "shared", "PageNumber": 0},
		{"QueryText": "shared", "PageSize": 0},
		{"QueryText": strings.Repeat("a", 1001)},
		{"QueryText": "   "},
		{},
		{"QueryText": "a\x00b"},
		{"QueryText": "shared", "QueryResultTypeFilter": "ANSWER"},
		{"QueryText": "shared", "AttributeFilter": map[string]any{"EqualsTo": map[string]any{"Key": "k", "Value": map[string]any{"StringValue": "v"}}}},
		{"QueryText": "shared", "UserContext": map[string]any{"UserId": "u"}},
		{"QueryText": "shared", "VisitorId": "v1"},
	} {
		input["IndexId"] = index
		expect(t, h.call("Query", input), 400, "ValidationException")
	}
	expect(t, h.call("Query", map[string]any{"IndexId": index, "QueryText": strings.Repeat("a", 1000)}), 200, "")
	if ids := resultIDs(h.call("Query", map[string]any{"IndexId": index, "QueryText": "shared", "QueryResultTypeFilter": "QUESTION_ANSWER"})); len(ids) != 0 {
		t.Fatalf("question answers without FAQs: %v", ids)
	}
	// Only the first 30 words of a query count.
	long := strings.Repeat("zzz ", 30) + "shared"
	if ids := resultIDs(h.call("Query", map[string]any{"IndexId": index, "QueryText": long})); len(ids) != 0 {
		t.Fatalf("a 31st query word was used: %v", ids)
	}
}

func TestKendraRetrieveSplitsPassages(t *testing.T) {
	h := newKendra(t)
	index := h.index("passages")
	words := make([]string, 450)
	for i := range words {
		words[i] = fmt.Sprintf("w%d", i)
	}
	words[420] = "needle"
	expect(t, h.put(index, kendraDoc("long", "Long", strings.Join(words, " "))), 200, "")
	r := h.call("Retrieve", map[string]any{"IndexId": index, "QueryText": "needle"})
	items := r.body["ResultItems"].([]any)
	if len(items) != 1 {
		t.Fatalf("passages %v", r.body)
	}
	content := str(items[0].(map[string]any)["Content"])
	if !strings.HasPrefix(content, "w400 ") || !strings.HasSuffix(content, " w449") || len(strings.Fields(content)) != 50 {
		t.Fatalf("third passage %q", content)
	}
	q := h.call("Query", map[string]any{"IndexId": index, "QueryText": "needle"})
	excerpt := str(q.body["ResultItems"].([]any)[0].(map[string]any)["DocumentExcerpt"].(map[string]any)["Text"])
	if fields := strings.Fields(excerpt); len(fields) != 40 || fields[0] != "w410" {
		t.Fatalf("excerpt %q", excerpt)
	}
}

func TestKendraRankingTiesAndLongText(t *testing.T) {
	h := newKendra(t)
	index := h.index("ties")
	// Equal scores keep ingestion order; a document with only one of two query words still matches.
	expect(t, h.put(index, kendraDoc("second-id", "", "printer toner"), kendraDoc("first-id", "", "printer toner"), kendraDoc("partial", "", "printer")), 200, "")
	if ids := resultIDs(h.call("Query", map[string]any{"IndexId": index, "QueryText": "toner printer"})); strings.Join(ids, ",") != "second-id,first-id,partial" {
		t.Fatalf("ties %v", ids)
	}
	// Passages of one document with equal scores keep their order.
	words := make([]string, 400)
	for i := range words {
		words[i] = fmt.Sprintf("p%d", i%200)
	}
	words[5], words[205] = "marker", "marker"
	expect(t, h.put(index, kendraDoc("twin", "", strings.Join(words, " "))), 200, "")
	passages := h.call("Retrieve", map[string]any{"IndexId": index, "QueryText": "marker"}).body["ResultItems"].([]any)
	if len(passages) != 2 || !strings.HasPrefix(str(passages[0].(map[string]any)["Content"]), "p0 ") || !strings.HasPrefix(str(passages[1].(map[string]any)["Content"]), "p0 ") ||
		str(passages[0].(map[string]any)["Id"]) == str(passages[1].(map[string]any)["Id"]) {
		t.Fatalf("passages %v", passages)
	}
	// A title and an excerpt are cut to the model's 2048 characters, highlights included.
	long := strings.Repeat("é", 3000)
	expect(t, h.put(index, kendraDoc("long", strings.Repeat("title ", 500)+"zebra", long+" zebra")), 200, "")
	item := h.call("Query", map[string]any{"IndexId": index, "QueryText": "title zebra"}).body["ResultItems"].([]any)[0].(map[string]any)
	title := item["DocumentTitle"].(map[string]any)
	if n := len([]rune(str(title["Text"]))); n > 2048 || n < 2040 || len(title["Highlights"].([]any)) != 341 {
		t.Fatalf("title %d runes, %d highlights", n, len(title["Highlights"].([]any)))
	}
	excerpt := item["DocumentExcerpt"].(map[string]any)
	if n := len([]rune(str(excerpt["Text"]))); n != 2048 || len(excerpt["Highlights"].([]any)) != 0 {
		t.Fatalf("excerpt %d runes, %d highlights", n, len(excerpt["Highlights"].([]any)))
	}
}
