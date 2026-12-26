package arm

import (
	"database/sql"
	"slices"
	"strings"
)

// Reviewed bounded specification of Azure Private Link: private endpoints,
// their DNS zone groups, and private link services with the connections that
// their owner approves.

const (
	endpointType       = "Microsoft.Network/privateEndpoints"
	linkServiceType    = "Microsoft.Network/privateLinkServices"
	linkConnectionType = "Microsoft.Network/privateLinkServices/privateEndpointConnections"

	connectionStatePath = "properties.privateLinkServiceConnectionState"
)

// privateTargets lists the documented sub-resources of each type of the catalog
// that a private endpoint can connect to. A private link service has none.
var privateTargets = map[string][]string{
	linkServiceType: nil,
	"Microsoft.AppConfiguration/configurationStores": {"configurationStores"},
	"Microsoft.ContainerRegistry/registries":         {"registry"},
	"Microsoft.DocumentDB/databaseAccounts":          {"Sql", "SqlDedicated", "MongoDB", "Cassandra", "Gremlin", "Table", "Analytical"},
	"Microsoft.EventHub/namespaces":                  {"namespace"},
	"Microsoft.KeyVault/vaults":                      {"vault"},
	"Microsoft.ServiceBus/namespaces":                {"namespace"},
	"Microsoft.Storage/storageAccounts": {"blob", "blob_secondary", "table", "table_secondary", "queue", "queue_secondary",
		"file", "file_secondary", "web", "web_secondary", "dfs", "dfs_secondary"},
}

// withoutPrivateEndpoints lists the SKUs of a target without private endpoints.
var withoutPrivateEndpoints = map[string][]string{
	"Microsoft.AppConfiguration/configurationStores": {"Free"},
	"Microsoft.ContainerRegistry/registries":         {"Basic", "Standard"},
	"Microsoft.EventHub/namespaces":                  {"Basic"},
	"Microsoft.ServiceBus/namespaces":                {"Basic", "Standard"},
}

var privateLinkTypes = []*ResourceType{
	{Name: "privateEndpoints", Title: "Private endpoints", NoForm: true, Limit: 50, NamePattern: vnetName,
		Unsupported: map[string]string{
			"extendedLocation":                      "edge zones are not simulated.",
			"properties.customDnsConfigs":           "no private address is allocated by the simulator.",
			"properties.ipConfigurations":           "no private address is allocated by the simulator.",
			"properties.customNetworkInterfaceName": "network interfaces are not in the catalog.",
			"properties.applicationSecurityGroups":  "application security groups are not in the catalog.",
			"properties.billingSku":                 "billing is not simulated.",
			"properties.privateLinkServiceConnections[].properties.approvalReference":       "approval references are not simulated.",
			"properties.manualPrivateLinkServiceConnections[].properties.approvalReference": "approval references are not simulated.",
		},
		Refs: []Ref{
			{Path: "properties.subnet.id", Type: subnetType, InUse: subnetInUse, Bare: true},
			{Path: "properties.privateLinkServiceConnections[].properties.privateLinkServiceId", Type: linkServiceType, Or: otherTargets()},
			{Path: "properties.manualPrivateLinkServiceConnections[].properties.privateLinkServiceId", Type: linkServiceType},
		},
		Derived: map[string]Derive{"properties.privateLinkServiceConnections": connectionStates("privateLinkServiceConnections"),
			"properties.manualPrivateLinkServiceConnections": connectionStates("manualPrivateLinkServiceConnections")},
		Created: requestConnection, Check: endpointCheck, Form: []string{}},
	{Name: "privateEndpoints/privateDnsZoneGroups", NoForm: true, Title: "Private DNS zone groups", Limit: 2, NamePattern: networkName,
		// The group keeps the ID of a zone that is deleted.
		Refs:  []Ref{{Path: "properties.privateDnsZoneConfigs[].properties.privateDnsZoneId", Type: "Microsoft.Network/privateDnsZones"}},
		Check: zoneGroupCheck, Form: []string{}},
	{Name: "privateLinkServices", Title: "Private link services", NoForm: true, Limit: 50, NamePattern: vnetName,
		Unsupported: map[string]string{
			"extendedLocation":                "edge zones are not simulated.",
			"properties.destinationIPAddress": "Private Link service Direct Connect is not simulated.",
			"properties.accessMode":           "access modes are not simulated.",
			"properties.visibility":           "there is only one subscription.",
			"properties.autoApproval":         "there is only one subscription; approve a manual connection at the service.",
		},
		Refs: []Ref{
			{Path: "properties.loadBalancerFrontendIpConfigurations[].id", Type: "Microsoft.Network/loadBalancers/frontendIPConfigurations",
				InUse: "InUseFrontendIPConfigurationCannotBeDeleted", Exclusive: "FrontendIPConfigurationInUse", Bare: true},
			{Path: "properties.ipConfigurations[].properties.subnet.id", Type: subnetType, InUse: subnetInUse, Bare: true},
		},
		Derived: map[string]Derive{"properties.privateEndpointConnections": filled(nested(linkConnectionType))},
		Check:   linkServiceCheck, Form: []string{}},
	{Name: "privateLinkServices/privateEndpointConnections", Title: "Private endpoint connections", Limit: 50,
		Holds: "InUsePrivateLinkServiceCannotBeDeleted",
		// Only a private endpoint makes a connection; its owner writes the state.
		Generate: map[string]any{"properties.privateEndpoint": "$kept", "properties.privateEndpointLocation": "$kept"},
		Refs:     []Ref{{Path: "properties.privateEndpoint.id", Type: endpointType, Cascade: true}},
		Check:    linkConnectionCheck, Form: []string{connectionStatePath + ".status", connectionStatePath + ".description"}},
}

var privateLinkBindings = slices.Concat(
	standard("privateEndpoints", "PrivateEndpoints_CreateOrUpdate", "PrivateEndpoints_Get", "", "PrivateEndpoints_Delete", "PrivateEndpoints_List", "PrivateEndpoints_ListBySubscription", nil),
	standard("privateLinkServices", "PrivateLinkServices_CreateOrUpdate", "PrivateLinkServices_Get", "", "PrivateLinkServices_Delete", "PrivateLinkServices_List", "PrivateLinkServices_ListBySubscription", nil),
	[]Binding{
		{Operation: "PrivateDnsZoneGroups_CreateOrUpdate", Kind: Put, Type: "privateEndpoints/privateDnsZoneGroups"},
		{Operation: "PrivateDnsZoneGroups_Get", Kind: Get, Type: "privateEndpoints/privateDnsZoneGroups"},
		{Operation: "PrivateDnsZoneGroups_Delete", Kind: Delete, Type: "privateEndpoints/privateDnsZoneGroups"},
		{Operation: "PrivateDnsZoneGroups_List", Kind: List, Type: "privateEndpoints/privateDnsZoneGroups"},
		{Operation: "PrivateLinkServices_UpdatePrivateEndpointConnection", Kind: Put, Type: "privateLinkServices/privateEndpointConnections"},
		{Operation: "PrivateLinkServices_GetPrivateEndpointConnection", Kind: Get, Type: "privateLinkServices/privateEndpointConnections"},
		{Operation: "PrivateLinkServices_DeletePrivateEndpointConnection", Kind: Delete, Type: "privateLinkServices/privateEndpointConnections"},
		{Operation: "PrivateLinkServices_ListPrivateEndpointConnections", Kind: List, Type: "privateLinkServices/privateEndpointConnections"},
	})

func otherTargets() []string {
	return slices.DeleteFunc(sortedKeys(privateTargets), func(name string) bool { return name == linkServiceType })
}

// endpointCheck requires one connection, which stays the same for the life of
// the endpoint.
func endpointCheck(c *Change) error {
	if err := c.sharedSubnet(text(c.Document, "properties.subnet.id")); err != nil {
		return err
	}
	if version := text(c.Document, "properties.ipVersionType"); version == "" {
		assign(c.Document, "properties.ipVersionType", "IPv4")
	} else if version != "IPv4" {
		return refuse("Member 'properties.ipVersionType' must be IPv4; the other versions are not simulated.")
	}
	p := c.parts()
	automatic, err := p.add("privateLinkServiceConnections")
	if err != nil {
		return err
	}
	manual, err := p.add("manualPrivateLinkServiceConnections")
	if err != nil {
		return err
	}
	if len(automatic)+len(manual) != 1 {
		return unsuitable("A private endpoint needs one connection, in either privateLinkServiceConnections or manualPrivateLinkServiceConnections.")
	}
	connection := append(automatic, manual...)[0]
	// The state belongs to the owner of the service.
	delete(connection["properties"].(map[string]any), "privateLinkServiceConnectionState")
	if err := privateTarget(c, connection); err != nil {
		return err
	}
	if len(text(connection, "properties.requestMessage")) > 140 {
		return unsuitable("The requestMessage of '%s' can have at most 140 characters.", connection["name"])
	}
	if c.Previous != nil && endpointIdentity(c.Previous) != endpointIdentity(c.Document) {
		return fail(400, "PropertyChangeNotAllowed", "The subnet and the connection of a private endpoint cannot change. Create another private endpoint.")
	}
	return nil
}

// endpointIdentity names what a private endpoint cannot change.
func endpointIdentity(document map[string]any) string {
	out := []string{text(document, "properties.subnet.id")}
	for _, member := range []string{"privateLinkServiceConnections", "manualPrivateLinkServiceConnections"} {
		out = append(out, member)
		for _, connection := range objects(document, []string{"properties", member, "[]"}) {
			out = append(append(out, text(connection, "name"), text(connection, "properties.privateLinkServiceId")), strings_(connection, "properties.groupIds")...)
		}
	}
	return strings.ToLower(strings.Join(out, "\n"))
}

func privateTarget(c *Change, connection map[string]any) error {
	id := text(connection, "properties.privateLinkServiceId")
	if id == "" {
		return unsuitable("The connection '%s' needs a privateLinkServiceId.", connection["name"])
	}
	target, err := c.Resource(id)
	if err != nil {
		return err
	}
	kind, groups := text(target, "type"), strings_(connection, "properties.groupIds")
	allowed := privateTargets[kind]
	if kind == linkServiceType {
		if len(groups) > 0 {
			return unsuitable("A connection to a private link service has no groupIds.")
		}
		return nil
	}
	if len(groups) != 1 || !equalsAny(groups[0], allowed...) {
		return unsuitable("The connection to '%s' needs one of these groupIds: %s.", id, strings.Join(allowed, ", "))
	}
	if sku := text(target, "sku.name"); equalsAny(sku, withoutPrivateEndpoints[kind]...) {
		return unsuitable("'%s' has the SKU %s, which does not support private endpoints.", id, sku)
	}
	return nil
}

// requestConnection makes the connection at the private link service that a new
// endpoint names. The one owner of the simulator also owns the service, so an
// automatic connection is approved; a manual one waits for the approval.
func requestConnection(q *request, tx *sql.Tx, endpoint map[string]any) error {
	state := autoApproved()
	list := objects(endpoint, splitRef("properties.privateLinkServiceConnections[]"))
	if len(list) == 0 {
		list = objects(endpoint, splitRef("properties.manualPrivateLinkServiceConnections[]"))
		state = map[string]any{"status": "Pending", "description": text(list[0], "properties.requestMessage"), "actionsRequired": "None"}
	}
	key, kind, _ := q.parseID(text(list[0], "properties.privateLinkServiceId"))
	if kind != strings.ToLower(linkServiceType) {
		return nil
	}
	service, err := find(tx, key)
	if err != nil {
		return err
	}
	body := map[string]any{"properties": map[string]any{"privateEndpoint": map[string]any{"id": endpoint["id"]},
		"privateEndpointLocation": endpoint["location"], "privateLinkServiceConnectionState": state}}
	inner := &request{e: q.e, b: q.e.types[strings.ToLower(linkConnectionType)].kinds[Put][0], r: q.r, subject: q.subject, now: q.now,
		group: lastSegment(groupOf(text(service.Document, "id"))),
		names: []string{text(service.Document, "name"), text(endpoint, "name") + "." + newUUID()}}
	_, _, err = inner.write(tx, body, nil, row{})
	return err
}

func autoApproved() map[string]any {
	return map[string]any{"status": "Approved", "description": "Auto-Approved", "actionsRequired": "None"}
}

// connectionStates derives the connections of an endpoint with their state,
// which a private link service holds. A connection to another resource is
// approved until that resource is deleted.
func connectionStates(member string) Derive {
	return func(q *request, db querier, key string) (any, error) {
		endpoint, err := find(db, key)
		if err != nil {
			return nil, err
		}
		list := objects(endpoint.Document, []string{"properties", member, "[]"})
		if len(list) == 0 {
			return nil, nil
		}
		held, err := rows(db, "type=? AND key IN (SELECT source FROM azure_arm_references WHERE target=?)", strings.ToLower(linkConnectionType), key)
		if err != nil {
			return nil, err
		}
		target, kind, _ := q.parseID(text(list[0], "properties.privateLinkServiceId"))
		var live int
		if err := db.QueryRow("SELECT count(*) FROM azure_arm_references WHERE source=? AND target=?", key, target).Scan(&live); err != nil {
			return nil, err
		}
		var state any = map[string]any{"status": "Disconnected", "description": "The connection was removed.", "actionsRequired": "None"}
		switch {
		case len(held) > 0:
			state, _ = lookup(held[0].Document, connectionStatePath)
		case live > 0 && kind != strings.ToLower(linkServiceType):
			state = autoApproved()
		}
		assign(list[0], connectionStatePath, state)
		return []any{list[0]}, nil
	}
}

func linkConnectionCheck(c *Change) error {
	if text(c.Document, "properties.privateEndpoint.id") == "" {
		return fail(404, "ResourceNotFound", "The private endpoint connection '%s' was not found. A private endpoint makes its connection.", c.Name)
	}
	if text(c.Document, connectionStatePath+".actionsRequired") == "" {
		assign(c.Document, connectionStatePath+".actionsRequired", "None")
	}
	if c.Previous == nil {
		return nil
	}
	before, next := text(c.Previous, connectionStatePath+".status"), text(c.Document, connectionStatePath+".status")
	for _, status := range []string{"Approved", "Rejected", before} {
		if strings.EqualFold(status, next) {
			next = status
		}
	}
	assign(c.Document, connectionStatePath+".status", next)
	switch {
	case next == before:
		return nil
	case next != "Approved" && next != "Rejected":
		return unsuitable("The status of a private endpoint connection can be set to Approved or Rejected.")
	case before == "Rejected":
		return unsuitable("A rejected private endpoint connection cannot be approved. Remove it and create a new private endpoint.")
	}
	return nil
}

func zoneGroupCheck(c *Change) error {
	if len(c.Siblings) > 0 {
		return unsuitable("A private endpoint can have only one private DNS zone group.")
	}
	configs := objects(c.Document, splitRef("properties.privateDnsZoneConfigs[]"))
	if len(configs) == 0 || len(configs) > 5 {
		return unsuitable("A private DNS zone group needs one to five zones.")
	}
	names, zones := map[string]bool{}, map[string]bool{}
	for _, config := range configs {
		label, zone := strings.ToLower(text(config, "name")), strings.ToLower(lastSegment(text(config, "properties.privateDnsZoneId")))
		if len(label) > 80 || !networkName.MatchString(label) || names[label] || zone == "" || zones[zone] {
			return unsuitable("Each zone of a private DNS zone group needs a unique valid name and a private DNS zone with a name that no other has.")
		}
		names[label], zones[zone] = true, true
	}
	return nil
}

func linkServiceCheck(c *Change) error {
	frontends := collect(c.Document, splitRef("properties.loadBalancerFrontendIpConfigurations[].id"))
	if len(frontends) == 0 || len(frontends) > maxElements {
		return unsuitable("A private link service needs between 1 and %d frontends of a load balancer.", maxElements)
	}
	for _, frontend := range frontends {
		if err := linkFrontend(c, frontend); err != nil {
			return err
		}
	}
	configs, err := c.parts().add("ipConfigurations")
	if err != nil {
		return err
	}
	if len(configs) == 0 || len(configs) > 8 {
		return unsuitable("A private link service needs one to eight ipConfigurations.")
	}
	primary := 0
	for _, config := range configs {
		if chosen, _ := lookup(config, "properties.primary"); chosen == true {
			primary++
		} else {
			assign(config, "properties.primary", false)
		}
		if err := linkAddress(c, config, networkOf(text(configs[0], "properties.subnet.id"))); err != nil {
			return err
		}
	}
	if primary > 1 {
		return unsuitable("Only one IP configuration of a private link service can be the primary one.")
	} else if primary == 0 {
		assign(configs[0], "properties.primary", true)
	}
	for _, host := range strings_(c.Document, "properties.fqdns") {
		if !siteName(host, false) {
			return unsuitable("'%s' is not a host name.", host)
		}
	}
	if !present(c.Document, "properties.enableProxyProtocol") {
		assign(c.Document, "properties.enableProxyProtocol", false)
	}
	alias := text(c.Previous, "properties.alias")
	if alias == "" {
		alias = c.Name + "." + newUUID() + "." + text(c.Document, "location") + ".azure.privatelinkservice"
	}
	assign(c.Document, "properties.alias", alias)
	return nil
}

// linkFrontend checks the load balancer of a frontend. Its backend pools can
// only have network interfaces, not addresses.
func linkFrontend(c *Change, id string) error {
	balancer, err := c.Resource(id[:strings.LastIndex(id[:strings.LastIndex(id, "/")], "/")])
	if err != nil {
		return err
	}
	if balancer["location"] != c.Document["location"] {
		return unsuitable("The load balancer of '%s' must be in the location '%s'.", id, c.Document["location"])
	}
	for _, rule := range objects(balancer, splitRef("properties.loadBalancingRules[]")) {
		if !strings.EqualFold(text(rule, "properties.frontendIPConfiguration.id"), id) {
			continue
		}
		for _, pool := range objects(balancer, splitRef("properties.backendAddressPools[]")) {
			if strings.EqualFold(text(pool, "id"), text(rule, "properties.backendAddressPool.id")) && len(objects(pool, splitRef("properties.loadBalancerBackendAddresses[]"))) > 0 {
				return unsuitable("The backend pool '%s' has IP addresses, which a private link service does not support.", pool["id"])
			}
		}
	}
	return nil
}

func linkAddress(c *Change, config map[string]any, network string) error {
	id := text(config, "properties.subnet.id")
	if id == "" || !strings.EqualFold(networkOf(id), network) {
		return unsuitable("The IP configuration '%s' needs a subnet, in the same virtual network as the others.", config["name"])
	}
	if version := text(config, "properties.privateIPAddressVersion"); version == "" {
		assign(config, "properties.privateIPAddressVersion", "IPv4")
	} else if version != "IPv4" {
		return unsuitable("A private link service supports IPv4 only.")
	}
	subnet, err := c.Resource(id)
	if err != nil {
		return err
	}
	if text(subnet, "properties.privateLinkServiceNetworkPolicies") != "Disabled" {
		return unsuitable("The subnet '%s' must have privateLinkServiceNetworkPolicies Disabled.", id)
	}
	return c.privateAddress(config)
}

// subnetLinkCheck keeps the setting that private link services need.
func subnetLinkCheck(c *Change) error {
	const policies = "properties.privateLinkServiceNetworkPolicies"
	if text(c.Previous, policies) != "Disabled" || text(c.Document, policies) == "Disabled" {
		return nil
	}
	services, err := c.Referrers(text(c.Document, "id"), linkServiceType)
	if err != nil {
		return err
	}
	if len(services) > 0 {
		return unsuitable("The privateLinkServiceNetworkPolicies of '%s' must stay Disabled, because a private link service uses the subnet.", c.Name)
	}
	return nil
}
