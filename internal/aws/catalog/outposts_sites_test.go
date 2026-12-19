package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

func outpostsAddress(city, country string) map[string]any {
	return map[string]any{"ContactName": "Ops", "ContactPhoneNumber": "+81 3 0000 0000", "AddressLine1": "1-1 Example", "City": city,
		"StateOrRegion": "Tokyo", "PostalCode": "100-0001", "CountryCode": country}
}

// outpostsIn sends a REST request signed for another Region.
func (h *harness) outpostsIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, h.binding("outposts").signingName(), region)
	return h.do(req)
}

func outpostsRows(t *testing.T, h *harness) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='outposts'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func outpostsSite(t *testing.T, h *harness, input map[string]any) map[string]any {
	t.Helper()
	made := h.rest("outposts", "POST", "/sites", input)
	expect(t, made, 200, "")
	return made.body["Site"].(map[string]any)
}

func outpostsOutpost(t *testing.T, h *harness, input map[string]any) map[string]any {
	t.Helper()
	made := h.rest("outposts", "POST", "/outposts", input)
	expect(t, made, 200, "")
	return made.body["Outpost"].(map[string]any)
}

func TestOutpostsSiteAddresses(t *testing.T) {
	h := newHarness(t, outposts)
	site := outpostsSite(t, h, map[string]any{"Name": "hq", "OperatingAddress": outpostsAddress("Tokyo", "JP"), "ShippingAddress": outpostsAddress("Osaka", "JP")})
	id := str(site["SiteId"])
	if site["OperatingAddressCity"] != "Tokyo" || site["OperatingAddressCountryCode"] != "JP" || site["OperatingAddressStateOrRegion"] != "Tokyo" {
		t.Fatalf("site does not report the operating address: %v", site)
	}
	if _, leaked := site["OperatingAddress"]; leaked {
		t.Fatalf("the whole address leaked into the site: %v", site)
	}
	get := func(kind string) reply {
		return h.rest("outposts", "GET", "/sites/"+id+"/address?AddressType="+kind, nil)
	}
	shipping := get("SHIPPING_ADDRESS")
	expect(t, shipping, 200, "")
	if shipping.body["AddressType"] != "SHIPPING_ADDRESS" || shipping.body["SiteId"] != id || shipping.body["Address"].(map[string]any)["City"] != "Osaka" {
		t.Fatalf("shipping address: %v", shipping.body)
	}
	expect(t, h.rest("outposts", "GET", "/sites/"+id+"/address", nil), 400, "ValidationException")
	expect(t, h.rest("outposts", "GET", "/sites/"+id+"/address?AddressType=BILLING", nil), 400, "ValidationException")

	update := func(kind string, address map[string]any) reply {
		return h.rest("outposts", "PUT", "/sites/"+id+"/address", map[string]any{"AddressType": kind, "Address": address})
	}
	changed := update("OPERATING_ADDRESS", outpostsAddress("Nagoya", "JP"))
	expect(t, changed, 200, "")
	if changed.body["AddressType"] != "OPERATING_ADDRESS" || changed.body["Address"].(map[string]any)["City"] != "Nagoya" {
		t.Fatalf("update reply: %v", changed.body)
	}
	if got := h.rest("outposts", "GET", "/sites/"+id, nil).body["Site"].(map[string]any); got["OperatingAddressCity"] != "Nagoya" {
		t.Fatalf("site keeps the old operating city: %v", got)
	}
	// The shipping address is a separate value and a second update replaces the whole address.
	if get("SHIPPING_ADDRESS").body["Address"].(map[string]any)["City"] != "Osaka" {
		t.Fatal("updating the operating address changed the shipping address")
	}
	withLine := outpostsAddress("Kyoto", "JP")
	withLine["AddressLine2"] = "Floor 2"
	expect(t, update("OPERATING_ADDRESS", withLine), 200, "")
	expect(t, update("OPERATING_ADDRESS", outpostsAddress("Sapporo", "JP")), 200, "")
	if _, kept := get("OPERATING_ADDRESS").body["Address"].(map[string]any)["AddressLine2"]; kept {
		t.Fatal("a member of the previous address survived a replacement")
	}

	before := outpostsRows(t, h)
	var stored string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE id=?", id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	bad := outpostsAddress("Chiba", "JP")
	delete(bad, "PostalCode")
	expect(t, update("OPERATING_ADDRESS", bad), 400, "ValidationException")
	bad = outpostsAddress("Chiba", "jp")
	expect(t, update("OPERATING_ADDRESS", bad), 400, "ValidationException")
	expect(t, update("BILLING", outpostsAddress("Chiba", "JP")), 400, "ValidationException")
	expect(t, h.rest("outposts", "POST", "/sites", map[string]any{"Name": "bad", "OperatingAddress": bad}), 400, "ValidationException")
	var after string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE id=?", id).Scan(&after); err != nil || after != stored || outpostsRows(t, h) != before {
		t.Fatalf("a refused address call changed the stored state: %v\n%s\n%s", err, stored, after)
	}

	// A site without an address of that type answers NotFoundException, and so does a missing site.
	bare := outpostsSite(t, h, map[string]any{"Name": "bare"})
	expect(t, h.rest("outposts", "GET", "/sites/"+str(bare["SiteId"])+"/address?AddressType=OPERATING_ADDRESS", nil), 404, "NotFoundException")
	expect(t, h.rest("outposts", "GET", "/sites/os-00000000000000000/address?AddressType=OPERATING_ADDRESS", nil), 404, "NotFoundException")
	expect(t, h.rest("outposts", "PUT", "/sites/os-00000000000000000/address", map[string]any{"AddressType": "OPERATING_ADDRESS", "Address": outpostsAddress("Chiba", "JP")}), 404, "NotFoundException")
	// An address may be added to a site that had none; the site then reports it.
	expect(t, h.rest("outposts", "PUT", "/sites/"+str(bare["SiteId"])+"/address", map[string]any{"AddressType": "OPERATING_ADDRESS", "Address": outpostsAddress("Kobe", "JP")}), 200, "")
	if got := h.rest("outposts", "GET", "/sites/"+str(bare["SiteId"]), nil).body["Site"].(map[string]any); got["OperatingAddressCity"] != "Kobe" {
		t.Fatalf("site %v", got)
	}
}

func TestOutpostsRackPhysicalProperties(t *testing.T) {
	h := newHarness(t, outposts)
	site := outpostsSite(t, h, map[string]any{"Name": "rack", "RackPhysicalProperties": map[string]any{"PowerDrawKva": "POWER_10_KVA", "UplinkGbps": "UPLINK_10G"}})
	id := str(site["SiteId"])
	patch := func(input map[string]any) reply {
		return h.rest("outposts", "PATCH", "/sites/"+id+"/rackPhysicalProperties", input)
	}
	changed := patch(map[string]any{"UplinkGbps": "UPLINK_100G", "PowerPhase": "THREE_PHASE"})
	expect(t, changed, 200, "")
	props := changed.body["Site"].(map[string]any)["RackPhysicalProperties"].(map[string]any)
	if props["PowerDrawKva"] != "POWER_10_KVA" || props["UplinkGbps"] != "UPLINK_100G" || props["PowerPhase"] != "THREE_PHASE" || len(props) != 3 {
		t.Fatalf("members that were not sent must keep their value: %v", props)
	}
	if got := h.rest("outposts", "GET", "/sites/"+id, nil).body["Site"].(map[string]any)["RackPhysicalProperties"].(map[string]any); got["UplinkGbps"] != "UPLINK_100G" {
		t.Fatalf("not persisted: %v", got)
	}
	var stored string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE id=?", id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	expect(t, patch(map[string]any{"UplinkGbps": "UPLINK_400G"}), 400, "ValidationException")
	expect(t, patch(map[string]any{"PowerFeedDrop": "SIDEWAYS", "PowerPhase": "SINGLE_PHASE"}), 400, "ValidationException")
	expect(t, patch(map[string]any{"Unknown": "x"}), 400, "ValidationException")
	var after string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE id=?", id).Scan(&after); err != nil || after != stored {
		t.Fatalf("a refused update changed the site: %v", err)
	}
	expect(t, h.rest("outposts", "PATCH", "/sites/os-00000000000000000/rackPhysicalProperties", map[string]any{"PowerPhase": "SINGLE_PHASE"}), 404, "NotFoundException")
	// A site created without properties gets only what is sent.
	bare := outpostsSite(t, h, map[string]any{"Name": "bare"})
	fresh := h.rest("outposts", "PATCH", "/sites/"+str(bare["SiteId"])+"/rackPhysicalProperties", map[string]any{"FiberOpticCableType": "SINGLE_MODE"})
	expect(t, fresh, 200, "")
	if props := fresh.body["Site"].(map[string]any)["RackPhysicalProperties"].(map[string]any); len(props) != 1 || props["FiberOpticCableType"] != "SINGLE_MODE" {
		t.Fatalf("%v", props)
	}
}

func TestOutpostsResolveTheirSite(t *testing.T) {
	h := newHarness(t, outposts)
	site := outpostsSite(t, h, map[string]any{"Name": "site"})
	id, arn := str(site["SiteId"]), str(site["SiteArn"])

	before := outpostsRows(t, h)
	expect(t, h.rest("outposts", "POST", "/outposts", map[string]any{"Name": "o", "SiteId": "os-00000000000000000"}), 404, "NotFoundException")
	// An ARN of another account or Region does not select the local site of the same ID.
	foreign := []string{"arn:aws:outposts:us-east-1:111111111111:site/" + id, "arn:aws:outposts:ap-northeast-1:000000000000:site/" + id}
	for _, name := range foreign {
		expect(t, h.rest("outposts", "POST", "/outposts", map[string]any{"Name": "o", "SiteId": name}), 404, "NotFoundException")
	}
	if outpostsRows(t, h) != before {
		t.Fatal("a refused CreateOutpost stored a row")
	}
	byID := outpostsOutpost(t, h, map[string]any{"Name": "by id", "SiteId": id})
	byARN := outpostsOutpost(t, h, map[string]any{"Name": "by arn", "SiteId": arn})
	for _, outpost := range []map[string]any{byID, byARN} {
		if outpost["SiteId"] != id || outpost["SiteArn"] != arn {
			t.Fatalf("an Outpost reports its site by ID and ARN: %v", outpost)
		}
	}
	if got := h.rest("outposts", "GET", "/outposts/"+str(byID["OutpostId"]), nil).body["Outpost"].(map[string]any); got["SiteArn"] != arn {
		t.Fatalf("not persisted: %v", got)
	}

	// The site cannot be deleted while an Outpost names it, and nothing changes.
	blocked := h.rest("outposts", "DELETE", "/sites/"+id, nil)
	expect(t, blocked, 409, "ConflictException")
	if blocked.body["ResourceType"] != "OUTPOST" || blocked.body["ResourceId"] != str(byID["OutpostId"]) {
		t.Fatalf("the conflict names the Outpost that blocks the delete: %s", blocked.raw)
	}
	expect(t, h.rest("outposts", "GET", "/sites/"+id, nil), 200, "")
	expect(t, h.rest("outposts", "DELETE", "/outposts/"+str(byID["OutpostId"]), nil), 200, "")
	expect(t, h.rest("outposts", "DELETE", "/sites/"+id, nil), 409, "ConflictException")
	expect(t, h.rest("outposts", "DELETE", "/outposts/"+str(byARN["OutpostId"]), nil), 200, "")
	expect(t, h.rest("outposts", "DELETE", "/sites/"+id, nil), 200, "")
	expect(t, h.rest("outposts", "POST", "/outposts", map[string]any{"Name": "late", "SiteId": id}), 404, "NotFoundException")
}

func TestOutpostsIdentifiersAreNotNames(t *testing.T) {
	h := newHarness(t, outposts)
	lookalike := "os-0123456789abcdef0"
	outpostsSite(t, h, map[string]any{"Name": lookalike})
	expect(t, h.rest("outposts", "GET", "/sites/"+lookalike, nil), 404, "NotFoundException")
	expect(t, h.rest("outposts", "PATCH", "/sites/"+lookalike, map[string]any{"Name": "x"}), 404, "NotFoundException")
	expect(t, h.rest("outposts", "DELETE", "/sites/"+lookalike, nil), 404, "NotFoundException")
	expect(t, h.rest("outposts", "POST", "/outposts", map[string]any{"Name": "o", "SiteId": lookalike}), 404, "NotFoundException")
	// Names need not be unique, and two sites with the same ID-like name
	// still answer NotFoundException, not a name ambiguity.
	outpostsSite(t, h, map[string]any{"Name": lookalike})
	expect(t, h.rest("outposts", "POST", "/outposts", map[string]any{"Name": "o", "SiteId": lookalike}), 404, "NotFoundException")
	expect(t, h.rest("outposts", "GET", "/sites/"+lookalike, nil), 404, "NotFoundException")
	opLook := "op-0123456789abcdef0"
	site := outpostsSite(t, h, map[string]any{"Name": "s"})
	outpostsOutpost(t, h, map[string]any{"Name": opLook, "SiteId": site["SiteId"]})
	expect(t, h.rest("outposts", "GET", "/outposts/"+opLook, nil), 404, "NotFoundException")
}

func TestOutpostsListPagesFiltersAndTokens(t *testing.T) {
	h := newHarness(t, outposts)
	cities := [][2]string{{"Tokyo", "JP"}, {"Osaka", "JP"}, {"Seattle", "US"}, {"Tokyo", "US"}, {"Berlin", "DE"}}
	var ids []string
	for i, place := range cities {
		input := map[string]any{"Name": "site " + string(rune('a'+i))}
		if i != 4 {
			input["OperatingAddress"] = outpostsAddress(place[0], place[1])
		}
		ids = append(ids, str(outpostsSite(t, h, input)["SiteId"]))
	}
	list := func(query string) reply { return h.rest("outposts", "GET", "/sites"+query, nil) }
	names := func(r reply) []string {
		var out []string
		for _, item := range r.body["Sites"].([]any) {
			out = append(out, str(item.(map[string]any)["Name"]))
		}
		return out
	}
	all := list("")
	expect(t, all, 200, "")
	if got := strings.Join(names(all), ","); got != "site a,site b,site c,site d,site e" || all.body["NextToken"] != nil {
		t.Fatalf("a list is complete and in creation order: %s %v", got, all.body["NextToken"])
	}
	// Walk the pages of two.
	var seen []string
	token := ""
	pattern := regexp.MustCompile(`^(\d+)##(\S+)$`)
	for pages := 0; ; pages++ {
		query := "?MaxResults=2"
		if token != "" {
			query += "&NextToken=" + url.QueryEscape(token)
		}
		page := list(query)
		expect(t, page, 200, "")
		got := names(page)
		if len(got) > 2 || pages > 3 {
			t.Fatalf("page %d holds %v", pages, got)
		}
		seen = append(seen, got...)
		next, _ := page.body["NextToken"].(string)
		if next == "" {
			break
		}
		if !pattern.MatchString(next) {
			t.Fatalf("token %q is not in the official form", next)
		}
		token = next
	}
	if strings.Join(seen, ",") != "site a,site b,site c,site d,site e" {
		t.Fatalf("pages: %v", seen)
	}
	// A page that ends exactly at the last resource has no token.
	if exact := list("?MaxResults=5"); exact.body["NextToken"] != nil || len(names(exact)) != 5 {
		t.Fatalf("exact page: %v", exact.body)
	}
	// A creation between pages is listed after the token and nothing repeats.
	first := list("?MaxResults=4")
	late := str(outpostsSite(t, h, map[string]any{"Name": "site f"})["SiteId"])
	rest := list("?NextToken=" + url.QueryEscape(str(first.body["NextToken"])))
	if got := strings.Join(names(rest), ","); got != "site e,site f" {
		t.Fatalf("continuation: %s", got)
	}
	_ = late

	// Filters: any of the values of one filter, all of the filters.
	if got := names(list("?OperatingAddressCountryCodeFilter=JP&OperatingAddressCountryCodeFilter=DE")); strings.Join(got, ",") != "site a,site b" {
		t.Fatalf("country filter: %v", got)
	}
	if got := names(list("?OperatingAddressCityFilter=Tokyo")); strings.Join(got, ",") != "site a,site d" {
		t.Fatalf("city filter: %v", got)
	}
	if got := names(list("?OperatingAddressCityFilter=Tokyo&OperatingAddressCountryCodeFilter=US")); strings.Join(got, ",") != "site d" {
		t.Fatalf("combined filters: %v", got)
	}
	if got := names(list("?OperatingAddressStateOrRegionFilter=Tokyo&OperatingAddressCityFilter=Berlin")); len(got) != 0 {
		t.Fatalf("a site without an address matched: %v", got)
	}
	if got := names(list("?OperatingAddressCityFilter=tokyo")); len(got) != 0 {
		t.Fatalf("matching is case-sensitive: %v", got)
	}
	filtered := list("?MaxResults=1&OperatingAddressCountryCodeFilter=JP")
	next := str(filtered.body["NextToken"])
	if next == "" || len(names(filtered)) != 1 {
		t.Fatalf("filtered page: %v", filtered.body)
	}

	// A token is bound to its operation, Region and filters.
	expect(t, list("?NextToken="+url.QueryEscape(next)), 400, "ValidationException")
	expect(t, list("?OperatingAddressCountryCodeFilter=US&NextToken="+url.QueryEscape(next)), 400, "ValidationException")
	expect(t, h.rest("outposts", "GET", "/outposts?NextToken="+url.QueryEscape(next), nil), 400, "ValidationException")
	expect(t, h.outpostsIn("ap-northeast-1", "GET", "/sites?OperatingAddressCountryCodeFilter=JP&NextToken="+url.QueryEscape(next), nil), 400, "ValidationException")
	for _, bad := range []string{"garbage", "1##", "##abc", "-1##abc", "01##abc", "9999999999999999999999##abc"} {
		expect(t, list("?NextToken="+url.QueryEscape(bad)), 400, "ValidationException")
	}
	for _, size := range []string{"0", "1001", "-1", "x"} {
		expect(t, list("?MaxResults="+size), 400, "ValidationException")
	}
	expect(t, list("?OperatingAddressCountryCodeFilter=JP&NextToken="+url.QueryEscape(next)), 200, "")
	_ = ids
}

func TestOutpostsListOutpostsFilters(t *testing.T) {
	h := newHarness(t, outposts)
	site := str(outpostsSite(t, h, map[string]any{"Name": "s"})["SiteId"])
	outpostsOutpost(t, h, map[string]any{"Name": "o1", "SiteId": site, "AvailabilityZone": "us-east-1a"})
	outpostsOutpost(t, h, map[string]any{"Name": "o2", "SiteId": site, "AvailabilityZone": "us-east-1b", "AvailabilityZoneId": "use1-az2"})
	outpostsOutpost(t, h, map[string]any{"Name": "o3", "SiteId": site, "AvailabilityZoneId": "use1-az2"})
	list := func(query string) []string {
		r := h.rest("outposts", "GET", "/outposts"+query, nil)
		expect(t, r, 200, "")
		var out []string
		for _, item := range r.body["Outposts"].([]any) {
			out = append(out, str(item.(map[string]any)["Name"]))
		}
		return out
	}
	cases := map[string]string{
		"": "o1,o2,o3", "?AvailabilityZoneFilter=us-east-1a": "o1",
		"?AvailabilityZoneFilter=us-east-1a&AvailabilityZoneFilter=us-east-1b": "o1,o2",
		"?AvailabilityZoneIdFilter=use1-az2":                                   "o2,o3",
		"?AvailabilityZoneIdFilter=use1-az2&AvailabilityZoneFilter=us-east-1b": "o2",
		"?LifeCycleStatusFilter=ACTIVE":                                        "",
		"?AvailabilityZoneIdFilter=use1-az9":                                   "",
	}
	for query, want := range cases {
		if got := strings.Join(list(query), ","); got != want {
			t.Errorf("%q: got %q, want %q", query, got, want)
		}
	}
	// New Outposts report no life cycle status.
	if r := h.rest("outposts", "GET", "/outposts", nil); r.body["Outposts"].([]any)[0].(map[string]any)["LifeCycleStatus"] != nil {
		t.Fatalf("a status the model does not document was invented: %s", r.raw)
	}
	expect(t, h.rest("outposts", "GET", "/outposts?LifeCycleStatusFilter=", nil), 400, "ValidationException")
	expect(t, h.rest("outposts", "GET", "/outposts?AvailabilityZoneFilter=a&AvailabilityZoneFilter=b&AvailabilityZoneFilter=c&AvailabilityZoneFilter=d&AvailabilityZoneFilter=e&AvailabilityZoneFilter=f", nil), 400, "ValidationException")
}

func TestOutpostsAuthorization(t *testing.T) {
	h := newHarness(t, outposts)
	site := outpostsSite(t, h, map[string]any{"Name": "s", "OperatingAddress": outpostsAddress("Tokyo", "JP")})
	id, arn := str(site["SiteId"]), str(site["SiteArn"])
	last := func() string { return h.policy.calls[len(h.policy.calls)-1] }

	// List operations and CreateSite are authorized on "*", as the service authorization reference lists no resource.
	expect(t, h.rest("outposts", "GET", "/sites", nil), 200, "")
	if last() != "simulator-admin outposts:ListSites *" {
		t.Fatalf("ListSites authorized as %q", last())
	}
	expect(t, h.rest("outposts", "GET", "/outposts", nil), 200, "")
	if last() != "simulator-admin outposts:ListOutposts *" {
		t.Fatalf("ListOutposts authorized as %q", last())
	}
	h.policy.calls = nil
	outpostsSite(t, h, map[string]any{"Name": "tagged", "Tags": map[string]any{"a": "b"}})
	if len(h.policy.calls) != 2 || h.policy.calls[0] != "simulator-admin outposts:CreateSite *" || !strings.HasPrefix(h.policy.calls[1], "simulator-admin outposts:TagResource arn:aws:outposts:us-east-1:000000000000:site/") {
		t.Fatalf("CreateSite with tags checks exactly CreateSite and TagResource: %v", h.policy.calls)
	}
	h.policy.calls = nil
	outpostsSite(t, h, map[string]any{"Name": "untagged"})
	if len(h.policy.calls) != 1 {
		t.Fatalf("CreateSite without tags checks only CreateSite: %v", h.policy.calls)
	}
	// CreateOutpost is authorized on the site, never on the new Outpost.
	h.policy.calls = nil
	outpostsOutpost(t, h, map[string]any{"Name": "o", "SiteId": id, "Tags": map[string]any{"a": "b"}})
	if len(h.policy.calls) != 2 || h.policy.calls[0] != "simulator-admin outposts:CreateOutpost "+arn || !strings.HasPrefix(h.policy.calls[1], "simulator-admin outposts:TagResource arn:aws:outposts:us-east-1:000000000000:outpost/") {
		t.Fatalf("CreateOutpost authorization: %v", h.policy.calls)
	}

	before := outpostsRows(t, h)
	var stored string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE id=?", id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	calls := map[string]func() reply{
		"outposts:CreateSite": func() reply { return h.rest("outposts", "POST", "/sites", map[string]any{"Name": "x"}) },
		"outposts:GetSite":    func() reply { return h.rest("outposts", "GET", "/sites/"+id, nil) },
		"outposts:UpdateSite": func() reply { return h.rest("outposts", "PATCH", "/sites/"+id, map[string]any{"Name": "x"}) },
		"outposts:DeleteSite": func() reply { return h.rest("outposts", "DELETE", "/sites/"+id, nil) },
		"outposts:ListSites":  func() reply { return h.rest("outposts", "GET", "/sites", nil) },
		"outposts:GetSiteAddress": func() reply {
			return h.rest("outposts", "GET", "/sites/"+id+"/address?AddressType=OPERATING_ADDRESS", nil)
		},
		"outposts:UpdateSiteAddress": func() reply {
			return h.rest("outposts", "PUT", "/sites/"+id+"/address", map[string]any{"AddressType": "OPERATING_ADDRESS", "Address": outpostsAddress("Chiba", "JP")})
		},
		"outposts:UpdateSiteRackPhysicalProperties": func() reply {
			return h.rest("outposts", "PATCH", "/sites/"+id+"/rackPhysicalProperties", map[string]any{"PowerPhase": "SINGLE_PHASE"})
		},
		"outposts:CreateOutpost": func() reply {
			return h.rest("outposts", "POST", "/outposts", map[string]any{"Name": "x", "SiteId": id})
		},
		"outposts:ListOutposts": func() reply { return h.rest("outposts", "GET", "/outposts", nil) },
	}
	for action, call := range calls {
		h.policy.deny[action] = true
		expect(t, call(), 403, "AccessDeniedException")
		delete(h.policy.deny, action)
	}
	// Authorization comes before disclosure: a denied caller cannot tell a missing site from an existing one.
	h.policy.deny["outposts:CreateOutpost"] = true
	expect(t, h.rest("outposts", "POST", "/outposts", map[string]any{"Name": "x", "SiteId": "os-00000000000000000"}), 403, "AccessDeniedException")
	delete(h.policy.deny, "outposts:CreateOutpost")
	h.policy.deny["outposts:GetSiteAddress"] = true
	expect(t, h.rest("outposts", "GET", "/sites/os-00000000000000000/address?AddressType=OPERATING_ADDRESS", nil), 403, "AccessDeniedException")
	delete(h.policy.deny, "outposts:GetSiteAddress")
	// A deny on the site resource alone stops CreateOutpost; one on another resource does not.
	h.policy.deny["outposts:CreateOutpost "+arn] = true
	expect(t, h.rest("outposts", "POST", "/outposts", map[string]any{"Name": "x", "SiteId": id}), 403, "AccessDeniedException")
	delete(h.policy.deny, "outposts:CreateOutpost "+arn)
	// Tagging at creation needs TagResource.
	h.policy.deny["outposts:TagResource"] = true
	expect(t, h.rest("outposts", "POST", "/sites", map[string]any{"Name": "x", "Tags": map[string]any{"a": "b"}}), 403, "AccessDeniedException")
	expect(t, h.rest("outposts", "POST", "/outposts", map[string]any{"Name": "x", "SiteId": id, "Tags": map[string]any{"a": "b"}}), 403, "AccessDeniedException")
	delete(h.policy.deny, "outposts:TagResource")
	var after string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE id=?", id).Scan(&after); err != nil || after != stored || outpostsRows(t, h) != before {
		t.Fatalf("a denied call changed state: %v", err)
	}
}

func TestOutpostsRegionsAreIsolated(t *testing.T) {
	h := newHarness(t, outposts)
	site := outpostsSite(t, h, map[string]any{"Name": "tokyo", "OperatingAddress": outpostsAddress("Tokyo", "JP")})
	id := str(site["SiteId"])
	outpostsOutpost(t, h, map[string]any{"Name": "o", "SiteId": id})
	other := func(method, path string, input any) reply { return h.outpostsIn("ap-northeast-1", method, path, input) }
	expect(t, other("GET", "/sites/"+id, nil), 404, "NotFoundException")
	expect(t, other("GET", "/sites/"+id+"/address?AddressType=OPERATING_ADDRESS", nil), 404, "NotFoundException")
	expect(t, other("PATCH", "/sites/"+id+"/rackPhysicalProperties", map[string]any{"PowerPhase": "SINGLE_PHASE"}), 404, "NotFoundException")
	expect(t, other("POST", "/outposts", map[string]any{"Name": "x", "SiteId": id}), 404, "NotFoundException")
	for _, path := range []string{"/sites", "/outposts"} {
		r := other("GET", path, nil)
		expect(t, r, 200, "")
		for _, member := range []string{"Sites", "Outposts"} {
			if items, ok := r.body[member].([]any); ok && len(items) != 0 {
				t.Fatalf("%s leaked across Regions: %s", path, r.raw)
			}
		}
	}
	expect(t, other("DELETE", "/sites/"+id, nil), 404, "NotFoundException")
	expect(t, h.rest("outposts", "GET", "/sites/"+id, nil), 200, "")
}

func TestOutpostsSurviveARestartAndKeepEarlierRows(t *testing.T) {
	h := newHarness(t, outposts)
	site := outpostsSite(t, h, map[string]any{"Name": "s", "OperatingAddress": outpostsAddress("Tokyo", "JP"), "RackPhysicalProperties": map[string]any{"PowerPhase": "SINGLE_PHASE"}})
	id := str(site["SiteId"])
	outpostsSite(t, h, map[string]any{"Name": "second"})
	page := h.rest("outposts", "GET", "/sites?MaxResults=1", nil)
	token := str(page.body["NextToken"])
	if token == "" {
		t.Fatal("no token")
	}
	// Rows exactly as the previous version wrote them: no address, no SiteArn, a stored life cycle
	// status, and an Outpost naming a site that does not exist.
	legacy := []row{
		{Service: "outposts", Region: "us-east-1", Kind: "site", ID: "os-aaaaaaaaaaaaaaaaa", Name: "old site", ARN: "arn:aws:outposts:us-east-1:000000000000:site/os-aaaaaaaaaaaaaaaaa", Tags: map[string]string{},
			Document: map[string]any{"SiteId": "os-aaaaaaaaaaaaaaaaa", "SiteArn": "arn:aws:outposts:us-east-1:000000000000:site/os-aaaaaaaaaaaaaaaaa", "Name": "old site", "AccountId": "000000000000"}},
		{Service: "outposts", Region: "us-east-1", Kind: "outpost", ID: "op-aaaaaaaaaaaaaaaaa", Name: "old outpost", ARN: "arn:aws:outposts:us-east-1:000000000000:outpost/op-aaaaaaaaaaaaaaaaa", Tags: map[string]string{},
			Document: map[string]any{"OutpostId": "op-aaaaaaaaaaaaaaaaa", "OutpostArn": "arn:aws:outposts:us-east-1:000000000000:outpost/op-aaaaaaaaaaaaaaaaa", "Name": "old outpost",
				"SiteId": "os-bbbbbbbbbbbbbbbbb", "LifeCycleStatus": "REQUESTED", "OwnerId": "000000000000"}},
	}
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range legacy {
		if r.Seq, err = nextSeq(tx); err != nil {
			t.Fatal(err)
		}
		if err := insertRow(tx, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(h.db, h.engine.cfg, []*Service{outposts})
	if err != nil {
		t.Fatalf("start-up must not fail on stored rows: %v", err)
	}
	h.engine = reopened
	if got := h.rest("outposts", "GET", "/sites/"+id+"/address?AddressType=OPERATING_ADDRESS", nil); got.status != 200 || got.body["Address"].(map[string]any)["City"] != "Tokyo" {
		t.Fatalf("address after restart: %s", got.raw)
	}
	if got := h.rest("outposts", "GET", "/sites/"+id, nil).body["Site"].(map[string]any); got["RackPhysicalProperties"].(map[string]any)["PowerPhase"] != "SINGLE_PHASE" || got["OperatingAddressCity"] != "Tokyo" {
		t.Fatalf("site after restart: %v", got)
	}
	if next := h.rest("outposts", "GET", "/sites?NextToken="+url.QueryEscape(token), nil); next.status != 200 || next.body["NextToken"] != nil {
		t.Fatalf("a token issued before the restart must continue: %s", next.raw)
	}

	// The earlier rows are read as stored: nothing is promoted or invented.
	oldSite := h.rest("outposts", "GET", "/sites/os-aaaaaaaaaaaaaaaaa", nil)
	expect(t, oldSite, 200, "")
	expect(t, h.rest("outposts", "GET", "/sites/os-aaaaaaaaaaaaaaaaa/address?AddressType=SHIPPING_ADDRESS", nil), 404, "NotFoundException")
	oldOutpost := h.rest("outposts", "GET", "/outposts/op-aaaaaaaaaaaaaaaaa", nil)
	expect(t, oldOutpost, 200, "")
	got := oldOutpost.body["Outpost"].(map[string]any)
	if got["LifeCycleStatus"] != "REQUESTED" || got["SiteId"] != "os-bbbbbbbbbbbbbbbbb" || got["SiteArn"] != nil {
		t.Fatalf("an earlier Outpost is reported as stored: %v", got)
	}
	listed := h.rest("outposts", "GET", "/outposts?LifeCycleStatusFilter=REQUESTED", nil)
	if items := listed.body["Outposts"].([]any); len(items) != 1 {
		t.Fatalf("%s", listed.raw)
	}
	expect(t, h.rest("outposts", "PATCH", "/outposts/op-aaaaaaaaaaaaaaaaa", map[string]any{"Name": "renamed"}), 200, "")
	expect(t, h.rest("outposts", "PATCH", "/sites/os-aaaaaaaaaaaaaaaaa/rackPhysicalProperties", map[string]any{"PowerPhase": "SINGLE_PHASE"}), 200, "")
	// An Outpost stored by the previous version, whose site does not exist, still has an inventory.
	for _, path := range []string{"/outposts/op-aaaaaaaaaaaaaaaaa/assets", "/outposts/op-aaaaaaaaaaaaaaaaa/assetInstances"} {
		if r := h.rest("outposts", "GET", path, nil); r.status != 200 || !outpostsEmptyInventory(r) {
			t.Fatalf("%s for an earlier Outpost: %d %s", path, r.status, r.raw)
		}
	}
	expect(t, h.rest("outposts", "DELETE", "/sites/os-aaaaaaaaaaaaaaaaa", nil), 200, "")
	expect(t, h.rest("outposts", "DELETE", "/outposts/op-aaaaaaaaaaaaaaaaa", nil), 200, "")
}

func TestOutpostsLimitsAndUnboundOperations(t *testing.T) {
	h := newHarness(t, outposts)
	for i := 0; i < 50; i++ {
		outpostsSite(t, h, map[string]any{"Name": "s"})
	}
	if r := h.rest("outposts", "POST", "/sites", map[string]any{"Name": "overflow"}); r.status != 402 || r.code() != "ServiceQuotaExceededException" {
		t.Fatalf("the 51st site: %d %s", r.status, r.raw)
	}
	if got := h.rest("outposts", "GET", "/sites", nil).body["Sites"].([]any); len(got) != 50 {
		t.Fatalf("a list holds every resource without MaxResults: %d", len(got))
	}
	site := str(h.rest("outposts", "GET", "/sites", nil).body["Sites"].([]any)[0].(map[string]any)["SiteId"])
	for _, call := range []struct{ method, path string }{
		{"POST", "/orders"}, {"GET", "/orders/oo-00000000000000000"}, {"POST", "/orders/oo-00000000000000000/cancel"},
		{"GET", "/catalog/item/OR-000000"}, {"GET", "/outposts/op-00000000000000000/capacity/cap-00000000000000000"},
		{"GET", "/outposts/op-00000000000000000/instanceTypes"}, {"GET", "/outposts/op-00000000000000000/supportedInstanceTypes"},
		{"POST", "/outposts/op-00000000000000000/decommission"}, {"POST", "/outposts/op-00000000000000000/capacity"},
		{"GET", "/catalog/items"}, {"GET", "/list-orders"}, {"POST", "/connections"}, {"GET", "/capacity/tasks"},
	} {
		expect(t, h.rest("outposts", call.method, call.path, map[string]any{}), 501, "UnknownOperationException")
	}
	_ = site
}

func TestOutpostsWritesStayConsistentUnderStorageFaults(t *testing.T) {
	for _, name := range []string{"UpdateSiteAddress", "UpdateSiteRackPhysicalProperties", "CreateOutpost", "DeleteSite", "CreateSite"} {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
			cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
				Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
			e, err := New(db, cfg, []*Service{outposts})
			if err != nil {
				t.Fatal(err)
			}
			call := func(op string, input map[string]any) (map[string]any, error) {
				b := e.bindings[0]
				return (&request{e: e, b: b, op: b.ops[op], official: b.model.Operations[op], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: "us-east-1", input: input}).execute()
			}
			site, err := call("CreateSite", map[string]any{"Name": "s"})
			if err != nil {
				t.Fatal(err)
			}
			id := site["Site"].(map[string]any)["SiteId"].(string)
			inputs := map[string]map[string]any{
				"UpdateSiteAddress":                {"SiteId": id, "AddressType": "OPERATING_ADDRESS", "Address": outpostsAddress("Tokyo", "JP")},
				"UpdateSiteRackPhysicalProperties": {"SiteId": id, "PowerPhase": "SINGLE_PHASE"},
				"CreateOutpost":                    {"Name": "o", "SiteId": id},
				"DeleteSite":                       {"SiteId": id},
				"CreateSite":                       {"Name": "t", "OperatingAddress": outpostsAddress("Tokyo", "JP"), "Tags": map[string]any{"a": "b"}},
			}
			return func(context.Context) error {
				_, err := call(name, inputs[name])
				return err
			}
		}
		t.Run(name, func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	}
}

// The console lists through the descriptor's list operation. A native list
// handler is described only when it says so, so a missing descriptor is what
// leaves the console tables empty.
func TestOutpostsDescriptorsCarryTheNativeLists(t *testing.T) {
	h := newHarness(t, outposts)
	want := map[string]string{"site": "ListSites", "outpost": "ListOutposts"}
	for _, d := range h.engine.Describe() {
		if d.Model != "outposts" {
			continue
		}
		for _, r := range d.Resources {
			list, ok := r.Ops["list"]
			if !ok || list.Name != want[r.Kind] || list.InputToken != "NextToken" || list.OutputToken != "NextToken" || list.Items == "" {
				t.Fatalf("%s descriptor has no usable list operation: %+v", r.Kind, list)
			}
			delete(want, r.Kind)
		}
	}
	if len(want) != 0 {
		t.Fatalf("resources without descriptors: %v", want)
	}
}

// outpostsEmptyInventory reports whether a ListAssets or ListAssetInstances
// reply holds exactly an empty list and no NextToken.
func outpostsEmptyInventory(r reply) bool {
	member := "Assets"
	if _, ok := r.body["AssetInstances"]; ok {
		member = "AssetInstances"
	}
	items, ok := r.body[member].([]any)
	_, token := r.body["NextToken"]
	return ok && len(items) == 0 && !token && len(r.body) == 1
}

func TestOutpostsInventoryIsComputedFromTheStoredOutpost(t *testing.T) {
	h := newHarness(t, outposts)
	site := outpostsSite(t, h, map[string]any{"Name": "s"})
	outpost := outpostsOutpost(t, h, map[string]any{"Name": "o", "SiteId": site["SiteId"]})
	id, arn := str(outpost["OutpostId"]), str(outpost["OutpostArn"])
	before := outpostsRows(t, h)
	for _, path := range []string{
		"/outposts/" + id + "/assets", "/outposts/" + url.PathEscape(arn) + "/assets",
		"/outposts/" + id + "/assets?StatusFilter=ACTIVE&StatusFilter=RETIRING&StatusFilter=ISOLATED&HostIdFilter=h-1&MaxResults=1000",
		"/outposts/" + id + "/assetInstances", "/outposts/" + url.PathEscape(arn) + "/assetInstances",
		"/outposts/" + id + "/assetInstances?AssetIdFilter=a1&InstanceTypeFilter=c5.large&AccountIdFilter=000000000000&AwsServiceFilter=EC2&MaxResults=1",
	} {
		r := h.rest("outposts", "GET", path, nil)
		if r.status != 200 || !outpostsEmptyInventory(r) {
			t.Fatalf("GET %s: %d %s", path, r.status, r.raw)
		}
		// The wire carries an empty list, not a missing member.
		if !strings.Contains(r.raw, "[]") {
			t.Fatalf("GET %s does not carry an empty list: %s", path, r.raw)
		}
	}
	// Input the model refuses.
	for _, path := range []string{
		"/outposts/" + id + "/assets?StatusFilter=BROKEN", "/outposts/" + id + "/assets?MaxResults=0", "/outposts/" + id + "/assets?MaxResults=1001",
		"/outposts/" + id + "/assets?HostIdFilter=h_1", "/outposts/" + id + "/assets?StatusFilter=ACTIVE&StatusFilter=RETIRING&StatusFilter=ISOLATED&StatusFilter=ACTIVE",
		"/outposts/" + id + "/assetInstances?AwsServiceFilter=S3", "/outposts/" + id + "/assetInstances?AccountIdFilter=12345",
		"/outposts/bad/assets", "/outposts/op-0000000000000000g/assetInstances",
	} {
		expect(t, h.rest("outposts", "GET", path, nil), 400, "ValidationException")
	}
	// The lists never issue a NextToken, so none is accepted, not even one of the official form.
	for _, path := range []string{"/outposts/" + id + "/assets?NextToken=1%23%23abc", "/outposts/" + id + "/assetInstances?NextToken=1%23%23abc"} {
		expect(t, h.rest("outposts", "GET", path, nil), 400, "ValidationException")
	}
	// An Outpost that is not stored in this Region is not found, by ID or by ARN.
	missing := "op-00000000000000000"
	otherRegion := strings.Replace(arn, "us-east-1", "ap-northeast-1", 1)
	otherAccount := strings.Replace(arn, "000000000000", "111111111111", 1)
	for _, target := range []string{missing, url.PathEscape(otherRegion), url.PathEscape(otherAccount)} {
		for _, suffix := range []string{"/assets", "/assetInstances"} {
			r := h.rest("outposts", "GET", "/outposts/"+target+suffix, nil)
			expect(t, r, 404, "NotFoundException")
			if r.body["Message"] == nil && r.body["message"] == nil {
				t.Fatalf("NotFoundException without a message: %s", r.raw)
			}
		}
	}
	for _, suffix := range []string{"/assets", "/assetInstances"} {
		expect(t, h.outpostsIn("ap-northeast-1", "GET", "/outposts/"+id+suffix, nil), 404, "NotFoundException")
	}
	if outpostsRows(t, h) != before {
		t.Fatal("an inventory read changed state")
	}
	// After the Outpost is deleted, its inventory is gone too.
	expect(t, h.rest("outposts", "DELETE", "/outposts/"+id, nil), 200, "")
	expect(t, h.rest("outposts", "GET", "/outposts/"+id+"/assets", nil), 404, "NotFoundException")
	expect(t, h.rest("outposts", "GET", "/outposts/"+id+"/assetInstances", nil), 404, "NotFoundException")
}

func TestOutpostsInventoryAuthorization(t *testing.T) {
	h := newHarness(t, outposts)
	site := outpostsSite(t, h, map[string]any{"Name": "s"})
	outpost := outpostsOutpost(t, h, map[string]any{"Name": "o", "SiteId": site["SiteId"]})
	id, arn := str(outpost["OutpostId"]), str(outpost["OutpostArn"])
	missing := "op-00000000000000000"
	missingARN := "arn:aws:outposts:us-east-1:000000000000:outpost/" + missing
	for _, c := range []struct{ action, suffix string }{{"outposts:ListAssets", "/assets"}, {"outposts:ListAssetInstances", "/assetInstances"}} {
		// The service authorization reference lists exactly the operation's own action, on the Outpost.
		for _, target := range []string{id, url.PathEscape(arn)} {
			h.policy.calls = nil
			expect(t, h.rest("outposts", "GET", "/outposts/"+target+c.suffix, nil), 200, "")
			if len(h.policy.calls) != 1 || h.policy.calls[0] != "simulator-admin "+c.action+" "+arn {
				t.Fatalf("%s authorization: %v", c.action, h.policy.calls)
			}
		}
		// A missing Outpost is authorized on the ARN it would have, before NotFoundException.
		h.policy.calls = nil
		expect(t, h.rest("outposts", "GET", "/outposts/"+missing+c.suffix, nil), 404, "NotFoundException")
		if len(h.policy.calls) != 1 || h.policy.calls[0] != "simulator-admin "+c.action+" "+missingARN {
			t.Fatalf("%s authorization of a missing Outpost: %v", c.action, h.policy.calls)
		}
		// An explicit deny on the action answers alike for a stored and a missing Outpost.
		h.policy.deny[c.action] = true
		for _, target := range []string{id, missing} {
			r := h.rest("outposts", "GET", "/outposts/"+target+c.suffix, nil)
			expect(t, r, 403, "AccessDeniedException")
			if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
				t.Fatalf("%s: decision %q", c.action, r.header.Get("X-Simulator-IAM-Decision"))
			}
		}
		delete(h.policy.deny, c.action)
		// A deny on this Outpost stops the read; one on another Outpost does not.
		h.policy.deny[c.action+" "+arn] = true
		expect(t, h.rest("outposts", "GET", "/outposts/"+id+c.suffix, nil), 403, "AccessDeniedException")
		delete(h.policy.deny, c.action+" "+arn)
		h.policy.deny[c.action+" "+missingARN] = true
		expect(t, h.rest("outposts", "GET", "/outposts/"+id+c.suffix, nil), 200, "")
		expect(t, h.rest("outposts", "GET", "/outposts/"+missing+c.suffix, nil), 403, "AccessDeniedException")
		delete(h.policy.deny, c.action+" "+missingARN)
		// A decision other than "allowed" (an implicit deny) refuses as well.
		allow := h.engine.cfg.Authorize
		h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
			if action == c.action {
				return "implicit-deny", nil
			}
			return allow(ctx, principal, action, resource)
		}
		expect(t, h.rest("outposts", "GET", "/outposts/"+id+c.suffix, nil), 403, "AccessDeniedException")
		h.engine.cfg.Authorize = allow
	}
}

// An unsigned request from the embedded reference must carry the service: the
// Outposts paths /sites, /outposts and /catalog share the REST namespace with
// S3 path-style buckets, so without the header a Send reaches S3.
func TestOutpostsReferenceRequestsNameTheService(t *testing.T) {
	h := newHarness(t, outposts)
	paths := h.engine.OpenAPI()["outposts"]["paths"].(map[string]any)
	seen := 0
	for path, entry := range paths {
		for method, operation := range entry.(map[string]any) {
			header := operation.(map[string]any)["parameters"].([]any)[0].(map[string]any)
			if header["name"] != "X-Simulator-Service" || header["required"] != true || header["example"] != "outposts" || header["schema"].(map[string]any)["default"] != "outposts" {
				t.Fatalf("%s %s: an unsigned reference request must name the service: %v", method, path, header)
			}
			seen++
		}
	}
	if seen != len(outposts.Ops) {
		t.Fatalf("%d reference operations for %d bound operations", seen, len(outposts.Ops))
	}
}
