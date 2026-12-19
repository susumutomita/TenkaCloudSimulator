package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// dzOperations lists every bound native operation with a request against a
// published world: the subscription request rid and subscription sid exist.
func dzOperations(w *dzWorld, rid, sid string) []struct {
	op, method, path string
	input            any
	allowed          int
} {
	b := w.base
	return []struct {
		op, method, path string
		input            any
		allowed          int
	}{
		{"CreateAssetType", "POST", b + "/asset-types", map[string]any{"name": "Other", "owningProjectIdentifier": w.publisher, "formsInput": map[string]any{}}, 201},
		{"GetAssetType", "GET", b + "/asset-types/Report", nil, 200},
		{"CreateAsset", "POST", b + "/assets", map[string]any{"name": "second", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Report"}, 201},
		{"CreateAssetRevision", "POST", b + "/assets/" + w.asset + "/revisions", map[string]any{"name": "renamed"}, 200},
		{"GetAsset", "GET", b + "/assets/" + w.asset, nil, 200},
		{"ListAssetRevisions", "GET", b + "/assets/" + w.asset + "/revisions", nil, 200},
		{"GetListing", "GET", b + "/listings/" + w.listing, nil, 200},
		{"SearchListings", "POST", b + "/listings/search", map[string]any{}, 200},
		{"GetSubscriptionRequestDetails", "GET", b + "/subscription-requests/" + rid, nil, 200},
		{"ListSubscriptionRequests", "GET", b + "/subscription-requests?status=ACCEPTED", nil, 200},
		{"ListSubscriptions", "GET", b + "/subscriptions", nil, 200},
		{"GetSubscription", "GET", b + "/subscriptions/" + sid, nil, 200},
		{"RevokeSubscription", "PUT", b + "/subscriptions/" + sid + "/revoke", map[string]any{}, 200},
		{"CreateListingChangeSet", "POST", b + "/listings/change-set", map[string]any{"action": "UNPUBLISH", "entityType": "ASSET", "entityIdentifier": w.asset}, 200},
		{"DeleteAsset", "DELETE", b + "/assets/" + w.asset, nil, 204},
		{"DeleteAssetType", "DELETE", b + "/asset-types/Other", nil, 204},
	}
}

// dzAccepted publishes, requests as bob and accepts as alice.
func (w *dzWorld) accepted(t *testing.T) (rid, sid string) {
	t.Helper()
	w.publish(t)
	req := w.request(t, dzBob, w.consumer, "access")
	rid = str(req.body["id"])
	expect(t, w.h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+rid+"/accept", map[string]any{}), 200, "")
	subs := w.h.dz(dzAlice, "GET", w.base+"/subscriptions", nil)
	sid = str(subs.body["items"].([]any)[0].(map[string]any)["id"])
	return rid, sid
}

func TestDataZoneAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	w := newDZWorld(t)
	h := w.h
	rid, sid := w.accepted(t)
	decision := ""
	var calls []string
	h.engine.cfg.Authorize = func(_ context.Context, principal, action, resource string) (string, error) {
		calls = append(calls, principal+" "+action+" "+resource)
		if decision != "" && strings.HasPrefix(action, "datazone:") {
			return decision, nil
		}
		return "allowed", nil
	}
	ops := dzOperations(w, rid, sid)
	for _, d := range []string{"implicit-deny", "explicit-deny"} {
		decision = d
		for _, c := range ops {
			before := dzState(t, h)
			// A denied caller learns nothing, not even whether the domain exists.
			for _, path := range []string{c.path, strings.Replace(c.path, w.domain, "dzd_missing", 1)} {
				r := h.dz(dzAlice, c.method, path, c.input)
				if r.status != 403 || r.code() != "AccessDeniedException" {
					t.Fatalf("%s %s %s: want 403, got %d %s", d, c.op, path, r.status, r.raw)
				}
			}
			if dzState(t, h) != before {
				t.Fatalf("%s %s changed state", d, c.op)
			}
		}
	}
	decision = ""
	for _, c := range ops {
		calls = nil
		r := h.dz(dzAlice, c.method, c.path, c.input)
		if r.status != c.allowed {
			t.Fatalf("allowed %s: want %d, got %d %s", c.op, c.allowed, r.status, r.raw)
		}
		if len(calls) != 1 || calls[0] != dzAlice+" datazone:"+c.op+" *" {
			t.Fatalf("%s evaluated %v", c.op, calls)
		}
	}
	// The remaining operations: request, decide and withdraw.
	expect(t, h.dz(dzAlice, "POST", w.base+"/listings/change-set", map[string]any{"action": "PUBLISH", "entityType": "ASSET", "entityIdentifier": str(h.dz(dzAlice, "POST", w.base+"/assets", map[string]any{"name": "third", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Report"}).body["id"])}), 200, "")
	listing := str(h.dz(dzBob, "POST", w.base+"/listings/search", map[string]any{"searchText": "third"}).body["items"].([]any)[0].(map[string]any)["assetListing"].(map[string]any)["listingId"])
	w.listing = listing
	for _, op := range []string{"CreateSubscriptionRequest", "AcceptSubscriptionRequest", "RejectSubscriptionRequest", "DeleteSubscriptionRequest"} {
		for _, d := range []string{"implicit-deny", "explicit-deny"} {
			decision = d
			before := dzState(t, h)
			var r reply
			switch op {
			case "CreateSubscriptionRequest":
				r = w.request(t, dzBob, w.consumer, "denied")
			case "AcceptSubscriptionRequest":
				r = h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+rid+"/accept", map[string]any{})
			case "RejectSubscriptionRequest":
				r = h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+rid+"/reject", map[string]any{})
			default:
				r = h.dz(dzBob, "DELETE", w.base+"/subscription-requests/"+rid, nil)
			}
			if r.status != 403 || dzState(t, h) != before {
				t.Fatalf("%s %s: %d %s", d, op, r.status, r.raw)
			}
		}
	}
	decision = ""
	calls = nil
	pending := w.request(t, dzBob, w.consumer, "allowed")
	expect(t, pending, 200, "")
	if len(calls) != 1 || calls[0] != dzBob+" datazone:CreateSubscriptionRequest *" {
		t.Fatalf("create request evaluated %v", calls)
	}
	calls = nil
	expect(t, h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+str(pending.body["id"])+"/reject", map[string]any{}), 200, "")
	expect(t, h.dz(dzBob, "DELETE", w.base+"/subscription-requests/"+str(pending.body["id"]), nil), 204, "")
	if len(calls) != 2 || calls[0] != dzAlice+" datazone:RejectSubscriptionRequest *" || calls[1] != dzBob+" datazone:DeleteSubscriptionRequest *" {
		t.Fatalf("decide and delete evaluated %v", calls)
	}
}

// Project membership decides who may act once IAM allows the call. A caller
// that owns no project of the domain cannot search or read listings.
func TestDataZoneProjectMembershipIsEnforced(t *testing.T) {
	w := newDZWorld(t)
	h := w.h
	rid, sid := w.accepted(t)
	for _, c := range []struct {
		name, principal, method, path string
		input                         any
	}{
		{"search", dzEve, "POST", w.base + "/listings/search", map[string]any{}},
		{"listing", dzEve, "GET", w.base + "/listings/" + w.listing, nil},
		{"asset type", dzBob, "GET", w.base + "/asset-types/Report", nil},
		{"delete asset type", dzBob, "DELETE", w.base + "/asset-types/Report", nil},
		{"asset", dzBob, "GET", w.base + "/assets/" + w.asset, nil},
		{"revisions", dzBob, "GET", w.base + "/assets/" + w.asset + "/revisions", nil},
		{"new revision", dzBob, "POST", w.base + "/assets/" + w.asset + "/revisions", map[string]any{"name": "x"}},
		{"publish", dzBob, "POST", w.base + "/listings/change-set", map[string]any{"action": "UNPUBLISH", "entityType": "ASSET", "entityIdentifier": w.asset}},
		{"delete asset", dzBob, "DELETE", w.base + "/assets/" + w.asset, nil},
		{"request", dzEve, "GET", w.base + "/subscription-requests/" + rid, nil},
		{"subscription", dzEve, "GET", w.base + "/subscriptions/" + sid, nil},
		{"revoke", dzBob, "PUT", w.base + "/subscriptions/" + sid + "/revoke", map[string]any{}},
	} {
		before := dzState(t, h)
		r := h.dz(c.principal, c.method, c.path, c.input)
		if r.status != 403 || r.code() != "AccessDeniedException" || dzState(t, h) != before {
			t.Fatalf("%s: %d %s", c.name, r.status, r.raw)
		}
	}
	// Lists show only the records of the caller's projects.
	for _, path := range []string{"/subscription-requests?status=ACCEPTED", "/subscriptions"} {
		if r := h.dz(dzEve, "GET", w.base+path, nil); len(r.body["items"].([]any)) != 0 {
			t.Fatalf("%s listed for a non-member: %s", path, r.raw)
		}
		for _, p := range []string{dzAlice, dzBob} {
			if r := h.dz(p, "GET", w.base+path, nil); len(r.body["items"].([]any)) != 1 {
				t.Fatalf("%s for %s: %s", path, p, r.raw)
			}
		}
	}
	for _, filter := range []string{"owningProjectId=" + w.publisher, "approverProjectId=" + w.consumer, "subscribedListingId=other"} {
		if r := h.dz(dzBob, "GET", w.base+"/subscriptions?"+filter, nil); len(r.body["items"].([]any)) != 0 {
			t.Fatalf("filter %s: %s", filter, r.raw)
		}
		if r := h.dz(dzBob, "GET", w.base+"/subscription-requests?status=ACCEPTED&"+filter, nil); len(r.body["items"].([]any)) != 0 {
			t.Fatalf("request filter %s: %s", filter, r.raw)
		}
	}
	if r := h.dz(dzBob, "GET", w.base+"/subscriptions?subscriptionRequestIdentifier=other", nil); len(r.body["items"].([]any)) != 0 {
		t.Fatalf("request identifier filter: %s", r.raw)
	}
	if r := h.dz(dzBob, "GET", w.base+"/subscriptions?status=CANCELLED", nil); len(r.body["items"].([]any)) != 0 {
		t.Fatalf("cancelled: %s", r.raw)
	}
}

// Projects stored by the previous release say createdBy simulator; they
// belong to the team administrator and to no participant.
func TestDataZoneProjectsOfThePreviousReleaseBelongToTheAdministrator(t *testing.T) {
	h := newHarness(t, dataZone)
	domain := h.dz("", "POST", "/v2/domains", map[string]any{"name": "legacy", "domainExecutionRole": "arn:aws:iam::000000000000:role/dz"})
	did := str(domain.body["id"])
	base := "/v2/domains/" + did
	arn := "arn:aws:datazone:us-east-1:000000000000:domain/" + did + "/project/legacyproject1"
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('datazone','us-east-1','project','`+did+`','legacyproject1','old','`+arn+`',
		'{"createdAt":"2026-11-06T12:00:00Z","createdBy":"simulator","domainId":"`+did+`","id":"legacyproject1","lastUpdatedAt":"2026-11-06T12:00:00Z","name":"old","projectStatus":"ACTIVE","updatedAt":"2026-11-06T12:00:00Z"}','{}',900,1)`)
	if got := h.dz("", "GET", base+"/projects/legacyproject1", nil); got.status != 200 || got.body["createdBy"] != "simulator" {
		t.Fatalf("legacy project: %s", got.raw)
	}
	input := map[string]any{"name": "T", "owningProjectIdentifier": "legacyproject1", "formsInput": map[string]any{}}
	expect(t, h.dz(dzAlice, "POST", base+"/asset-types", input), 403, "AccessDeniedException")
	created := h.dz("", "POST", base+"/asset-types", input)
	expect(t, created, 201, "")
	if created.body["createdBy"] != "simulator-admin" {
		t.Fatalf("administrator: %s", created.raw)
	}
	expect(t, h.dz("simulator-admin", "GET", base+"/asset-types/T", nil), 200, "")
	expect(t, h.dz("", "DELETE", base+"/projects/legacyproject1", nil), 400, "ValidationException")
	expect(t, h.dz("", "DELETE", base+"/asset-types/T", nil), 204, "")
	expect(t, h.dz("", "DELETE", base+"/projects/legacyproject1", nil), 204, "")
}

func TestDataZoneStateSurvivesRestart(t *testing.T) {
	w := newDZWorld(t)
	h := w.h
	rid, sid := w.accepted(t)
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{dataZone})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if r := h.dz(dzBob, "GET", w.base+"/subscriptions/"+sid, nil); r.body["status"] != "APPROVED" || r.body["subscriptionRequestId"] != rid {
		t.Fatalf("after restart: %s", r.raw)
	}
	if r := h.dz(dzBob, "GET", w.base+"/subscription-requests/"+rid, nil); r.body["status"] != "ACCEPTED" {
		t.Fatalf("request after restart: %s", r.raw)
	}
	if r := h.dz(dzBob, "POST", w.base+"/listings/search", map[string]any{}); len(r.body["items"].([]any)) != 1 {
		t.Fatalf("search after restart: %s", r.raw)
	}
}

func TestDataZoneRegionsAreIsolated(t *testing.T) {
	w := newDZWorld(t)
	h := w.h
	rid, sid := w.accepted(t)
	tokyo := func(method, path string, input any) reply {
		return h.dzCall(dzAlice, "ap-northeast-1", method, path, input)
	}
	before := dzState(t, h)
	for _, c := range dzOperations(w, rid, sid) {
		r := tokyo(c.method, c.path, c.input)
		want := 404
		if c.op == "CreateAssetType" || c.op == "SearchListings" {
			want = 400
		}
		if r.status != want {
			t.Fatalf("%s in another Region: %d %s", c.op, r.status, r.raw)
		}
	}
	// A domain row with the same ID in the other Region does not reach the
	// records of this one.
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		SELECT service,'ap-northeast-1',kind,parent,id,name,replace(arn,'us-east-1','ap-northeast-1'),document,tags,seq+5000,1
		FROM aws_catalog_resources WHERE service='datazone' AND id IN ('`+w.domain+`','`+w.publisher+`','`+w.consumer+`')`)
	for _, c := range dzOperations(w, rid, sid) {
		if c.op == "CreateAssetType" || c.op == "SearchListings" || c.op == "ListSubscriptions" || c.op == "ListSubscriptionRequests" {
			continue
		}
		if r := tokyo(c.method, c.path, c.input); r.status != 404 {
			t.Fatalf("%s reached another Region's record: %d %s", c.op, r.status, r.raw)
		}
	}
	for _, path := range []string{"/subscriptions", "/subscription-requests?status=ACCEPTED"} {
		if r := tokyo("GET", w.base+path, nil); r.status != 200 || len(r.body["items"].([]any)) != 0 {
			t.Fatalf("%s across Regions: %s", path, r.raw)
		}
	}
	if r := tokyo("POST", w.base+"/listings/search", map[string]any{}); r.status != 200 || len(r.body["items"].([]any)) != 0 {
		t.Fatalf("search across Regions: %s", r.raw)
	}
	inject(t, h.db, "DELETE FROM aws_catalog_resources WHERE region='ap-northeast-1'")
	if dzState(t, h) != before {
		t.Fatal("another Region changed state")
	}
}

func TestDataZoneClientTokensReplayAndRejectMismatch(t *testing.T) {
	w := newDZWorld(t)
	h := w.h
	w.publish(t)
	asset := map[string]any{"name": "tokened", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Report", "clientToken": "tok-1"}
	first := h.dz(dzAlice, "POST", w.base+"/assets", asset)
	again := h.dz(dzAlice, "POST", w.base+"/assets", asset)
	if first.status != 201 || again.status != 201 || first.body["id"] != again.body["id"] {
		t.Fatalf("replay: %s / %s", first.raw, again.raw)
	}
	asset["name"] = "changed"
	expect(t, h.dz(dzAlice, "POST", w.base+"/assets", asset), 409, "ConflictException")
	id := str(first.body["id"])
	revision := map[string]any{"name": "r2", "clientToken": "tok-2"}
	r1 := h.dz(dzAlice, "POST", w.base+"/assets/"+id+"/revisions", revision)
	r2 := h.dz(dzAlice, "POST", w.base+"/assets/"+id+"/revisions", revision)
	if r1.body["revision"] != "2" || r2.body["revision"] != "2" {
		t.Fatalf("revision replay: %s / %s", r1.raw, r2.raw)
	}
	change := map[string]any{"action": "PUBLISH", "entityType": "ASSET", "entityIdentifier": id, "clientToken": "tok-3"}
	c1 := h.dz(dzAlice, "POST", w.base+"/listings/change-set", change)
	c2 := h.dz(dzAlice, "POST", w.base+"/listings/change-set", change)
	if c1.body["listingId"] != c2.body["listingId"] || c2.body["listingRevision"] != "1" {
		t.Fatalf("change set replay: %s / %s", c1.raw, c2.raw)
	}
	listing := str(c1.body["listingId"])
	sub := map[string]any{"requestReason": "r", "clientToken": "tok-4", "subscribedListings": []any{map[string]any{"identifier": listing}},
		"subscribedPrincipals": []any{map[string]any{"project": map[string]any{"identifier": w.consumer}}}}
	s1 := h.dz(dzBob, "POST", w.base+"/subscription-requests", sub)
	s2 := h.dz(dzBob, "POST", w.base+"/subscription-requests", sub)
	if s1.body["id"] != s2.body["id"] || s2.status != 200 {
		t.Fatalf("request replay: %s / %s", s1.raw, s2.raw)
	}
	// Tokens belong to the caller: the same token from another principal is
	// a new request (and here a refused one).
	expect(t, h.dz(dzEve, "POST", w.base+"/subscription-requests", sub), 403, "AccessDeniedException")
	// A deleted record is not created again by a replay.
	expect(t, h.dz(dzBob, "DELETE", w.base+"/subscription-requests/"+str(s1.body["id"]), nil), 204, "")
	expect(t, h.dz(dzBob, "POST", w.base+"/subscription-requests", sub), 409, "ConflictException")
	expect(t, h.dz(dzAlice, "POST", w.base+"/listings/change-set", map[string]any{"action": "UNPUBLISH", "entityType": "ASSET", "entityIdentifier": id}), 200, "")
	expect(t, h.dz(dzAlice, "DELETE", w.base+"/assets/"+id, nil), 204, "")
	asset["name"] = "tokened"
	expect(t, h.dz(dzAlice, "POST", w.base+"/assets", asset), 409, "ConflictException")
	// Records expire after a day.
	h.now = h.now.Add(24*time.Hour + time.Millisecond)
	again = h.dz(dzAlice, "POST", w.base+"/assets", asset)
	if again.status != 201 || again.body["id"] == first.body["id"] {
		t.Fatalf("expired token: %s", again.raw)
	}
}

func TestDataZoneLimitsAreCountedInTheWriteTransaction(t *testing.T) {
	w := newDZWorld(t)
	h := w.h
	w.publish(t)
	var domainARN, projectARN string
	_ = h.db.QueryRow("SELECT arn FROM aws_catalog_resources WHERE kind='domain'").Scan(&domainARN)
	_ = h.db.QueryRow("SELECT arn FROM aws_catalog_resources WHERE kind='project' AND id=?", w.publisher).Scan(&projectARN)
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_datazone_asset_types SELECT '%s','T'||i,'%s','',0,'x',10000+i FROM n`, dzMaxAssetTypes-1, domainARN, projectARN))
	expect(t, h.dz(dzAlice, "POST", w.base+"/asset-types", map[string]any{"name": "Full", "owningProjectIdentifier": w.publisher, "formsInput": map[string]any{}}), 402, "ServiceQuotaExceededException")
	inject(t, h.db, "DELETE FROM aws_datazone_asset_types WHERE name='T1'")
	expect(t, h.dz(dzAlice, "POST", w.base+"/asset-types", map[string]any{"name": "Full", "owningProjectIdentifier": w.publisher, "formsInput": map[string]any{}}), 201, "")

	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_datazone_assets SELECT 'a'||i,'%s','%s','Report',1,20000+i FROM n`, dzMaxAssets-1, domainARN, projectARN))
	expect(t, h.dz(dzAlice, "POST", w.base+"/assets", map[string]any{"name": "full", "owningProjectIdentifier": w.publisher, "typeIdentifier": "Report"}), 402, "ServiceQuotaExceededException")
	inject(t, h.db, "DELETE FROM aws_datazone_assets WHERE id LIKE 'a%'")

	for i := 2; i <= dzMaxAssetRevisions; i++ {
		expect(t, h.dz(dzAlice, "POST", w.base+"/assets/"+w.asset+"/revisions", map[string]any{"name": fmt.Sprint("r", i)}), 200, "")
	}
	expect(t, h.dz(dzAlice, "POST", w.base+"/assets/"+w.asset+"/revisions", map[string]any{"name": "one too many"}), 409, "ConflictException")
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_datazone_listing_revisions SELECT '%s',i,1,0,'x' FROM n`, dzMaxListingRevisions, w.listing),
		fmt.Sprintf("UPDATE aws_datazone_listings SET revision=%d WHERE id='%s'", dzMaxListingRevisions, w.listing))
	expect(t, h.dz(dzAlice, "POST", w.base+"/listings/change-set", map[string]any{"action": "PUBLISH", "entityType": "ASSET", "entityIdentifier": w.asset, "entityRevision": "2"}), 402, "ServiceQuotaExceededException")

	var consumerARN string
	_ = h.db.QueryRow("SELECT arn FROM aws_catalog_resources WHERE kind='project' AND id=?", w.consumer).Scan(&consumerARN)
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_datazone_requests SELECT 'q'||i,'%s','%s',1,'%s','%s','r','REJECTED','','x',0,'x',0,'x',30000+i FROM n`, dzMaxRequests, domainARN, w.listing, projectARN, consumerARN))
	expect(t, w.request(t, dzBob, w.consumer, "full"), 402, "ServiceQuotaExceededException")
}

func TestDataZoneListsPageAndSort(t *testing.T) {
	w := newDZWorld(t)
	h := w.h
	w.publish(t)
	var listings []string
	for i := 0; i < 3; i++ {
		h.now = h.now.Add(time.Second)
		a := h.dz(dzAlice, "POST", w.base+"/assets", map[string]any{"name": fmt.Sprint("extra ", i), "owningProjectIdentifier": w.publisher, "typeIdentifier": "Report"})
		l := h.dz(dzAlice, "POST", w.base+"/listings/change-set", map[string]any{"action": "PUBLISH", "entityType": "ASSET", "entityIdentifier": str(a.body["id"])})
		listings = append(listings, str(l.body["listingId"]))
	}
	// Search pages follow the nextToken and count every match.
	var seen []string
	token := ""
	for pages := 0; pages < 5; pages++ {
		body := map[string]any{"maxResults": 1, "searchText": "extra"}
		if token != "" {
			body["nextToken"] = token
		}
		r := h.dz(dzBob, "POST", w.base+"/listings/search", body)
		expect(t, r, 200, "")
		if r.body["totalMatchCount"] != json.Number("3") {
			t.Fatalf("total: %s", r.raw)
		}
		for _, item := range r.body["items"].([]any) {
			seen = append(seen, str(item.(map[string]any)["assetListing"].(map[string]any)["listingId"]))
		}
		token = str(r.body["nextToken"])
		if token == "" {
			break
		}
	}
	if strings.Join(seen, ",") != strings.Join(listings, ",") {
		t.Fatalf("search pages %v, want %v", seen, listings)
	}
	expect(t, h.dz(dzBob, "POST", w.base+"/listings/search", map[string]any{"searchText": "other", "nextToken": pageToken("SearchListings", "us-east-1", dzBob+"\x00x\x00extra", 1)}), 400, "ValidationException")

	// Requests sorted by creation or update time, in either order, page by
	// offset.
	var ids []string
	for _, l := range listings {
		h.now = h.now.Add(time.Second)
		w.listing = l
		ids = append(ids, str(w.request(t, dzBob, w.consumer, "r").body["id"]))
	}
	h.now = h.now.Add(time.Second)
	expect(t, h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+ids[0]+"/reject", map[string]any{}), 200, "")
	collect := func(path string) []string {
		var out []string
		token := ""
		for pages := 0; pages < 5; pages++ {
			p := path + "&maxResults=2"
			if token != "" {
				p += "&nextToken=" + token
			}
			r := h.dz(dzBob, "GET", w.base+p, nil)
			expect(t, r, 200, "")
			for _, item := range r.body["items"].([]any) {
				out = append(out, str(item.(map[string]any)["id"]))
			}
			if token = str(r.body["nextToken"]); token == "" {
				return out
			}
		}
		t.Fatalf("%s did not end", path)
		return nil
	}
	if got := collect("/subscription-requests?status=PENDING"); strings.Join(got, ",") != ids[1]+","+ids[2] {
		t.Fatalf("pending ascending: %v", got)
	}
	if got := collect("/subscription-requests?status=PENDING&sortOrder=DESCENDING"); strings.Join(got, ",") != ids[2]+","+ids[1] {
		t.Fatalf("pending descending: %v", got)
	}
	// Accept the oldest pending request later so its update time is newest.
	h.now = h.now.Add(time.Second)
	expect(t, h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+ids[1]+"/accept", map[string]any{}), 200, "")
	h.now = h.now.Add(time.Second)
	expect(t, h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+ids[2]+"/accept", map[string]any{}), 200, "")
	all := []string{}
	for _, status := range []string{"ACCEPTED", "REJECTED"} {
		all = append(all, collect("/subscription-requests?status="+status+"&sortBy=UPDATED_AT&sortOrder=DESCENDING")...)
	}
	if strings.Join(all, ",") != ids[2]+","+ids[1]+","+ids[0] {
		t.Fatalf("by update: %v", all)
	}
	subs := collect("/subscriptions?sortBy=UPDATED_AT")
	if len(subs) != 2 {
		t.Fatalf("subscriptions: %v", subs)
	}
	expect(t, h.dz(dzAlice, "PUT", w.base+"/subscriptions/"+subs[0]+"/revoke", map[string]any{}), 200, "")
	h.now = h.now.Add(time.Second)
	if got := collect("/subscriptions?status=REVOKED&sortOrder=DESCENDING"); strings.Join(got, ",") != subs[0] {
		t.Fatalf("revoked: %v", got)
	}
	// A token is bound to its filters.
	r := h.dz(dzBob, "GET", w.base+"/subscription-requests?status=ACCEPTED&maxResults=1", nil)
	expect(t, h.dz(dzBob, "GET", w.base+"/subscription-requests?status=REJECTED&nextToken="+str(r.body["nextToken"]), nil), 400, "ValidationException")
}

func TestDataZoneConcurrentDecisionsKeepOneOutcome(t *testing.T) {
	w := newDZWorld(t)
	h := w.h
	w.publish(t)
	rid := str(w.request(t, dzBob, w.consumer, "race").body["id"])
	var mu sync.Mutex
	codes := map[int]int{}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			action := []string{"accept", "reject"}[i%2]
			r := h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+rid+"/"+action, map[string]any{})
			mu.Lock()
			codes[r.status]++
			mu.Unlock()
		}(i)
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := h.dz(dzAlice, "POST", w.base+"/assets/"+w.asset+"/revisions", map[string]any{"name": "concurrent"})
			mu.Lock()
			codes[a.status]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if codes[500] != 0 || codes[200] != 9 || codes[409] != 15 {
		t.Fatalf("outcomes %v", codes)
	}
	var revisions int
	_ = h.db.QueryRow("SELECT latest FROM aws_datazone_assets WHERE id=?", w.asset).Scan(&revisions)
	if revisions != 9 {
		t.Fatalf("revisions %d", revisions)
	}
}

func TestDataZoneUnboundOperationsAnswer501(t *testing.T) {
	h := newHarness(t, dataZone)
	for _, c := range []struct{ method, path string }{
		{"POST", "/v2/domains/dzd_x/form-types"},
		{"POST", "/v2/domains/dzd_x/glossaries"},
		{"PUT", "/v2/domains/dzd_x/subscriptions/s1/cancel"},
		{"POST", "/v2/domains/dzd_x/subscription-grants"},
	} {
		expect(t, h.dz(dzAlice, c.method, c.path, map[string]any{}), 501, "UnknownOperationException")
	}
}

// Every DataZone write and read reports an injected storage failure as HTTP
// 500 and leaves every table as it was.
func TestDataZoneStorageFaultsAreReportedWithoutPartialState(t *testing.T) {
	type fixture struct{ w *dzWorld }
	cases := map[string]func(f fixture) reply{
		"CreateAssetType": func(f fixture) reply {
			return f.w.h.dz(dzAlice, "POST", f.w.base+"/asset-types", map[string]any{"name": "Other", "owningProjectIdentifier": f.w.publisher, "formsInput": map[string]any{}})
		},
		"CreateAsset": func(f fixture) reply {
			return f.w.h.dz(dzAlice, "POST", f.w.base+"/assets", map[string]any{"name": "n", "owningProjectIdentifier": f.w.publisher, "typeIdentifier": "Report", "clientToken": "t"})
		},
		"CreateAssetRevision": func(f fixture) reply {
			return f.w.h.dz(dzAlice, "POST", f.w.base+"/assets/"+f.w.asset+"/revisions", map[string]any{"name": "n", "clientToken": "t"})
		},
		"Publish": func(f fixture) reply {
			return f.w.h.dz(dzAlice, "POST", f.w.base+"/listings/change-set", map[string]any{"action": "PUBLISH", "entityType": "ASSET", "entityIdentifier": f.w.asset, "entityRevision": "1", "clientToken": "t"})
		},
		"PublishFirst": func(f fixture) reply {
			return f.w.h.dz(dzAlice, "POST", f.w.base+"/listings/change-set", map[string]any{"action": "PUBLISH", "entityType": "ASSET", "entityIdentifier": "asset00000004"})
		},
		"Republish": func(f fixture) reply {
			return f.w.h.dz(dzAlice, "POST", f.w.base+"/listings/change-set", map[string]any{"action": "PUBLISH", "entityType": "ASSET", "entityIdentifier": "asset00000003"})
		},
		"Unpublish": func(f fixture) reply {
			return f.w.h.dz(dzAlice, "POST", f.w.base+"/listings/change-set", map[string]any{"action": "UNPUBLISH", "entityType": "ASSET", "entityIdentifier": f.w.asset})
		},
		"CreateSubscriptionRequest": func(f fixture) reply {
			return f.w.request(f.w.h.t, dzBob, "bobproject002", "fault")
		},
		"AutoApprovedRequest": func(f fixture) reply {
			return f.w.h.dz(dzAlice, "POST", f.w.base+"/subscription-requests", map[string]any{"requestReason": "own", "subscribedListings": []any{map[string]any{"identifier": f.w.listing}},
				"subscribedPrincipals": []any{map[string]any{"project": map[string]any{"identifier": "aliceconsumer1"}}}})
		},
		"Accept": func(f fixture) reply {
			return f.w.h.dz(dzAlice, "PUT", f.w.base+"/subscription-requests/pending00001/accept", map[string]any{"decisionComment": "ok"})
		},
		"Reject": func(f fixture) reply {
			return f.w.h.dz(dzAlice, "PUT", f.w.base+"/subscription-requests/pending00001/reject", map[string]any{})
		},
		"DeleteSubscriptionRequest": func(f fixture) reply {
			return f.w.h.dz(dzBob, "DELETE", f.w.base+"/subscription-requests/pending00001", nil)
		},
		"RevokeSubscription": func(f fixture) reply {
			return f.w.h.dz(dzAlice, "PUT", f.w.base+"/subscriptions/subscription01/revoke", map[string]any{})
		},
		"DeleteAsset": func(f fixture) reply {
			return f.w.h.dz(dzAlice, "DELETE", f.w.base+"/assets/asset00000003", nil)
		},
		"DeleteAssetType": func(f fixture) reply {
			return f.w.h.dz(dzAlice, "DELETE", f.w.base+"/asset-types/Spare", nil)
		},
		"DeleteProject": func(f fixture) reply {
			return f.w.h.dz(dzAlice, "DELETE", f.w.base+"/projects/aliceconsumer1", nil)
		},
		"GetAssetType": func(f fixture) reply { return f.w.h.dz(dzAlice, "GET", f.w.base+"/asset-types/Report", nil) },
		"GetAsset":     func(f fixture) reply { return f.w.h.dz(dzAlice, "GET", f.w.base+"/assets/"+f.w.asset, nil) },
		"ListAssetRevisions": func(f fixture) reply {
			return f.w.h.dz(dzAlice, "GET", f.w.base+"/assets/"+f.w.asset+"/revisions", nil)
		},
		"GetListing":     func(f fixture) reply { return f.w.h.dz(dzBob, "GET", f.w.base+"/listings/"+f.w.listing, nil) },
		"SearchListings": func(f fixture) reply { return f.w.h.dz(dzBob, "POST", f.w.base+"/listings/search", map[string]any{}) },
		"GetSubscriptionRequestDetails": func(f fixture) reply {
			return f.w.h.dz(dzBob, "GET", f.w.base+"/subscription-requests/pending00001", nil)
		},
		"ListSubscriptionRequests": func(f fixture) reply {
			return f.w.h.dz(dzBob, "GET", f.w.base+"/subscription-requests", nil)
		},
		"ListSubscriptions": func(f fixture) reply { return f.w.h.dz(dzBob, "GET", f.w.base+"/subscriptions", nil) },
		"GetSubscription": func(f fixture) reply {
			return f.w.h.dz(dzBob, "GET", f.w.base+"/subscriptions/subscription01", nil)
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
				engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
					Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{dataZone})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				f := fixture{w: dzSeed(t, h)}
				return func(context.Context) error {
					r := call(f)
					if r.status < 300 {
						return nil
					}
					if r.status != 500 {
						t.Fatalf("storage fault misreported: %d %s", r.status, r.raw)
					}
					return fmt.Errorf("%s: %s", name, r.raw)
				}
			})
		})
	}
}

// dzSeed writes a published world with fixed IDs straight into the store:
// a pending request, an approved subscription of a second listing, a spare
// asset type, a second asset and a project of alice with no records.
func dzSeed(t *testing.T, h *harness) *dzWorld {
	t.Helper()
	w := &dzWorld{h: h, domain: "dzd_seed00001", publisher: "publisher0001", consumer: "consumer00001", assetType: "Report", asset: "asset00000001", listing: "listing000001"}
	w.base = "/v2/domains/" + w.domain
	d := "arn:aws:datazone:us-east-1:000000000000:domain/" + w.domain
	project := func(id, owner string) string {
		return fmt.Sprintf(`INSERT INTO aws_catalog_resources VALUES('datazone','us-east-1','project','%s','%s','%s','%s/project/%s','{"createdBy":"%s","domainId":"%s","id":"%s","name":"%s","projectStatus":"ACTIVE","createdAt":"2026-11-06T12:00:00Z","lastUpdatedAt":"2026-11-06T12:00:00Z"}','{}',%d,1)`,
			w.domain, id, id, d, id, owner, w.domain, id, id, len(id)+len(owner))
	}
	p, c := d+"/project/"+w.publisher, d+"/project/"+w.consumer
	inject(t, h.db,
		`INSERT INTO aws_catalog_resources VALUES('datazone','us-east-1','domain','','`+w.domain+`','seed','`+d+`','{"id":"`+w.domain+`","name":"seed","status":"AVAILABLE","domainVersion":"V1","createdAt":"2026-11-06T12:00:00Z","lastUpdatedAt":"2026-11-06T12:00:00Z"}','{}',1,1)`,
		project(w.publisher, dzAlice), project(w.consumer, dzBob), project("aliceconsumer1", dzAlice), project("bobproject002", dzBob),
		`INSERT INTO aws_datazone_asset_types VALUES('`+d+`','Report','`+p+`','',1,'alice',100),('`+d+`','Spare','`+p+`','',1,'alice',101)`,
		`INSERT INTO aws_datazone_assets VALUES('`+w.asset+`','`+d+`','`+p+`','Report',1,102),('`+w.asset+`x','`+d+`','`+p+`','Report',1,103),('asset00000003','`+d+`','`+p+`','Report',1,109),('asset00000004','`+d+`','`+p+`','Report',1,113)`,
		`INSERT INTO aws_datazone_asset_revisions VALUES('`+w.asset+`',1,'sales','desc',1,'alice'),('`+w.asset+`x',1,'other','',1,'alice'),('asset00000003',1,'third','',1,'alice'),('asset00000004',1,'fourth','',1,'alice')`,
		`INSERT INTO aws_datazone_listings VALUES('`+w.listing+`','`+w.asset+`','`+d+`','ACTIVE',1,1,'alice',104),('listing000002','`+w.asset+`x','`+d+`','ACTIVE',1,1,'alice',105),('listing000003','asset00000003','`+d+`','INACTIVE',1,1,'alice',110)`,
		`INSERT INTO aws_datazone_listing_revisions VALUES('`+w.listing+`',1,1,1,'alice'),('listing000002',1,1,1,'alice'),('listing000003',1,1,1,'alice')`,
		`INSERT INTO aws_datazone_requests VALUES('pending00001','`+d+`','`+w.listing+`',1,'`+p+`','`+c+`','why','PENDING','','',1,'bob',1,'bob',106),
			('accepted0001','`+d+`','listing000002',1,'`+p+`','`+c+`','why','ACCEPTED','','alice',1,'bob',1,'alice',107),
			('accepted0003','`+d+`','listing000003',1,'`+p+`','`+c+`','why','ACCEPTED','','alice',1,'bob',1,'alice',111)`,
		`INSERT INTO aws_datazone_subscriptions VALUES('subscription01','`+d+`','accepted0001','listing000002','`+c+`','APPROVED',1,'alice',1,'alice',108),
			('subscription03','`+d+`','accepted0003','listing000003','`+c+`','REVOKED',1,'alice',1,'alice',112)`,
		`INSERT INTO aws_datazone_tokens VALUES('`+d+`','CreateAsset','alice','old','x','gone',1)`,
	)
	return w
}

// The served reference must route an unsigned Scalar "Send": DataZone paths
// (/v2/domains/...) are shared REST paths, and without the required
// X-Simulator-Service default the request reached the S3 path-style router.
func TestDataZoneServedReferenceRoutesUnsignedRequests(t *testing.T) {
	h := newHarness(t, dataZone)
	paths := h.engine.OpenAPI()["datazone"]["paths"].(map[string]any)
	checked := 0
	for path, entry := range paths {
		for method, raw := range entry.(map[string]any) {
			params, _ := raw.(map[string]any)["parameters"].([]any)
			found := false
			for _, p := range params {
				p := p.(map[string]any)
				if p["name"] != "X-Simulator-Service" {
					continue
				}
				found = true
				if p["required"] != true || p["example"] != "datazone" || p["schema"].(map[string]any)["default"] != "datazone" {
					t.Fatalf("%s %s does not route an unsigned request: %v", method, path, p)
				}
			}
			if !found {
				t.Fatalf("%s %s has no routing header", method, path)
			}
			checked++
		}
	}
	if checked < 33 {
		t.Fatalf("only %d operations in the reference", checked)
	}
}
