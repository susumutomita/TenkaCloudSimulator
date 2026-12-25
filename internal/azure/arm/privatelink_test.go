package arm

import (
	"strings"
	"testing"
)

const (
	plsPath = netPath + "privateLinkServices/shop"
	pePath  = netPath + "privateEndpoints/door"
	peZone  = pePath + "/privateDnsZoneGroups/default"
)

const linkService = `{"location":"eastus","properties":{
 "loadBalancerFrontendIpConfigurations":[{"id":"NET/loadBalancers/lb/frontendIPConfigurations/front"}],
 "ipConfigurations":[{"name":"nat","properties":{"subnet":{"id":"VNET/subnets/nat"},"privateIPAllocationMethod":"Static","privateIPAddress":"10.0.1.5"}}]}}`

const linkEndpoint = `{"location":"eastus","properties":{"subnet":{"id":"VNET/subnets/app"},
 "manualPrivateLinkServiceConnections":[{"name":"shop","properties":{"privateLinkServiceId":"NET/privateLinkServices/shop","requestMessage":"please"}}]}}`

func linkHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.group("rg1")
	h.vnet(vnetPath, "10.0.0.0/16")
	h.subnet(vnetPath, "app", "10.0.0.0/24")
	expect(t, h.do("PUT", vnetPath+"/subnets/nat"+netAPI, object(`{"properties":{"addressPrefix":"10.0.1.0/24","privateLinkServiceNetworkPolicies":"Disabled"}}`)), 201, "")
	expect(t, h.do("PUT", lbPath+netAPI, object(linkBalancer)), 201, "")
	return h
}

const linkBalancer = `{"location":"eastus","properties":{"frontendIPConfigurations":[
 {"name":"front","properties":{"subnet":{"id":"VNET/subnets/app"}}},{"name":"spare","properties":{"subnet":{"id":"VNET/subnets/app"}}}],
 "backendAddressPools":[{"name":"pool"}],
 "loadBalancingRules":[{"name":"web","properties":{"protocol":"Tcp","frontendPort":80,"backendPort":80,"frontendIPConfiguration":{"id":"LB/frontendIPConfigurations/front"},"backendAddressPool":{"id":"LB/backendAddressPools/pool"}}}]}}`

// connectionState reads the state that an endpoint shows for its connection.
func (h *harness) connectionState(path string) string {
	h.t.Helper()
	body := expect(h.t, h.do("GET", path+netAPI, nil), 200, "").body
	for _, member := range []string{"privateLinkServiceConnections", "manualPrivateLinkServiceConnections"} {
		for _, connection := range objects(body, splitRef("properties."+member+"[]")) {
			return text(connection, connectionStatePath+".status")
		}
	}
	return ""
}

func TestPrivateLinkService(t *testing.T) {
	h := linkHarness(t)
	at := plsPath + netAPI
	addresses := `"backendAddressPools":[{"name":"pool","properties":{"loadBalancerBackendAddresses":[{"name":"a","properties":{"ipAddress":"10.0.0.9","virtualNetwork":{"id":"VNET"}}}]}}]`
	runCases(t, h, []hookCase{
		{"no frontend", "", at, edited(t, linkService, `{"id":"NET/loadBalancers/lb/frontendIPConfigurations/front"}`, ``), 400, "InvalidRequestFormat"},
		{"unknown frontend", "", at, edited(t, linkService, `Configurations/front`, `Configurations/none`), 400, "InvalidResourceReference"},
		{"whole frontend", "", at, edited(t, linkService, `Configurations/front"`, `Configurations/front","name":"front"`), 400, "InvalidRequestContent"},
		{"subnet with policies", "", at, edited(t, linkService, `VNET/subnets/nat`, `VNET/subnets/app`), 400, "InvalidRequestFormat"},
		{"address outside", "", at, edited(t, linkService, `10.0.1.5`, `10.0.0.5`), 400, "PrivateIPAddressNotInSubnet"},
		{"IPv6", "", at, edited(t, linkService, `"privateIPAllocationMethod"`, `"privateIPAddressVersion":"IPv6","privateIPAllocationMethod"`), 400, "InvalidRequestFormat"},
		{"approval list", "", at, edited(t, linkService, `"ipConfigurations"`, `"autoApproval":{"subscriptions":["*"]},"ipConfigurations"`), 400, "InvalidRequestContent"},
		{"other location", "", at, edited(t, linkService, `eastus`, `westeurope`), 400, "InvalidRequestFormat"},
		{"pool of addresses", "", lbPath + netAPI, edited(t, linkBalancer, `"backendAddressPools":[{"name":"pool"}]`, addresses), 200, ""},
		{"service of addresses", "", at, object(linkService), 400, "InvalidRequestFormat"},
		{"pool", "", lbPath + netAPI, object(linkBalancer), 200, ""},
		{"service", "", at, object(linkService), 201, ""},
		{"second service", "", netPath + "privateLinkServices/other" + netAPI, object(linkService), 400, "FrontendIPConfigurationInUse"},
		{"policies in use", "", vnetPath + "/subnets/nat" + netAPI, object(`{"properties":{"addressPrefix":"10.0.1.0/24"}}`), 400, "InvalidRequestFormat"},
		{"frontend in use", "", lbPath + netAPI, edited(t, strings.ReplaceAll(linkBalancer, `"front"`, `"new"`), `Configurations/front`, `Configurations/new`), 409, "InUseFrontendIPConfigurationCannotBeDeleted"},
		{"frontend that is not in use", "", lbPath + netAPI, edited(t, linkBalancer, `,{"name":"spare","properties":{"subnet":{"id":"VNET/subnets/app"}}}`, ``), 200, ""},
		{"balancer in use", "DELETE", lbPath + netAPI, nil, 409, "InUseFrontendIPConfigurationCannotBeDeleted"},
	})
	first := expect(t, h.do("GET", at, nil), 200, "").body
	alias := get(first, "properties.alias")
	if a := alias.(string); !strings.HasPrefix(a, "shop.") || !strings.HasSuffix(a, ".eastus.azure.privatelinkservice") {
		t.Fatalf("the alias is %q", a)
	}
	again := expect(t, h.do("PUT", at, object(linkService)), 200, "").body
	if get(again, "properties.alias") != alias || get(again, "properties.networkInterfaces") != nil {
		t.Fatalf("the service changed or claims a network interface: %v", again)
	}
	expect(t, h.do("DELETE", at, nil), 200, "")
	expect(t, h.do("DELETE", lbPath+netAPI, nil), 200, "")
}

func TestPrivateLinkApproval(t *testing.T) {
	h := linkHarness(t)
	h.group("rg2")
	expect(t, h.do("PUT", plsPath+netAPI, object(linkService)), 201, "")
	automatic := strings.Replace(linkEndpoint, `"manualPrivateLinkServiceConnections"`, `"privateLinkServiceConnections"`, 1)
	remote := strings.Replace(pePath, "/rg1/", "/rg2/", 1)
	created := expect(t, h.do("PUT", pePath+netAPI, object(linkEndpoint)), 201, "").body
	if get(created, "properties.customDnsConfigs") != nil || get(created, "properties.networkInterfaces") != nil {
		t.Fatalf("the endpoint claims an address: %v", created)
	}
	expect(t, h.do("PUT", remote+netAPI, object(automatic)), 201, "")
	if got := h.connectionState(pePath) + h.connectionState(remote); got != "PendingApproved" {
		t.Fatalf("the states are %q", got)
	}
	list := expect(t, h.do("GET", plsPath+"/privateEndpointConnections"+netAPI, nil), 200, "").body["value"].([]any)
	service := expect(t, h.do("GET", plsPath+netAPI, nil), 200, "").body
	if len(list) != 2 || len(get(service, "properties.privateEndpointConnections").([]any)) != 2 {
		t.Fatalf("the service has the connections %v", list)
	}
	path := list[0].(map[string]any)["id"].(string)
	state := func(status string) map[string]any {
		return object(`{"properties":{"privateLinkServiceConnectionState":{"status":"` + status + `","description":"by the owner"}}}`)
	}
	runCases(t, h, []hookCase{
		{"service in use", "DELETE", plsPath + netAPI, nil, 409, "InUsePrivateLinkServiceCannotBeDeleted"},
		{"unknown connection", "", plsPath + "/privateEndpointConnections/made-up" + netAPI, state("Approved"), 404, "ResourceNotFound"},
		{"unknown status", "", path + netAPI, state("Open"), 400, "InvalidRequestFormat"},
		{"approve", "", path + netAPI, state("approved"), 200, ""},
		{"back to pending", "", path + netAPI, state("Pending"), 400, "InvalidRequestFormat"},
	})
	if got := h.connectionState(pePath); got != "Approved" {
		t.Fatalf("after the approval the state is %q", got)
	}
	expect(t, h.do("PUT", path+netAPI, state("Rejected")), 200, "")
	expect(t, h.do("PUT", path+netAPI, state("Approved")), 400, "InvalidRequestFormat")
	if got := h.connectionState(pePath); got != "Rejected" {
		t.Fatalf("after the refusal the state is %q", got)
	}
	expect(t, h.do("DELETE", path+netAPI, nil), 200, "")
	// Writing the endpoint again does not bring the connection back.
	expect(t, h.do("PUT", pePath+netAPI, object(linkEndpoint)), 200, "")
	if got := h.connectionState(pePath); got != "Disconnected" {
		t.Fatalf("after the removal the state is %q", got)
	}
	expect(t, h.do("DELETE", remote+netAPI, nil), 200, "")
	if got := expect(t, h.do("GET", plsPath+"/privateEndpointConnections"+netAPI, nil), 200, "").body["value"].([]any); len(got) != 0 {
		t.Fatalf("the connections outlive their endpoint: %v", got)
	}
	expect(t, h.do("DELETE", plsPath+netAPI, nil), 200, "")
}

func TestPrivateEndpoints(t *testing.T) {
	h := linkHarness(t)
	for name := range privateTargets {
		if h.engine.types[strings.ToLower(name)] == nil {
			t.Fatalf("%s is not a type of the catalog", name)
		}
	}
	const vaults, zones = rg + "/providers/Microsoft.KeyVault/vaults/", netPath + "privateDnsZones/"
	vault := object(`{"location":"westeurope","properties":{"tenantId":"` + tenant + `","sku":{"family":"A","name":"standard"},"accessPolicies":[]}}`)
	expect(t, h.do("PUT", vaults+"door-vault"+kvAPI, vault), 201, "")
	const registries = rg + "/providers/Microsoft.ContainerRegistry/registries/doorimages"
	expect(t, h.do("PUT", registries+v(h.engine.types["microsoft.containerregistry/registries"].provider.spec.APIVersion), object(`{"location":"eastus","sku":{"name":"Basic"}}`)), 201, "")
	door := `{"location":"eastus","properties":{"subnet":{"id":"VNET/subnets/app"},"privateLinkServiceConnections":[{"name":"vault","properties":{"privateLinkServiceId":"` + vaults + `door-vault","groupIds":["vault"]}}]}}`
	at := pePath + netAPI
	group := func(configs string) map[string]any {
		return object(`{"properties":{"privateDnsZoneConfigs":[` + configs + `]}}`)
	}
	zone := func(name, id string) string {
		return `{"name":"` + name + `","properties":{"privateDnsZoneId":"` + zones + id + `"}}`
	}
	expect(t, h.do("PUT", zones+"privatelink.vaultcore.azure.net"+v("2024-06-01"), object(`{"location":"global"}`)), 201, "")
	runCases(t, h, []hookCase{
		{"other group", "", at, edited(t, door, `"groupIds":["vault"]`, `"groupIds":["blob"]`), 400, "InvalidRequestFormat"},
		{"no group", "", at, edited(t, door, `,"groupIds":["vault"]`, ``), 400, "InvalidRequestFormat"},
		{"group of a service", "", at, edited(t, linkEndpoint, `"requestMessage":"please"`, `"groupIds":["x"]`), 400, "InvalidResourceReference"},
		{"tier", "", at, edited(t, strings.Replace(door, `["vault"]`, `["registry"]`, 1), vaults+"door-vault", registries), 400, "InvalidRequestFormat"},
		{"manual", "", at, edited(t, door, `"privateLinkServiceConnections"`, `"manualPrivateLinkServiceConnections"`), 400, "InvalidResourceReference"},
		{"unknown vault", "", at, edited(t, door, "door-vault", "other-vault"), 400, "InvalidResourceReference"},
		{"network as a target", "", at, edited(t, door, vaults+"door-vault", "VNET"), 400, "InvalidResourceReference"},
		{"no subnet", "", at, edited(t, door, `"subnet":{"id":"VNET/subnets/app"},`, ``), 400, "InvalidRequestFormat"},
		{"no connection", "", at, object(`{"location":"eastus","properties":{"subnet":{"id":"VNET/subnets/app"}}}`), 400, "InvalidRequestFormat"},
		{"other location", "", at, edited(t, door, "eastus", "westeurope"), 400, "InvalidRequestFormat"},
		{"address", "", at, edited(t, door, `"subnet"`, `"customDnsConfigs":[{"fqdn":"a.example.com","ipAddresses":["10.0.0.9"]}],"subnet"`), 400, "InvalidRequestContent"},
		{"IPv6", "", at, edited(t, door, `"subnet"`, `"ipVersionType":"IPv6","subnet"`), 400, "InvalidRequestContent"},
		{"endpoint", "", at, object(door), 201, ""},
		{"state is not the client's", "", at, edited(t, door, `"groupIds"`, `"privateLinkServiceConnectionState":{"status":"Rejected"},"groupIds"`), 200, ""},
		{"other target", "", at, edited(t, door, `"name":"vault"`, `"name":"other"`), 400, "PropertyChangeNotAllowed"},
		{"subnet in use", "DELETE", vnetPath + "/subnets/app" + netAPI, nil, 409, "InUseSubnetCannotBeDeleted"},
		{"no zone", "", peZone + netAPI, group(``), 400, "InvalidRequestFormat"},
		{"unknown zone", "", peZone + netAPI, group(zone("vault", "none.example.com")), 400, "InvalidResourceReference"},
		{"zone twice", "", peZone + netAPI, group(zone("a", "privatelink.vaultcore.azure.net") + "," + zone("b", "privatelink.vaultcore.azure.net")), 400, "InvalidRequestFormat"},
		{"zone", "", peZone + netAPI, group(zone("vault", "privatelink.vaultcore.azure.net")), 201, ""},
		{"second zone group", "", pePath + "/privateDnsZoneGroups/more" + netAPI, group(zone("vault", "privatelink.vaultcore.azure.net")), 400, "InvalidRequestFormat"},
	})
	subnet := expect(t, h.do("GET", vnetPath+"/subnets/app"+netAPI, nil), 200, "").body
	if got := ids(subnet, "properties.privateEndpoints[].id") + " " + h.connectionState(pePath); got != "door Approved" {
		t.Fatalf("the endpoint is %q", got)
	}
	expect(t, h.do("DELETE", vaults+"door-vault"+kvAPI, nil), 200, "")
	expect(t, h.do("PUT", vaults+"door-vault"+kvAPI, vault), 201, "")
	if got := h.connectionState(pePath); got != "Disconnected" {
		t.Fatalf("a new vault with the same name has the connection: %q", got)
	}
	expect(t, h.do("DELETE", at, nil), 200, "")
	expect(t, h.do("GET", peZone+netAPI, nil), 404, "ParentResourceNotFound")
}

func TestPrivateLinkReportsStorageFaults(t *testing.T) {
	armFaultSweep(t, []armStep{
		{"PUT", "/subscriptions/" + sub + "/resourcegroups/rg1" + v("2025-04-01"), map[string]any{"location": "eastus"}},
		{"PUT", vnetPath + netAPI, object(`{"location":"eastus","properties":{"addressSpace":{"addressPrefixes":["10.0.0.0/16"]}}}`)},
		{"PUT", vnetPath + "/subnets/app" + netAPI, object(`{"properties":{"addressPrefix":"10.0.0.0/24"}}`)},
		{"PUT", vnetPath + "/subnets/nat" + netAPI, object(`{"properties":{"addressPrefix":"10.0.1.0/24","privateLinkServiceNetworkPolicies":"Disabled"}}`)},
		{"PUT", lbPath + netAPI, object(linkBalancer)},
		{"PUT", plsPath + netAPI, object(linkService)},
		{"PUT", lbPath + netAPI, object(linkBalancer)},
		{"PUT", pePath + netAPI, object(linkEndpoint)},
		{"GET", pePath + netAPI, nil},
		{"DELETE", pePath + netAPI, nil},
	})
}
