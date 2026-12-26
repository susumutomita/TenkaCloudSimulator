package arm

import (
	"strings"
	"testing"
)

const (
	fwPath   = netPath + "azureFirewalls/fw"
	basePath = netPath + "firewallPolicies/base"
	fwRules  = basePath + "/ruleCollectionGroups/main"
	planPath = netPath + "ddosProtectionPlans/plan"
)

const ruleGroup = `{"properties":{"priority":200,"ruleCollections":[
 {"ruleCollectionType":"FirewallPolicyFilterRuleCollection","name":"net","priority":100,"action":{"type":"Allow"},"rules":[
  {"ruleType":"NetworkRule","name":"dns","ipProtocols":["UDP"],"sourceIpGroups":["NET/ipGroups/office"],"destinationAddresses":["10.0.0.0/8"],"destinationPorts":["53","8000-8080"]}]},
 {"ruleCollectionType":"FirewallPolicyFilterRuleCollection","name":"web","priority":200,"action":{"type":"Deny"},"rules":[
  {"ruleType":"ApplicationRule","name":"site","protocols":[{"protocolType":"Https","port":443}],"sourceAddresses":["*"],"targetFqdns":["*.example.com"]}]},
 {"ruleCollectionType":"FirewallPolicyNatRuleCollection","name":"in","priority":300,"action":{"type":"DNAT"},"rules":[
  {"ruleType":"NatRule","name":"ssh","ipProtocols":["TCP"],"sourceAddresses":["192.0.2.1-192.0.2.9"],"destinationAddresses":["203.0.113.1"],"destinationPorts":["22"],"translatedAddress":"10.0.0.4","translatedPort":"22"}]}]}}`

const firewallDocument = `{"location":"eastus","properties":{"firewallPolicy":{"id":"NET/firewallPolicies/base"},
 "ipConfigurations":[{"name":"main","properties":{"subnet":{"id":"VNET/subnets/AzureFirewallSubnet"},"publicIPAddress":{"id":"NET/publicIPAddresses/one"}}}]}}`

func TestFirewallPolicies(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	policy := func(rest string) map[string]any { return object(`{"location":"eastus","properties":{` + rest + `}}`) }
	at := fwRules + netAPI
	runCases(t, h, []hookCase{
		{"group address", "", netPath + "ipGroups/office" + netAPI, policy(`"ipAddresses":["10.0.0.0/33"]`), 400, "InvalidRequestFormat"},
		{"group range", "", netPath + "ipGroups/office" + netAPI, policy(`"ipAddresses":["10.0.0.9-10.0.0.1"]`), 400, "InvalidRequestFormat"},
		{"group", "", netPath + "ipGroups/office" + netAPI, policy(`"ipAddresses":["10.1.0.0/24","10.2.0.1","10.3.0.1-10.3.0.9"]`), 201, ""},
		{"policy", "", basePath + netAPI, policy(``), 201, ""},
		{"child", "", netPath + "firewallPolicies/child" + netAPI, policy(`"basePolicy":{"id":"NET/firewallPolicies/base"},"dnsSettings":{"servers":["10.0.0.4"]},"snat":{"privateRanges":["IANAPrivateRanges","10.0.0.0/8"]}`), 201, ""},
		{"loop", "", basePath + netAPI, policy(`"basePolicy":{"id":"NET/firewallPolicies/child"}`), 400, "InvalidRequestFormat"},
		{"loop through another spelling", "", basePath + netAPI, policy(`"basePolicy":{"id":"NET/firewallPolicies/chİld"}`), 400, "InvalidResourceReference"},
		{"inspection", "", basePath + netAPI, policy(`"intrusionDetection":{"mode":"Alert"}`), 400, "InvalidRequestContent"},
		{"basic", "", netPath + "firewallPolicies/small" + netAPI, policy(`"sku":{"tier":"Basic"},"threatIntelMode":"Deny"`), 400, "InvalidRequestFormat"},
		{"rules", "", at, object(ruleGroup), 201, ""},
		{"same priority in the policy", "", basePath + "/ruleCollectionGroups/other" + netAPI, object(`{"properties":{"priority":200}}`), 400, "InvalidRequestFormat"},
		{"no priority", "", basePath + "/ruleCollectionGroups/other" + netAPI, object(`{"properties":{}}`), 400, "InvalidRequestFormat"},
		{"group in use", "DELETE", netPath + "ipGroups/office" + netAPI, nil, 409, "InUseIpGroupCannotBeDeleted"},
		{"base in use", "DELETE", basePath + netAPI, nil, 409, "InUseFirewallPolicyCannotBeDeleted"},
		{"drafts", "GET", basePath + "/firewallPolicyDrafts/default" + netAPI, nil, 501, "NotImplemented"},
	})
	for _, c := range [][3]string{
		{`"name":"web"`, `"name":"NET"`, "InvalidRequestFormat"},
		{`"name":"web","priority":200`, `"name":"web","priority":100`, "InvalidRequestFormat"},
		{`"type":"DNAT"`, `"type":"Allow"`, "InvalidRequestContent"},
		{`"type":"Deny"`, `"type":"DNAT"`, "InvalidRequestContent"},
		{`"ruleType":"NetworkRule"`, `"ruleType":"Other"`, "InvalidRequestContent"},
		{`"rules":[
  {"ruleType":"ApplicationRule"`, `"rules":[{"ruleType":"NetworkRule","name":"x","ipProtocols":["Any"],"sourceAddresses":["*"],"destinationAddresses":["*"],"destinationPorts":["*"]},
  {"ruleType":"ApplicationRule"`, "InvalidRequestFormat"},
		{`"sourceIpGroups":["NET/ipGroups/office"],`, ``, "InvalidRequestFormat"},
		{`NET/ipGroups/office`, `NET/ipGroups/none`, "InvalidResourceReference"},
		{`"sourceAddresses":["*"]`, `"sourceAddresses":["home"]`, "InvalidRequestFormat"},
		{`"8000-8080"`, `"8080-8000"`, "InvalidRequestFormat"},
		{`"53"`, `"0"`, "InvalidRequestFormat"},
		{`"targetFqdns":["*.example.com"]`, `"targetUrls":["www.example.com/a"]`, "InvalidRequestFormat"},
		{`"targetFqdns":["*.example.com"]`, `"targetFqdns":["*.example.com"],"terminateTLS":true`, "InvalidRequestContent"},
		{`"targetFqdns":["*.example.com"]`, `"targetFqdns":["*.example.com"],"fqdnTags":["WindowsUpdate"]`, "InvalidRequestFormat"},
		{`"translatedAddress":"10.0.0.4"`, `"translatedAddress":"10.0.0.4","translatedFqdn":"a.example.com"`, "InvalidRequestFormat"},
		{`"translatedPort":"22"`, `"translatedPort":"22-23"`, "InvalidRequestFormat"},
		{`"ipProtocols":["TCP"]`, `"ipProtocols":["ICMP"]`, "InvalidRequestFormat"},
	} {
		expect(t, h.do("PUT", at, edited(t, ruleGroup, c[0], c[1])), 400, c[2])
	}
	office := expect(t, h.do("GET", netPath+"ipGroups/office"+netAPI, nil), 200, "").body
	base := expect(t, h.do("GET", basePath+netAPI, nil), 200, "").body
	if got := []string{ids(office, "properties.firewallPolicies[].id"), ids(base, "properties.childPolicies[].id"), ids(base, "properties.ruleCollectionGroups[].id")}; strings.Join(got, "|") != "base|child|main" {
		t.Fatalf("the derived members are %q", got)
	}
}

func TestFirewalls(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	h.group("rg2")
	h.vnet(vnetPath, "10.0.0.0/16")
	h.subnet(vnetPath, "AzureFirewallSubnet", "10.0.0.0/26")
	h.subnet(vnetPath, "AzureFirewallManagementSubnet", "10.0.1.0/27")
	h.subnet(vnetPath, "app", "10.0.2.0/24")
	h.address("one", "Standard")
	h.address("two", "Standard")
	expect(t, h.do("PUT", basePath+netAPI, object(`{"location":"westeurope","properties":{"sku":{"tier":"Premium"}}}`)), 201, "")
	at := fwPath + netAPI
	managed := `"managementIpConfiguration":{"name":"manage","properties":{"subnet":{"id":"VNET/subnets/AzureFirewallManagementSubnet"},"publicIPAddress":{"id":"NET/publicIPAddresses/two"}}},"ipConfigurations"`
	runCases(t, h, []hookCase{
		{"premium policy", "", at, object(firewallDocument), 400, "InvalidRequestFormat"},
		{"standard policy", "", basePath + netAPI, object(`{"location":"westeurope","properties":{"sku":{"tier":"Standard"}}}`), 200, ""},
		{"hub", "", at, edited(t, firewallDocument, `"properties":{"firewallPolicy"`, `"properties":{"sku":{"name":"AZFW_Hub"},"firewallPolicy"`), 400, "InvalidRequestContent"},
		{"classic rules", "", at, edited(t, firewallDocument, `"properties":{"firewallPolicy"`, `"properties":{"networkRuleCollections":[],"firewallPolicy"`), 400, "InvalidRequestContent"},
		{"other subnet", "", at, edited(t, firewallDocument, `VNET/subnets/AzureFirewallSubnet`, `VNET/subnets/app`), 400, "InvalidRequestFormat"},
		{"no address", "", at, edited(t, firewallDocument, `,"publicIPAddress":{"id":"NET/publicIPAddresses/one"}`, ``), 400, "InvalidRequestFormat"},
		{"other group", "", strings.Replace(at, "/rg1/", "/rg2/", 1), object(firewallDocument), 400, "InvalidRequestFormat"},
		{"basic without management", "", at, edited(t, firewallDocument, `"properties":{"firewallPolicy":{"id":"NET/firewallPolicies/base"}`, `"properties":{"sku":{"tier":"Basic"}`), 400, "InvalidRequestFormat"},
		{"small management subnet", "", at, edited(t, firewallDocument, `"ipConfigurations"`, managed), 400, "InvalidRequestFormat"},
		{"larger subnet", "", vnetPath + "/subnets/AzureFirewallManagementSubnet" + netAPI, object(`{"properties":{"addressPrefix":"10.0.1.0/26"}}`), 200, ""},
		{"same address", "", at, edited(t, firewallDocument, `"ipConfigurations"`, strings.Replace(managed, "Addresses/two", "Addresses/one", 1)), 400, "PublicIPAddressInUse"},
		{"firewall", "", at, edited(t, firewallDocument, `"ipConfigurations"`, managed), 201, ""},
		{"second firewall", "", netPath + "azureFirewalls/other" + netAPI, edited(t, firewallDocument, "publicIPAddresses/one", "publicIPAddresses/three"), 400, "SubnetCannotBeShared"},
		{"policy in use", "DELETE", basePath + netAPI, nil, 409, "InUseFirewallPolicyCannotBeDeleted"},
		{"policy tier", "", basePath + netAPI, object(`{"location":"westeurope","properties":{"sku":{"tier":"Premium"}}}`), 400, "InvalidRequestFormat"},
		{"balancer in the subnet", "", lbPath + netAPI, object(`{"location":"eastus","properties":{"frontendIPConfigurations":[{"name":"front","properties":{"subnet":{"id":"VNET/subnets/AzureFirewallSubnet"}}}]}}`), 400, "SubnetCannotBeShared"},
		{"capture", "POST", fwPath + "/packetCapture" + netAPI, object(`{}`), 501, "NotImplemented"},
	})
	for path, want := range map[string]string{"publicIPAddresses/one": "main", "publicIPAddresses/two": "manage"} {
		if got := ids(expect(t, h.do("GET", netPath+path+netAPI, nil), 200, "").body, "properties.ipConfiguration.id"); got != want {
			t.Fatalf("%s names %q", path, got)
		}
	}
	expect(t, h.do("DELETE", at, nil), 200, "")
	expect(t, h.do("DELETE", basePath+netAPI, nil), 200, "")
}

func TestDDoSProtectionPlans(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	network := func(rest string) map[string]any {
		return object(`{"location":"eastus","properties":{"addressSpace":{"addressPrefixes":["10.0.0.0/16"]},` + rest + `}}`)
	}
	address := func(sku, mode string) map[string]any {
		return object(`{"location":"eastus","sku":{"name":"` + sku + `"},"properties":{"ddosSettings":{"protectionMode":"` + mode + `","ddosProtectionPlan":{"id":"NET/ddosProtectionPlans/plan"}}}}`)
	}
	runCases(t, h, []hookCase{
		{"plan", "", planPath + netAPI, object(`{"location":"westeurope"}`), 201, ""},
		{"no plan", "", vnetPath + netAPI, network(`"enableDdosProtection":true`), 400, "InvalidRequestFormat"},
		{"unknown plan", "", vnetPath + netAPI, network(`"ddosProtectionPlan":{"id":"NET/ddosProtectionPlans/none"}`), 400, "InvalidResourceReference"},
		{"network", "", vnetPath + netAPI, network(`"enableDdosProtection":true,"ddosProtectionPlan":{"id":"NET/ddosProtectionPlans/plan"}`), 201, ""},
		{"basic address", "", netPath + "publicIPAddresses/one" + netAPI, address("Basic", "Enabled"), 400, "InvalidRequestFormat"},
		{"inherited", "", netPath + "publicIPAddresses/one" + netAPI, address("Standard", "VirtualNetworkInherited"), 400, "InvalidRequestFormat"},
		{"address", "", netPath + "publicIPAddresses/one" + netAPI, address("Standard", "Enabled"), 201, ""},
		{"in use", "DELETE", planPath + netAPI, nil, 409, "InUseDdosProtectionPlanCannotBeDeleted"},
	})
	plan := expect(t, h.do("GET", planPath+netAPI, nil), 200, "").body
	if ids(plan, "properties.virtualNetworks[].id") != lastSegment(vnetPath) || ids(plan, "properties.publicIPAddresses[].id") != "one" {
		t.Fatalf("the plan names %v", plan)
	}
}

func TestFirewallsReportStorageFaults(t *testing.T) {
	armFaultSweep(t, []armStep{
		{"PUT", "/subscriptions/" + sub + "/resourcegroups/rg1" + v("2025-04-01"), map[string]any{"location": "eastus"}},
		{"PUT", vnetPath + netAPI, object(`{"location":"eastus","properties":{"addressSpace":{"addressPrefixes":["10.0.0.0/16"]}}}`)},
		{"PUT", vnetPath + "/subnets/AzureFirewallSubnet" + netAPI, object(`{"properties":{"addressPrefix":"10.0.0.0/26"}}`)},
		{"PUT", netPath + "publicIPAddresses/one" + netAPI, object(`{"location":"eastus"}`)},
		{"PUT", netPath + "ipGroups/office" + netAPI, object(`{"location":"eastus"}`)},
		{"PUT", basePath + netAPI, object(`{"location":"eastus"}`)},
		{"PUT", fwRules + netAPI, object(ruleGroup)},
		{"PUT", fwPath + netAPI, object(firewallDocument)},
		{"PUT", vnetPath + "/subnets/AzureFirewallSubnet" + netAPI, object(`{"properties":{"addressPrefix":"10.0.0.0/26","privateEndpointNetworkPolicies":"Disabled"}}`)},
		{"PUT", basePath + netAPI, object(`{"location":"eastus","properties":{"sku":{"tier":"Standard"}}}`)},
		{"GET", basePath + netAPI, nil},
		{"GET", netPath + "ipGroups/office" + netAPI, nil},
	})
}
