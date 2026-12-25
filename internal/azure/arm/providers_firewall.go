package arm

import (
	"net/netip"
	"strconv"
	"strings"
)

// Reviewed bounded specification of Azure Firewall, the firewall policies that
// Firewall Manager manages, IP groups and DDoS protection plans.

const (
	firewallType       = "Microsoft.Network/azureFirewalls"
	firewallPolicyType = "Microsoft.Network/firewallPolicies"
	ruleGroupType      = "Microsoft.Network/firewallPolicies/ruleCollectionGroups"
	ipGroupType        = "Microsoft.Network/ipGroups"
	ddosPlanType       = "Microsoft.Network/ddosProtectionPlans"

	ddosPlanInUse       = "InUseDdosProtectionPlanCannotBeDeleted"
	firewallPolicyInUse = "InUseFirewallPolicyCannotBeDeleted"
	ipGroupInUse        = "InUseIpGroupCannotBeDeleted"
)

var firewallTypes = []*ResourceType{
	{Name: "azureFirewalls", Title: "Firewalls", Limit: 50, NamePattern: networkName,
		Generate: map[string]any{"properties.sku.name": "AZFW_VNet", "properties.sku.tier": initially{"Standard"}},
		Unsupported: map[string]string{
			"extendedLocation":                      "edge zones are not simulated.",
			"properties.applicationRuleCollections": "write the rules in a firewall policy.",
			"properties.networkRuleCollections":     "write the rules in a firewall policy.",
			"properties.natRuleCollections":         "write the rules in a firewall policy.",
			"properties.threatIntelMode":            "write the settings in a firewall policy.",
			"properties.additionalProperties":       "write the settings in a firewall policy.",
			"properties.virtualHub":                 "Virtual WAN is not in the catalog.",
			"properties.hubIPAddresses":             "Virtual WAN is not in the catalog.",
			"properties.aiSecurityAddOn":            "the AI security add-on is not simulated.",
		},
		Refs: []Ref{
			{Path: "properties.ipConfigurations[].properties.subnet.id", Type: subnetType, InUse: subnetInUse, Exclusive: subnetReserved, Dedicated: subnetReserved, Bare: true},
			{Path: "properties.ipConfigurations[].properties.publicIPAddress.id", Type: publicIPType, InUse: publicIPKept, Exclusive: publicIPUsed, Bare: true},
			{Path: "properties.managementIpConfiguration.properties.subnet.id", Type: subnetType, InUse: subnetInUse, Exclusive: subnetReserved, Dedicated: subnetReserved, Bare: true},
			{Path: "properties.managementIpConfiguration.properties.publicIPAddress.id", Type: publicIPType, InUse: publicIPKept, Exclusive: publicIPUsed, Bare: true},
			{Path: "properties.firewallPolicy.id", Type: firewallPolicyType, InUse: firewallPolicyInUse, Bare: true},
		},
		Check: firewallCheck, Form: []string{}},
	{Name: "firewallPolicies", Title: "Firewall policies", Limit: 50, NamePattern: networkName,
		Generate: map[string]any{"properties.sku.tier": initially{"Standard"}, "properties.threatIntelMode": "Alert"},
		Unsupported: map[string]string{
			"properties.insights":           "Log Analytics does not receive data in the simulator.",
			"properties.transportSecurity":  "TLS inspection needs a certificate, which is not stored.",
			"properties.explicitProxy":      "the explicit proxy is not simulated.",
			"properties.intrusionDetection": "the signatures for intrusion detection are not simulated.",
		},
		Refs: []Ref{{Path: "properties.basePolicy.id", Type: firewallPolicyType, InUse: firewallPolicyInUse, Bare: true}},
		Derived: map[string]Derive{"properties.ruleCollectionGroups": containing(ruleGroupType), "properties.firewalls": referring(firewallType),
			"properties.childPolicies": referring(firewallPolicyType)},
		Check: firewallPolicyCheck, Form: []string{"properties.sku.tier", "properties.threatIntelMode"},
		Defaults: map[string]any{"properties.sku.tier": "Standard", "properties.threatIntelMode": "Alert"}},
	{Name: "firewallPolicies/ruleCollectionGroups", Title: "Rule collection groups", Limit: 50, NamePattern: networkName,
		Unsupported: map[string]string{
			"properties.ruleCollections[].rules[].sourceKubeSelectorGroups": "Kubernetes selector groups are not in the catalog.",
			"properties.ruleCollections[].rules[].httpHeadersToInsert":      "TLS inspection is not simulated.",
		},
		Refs: []Ref{
			{Path: "properties.ruleCollections[].rules[].sourceIpGroups[]", Type: ipGroupType, InUse: ipGroupInUse},
			{Path: "properties.ruleCollections[].rules[].destinationIpGroups[]", Type: ipGroupType, InUse: ipGroupInUse},
		},
		Check: ruleGroupCheck, Form: []string{"properties.priority"}, Defaults: map[string]any{"properties.priority": int64(1000)}},
	{Name: "ipGroups", Title: "IP groups", Limit: 50, NamePattern: networkName,
		Derived: map[string]Derive{"properties.firewallPolicies": parentsReferring(ruleGroupType)},
		Check:   ipGroupCheck, Form: []string{"properties.ipAddresses"}, Defaults: map[string]any{"properties.ipAddresses": []any{"10.0.0.0/24"}}},
	{Name: "ddosProtectionPlans", Title: "DDoS protection plans", Limit: 50, NamePattern: networkName,
		Generate: map[string]any{"properties.resourceGuid": "$uuid"},
		Derived:  map[string]Derive{"properties.virtualNetworks": referring(networkType), "properties.publicIPAddresses": referring(publicIPType)},
		Form:     []string{}},
}

var firewallBindings = append(append(append(append(
	standard("azureFirewalls", "AzureFirewalls_CreateOrUpdate", "AzureFirewalls_Get", "AzureFirewalls_UpdateTags", "AzureFirewalls_Delete", "AzureFirewalls_List", "AzureFirewalls_ListAll", nil),
	standard("firewallPolicies", "FirewallPolicies_CreateOrUpdate", "FirewallPolicies_Get", "FirewallPolicies_UpdateTags", "FirewallPolicies_Delete", "FirewallPolicies_List", "FirewallPolicies_ListAll", nil)...),
	Binding{Operation: "FirewallPolicyRuleCollectionGroups_CreateOrUpdate", Kind: Put, Type: "firewallPolicies/ruleCollectionGroups"},
	Binding{Operation: "FirewallPolicyRuleCollectionGroups_Get", Kind: Get, Type: "firewallPolicies/ruleCollectionGroups"},
	Binding{Operation: "FirewallPolicyRuleCollectionGroups_Delete", Kind: Delete, Type: "firewallPolicies/ruleCollectionGroups"},
	Binding{Operation: "FirewallPolicyRuleCollectionGroups_List", Kind: List, Type: "firewallPolicies/ruleCollectionGroups"}),
	standard("ipGroups", "IpGroups_CreateOrUpdate", "IpGroups_Get", "IpGroups_UpdateGroups", "IpGroups_Delete", "IpGroups_ListByResourceGroup", "IpGroups_List", nil)...),
	standard("ddosProtectionPlans", "DdosProtectionPlans_CreateOrUpdate", "DdosProtectionPlans_Get", "DdosProtectionPlans_UpdateTags", "DdosProtectionPlans_Delete", "DdosProtectionPlans_ListByResourceGroup", "DdosProtectionPlans_List", nil)...)

// policySupports reports whether a policy of a tier works with a firewall of
// another tier: a Standard policy works with a Premium firewall.
func policySupports(policy, firewall string) bool {
	return policy == firewall || policy == "Standard" && firewall == "Premium"
}

func firewallCheck(c *Change) error {
	if text(c.Document, "properties.sku.name") != "AZFW_VNet" {
		return refuse("Member 'properties.sku.name' must be AZFW_VNet; a firewall in a Virtual WAN hub is not simulated.")
	}
	tier := text(c.Document, "properties.sku.tier")
	p := c.parts()
	configs, err := p.below(c.Document, "ipConfigurations", "azureFirewallIpConfigurations")
	if err != nil {
		return err
	}
	management, managed := lookup(c.Document, "properties.managementIpConfiguration")
	network := ""
	for _, config := range configs {
		subnet := text(config, "properties.subnet.id")
		if subnet == "" {
			continue
		}
		if network != "" {
			return unsuitable("Only one IP configuration of a firewall has a subnet.")
		}
		network = networkOf(subnet)
		if err := c.serviceSubnet(subnet, "AzureFirewallSubnet", 26); err != nil {
			return err
		}
	}
	if len(configs) > 0 && network == "" {
		return unsuitable("One IP configuration of a firewall needs the subnet AzureFirewallSubnet.")
	}
	if managed {
		config := management.(map[string]any)
		if err := p.named(c.Document, config, "azureFirewallIpConfigurations"); err != nil {
			return err
		}
		subnet := text(config, "properties.subnet.id")
		if text(config, "properties.publicIPAddress.id") == "" || !strings.EqualFold(networkOf(subnet), network) {
			return unsuitable("The managementIpConfiguration needs a publicIPAddress, and a subnet in the virtual network of the firewall.")
		}
		if err := c.serviceSubnet(subnet, "AzureFirewallManagementSubnet", 26); err != nil {
			return err
		}
		configs = append(configs, config)
	} else if tier == "Basic" {
		return unsuitable("A firewall of the tier Basic needs a managementIpConfiguration.")
	}
	// A network in another group could be deleted without this firewall.
	if group := text(c.Document, "id"); network != "" && !strings.EqualFold(groupOf(network), groupOf(group)) {
		return unsuitable("The firewall and its virtual network must be in the same resource group.")
	}
	for _, config := range configs {
		address := text(config, "properties.publicIPAddress.id")
		if address == "" {
			if !managed || text(config, "properties.subnet.id") == "" {
				return unsuitable("The IP configuration '%s' needs a publicIPAddress.", config["name"])
			}
			continue
		}
		if err := c.publicAddress(address, "Standard"); err != nil {
			return err
		}
	}
	low, _ := number(c.Document, "properties.autoscaleConfiguration.minCapacity")
	if high, ok := number(c.Document, "properties.autoscaleConfiguration.maxCapacity"); ok && high < low {
		return unsuitable("The maxCapacity of the autoscaleConfiguration must not be below its minCapacity.")
	}
	id := text(c.Document, "properties.firewallPolicy.id")
	if id == "" {
		return nil
	}
	policy, err := c.Resource(id)
	if err != nil {
		return err
	}
	if !policySupports(text(policy, "properties.sku.tier"), tier) {
		return unsuitable("The firewall policy '%s' of the tier %s does not work with a firewall of the tier %s.", id, text(policy, "properties.sku.tier"), tier)
	}
	return nil
}

// groupOf returns the ID of the resource group of a resource.
func groupOf(id string) string {
	if parts := strings.SplitN(id, "/", 6); len(parts) == 6 {
		return strings.Join(parts[:5], "/")
	}
	return id
}

func firewallPolicyCheck(c *Change) error {
	tier := text(c.Document, "properties.sku.tier")
	if c.Previous != nil && text(c.Previous, "properties.sku.tier") != tier {
		firewalls, err := c.Referrers(text(c.Document, "id"), firewallType)
		if err != nil {
			return err
		}
		for _, firewall := range firewalls {
			if !policySupports(tier, text(firewall, "properties.sku.tier")) {
				return unsuitable("The tier %s does not work with the firewall '%s'.", tier, firewall["id"])
			}
		}
		for _, group := range c.Children["firewallPolicies/ruleCollectionGroups"] {
			if err := tierAllows(tier, group); err != nil {
				return err
			}
		}
	}
	if tier == "Basic" && (text(c.Document, "properties.threatIntelMode") == "Deny" || present(c.Document, "properties.dnsSettings")) {
		return unsuitable("A policy of the tier Basic has no DNS settings, and threat intelligence only alerts.")
	}
	for _, server := range strings_(c.Document, "properties.dnsSettings.servers") {
		if _, err := netip.ParseAddr(server); err != nil {
			return unsuitable("The DNS server '%s' is not an IP address.", server)
		}
	}
	for _, address := range strings_(c.Document, "properties.threatIntelWhitelist.ipAddresses") {
		if !addressText(address) {
			return unsuitable("'%s' is not an IP address, prefix or range.", address)
		}
	}
	for _, address := range strings_(c.Document, "properties.snat.privateRanges") {
		if address != "IANAPrivateRanges" && !addressText(address) {
			return unsuitable("'%s' is not an IP address, prefix or range.", address)
		}
	}
	// The policies above this one were all written without a loop, so only this
	// policy can close one.
	for base := text(c.Document, "properties.basePolicy.id"); base != ""; {
		if strings.EqualFold(base, text(c.Document, "id")) {
			return unsuitable("The policy '%s' cannot be its own base policy.", c.Name)
		}
		above, err := c.Resource(base)
		if err != nil {
			return err
		}
		base = text(above, "properties.basePolicy.id")
	}
	return nil
}

// addressText reports whether a text is an IP address, a prefix, or a range such
// as 10.2.0.0-10.2.0.31.
func addressText(value string) bool {
	first, last, isRange := strings.Cut(value, "-")
	if !isRange {
		return addressOrPrefix(value)
	}
	low, err := netip.ParseAddr(first)
	if err != nil {
		return false
	}
	high, err := netip.ParseAddr(last)
	return err == nil && low.BitLen() == high.BitLen() && !high.Less(low)
}

func ipGroupCheck(c *Change) error {
	for _, address := range strings_(c.Document, "properties.ipAddresses") {
		if !addressText(address) {
			return unsuitable("'%s' is not an IP address, prefix or range.", address)
		}
	}
	return nil
}

func ruleGroupCheck(c *Change) error {
	priority, ok := number(c.Document, "properties.priority")
	if !ok {
		return unsuitable("A rule collection group needs a priority.")
	}
	for _, other := range c.Siblings {
		if same, _ := number(other, "properties.priority"); same == priority {
			return unsuitable("The rule collection group '%s' already has the priority %d.", other["name"], priority)
		}
	}
	names, priorities := map[string]bool{}, map[int64]bool{}
	for _, collection := range objects(c.Document, splitRef("properties.ruleCollections[]")) {
		label := text(collection, "name")
		at, ok := number(collection, "priority")
		if len(label) > 80 || !networkName.MatchString(label) || names[strings.ToLower(label)] || !ok || priorities[at] {
			return unsuitable("Each rule collection needs a unique valid name and a unique priority.")
		}
		names[strings.ToLower(label)], priorities[at] = true, true
		if err := firewallRules(collection); err != nil {
			return err
		}
	}
	return tierAllows(text(c.Parent, "properties.sku.tier"), c.Document)
}

// tierAllows checks the members of rules that only some tiers have.
func tierAllows(tier string, group map[string]any) error {
	for _, rule := range objects(group, splitRef("properties.ruleCollections[].rules[]")) {
		if len(strings_(rule, "targetUrls")) > 0 && tier != "Premium" {
			return unsuitable("The rule '%s' filters URLs, which needs a policy of the tier Premium.", rule["name"])
		}
		if len(strings_(rule, "webCategories")) > 0 && tier == "Basic" {
			return unsuitable("The rule '%s' uses web categories, which a policy of the tier Basic does not have.", rule["name"])
		}
	}
	return nil
}

func firewallRules(collection map[string]any) error {
	label, action := text(collection, "name"), text(collection, "action.type")
	nat := text(collection, "ruleCollectionType") == "FirewallPolicyNatRuleCollection"
	if nat && action != "DNAT" || !nat && !equalsAny(action, "Allow", "Deny") {
		return unsuitable("The rule collection '%s' needs the action DNAT for NAT rules, and Allow or Deny for others.", label)
	}
	kind, names := "", map[string]bool{}
	for _, rule := range objects(collection, splitRef("rules[]")) {
		name := text(rule, "name")
		if name == "" || names[strings.ToLower(name)] {
			return unsuitable("Each rule of '%s' needs a unique name.", label)
		}
		names[strings.ToLower(name)] = true
		if kind == "" {
			kind = text(rule, "ruleType")
		}
		if text(rule, "ruleType") != kind || (kind == "NatRule") != nat {
			return unsuitable("The rules of '%s' must have one type, and it must be NatRule exactly in a NAT rule collection.", label)
		}
		if len(strings_(rule, "sourceAddresses")) == 0 && len(strings_(rule, "sourceIpGroups")) == 0 && len(strings_(rule, "sourceGeoLocations")) == 0 {
			return unsuitable("The rule '%s' needs a source.", name)
		}
		for _, address := range strings_(rule, "sourceAddresses") {
			if address != "*" && !addressText(address) {
				return unsuitable("The source '%s' of the rule '%s' is not '*', an IP address, a prefix or a range.", address, name)
			}
		}
		var err error
		switch kind {
		case "ApplicationRule":
			err = applicationRule(rule, name)
		case "NetworkRule":
			err = networkRule(rule, name)
		default:
			err = natRule(rule, name)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func applicationRule(rule map[string]any, name string) error {
	if terminate, _ := lookup(rule, "terminateTLS"); terminate == true {
		return refuse("The rule '%s' cannot set terminateTLS: TLS inspection is not simulated.", name)
	}
	named := len(strings_(rule, "targetFqdns")) + len(strings_(rule, "targetUrls")) + len(strings_(rule, "webCategories"))
	tags := len(strings_(rule, "fqdnTags"))
	if (named == 0) == (tags == 0) {
		return unsuitable("The application rule '%s' needs either fqdnTags, or targetFqdns, targetUrls or webCategories.", name)
	}
	if protocols := objects(rule, splitRef("protocols[]")); len(protocols) == 0 && tags == 0 {
		return unsuitable("The application rule '%s' needs a protocol.", name)
	}
	return nil
}

func networkRule(rule map[string]any, name string) error {
	targets := len(strings_(rule, "destinationAddresses")) + len(strings_(rule, "destinationIpGroups")) + len(strings_(rule, "destinationFqdns")) + len(strings_(rule, "destinationGeoLocations"))
	if ports := strings_(rule, "destinationPorts"); targets == 0 || len(ports) == 0 || len(strings_(rule, "ipProtocols")) == 0 {
		return unsuitable("The network rule '%s' needs a destination, destinationPorts and ipProtocols.", name)
	} else {
		for _, port := range ports {
			if port != "*" && !portRangeText(port) {
				return unsuitable("The destination port '%s' of the rule '%s' is not '*', a port or a range of ports.", port, name)
			}
		}
	}
	return nil
}

func natRule(rule map[string]any, name string) error {
	address, host := text(rule, "translatedAddress"), text(rule, "translatedFqdn")
	ports := strings_(rule, "destinationPorts")
	if (address == "") == (host == "") || len(strings_(rule, "destinationAddresses")) != 1 || len(ports) != 1 || !portRangeText(ports[0]) || strings.Contains(text(rule, "translatedPort"), "-") || !portRangeText(text(rule, "translatedPort")) {
		return unsuitable("The NAT rule '%s' needs one destination address, one destination port, a translatedPort and either a translatedAddress or a translatedFqdn.", name)
	}
	if _, err := netip.ParseAddr(address); address != "" && err != nil {
		return unsuitable("The translatedAddress '%s' of the rule '%s' is not an IP address.", address, name)
	}
	protocols := strings_(rule, "ipProtocols")
	for _, protocol := range protocols {
		if !equalsAny(protocol, "TCP", "UDP") {
			return unsuitable("The NAT rule '%s' can only have the protocols TCP and UDP.", name)
		}
	}
	if len(protocols) == 0 {
		return unsuitable("The NAT rule '%s' needs ipProtocols.", name)
	}
	return nil
}

// portRangeText reports whether a text is a port or a range such as 80-90.
func portRangeText(value string) bool {
	first, last, isRange := strings.Cut(value, "-")
	low, err := strconv.ParseUint(first, 10, 16)
	if err != nil || low == 0 {
		return false
	}
	if !isRange {
		return true
	}
	high, err := strconv.ParseUint(last, 10, 16)
	return err == nil && high >= low
}
