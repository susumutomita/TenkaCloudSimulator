package catalog

import (
	"fmt"
	"strings"
	"testing"
)

const crossSitePath = ce + "/global/crossSiteNetworks"
const crossSiteRequest = "?requestId=72cb3ee3-ed4d-41c8-b149-1b582397fda5"

func TestCrossSiteNetworkOperationsAndBounds(t *testing.T) {
	h := newHarness(t, compute)
	body := map[string]any{"name": "edge", "description": "first"}
	expect(t, h.call("other", "POST", crossSitePath, body), 403, "PERMISSION_DENIED")
	expect(t, h.call("owner", "POST", strings.Replace(crossSitePath, "tenkacloud-local", "other", 1), body), 403, "PERMISSION_DENIED")
	for _, id := range []string{"bad", "00000000-0000-0000-0000-000000000000"} {
		expect(t, h.call("owner", "POST", crossSitePath+"?requestId="+id, body), 400, "INVALID_ARGUMENT")
	}
	expect(t, h.call("owner", "POST", crossSitePath, map[string]any{"description": "missing name"}), 400, "INVALID_ARGUMENT")
	expect(t, h.call("owner", "POST", crossSitePath, map[string]any{"name": "f-", "description": "bad name"}), 400, "INVALID_ARGUMENT")
	expect(t, h.call("owner", "POST", crossSitePath, map[string]any{"name": "extra", "wireGroups": []any{}}), 400, "INVALID_ARGUMENT")
	h.ok("POST", crossSitePath+crossSiteRequest+"&validateOnly=true", body)
	expect(t, h.call("owner", "GET", crossSitePath+"/edge", nil), 404, "NOT_FOUND")
	if list := h.ok("GET", ce+"/global/operations", nil); len(list["items"].([]any)) != 0 {
		t.Fatalf("validation created an operation: %v", list)
	}
	op := h.ok("POST", crossSitePath+crossSiteRequest, body)
	if op["operationType"] != "insert" || op["status"] != "DONE" || op["targetLink"] != computeLink("global/crossSiteNetworks/edge") {
		t.Fatalf("unexpected operation: %v", op)
	}
	h.ok("GET", ce+"/global/operations/"+op["name"].(string), nil)
	if replay := h.ok("POST", crossSitePath+crossSiteRequest, body); replay["name"] != op["name"] {
		t.Fatalf("insert replay returned another operation: %v", replay)
	}
	expect(t, h.call("owner", "POST", crossSitePath, body), 409, "ALREADY_EXISTS")
	expect(t, h.call("owner", "POST", crossSitePath+crossSiteRequest, map[string]any{"name": "different"}), 400, "INVALID_ARGUMENT")
	member := crossSitePath + "/edge"
	first := h.ok("GET", member, nil)
	if first["kind"] != "compute#crossSiteNetwork" || first["id"] != op["targetId"] || first["selfLink"] != op["targetLink"] || first["creationTimestamp"] == nil {
		t.Fatalf("invalid stored identity: %v", first)
	}
	if got := h.callHeader("PATCH", member); got != "compute.crossSiteNetworks.get, compute.crossSiteNetworks.update" {
		t.Fatalf("patch permission: %q", got)
	}
	h.ok("PATCH", member+crossSiteRequest+"&validateOnly=true", map[string]any{"description": "dry"})
	for _, path := range []string{member + "?updateMask=kind", member + "?updateMask=name"} {
		expect(t, h.call("owner", "PATCH", path, map[string]any{"description": "lost"}), 400, "INVALID_ARGUMENT")
	}
	expect(t, h.call("owner", "PATCH", member, map[string]any{"name": "different"}), 400, "INVALID_ARGUMENT")
	if got := h.ok("GET", member, nil); got["description"] != "first" {
		t.Fatalf("rejected or validation-only patch changed state: %v", got)
	}
	patchURL := member + crossSiteRequest + "&updateMask=description"
	update := map[string]any{"description": "second"}
	patch := h.ok("PATCH", patchURL, update)
	got := h.ok("GET", member, nil)
	if got["id"] != first["id"] || got["creationTimestamp"] != first["creationTimestamp"] || got["description"] != "second" {
		t.Fatalf("patch changed identity or lost description: %v", got)
	}
	if h.ok("PATCH", patchURL, update)["name"] != patch["name"] {
		t.Fatal("patch retry returned another operation")
	}
	h.ok("POST", crossSitePath, map[string]any{"name": "beta"})
	page := h.ok("GET", crossSitePath+"?maxResults=1&orderBy=name", nil)
	if page["items"].([]any)[0].(map[string]any)["name"] != "beta" {
		t.Fatalf("page not sorted by name: %v", page)
	}
	second := h.ok("GET", crossSitePath+"?pageToken="+page["nextPageToken"].(string), nil)
	if second["items"].([]any)[0].(map[string]any)["name"] != "edge" || second["nextPageToken"] != nil {
		t.Fatalf("next page: %v", second)
	}
	for _, query := range []string{"maxResults=501", "maxResults=-1", "pageToken=invalid", "filter=name", "orderBy=creationTimestamp%20desc", "returnPartialSuccess=true"} {
		expect(t, h.call("owner", "GET", crossSitePath+"?"+query, nil), 400, "INVALID_ARGUMENT")
	}
	for _, path := range []string{ce + "/global/interconnects", member + "/wireGroups"} {
		expect(t, h.call("owner", "POST", path, map[string]any{"name": "wire"}), 501, "UNIMPLEMENTED")
	}
	deleted := h.ok("DELETE", member+crossSiteRequest, nil)
	if h.ok("DELETE", member+crossSiteRequest, nil)["name"] != deleted["name"] {
		t.Fatal("delete retry returned another operation")
	}
	h.ok("DELETE", crossSitePath+"/beta", nil)
	expect(t, h.call("owner", "GET", member, nil), 404, "NOT_FOUND")
	if items := h.ok("GET", crossSitePath+"?maxResults=0", nil)["items"].([]any); len(items) != 0 {
		t.Fatalf("leftover networks: %v", items)
	}
}

func TestCrossSiteNetworkMalformedQueryCannotWrite(t *testing.T) {
	h := newHarness(t, compute)
	for _, query := range []string{"?validateOnly=%zz", "?requestId=%zz", "?validateOnly=true;requestId=invalid"} {
		expect(t, h.call("owner", "POST", crossSitePath+query, map[string]any{"name": "practice"}), 400, "INVALID_ARGUMENT")
	}
	expect(t, h.call("owner", "GET", crossSitePath+"?pageToken=%zz", nil), 400, "INVALID_ARGUMENT")
	expect(t, h.call("owner", "GET", crossSitePath+"/practice", nil), 404, "NOT_FOUND")
	if len(h.ok("GET", ce+"/global/operations", nil)["items"].([]any)) != 0 {
		t.Fatal("malformed query created a successful operation")
	}
	var receipts int
	if err := h.engine.store.db.QueryRow("SELECT count(*) FROM gcp_catalog_requests").Scan(&receipts); err != nil || receipts != 0 {
		t.Fatalf("receipts after malformed query: %d (%v)", receipts, err)
	}
	h.ok("POST", crossSitePath+crossSiteRequest, map[string]any{"name": "practice", "description": "before"})
	expect(t, h.call("owner", "PATCH", crossSitePath+"/practice?validateOnly=%zz", map[string]any{"description": "after"}), 400, "INVALID_ARGUMENT")
	if got := h.ok("GET", crossSitePath+"/practice", nil)["description"]; got != "before" {
		t.Fatalf("malformed patch changed the description: %v", got)
	}
}

func TestCrossSiteNetworkReplayAtomicity(t *testing.T) {
	h := newHarness(t, compute)
	body := map[string]any{"name": "edge", "description": "first"}
	for _, step := range []struct {
		method, path string
		body         any
		before       any
	}{
		{"POST", crossSitePath, body, nil},
		{"PATCH", crossSitePath + "/edge", map[string]any{"description": "updated"}, "first"},
		{"DELETE", crossSitePath + "/edge", nil, "updated"},
	} {
		db := h.engine.store.db
		if _, err := db.Exec("CREATE TRIGGER refuse_receipt BEFORE INSERT ON gcp_catalog_requests BEGIN SELECT RAISE(ABORT,'interrupted receipt'); END"); err != nil {
			t.Fatal(err)
		}
		operations := len(h.ok("GET", ce+"/global/operations", nil)["items"].([]any))
		expect(t, h.call("owner", step.method, step.path+crossSiteRequest, step.body), 500, "INTERNAL")
		if after := len(h.ok("GET", ce+"/global/operations", nil)["items"].([]any)); after != operations {
			t.Fatalf("%s leaked a successful operation", step.method)
		}
		if step.before == nil {
			expect(t, h.call("owner", "GET", crossSitePath+"/edge", nil), 404, "NOT_FOUND")
		} else if description := h.ok("GET", crossSitePath+"/edge", nil)["description"]; description != step.before {
			t.Fatalf("%s changed the network after receipt failure: %v", step.method, description)
		}
		if _, err := db.Exec("DROP TRIGGER refuse_receipt"); err != nil {
			t.Fatal(err)
		}
		op := h.ok(step.method, step.path+crossSiteRequest, step.body)
		if h.ok(step.method, step.path+crossSiteRequest, step.body)["name"] != op["name"] {
			t.Fatalf("%s replay does not match", step.method)
		}
	}
}

func TestCrossSiteNetworkConcurrentInsertAndProjectQuota(t *testing.T) {
	h := newHarness(t, compute)
	body := map[string]any{"name": "shared"}
	const racers = 8
	replies := make(chan reply, racers)
	for range racers {
		go func() { replies <- h.call("owner", "POST", crossSitePath+crossSiteRequest, body) }()
	}
	var first string
	for range racers {
		r := <-replies
		expect(t, r, 200, "")
		name := r.body["name"].(string)
		if first == "" {
			first = name
		} else if name != first {
			t.Fatalf("same retry produced different operations %s and %s", first, name)
		}
	}
	if ops := h.ok("GET", ce+"/global/operations", nil)["items"].([]any); len(ops) != 1 {
		t.Fatalf("concurrent replay resulted in %d operations", len(ops))
	}
	for n := 1; n < 100; n++ {
		h.ok("POST", crossSitePath, map[string]any{"name": fmt.Sprintf("edge-%03d", n)})
	}
	expect(t, h.call("owner", "POST", crossSitePath, map[string]any{"name": "over-quota"}), 429, "RESOURCE_EXHAUSTED")
	if got := h.ok("GET", crossSitePath, nil)["items"].([]any); len(got) != 100 {
		t.Fatalf("quota or default page size: %d networks", len(got))
	}
	h.ok("DELETE", crossSitePath+"/shared", nil)
	h.ok("POST", crossSitePath, map[string]any{"name": "after-delete"})
}
