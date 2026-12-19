package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// dzCall sends one DataZone request as a principal to a Region.
func (h *harness) dzCall(principal, region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "datazone", region)
	if principal != "" {
		req.Header.Set("X-Simulator-Principal", principal)
	}
	return h.do(req)
}

func (h *harness) dz(principal, method, path string, input any) reply {
	h.t.Helper()
	return h.dzCall(principal, "us-east-1", method, path, input)
}

// dzWorld is a domain with a publishing project owned by alice and a
// subscribing project owned by bob.
type dzWorld struct {
	h                   *harness
	domain, base        string
	publisher, consumer string
	assetType, asset    string
	listing             string
}

const (
	dzAlice = "alice"
	dzBob   = "bob"
	dzEve   = "eve"
)

func newDZWorld(t *testing.T) *dzWorld {
	t.Helper()
	h := newHarness(t, dataZone)
	w := &dzWorld{h: h}
	created := h.dz(dzAlice, "POST", "/v2/domains", map[string]any{"name": "analytics", "domainExecutionRole": "arn:aws:iam::000000000000:role/dz"})
	expect(t, created, 201, "")
	w.domain = str(created.body["id"])
	w.base = "/v2/domains/" + w.domain
	p := h.dz(dzAlice, "POST", w.base+"/projects", map[string]any{"name": "publisher"})
	expect(t, p, 201, "")
	w.publisher = str(p.body["id"])
	if p.body["createdBy"] != dzAlice {
		t.Fatalf("createdBy is not the caller: %s", p.raw)
	}
	c := h.dz(dzBob, "POST", w.base+"/projects", map[string]any{"name": "consumer"})
	expect(t, c, 201, "")
	w.consumer = str(c.body["id"])
	return w
}

func (w *dzWorld) publish(t *testing.T) {
	t.Helper()
	h := w.h
	at := h.dz(dzAlice, "POST", w.base+"/asset-types", map[string]any{"name": "Report", "owningProjectIdentifier": w.publisher, "formsInput": map[string]any{}, "description": "reports"})
	expect(t, at, 201, "")
	w.assetType = str(at.body["name"])
	a := h.dz(dzAlice, "POST", w.base+"/assets", map[string]any{"name": "Quarterly sales", "description": "Sales by quarter", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Report"})
	expect(t, a, 201, "")
	w.asset = str(a.body["id"])
	l := h.dz(dzAlice, "POST", w.base+"/listings/change-set", map[string]any{"action": "PUBLISH", "entityType": "ASSET", "entityIdentifier": w.asset})
	expect(t, l, 200, "")
	w.listing = str(l.body["listingId"])
}

func (w *dzWorld) request(t *testing.T, principal, project, reason string) reply {
	t.Helper()
	return w.h.dz(principal, "POST", w.base+"/subscription-requests", map[string]any{"requestReason": reason,
		"subscribedListings": []any{map[string]any{"identifier": w.listing}}, "subscribedPrincipals": []any{map[string]any{"project": map[string]any{"identifier": project}}}})
}

func TestDataZonePublishSearchRequestAndDecide(t *testing.T) {
	w := newDZWorld(t)
	h := w.h
	w.publish(t)

	// The asset type, asset and listing carry the official members.
	at := h.dz(dzAlice, "GET", w.base+"/asset-types/Report", nil)
	expect(t, at, 200, "")
	if at.body["revision"] != "1" || at.body["owningProjectId"] != w.publisher || at.body["createdBy"] != dzAlice || at.body["description"] != "reports" {
		t.Fatalf("asset type: %s", at.raw)
	}
	if _, ok := at.body["createdAt"].(json.Number); !ok {
		t.Fatalf("createdAt is not epoch seconds: %s", at.raw)
	}
	asset := h.dz(dzAlice, "GET", w.base+"/assets/"+w.asset, nil)
	listing, _ := asset.body["listing"].(map[string]any)
	if asset.body["revision"] != "1" || asset.body["typeIdentifier"] != "Report" || asset.body["typeRevision"] != "1" || listing["listingId"] != w.listing || listing["listingStatus"] != "ACTIVE" {
		t.Fatalf("asset: %s", asset.raw)
	}

	// Bob is a domain member through his project and finds the listing.
	found := h.dz(dzBob, "POST", w.base+"/listings/search", map[string]any{"searchText": "SALES"})
	expect(t, found, 200, "")
	items := found.body["items"].([]any)
	if len(items) != 1 || found.body["totalMatchCount"] != json.Number("1") {
		t.Fatalf("search: %s", found.raw)
	}
	item := items[0].(map[string]any)["assetListing"].(map[string]any)
	if item["listingId"] != w.listing || item["entityId"] != w.asset || item["entityRevision"] != "1" || item["entityType"] != "Report" || item["owningProjectId"] != w.publisher || item["listingCreatedBy"] != dzAlice {
		t.Fatalf("search item: %s", found.raw)
	}
	if none := h.dz(dzBob, "POST", w.base+"/listings/search", map[string]any{"searchText": "inventory"}); len(none.body["items"].([]any)) != 0 || none.body["totalMatchCount"] != json.Number("0") {
		t.Fatalf("unmatched search: %s", none.raw)
	}
	got := h.dz(dzBob, "GET", w.base+"/listings/"+w.listing, nil)
	expect(t, got, 200, "")
	assetListing := got.body["item"].(map[string]any)["assetListing"].(map[string]any)
	if got.body["name"] != "Quarterly sales" || got.body["status"] != "ACTIVE" || assetListing["assetId"] != w.asset || assetListing["assetRevision"] != "1" || assetListing["owningProjectId"] != w.publisher {
		t.Fatalf("listing: %s", got.raw)
	}

	// Bob requests access; the request waits for the publisher.
	req := w.request(t, dzBob, w.consumer, "Quarterly planning")
	expect(t, req, 200, "")
	rid := str(req.body["id"])
	subscribed := req.body["subscribedListings"].([]any)[0].(map[string]any)
	if req.body["status"] != "PENDING" || req.body["createdBy"] != dzBob || subscribed["id"] != w.listing || subscribed["revision"] != "1" ||
		subscribed["ownerProjectId"] != w.publisher || subscribed["ownerProjectName"] != "publisher" ||
		req.body["subscribedPrincipals"].([]any)[0].(map[string]any)["project"].(map[string]any)["id"] != w.consumer {
		t.Fatalf("request: %s", req.raw)
	}
	expect(t, w.request(t, dzBob, w.consumer, "again"), 409, "ConflictException")
	pending := h.dz(dzAlice, "GET", w.base+"/subscription-requests?approverProjectId="+w.publisher, nil)
	if len(pending.body["items"].([]any)) != 1 {
		t.Fatalf("pending: %s", pending.raw)
	}
	if none := h.dz(dzAlice, "GET", w.base+"/subscription-requests?status=ACCEPTED", nil); len(none.body["items"].([]any)) != 0 {
		t.Fatalf("accepted before decision: %s", none.raw)
	}

	// Only the publisher decides; the subscriber cannot approve itself.
	expect(t, h.dz(dzBob, "PUT", w.base+"/subscription-requests/"+rid+"/accept", map[string]any{}), 403, "AccessDeniedException")
	expect(t, h.dz(dzEve, "GET", w.base+"/subscription-requests/"+rid, nil), 403, "AccessDeniedException")
	accepted := h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+rid+"/accept", map[string]any{"decisionComment": "approved for planning"})
	expect(t, accepted, 200, "")
	if accepted.body["status"] != "ACCEPTED" || accepted.body["decisionComment"] != "approved for planning" || accepted.body["reviewerId"] != dzAlice {
		t.Fatalf("accept: %s", accepted.raw)
	}
	expect(t, h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+rid+"/reject", map[string]any{}), 409, "ConflictException")
	expect(t, h.dz(dzBob, "DELETE", w.base+"/subscription-requests/"+rid, nil), 409, "ConflictException")

	subs := h.dz(dzBob, "GET", w.base+"/subscriptions?owningProjectId="+w.consumer, nil)
	expect(t, subs, 200, "")
	list := subs.body["items"].([]any)
	if len(list) != 1 {
		t.Fatalf("subscriptions: %s", subs.raw)
	}
	sub := list[0].(map[string]any)
	sid := str(sub["id"])
	if sub["status"] != "APPROVED" || sub["subscriptionRequestId"] != rid || sid == rid || sub["subscribedListing"].(map[string]any)["id"] != w.listing {
		t.Fatalf("subscription: %s", subs.raw)
	}
	expect(t, h.dz(dzEve, "GET", w.base+"/subscriptions/"+sid, nil), 403, "AccessDeniedException")
	expect(t, h.dz(dzBob, "GET", w.base+"/subscriptions/"+sid, nil), 200, "")

	// Unpublishing hides the listing from search and new requests but keeps
	// the subscription.
	expect(t, h.dz(dzAlice, "POST", w.base+"/listings/change-set", map[string]any{"action": "UNPUBLISH", "entityType": "ASSET", "entityIdentifier": w.asset}), 200, "")
	if hidden := h.dz(dzBob, "POST", w.base+"/listings/search", map[string]any{}); len(hidden.body["items"].([]any)) != 0 {
		t.Fatalf("unpublished listing found: %s", hidden.raw)
	}
	expect(t, h.dz(dzBob, "GET", w.base+"/subscriptions/"+sid, nil), 200, "")

	// The asset cannot be deleted while the subscription is live.
	expect(t, h.dz(dzAlice, "DELETE", w.base+"/assets/"+w.asset, nil), 409, "ConflictException")
	expect(t, h.dz(dzBob, "PUT", w.base+"/subscriptions/"+sid+"/revoke", map[string]any{}), 403, "AccessDeniedException")
	expect(t, h.dz(dzAlice, "PUT", w.base+"/subscriptions/"+sid+"/revoke", map[string]any{"retainPermissions": true}), 400, "ValidationException")
	revoked := h.dz(dzAlice, "PUT", w.base+"/subscriptions/"+sid+"/revoke", map[string]any{"retainPermissions": false})
	expect(t, revoked, 200, "")
	if revoked.body["status"] != "REVOKED" || revoked.body["retainPermissions"] != false {
		t.Fatalf("revoke: %s", revoked.raw)
	}
	expect(t, h.dz(dzAlice, "PUT", w.base+"/subscriptions/"+sid+"/revoke", map[string]any{}), 409, "ConflictException")
	if gone := h.dz(dzBob, "GET", w.base+"/subscriptions", nil); len(gone.body["items"].([]any)) != 0 {
		t.Fatalf("revoked subscription listed as approved: %s", gone.raw)
	}
	if old := h.dz(dzBob, "GET", w.base+"/subscriptions?status=REVOKED", nil); len(old.body["items"].([]any)) != 1 {
		t.Fatalf("revoked subscription: %s", old.raw)
	}

	// The projects cannot be deleted while they hold records; deleting the
	// asset removes its listing and the finished request and subscription.
	expect(t, h.dz(dzAlice, "DELETE", w.base+"/projects/"+w.publisher, nil), 400, "ValidationException")
	expect(t, h.dz(dzBob, "DELETE", w.base+"/projects/"+w.consumer, nil), 400, "ValidationException")
	expect(t, h.dz(dzAlice, "DELETE", w.base+"/asset-types/Report", nil), 409, "ConflictException")
	expect(t, h.dz(dzAlice, "DELETE", w.base+"/assets/"+w.asset, nil), 204, "")
	expect(t, h.dz(dzAlice, "GET", w.base+"/assets/"+w.asset, nil), 404, "ResourceNotFoundException")
	expect(t, h.dz(dzBob, "GET", w.base+"/listings/"+w.listing, nil), 404, "ResourceNotFoundException")
	expect(t, h.dz(dzBob, "GET", w.base+"/subscriptions/"+sid, nil), 404, "ResourceNotFoundException")
	expect(t, h.dz(dzBob, "GET", w.base+"/subscription-requests/"+rid, nil), 404, "ResourceNotFoundException")
	expect(t, h.dz(dzAlice, "DELETE", w.base+"/asset-types/Report", nil), 204, "")
	expect(t, h.dz(dzBob, "DELETE", w.base+"/projects/"+w.consumer, nil), 204, "")
	expect(t, h.dz(dzAlice, "DELETE", w.base+"/projects/"+w.publisher, nil), 204, "")
	expect(t, h.dz(dzAlice, "DELETE", w.base, nil), 202, "")
	for _, table := range []string{"asset_types", "assets", "asset_revisions", "listings", "listing_revisions", "requests", "subscriptions", "tokens"} {
		var n int
		if err := h.db.QueryRow("SELECT count(*) FROM aws_datazone_" + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s left %d rows (%v)", table, n, err)
		}
	}
}

func TestDataZoneRejectAndWithdraw(t *testing.T) {
	w := newDZWorld(t)
	h := w.h
	w.publish(t)
	first := w.request(t, dzBob, w.consumer, "first")
	rid := str(first.body["id"])
	expect(t, h.dz(dzAlice, "DELETE", w.base+"/subscription-requests/"+rid, nil), 403, "AccessDeniedException")
	rejected := h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+rid+"/reject", map[string]any{"decisionComment": "not now"})
	expect(t, rejected, 200, "")
	if rejected.body["status"] != "REJECTED" || rejected.body["decisionComment"] != "not now" {
		t.Fatalf("reject: %s", rejected.raw)
	}
	if subs := h.dz(dzBob, "GET", w.base+"/subscriptions", nil); len(subs.body["items"].([]any)) != 0 {
		t.Fatalf("a rejected request created a subscription: %s", subs.raw)
	}
	expect(t, h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+rid+"/accept", map[string]any{}), 409, "ConflictException")
	// A new request has a new ID; the rejected one stays until withdrawn.
	second := w.request(t, dzBob, w.consumer, "second")
	expect(t, second, 200, "")
	if second.body["id"] == rid {
		t.Fatalf("request reused: %s", second.raw)
	}
	expect(t, h.dz(dzBob, "DELETE", w.base+"/subscription-requests/"+str(second.body["id"]), nil), 204, "")
	expect(t, h.dz(dzBob, "DELETE", w.base+"/subscription-requests/"+rid, nil), 204, "")
	expect(t, h.dz(dzBob, "GET", w.base+"/subscription-requests/"+rid, nil), 404, "ResourceNotFoundException")
	expect(t, h.dz(dzBob, "DELETE", w.base+"/projects/"+w.consumer, nil), 204, "")
}

func TestDataZoneAutoApprovesAMemberOfBothProjects(t *testing.T) {
	w := newDZWorld(t)
	h := w.h
	w.publish(t)
	own := h.dz(dzAlice, "POST", w.base+"/projects", map[string]any{"name": "alice-consumer"})
	req := w.request(t, dzAlice, str(own.body["id"]), "my own analysis")
	expect(t, req, 200, "")
	if req.body["status"] != "ACCEPTED" || req.body["reviewerId"] != dzAlice {
		t.Fatalf("auto approval: %s", req.raw)
	}
	subs := h.dz(dzAlice, "GET", w.base+"/subscriptions?subscriptionRequestIdentifier="+str(req.body["id"]), nil)
	if items := subs.body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["status"] != "APPROVED" {
		t.Fatalf("auto approval subscription: %s", subs.raw)
	}
	// A project does not subscribe to its own listing.
	expect(t, w.request(t, dzAlice, w.publisher, "self"), 400, "ValidationException")
	// Bob cannot ask on behalf of a project he does not own.
	expect(t, w.request(t, dzBob, str(own.body["id"]), "borrowed"), 403, "AccessDeniedException")
}

func TestDataZoneRevisionsAndRepublish(t *testing.T) {
	w := newDZWorld(t)
	h := w.h
	w.h.now = w.h.now.Add(1234 * 1e6)
	w.publish(t)
	req := w.request(t, dzBob, w.consumer, "old revision")
	rid := str(req.body["id"])
	rev := h.dz(dzAlice, "POST", w.base+"/assets/"+w.asset+"/revisions", map[string]any{"name": "Quarterly sales v2", "description": "second"})
	expect(t, rev, 200, "")
	if rev.body["revision"] != "2" || rev.body["firstRevisionCreatedBy"] != dzAlice || rev.body["name"] != "Quarterly sales v2" {
		t.Fatalf("revision: %s", rev.raw)
	}
	// The listing still shows revision 1 until it is published again.
	if got := h.dz(dzBob, "GET", w.base+"/listings/"+w.listing, nil); got.body["name"] != "Quarterly sales" || got.body["listingRevision"] != "1" {
		t.Fatalf("listing moved with the inventory: %s", got.raw)
	}
	republished := h.dz(dzAlice, "POST", w.base+"/listings/change-set", map[string]any{"action": "PUBLISH", "entityType": "ASSET", "entityIdentifier": w.asset})
	if republished.body["listingRevision"] != "2" || republished.body["listingId"] != w.listing {
		t.Fatalf("republish: %s", republished.raw)
	}
	if again := h.dz(dzAlice, "POST", w.base+"/listings/change-set", map[string]any{"action": "PUBLISH", "entityType": "ASSET", "entityIdentifier": w.asset}); again.body["listingRevision"] != "2" {
		t.Fatalf("publishing the listed revision again changed it: %s", again.raw)
	}
	old := h.dz(dzBob, "GET", w.base+"/listings/"+w.listing+"?listingRevision=1", nil)
	if old.body["name"] != "Quarterly sales" || old.body["item"].(map[string]any)["assetListing"].(map[string]any)["assetRevision"] != "1" {
		t.Fatalf("old listing revision: %s", old.raw)
	}
	expect(t, h.dz(dzBob, "GET", w.base+"/listings/"+w.listing+"?listingRevision=3", nil), 404, "ResourceNotFoundException")
	// The stale request keeps its snapshot and cannot be accepted any more.
	details := h.dz(dzAlice, "GET", w.base+"/subscription-requests/"+rid, nil)
	if details.body["subscribedListings"].([]any)[0].(map[string]any)["revision"] != "1" {
		t.Fatalf("request snapshot: %s", details.raw)
	}
	expect(t, h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+rid+"/accept", map[string]any{}), 409, "ConflictException")
	expect(t, h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+rid+"/reject", map[string]any{}), 200, "")
	// Older asset revisions stay readable and listed in order.
	if first := h.dz(dzAlice, "GET", w.base+"/assets/"+w.asset+"?revision=1", nil); first.body["name"] != "Quarterly sales" {
		t.Fatalf("revision 1: %s", first.raw)
	}
	for _, bad := range []string{"3", "0", "01", "x"} {
		expect(t, h.dz(dzAlice, "GET", w.base+"/assets/"+w.asset+"?revision="+bad, nil), 404, "ResourceNotFoundException")
	}
	page := h.dz(dzAlice, "GET", w.base+"/assets/"+w.asset+"/revisions?maxResults=1", nil)
	next := str(page.body["nextToken"])
	if items := page.body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["revision"] != "1" || next == "" {
		t.Fatalf("page 1: %s", page.raw)
	}
	page2 := h.dz(dzAlice, "GET", w.base+"/assets/"+w.asset+"/revisions?maxResults=1&nextToken="+next, nil)
	if items := page2.body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["revision"] != "2" || page2.body["nextToken"] != nil {
		t.Fatalf("page 2: %s", page2.raw)
	}
	// A token is bound to its caller and asset.
	expect(t, h.dz(dzBob, "GET", w.base+"/assets/"+w.asset+"/revisions?nextToken="+next, nil), 403, "AccessDeniedException")
	expect(t, h.dz(dzAlice, "GET", w.base+"/assets/"+w.asset+"/revisions?nextToken=0000000000000000000000000000000a", nil), 400, "ValidationException")
	// Unpublish of an unpublished listing conflicts; republish reactivates.
	expect(t, h.dz(dzAlice, "POST", w.base+"/listings/change-set", map[string]any{"action": "UNPUBLISH", "entityType": "ASSET", "entityIdentifier": w.asset}), 200, "")
	expect(t, h.dz(dzAlice, "POST", w.base+"/listings/change-set", map[string]any{"action": "UNPUBLISH", "entityType": "ASSET", "entityIdentifier": w.asset}), 409, "ConflictException")
	expect(t, w.request(t, dzBob, w.consumer, "after unpublish"), 409, "ConflictException")
	back := h.dz(dzAlice, "POST", w.base+"/listings/change-set", map[string]any{"action": "PUBLISH", "entityType": "ASSET", "entityIdentifier": w.asset, "entityRevision": "1"})
	if back.body["status"] != "ACTIVE" || back.body["listingRevision"] != "3" {
		t.Fatalf("republish revision 1: %s", back.raw)
	}
}

func TestDataZoneRefusesWhatItWouldIgnore(t *testing.T) {
	w := newDZWorld(t)
	h := w.h
	w.publish(t)
	long := strings.Repeat("n", 65)
	cases := []struct {
		name, method, path string
		body               map[string]any
		status             int
		code               string
	}{
		{"type with forms", "POST", "/asset-types", map[string]any{"name": "T2", "owningProjectIdentifier": w.publisher, "formsInput": map[string]any{"f": map[string]any{"typeIdentifier": "x", "typeRevision": "1"}}}, 400, "ValidationException"},
		{"type name with space", "POST", "/asset-types", map[string]any{"name": "has space", "owningProjectIdentifier": w.publisher, "formsInput": map[string]any{}}, 400, "ValidationException"},
		{"type name with period", "POST", "/asset-types", map[string]any{"name": "a.b", "owningProjectIdentifier": w.publisher, "formsInput": map[string]any{}}, 400, "ValidationException"},
		{"type description with NUL", "POST", "/asset-types", map[string]any{"name": "T3", "description": "a\x00b", "owningProjectIdentifier": w.publisher, "formsInput": map[string]any{}}, 400, "ValidationException"},
		{"duplicate type", "POST", "/asset-types", map[string]any{"name": "Report", "owningProjectIdentifier": w.publisher, "formsInput": map[string]any{}}, 409, "ConflictException"},
		{"type in missing project", "POST", "/asset-types", map[string]any{"name": "T4", "owningProjectIdentifier": "missing", "formsInput": map[string]any{}}, 400, "ValidationException"},
		{"type in foreign project", "POST", "/asset-types", map[string]any{"name": "T5", "owningProjectIdentifier": w.consumer, "formsInput": map[string]any{}}, 403, "AccessDeniedException"},
		{"managed type", "POST", "/assets", map[string]any{"name": "a", "owningProjectIdentifier": w.publisher, "typeIdentifier": "amazon.datazone.RelationalTableAssetType"}, 400, "ValidationException"},
		{"type identifier pattern", "POST", "/assets", map[string]any{"name": "a", "owningProjectIdentifier": w.publisher, "typeIdentifier": ".Report"}, 400, "ValidationException"},
		{"type identifier trailing period", "POST", "/assets", map[string]any{"name": "a", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Report."}, 400, "ValidationException"},
		{"missing type", "POST", "/assets", map[string]any{"name": "a", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Missing"}, 404, "ResourceNotFoundException"},
		{"type revision", "POST", "/assets", map[string]any{"name": "a", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Report", "typeRevision": "2"}, 404, "ResourceNotFoundException"},
		{"asset forms", "POST", "/assets", map[string]any{"name": "a", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Report", "formsInput": []any{map[string]any{"formName": "f"}}}, 400, "ValidationException"},
		{"glossary terms", "POST", "/assets", map[string]any{"name": "a", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Report", "glossaryTerms": []any{"term"}}, 400, "ValidationException"},
		{"external identifier", "POST", "/assets", map[string]any{"name": "a", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Report", "externalIdentifier": "x"}, 400, "ValidationException"},
		{"prediction", "POST", "/assets", map[string]any{"name": "a", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Report", "predictionConfiguration": map[string]any{}}, 400, "ValidationException"},
		{"asset name with NUL", "POST", "/assets", map[string]any{"name": "a\x00", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Report"}, 400, "ValidationException"},
		{"asset in missing project", "POST", "/assets", map[string]any{"name": "a", "owningProjectIdentifier": "missing", "typeIdentifier": "Report"}, 404, "ResourceNotFoundException"},
		{"asset in foreign project", "POST", "/assets", map[string]any{"name": "a", "owningProjectIdentifier": w.consumer, "typeIdentifier": "Report"}, 403, "AccessDeniedException"},
		{"data product", "POST", "/listings/change-set", map[string]any{"action": "PUBLISH", "entityType": "DATA_PRODUCT", "entityIdentifier": w.asset}, 400, "ValidationException"},
		{"unpublish revision", "POST", "/listings/change-set", map[string]any{"action": "UNPUBLISH", "entityType": "ASSET", "entityIdentifier": w.asset, "entityRevision": "1"}, 400, "ValidationException"},
		{"publish missing revision", "POST", "/listings/change-set", map[string]any{"action": "PUBLISH", "entityType": "ASSET", "entityIdentifier": w.asset, "entityRevision": "9"}, 404, "ResourceNotFoundException"},
		{"search filters", "POST", "/listings/search", map[string]any{"filters": map[string]any{"filter": map[string]any{"attribute": "a", "value": "b"}}}, 400, "ValidationException"},
		{"search sort", "POST", "/listings/search", map[string]any{"sort": map[string]any{"attribute": "a"}}, 400, "ValidationException"},
		{"search aggregations", "POST", "/listings/search", map[string]any{"aggregations": []any{map[string]any{"attribute": "a"}}}, 400, "ValidationException"},
		{"search in", "POST", "/listings/search", map[string]any{"searchIn": []any{map[string]any{"attribute": "a"}}}, 400, "ValidationException"},
		{"search attributes", "POST", "/listings/search", map[string]any{"additionalAttributes": []any{"FORMS"}}, 400, "ValidationException"},
		{"search NUL", "POST", "/listings/search", map[string]any{"searchText": "a\x00"}, 400, "ValidationException"},
	}
	for _, c := range cases {
		before := dzState(t, h)
		r := h.dz(dzAlice, c.method, w.base+c.path, c.body)
		if r.status != c.status || r.code() != c.code {
			t.Fatalf("%s: want %d %s, got %d %s: %s", c.name, c.status, c.code, r.status, r.code(), r.raw)
		}
		if !strings.Contains(r.raw, `"message"`) {
			t.Fatalf("%s: error without message: %s", c.name, r.raw)
		}
		if after := dzState(t, h); after != before {
			t.Fatalf("%s changed state", c.name)
		}
	}
	// A listing name is at most 64 characters.
	expect(t, h.dz(dzAlice, "POST", w.base+"/assets/"+w.asset+"/revisions", map[string]any{"name": long}), 200, "")
	expect(t, h.dz(dzAlice, "POST", w.base+"/listings/change-set", map[string]any{"action": "PUBLISH", "entityType": "ASSET", "entityIdentifier": w.asset}), 400, "ValidationException")
	request := map[string]any{"requestReason": "r", "subscribedListings": []any{map[string]any{"identifier": w.listing}}}
	for name, body := range map[string]map[string]any{
		"user principal":    {"subscribedPrincipals": []any{map[string]any{"user": map[string]any{"identifier": "12345678-1234-1234-1234-123456789012"}}}},
		"no identifier":     {"subscribedPrincipals": []any{map[string]any{"project": map[string]any{}}}},
		"asset scopes":      {"subscribedPrincipals": []any{map[string]any{"project": map[string]any{"identifier": w.consumer}}}, "assetScopes": []any{map[string]any{"assetId": w.asset, "filterIds": []any{"f"}}}},
		"metadata forms":    {"subscribedPrincipals": []any{map[string]any{"project": map[string]any{"identifier": w.consumer}}}, "metadataForms": []any{map[string]any{"formName": "f"}}},
		"asset permissions": {"subscribedPrincipals": []any{map[string]any{"project": map[string]any{"identifier": w.consumer}}}, "assetPermissions": []any{map[string]any{"assetId": w.asset, "permissions": map[string]any{}}}},
		"reason with NUL":   {"subscribedPrincipals": []any{map[string]any{"project": map[string]any{"identifier": w.consumer}}}, "requestReason": "\x00"},
		"token with NUL":    {"subscribedPrincipals": []any{map[string]any{"project": map[string]any{"identifier": w.consumer}}}, "clientToken": "a\x00"},
	} {
		input := map[string]any{}
		for k, v := range request {
			input[k] = v
		}
		for k, v := range body {
			input[k] = v
		}
		if r := h.dz(dzBob, "POST", w.base+"/subscription-requests", input); r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	expect(t, h.dz(dzBob, "GET", w.base+"/subscription-requests?owningUserId=12345678-1234-1234-1234-123456789012", nil), 400, "ValidationException")
	expect(t, h.dz(dzBob, "GET", w.base+"/subscriptions?owningGroupId=12345678-1234-1234-1234-123456789012", nil), 400, "ValidationException")
}

// dzState is a digest of every DataZone table.
func dzState(t *testing.T, h *harness) string {
	t.Helper()
	var b strings.Builder
	for _, table := range []string{"aws_datazone_asset_types", "aws_datazone_assets", "aws_datazone_asset_revisions", "aws_datazone_listings", "aws_datazone_listing_revisions", "aws_datazone_requests", "aws_datazone_subscriptions", "aws_datazone_tokens", "aws_catalog_resources"} {
		rows, err := h.db.Query("SELECT * FROM " + table + " ORDER BY 1, 2")
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(cols))
			pointers := make([]any, len(cols))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&b, "%s %v\n", table, values)
		}
		rows.Close()
	}
	return b.String()
}

func TestDataZoneEdgeRefusals(t *testing.T) {
	w := newDZWorld(t)
	h := w.h
	w.publish(t)
	before := dzState(t, h)
	for _, c := range []struct {
		name, principal, method, path string
		input                         any
		status                        int
		code                          string
	}{
		{"type identifier pattern", dzAlice, "GET", w.base + "/asset-types/a..", nil, 400, "ValidationException"},
		{"type revision", dzAlice, "GET", w.base + "/asset-types/Report?revision=2", nil, 404, "ResourceNotFoundException"},
		{"asset description NUL", dzAlice, "POST", w.base + "/assets", map[string]any{"name": "a", "description": "\x00", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Report"}, 400, "ValidationException"},
		{"revision glossary", dzAlice, "POST", w.base + "/assets/" + w.asset + "/revisions", map[string]any{"name": "a", "glossaryTerms": []any{"g"}}, 400, "ValidationException"},
		{"accept scopes", dzAlice, "PUT", w.base + "/subscription-requests/x/accept", map[string]any{"assetScopes": []any{map[string]any{"assetId": w.asset, "filterIds": []any{"f"}}}}, 400, "ValidationException"},
		{"comment NUL", dzAlice, "PUT", w.base + "/subscription-requests/x/reject", map[string]any{"decisionComment": "\x00"}, 400, "ValidationException"},
		{"missing request", dzAlice, "PUT", w.base + "/subscription-requests/x/reject", map[string]any{}, 404, "ResourceNotFoundException"},
		{"missing subscription", dzAlice, "GET", w.base + "/subscriptions/x", nil, 404, "ResourceNotFoundException"},
		{"missing listing", dzBob, "GET", w.base + "/listings/x", nil, 404, "ResourceNotFoundException"},
		{"missing domain search", dzBob, "POST", "/v2/domains/dzd_missing/listings/search", map[string]any{}, 400, "ValidationException"},
	} {
		r := h.dz(c.principal, c.method, c.path, c.input)
		if r.status != c.status || r.code() != c.code {
			t.Fatalf("%s: want %d %s, got %d %s", c.name, c.status, c.code, r.status, r.raw)
		}
	}
	if dzState(t, h) != before {
		t.Fatal("a refusal changed state")
	}
	// A type of another project cannot type this project's asset.
	expect(t, h.dz(dzBob, "POST", w.base+"/asset-types", map[string]any{"name": "Bobs", "owningProjectIdentifier": w.consumer, "formsInput": map[string]any{}}), 201, "")
	expect(t, h.dz(dzAlice, "POST", w.base+"/assets", map[string]any{"name": "a", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Bobs"}), 400, "ValidationException")
	// An asset that was never published cannot be unpublished.
	other := h.dz(dzAlice, "POST", w.base+"/assets", map[string]any{"name": "draft", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Report"})
	expect(t, h.dz(dzAlice, "POST", w.base+"/listings/change-set", map[string]any{"action": "UNPUBLISH", "entityType": "ASSET", "entityIdentifier": str(other.body["id"])}), 404, "ResourceNotFoundException")
	// A pending request keeps the asset; a token reused with other input
	// conflicts; an approved subscription refuses a second request.
	req := map[string]any{"requestReason": "r", "clientToken": "same", "subscribedListings": []any{map[string]any{"identifier": w.listing}},
		"subscribedPrincipals": []any{map[string]any{"project": map[string]any{"identifier": w.consumer}}}}
	pending := h.dz(dzBob, "POST", w.base+"/subscription-requests", req)
	expect(t, pending, 200, "")
	expect(t, h.dz(dzAlice, "DELETE", w.base+"/assets/"+w.asset, nil), 409, "ConflictException")
	req["requestReason"] = "other"
	expect(t, h.dz(dzBob, "POST", w.base+"/subscription-requests", req), 409, "ConflictException")
	expect(t, h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+str(pending.body["id"])+"/accept", map[string]any{}), 200, "")
	expect(t, w.request(t, dzBob, w.consumer, "more"), 409, "ConflictException")
}

// Records created at the same instant keep their creation order, and every
// list follows its nextToken.
func TestDataZoneTiesAndSubscriptionPages(t *testing.T) {
	w := newDZWorld(t)
	h := w.h
	w.publish(t)
	var subs []string
	for i := 0; i < 3; i++ {
		p := h.dz(dzBob, "POST", w.base+"/projects", map[string]any{"name": fmt.Sprint("consumer-", i)})
		req := w.request(t, dzBob, str(p.body["id"]), "tie")
		expect(t, h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+str(req.body["id"])+"/accept", map[string]any{}), 200, "")
	}
	for _, order := range []string{"", "&sortOrder=DESCENDING"} {
		var got []string
		token := ""
		for pages := 0; pages < 5; pages++ {
			path := w.base + "/subscriptions?maxResults=1" + order
			if token != "" {
				path += "&nextToken=" + token
			}
			r := h.dz(dzAlice, "GET", path, nil)
			got = append(got, str(r.body["items"].([]any)[0].(map[string]any)["id"]))
			if token = str(r.body["nextToken"]); token == "" {
				break
			}
		}
		if len(got) != 3 {
			t.Fatalf("pages %v", got)
		}
		if order == "" {
			subs = got
		} else if got[0] != subs[2] || got[2] != subs[0] {
			t.Fatalf("descending %v, ascending %v", got, subs)
		}
	}
	requests := h.dz(dzAlice, "GET", w.base+"/subscription-requests?status=ACCEPTED&sortOrder=DESCENDING", nil).body["items"].([]any)
	asc := h.dz(dzAlice, "GET", w.base+"/subscription-requests?status=ACCEPTED", nil).body["items"].([]any)
	if len(requests) != 3 || requests[0].(map[string]any)["id"] != asc[2].(map[string]any)["id"] {
		t.Fatalf("request ties: %v / %v", requests, asc)
	}
	// A list that shrinks below a token's offset continues at its end.
	first := h.dz(dzAlice, "GET", w.base+"/subscriptions?maxResults=2", nil)
	token := str(first.body["nextToken"])
	for _, id := range subs[:2] {
		expect(t, h.dz(dzAlice, "PUT", w.base+"/subscriptions/"+id+"/revoke", map[string]any{}), 200, "")
	}
	rest := h.dz(dzAlice, "GET", w.base+"/subscriptions?maxResults=2&nextToken="+token, nil)
	expect(t, rest, 200, "")
	if len(rest.body["items"].([]any)) != 0 || rest.body["nextToken"] != nil {
		t.Fatalf("shrunk list: %s", rest.raw)
	}
}
