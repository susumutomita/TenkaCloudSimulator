package arm

import (
	"net/netip"
	"slices"
	"strings"
)

// Reviewed bounded specification of Azure VPN Gateway: virtual network
// gateways, the local network gateways that describe other sites, and the
// connections between them. No tunnel exists.

const (
	vpnGatewayType    = "Microsoft.Network/virtualNetworkGateways"
	localGatewayType  = "Microsoft.Network/localNetworkGateways"
	vpnConnectionType = "Microsoft.Network/connections"

	vpnGatewayInUse   = "InUseVirtualNetworkGatewayCannotBeDeleted"
	localGatewayInUse = "InUseLocalNetworkGatewayCannotBeDeleted"

	connectionGateway = "properties.virtualNetworkGateway1.id"

	defaultASN = 65515
)

// vpnGenerations lists the documented generations of each SKU, the first of
// which is the simulator's default. The SKUs with availability zones have the
// same ones.
var vpnGenerations = map[string][]string{
	"Basic": {"Generation1"}, "VpnGw1": {"Generation1"}, "VpnGw2": {"Generation1", "Generation2"}, "VpnGw3": {"Generation1", "Generation2"},
	"VpnGw4": {"Generation2"}, "VpnGw5": {"Generation2"},
}

var vpnTypes = []*ResourceType{
	{Name: "virtualNetworkGateways", Title: "VPN gateways", NoForm: true, Limit: 50, NamePattern: networkName,
		Generate: map[string]any{"properties.resourceGuid": "$uuid", "properties.vpnType": initially{"RouteBased"}, "properties.enableBgp": false, "properties.activeActive": false,
			"properties.bgpSettings.asn": initially{int64(defaultASN)}},
		Unsupported: map[string]string{
			"extendedLocation":                                "edge zones are not simulated.",
			"properties.vNetExtendedLocationResourceId":       "edge zones are not simulated.",
			"properties.autoScaleConfiguration":               "ExpressRoute gateways are not simulated.",
			"properties.adminState":                           "ExpressRoute gateways are not simulated.",
			"properties.resiliencyModel":                      "ExpressRoute gateways are not simulated.",
			"properties.allowVirtualWanTraffic":               "ExpressRoute gateways are not simulated.",
			"properties.allowRemoteVnetTraffic":               "ExpressRoute gateways are not simulated.",
			"properties.virtualNetworkGatewayMigrationStatus": "migration is not simulated.",
			"properties.enablePrivateIpAddress":               "no private address is allocated by the simulator.",
			"properties.enableHighBandwidthVpnGateway":        "high bandwidth tunnels are not simulated.",
			"properties.vpnClientConfiguration":               "connections of clients, their certificates and RADIUS are not simulated.",
			"properties.virtualNetworkGatewayPolicyGroups":    "connections of clients are not simulated.",
			"properties.customRoutes":                         "connections of clients are not simulated.",
			"properties.enableDnsForwarding":                  "DNS forwarding is not simulated.",
			"properties.natRules":                             "NAT rules of a gateway are not simulated.",
			"properties.enableBgpRouteTranslationForNat":      "NAT rules of a gateway are not simulated.",
			"properties.bgpSettings.bgpPeeringAddress":        "no private address is allocated by the simulator.",
			"properties.bgpSettings.bgpPeeringAddresses":      "no private address is allocated by the simulator.",
		},
		Refs: []Ref{
			{Path: "properties.ipConfigurations[].properties.subnet.id", Type: subnetType, InUse: subnetInUse, Dedicated: subnetReserved, Bare: true},
			{Path: "properties.ipConfigurations[].properties.publicIPAddress.id", Type: publicIPType, InUse: publicIPKept, Exclusive: publicIPUsed, Bare: true},
			{Path: "properties.gatewayDefaultSite.id", Type: localGatewayType, InUse: localGatewayInUse, Bare: true},
		},
		Check: vpnGatewayCheck, Form: []string{}},
	{Name: "localNetworkGateways", Title: "Local network gateways", Limit: 50, NamePattern: networkName,
		Generate: map[string]any{"properties.resourceGuid": "$uuid"},
		Unsupported: map[string]string{
			"properties.localNetworkAddressSpace.ipamPoolPrefixAllocations": "IPAM pools are not in the catalog.",
			"properties.bgpSettings.bgpPeeringAddresses":                    "a local network gateway has one bgpPeeringAddress.",
		},
		Check: localGatewayCheck, Form: []string{"properties.gatewayIpAddress", "properties.localNetworkAddressSpace.addressPrefixes"},
		Defaults: map[string]any{"properties.gatewayIpAddress": "192.0.2.1", "properties.localNetworkAddressSpace.addressPrefixes": []any{"192.168.0.0/24"}}},
	{Name: "connections", Title: "VPN connections", NoForm: true, Limit: 50, NamePattern: networkName,
		Generate: map[string]any{"properties.resourceGuid": "$uuid", "properties.enableBgp": false, "properties.usePolicyBasedTrafficSelectors": false,
			"properties.connectionMode": "Default"},
		Unsupported: map[string]string{
			"properties.peer":                        "ExpressRoute circuits are not in the catalog.",
			"properties.expressRouteGatewayBypass":   "ExpressRoute circuits are not in the catalog.",
			"properties.enablePrivateLinkFastPath":   "ExpressRoute circuits are not in the catalog.",
			"properties.ingressNatRules":             "NAT rules of a gateway are not simulated.",
			"properties.egressNatRules":              "NAT rules of a gateway are not simulated.",
			"properties.tunnelProperties":            "the settings of single tunnels are not simulated.",
			"properties.gatewayCustomBgpIpAddresses": "no private address is allocated by the simulator.",
			"properties.useLocalAzureIpAddress":      "no private address is allocated by the simulator.",
			"properties.certificateAuthentication":   "certificates are not stored.",
			"properties.routingConfiguration":        "Virtual WAN is not in the catalog.",
		},
		Secrets: []string{"properties.sharedKey", "properties.authorizationKey"},
		Refs: []Ref{
			{Path: connectionGateway, Type: vpnGatewayType, InUse: vpnGatewayInUse, Bare: true},
			{Path: "properties.virtualNetworkGateway2.id", Type: vpnGatewayType, InUse: vpnGatewayInUse, Bare: true},
			{Path: "properties.localNetworkGateway2.id", Type: localGatewayType, InUse: localGatewayInUse, Bare: true},
		},
		Check: vpnConnectionCheck, Form: []string{}},
}

var vpnBindings = slices.Concat(
	grouped("virtualNetworkGateways", "VirtualNetworkGateways"),
	[]Binding{{Operation: "VirtualNetworkGateways_ListConnections", Kind: List, Type: "connections", Through: connectionGateway}},
	grouped("localNetworkGateways", "LocalNetworkGateways"),
	grouped("connections", "VirtualNetworkGatewayConnections"))

// grouped binds the operations of a type without a list for the subscription.
func grouped(name, operations string) []Binding {
	return []Binding{{Operation: operations + "_CreateOrUpdate", Kind: Put, Type: name}, {Operation: operations + "_Get", Kind: Get, Type: name},
		{Operation: operations + "_UpdateTags", Kind: Patch, Type: name}, {Operation: operations + "_Delete", Kind: Delete, Type: name},
		{Operation: operations + "_List", Kind: List, Type: name}}
}

func isTrue(document map[string]any, dotted string) bool {
	value, _ := lookup(document, dotted)
	return value == true
}

func vpnGatewayCheck(c *Change) error {
	if text(c.Document, "properties.gatewayType") != "Vpn" {
		return refuse("Member 'properties.gatewayType' must be Vpn; ExpressRoute gateways are not simulated.")
	}
	sku := text(c.Document, "properties.sku.name")
	generations := vpnGenerations[strings.TrimSuffix(sku, "AZ")]
	if generations == nil || sku == "BasicAZ" {
		return refuse("Member 'properties.sku.name' must be Basic, VpnGw1 to VpnGw5 or VpnGw1AZ to VpnGw5AZ.")
	}
	if tier := text(c.Document, "properties.sku.tier"); tier == "" {
		assign(c.Document, "properties.sku.tier", sku)
	} else if tier != sku {
		return unsuitable("Member 'properties.sku.tier' must be the same as 'properties.sku.name'.")
	}
	if generation := text(c.Document, "properties.vpnGatewayGeneration"); generation == "" || generation == "None" {
		generation = generations[0]
		if before := text(c.Previous, "properties.vpnGatewayGeneration"); slices.Contains(generations, before) {
			generation = before
		}
		assign(c.Document, "properties.vpnGatewayGeneration", generation)
	} else if !slices.Contains(generations, generation) {
		return unsuitable("The SKU %s belongs to %s.", sku, strings.Join(generations, " and "))
	}
	if err := vpnGatewayChange(c, sku); err != nil {
		return err
	}
	routes, bgp := text(c.Document, "properties.vpnType") == "RouteBased", isTrue(c.Document, "properties.enableBgp")
	if !routes && sku != "Basic" {
		return unsuitable("A policy-based gateway needs the SKU Basic.")
	}
	if bgp && (sku == "Basic" || !routes) {
		return unsuitable("BGP needs a route-based gateway and another SKU than Basic.")
	}
	if asn, _ := number(c.Document, "properties.bgpSettings.asn"); asn != defaultASN && reservedASN(asn) {
		return unsuitable("The autonomous system number %d is reserved.", asn)
	}
	return vpnGatewayAddresses(c, sku)
}

// vpnGatewayChange refuses the changes for which Azure needs a new gateway.
func vpnGatewayChange(c *Change, sku string) error {
	if c.Previous == nil {
		return nil
	}
	for _, member := range []string{"vpnType", "vpnGatewayGeneration"} {
		if text(c.Previous, "properties."+member) != text(c.Document, "properties."+member) {
			return fail(400, "PropertyChangeNotAllowed", "The %s of a virtual network gateway cannot change. Create another gateway.", member)
		}
	}
	before := text(c.Previous, "properties.sku.name")
	if (before == "Basic") != (sku == "Basic") || strings.HasSuffix(before, "AZ") && !strings.HasSuffix(sku, "AZ") {
		return fail(400, "PropertyChangeNotAllowed", "A gateway of the SKU %s cannot get the SKU %s. Create another gateway.", before, sku)
	}
	return nil
}

func vpnGatewayAddresses(c *Change, sku string) error {
	configs, err := c.parts().add("ipConfigurations")
	if err != nil {
		return err
	}
	needed := 1
	if isTrue(c.Document, "properties.activeActive") {
		needed = 2
	}
	if len(configs) != needed {
		return unsuitable("A gateway needs one IP configuration, and two if activeActive is true.")
	}
	bits, address := 27, "Standard"
	if sku == "Basic" {
		bits, address = 29, "Basic"
	}
	subnet := text(configs[0], "properties.subnet.id")
	for _, config := range configs {
		public := text(config, "properties.publicIPAddress.id")
		if subnet == "" || !strings.EqualFold(text(config, "properties.subnet.id"), subnet) || public == "" {
			return unsuitable("The IP configuration '%s' needs a publicIPAddress and the GatewaySubnet.", config["name"])
		}
		if err := c.publicAddress(public, address); err != nil {
			return err
		}
		if method := text(config, "properties.privateIPAllocationMethod"); method == "" {
			assign(config, "properties.privateIPAllocationMethod", "Dynamic")
		} else if method != "Dynamic" {
			return unsuitable("The privateIPAllocationMethod of a gateway must be Dynamic.")
		}
	}
	if err := c.serviceSubnet(subnet, "GatewaySubnet", bits); err != nil {
		return err
	}
	others, err := c.Referrers(subnet, vpnGatewayType)
	if err != nil {
		return err
	}
	if len(others) > 0 {
		return unsuitable("The virtual network already has the VPN gateway '%s'.", others[0]["name"])
	}
	return nil
}

// reservedASN reports the numbers that Azure and IANA reserve.
func reservedASN(asn int64) bool {
	return slices.Contains([]int64{0, 8074, 8075, 12076, 23456, 65515, 65517, 65518, 65519, 65520, 4294967295}, asn) ||
		asn >= 64496 && asn <= 64511 || asn >= 65535 && asn <= 65551
}

func localGatewayCheck(c *Change) error {
	address, host := text(c.Document, "properties.gatewayIpAddress"), text(c.Document, "properties.fqdn")
	if (address == "") == (host == "") {
		return unsuitable("A local network gateway needs either a gatewayIpAddress or an fqdn.")
	}
	if parsed, err := netip.ParseAddr(address); address != "" && (err != nil || !parsed.Is4()) || host != "" && !siteName(host, false) {
		return unsuitable("The gatewayIpAddress must be an IPv4 address, and the fqdn a host name.")
	}
	space, err := prefixes(c, "properties.localNetworkAddressSpace.addressPrefixes")
	if err != nil {
		return err
	}
	if len(space) > maxElements {
		return fail(409, "QuotaExceeded", "The simulator allows at most %d address prefixes in a local network gateway.", maxElements)
	}
	if a, b, ok := overlapping(space); ok {
		return fail(400, "NetcfgInvalidAddressSpace", "Address prefixes %s and %s overlap.", a, b)
	}
	if !present(c.Document, "properties.bgpSettings") {
		return nil
	}
	asn, _ := number(c.Document, "properties.bgpSettings.asn")
	if _, err := netip.ParseAddr(text(c.Document, "properties.bgpSettings.bgpPeeringAddress")); err != nil || reservedASN(asn) {
		return unsuitable("The bgpSettings of a local network gateway need an asn that is not reserved, and a bgpPeeringAddress.")
	}
	return nil
}

func vpnConnectionCheck(c *Change) error {
	kind := text(c.Document, "properties.connectionType")
	if kind != "IPsec" && kind != "Vnet2Vnet" {
		return refuse("Member 'properties.connectionType' must be IPsec or Vnet2Vnet; the others are not simulated.")
	}
	if method := text(c.Document, "properties.authenticationType"); method != "" && method != "PSK" {
		return refuse("Member 'properties.authenticationType' must be PSK; certificates are not stored.")
	}
	first, second, site := text(c.Document, connectionGateway), text(c.Document, "properties.virtualNetworkGateway2.id"), text(c.Document, "properties.localNetworkGateway2.id")
	if first == "" || (kind == "IPsec") != (site != "") || (kind == "Vnet2Vnet") != (second != "") || strings.EqualFold(first, second) {
		return unsuitable("A connection of the type IPsec needs virtualNetworkGateway1 and localNetworkGateway2, and one of the type Vnet2Vnet two different virtual network gateways.")
	}
	gateway, err := c.Resource(first)
	if err != nil {
		return err
	}
	if gateway["location"] != c.Document["location"] {
		return unsuitable("The connection must be in the location of the gateway '%s'.", first)
	}
	peer, err := c.Resource(site + second)
	if err != nil {
		return err
	}
	for _, end := range []map[string]any{gateway, peer} {
		if err := vpnTunnels(c, end); err != nil {
			return err
		}
	}
	if err := vpnSpaces(c, gateway, peer); err != nil {
		return err
	}
	if err := vpnProtocol(c, gateway, peer); err != nil {
		return err
	}
	if isTrue(c.Document, "properties.enableBgp") {
		own, _ := number(gateway, "properties.bgpSettings.asn")
		other, set := number(peer, "properties.bgpSettings.asn")
		if !isTrue(gateway, "properties.enableBgp") || !set || second != "" && !isTrue(peer, "properties.enableBgp") || own == other {
			return unsuitable("A connection with BGP needs BGP at both ends, with different autonomous system numbers.")
		}
	}
	for _, bound := range []struct {
		member    string
		low, high int64
	}{{"dpdTimeoutSeconds", 9, 3600}, {"routingWeight", 0, 1<<31 - 1}} {
		if err := rangeCheck(c, "properties."+bound.member, bound.low, bound.high); err != nil {
			return err
		}
	}
	// There is no tunnel, so the connection never gets another status.
	assign(c.Document, "properties.connectionStatus", "NotConnected")
	return vpnPolicies(c, gateway)
}

// vpnTunnels applies the documented number of tunnels of each SKU.
func vpnTunnels(c *Change, gateway map[string]any) error {
	if text(gateway, "type") != vpnGatewayType {
		return nil
	}
	limit := 30
	switch sku := text(gateway, "properties.sku.name"); strings.TrimSuffix(sku, "AZ") {
	case "Basic":
		limit = 10
	case "VpnGw4", "VpnGw5":
		limit = 100
	}
	others, err := c.Referrers(text(gateway, "id"), vpnConnectionType)
	if err != nil {
		return err
	}
	if len(others) >= limit {
		return fail(409, "QuotaExceeded", "The gateway '%s' can have at most %d connections.", gateway["id"], limit)
	}
	return nil
}

// vpnSpaces refuses networks with common addresses at the ends of a connection.
func vpnSpaces(c *Change, gateway, peer map[string]any) error {
	own, err := gatewaySpace(c, gateway)
	if err != nil {
		return err
	}
	other, err := prefixes(&Change{Document: peer}, "properties.localNetworkAddressSpace.addressPrefixes")
	if err == nil && text(peer, "type") == vpnGatewayType {
		other, err = gatewaySpace(c, peer)
	}
	if err != nil {
		return err
	}
	for _, a := range own {
		for _, b := range other {
			if a.Overlaps(b) {
				return unsuitable("The address prefixes %s and %s at the ends of the connection overlap.", a, b)
			}
		}
	}
	return nil
}

// gatewaySpace returns the address space of the virtual network of a gateway.
func gatewaySpace(c *Change, gateway map[string]any) ([]netip.Prefix, error) {
	for _, subnet := range collect(gateway, splitRef("properties.ipConfigurations[].properties.subnet.id")) {
		network, err := c.Resource(networkOf(subnet))
		if err != nil {
			return nil, err
		}
		return prefixes(&Change{Document: network}, "properties.addressSpace.addressPrefixes")
	}
	return nil, nil
}

// vpnProtocol applies the documented protocols of each SKU and type.
func vpnProtocol(c *Change, gateway, peer map[string]any) error {
	routes := text(gateway, "properties.vpnType") == "RouteBased"
	protocols := []string{"IKEv2", "IKEv1"}
	switch {
	case !routes:
		protocols = protocols[1:]
	case text(gateway, "properties.sku.name") == "Basic":
		protocols = protocols[:1]
	}
	protocol := text(c.Document, "properties.connectionProtocol")
	if protocol == "" {
		if protocol = text(c.Previous, "properties.connectionProtocol"); protocol == "" {
			protocol = protocols[0]
		}
		assign(c.Document, "properties.connectionProtocol", protocol)
	}
	if !slices.Contains(protocols, protocol) {
		return unsuitable("The gateway '%s' supports only %s.", gateway["id"], strings.Join(protocols, " and "))
	}
	if before := text(c.Previous, "properties.connectionProtocol"); before != "" && before != protocol {
		return fail(400, "PropertyChangeNotAllowed", "The connectionProtocol of a connection cannot change. Create another connection.")
	}
	if text(c.Document, "properties.connectionMode") != "Default" && protocol != "IKEv2" {
		return unsuitable("Member 'properties.connectionMode' applies only to the protocol IKEv2.")
	}
	if routes {
		if text(peer, "type") == vpnGatewayType && text(peer, "properties.vpnType") != "RouteBased" {
			return unsuitable("A connection between virtual networks needs route-based gateways.")
		}
		return nil
	}
	others, err := c.Referrers(text(gateway, "id"), vpnConnectionType)
	if err != nil {
		return err
	}
	if len(others) > 0 || text(c.Document, "properties.connectionType") != "IPsec" {
		return unsuitable("A policy-based gateway can have only one connection, of the type IPsec.")
	}
	return nil
}

func vpnPolicies(c *Change, gateway map[string]any) error {
	policies := objects(c.Document, splitRef("properties.ipsecPolicies[]"))
	selectors := objects(c.Document, splitRef("properties.trafficSelectorPolicies[]"))
	custom := len(policies) > 0 || len(selectors) > 0 || isTrue(c.Document, "properties.usePolicyBasedTrafficSelectors")
	if custom && text(gateway, "properties.sku.name") == "Basic" {
		return unsuitable("A gateway of the SKU Basic does not support ipsecPolicies or traffic selectors.")
	}
	if len(policies) > 1 {
		return unsuitable("A connection has at most one of the ipsecPolicies.")
	}
	for _, policy := range policies {
		seconds, _ := number(policy, "saLifeTimeSeconds")
		size, _ := number(policy, "saDataSizeKilobytes")
		encryption, integrity := text(policy, "ipsecEncryption"), text(policy, "ipsecIntegrity")
		if seconds < 300 || size < 1024 {
			return unsuitable("An IPsec policy needs a saLifeTimeSeconds of at least 300 and a saDataSizeKilobytes of at least 1024.")
		}
		if (strings.HasPrefix(encryption, "GCM") || strings.HasPrefix(integrity, "GCM")) && encryption != integrity {
			return unsuitable("An IPsec policy with GCMAES needs the same algorithm for ipsecEncryption and ipsecIntegrity.")
		}
	}
	for _, selector := range selectors {
		for _, address := range append(strings_(selector, "localAddressRanges"), strings_(selector, "remoteAddressRanges")...) {
			if _, err := netip.ParsePrefix(address); err != nil {
				return unsuitable("'%s' is not an address prefix.", address)
			}
		}
	}
	return nil
}
