package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestOpenSearchServerlessCollectionServesDocumentsUnderItsPolicies(t *testing.T) {
	h := newHarness(t, openSearch, openSearchServerless)
	call := func(op string, input map[string]any) reply {
		return h.json1(aossModel, op, input)
	}
	ok := func(op string, input map[string]any) map[string]any {
		t.Helper()
		r := call(op, input)
		expect(t, r, 200, "")
		return r.body
	}
	policy := func(kind, name, text string) map[string]any {
		return map[string]any{"type": kind, "name": name, "policy": text}
	}
	const collections = `"Rules":[{"ResourceType":"collection","Resource":["collection/book*"]}]`
	books := map[string]any{"name": "books", "type": "SEARCH", "clientToken": "first"}

	// Every kind of policy refuses what it could not evaluate.
	for kind, texts := range map[string][]string{
		"encryption": {`{` + collections + `,"AWSOwnedKey":false,"KmsARN":"arn:aws:kms:us-east-1:000000000000:key/a"}`, `{` + strings.Replace(collections, "book*", "b*k", 1) + `,"AWSOwnedKey":true}`, `[{` + collections + `,"AWSOwnedKey":true}]`},
		"network":    {`[{` + collections + `}]`, `[{` + collections + `,"AllowFromPublic":false}]`, `[{` + collections + `,"AllowFromPublic":true,"allowFromPublic":true}]`},
	} {
		for _, text := range texts {
			expect(t, call("CreateSecurityPolicy", policy(kind, "refused", text)), 400, "ValidationException")
		}
	}
	const index = `[{"Rules":[{"ResourceType":"index","Resource":["index/book*/nov*"],"Permission":["PERMISSION"]}],"Principal":["PRINCIPAL"]}]`
	access := func(permission, principal string) string {
		return strings.NewReplacer("PERMISSION", permission, "PRINCIPAL", principal).Replace(index)
	}
	const reader = "arn:aws:iam::000000000000:role/reader"
	for _, text := range []string{access("aoss:Read*", reader), access("aoss:*", "saml/000000000000/p/user/a"), access("aoss:*", "arn:aws:iam::111111111111:role/reader")} {
		expect(t, call("CreateAccessPolicy", policy("data", "refused", text)), 400, "ValidationException")
	}

	h.policy.deny = map[string]bool{"aoss:CreateCollection": true}
	expect(t, call("CreateCollection", books), 403, "AccessDeniedException")
	h.policy.deny = nil
	expect(t, call("CreateCollection", books), 400, "ValidationException") // no encryption policy
	ok("CreateSecurityPolicy", policy("encryption", "book-policy", `{`+collections+`,"AWSOwnedKey":true}`))
	expect(t, call("CreateCollection", map[string]any{"name": "books", "type": "TIMESERIES"}), 501, "UnknownOperationException")
	h.policy.deny = map[string]bool{"aoss:TagResource": true}
	expect(t, call("CreateCollection", map[string]any{"name": "books", "type": "SEARCH", "tags": []any{map[string]any{"key": "team", "value": "a"}}}), 403, "AccessDeniedException")
	id := str(ok("CreateCollection", books)["createCollectionDetail"].(map[string]any)["id"])
	if again := ok("CreateCollection", books)["createCollectionDetail"].(map[string]any); again["id"] != id || again["status"] != "ACTIVE" {
		t.Fatalf("replay %v", again)
	}
	h.policy.deny = nil

	send := func(principal, method, target, body string) reply {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		sign(req, "aoss", "us-east-1")
		req.Header.Set("X-Simulator-Principal", principal)
		return h.do(req)
	}
	h.ctx = context.WithValue(context.Background(), http.LocalAddrContextKey, csLoopback)
	detail := ok("BatchGetCollection", map[string]any{"names": []any{"books"}})["collectionDetails"].([]any)[0].(map[string]any)
	h.ctx = nil
	at, err := url.Parse(str(detail["collectionEndpoint"]))
	if err != nil || at.Path != aossPathPrefix+"us-east-1/"+id {
		t.Fatalf("endpoint %v %v", detail, err)
	}
	endpoint := at.Path
	check := func(r reply, status int, hint string) {
		t.Helper()
		if r.status != status || r.header.Get("X-Aoss-Response-Hint") != hint || r.header.Get("Content-Type") != "application/json" {
			t.Fatalf("got %d %v %s, want %d %q", r.status, r.header, r.raw, status, hint)
		}
	}
	const mapping, novel = `{"mappings":{"properties":{"title":{"type":"text"}}}}`, `{"title":"Kokoro"}`
	check(send("writer", "PUT", endpoint+"/novels", mapping), 401, "X01:network-policy-deny")
	network := ok("CreateSecurityPolicy", policy("network", "book-policy", `[{`+collections+`,"AllowFromPublic":true}]`))["securityPolicyDetail"].(map[string]any)
	check(send("writer", "PUT", endpoint+"/novels", mapping), 403, "X01:gw-helper-deny")
	ok("CreateAccessPolicy", policy("data", "readers", access("aoss:ReadDocument", reader)))
	ok("CreateAccessPolicy", policy("data", "writers", access("aoss:*", "arn:aws:iam::000000000000:user/writer")))
	for resource, want := range map[string]int{"index/books/novels": 2, "index/books/nov*": 2, "index/books/*": 0, "index/" + strings.Repeat("/", 200): -1, "index/b*s/novels": -1} {
		if r := call("ListAccessPolicies", map[string]any{"type": "data", "resource": []any{"index/other/novels", resource}}); want < 0 {
			expect(t, r, 400, "ValidationException")
		} else if found, _ := r.body["accessPolicySummaries"].([]any); r.status != 200 || len(found) != want {
			t.Fatalf("policies for %s: %s", resource, r.raw)
		}
	}
	check(send("writer", "PUT", endpoint+"/novels", mapping), 200, "")
	check(send("writer", "PUT", endpoint+"/novels", mapping), 400, "")
	check(send("writer", "PUT", endpoint+"/poems", mapping), 403, "X01:gw-helper-deny")
	check(send("writer", "PUT", endpoint+"/novels/_doc/1", novel), 201, "")
	check(send("writer", "POST", endpoint+"/novels/_doc/2", novel), 501, "")
	check(send("reader", "PUT", endpoint+"/novels/_doc/2", novel), 403, "X01:gw-helper-deny")
	const search = `{"query":{"bool":{"filter":[{"match":{"title":"kokoro"}}]}}}`
	if _, ids := osHits(t, send("reader", "POST", endpoint+"/novels/_search", search)); len(ids) != 1 || ids[0] != "1" {
		t.Fatalf("hits %v", ids)
	}
	h.policy.deny = map[string]bool{"aoss:APIAccessAll": true}
	check(send("reader", "POST", endpoint+"/novels/_search", search), 403, "")
	check(send("reader", "POST", endpoint+"x/novels/_search", search), 403, "")
	h.policy.deny = nil

	// A domain has no part in the indexes of the collection.
	if domain := h.osDomain("us-east-1", "books"); h.osCall("GET", "us-east-1", domain+"/novels/_search", "").status != 404 {
		t.Fatal("the domain serves an index of the collection")
	}

	// A repeated update answers as before although its version is now old.
	change := policy("network", "book-policy", `[{"Rules":[{"ResourceType":"dashboard","Resource":["collection/books"]}],"AllowFromPublic":true}]`)
	change["policyVersion"], change["clientToken"] = network["policyVersion"], "change"
	if first, again := call("UpdateSecurityPolicy", change), call("UpdateSecurityPolicy", change); first.status != 200 || again.raw != first.raw {
		t.Fatalf("update %s %s", first.raw, again.raw)
	}
	check(send("reader", "GET", endpoint+"/novels/_doc/1", ""), 401, "X01:network-policy-deny")
	expect(t, call("DeleteSecurityPolicy", map[string]any{"type": "network", "name": "book-policy"}), 400, "ConflictException")

	ok("DeleteCollection", map[string]any{"id": id})
	ok("DeleteSecurityPolicy", map[string]any{"type": "network", "name": "book-policy"})
	check(send("writer", "GET", endpoint+"/novels", ""), 404, "")
	openSearchReclaimWait(h.db)
	if rows := osRows(t, h.db); strings.Contains(rows, "aws_opensearch_indexes") || strings.Contains(rows, "Kokoro") {
		t.Fatalf("rows left behind: %s", rows)
	}
}
