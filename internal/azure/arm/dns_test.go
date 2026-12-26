package arm

import (
	"fmt"
	"strings"
	"testing"
)

const (
	dnsAPI     = "?api-version=2018-05-01"
	privateAPI = "?api-version=2024-06-01"
	zonePath   = rg + "/providers/Microsoft.Network/dnsZones/contoso.com"
	innerPath  = rg + "/providers/Microsoft.Network/privateDnsZones/contoso.internal"
)

func addresses(list ...string) map[string]any {
	records := make([]any, len(list))
	for i, address := range list {
		records[i] = map[string]any{"ipv4Address": address}
	}
	return map[string]any{"properties": map[string]any{"TTL": 60, "ARecords": records}}
}

func recordSet(member string, value any) map[string]any {
	return map[string]any{"properties": map[string]any{"TTL": 60, member: value}}
}

func names(r reply) string {
	var out []string
	items, _ := r.body["value"].([]any)
	for _, item := range items {
		document := item.(map[string]any)
		out = append(out, lastSegment(document["type"].(string))+":"+document["name"].(string))
	}
	return strings.Join(out, " ")
}

func (h *harness) with(header, value, method, path string, body any) reply {
	h.header = [2]string{header, value}
	defer func() { h.header = [2]string{} }()
	return h.do(method, path, body)
}

func TestZoneLifecycle(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	global := map[string]any{"location": "global"}
	runCases(t, h, []hookCase{
		{"single label", "", rg + "/providers/Microsoft.Network/dnsZones/contoso" + dnsAPI, global, 400, "InvalidResourceName"},
		{"long name", "", rg + "/providers/Microsoft.Network/dnsZones/" + strings.Repeat("a", 60) + ".com" + dnsAPI, global, 400, "InvalidResourceName"},
		{"region", "", zonePath + dnsAPI, map[string]any{"location": "eastus"}, 400, "LocationNotAvailableForResourceType"},
		{"private type", "", zonePath + dnsAPI, map[string]any{"location": "global", "properties": map[string]any{"zoneType": "Private"}}, 400, "InvalidRequestContent"},
		{"zone", "", zonePath + dnsAPI, global, 201, ""},
		{"apex name server", "DELETE", zonePath + "/NS/@" + dnsAPI, nil, 400, "BadRequest"},
		{"authority", "DELETE", zonePath + "/SOA/@" + dnsAPI, nil, 400, "BadRequest"},
		{"second authority", "", zonePath + "/SOA/www" + dnsAPI, recordSet("SOARecord", map[string]any{"email": "a.b"}), 400, "BadRequest"},
		{"authority host", "", zonePath + "/SOA/@" + dnsAPI, recordSet("SOARecord", map[string]any{"host": "ns1.example.com."}), 400, "BadRequest"},
		{"authority email", "", zonePath + "/SOA/@" + dnsAPI, recordSet("SOARecord", map[string]any{"email": "admin.example.com", "retryTime": 60}), 200, ""},
		{"without name servers", "", zonePath + "/NS/@" + dnsAPI, recordSet("NSRecords", []any{map[string]any{"nsdname": "ns1.example.com."}}), 400, "BadRequest"},
		{"unknown type", "", zonePath + "/DS/www" + dnsAPI, addresses("10.0.0.1"), 404, "InvalidResourceType"},
		{"address", "", zonePath + "/A/www" + dnsAPI, addresses("10.0.0.1", "10.0.0.2"), 201, ""},
		{"nested name", "", zonePath + "/a/api.eu" + dnsAPI, addresses("10.0.0.3"), 201, ""},
	})
	authority := expect(t, h.do("GET", zonePath+"/SOA/@"+dnsAPI, nil), 200, "")
	if get(authority.body, "properties.SOARecord.host") != "ns1.tenkacloud.invalid." || get(authority.body, "properties.SOARecord.retryTime") != 60.0 || get(authority.body, "properties.SOARecord.refreshTime") != 3600.0 {
		t.Fatalf("the authority keeps what a request leaves out: %s", authority.raw)
	}
	zone := expect(t, h.do("GET", zonePath+dnsAPI, nil), 200, "")
	if get(zone.body, "properties.numberOfRecordSets") != 4.0 || len(get(zone.body, "properties.nameServers").([]any)) != 4 || zone.body["location"] != "global" {
		t.Fatalf("zone %s", zone.raw)
	}
	record := expect(t, h.do("GET", zonePath+"/A/www"+dnsAPI, nil), 200, "")
	if get(record.body, "properties.fqdn") != "www.contoso.com." || record.body["type"] != "Microsoft.Network/dnsZones/A" || record.body["id"] != zonePath+"/A/www" {
		t.Fatalf("record set %s", record.raw)
	}
	for path, want := range map[string]string{
		"/A" + dnsAPI:          "A:www A:api.eu",
		"/recordsets" + dnsAPI: "SOA:@ NS:@ A:www A:api.eu",
		"/all" + dnsAPI + "&$recordsetnamesuffix=eu":   "A:api.eu",
		"/A" + dnsAPI + "&$recordsetnamesuffix=eu":     "A:api.eu",
		"/A" + dnsAPI + "&$recordsetnamesuffix=api.eu": "",
	} {
		if got := names(expect(t, h.do("GET", zonePath+path, nil), 200, "")); got != want {
			t.Fatalf("%s lists %q, want %q", path, got, want)
		}
	}
	page := expect(t, h.do("GET", zonePath+"/recordsets"+dnsAPI+"&$top=3", nil), 200, "")
	next, _ := page.body["nextLink"].(string)
	if got := names(expect(t, h.do("GET", strings.TrimPrefix(next, "http://127.0.0.1:4566/_simulator/providers/azure-arm"), nil), 200, "")); got != "A:api.eu" {
		t.Fatalf("second page %q of %s", got, next)
	}
	expect(t, h.do("DELETE", zonePath+dnsAPI, nil), 200, "")
	expect(t, h.do("PUT", zonePath+dnsAPI, global), 201, "")
	expect(t, h.do("GET", zonePath+"/A/www"+dnsAPI, nil), 404, "ResourceNotFound")
}

func TestRecordSetRules(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	expect(t, h.do("PUT", zonePath+dnsAPI, map[string]any{"location": "global"}), 201, "")
	alias := recordSet("CNAMERecord", map[string]any{"cname": "example.com"})
	many := make([]string, 21)
	for i := range many {
		many[i] = fmt.Sprintf("10.0.1.%d", i)
	}
	text := func(values ...any) map[string]any {
		return recordSet("TXTRecords", []any{map[string]any{"value": values}})
	}
	long := strings.Repeat("x", 255)
	set := func(kind, name string) string { return zonePath + "/" + kind + "/" + name + dnsAPI }
	runCases(t, h, []hookCase{
		{"apex alias", "", set("CNAME", "@"), alias, 400, "BadRequest"},
		{"alias", "", set("CNAME", "www"), alias, 201, ""},
		{"alias update", "", set("CNAME", "www"), alias, 200, ""},
		{"address beside alias", "", set("A", "www"), addresses("10.0.0.1"), 409, "Conflict"},
		{"address", "", set("A", "web"), addresses("10.0.0.1"), 201, ""},
		{"alias beside address", "", set("CNAME", "web"), alias, 409, "Conflict"},
		{"other type", "", set("A", "api"), alias, 400, "BadRequest"},
		{"alias resource", "", set("A", "api"), map[string]any{"properties": map[string]any{"TTL": 60, "targetResource": map[string]any{"id": zonePath}}}, 400, "InvalidRequestContent"},
		{"no time to live", "", set("A", "api"), map[string]any{"properties": map[string]any{"ARecords": []any{}}}, 400, "BadRequest"},
		{"empty", "", set("A", "empty"), addresses(), 201, ""},
		{"too many", "", set("A", "api"), addresses(many...), 400, "BadRequest"},
		{"twice", "", set("A", "api"), addresses("10.0.0.1", "10.0.0.1"), 400, "BadRequest"},
		{"IPv6 in A", "", set("A", "api"), addresses("::1"), 400, "BadRequest"},
		{"IPv4 in AAAA", "", set("AAAA", "api"), recordSet("AAAARecords", []any{map[string]any{"ipv6Address": "10.0.0.1"}}), 400, "BadRequest"},
		{"IPv6", "", set("AAAA", "api"), recordSet("AAAARecords", []any{map[string]any{"ipv6Address": "2001:db8::1"}}), 201, ""},
		{"wildcard", "", set("MX", "*.eu"), recordSet("MXRecords", []any{map[string]any{"preference": 10, "exchange": "mail.contoso.com."}}), 201, ""},
		{"preference", "", set("MX", "eu"), recordSet("MXRecords", []any{map[string]any{"preference": 65536, "exchange": "mail.contoso.com."}}), 400, "BadRequest"},
		{"wildcard name servers", "", set("NS", "*"), recordSet("NSRecords", []any{map[string]any{"nsdname": "ns1.example.com."}}), 400, "BadRequest"},
		{"delegation", "", set("NS", "child"), recordSet("NSRecords", []any{map[string]any{"nsdname": "ns1.example.com."}}), 201, ""},
		{"service without protocol", "", set("SRV", "_sip"), recordSet("SRVRecords", []any{map[string]any{"priority": 1, "weight": 1, "port": 5060, "target": "sip.contoso.com"}}), 400, "BadRequest"},
		{"service", "", set("SRV", "_sip._tcp"), recordSet("SRVRecords", []any{map[string]any{"priority": 1, "weight": 1, "port": 5060, "target": "sip.contoso.com"}}), 201, ""},
		{"certificate authority", "", set("CAA", "@"), recordSet("caaRecords", []any{map[string]any{"flags": 0, "tag": "issue", "value": "ca.example.com"}}), 201, ""},
		{"certificate authority flags", "", set("CAA", "@"), recordSet("caaRecords", []any{map[string]any{"flags": 256, "tag": "issue", "value": "ca.example.com"}}), 400, "BadRequest"},
		{"pointer", "", set("PTR", "1"), recordSet("PTRRecords", []any{map[string]any{"ptrdname": "not a name"}}), 400, "BadRequest"},
		{"text", "", set("TXT", "@"), text(long, long), 201, ""},
		{"long text", "", set("TXT", "@"), text(long + "x"), 400, "BadRequest"},
		{"much text", "", set("TXT", "@"), text(long, long, long, long, long, long, long, long, long, long, long, long, long, long, long, long, long), 400, "BadRequest"},
		{"bad name", "", set("A", "a*b"), addresses("10.0.0.1"), 400, "InvalidResourceName"},
		{"long label", "", set("A", strings.Repeat("a", 64)), addresses("10.0.0.1"), 400, "InvalidResourceName"},
	})
}

func TestRecordSetConditions(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	expect(t, h.do("PUT", zonePath+dnsAPI, map[string]any{"location": "global"}), 201, "")
	path := zonePath + "/A/www" + dnsAPI
	expect(t, h.with("If-Match", "*", "PUT", path, addresses("10.0.0.1")), 412, "PreconditionFailed")
	first := expect(t, h.with("If-None-Match", "*", "PUT", path, addresses("10.0.0.1")), 201, "").body["etag"].(string)
	expect(t, h.with("If-None-Match", "*", "PUT", path, addresses("10.0.0.2")), 412, "PreconditionFailed")
	body := addresses("10.0.0.2")
	body["etag"] = first
	second := expect(t, h.with("If-Match", first, "PUT", path, body), 200, "").body["etag"].(string)
	if second == first {
		t.Fatal("a write must change the ETag")
	}
	expect(t, h.with("If-Match", first, "PATCH", path, map[string]any{"properties": map[string]any{"TTL": 30}}), 412, "PreconditionFailed")
	patched := expect(t, h.with("If-Match", second, "PATCH", path, map[string]any{"properties": map[string]any{"TTL": 30}}), 200, "")
	if get(patched.body, "properties.TTL") != 30.0 || len(get(patched.body, "properties.ARecords").([]any)) != 1 {
		t.Fatalf("patched %s", patched.raw)
	}
	expect(t, h.with("If-Match", second, "DELETE", path, nil), 412, "PreconditionFailed")
	expect(t, h.with("If-Match", "*", "DELETE", path, nil), 200, "")
	expect(t, h.do("DELETE", path, nil), 204, "")
}

func TestPrivateZonesAndLinks(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	h.vnet(vnetPath, "10.0.0.0/16")
	link := func(properties map[string]any) map[string]any {
		out := map[string]any{"virtualNetwork": map[string]any{"id": vnetPath}}
		for k, v := range properties {
			out[k] = v
		}
		return map[string]any{"location": "global", "properties": out}
	}
	global := map[string]any{"location": "global"}
	zone := func(name string) string {
		return rg + "/providers/Microsoft.Network/privateDnsZones/" + name + privateAPI
	}
	at := innerPath + "/virtualNetworkLinks/"
	runCases(t, h, []hookCase{
		{"reserved", "", zone("Windows.net"), global, 400, "BadRequest"},
		{"private link name", "", zone("privatelink.vault.example.net"), global, 201, ""},
		{"zone", "", innerPath + privateAPI, global, 201, ""},
		{"record", "", innerPath + "/A/db" + privateAPI, map[string]any{"properties": map[string]any{"ttl": 10, "aRecords": []any{map[string]any{"ipv4Address": "10.0.0.4"}}}}, 201, ""},
		{"no name servers", "", innerPath + "/NS/child" + privateAPI, map[string]any{"properties": map[string]any{"ttl": 10}}, 404, "InvalidResourceType"},
		{"registration", "", at + "one" + privateAPI, link(map[string]any{"registrationEnabled": true}), 400, "InvalidRequestContent"},
		{"no network", "", at + "one" + privateAPI, global, 400, "InvalidRequestContent"},
		{"missing network", "", at + "one" + privateAPI, map[string]any{"location": "global", "properties": map[string]any{"virtualNetwork": map[string]any{"id": vnetPath + "x"}}}, 400, "InvalidResourceReference"},
		{"redirect", "", at + "one" + privateAPI, link(map[string]any{"resolutionPolicy": "NxDomainRedirect"}), 400, "BadRequest"},
		{"link", "", at + "one" + privateAPI, link(nil), 201, ""},
		{"second link", "", at + "two" + privateAPI, link(nil), 409, "Conflict"},
		{"private link", "", rg + "/providers/Microsoft.Network/privateDnsZones/privatelink.vault.example.net/virtualNetworkLinks/one" + privateAPI, link(map[string]any{"resolutionPolicy": "NxDomainRedirect"}), 201, ""},
		{"zone with a link", "DELETE", innerPath + privateAPI, nil, 409, "CannotDeleteResource"},
	})
	got := expect(t, h.do("GET", innerPath+privateAPI, nil), 200, "")
	if get(got.body, "properties.numberOfVirtualNetworkLinks") != 1.0 || get(got.body, "properties.numberOfRecordSets") != 2.0 {
		t.Fatalf("zone %s", got.raw)
	}
	if all := names(expect(t, h.do("GET", innerPath+"/ALL"+privateAPI, nil), 200, "")); all != "SOA:@ A:db" {
		t.Fatalf("record sets %q", all)
	}
	// Azure deletes the links of a virtual network together with the network.
	expect(t, h.do("DELETE", vnetPath+netAPI, nil), 200, "")
	expect(t, h.do("GET", at+"one"+privateAPI, nil), 404, "ResourceNotFound")
	expect(t, h.do("DELETE", innerPath+privateAPI, nil), 200, "")
	expect(t, h.do("GET", innerPath+"/A/db"+privateAPI, nil), 404, "ParentResourceNotFound")
}

func TestDNSReportsStorageFaults(t *testing.T) {
	armFaultSweep(t, []armStep{
		{"PUT", "/subscriptions/" + sub + "/resourcegroups/rg1" + v("2025-04-01"), map[string]any{"location": "eastus"}},
		{"PUT", vnetPath + netAPI, map[string]any{"location": "eastus", "properties": map[string]any{"addressSpace": map[string]any{"addressPrefixes": []any{"10.0.0.0/16"}}}}},
		{"PUT", innerPath + privateAPI, map[string]any{"location": "global"}},
		{"PUT", innerPath + "/virtualNetworkLinks/one" + privateAPI, map[string]any{"location": "global", "properties": map[string]any{"virtualNetwork": map[string]any{"id": vnetPath}}}},
		{"PUT", innerPath + "/CNAME/www" + privateAPI, map[string]any{"properties": map[string]any{"ttl": 10, "cnameRecord": map[string]any{"cname": "db.contoso.internal"}}}},
		{"GET", innerPath + privateAPI, nil},
		{"DELETE", vnetPath + netAPI, nil},
		{"DELETE", innerPath + privateAPI, nil},
	})
}
