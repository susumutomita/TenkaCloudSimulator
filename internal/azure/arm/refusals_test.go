package arm

import (
	"strconv"
	"strings"
	"testing"
)

// refuses writes a document with one part replaced at a time, and expects the
// refusal with the given part of its message. Many rules have the same code, so
// the message tells which of them refused.
func (h *harness) refuses(path, document string, changes [][3]string) {
	h.t.Helper()
	for _, c := range changes {
		got := h.do("PUT", path+netAPI, edited(h.t, document, c[0], c[1]))
		if got.status != 400 && got.status != 409 || !strings.Contains(got.raw, c[2]) {
			h.t.Errorf("%s with %s: want a refusal with %q, got %d %s", path, c[1], c[2], got.status, got.raw)
		}
	}
}

func refusalHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.group("rg1")
	h.vnet(vnetPath, "10.0.0.0/16")
	h.vnet(vnetPath+"b", "10.1.0.0/16")
	expect(t, h.do("PUT", vnetPath+"w"+netAPI, object(`{"location":"westeurope","properties":{"addressSpace":{"addressPrefixes":["10.2.0.0/16"]}}}`)), 201, "")
	h.subnet(vnetPath, "app", "10.0.1.0/24")
	h.subnet(vnetPath, "GatewaySubnet", "10.0.2.0/24")
	h.subnet(vnetPath+"b", "app", "10.1.1.0/24")
	h.subnet(vnetPath+"w", "app", "10.2.1.0/24")
	for _, name := range []string{"one", "two"} {
		h.address(name, "Standard")
	}
	expect(t, h.do("PUT", netPath+"publicIPAddresses/far"+netAPI, object(`{"location":"westeurope","sku":{"name":"Standard"}}`)), 201, "")
	return h
}

func TestBalancerRefusals(t *testing.T) {
	h := refusalHarness(t)
	const inbound = `"outboundRules":[`
	nat := func(rest string) string {
		return `"inboundNatRules":[{"name":"ssh","properties":{"frontendIPConfiguration":{"id":"LB/frontendIPConfigurations/front"},"protocol":"Tcp"` + rest + `}}],"outboundRules":[`
	}
	h.refuses(lbPath, publicBalancer, [][3]string{
		{"Addresses/one", "Addresses/far", "must be in the location 'eastus'"},
		{`"properties":{"publicIPAddress":{"id":"NET/publicIPAddresses/one"}}`, `"properties":{}`, "either a publicIPAddress or a subnet"},
		{`{"location":"eastus",`, `{"location":"eastus","sku":{"name":"Standard","tier":"Global"},`, "must be Regional"},
		{`"probes":[`, `"scope":"Private","probes":[`, "does not match the frontends"},
		{`{"name":"front",`, `{"name":"inner","properties":{"subnet":{"id":"VNET/subnets/app"}}},{"name":"front",`, "either public or internal"},
		{`{"ipAddress":"10.0.0.4","virtualNetwork":{"id":"VNET"}}}`, `{"ipAddress":"10.0.0.4","virtualNetwork":{"id":"VNET"}}},{"name":"A","properties":{"ipAddress":"10.0.0.5","virtualNetwork":{"id":"VNET"}}}`, "a unique name"},
		{`{"ipAddress":"10.0.0.4","virtualNetwork":{"id":"VNET"}}}`, `{"ipAddress":"10.0.0.4","virtualNetwork":{"id":"VNET"}}},{"name":"b","properties":{"ipAddress":"10.1.0.5","virtualNetwork":{"id":"VNETb"}}}`, "in one virtual network"},
		{`"backendAddressPools":[`, `"backendAddressPools":[{"name":"a b"},`, "a valid name"},
		{`"backendAddressPools":[`, `"backendAddressPools":[` + strings.Repeat(`{"name":"x"},`, maxElements), "at most 50 elements"},
		{`"frontendIPConfiguration":{"id":"LB/frontendIPConfigurations/FRONT"},`, ``, "needs a frontendIPConfiguration"},
		{`"probe":{"id":"LB/probes/live"}`, `"backendAddressPools":[{"id":"LB/backendAddressPools/pool"},{"id":"LB/backendAddressPools/pool"}]`, "only one backend pool"},
		{`"frontendIPConfigurations":[{"id":"LB/frontendIPConfigurations/front"}]`, `"frontendIPConfigurations":[]`, "at least one public frontend"},
		{inbound, nat(`,"frontendPort":22`), "a backendPort"},
		{inbound, nat(`,"backendPort":22`), "either a frontendPort"},
		{inbound, nat(`,"backendPort":22,"frontendPort":65535`), "between 1 and 65534"},
	})
	h.refuses(lbPath, `{"location":"eastus","properties":{"frontendIPConfigurations":[{"name":"front","properties":{"subnet":{"id":"VNET/subnets/app"}}}]}}`, [][3]string{
		{"VNET/subnets/app", "VNET/subnets/GatewaySubnet", "only be used by the service"},
		{"VNET/subnets/app", "VNETw/subnets/app", "virtual network of the subnet"},
		{`"frontendIPConfigurations":[`, `"frontendIPConfigurations":[{"name":"other","properties":{"subnet":{"id":"VNETb/subnets/app"}}},`, "frontends of a load balancer must be in one"},
	})
	var many []string
	for i := range 17 {
		h.address("many"+strconv.Itoa(i), "Standard")
		many = append(many, `{"id":"NET/publicIPAddresses/many`+strconv.Itoa(i)+`"}`)
	}
	const gateway = `{"location":"eastus","sku":{"name":"Standard"},"properties":{}}`
	h.refuses(natPath, gateway, [][3]string{
		{`"properties":{}`, `"zones":["1","2"]`, "at most one availability zone"},
		{`"properties":{}`, `"properties":{"publicIpAddresses":[` + strings.Join(many, ",") + `]}`, "at most 16"},
	})
	expect(t, h.do("PUT", natPath+netAPI, object(gateway)), 201, "")
	h.refuses(vnetPath+"w/subnets/app", `{"properties":{"addressPrefix":"10.2.1.0/24"}}`, [][3]string{{`{"addressPrefix"`, `{"natGateway":{"id":"NET/natGateways/nat"},"addressPrefix"`, "location of the virtual network"}})
}

func TestApplicationGatewayRefusals(t *testing.T) {
	h := gatewayHarness(t)
	h.subnet(vnetPath, "app", "10.0.2.0/24")
	h.address("two", "Standard")
	const (
		scale = `"sku":{"name":"WAF_v2"},"autoscaleConfiguration":{"minCapacity":0,"maxCapacity":2}`
		inner = `{"subnet":{"id":"VNET/subnets/agw"},"privateIPAllocationMethod":"Static","privateIPAddress":"10.0.1.10"}`
		rest  = `{"name":"rest","properties":{"protocol":"Http",`
		paths = `"pathRules":[{"name":"images","properties":{"paths":["/images/*"],"backendAddressPool":{"id":"AGW/backendAddressPools/images"},"backendHttpSettings":{"id":"AGW/backendHttpSettingsCollection/plain"},"firewallPolicy":{"id":"NET/ApplicationGatewayWebApplicationFirewallPolicies/waf"}}}]`
	)
	h.refuses(agwPath, siteGateway, [][3]string{
		{scale, `"sku":{"name":"WAF_v2","capacity":126}`, "between 1 and 125"},
		{inner, `{}`, "either a publicIPAddress or a subnet"},
		{inner, `{"subnet":{"id":"VNET/subnets/app"}}`, "must be in the subnet of the application gateway"},
		{inner, `{"publicIPAddress":{"id":"NET/publicIPAddresses/two"}}`, "at most one public"},
		{`{"port":80,"protocol":"Http",`, `{"protocol":"Http",`, "need a port"},
		{`{"port":80,"protocol":"Http",`, `{"port":80,"protocol":"Http","hostName":"a.example.com","pickHostNameFromBackendAddress":true,`, "either a hostName or pick"},
		{`{"location":"eastus",`, `{"location":"eastus","identity":{"type":"SystemAssigned"},`, "at most one managed identity"},
		{`"frontendPort":{"id":"AGW/frontendPorts/old"}`, `"hostName":""`, "a frontendPort"},
		{rest, rest + `"hostName":"a.example.com","hostNames":["b.example.com"],`, "either a hostName or at most 5"},
		{paths, `"pathRules":[]`, "needs a path rule"},
		{`["/images/*"]`, `[]`, "needs a path."},
		{`"ruleType":"Basic","priority":20,`, `"ruleType":"Basic","priority":20,"urlPathMap":{"id":"AGW/urlPathMaps/paths"},`, "cannot have a urlPathMap"},
		{`,"urlPathMap":{"id":"AGW/urlPathMaps/paths"}`, ``, "needs a urlPathMap"},
	})
	h.refuses(agwPath, siteGateway[:strings.Index(siteGateway, `"requestRoutingRules"`)]+`"requestRoutingRules":[]}}`, [][3]string{{"WAF_v2", "WAF_v2", "needs a request routing rule"}})

	identity := rg + "/providers/Microsoft.ManagedIdentity/userAssignedIdentities/reader"
	expect(t, h.do("PUT", identity+v("2024-11-30"), map[string]any{"location": "eastus"}), 201, "")
	h.refuses(agwPath, strings.NewReplacer(`{"location":"eastus",`, `{"location":"eastus","identity":{"type":"UserAssigned","userAssignedIdentities":{"`+identity+`":{}}},`,
		`"probes":[`, `"sslCertificates":[{"name":"c","properties":{"keyVaultSecretId":"https://v1vault.vault.azure.net/secrets/cert"}}],"probes":[`).Replace(siteGateway), [][3]string{
		{rest, `{"name":"rest","properties":{"protocol":"Https","sslCertificate":{"id":"AGW/sslCertificates/c"},`, "a listener with another protocol"}})

	const rule = `{"priority":1,"action":"Block","ruleType":"MatchRule","matchConditions":[{"operator":"Any","matchVariables":[{"variableName":"RequestUri"}],"matchValues":[]}]}`
	h.refuses(wafPath, `{"location":"eastus","properties":{"managedRules":{"managedRuleSets":[{"ruleSetType":"OWASP","ruleSetVersion":"3.2"}]},"customRules":[`+rule+`]}}`, [][3]string{
		{rule, strings.Repeat(rule+",", 100) + rule, "at most 100 custom rules"},
		{`{"ruleSetType":"OWASP","ruleSetVersion":"3.2"}`, `{"ruleSetType":"OWASP","ruleSetVersion":"3.2"},{"ruleSetType":"owasp","ruleSetVersion":"3.1"}`, "is used twice"},
		{`[{"operator":"Any","matchVariables":[{"variableName":"RequestUri"}],"matchValues":[]}]`, `[]`, "needs a match condition"},
	})
}

func TestFirewallRefusals(t *testing.T) {
	h := refusalHarness(t)
	h.subnet(vnetPath, "AzureFirewallSubnet", "10.0.3.0/26")
	policy := `{"location":"eastus","properties":{"sku":{"tier":"Basic"}}}`
	expect(t, h.do("PUT", netPath+"firewallPolicies/small"+netAPI, object(policy)), 201, "")
	expect(t, h.do("PUT", basePath+netAPI, object(`{"location":"eastus"}`)), 201, "")
	expect(t, h.do("PUT", netPath+"ipGroups/office"+netAPI, object(`{"location":"eastus"}`)), 201, "")
	const subnet, address = `"subnet":{"id":"VNET/subnets/AzureFirewallSubnet"}`, `"publicIPAddress":{"id":"NET/publicIPAddresses/one"}`
	h.refuses(fwPath, firewallDocument, [][3]string{
		{subnet + "," + address + "}}]", subnet + "," + address + `}},{"name":"more","properties":{"subnet":{"id":"VNET/subnets/app"},"publicIPAddress":{"id":"NET/publicIPAddresses/two"}}}]`, "Only one IP configuration"},
		{subnet + ",", ``, "needs the subnet AzureFirewallSubnet"},
		{`"ipConfigurations"`, `"managementIpConfiguration":{"name":"manage","properties":{"subnet":{"id":"VNETb/subnets/app"},"publicIPAddress":{"id":"NET/publicIPAddresses/two"}}},"ipConfigurations"`, "in the virtual network of the firewall"},
		{`"ipConfigurations"`, `"autoscaleConfiguration":{"minCapacity":4,"maxCapacity":3},"ipConfigurations"`, "must not be below"},
	})
	h.refuses(basePath, `{"location":"eastus","properties":{}}`, [][3]string{
		{`{}`, `{"dnsSettings":{"servers":["dns.example.com"]}}`, "The DNS server"},
		{`{}`, `{"threatIntelWhitelist":{"ipAddresses":["home"]}}`, "'home' is not"},
		{`{}`, `{"snat":{"privateRanges":["work"]}}`, "'work' is not"},
	})
	h.refuses(netPath+"firewallPolicies/small/ruleCollectionGroups/main", ruleGroup, [][3]string{{`"targetFqdns":["*.example.com"]`, `"webCategories":["News"]`, "the tier Basic does not have"}})
	h.refuses(fwRules, ruleGroup, [][3]string{
		{`,"action":{"type":"Deny"}`, ``, "needs the action"},
		{`"rules":[
  {"ruleType":"ApplicationRule"`, `"rules":[{"ruleType":"ApplicationRule","name":"SITE","protocols":[{"protocolType":"Https","port":443}],"sourceAddresses":["*"],"targetFqdns":["a.example.com"]},
  {"ruleType":"ApplicationRule"`, "a unique name"},
		{`"rules":[
  {"ruleType":"ApplicationRule"`, `"rules":[{"ruleType":"NetworkRule","name":"x","ipProtocols":["Any"],"sourceAddresses":["*"],"destinationAddresses":["*"],"destinationPorts":["*"]},
  {"ruleType":"ApplicationRule"`, "must have one type"},
		{`"protocols":[{"protocolType":"Https","port":443}],`, ``, "needs a protocol"},
		{`"destinationPorts":["53","8000-8080"]`, `"destinationPorts":[]`, "needs a destination, destinationPorts"},
		{`"translatedAddress":"10.0.0.4"`, `"translatedAddress":"inside"`, "The translatedAddress"},
		{`"ipProtocols":["TCP"]`, `"ipProtocols":[]`, "needs ipProtocols"},
	})
}

func TestPrivateAccessRefusals(t *testing.T) {
	h := refusalHarness(t)
	const natSubnet = `{"properties":{"addressPrefix":"10.0.4.0/24","privateLinkServiceNetworkPolicies":"Disabled"}}`
	expect(t, h.do("PUT", vnetPath+"/subnets/nat"+netAPI, object(natSubnet)), 201, "")
	expect(t, h.do("PUT", vnetPath+"b/subnets/nat"+netAPI, object(strings.Replace(natSubnet, "10.0.", "10.1.", 1))), 201, "")
	expect(t, h.do("PUT", lbPath+netAPI, object(linkBalancer)), 201, "")
	service := strings.Replace(linkService, "10.0.1.5", "10.0.4.5", 1)
	first := `"ipConfigurations":[{"name":"nat","properties":{`
	h.refuses(plsPath, service, [][3]string{
		{"eastus", "westeurope", "The load balancer of"},
		{first, first + `"primary":true,"subnet":{"id":"VNET/subnets/nat"}}},{"name":"next","properties":{"primary":true,`, "can be the primary"},
		{first, first + `"subnet":{"id":"VNETb/subnets/nat"}}},{"name":"next","properties":{`, "in the same virtual network"},
		{first, `"fqdns":["not a host"],` + first, "is not a host name"},
	})
	expect(t, h.do("PUT", plsPath+netAPI, object(service)), 201, "")
	h.refuses(pePath, linkEndpoint, [][3]string{
		{`"subnet":{"id":"VNET/subnets/app"},`, ``, "needs a subnet"},
		{`"requestMessage":"please"`, `"requestMessage":"` + strings.Repeat("x", 141) + `"`, "at most 140 characters"},
		{`"requestMessage":"please"`, `"groupIds":["x"]`, "has no groupIds"},
		{`"privateLinkServiceId":"NET/privateLinkServices/shop",`, ``, "needs a privateLinkServiceId"},
	})
	h.refuses(plsPath, service[:strings.Index(service, `"ipConfigurations"`)]+`"ipConfigurations":[]}}`, [][3]string{{"eastus", "eastus", "one to eight"}})

	h.subnet(vnetPath, "AzureBastionSubnet", "10.0.5.0/26")
	const developer = `{"location":"eastus","sku":{"name":"Developer"},"properties":{"virtualNetwork":{"id":"VNET"}}}`
	h.refuses(hostPath, developer, [][3]string{
		{`"virtualNetwork":{"id":"VNET"}`, ``, "needs a virtualNetwork"},
		{`"virtualNetwork"`, `"scaleUnits":2,"virtualNetwork"`, "has no scaleUnits"},
	})
	h.refuses(hostPath, bastionHost, [][3]string{{`"ipConfigurations"`, `"virtualNetwork":{"id":"VNET"},"ipConfigurations"`, "Only the SKU Developer has"}})

	expect(t, h.do("PUT", innerPath+v("2024-06-01"), object(`{"location":"global"}`)), 201, "")
	link := innerPath + "/virtualNetworkLinks/one" + v("2024-06-01")
	expect(t, h.do("PUT", link, object(`{"location":"global","properties":{"virtualNetwork":{"id":"VNET"}}}`)), 201, "")
	expect(t, h.do("PUT", link, object(`{"location":"global","properties":{"virtualNetwork":{"id":"VNETb"}}}`)), 400, "PropertyChangeNotAllowed")
}

func TestVPNRefusals(t *testing.T) {
	h := refusalHarness(t)
	h.subnet(vnetPath+"b", "GatewaySubnet", "10.1.2.0/24")
	h.address("old", "Basic")
	h.address("older", "Basic")
	basic := strings.NewReplacer("VpnGw2AZ", "Basic", "Addresses/one", "Addresses/old", `,"enableBgp":true`, ``).Replace(vpnGateway)
	h.refuses(vgwPath, basic, [][3]string{
		{`"gatewayType":"Vpn"`, `"gatewayType":"Vpn","enableBgp":true`, "BGP needs"},
	})
	h.refuses(vgwPath, vpnGateway, [][3]string{
		{"VpnGw2AZ", "Standard", "must be Basic, VpnGw1"},
		{`{"name":"VpnGw2AZ"}`, `{"name":"VpnGw2AZ","tier":"VpnGw1AZ"}`, "must be the same as"},
		{`"enableBgp":true`, `"vpnType":"PolicyBased"`, "policy-based gateway needs the SKU Basic"},
		{`,"publicIPAddress":{"id":"NET/publicIPAddresses/one"}`, ``, "needs a publicIPAddress"},
		{`"properties":{"subnet"`, `"properties":{"privateIPAllocationMethod":"Static","subnet"`, "must be Dynamic"},
	})
	expect(t, h.do("PUT", vgwPath+netAPI, object(vpnGateway)), 201, "")
	h.refuses(netPath+"virtualNetworkGateways/more", vpnGateway, [][3]string{{"Addresses/one", "Addresses/two", "already has the VPN gateway"}})
	expect(t, h.do("PUT", netPath+"virtualNetworkGateways/far"+netAPI, object(strings.NewReplacer(`"Vpn"`, `"Vpn","vpnType":"PolicyBased"`, "VNET", vnetPath+"b").Replace(basic))), 201, "")

	const space = `["192.168.0.0/24"]`
	h.refuses(sitePath, localSite, [][3]string{
		{space, `["192.168.0.0/24"` + strings.Repeat(`,"192.168.1.0/24"`, maxElements) + `]`, "at most 50 address prefixes"},
		{space, `["192.168.0.0/24","192.168.0.0/25"]`, "overlap"},
	})
	expect(t, h.do("PUT", sitePath+netAPI, edited(t, localSite, `65010`, `65010,"peerWeight":0`)), 201, "")
	expect(t, h.do("PUT", netPath+"localNetworkGateways/quiet"+netAPI, object(`{"location":"eastus","properties":{"fqdn":"office.example.com","localNetworkAddressSpace":{"addressPrefixes":["192.168.9.0/24"]}}}`)), 201, "")
	const policy = `{"saLifeTimeSeconds":3600,"saDataSizeKilobytes":102400000,"ipsecEncryption":"AES256","ipsecIntegrity":"SHA256","ikeEncryption":"AES256","ikeIntegrity":"SHA384","dhGroup":"DHGroup24","pfsGroup":"None"}`
	h.refuses(linkPath, siteConnection, [][3]string{
		{`Gateways/office"}`, `Gateways/quiet"},"enableBgp":true`, "needs BGP at both ends"},
		{`Gateways/office"}`, `Gateways/office"},"ipsecPolicies":[` + policy + "," + policy + `]`, "at most one of the ipsecPolicies"},
	})
	h.refuses(linkPath, `{"location":"eastus","properties":{"connectionType":"Vnet2Vnet","virtualNetworkGateway1":{"id":"NET/virtualNetworkGateways/gw"},"virtualNetworkGateway2":{"id":"NET/virtualNetworkGateways/far"}}}`,
		[][3]string{{"eastus", "eastus", "needs route-based gateways"}})
	for i := range 30 {
		expect(t, h.do("PUT", netPath+"connections/office"+strconv.Itoa(i)+netAPI, object(siteConnection)), 201, "")
	}
	h.refuses(linkPath, siteConnection, [][3]string{{"eastus", "eastus", "at most 30 connections"}})
	expect(t, h.do("PUT", netPath+"connections/office7"+netAPI, object(siteConnection)), 200, "")
}
