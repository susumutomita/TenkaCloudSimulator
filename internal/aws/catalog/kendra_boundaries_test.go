package catalog

import (
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// kendraState is every stored Kendra row, for refusal checks.
func (h kendraHarness) state() string {
	h.t.Helper()
	var docs, rows string
	if err := h.db.QueryRow("SELECT ifnull(group_concat(index_arn||id||ifnull(title,'')||content||bytes||seq||indexed_ms,'|'),'') FROM (SELECT * FROM aws_kendra_documents ORDER BY index_arn,id)").Scan(&docs); err != nil {
		h.t.Fatal(err)
	}
	if err := h.db.QueryRow("SELECT ifnull(group_concat(arn||document||tags||generation,'|'),'') FROM (SELECT * FROM aws_catalog_resources WHERE service='kendra' ORDER BY seq)").Scan(&rows); err != nil {
		h.t.Fatal(err)
	}
	return docs + "#" + rows
}

func TestKendraRefusedBatchesStoreNothing(t *testing.T) {
	h := newKendra(t)
	index := h.index("strict")
	expect(t, h.put(index, kendraDoc("kept", "Kept", "original text")), 200, "")
	before := h.state()
	good := kendraDoc("new", "New", "fresh words")
	with := func(key string, value any) map[string]any {
		d := kendraDoc("bad", "Bad", "some words")
		if value == nil {
			delete(d, key)
		} else {
			d[key] = value
		}
		return d
	}
	raw := func(text string) map[string]any {
		return with("Blob", base64.StdEncoding.EncodeToString([]byte(text)))
	}
	for name, doc := range map[string]map[string]any{
		"html":             with("ContentType", "HTML"),
		"pdf":              with("ContentType", "PDF"),
		"no content type":  with("ContentType", nil),
		"no blob":          with("Blob", nil),
		"s3 path":          with("S3Path", map[string]any{"Bucket": "docs-bucket", "Key": "a.txt"}),
		"attributes":       with("Attributes", []any{map[string]any{"Key": "team", "Value": map[string]any{"StringValue": "hr"}}}),
		"acl":              with("AccessControlList", []any{map[string]any{"Name": "u", "Type": "USER", "Access": "ALLOW"}}),
		"hierarchical acl": with("HierarchicalAccessControlList", []any{map[string]any{"PrincipalList": []any{map[string]any{"Name": "u", "Type": "USER", "Access": "ALLOW"}}}}),
		"acl config":       with("AccessControlConfigurationId", "cfg"),
		"invalid utf-8":    raw("bad \xff bytes"),
		"nul in blob":      raw("a\x00b"),
		"escape in blob":   raw("a\x1bb"),
		"delete in blob":   raw("a\x7fb"),
		"no words":         raw("... --- !!!"),
		"nul in title":     with("Title", "a\x00b"),
		"nul in id":        with("Id", "a\x00b"),
	} {
		r := h.put(index, good, doc)
		if r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
		if !strings.Contains(r.raw, "Message") || h.state() != before {
			t.Fatalf("%s: refused batch changed state or has no message: %s", name, r.raw)
		}
	}
	expect(t, h.put(index, good, kendraDoc("new", "Again", "other words")), 400, "ValidationException")
	for _, extra := range []map[string]any{
		{"RoleArn": "arn:aws:iam::000000000000:role/kendra"},
		{"CustomDocumentEnrichmentConfiguration": map[string]any{"InlineConfigurations": []any{}}},
	} {
		input := map[string]any{"IndexId": index, "Documents": []any{good}}
		for k, v := range extra {
			input[k] = v
		}
		expect(t, h.call("BatchPutDocument", input), 400, "ValidationException")
	}
	expect(t, h.call("BatchDeleteDocument", map[string]any{"IndexId": index, "DocumentIdList": []any{"kept"}, "DataSourceSyncJobMetricTarget": map[string]any{"DataSourceId": "ds"}}), 400, "ValidationException")
	expect(t, h.call("BatchGetDocumentStatus", map[string]any{"IndexId": index, "DocumentInfoList": []any{map[string]any{"DocumentId": "kept", "Attributes": []any{map[string]any{"Key": "k", "Value": map[string]any{"StringValue": "v"}}}}}}), 400, "ValidationException")
	// Missing indexes, IDs that are not index IDs and the model's own bounds.
	missing := "00000000-0000-4000-8000-000000000000"
	expect(t, h.put(missing, good), 400, "ResourceNotFoundException")
	expect(t, h.call("BatchDeleteDocument", map[string]any{"IndexId": missing, "DocumentIdList": []any{"kept"}}), 400, "ResourceNotFoundException")
	expect(t, h.call("BatchGetDocumentStatus", map[string]any{"IndexId": missing, "DocumentInfoList": []any{map[string]any{"DocumentId": "kept"}}}), 400, "ResourceNotFoundException")
	expect(t, h.call("Retrieve", map[string]any{"IndexId": missing, "QueryText": "x"}), 400, "ResourceNotFoundException")
	expect(t, h.put("short", good), 400, "ValidationException")
	eleven := make([]map[string]any, 11)
	for i := range eleven {
		eleven[i] = kendraDoc(fmt.Sprintf("e%d", i), "", "word")
	}
	expect(t, h.put(index, eleven...), 400, "ValidationException")
	if h.state() != before {
		t.Fatal("a refused request changed state")
	}
}

func TestKendraIndexLimitsCountInsideTheTransaction(t *testing.T) {
	h := newKendra(t)
	defer func(docs, bytes int) { kendraMaxDocuments, kendraMaxIndexBytes = docs, bytes }(kendraMaxDocuments, kendraMaxIndexBytes)
	kendraMaxDocuments, kendraMaxIndexBytes = 3, 40
	index := h.index("small")
	expect(t, h.put(index, kendraDoc("a", "", "alpha"), kendraDoc("b", "", "bravo")), 200, "")
	// A replacement does not count twice.
	expect(t, h.put(index, kendraDoc("a", "", "alpha again"), kendraDoc("c", "", "charlie")), 200, "")
	before := h.state()
	expect(t, h.put(index, kendraDoc("d", "", "delta")), 400, "ServiceQuotaExceededException")
	expect(t, h.put(index, kendraDoc("a", "", strings.Repeat("x", 30))), 400, "ServiceQuotaExceededException")
	if h.state() != before {
		t.Fatal("a refused batch over the limit changed state")
	}
	// Exactly at the byte limit is accepted: 11 + 5 + 7 bytes, then 24 more for a.
	expect(t, h.put(index, kendraDoc("a", "", strings.Repeat("y", 28))), 200, "")
	// Concurrent batches never exceed the limit and never fail with HTTP 500.
	kendraMaxDocuments, kendraMaxIndexBytes = 25, 1<<20
	other := h.index("busy")
	var wg sync.WaitGroup
	statuses := make([]int, 40)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses[i] = h.put(other, kendraDoc(fmt.Sprintf("p%d", i), "", "parallel words")).status
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, s := range statuses {
		if s == 200 {
			ok++
		} else if s != 400 {
			t.Fatalf("concurrent put answered %d", s)
		}
	}
	if docs, _ := h.count(other); ok != 25 || docs != 25 {
		t.Fatalf("%d accepted, %d stored", ok, docs)
	}
}

func TestKendraAuthorizationPrecedesDisclosureAndChange(t *testing.T) {
	h := newKendra(t)
	index := h.index("guarded")
	expect(t, h.put(index, kendraDoc("doc", "Doc", "guarded words")), 200, "")
	arn := "arn:aws:kendra:us-east-1:000000000000:index/" + index
	before := h.state()
	attempts := []struct {
		op    string
		input map[string]any
	}{
		{"BatchPutDocument", map[string]any{"IndexId": index, "Documents": []any{kendraDoc("new", "", "new words")}}},
		{"BatchDeleteDocument", map[string]any{"IndexId": index, "DocumentIdList": []any{"doc"}}},
		{"BatchGetDocumentStatus", map[string]any{"IndexId": index, "DocumentInfoList": []any{map[string]any{"DocumentId": "doc"}}}},
		{"Query", map[string]any{"IndexId": index, "QueryText": "guarded"}},
		{"Retrieve", map[string]any{"IndexId": index, "QueryText": "guarded"}},
		{"DescribeIndex", map[string]any{"Id": index}},
	}
	for _, a := range attempts {
		for _, deny := range []string{"kendra:" + a.op, "kendra:" + a.op + " " + arn} {
			h.policy.deny = map[string]bool{deny: true}
			h.policy.calls = nil
			r := h.call(a.op, a.input)
			// The Kendra API reference documents AccessDeniedException as HTTP 400.
			expect(t, r, 400, "AccessDeniedException")
			if h.state() != before || strings.Contains(r.raw, "guarded words") {
				t.Fatalf("denied %s changed or disclosed state", a.op)
			}
		}
		// The same denial answers for an index that does not exist.
		h.policy.deny = map[string]bool{"kendra:" + a.op: true}
		missing := map[string]any{}
		for k, v := range a.input {
			missing[k] = v
		}
		for _, key := range []string{"IndexId", "Id"} {
			if _, ok := missing[key]; ok {
				missing[key] = "00000000-0000-4000-8000-000000000000"
			}
		}
		expect(t, h.call(a.op, missing), 400, "AccessDeniedException")
		// Each operation checks exactly its own action on the index ARN.
		h.policy.deny = map[string]bool{}
		h.policy.calls = nil
		h.call(a.op, a.input)
		if len(h.policy.calls) != 1 || h.policy.calls[0] != "simulator-admin kendra:"+a.op+" "+arn {
			t.Fatalf("%s checks %v", a.op, h.policy.calls)
		}
		before = h.state()
	}
	// Another index's documents stay apart.
	second := h.index("second")
	if ids := resultIDs(h.call("Query", map[string]any{"IndexId": second, "QueryText": "guarded"})); len(ids) != 0 {
		t.Fatalf("another index's documents matched: %v", ids)
	}
}

func TestKendraPassRoleAndTagOnCreate(t *testing.T) {
	h := newKendra(t)
	role := "arn:aws:iam::000000000000:role/kendra"
	checks := func(op string, input map[string]any) []string {
		h.policy.calls = nil
		h.call(op, input)
		var out []string
		for _, c := range h.policy.calls {
			out = append(out, strings.TrimPrefix(c, "simulator-admin "))
		}
		return out
	}
	created := checks("CreateIndex", map[string]any{"Name": "plain", "RoleArn": role})
	if len(created) != 2 || created[0] != "iam:PassRole "+role || !strings.HasPrefix(created[1], "kendra:CreateIndex arn:aws:kendra:us-east-1:000000000000:index/") {
		t.Fatalf("create checks %v", created)
	}
	tagged := checks("CreateIndex", map[string]any{"Name": "tagged", "RoleArn": role, "Tags": []any{map[string]any{"Key": "team", "Value": "hr"}}})
	if len(tagged) != 3 || !strings.HasPrefix(tagged[2], "kendra:TagResource arn:aws:kendra:us-east-1:000000000000:index/") {
		t.Fatalf("tagged create checks %v", tagged)
	}
	index := h.index("roles")
	other := "arn:aws:iam::000000000000:role/other"
	if got := checks("UpdateIndex", map[string]any{"Id": index, "RoleArn": other}); len(got) != 2 || got[0] != "iam:PassRole "+other {
		t.Fatalf("update checks %v", got)
	}
	if got := checks("UpdateIndex", map[string]any{"Id": index, "Description": "no role"}); len(got) != 1 {
		t.Fatalf("update without a role checks %v", got)
	}
	s3 := map[string]any{"S3Configuration": map[string]any{"BucketName": "docs-bucket"}}
	if got := checks("CreateDataSource", map[string]any{"IndexId": index, "Name": "s3", "Type": "S3", "Configuration": s3, "RoleArn": role}); len(got) != 2 || got[0] != "iam:PassRole "+role {
		t.Fatalf("data source checks %v", got)
	}
	if got := checks("CreateDataSource", map[string]any{"IndexId": index, "Name": "custom", "Type": "CUSTOM"}); len(got) != 1 {
		t.Fatalf("custom data source checks %v", got)
	}
	// A denied or explicitly denied PassRole refuses the write and stores nothing.
	for _, deny := range []string{"iam:PassRole", "iam:PassRole " + other} {
		h.policy.deny = map[string]bool{deny: true}
		before := h.state()
		expect(t, h.call("CreateIndex", map[string]any{"Name": "denied", "RoleArn": other}), 400, "AccessDeniedException")
		expect(t, h.call("UpdateIndex", map[string]any{"Id": index, "RoleArn": other}), 400, "AccessDeniedException")
		expect(t, h.call("CreateDataSource", map[string]any{"IndexId": index, "Name": "s3b", "Type": "S3", "Configuration": s3, "RoleArn": other}), 400, "AccessDeniedException")
		if h.state() != before {
			t.Fatal("a denied PassRole changed state")
		}
	}
	h.policy.deny = map[string]bool{"kendra:TagResource": true}
	expect(t, h.call("CreateIndex", map[string]any{"Name": "untaggable", "RoleArn": role, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}), 400, "AccessDeniedException")
	expect(t, h.call("CreateIndex", map[string]any{"Name": "untagged", "RoleArn": role}), 200, "")
}

func TestKendraRegionsRestartAndPreviousRows(t *testing.T) {
	h := newKendra(t)
	index := h.index("east")
	expect(t, h.put(index, kendraDoc("doc", "Doc", "regional words")), 200, "")
	expect(t, h.jsonIn("ap-northeast-1", "kendra", "Query", map[string]any{"IndexId": index, "QueryText": "regional"}), 400, "ResourceNotFoundException")
	expect(t, h.jsonIn("ap-northeast-1", "kendra", "BatchPutDocument", map[string]any{"IndexId": index, "Documents": []any{kendraDoc("x", "", "x")}}), 400, "ResourceNotFoundException")
	// A row stored by the previous release (generic index, no document table
	// rows) still loads; its documents start empty.
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
SELECT service,region,kind,parent,'11111111-1111-4111-8111-111111111111',name||'-old',replace(arn,id,'11111111-1111-4111-8111-111111111111'),
replace(document,id,'11111111-1111-4111-8111-111111111111'),tags,seq+1000,generation FROM aws_catalog_resources WHERE service='kendra' AND kind='index'`)
	old := "11111111-1111-4111-8111-111111111111"
	if docs, bytes := h.count(old); docs != 0 || bytes != 0 {
		t.Fatalf("previous row statistics %d %d", docs, bytes)
	}
	expect(t, h.put(old, kendraDoc("doc", "", "older words")), 200, "")
	// A stored index that is not ACTIVE takes no documents and answers no query.
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.Status','CREATING') WHERE arn LIKE '%`+old+`'`)
	expect(t, h.put(old, kendraDoc("doc2", "", "words")), 400, "ConflictException")
	expect(t, h.call("Query", map[string]any{"IndexId": old, "QueryText": "older"}), 400, "ConflictException")
	// A new engine on the same database serves the same documents.
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: h.engine.cfg.Now}, []*Service{kendra})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if ids := resultIDs(h.call("Query", map[string]any{"IndexId": index, "QueryText": "regional"})); strings.Join(ids, ",") != "doc" {
		t.Fatalf("after restart %v", ids)
	}
}

func TestKendraUnboundOperationsAnswer501(t *testing.T) {
	h := newKendra(t)
	index := h.index("unbound")
	for _, op := range []string{"CreateFaq", "StartDataSourceSyncJob", "SubmitFeedback", "GetQuerySuggestions", "CreateThesaurus", "PutPrincipalMapping"} {
		r := h.call(op, map[string]any{"IndexId": index})
		expect(t, r, 501, "UnknownOperationException")
	}
	expect(t, h.call("DescribeIndex", map[string]any{"Id": index}), 200, "")
}
