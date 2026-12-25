package arm

import (
	"strings"
	"testing"
)

const (
	hostPath = netPath + "bastionHosts/host"
	vgwPath  = netPath + "virtualNetworkGateways/gw"
	sitePath = netPath + "localNetworkGateways/office"
	linkPath = netPath + "connections/office"
)

const bastionHost = `{"location":"eastus","sku":{"name":"Basic"},"properties":{
 "ipConfigurations":[{"name":"main","properties":{"subnet":{"id":"VNET/subnets/AzureBastionSubnet"},"publicIPAddress":{"id":"NET/publicIPAddresses/one"}}}]}}`

const vpnGateway = `{"location":"eastus","properties":{"gatewayType":"Vpn","sku":{"name":"VpnGw2AZ"},"enableBgp":true,
 "ipConfigurations":[{"name":"main","properties":{"subnet":{"id":"VNET/subnets/GatewaySubnet"},"publicIPAddress":{"id":"NET/publicIPAddresses/one"}}}]}}`

const localSite = `{"location":"westeurope","properties":{"gatewayIpAddress":"192.0.2.1","localNetworkAddressSpace":{"addressPrefixes":["192.168.0.0/24"]},
 "bgpSettings":{"asn":65010,"bgpPeeringAddress":"192.168.0.1"}}}`

const siteConnection = `{"location":"eastus","properties":{"connectionType":"IPsec","virtualNetworkGateway1":{"id":"NET/virtualNetworkGateways/gw","properties":{}},
 "localNetworkGateway2":{"id":"NET/localNetworkGateways/office"}}}`

func TestBastionHosts(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	h.group("rg2")
	h.vnet(vnetPath, "10.0.0.0/16")
	h.subnet(vnetPath, "AzureBastionSubnet", "10.0.0.0/27")
	h.subnet(vnetPath, "app", "10.0.1.0/24")
	h.address("one", "Standard")
	h.address("old", "Basic")
	at := hostPath + netAPI
	with := func(sku, members string) map[string]any {
		return edited(t, strings.Replace(bastionHost, `"Basic"`, `"`+sku+`"`, 1), `"properties":{
`, `"properties":{`+members)
	}
	developer := `{"location":"eastus","sku":{"name":"Developer"},"properties":{"virtualNetwork":{"id":"VNET"},"networkAcls":{"ipRules":[{"addressPrefix":"192.0.2.0/24"}]}}}`
	private := `{"location":"eastus","sku":{"name":"Premium"},"properties":{"enablePrivateOnlyBastion":true,"ipConfigurations":[{"name":"main","properties":{"subnet":{"id":"VNET/subnets/AzureBastionSubnet"}}}]}}`
	runCases(t, h, []hookCase{
		{"small subnet", "", at, object(bastionHost), 400, "InvalidRequestFormat"},
		{"larger subnet", "", vnetPath + "/subnets/AzureBastionSubnet" + netAPI, object(`{"properties":{"addressPrefix":"10.0.0.0/26"}}`), 200, ""},
		{"other subnet", "", at, edited(t, bastionHost, "AzureBastionSubnet", "app"), 400, "InvalidRequestFormat"},
		{"other group", "", strings.Replace(at, "/rg1/", "/rg2/", 1), object(bastionHost), 400, "InvalidRequestFormat"},
		{"basic address", "", at, edited(t, bastionHost, "publicIPAddresses/one", "publicIPAddresses/old"), 400, "InvalidRequestFormat"},
		{"no address", "", at, edited(t, private, `"enablePrivateOnlyBastion":true,`, ``), 400, "InvalidRequestFormat"},
		{"private-only tier", "", at, edited(t, private, `Premium`, `Standard`), 400, "InvalidRequestFormat"},
		{"scale", "", at, with("Basic", `"scaleUnits":3,`), 400, "InvalidRequestFormat"},
		{"feature", "", at, with("Basic", `"enableTunneling":true,`), 400, "InvalidRequestFormat"},
		{"shareable links", "", at, with("Standard", `"enableShareableLink":true,`), 400, "InvalidRequestContent"},
		{"name", "", at, with("Standard", `"dnsName":"a.example.com",`), 400, "InvalidRequestContent"},
		{"developer in a subnet", "", at, with("Developer", ``), 400, "InvalidRequestFormat"},
		{"developer rule", "", at, edited(t, developer, "192.0.2.0/24", "home"), 400, "InvalidRequestFormat"},
		{"developer", "", at, object(developer), 201, ""},
		{"second host", "", netPath + "bastionHosts/other" + netAPI, object(bastionHost), 400, "InvalidRequestFormat"},
		{"network in use", "DELETE", vnetPath + netAPI, nil, 409, "InUseVirtualNetworkCannotBeDeleted"},
		{"upgrade", "", at, with("Standard", `"scaleUnits":3,"enableTunneling":true,`), 200, ""},
		{"downgrade", "", at, object(bastionHost), 400, "InvalidRequestFormat"},
		{"private-only later", "", at, object(private), 400, "InvalidRequestFormat"},
		{"tags", "PATCH", at, object(`{"tags":{"team":"a"}}`), 200, ""},
		{"link", "POST", hostPath + "/createShareableLinks" + netAPI, object(`{}`), 501, "NotImplemented"},
	})
	host := expect(t, h.do("GET", at, nil), 200, "").body
	address := expect(t, h.do("GET", netPath+"publicIPAddresses/one"+netAPI, nil), 200, "").body
	if get(host, "properties.scaleUnits") != float64(3) || get(host, "properties.dnsName") != nil || ids(address, "properties.ipConfiguration.id") != "main" {
		t.Fatalf("the host is %v, its address %v", host, address)
	}
	expect(t, h.do("DELETE", at, nil), 200, "")
	expect(t, h.do("PUT", at, object(private)), 201, "")
	// An update without the SKU keeps it.
	if kept := expect(t, h.do("PUT", at, edited(t, private, `"sku":{"name":"Premium"},`, ``)), 200, "").body; get(kept, "sku.name") != "Premium" {
		t.Fatalf("the SKU became %v", get(kept, "sku.name"))
	}
}

func TestVPNGateways(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	h.vnet(vnetPath, "10.0.0.0/16")
	h.subnet(vnetPath, "GatewaySubnet", "10.0.0.0/28")
	h.subnet(vnetPath, "app", "10.0.1.0/24")
	for name, sku := range map[string]string{"one": "Standard", "two": "Standard", "old": "Basic"} {
		h.address(name, sku)
	}
	at := vgwPath + netAPI
	expect(t, h.do("PUT", netPath+"networkSecurityGroups/nsg"+netAPI, object(`{"location":"eastus"}`)), 201, "")
	policy := strings.NewReplacer("VpnGw2AZ", "Basic", `"enableBgp":true`, `"vpnType":"PolicyBased"`, "Addresses/one", "Addresses/old").Replace(vpnGateway)
	second := `{"name":"second","properties":{"subnet":{"id":"VNET/subnets/GatewaySubnet"},"publicIPAddress":{"id":"NET/publicIPAddresses/two"}}}]`
	runCases(t, h, []hookCase{
		{"small subnet", "", at, object(vpnGateway), 400, "InvalidRequestFormat"},
		{"policy-based", "", at, object(policy), 201, ""},
		{"to another SKU", "", at, edited(t, strings.Replace(policy, `"vpnType":"PolicyBased"`, `"vpnType":"RouteBased"`, 1), `"Basic"`, `"VpnGw1"`), 400, "PropertyChangeNotAllowed"},
		{"policy-based with a larger SKU", "", netPath + "virtualNetworkGateways/other" + netAPI, edited(t, strings.Replace(policy, "Addresses/old", "Addresses/one", 1), `"Basic"`, `"VpnGw1"`), 400, "InvalidRequestFormat"},
		{"remove", "DELETE", at, nil, 200, ""},
		{"subnet", "", vnetPath + "/subnets/GatewaySubnet" + netAPI, object(`{"properties":{"addressPrefix":"10.0.0.0/27"}}`), 200, ""},
		{"security group", "", vnetPath + "/subnets/GatewaySubnet" + netAPI, object(`{"properties":{"addressPrefix":"10.0.0.0/27","networkSecurityGroup":{"id":"NET/networkSecurityGroups/nsg"}}}`), 400, "InvalidRequestFormat"},
		{"ExpressRoute", "", at, edited(t, vpnGateway, `"Vpn"`, `"ExpressRoute"`), 400, "InvalidRequestContent"},
		{"other subnet", "", at, edited(t, vpnGateway, "GatewaySubnet", "app"), 400, "InvalidRequestFormat"},
		{"generation", "", at, edited(t, vpnGateway, `"enableBgp":true`, `"vpnGatewayGeneration":"Generation2","sku":{"name":"VpnGw1"}`), 400, "InvalidRequestFormat"},
		{"reserved number", "", at, edited(t, vpnGateway, `"enableBgp":true`, `"bgpSettings":{"asn":65520}`), 400, "InvalidRequestFormat"},
		{"peering address", "", at, edited(t, vpnGateway, `"enableBgp":true`, `"bgpSettings":{"bgpPeeringAddress":"10.0.0.4"}`), 400, "InvalidRequestContent"},
		{"clients", "", at, edited(t, vpnGateway, `"enableBgp":true`, `"vpnClientConfiguration":{"radiusServerSecret":"x"}`), 400, "InvalidRequestContent"},
		{"active-active with one address", "", at, edited(t, vpnGateway, `"enableBgp":true`, `"activeActive":true`), 400, "InvalidRequestFormat"},
		{"active-active", "", at, edited(t, strings.Replace(vpnGateway, `"enableBgp":true`, `"activeActive":true`, 1), `"publicIPAddress":{"id":"NET/publicIPAddresses/one"}}}]`, `"publicIPAddress":{"id":"NET/publicIPAddresses/one"}}},`+second), 201, ""},
		{"second gateway", "", netPath + "virtualNetworkGateways/other" + netAPI, edited(t, vpnGateway, "publicIPAddresses/one", "publicIPAddresses/old"), 400, "InvalidRequestFormat"},
		{"one address", "", at, object(vpnGateway), 200, ""},
		{"without zones", "", at, edited(t, vpnGateway, "VpnGw2AZ", "VpnGw2"), 400, "PropertyChangeNotAllowed"},
		{"other generation", "", at, edited(t, vpnGateway, "VpnGw2AZ", "VpnGw4AZ"), 400, "PropertyChangeNotAllowed"},
		{"larger", "", at, edited(t, vpnGateway, "VpnGw2AZ", "VpnGw3AZ"), 200, ""},
		{"reset", "POST", vgwPath + "/reset" + netAPI, nil, 501, "NotImplemented"},
		{"site without an address", "", sitePath + netAPI, edited(t, localSite, `"gatewayIpAddress":"192.0.2.1",`, ``), 400, "InvalidRequestFormat"},
		{"site with a bad address", "", sitePath + netAPI, edited(t, localSite, `"192.0.2.1"`, `"192.0.2.300"`), 400, "InvalidRequestFormat"},
		{"site with a bad prefix", "", sitePath + netAPI, edited(t, localSite, `"192.168.0.0/24"`, `"192.168.0.1/24"`), 400, "InvalidAddressPrefixFormat"},
		{"site with a reserved number", "", sitePath + netAPI, edited(t, localSite, `65010`, `65515`), 400, "InvalidRequestFormat"},
	})
	gateway := expect(t, h.do("GET", at, nil), 200, "").body
	if get(gateway, "properties.vpnGatewayGeneration") != "Generation1" || get(gateway, "properties.bgpSettings.asn") != float64(defaultASN) || get(gateway, "properties.bgpSettings.bgpPeeringAddress") != nil {
		t.Fatalf("the gateway is %v", gateway)
	}
}

func TestVPNConnections(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	const farPath = netPath + "virtualNetworks/far"
	for path, prefix := range map[string]string{vnetPath: "10.0.0.0/16", farPath: "10.9.0.0/16"} {
		h.vnet(path, prefix)
		h.subnet(path, "GatewaySubnet", strings.Replace(prefix, "/16", "/27", 1))
	}
	h.address("one", "Standard")
	h.address("two", "Standard")
	h.address("old", "Basic")
	expect(t, h.do("PUT", vgwPath+netAPI, object(vpnGateway)), 201, "")
	far := strings.NewReplacer("VNET", farPath, "Addresses/one", "Addresses/two", `"enableBgp":true`, `"enableBgp":true,"bgpSettings":{"asn":65020}`).Replace(vpnGateway)
	expect(t, h.do("PUT", netPath+"virtualNetworkGateways/far"+netAPI, object(far)), 201, "")
	expect(t, h.do("PUT", sitePath+netAPI, object(localSite)), 201, "")
	expect(t, h.do("PUT", netPath+"localNetworkGateways/near"+netAPI, edited(t, localSite, "192.168.0.0/24", "10.0.0.0/8")), 201, "")
	at := linkPath + netAPI
	with := func(members string) map[string]any {
		return edited(t, siteConnection, `"properties":{"connectionType"`, `"properties":{`+members+`,"connectionType"`)
	}
	const policy = `"ipsecPolicies":[{"saLifeTimeSeconds":3600,"saDataSizeKilobytes":102400000,"ipsecEncryption":"GCMAES256","ipsecIntegrity":"GCMAES256","ikeEncryption":"AES256","ikeIntegrity":"SHA384","dhGroup":"DHGroup24","pfsGroup":"None"}]`
	peer := `{"location":"eastus","properties":{"connectionType":"Vnet2Vnet","enableBgp":true,"virtualNetworkGateway1":{"id":"NET/virtualNetworkGateways/gw"},"virtualNetworkGateway2":{"id":"NET/virtualNetworkGateways/far"}}}`
	runCases(t, h, []hookCase{
		{"key", "", at, with(`"sharedKey":"do-not-store"`), 400, "InvalidRequestContent"},
		{"type", "", at, edited(t, siteConnection, "IPsec", "ExpressRoute"), 400, "InvalidRequestContent"},
		{"certificate", "", at, with(`"authenticationType":"Certificate"`), 400, "InvalidRequestContent"},
		{"no peer", "", at, edited(t, siteConnection, "IPsec", "Vnet2Vnet"), 400, "InvalidRequestFormat"},
		{"gateway with settings", "", at, edited(t, siteConnection, `"properties":{}`, `"properties":{"gatewayType":"Vpn"}`), 400, "InvalidRequestContent"},
		{"common addresses", "", at, edited(t, siteConnection, "Gateways/office", "Gateways/near"), 400, "InvalidRequestFormat"},
		{"other location", "", at, edited(t, siteConnection, "eastus", "westeurope"), 400, "InvalidRequestFormat"},
		{"timeout", "", at, with(`"dpdTimeoutSeconds":5`), 400, "InvalidRequestContent"},
		{"lifetime", "", at, with(strings.Replace(policy, "3600", "200", 1)), 400, "InvalidRequestFormat"},
		{"algorithms", "", at, with(strings.Replace(policy, `"ipsecIntegrity":"GCMAES256"`, `"ipsecIntegrity":"SHA256"`, 1)), 400, "InvalidRequestFormat"},
		{"selector", "", at, with(`"trafficSelectorPolicies":[{"localAddressRanges":["here"],"remoteAddressRanges":[]}]`), 400, "InvalidRequestFormat"},
		{"mode", "", at, with(`"connectionProtocol":"IKEv1","connectionMode":"ResponderOnly"`), 400, "InvalidRequestFormat"},
		{"connection", "", at, with(`"enableBgp":true,` + policy), 201, ""},
		{"other protocol", "", at, with(`"connectionProtocol":"IKEv1"`), 400, "PropertyChangeNotAllowed"},
		{"between networks", "", netPath + "connections/far" + netAPI, object(peer), 201, ""},
		{"to itself", "", netPath + "connections/loop" + netAPI, edited(t, peer, "Gateways/far", "Gateways/gw"), 400, "InvalidRequestFormat"},
		{"gateway in use", "DELETE", vgwPath + netAPI, nil, 409, vpnGatewayInUse},
		{"site in use", "DELETE", sitePath + netAPI, nil, 409, localGatewayInUse},
		{"read a key", "GET", linkPath + "/sharedkey" + netAPI, nil, 501, "NotImplemented"},
		{"write a key", "", linkPath + "/sharedkey" + netAPI, object(`{"properties":{"value":"x"}}`), 501, "NotImplemented"},
		{"connections of no gateway", "GET", netPath + "virtualNetworkGateways/none/connections" + netAPI, nil, 404, "ResourceNotFound"},
	})
	body := expect(t, h.do("GET", at, nil), 200, "").body
	if get(body, "properties.connectionStatus") != "NotConnected" || get(body, "properties.connectionProtocol") != "IKEv2" || get(body, "properties.sharedKey") != nil {
		t.Fatalf("the connection is %v", body)
	}
	for gateway, want := range map[string]string{"gw": "office far", "far": ""} {
		if got := ids(expect(t, h.do("GET", netPath+"virtualNetworkGateways/"+gateway+"/connections"+netAPI, nil), 200, "").body, "value[].id"); got != want {
			t.Fatalf("the gateway %s has the connections %q", gateway, got)
		}
	}
	// A policy-based gateway has one connection, with the older protocol.
	for _, path := range []string{linkPath, netPath + "connections/far", vgwPath} {
		expect(t, h.do("DELETE", path+netAPI, nil), 200, "")
	}
	expect(t, h.do("PUT", vgwPath+netAPI, object(strings.NewReplacer("VpnGw2AZ", "Basic", `"enableBgp":true`, `"vpnType":"PolicyBased"`, "Addresses/one", "Addresses/old").Replace(vpnGateway))), 201, "")
	runCases(t, h, []hookCase{
		{"newer protocol", "", at, with(`"connectionProtocol":"IKEv2"`), 400, "InvalidRequestFormat"},
		{"policy", "", at, with(policy), 400, "InvalidRequestFormat"},
		{"first", "", at, object(siteConnection), 201, ""},
		{"second", "", netPath + "connections/more" + netAPI, object(siteConnection), 400, "InvalidRequestFormat"},
	})
}
