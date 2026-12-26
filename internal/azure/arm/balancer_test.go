package arm

import (
	"encoding/json"
	"strings"
	"testing"
)

const (
	netPath = rg + "/providers/Microsoft.Network/"
	lbPath  = netPath + "loadBalancers/lb"
	natPath = netPath + "natGateways/nat"
)

// object reads a JSON body. NET, LB and VNET stand for the IDs of the tests.
func object(text string) map[string]any {
	text = strings.NewReplacer("VNET", vnetPath, "LB/", lbPath+"/", "NET/", netPath).Replace(text)
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		panic(err.Error() + ": " + text)
	}
	return out
}

func (h *harness) address(name, sku string) {
	h.t.Helper()
	expect(h.t, h.do("PUT", netPath+"publicIPAddresses/"+name+netAPI, object(`{"location":"eastus","sku":{"name":"`+sku+`"}}`)), 201, "")
}

func (h *harness) subnet(network, name, prefix string) {
	h.t.Helper()
	expect(h.t, h.do("PUT", network+"/subnets/"+name+netAPI, object(`{"properties":{"addressPrefix":"`+prefix+`"}}`)), 201, "")
}

func ids(document map[string]any, path string) string {
	out := collect(document, splitRef(path))
	for i := range out {
		out[i] = lastSegment(out[i])
	}
	return strings.Join(out, " ")
}

const publicBalancer = `{"location":"eastus","properties":{
 "frontendIPConfigurations":[{"name":"front","properties":{"publicIPAddress":{"id":"NET/publicIPAddresses/one"}}}],
 "backendAddressPools":[{"name":"pool","properties":{"loadBalancerBackendAddresses":[{"name":"a","properties":{"ipAddress":"10.0.0.4","virtualNetwork":{"id":"VNET"}}}]}}],
 "probes":[{"name":"live","properties":{"protocol":"Http","port":80,"requestPath":"/live"}}],
 "loadBalancingRules":[{"name":"web","properties":{"protocol":"Tcp","frontendPort":80,"backendPort":8080,"disableOutboundSnat":true,
  "frontendIPConfiguration":{"id":"LB/frontendIPConfigurations/FRONT"},"backendAddressPool":{"id":"LB/backendAddressPools/pool"},"probe":{"id":"LB/probes/live"}}}],
 "outboundRules":[{"name":"out","properties":{"protocol":"All","allocatedOutboundPorts":1024,
  "frontendIPConfigurations":[{"id":"LB/frontendIPConfigurations/front"}],"backendAddressPool":{"id":"LB/backendAddressPools/pool"}}}]}}`

func TestLoadBalancerElements(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	h.vnet(vnetPath, "10.0.0.0/16")
	h.address("one", "Standard")
	h.address("basic", "Basic")
	created := expect(t, h.do("PUT", lbPath+netAPI, object(publicBalancer)), 201, "").body
	for path, want := range map[string]string{
		"properties.frontendIPConfigurations[].properties.loadBalancingRules[].id": "web",
		"properties.frontendIPConfigurations[].properties.outboundRules[].id":      "out",
		"properties.backendAddressPools[].properties.loadBalancingRules[].id":      "web",
		"properties.probes[].properties.loadBalancingRules[].id":                   "web",
		"properties.loadBalancingRules[].properties.frontendIPConfiguration.id":    "front",
		"properties.loadBalancingRules[].properties.backendAddressPools[].id":      "pool",
	} {
		if got := ids(created, path); got != want {
			t.Fatalf("%s is %q, want %q", path, got, want)
		}
	}
	address := netPath + "publicIPAddresses/one" + netAPI
	if user := ids(expect(t, h.do("GET", address, nil), 200, "").body, "properties.ipConfiguration.id"); user != "front" {
		t.Fatalf("the address names its user: %q", user)
	}
	expect(t, h.do("DELETE", address, nil), 409, "PublicIPAddressCannotBeDeleted")
	expect(t, h.do("DELETE", vnetPath+netAPI, nil), 409, "InUseVirtualNetworkCannotBeDeleted")

	runCases(t, h, []hookCase{
		{"missing balancer", "GET", netPath + "loadBalancers/none/probes/live" + netAPI, nil, 404, "ParentResourceNotFound"},
		{"missing probe", "GET", lbPath + "/probes/none" + netAPI, nil, 404, "ResourceNotFound"},
		{"probe", "GET", lbPath + "/probes/LIVE" + netAPI, nil, 200, ""},
		{"pool in use", "DELETE", lbPath + "/backendAddressPools/pool" + netAPI, nil, 409, "InUseSubResourceCannotBeDeleted"},
		{"missing pool", "DELETE", lbPath + "/backendAddressPools/none" + netAPI, nil, 204, ""},
		{"new pool", "", lbPath + "/backendAddressPools/spare" + netAPI, object(`{}`), 201, ""},
		{"pool again", "", lbPath + "/backendAddressPools/spare" + netAPI, object(`{"properties":{"drainPeriodInSeconds":5}}`), 200, ""},
		{"gateway tunnel", "", lbPath + "/backendAddressPools/spare" + netAPI, object(`{"properties":{"tunnelInterfaces":[]}}`), 400, "InvalidRequestContent"},
		{"taken port", "", lbPath + "/inboundNatRules/ssh" + netAPI, object(`{"properties":{"protocol":"Tcp","frontendPort":80,"backendPort":22,"frontendIPConfiguration":{"id":"LB/frontendIPConfigurations/front"}}}`), 400, "FrontendPortInUse"},
		{"translation", "", lbPath + "/inboundNatRules/ssh" + netAPI, object(`{"properties":{"protocol":"Tcp","frontendPort":2222,"backendPort":22,"frontendIPConfiguration":{"id":"LB/frontendIPConfigurations/front"}}}`), 201, ""},
		{"range over a port", "", lbPath + "/inboundNatRules/many" + netAPI, object(`{"properties":{"protocol":"Tcp","frontendPortRangeStart":2000,"frontendPortRangeEnd":3000,"backendPort":22,"frontendIPConfiguration":{"id":"LB/frontendIPConfigurations/front"},"backendAddressPool":{"id":"LB/backendAddressPools/spare"}}}`), 400, "FrontendPortInUse"},
		{"range", "", lbPath + "/inboundNatRules/many" + netAPI, object(`{"properties":{"protocol":"Tcp","frontendPortRangeStart":3000,"frontendPortRangeEnd":3010,"backendPort":22,"frontendIPConfiguration":{"id":"LB/frontendIPConfigurations/front"},"backendAddressPool":{"id":"LB/backendAddressPools/spare"}}}`), 201, ""},
		{"spare in use", "DELETE", lbPath + "/backendAddressPools/spare" + netAPI, nil, 409, "InUseSubResourceCannotBeDeleted"},
		{"remove range", "DELETE", lbPath + "/inboundNatRules/many" + netAPI, nil, 200, ""},
		{"remove spare", "DELETE", lbPath + "/backendAddressPools/spare" + netAPI, nil, 200, ""},
		{"tags", "PATCH", lbPath + netAPI, object(`{"tags":{"a":"b"}}`), 200, ""},
		{"address in use", "", netPath + "loadBalancers/other" + netAPI, object(`{"location":"eastus","properties":{"frontendIPConfigurations":[{"name":"front","properties":{"publicIPAddress":{"id":"NET/publicIPAddresses/one"}}}]}}`), 400, "PublicIPAddressInUse"},
		{"basic address", "", netPath + "loadBalancers/other" + netAPI, object(`{"location":"eastus","properties":{"frontendIPConfigurations":[{"name":"front","properties":{"publicIPAddress":{"id":"NET/publicIPAddresses/basic"}}}]}}`), 400, "InvalidRequestFormat"},
		{"address document", "", netPath + "loadBalancers/other" + netAPI, object(`{"location":"eastus","properties":{"frontendIPConfigurations":[{"name":"front","properties":{"publicIPAddress":{"id":"NET/publicIPAddresses/basic","location":"eastus"}}}]}}`), 400, "InvalidRequestContent"},
		{"basic SKU", "", netPath + "loadBalancers/other" + netAPI, object(`{"location":"eastus","sku":{"name":"Basic"}}`), 400, "InvalidRequestContent"},
	})
	list := expect(t, h.do("GET", lbPath+"/inboundNatRules"+netAPI, nil), 200, "")
	if got := ids(list.body, "value[].id"); got != "ssh" {
		t.Fatalf("rules %q", got)
	}
	stored := expect(t, h.do("GET", lbPath+netAPI, nil), 200, "").body
	if got := ids(stored, "properties.frontendIPConfigurations[].properties.inboundNatRules[].id"); got != "ssh" || get(stored, "tags.a") != "b" {
		t.Fatalf("after the writes: %q %v", got, stored["tags"])
	}
	expect(t, h.do("DELETE", lbPath+netAPI, nil), 200, "")
	expect(t, h.do("DELETE", address, nil), 200, "")
	expect(t, h.do("DELETE", vnetPath+netAPI, nil), 200, "")
}

func TestLoadBalancerRules(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	h.vnet(vnetPath, "10.0.0.0/16")
	h.vnet(vnetPath+"b", "10.1.0.0/16")
	h.subnet(vnetPath, "app", "10.0.1.0/24")
	h.subnet(vnetPath, "GatewaySubnet", "10.0.2.0/24")
	h.address("one", "Standard")
	// change edits one part of a valid document.
	change := func(old, with string) map[string]any {
		if strings.Count(publicBalancer, old) != 1 {
			t.Fatalf("%q is not once in the document", old)
		}
		return object(strings.Replace(publicBalancer, old, with, 1))
	}
	internal := func(front, rule string) map[string]any {
		return object(`{"location":"eastus","properties":{"frontendIPConfigurations":[{"name":"front","properties":{` + front + `}}],
 "loadBalancingRules":[{"name":"ha","properties":{` + rule + `,"frontendIPConfiguration":{"id":"LB/frontendIPConfigurations/front"}}}]}}`)
	}
	network := func(space ...string) map[string]any {
		return map[string]any{"location": "eastus", "properties": map[string]any{"addressSpace": map[string]any{"addressPrefixes": space}}}
	}
	const app, every = `"subnet":{"id":"VNET/subnets/app"}`, `"protocol":"All","frontendPort":0,"backendPort":0`
	at := lbPath + netAPI
	runCases(t, h, []hookCase{
		{"probe path", "", at, change(`,"requestPath":"/live"`, ``), 400, "InvalidRequestFormat"},
		{"probe port", "", at, change(`"port":80,`, `"port":0,`), 400, "InvalidRequestFormat"},
		{"twice", "", at, change(`"probes":[`, `"probes":[{"name":"LIVE","properties":{"protocol":"Tcp","port":80}},`), 400, "InvalidRequestFormat"},
		{"unknown probe", "", at, change(`LB/probes/live`, `LB/probes/dead`), 400, "InvalidResourceReference"},
		{"other collection", "", at, change(`LB/probes/live`, `LB/backendAddressPools/pool`), 400, "InvalidResourceReference"},
		{"any port", "", at, change(`"protocol":"Tcp","frontendPort":80`, `"protocol":"Tcp","frontendPort":0`), 400, "InvalidRequestFormat"},
		{"all ports in public", "", at, change(`"protocol":"Tcp","frontendPort":80,"backendPort":8080`, every), 400, "InvalidRequestFormat"},
		{"translation of the outbound address", "", at, change(`,"disableOutboundSnat":true`, ``), 400, "LoadBalancingRuleMustDisableSNATSinceSameFrontendIPConfigurationIsReferencedByOutboundRule"},
		{"outbound ports", "", at, change(`1024`, `1025`), 400, "InvalidRequestFormat"},
		{"address outside the network", "", at, change(`10.0.0.4`, `10.9.0.4`), 400, "InvalidRequestFormat"},
		{"no network", "", at, change(`,"virtualNetwork":{"id":"VNET"}`, ``), 400, "InvalidRequestFormat"},
		{"public and internal", "", at, change(`"frontendIPConfigurations":[{"name":"front",`, `"frontendIPConfigurations":[{"name":"inner","properties":{"subnet":{"id":"VNET/subnets/app"}}},{"name":"front",`), 400, "InvalidRequestFormat"},
		{"neither", "", at, internal(``, every), 400, "InvalidRequestFormat"},
		{"reserved address", "", at, internal(app+`,"privateIPAllocationMethod":"Static","privateIPAddress":"10.0.1.3"`, every), 400, "PrivateIPAddressNotInSubnet"},
		{"last address", "", at, internal(app+`,"privateIPAllocationMethod":"Static","privateIPAddress":"10.0.1.255"`, every), 400, "PrivateIPAddressNotInSubnet"},
		{"static without address", "", at, internal(app+`,"privateIPAllocationMethod":"Static"`, every), 400, "InvalidRequestFormat"},
		{"reserved subnet", "", at, internal(`"subnet":{"id":"VNET/subnets/GatewaySubnet"}`, every), 400, "InvalidRequestFormat"},
		{"reserved subnet with a slash", "", at, internal(`"subnet":{"id":"VNET/subnets/GatewaySubnet/"}`, every), 400, "InvalidResourceReference"},
		{"address twice", "", at, internal(app+`,"privateIPAllocationMethod":"Static","privateIPAddress":"10.0.1.4"}},{"name":"second","properties":{`+app+`,"privateIPAllocationMethod":"Static","privateIPAddress":"10.0.1.4"`, every), 400, "PrivateIPAddressIsAllocated"},
		{"high availability ports", "", at, internal(app+`,"privateIPAllocationMethod":"Static","privateIPAddress":"10.0.1.4"`, every), 201, ""},
		{"the same address again", "", at, internal(app+`,"privateIPAllocationMethod":"Static","privateIPAddress":"10.0.1.4"`, every), 200, ""},
		{"address of another", "", netPath + "loadBalancers/other" + netAPI, object(`{"location":"eastus","properties":{"frontendIPConfigurations":[{"name":"front","properties":{"subnet":{"id":"VNET/subnets/APP"},"privateIPAllocationMethod":"Static","privateIPAddress":"10.0.1.4"}}]}}`), 400, "PrivateIPAddressIsAllocated"},
		{"next address", "", netPath + "loadBalancers/other" + netAPI, object(`{"location":"eastus","properties":{"frontendIPConfigurations":[{"name":"front","properties":{"subnet":{"id":"VNET/subnets/APP"},"privateIPAllocationMethod":"Static","privateIPAddress":"10.0.1.5"}}]}}`), 201, ""},
		{"subnet in use", "DELETE", vnetPath + "/subnets/app" + netAPI, nil, 409, "InUseSubnetCannotBeDeleted"},
		{"pool in another network", "", lbPath + "/backendAddressPools/pool" + netAPI, object(`{"properties":{"virtualNetwork":{"id":"VNETb"},"loadBalancerBackendAddresses":[{"name":"a","properties":{"ipAddress":"10.1.0.4"}}]}}`), 400, "InvalidRequestFormat"},
		{"pool", "", lbPath + "/backendAddressPools/pool" + netAPI, object(`{"properties":{"virtualNetwork":{"id":"VNET"},"loadBalancerBackendAddresses":[{"name":"a","properties":{"ipAddress":"10.0.0.4"}}]}}`), 201, ""},
		{"network without the backend", "", vnetPath + netAPI, network("10.0.1.0/24", "10.0.2.0/24", "10.1.0.0/16"), 400, "InvalidRequestFormat"},
		{"network with the backend", "", vnetPath + netAPI, network("10.0.0.0/22"), 200, ""},
	})
	subnet := expect(t, h.do("GET", vnetPath+"/subnets/app"+netAPI, nil), 200, "")
	if got := ids(subnet.body, "properties.ipConfigurations[].id"); got != "front front" {
		t.Fatalf("the subnet names its users: %q", got)
	}
}

func TestNATGateways(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	h.vnet(vnetPath, "10.0.0.0/16")
	h.vnet(vnetPath+"b", "10.1.0.0/16")
	h.address("one", "Standard")
	h.address("basic", "Basic")
	gateway := func(rest string) map[string]any {
		return object(`{"location":"eastus","sku":{"name":"Standard"},"properties":{` + rest + `}}`)
	}
	subnet := func(prefix string) map[string]any {
		return object(`{"properties":{"addressPrefix":"` + prefix + `","natGateway":{"id":"NET/natGateways/nat"}}}`)
	}
	expect(t, h.do("PUT", netPath+"publicIPAddresses/six"+netAPI, object(`{"location":"eastus","sku":{"name":"Standard"},"properties":{"publicIPAddressVersion":"IPv6"}}`)), 201, "")
	runCases(t, h, []hookCase{
		{"second version", "", natPath + netAPI, object(`{"location":"eastus","sku":{"name":"StandardV2"}}`), 400, "InvalidRequestContent"},
		{"timeout", "", natPath + netAPI, gateway(`"idleTimeoutInMinutes":121`), 400, "InvalidRequestContent"},
		{"basic address", "", natPath + netAPI, gateway(`"publicIpAddresses":[{"id":"NET/publicIPAddresses/basic"}]`), 400, "InvalidRequestFormat"},
		{"IPv6 address", "", natPath + netAPI, gateway(`"publicIpAddresses":[{"id":"NET/publicIPAddresses/six"}]`), 400, "InvalidRequestFormat"},
		{"address twice", "", natPath + netAPI, gateway(`"publicIpAddresses":[{"id":"NET/publicIPAddresses/one"},{"id":"NET/publicIPAddresses/ONE"}]`), 400, "PublicIPAddressInUse"},
		{"gateway", "", natPath + netAPI, gateway(`"publicIpAddresses":[{"id":"NET/publicIPAddresses/one"}]`), 201, ""},
		{"same address again", "", natPath + netAPI, gateway(`"publicIpAddresses":[{"id":"NET/publicIPAddresses/one"}]`), 200, ""},
		{"address of a gateway", "", lbPath + netAPI, object(publicBalancer), 400, "PublicIPAddressInUse"},
		{"gateway subnet", "", vnetPath + "/subnets/GatewaySubnet" + netAPI, subnet("10.0.1.0/24"), 400, "InvalidRequestFormat"},
		{"subnet", "", vnetPath + "/subnets/a" + netAPI, subnet("10.0.1.0/24"), 201, ""},
		{"another subnet", "", vnetPath + "/subnets/b" + netAPI, subnet("10.0.2.0/24"), 201, ""},
		{"another network", "", vnetPath + "b/subnets/a" + netAPI, subnet("10.1.1.0/24"), 400, "InvalidRequestFormat"},
		{"gateway in use", "DELETE", natPath + netAPI, nil, 409, "InUseNatGatewayCannotBeDeleted"},
		{"address in use", "DELETE", netPath + "publicIPAddresses/one" + netAPI, nil, 409, "PublicIPAddressCannotBeDeleted"},
	})
	stored := expect(t, h.do("GET", natPath+netAPI, nil), 200, "").body
	address := expect(t, h.do("GET", netPath+"publicIPAddresses/one"+netAPI, nil), 200, "").body
	if ids(stored, "properties.subnets[].id") != "a b" || ids(address, "properties.natGateway.id") != "nat" || get(address, "properties.ipConfiguration") != nil {
		t.Fatalf("gateway %v address %v", stored, address)
	}
}

func TestLoadBalancerReportsStorageFaults(t *testing.T) {
	armFaultSweep(t, []armStep{
		{"PUT", "/subscriptions/" + sub + "/resourcegroups/rg1" + v("2025-04-01"), map[string]any{"location": "eastus"}},
		{"PUT", vnetPath + netAPI, object(`{"location":"eastus","properties":{"addressSpace":{"addressPrefixes":["10.0.0.0/16"]}}}`)},
		{"PUT", netPath + "publicIPAddresses/one" + netAPI, object(`{"location":"eastus"}`)},
		{"PUT", lbPath + netAPI, object(publicBalancer)},
		{"PUT", lbPath + "/backendAddressPools/spare" + netAPI, object(`{}`)},
		{"DELETE", lbPath + "/backendAddressPools/spare" + netAPI, nil},
		{"GET", lbPath + "/probes/live" + netAPI, nil},
		{"GET", netPath + "publicIPAddresses/one" + netAPI, nil},
	})
}
