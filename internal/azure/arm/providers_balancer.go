package arm

import (
	"net/netip"
	"strings"
)

// Reviewed bounded specification of Azure Load Balancer and Azure NAT Gateway
// records, and the rules for the addresses that network resources use.

const (
	networkType  = "Microsoft.Network/virtualNetworks"
	subnetType   = "Microsoft.Network/virtualNetworks/subnets"
	publicIPType = "Microsoft.Network/publicIPAddresses"
	natType      = "Microsoft.Network/natGateways"
	balancerType = "Microsoft.Network/loadBalancers"

	networkInUse = "InUseVirtualNetworkCannotBeDeleted"
	subnetInUse  = "InUseSubnetCannotBeDeleted"
	publicIPUsed = "PublicIPAddressInUse"
	publicIPKept = "PublicIPAddressCannotBeDeleted"
)

var balancerTypes = []*ResourceType{
	{Name: "loadBalancers", Title: "Load balancers", Limit: 50, NamePattern: networkName,
		Generate: map[string]any{"properties.resourceGuid": "$uuid", "sku.name": "Standard", "sku.tier": "Regional"},
		Unsupported: map[string]string{
			"extendedLocation":           "edge zones are not simulated.",
			"properties.mode":            "the Advanced mode is not simulated.",
			"properties.inboundNatPools": "virtual machine scale sets are not in the catalog.",
			"properties.frontendIPConfigurations[].properties.publicIPPrefix":                                                           "public IP prefixes are not in the catalog.",
			"properties.frontendIPConfigurations[].properties.gatewayLoadBalancer":                                                      "gateway load balancers are not simulated.",
			"properties.frontendIPConfigurations[].properties.ddosSettings":                                                             "DDoS settings belong to the public IP address.",
			"properties.backendAddressPools[].properties.tunnelInterfaces":                                                              "gateway load balancers are not simulated.",
			"properties.backendAddressPools[].properties.syncMode":                                                                      "virtual machine scale sets are not in the catalog.",
			"properties.backendAddressPools[].properties.loadBalancerBackendAddresses[].properties.loadBalancerFrontendIPConfiguration": "cross-region load balancers are not simulated.",
		},
		Refs: []Ref{
			{Path: "properties.frontendIPConfigurations[].properties.publicIPAddress.id", Type: publicIPType, InUse: publicIPKept, Exclusive: publicIPUsed, Bare: true},
			{Path: "properties.frontendIPConfigurations[].properties.subnet.id", Type: subnetType, InUse: subnetInUse, Bare: true},
			{Path: "properties.backendAddressPools[].properties.virtualNetwork.id", Type: networkType, InUse: networkInUse},
			{Path: "properties.backendAddressPools[].properties.loadBalancerBackendAddresses[].properties.virtualNetwork.id", Type: networkType, InUse: networkInUse},
			{Path: "properties.backendAddressPools[].properties.loadBalancerBackendAddresses[].properties.subnet.id", Type: subnetType, InUse: subnetInUse},
		},
		Check: balancerCheck, Form: []string{}},
	{Name: "loadBalancers/frontendIPConfigurations", Title: "Load balancer frontends", Limit: maxElements, Within: "properties.frontendIPConfigurations"},
	{Name: "loadBalancers/backendAddressPools", Title: "Load balancer backend pools", Limit: maxElements, Within: "properties.backendAddressPools", Form: []string{}},
	{Name: "loadBalancers/loadBalancingRules", Title: "Load balancing rules", Limit: maxElements, Within: "properties.loadBalancingRules"},
	{Name: "loadBalancers/probes", Title: "Load balancer health probes", Limit: maxElements, Within: "properties.probes"},
	{Name: "loadBalancers/outboundRules", Title: "Load balancer outbound rules", Limit: maxElements, Within: "properties.outboundRules"},
	{Name: "loadBalancers/inboundNatRules", Title: "Load balancer inbound NAT rules", Limit: maxElements, Within: "properties.inboundNatRules",
		Form: []string{"properties.frontendIPConfiguration.id", "properties.protocol", "properties.frontendPort", "properties.backendPort"}},
	{Name: "natGateways", Title: "NAT gateways", Limit: 50, NamePattern: networkName,
		Generate: map[string]any{"properties.resourceGuid": "$uuid", "sku.name": "Standard", "properties.idleTimeoutInMinutes": int64(4)},
		Unsupported: map[string]string{
			"properties.publicIpAddressesV6":  "a Standard NAT gateway has IPv4 addresses only.",
			"properties.publicIpPrefixes":     "public IP prefixes are not in the catalog.",
			"properties.publicIpPrefixesV6":   "public IP prefixes are not in the catalog.",
			"properties.sourceVirtualNetwork": "it belongs to the StandardV2 SKU, which is not simulated.",
			"properties.nat64":                "it belongs to the StandardV2 SKU, which is not simulated.",
			"properties.serviceGateway":       "service gateways are not in the catalog.",
		},
		Refs:    []Ref{{Path: "properties.publicIpAddresses[].id", Type: publicIPType, InUse: publicIPKept, Exclusive: publicIPUsed}},
		Derived: map[string]Derive{"properties.subnets": referring(subnetType)},
		Check:   natCheck, Form: []string{"properties.idleTimeoutInMinutes"}, Defaults: map[string]any{"properties.idleTimeoutInMinutes": int64(4)}},
}

var balancerBindings = append(append(
	standard("loadBalancers", "LoadBalancers_CreateOrUpdate", "LoadBalancers_Get", "LoadBalancers_UpdateTags", "LoadBalancers_Delete", "LoadBalancers_List", "LoadBalancers_ListAll", nil),
	Binding{Operation: "LoadBalancerFrontendIPConfigurations_Get", Kind: Get, Type: "loadBalancers/frontendIPConfigurations"},
	Binding{Operation: "LoadBalancerFrontendIPConfigurations_List", Kind: List, Type: "loadBalancers/frontendIPConfigurations"},
	Binding{Operation: "LoadBalancerBackendAddressPools_CreateOrUpdate", Kind: Put, Type: "loadBalancers/backendAddressPools"},
	Binding{Operation: "LoadBalancerBackendAddressPools_Get", Kind: Get, Type: "loadBalancers/backendAddressPools"},
	Binding{Operation: "LoadBalancerBackendAddressPools_Delete", Kind: Delete, Type: "loadBalancers/backendAddressPools"},
	Binding{Operation: "LoadBalancerBackendAddressPools_List", Kind: List, Type: "loadBalancers/backendAddressPools"},
	Binding{Operation: "LoadBalancerLoadBalancingRules_Get", Kind: Get, Type: "loadBalancers/loadBalancingRules"},
	Binding{Operation: "LoadBalancerLoadBalancingRules_List", Kind: List, Type: "loadBalancers/loadBalancingRules"},
	Binding{Operation: "LoadBalancerProbes_Get", Kind: Get, Type: "loadBalancers/probes"},
	Binding{Operation: "LoadBalancerProbes_List", Kind: List, Type: "loadBalancers/probes"},
	Binding{Operation: "LoadBalancerOutboundRules_Get", Kind: Get, Type: "loadBalancers/outboundRules"},
	Binding{Operation: "LoadBalancerOutboundRules_List", Kind: List, Type: "loadBalancers/outboundRules"},
	Binding{Operation: "InboundNatRules_CreateOrUpdate", Kind: Put, Type: "loadBalancers/inboundNatRules"},
	Binding{Operation: "InboundNatRules_Get", Kind: Get, Type: "loadBalancers/inboundNatRules"},
	Binding{Operation: "InboundNatRules_Delete", Kind: Delete, Type: "loadBalancers/inboundNatRules"},
	Binding{Operation: "InboundNatRules_List", Kind: List, Type: "loadBalancers/inboundNatRules"}),
	standard("natGateways", "NatGateways_CreateOrUpdate", "NatGateways_Get", "NatGateways_UpdateTags", "NatGateways_Delete", "NatGateways_List", "NatGateways_ListAll", nil)...)

func unsuitable(format string, args ...any) error {
	return fail(400, "InvalidRequestFormat", format, args...)
}

// publicAddress checks the SKU and region of a public IP address that Refs
// has found.
func (c *Change) publicAddress(id string, skus ...string) error {
	address, err := c.Resource(id)
	if err != nil {
		return err
	}
	if !equalsAny(text(address, "sku.name"), skus...) {
		return unsuitable("The public IP address '%s' must have the SKU %s.", id, strings.Join(skus, " or "))
	}
	if address["location"] != c.Document["location"] {
		return unsuitable("The public IP address '%s' must be in the location '%s'.", id, c.Document["location"])
	}
	return nil
}

// networkOf returns the ID of the virtual network of a subnet.
func networkOf(subnet string) string {
	if at := strings.LastIndex(strings.ToLower(subnet), "/subnets/"); at >= 0 {
		return subnet[:at]
	}
	return subnet
}

// near requires the virtual network of a subnet to be in the location of the
// resource.
func (c *Change) near(subnet string) error {
	network, err := c.Resource(networkOf(subnet))
	if err != nil {
		return err
	}
	if location := text(c.Document, "location"); location != "" && network["location"] != location {
		return unsuitable("The virtual network of the subnet '%s' must be in the location '%s'.", subnet, location)
	}
	return nil
}

// serviceSubnet checks a subnet that a service needs for itself: it has a
// fixed name and at most the given prefix length.
func (c *Change) serviceSubnet(id, name string, bits int) error {
	if !strings.EqualFold(lastSegment(id), name) {
		return unsuitable("The subnet '%s' must have the name %s.", id, name)
	}
	if err := c.near(id); err != nil {
		return err
	}
	subnet, err := c.Resource(id)
	if err != nil {
		return err
	}
	list, err := subnetPrefixes(subnet)
	if err != nil {
		return err
	}
	for _, prefix := range list {
		if prefix.Addr().Is4() && prefix.Bits() > bits {
			return unsuitable("The subnet %s must be a /%d or larger.", name, bits)
		}
	}
	return nil
}

// sharedSubnet checks the subnet of a resource that is none of the services
// for which Azure reserves the name of a subnet.
func (c *Change) sharedSubnet(id string) error {
	if id == "" {
		return unsuitable("The resource needs a subnet.")
	}
	if equalsAny(lastSegment(id), "GatewaySubnet", "AzureBastionSubnet", "AzureFirewallSubnet", "AzureFirewallManagementSubnet") {
		return unsuitable("The subnet '%s' can only be used by the service that it is named after.", id)
	}
	return c.near(id)
}

// privateAddress checks the subnet of an IP configuration, and a static
// address in it. A dynamic address stays absent, because none is allocated.
func (c *Change) privateAddress(config map[string]any) error {
	id := text(config, "properties.subnet.id")
	if err := c.sharedSubnet(id); err != nil {
		return err
	}
	if text(config, "properties.privateIPAllocationMethod") == "" {
		assign(config, "properties.privateIPAllocationMethod", "Dynamic")
	}
	written := text(config, "properties.privateIPAddress")
	static := text(config, "properties.privateIPAllocationMethod") == "Static"
	if static != (written != "") {
		return unsuitable("The IP configuration '%s' needs a privateIPAddress exactly when the allocation method is Static.", config["name"])
	}
	if !static {
		return nil
	}
	subnet, err := c.Resource(id)
	if err != nil {
		return err
	}
	list, err := subnetPrefixes(subnet)
	if err != nil {
		return err
	}
	address, err := netip.ParseAddr(written)
	if err != nil || !assignable(list, address) {
		return fail(400, "PrivateIPAddressNotInSubnet", "The private address '%s' is not an address that can be assigned in the subnet '%s'.", written, id)
	}
	return c.addressFree(id, address)
}

// staticHolders are the members of each type with static private addresses.
var staticHolders = map[string]string{
	balancerType:    "properties.frontendIPConfigurations[].properties",
	gatewayType:     "properties.frontendIPConfigurations[].properties",
	linkServiceType: "properties.ipConfigurations[].properties",
}

// addressFree takes a static address of a subnet for one IP configuration.
func (c *Change) addressFree(subnet string, address netip.Addr) error {
	type place struct {
		subnet  string
		address netip.Addr
	}
	if c.taken == nil {
		c.taken = map[any]string{}
	}
	// The subnets of a resource are in one virtual network, so this reads the
	// others once.
	if network := strings.ToLower(networkOf(subnet)); c.taken[network] == "" {
		c.taken[network] = network
		for _, resourceType := range sortedKeys(staticHolders) {
			others, err := c.Users(network, resourceType)
			if err != nil {
				return err
			}
			for _, other := range others {
				for _, holder := range objects(other, splitRef(staticHolders[resourceType])) {
					if held, err := netip.ParseAddr(text(holder, "privateIPAddress")); err == nil {
						c.taken[place{strings.ToLower(text(holder, "subnet.id")), held}] = text(other, "id")
					}
				}
			}
		}
	}
	at := place{strings.ToLower(subnet), address}
	if owner := c.taken[at]; owner != "" {
		return fail(400, "PrivateIPAddressIsAllocated", "The private address '%s' of the subnet '%s' is already allocated to '%s'.", address, subnet, owner)
	}
	c.taken[at] = c.Name
	return nil
}

// assignable reports whether an address is in a prefix and is not one of the
// first four and the last, which Azure reserves in each subnet.
func assignable(list []netip.Prefix, address netip.Addr) bool {
	for _, prefix := range list {
		if !prefix.Contains(address) {
			continue
		}
		reserved := prefix.Addr()
		for range 4 {
			if reserved == address {
				return false
			}
			reserved = reserved.Next()
		}
		next := address.Next()
		return next.IsValid() && prefix.Contains(next)
	}
	return false
}

func (c *Change) within(config map[string]any, dotted string, low, high int64) error {
	if n, ok := number(config, dotted); ok && (n < low || n > high) {
		return unsuitable("Member '%s' of '%s' must be between %d and %d.", dotted, config["name"], low, high)
	}
	return nil
}

func balancerCheck(c *Change) error {
	if !equalsAny(text(c.Document, "sku.name"), "Standard") {
		return refuse("Member 'sku.name' must be Standard: Azure retired the Basic SKU, and the others are not simulated.")
	}
	if !equalsAny(text(c.Document, "sku.tier"), "Regional") {
		return refuse("Member 'sku.tier' must be Regional; cross-region load balancers are not simulated.")
	}
	p := c.parts()
	frontends, err := p.add("frontendIPConfigurations", "loadBalancingRules", "inboundNatRules", "outboundRules", "inboundNatPools")
	if err != nil {
		return err
	}
	network, err := balancerFrontends(c, frontends)
	if err != nil {
		return err
	}
	pools, err := p.add("backendAddressPools", "loadBalancingRules", "inboundNatRules", "outboundRules", "outboundRule", "backendIPConfigurations")
	if err != nil {
		return err
	}
	if err := balancerPools(c, pools, network); err != nil {
		return err
	}
	probes, err := p.add("probes", "loadBalancingRules")
	if err != nil {
		return err
	}
	for _, probe := range probes {
		if err := balancerProbe(c, probe); err != nil {
			return err
		}
	}
	ports := &frontendPorts{}
	if err := balancerRules(c, p, ports, network != ""); err != nil {
		return err
	}
	if err := inboundRules(c, p, ports); err != nil {
		return err
	}
	return outboundRules(c, p, network != "")
}

// balancerFrontends returns the virtual network of an internal load balancer,
// "" for a public one.
func balancerFrontends(c *Change, frontends []map[string]any) (string, error) {
	network, public := "", false
	for _, frontend := range frontends {
		address, subnet := text(frontend, "properties.publicIPAddress.id"), text(frontend, "properties.subnet.id")
		if (address == "") == (subnet == "") {
			return "", unsuitable("The frontend '%s' needs either a publicIPAddress or a subnet.", frontend["name"])
		}
		if address != "" {
			public = true
			if err := c.publicAddress(address, "Standard"); err != nil {
				return "", err
			}
			continue
		}
		if err := c.privateAddress(frontend); err != nil {
			return "", err
		}
		if of := networkOf(subnet); network == "" {
			network = of
		} else if !strings.EqualFold(network, of) {
			return "", unsuitable("The frontends of a load balancer must be in one virtual network.")
		}
	}
	if public && network != "" {
		return "", unsuitable("A load balancer has either public or internal frontends.")
	}
	if scope := text(c.Document, "properties.scope"); scope != "" && len(frontends) > 0 && (scope == "Private") != (network != "") {
		return "", unsuitable("Member 'properties.scope' does not match the frontends.")
	}
	return network, nil
}

// backendNetwork returns the ID of the virtual network of one backend address.
func backendNetwork(pool, backend map[string]any) string {
	if own := text(backend, "properties.virtualNetwork.id"); own != "" {
		return own
	}
	if subnet := text(backend, "properties.subnet.id"); subnet != "" {
		return networkOf(subnet)
	}
	return text(pool, "properties.virtualNetwork.id")
}

// backendsInside refuses an address space of a virtual network that leaves out
// a backend address of a load balancer.
func backendsInside(c *Change, space []netip.Prefix) error {
	network := text(c.Document, "id")
	for _, find := range []func(string, string) ([]map[string]any, error){c.Referrers, c.Users} {
		balancers, err := find(network, balancerType)
		if err != nil {
			return err
		}
		for _, balancer := range balancers {
			for _, pool := range objects(balancer, splitRef("properties.backendAddressPools[]")) {
				for _, backend := range objects(pool, splitRef("properties.loadBalancerBackendAddresses[]")) {
					address, err := netip.ParseAddr(text(backend, "properties.ipAddress"))
					if err == nil && strings.EqualFold(network, backendNetwork(pool, backend)) && !contained(space, netip.PrefixFrom(address, address.BitLen())) {
						return unsuitable("The backend address %s of the load balancer '%s' would lie outside the new address space.", address, balancer["name"])
					}
				}
			}
		}
	}
	return nil
}

func balancerPools(c *Change, pools []map[string]any, network string) error {
	var space []netip.Prefix
	for _, pool := range pools {
		shared := text(pool, "properties.virtualNetwork.id")
		names, addresses := map[string]bool{}, map[netip.Addr]bool{}
		for _, backend := range objects(pool, splitRef("properties.loadBalancerBackendAddresses[]")) {
			own := backendNetwork(pool, backend)
			address, err := netip.ParseAddr(text(backend, "properties.ipAddress"))
			label := strings.ToLower(text(backend, "name"))
			if err != nil || own == "" || label == "" || names[label] || addresses[address] {
				return unsuitable("Each backend address of '%s' needs a unique name, a unique IP address and a virtual network.", pool["name"])
			}
			names[label], addresses[address] = true, true
			if network == "" {
				network = own
			}
			if shared != "" && !strings.EqualFold(shared, own) || !strings.EqualFold(network, own) {
				return unsuitable("The backend addresses of a load balancer must be in one virtual network, that of its internal frontends.")
			}
			if space == nil { // one network, so once is enough
				target, err := c.Resource(network)
				if err != nil {
					return err
				}
				if space, err = prefixes(&Change{Document: target}, "properties.addressSpace.addressPrefixes"); err != nil {
					return err
				}
			}
			if !contained(space, netip.PrefixFrom(address, address.BitLen())) {
				return unsuitable("The backend address %s is not in the address space of its virtual network.", address)
			}
		}
	}
	return nil
}

func balancerProbe(c *Change, probe map[string]any) error {
	path := text(probe, "properties.requestPath")
	if http := text(probe, "properties.protocol") != "Tcp"; http != strings.HasPrefix(path, "/") || !http && path != "" {
		return unsuitable("The probe '%s' needs a requestPath that starts with '/' for Http and Https, and none for Tcp.", probe["name"])
	}
	for _, bound := range []struct {
		member    string
		low, high int64
	}{{"port", 1, 65535}, {"intervalInSeconds", 5, 1<<31 - 1}, {"numberOfProbes", 1, 1<<31 - 1}, {"probeThreshold", 1, 100}} {
		if err := c.within(probe, "properties."+bound.member, bound.low, bound.high); err != nil {
			return err
		}
	}
	return nil
}

// frontendPorts refuses two rules for the same port of a frontend.
type frontendPorts struct{ taken []portRange }

type portRange struct {
	frontend, protocol string
	low, high          int64
}

func (f *frontendPorts) take(rule, frontend map[string]any, low, high int64) error {
	next := portRange{frontend["id"].(string), text(rule, "properties.protocol"), low, high}
	for _, other := range f.taken {
		if other.frontend == next.frontend && (other.protocol == next.protocol || other.protocol == "All" || next.protocol == "All") && other.low <= high && low <= other.high {
			return fail(400, "FrontendPortInUse", "The rule '%s' uses a port of '%s' that another rule already uses.", rule["name"], frontend["name"])
		}
	}
	f.taken = append(f.taken, next)
	return nil
}

func ruleDefaults(rule map[string]any, members ...string) {
	for _, member := range members {
		if !present(rule, "properties."+member) {
			assign(rule, "properties."+member, false)
		}
	}
	if !present(rule, "properties.idleTimeoutInMinutes") {
		assign(rule, "properties.idleTimeoutInMinutes", int64(4))
	}
}

func balancerRules(c *Change, p *parts, ports *frontendPorts, internal bool) error {
	rules, err := p.add("loadBalancingRules")
	if err != nil {
		return err
	}
	for _, rule := range rules {
		frontend, err := p.target(rule, "frontendIPConfiguration", "frontendIPConfigurations")
		if err != nil {
			return err
		}
		if frontend == nil {
			return unsuitable("The rule '%s' needs a frontendIPConfiguration.", rule["name"])
		}
		link(frontend, "loadBalancingRules", rule)
		if err := rulePools(p, rule); err != nil {
			return err
		}
		probe, err := p.target(rule, "probe", "probes")
		if err != nil {
			return err
		}
		link(probe, "loadBalancingRules", rule)
		low, _ := number(rule, "properties.frontendPort")
		to, _ := number(rule, "properties.backendPort")
		every := text(rule, "properties.protocol") == "All"
		if every != (low == 0) || every != (to == 0) || every && !internal {
			return unsuitable("The rule '%s' needs a frontendPort and a backendPort. Only a rule of an internal load balancer for the protocol All has port 0 for both.", rule["name"])
		}
		high := low
		if every {
			high = 65535
		}
		if err := c.within(rule, "properties.frontendPort", 0, 65534); err != nil {
			return err
		}
		if err := c.within(rule, "properties.backendPort", 0, 65535); err != nil {
			return err
		}
		if err := c.within(rule, "properties.idleTimeoutInMinutes", 4, 100); err != nil {
			return err
		}
		if err := ports.take(rule, frontend, low, high); err != nil {
			return err
		}
		ruleDefaults(rule, "enableFloatingIP", "enableTcpReset", "disableOutboundSnat")
		if text(rule, "properties.loadDistribution") == "" {
			assign(rule, "properties.loadDistribution", "Default")
		}
	}
	return nil
}

// rulePools keeps the single pool and the list of pools of a rule the same.
func rulePools(p *parts, rule map[string]any) error {
	single, err := p.target(rule, "backendAddressPool", "backendAddressPools")
	if err != nil {
		return err
	}
	pools, err := p.targets(rule, "backendAddressPools", "backendAddressPools")
	if err != nil {
		return err
	}
	if len(pools) > 1 || len(pools) == 1 && single != nil && pools[0]["id"] != single["id"] {
		return unsuitable("The rule '%s' can have only one backend pool.", rule["name"])
	}
	if len(pools) == 1 {
		single = pools[0]
	}
	if single != nil {
		assign(rule, "properties.backendAddressPool", map[string]any{"id": single["id"]})
		assign(rule, "properties.backendAddressPools", []any{map[string]any{"id": single["id"]}})
		link(single, "loadBalancingRules", rule)
	}
	return nil
}

func inboundRules(c *Change, p *parts, ports *frontendPorts) error {
	rules, err := p.add("inboundNatRules")
	if err != nil {
		return err
	}
	for _, rule := range rules {
		frontend, err := p.target(rule, "frontendIPConfiguration", "frontendIPConfigurations")
		if err != nil {
			return err
		}
		pool, err := p.target(rule, "backendAddressPool", "backendAddressPools")
		if err != nil {
			return err
		}
		if _, ok := number(rule, "properties.backendPort"); frontend == nil || !ok || !equalsAny(text(rule, "properties.protocol"), "Tcp", "Udp") {
			return unsuitable("The inbound NAT rule '%s' needs a frontendIPConfiguration, a backendPort and the protocol Tcp or Udp.", rule["name"])
		}
		link(frontend, "inboundNatRules", rule)
		link(pool, "inboundNatRules", rule)
		port, single := number(rule, "properties.frontendPort")
		low, from := number(rule, "properties.frontendPortRangeStart")
		high, until := number(rule, "properties.frontendPortRangeEnd")
		// Azure shows frontendPort 0 in a rule with a range.
		if port == 0 {
			single = false
		}
		if single == (pool != nil) || from != (pool != nil) || until != (pool != nil) || low > high {
			return unsuitable("The inbound NAT rule '%s' needs either a frontendPort, or a backendAddressPool with frontendPortRangeStart and frontendPortRangeEnd.", rule["name"])
		}
		if single {
			low, high = port, port
		}
		if low < 1 || high > 65534 {
			return unsuitable("The frontend ports of '%s' must be between 1 and 65534.", rule["name"])
		}
		if err := c.within(rule, "properties.backendPort", 1, 65535); err != nil {
			return err
		}
		if err := c.within(rule, "properties.idleTimeoutInMinutes", 4, 100); err != nil {
			return err
		}
		if err := ports.take(rule, frontend, low, high); err != nil {
			return err
		}
		ruleDefaults(rule, "enableFloatingIP", "enableTcpReset")
	}
	return nil
}

func outboundRules(c *Change, p *parts, internal bool) error {
	rules, err := p.add("outboundRules")
	if err != nil {
		return err
	}
	for _, rule := range rules {
		pool, err := p.target(rule, "backendAddressPool", "backendAddressPools")
		if err != nil {
			return err
		}
		frontends, err := p.targets(rule, "frontendIPConfigurations", "frontendIPConfigurations")
		if err != nil {
			return err
		}
		if len(frontends) == 0 || internal {
			return unsuitable("The outbound rule '%s' needs at least one public frontend.", rule["name"])
		}
		link(pool, "outboundRules", rule)
		if err := c.within(rule, "properties.idleTimeoutInMinutes", 4, 120); err != nil {
			return err
		}
		if ports, ok := number(rule, "properties.allocatedOutboundPorts"); ok && (ports < 0 || ports > 64000*int64(len(frontends)) || ports%8 != 0) {
			return unsuitable("The allocatedOutboundPorts of '%s' must be a multiple of 8, and at most 64,000 for each frontend.", rule["name"])
		}
		for _, frontend := range frontends {
			link(frontend, "outboundRules", rule)
			for _, id := range collect(frontend, splitRef("properties.loadBalancingRules[].id")) {
				if disabled, _ := lookup(p.byID[strings.ToLower(id)], "properties.disableOutboundSnat"); disabled != true {
					return fail(400, "LoadBalancingRuleMustDisableSNATSinceSameFrontendIPConfigurationIsReferencedByOutboundRule",
						"The load balancing rule '%s' must set disableOutboundSnat, because the outbound rule '%s' uses the same frontend.", id, rule["name"])
				}
			}
		}
		if !present(rule, "properties.idleTimeoutInMinutes") {
			assign(rule, "properties.idleTimeoutInMinutes", int64(4))
		}
	}
	return nil
}

func natCheck(c *Change) error {
	if !equalsAny(text(c.Document, "sku.name"), "Standard") {
		return refuse("Member 'sku.name' must be Standard; the StandardV2 SKU is not simulated.")
	}
	if len(strings_(c.Document, "zones")) > 1 {
		return unsuitable("A Standard NAT gateway is in at most one availability zone.")
	}
	if err := rangeCheck(c, "properties.idleTimeoutInMinutes", 4, 120); err != nil {
		return err
	}
	addresses := collect(c.Document, splitRef("properties.publicIpAddresses[].id"))
	if len(addresses) > 16 {
		return unsuitable("A NAT gateway has at most 16 public IP addresses.")
	}
	for _, id := range addresses {
		if err := c.publicAddress(id, "Standard"); err != nil {
			return err
		}
		address, err := c.Resource(id)
		if err != nil {
			return err
		}
		if text(address, "properties.publicIPAddressVersion") != "IPv4" {
			return unsuitable("The public IP address '%s' of a Standard NAT gateway must be IPv4.", id)
		}
	}
	return nil
}

// subnetNATCheck applies the rules for the NAT gateway of a subnet.
func subnetNATCheck(c *Change) error {
	id := text(c.Document, "properties.natGateway.id")
	if id == "" {
		return nil
	}
	if strings.EqualFold(c.Name, "GatewaySubnet") {
		return unsuitable("The subnet GatewaySubnet cannot use a NAT gateway.")
	}
	gateway, err := c.Resource(id)
	if err != nil {
		return err
	}
	if gateway["location"] != c.Parent["location"] {
		return unsuitable("The NAT gateway '%s' must be in the location of the virtual network.", id)
	}
	others, err := c.Referrers(id, subnetType)
	if err != nil {
		return err
	}
	for _, other := range others {
		if !strings.EqualFold(networkOf(text(other, "id")), text(c.Parent, "id")) {
			return unsuitable("The NAT gateway '%s' already serves subnets of another virtual network.", id)
		}
	}
	return nil
}
