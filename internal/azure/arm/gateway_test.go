package arm

import (
	"strings"
	"testing"
)

const (
	agwPath = netPath + "applicationGateways/agw"
	wafPath = netPath + "ApplicationGatewayWebApplicationFirewallPolicies/waf"
)

// siteGateway serves two sites on one port, one of them by path, and
// redirects a third port to them. AGW stands for its ID.
const siteGateway = `{"location":"eastus","properties":{"sku":{"name":"WAF_v2"},"autoscaleConfiguration":{"minCapacity":0,"maxCapacity":2},
 "firewallPolicy":{"id":"NET/ApplicationGatewayWebApplicationFirewallPolicies/waf"},
 "gatewayIPConfigurations":[{"name":"place","properties":{"subnet":{"id":"VNET/subnets/agw"}}}],
 "frontendIPConfigurations":[{"name":"front","properties":{"publicIPAddress":{"id":"NET/publicIPAddresses/one"}}},
  {"name":"inner","properties":{"subnet":{"id":"VNET/subnets/agw"},"privateIPAllocationMethod":"Static","privateIPAddress":"10.0.1.10"}}],
 "frontendPorts":[{"name":"http","properties":{"port":80}},{"name":"old","properties":{"port":8080}}],
 "backendAddressPools":[{"name":"web","properties":{"backendAddresses":[{"ipAddress":"10.0.2.4"},{"fqdn":"web.example.com"}]}},{"name":"images"}],
 "probes":[{"name":"live","properties":{"protocol":"Http","host":"web.example.com","path":"/live","interval":30,"timeout":30,"unhealthyThreshold":3}}],
 "backendHttpSettingsCollection":[{"name":"plain","properties":{"port":80,"protocol":"Http","requestTimeout":20,"probe":{"id":"AGW/probes/live"}}}],
 "httpListeners":[
  {"name":"shop","properties":{"protocol":"Http","hostNames":["shop.example.com","*.shop.example.com"],"frontendIPConfiguration":{"id":"AGW/frontendIPConfigurations/front"},"frontendPort":{"id":"AGW/frontendPorts/http"},"firewallPolicy":{"id":"NET/ApplicationGatewayWebApplicationFirewallPolicies/waf"}}},
  {"name":"rest","properties":{"protocol":"Http","frontendIPConfiguration":{"id":"AGW/frontendIPConfigurations/front"},"frontendPort":{"id":"AGW/frontendPorts/http"}}},
  {"name":"moved","properties":{"protocol":"Http","frontendIPConfiguration":{"id":"AGW/frontendIPConfigurations/front"},"frontendPort":{"id":"AGW/frontendPorts/old"}}}],
 "redirectConfigurations":[{"name":"to-rest","properties":{"redirectType":"Permanent","targetListener":{"id":"AGW/httpListeners/rest"}}}],
 "urlPathMaps":[{"name":"paths","properties":{"defaultBackendAddressPool":{"id":"AGW/backendAddressPools/web"},"defaultBackendHttpSettings":{"id":"AGW/backendHttpSettingsCollection/plain"},
  "pathRules":[{"name":"images","properties":{"paths":["/images/*"],"backendAddressPool":{"id":"AGW/backendAddressPools/images"},"backendHttpSettings":{"id":"AGW/backendHttpSettingsCollection/plain"},"firewallPolicy":{"id":"NET/ApplicationGatewayWebApplicationFirewallPolicies/waf"}}}]}}],
 "requestRoutingRules":[
  {"name":"shop","properties":{"ruleType":"PathBasedRouting","priority":10,"httpListener":{"id":"AGW/httpListeners/shop"},"urlPathMap":{"id":"AGW/urlPathMaps/paths"}}},
  {"name":"rest","properties":{"ruleType":"Basic","priority":20,"httpListener":{"id":"AGW/httpListeners/rest"},"backendAddressPool":{"id":"AGW/backendAddressPools/web"},"backendHttpSettings":{"id":"AGW/backendHttpSettingsCollection/plain"}}},
  {"name":"moved","properties":{"ruleType":"Basic","priority":30,"httpListener":{"id":"AGW/httpListeners/moved"},"redirectConfiguration":{"id":"AGW/redirectConfigurations/to-rest"}}}]}}`

func gatewayHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.group("rg1")
	h.vnet(vnetPath, "10.0.0.0/16")
	h.subnet(vnetPath, "agw", "10.0.1.0/24")
	h.address("one", "Standard")
	expect(t, h.do("PUT", wafPath+netAPI, object(`{"location":"eastus","properties":{"managedRules":{"managedRuleSets":[{"ruleSetType":"OWASP","ruleSetVersion":"3.2"}]}}}`)), 201, "")
	return h
}

// edited replaces one part of a document.
func edited(t *testing.T, document, old, with string) map[string]any {
	t.Helper()
	if strings.Count(document, old) != 1 {
		t.Fatalf("%q is not once in the document", old)
	}
	return object(strings.ReplaceAll(strings.Replace(document, old, with, 1), "AGW/", agwPath+"/"))
}

func TestApplicationGateway(t *testing.T) {
	h := gatewayHarness(t)
	at := agwPath + netAPI
	created := expect(t, h.do("PUT", at, edited(t, siteGateway, "WAF_v2", "WAF_v2")), 201, "").body
	if _, claimed := lookup(created, "properties.operationalState"); claimed || get(created, "properties.sku.tier") != "WAF_v2" {
		t.Fatalf("the record claims a state: %v", created)
	}
	if got := get(created, "properties.urlPathMaps").([]any)[0].(map[string]any)["properties"].(map[string]any)["pathRules"].([]any)[0].(map[string]any)["id"]; got != agwPath+"/urlPathMaps/paths/pathRules/images" {
		t.Fatalf("the path rule has the ID %v", got)
	}
	if got := ids(created, "properties.redirectConfigurations[].properties.requestRoutingRules[].id"); got != "moved" {
		t.Fatalf("the redirection names its rules: %q", got)
	}
	policy := expect(t, h.do("GET", wafPath+netAPI, nil), 200, "").body
	for path, want := range map[string]string{"applicationGateways": "agw", "httpListeners": "shop", "pathBasedRules": "images"} {
		if got := ids(policy, "properties."+path+"[].id"); got != want {
			t.Fatalf("the policy names %q in %s, want %q", got, path, want)
		}
	}
	subnet := expect(t, h.do("GET", vnetPath+"/subnets/agw"+netAPI, nil), 200, "").body
	if a, b := ids(subnet, "properties.applicationGatewayIPConfigurations[].id"), ids(subnet, "properties.ipConfigurations[].id"); a != "place" || b != "inner" {
		t.Fatalf("the subnet names %q and %q", a, b)
	}
	runCases(t, h, []hookCase{
		{"policy in use", "DELETE", wafPath + netAPI, nil, 409, "InUseFirewallPolicyCannotBeDeleted"},
		{"subnet in use", "DELETE", vnetPath + "/subnets/agw" + netAPI, nil, 409, "InUseSubnetCannotBeDeleted"},
		{"subnet prefix", "", vnetPath + "/subnets/agw" + netAPI, object(`{"properties":{"addressPrefix":"10.0.3.0/24"}}`), 400, "InUsePrefixCannotBeDeleted"},
		{"address in use", "", netPath + "publicIPAddresses/one" + netAPI, object(`{"location":"eastus","sku":{"name":"Basic"}}`), 400, "InvalidRequestFormat"},
		{"balancer in the subnet", "", lbPath + netAPI, object(`{"location":"eastus","properties":{"frontendIPConfigurations":[{"name":"front","properties":{"subnet":{"id":"VNET/subnets/agw"}}}]}}`), 400, "SubnetCannotBeShared"},
		{"vault that allows the subnet", "", rg + "/providers/Microsoft.KeyVault/vaults/v1vault" + v("2026-05-15"), object(`{"location":"eastus","properties":{"tenantId":"` + tenant + `","sku":{"family":"A","name":"standard"},"accessPolicies":[],"networkAcls":{"virtualNetworkRules":[{"id":"VNET/subnets/agw"}]}}}`), 201, ""},
		{"policy taken away", "", at, edited(t, siteGateway, "\n \"firewallPolicy\":{\"id\":\"NET/ApplicationGatewayWebApplicationFirewallPolicies/waf\"},", ""), 400, "InvalidRequestFormat"},
		{"health", "POST", agwPath + "/backendhealth" + netAPI, nil, 501, "NotImplemented"},
		{"start", "POST", agwPath + "/start" + netAPI, nil, 501, "NotImplemented"},
		{"tags", "PATCH", at, object(`{"tags":{"a":"b"}}`), 200, ""},
		{"delete", "DELETE", at, nil, 200, ""},
		{"policy", "DELETE", wafPath + netAPI, nil, 200, ""},
	})
}

func TestApplicationGatewayChecks(t *testing.T) {
	h := gatewayHarness(t)
	at := agwPath + netAPI
	expect(t, h.do("PUT", vnetPath+"/subnets/GatewaySubnet"+netAPI, object(`{"properties":{"addressPrefix":"10.0.9.0/24"}}`)), 201, "")
	for _, c := range [][3]string{
		{"WAF_v2", "Standard_Small", "InvalidRequestContent"},
		{`"name":"WAF_v2"`, `"name":"WAF_v2","tier":"Standard_v2"`, "InvalidRequestFormat"},
		{`"name":"WAF_v2"`, `"name":"Standard_v2"`, "InvalidRequestFormat"},
		{`"name":"WAF_v2"`, `"name":"WAF_v2","capacity":2`, "InvalidRequestFormat"},
		{`"minCapacity":0`, `"minCapacity":3`, "InvalidRequestFormat"},
		{`"gatewayIPConfigurations":[{"name":"place","properties":{"subnet":{"id":"VNET/subnets/agw"}}}]`, `"gatewayIPConfigurations":[]`, "InvalidRequestFormat"},
		{`"place","properties":{"subnet":{"id":"VNET/subnets/agw"`, `"place","properties":{"subnet":{"id":"VNET/subnets/GatewaySubnet"`, "InvalidRequestFormat"},
		{`"privateIPAllocationMethod":"Static","privateIPAddress":"10.0.1.10"`, `"privateIPAllocationMethod":"Dynamic"`, "InvalidRequestFormat"},
		{`"port":8080`, `"port":80`, "InvalidRequestFormat"},
		{`{"ipAddress":"10.0.2.4"}`, `{"ipAddress":"10.0.2.4","fqdn":"a.example.com"}`, "InvalidRequestFormat"},
		{`{"ipAddress":"10.0.2.4"}`, `{"ipAddress":"none"}`, "InvalidRequestFormat"},
		{`"path":"/live"`, `"path":"live"`, "InvalidRequestFormat"},
		{`"unhealthyThreshold":3`, `"unhealthyThreshold":21`, "InvalidRequestFormat"},
		{`"requestTimeout":20`, `"requestTimeout":0`, "InvalidRequestFormat"},
		{`AGW/probes/live`, `AGW/probes/dead`, "InvalidResourceReference"},
		{`"protocol":"Http","hostNames"`, `"protocol":"Https","hostNames"`, "InvalidRequestFormat"},
		{`"hostNames":["shop.example.com","*.shop.example.com"],`, ``, "InvalidRequestFormat"},
		{`"*.shop.example.com"`, `"a b"`, "InvalidRequestFormat"},
		{`"frontendPort":{"id":"AGW/frontendPorts/old"}`, `"frontendPort":{"id":"AGW/frontendPorts/http"}`, "InvalidRequestFormat"},
		{`"targetListener":{"id":"AGW/httpListeners/rest"}`, `"targetUrl":"ftp://example.com"`, "InvalidRequestFormat"},
		{`"/images/*"`, `"/images/*.jpg"`, "InvalidRequestFormat"},
		{`"/images/*"`, `"images"`, "InvalidRequestFormat"},
		{`"backendAddressPool":{"id":"AGW/backendAddressPools/images"},`, ``, "InvalidRequestFormat"},
		{`"priority":20,`, `"priority":10,`, "InvalidRequestFormat"},
		{`"priority":20,`, ``, "InvalidRequestFormat"},
		{`"priority":30,"httpListener":{"id":"AGW/httpListeners/moved"}`, `"priority":30,"httpListener":{"id":"AGW/httpListeners/rest"}`, "InvalidRequestFormat"},
		{`"ruleType":"PathBasedRouting"`, `"ruleType":"Basic"`, "InvalidRequestFormat"},
		{`"ruleType":"PathBasedRouting"`, `"ruleType":"AdvancedRouting"`, "InvalidRequestContent"},
		{`"redirectConfiguration":{"id"`, `"backendAddressPool":{"id":"AGW/backendAddressPools/web"},"redirectConfiguration":{"id"`, "InvalidRequestFormat"},
		{`"probes":[`, `"sslCertificates":[{"name":"c","properties":{"data":"AAAA","password":"hidden-value"}}],"probes":[`, "InvalidRequestContent"},
		{`"probes":[`, `"sslCertificates":[{"name":"c","properties":{"keyVaultSecretId":"https://v1vault.vault.azure.net/secrets/cert"}}],"probes":[`, "InvalidRequestFormat"},
	} {
		got := expect(t, h.do("PUT", at, edited(t, siteGateway, c[0], c[1])), 400, c[2])
		if strings.Contains(got.raw, "hidden-value") {
			t.Fatalf("the refusal shows the password: %s", got.raw)
		}
	}
	expect(t, h.do("GET", at, nil), 404, "ResourceNotFound")

	// HTTPS needs a certificate in a vault and an identity to read it.
	identity := rg + "/providers/Microsoft.ManagedIdentity/userAssignedIdentities/reader"
	expect(t, h.do("PUT", identity+v("2024-11-30"), map[string]any{"location": "eastus"}), 201, "")
	secure := strings.NewReplacer(`{"location":"eastus",`, `{"location":"eastus","identity":{"type":"UserAssigned","userAssignedIdentities":{"`+identity+`":{}}},`,
		`"probes":[`, `"sslCertificates":[{"name":"c","properties":{"keyVaultSecretId":"https://v1vault.vault.azure.net/secrets/cert"}}],"probes":[`,
		`"frontendPort":{"id":"AGW/frontendPorts/old"}`, `"sslCertificate":{"id":"AGW/sslCertificates/c"},"frontendPort":{"id":"AGW/frontendPorts/old"}`,
		`{"name":"moved","properties":{"protocol":"Http"`, `{"name":"moved","properties":{"protocol":"Https"`).Replace(siteGateway)
	expect(t, h.do("PUT", at, edited(t, secure, "WAF_v2", "WAF_v2")), 201, "")
}

func TestWAFPolicyRules(t *testing.T) {
	h := gatewayHarness(t)
	with := func(rules string) map[string]any {
		return object(`{"location":"eastus","properties":{"managedRules":{"managedRuleSets":[{"ruleSetType":"OWASP","ruleSetVersion":"3.2"}]},"customRules":[` + rules + `]}}`)
	}
	rule := func(name, priority, rest string) string {
		return `{"name":"` + name + `","priority":` + priority + `,"action":"Block",` + rest + `}`
	}
	const (
		match = `"ruleType":"MatchRule","matchConditions":[{"operator":"IPMatch","matchVariables":[{"variableName":"RemoteAddr"}],"matchValues":["192.0.2.0/24"]}]`
		rate  = `"ruleType":"RateLimitRule","rateLimitThreshold":10,"rateLimitDuration":"OneMin","groupByUserSession":[{"groupByVariables":[{"variableName":"ClientAddr"}]}],"matchConditions":[{"operator":"Any","matchVariables":[{"variableName":"RequestUri"}],"matchValues":[]}]`
	)
	at := wafPath + netAPI
	replaced := func(text, old, new string) string { return strings.Replace(text, old, new, 1) }
	runCases(t, h, []hookCase{
		{"rules", "", at, with(rule("a", "1", match) + "," + rule("b", "2", rate)), 200, ""},
		{"same priority", "", at, with(rule("a", "1", match) + "," + rule("b", "1", rate)), 400, "InvalidRequestFormat"},
		{"same name", "", at, with(rule("a", "1", match) + "," + rule("A", "2", rate)), 400, "InvalidRequestFormat"},
		{"priority", "", at, with(rule("a", "101", match)), 400, "InvalidRequestFormat"},
		{"variable", "", at, with(rule("a", "1", replaced(match, "RemoteAddr", "RequestUri"))), 400, "InvalidRequestFormat"},
		{"address", "", at, with(rule("a", "1", replaced(match, "192.0.2.0/24", "somewhere"))), 400, "InvalidRequestFormat"},
		{"no values", "", at, with(rule("a", "1", replaced(match, `"192.0.2.0/24"`, ""))), 400, "InvalidRequestFormat"},
		{"no threshold", "", at, with(rule("a", "1", replaced(rate, `"rateLimitThreshold":10,`, ""))), 400, "InvalidRequestFormat"},
		{"threshold of a match", "", at, with(rule("a", "1", match+`,"rateLimitThreshold":10`)), 400, "InvalidRequestFormat"},
		{"no type", "", at, with(rule("a", "1", replaced(match, "MatchRule", "Invalid"))), 400, "InvalidRequestFormat"},
	})
}
