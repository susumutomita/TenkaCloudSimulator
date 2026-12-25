package arm

import (
	"slices"
	"strings"
)

// Reviewed bounded specification of Azure Bastion hosts.

const bastionType = "Microsoft.Network/bastionHosts"

// bastionTiers orders the SKUs: a host can be upgraded but not downgraded.
var bastionTiers = []string{"Developer", "Basic", "Standard", "Premium"}

var bastionTypes = []*ResourceType{
	{Name: "bastionHosts", Title: "Bastion hosts", Limit: 50, NamePattern: networkName,
		Generate: map[string]any{"sku.name": "Standard"},
		Unsupported: map[string]string{
			"properties.dnsName":                       "no host answers at a name.",
			"properties.sessionRecordingConfiguration": "sessions are not simulated.",
		},
		Refs: []Ref{
			{Path: "properties.ipConfigurations[].properties.subnet.id", Type: subnetType, InUse: subnetInUse, Exclusive: subnetReserved, Dedicated: subnetReserved, Bare: true},
			{Path: "properties.ipConfigurations[].properties.publicIPAddress.id", Type: publicIPType, InUse: publicIPKept, Exclusive: publicIPUsed, Bare: true},
			{Path: "properties.virtualNetwork.id", Type: networkType, InUse: networkInUse, Bare: true},
		},
		Check: bastionCheck, Form: []string{}},
}

var bastionBindings = standard("bastionHosts", "BastionHosts_CreateOrUpdate", "BastionHosts_Get", "BastionHosts_Update", "BastionHosts_Delete", "BastionHosts_ListByResourceGroup", "BastionHosts_List", nil)

func bastionCheck(c *Change) error {
	sku := text(c.Document, "sku.name")
	tier := slices.Index(bastionTiers, sku)
	if tier < 0 {
		return refuse("Member 'sku.name' must be Developer, Basic, Standard or Premium.")
	}
	if before := text(c.Previous, "sku.name"); before != "" && tier < slices.Index(bastionTiers, before) {
		return unsuitable("A bastion host cannot be downgraded from %s to %s.", before, sku)
	}
	enabled := func(member string) bool { return isTrue(c.Document, "properties."+member) }
	for _, member := range []string{"enableShareableLink", "enableSessionRecording"} {
		if enabled(member) {
			return refuse("Member 'properties.%s' must be false: no session exists in the simulator.", member)
		}
	}
	for _, member := range []string{"disableCopyPaste", "enableFileCopy", "enableIpConnect", "enableTunneling"} {
		if enabled(member) && tier < slices.Index(bastionTiers, "Standard") {
			return unsuitable("Member 'properties.%s' needs the SKU Standard or Premium.", member)
		}
	}
	private := enabled("enablePrivateOnlyBastion")
	if private && sku != "Premium" {
		return unsuitable("A private-only bastion host needs the SKU Premium.")
	}
	if c.Previous != nil && private != (publicBastion(c.Previous) == "") && text(c.Previous, "sku.name") != "Developer" {
		return unsuitable("A bastion host cannot change between a regular and a private-only deployment.")
	}
	configs, err := c.parts().below(c.Document, "ipConfigurations", "bastionHostIpConfigurations")
	if err != nil {
		return err
	}
	if err := bastionNetwork(c, sku == "Developer", private, configs); err != nil {
		return err
	}
	units, scaled := number(c.Document, "properties.scaleUnits")
	switch {
	case sku == "Developer" && scaled:
		return unsuitable("A bastion host of the SKU Developer has no scaleUnits.")
	case sku == "Basic" && scaled && units != 2:
		return unsuitable("A bastion host of the SKU Basic has 2 scaleUnits.")
	case sku != "Developer" && !scaled:
		assign(c.Document, "properties.scaleUnits", int64(2))
	}
	return nil
}

// publicBastion returns the public IP address of a host, "" without one.
func publicBastion(document map[string]any) string {
	for _, id := range collect(document, splitRef("properties.ipConfigurations[].properties.publicIPAddress.id")) {
		return id
	}
	return ""
}

// bastionNetwork checks where a host is: the SKU Developer names a virtual
// network, the others have a subnet of their own in one.
func bastionNetwork(c *Change, developer, private bool, configs []map[string]any) error {
	network := text(c.Document, "properties.virtualNetwork.id")
	rules := objects(c.Document, splitRef("properties.networkAcls.ipRules[]"))
	if developer {
		if network == "" || len(configs) > 0 {
			return unsuitable("A bastion host of the SKU Developer needs a virtualNetwork and has no ipConfigurations.")
		}
		if err := c.near(network); err != nil {
			return err
		}
	} else {
		if network != "" || len(rules) > 0 || len(configs) != 1 {
			return unsuitable("A bastion host needs one IP configuration. Only the SKU Developer has a virtualNetwork and networkAcls.")
		}
		subnet, address := text(configs[0], "properties.subnet.id"), publicBastion(c.Document)
		if err := c.serviceSubnet(subnet, "AzureBastionSubnet", 26); err != nil {
			return err
		}
		if (address == "") != private {
			return unsuitable("A bastion host needs a publicIPAddress, unless enablePrivateOnlyBastion is true.")
		}
		if address != "" {
			if err := c.publicAddress(address, "Standard"); err != nil {
				return err
			}
		}
		if text(configs[0], "properties.privateIPAllocationMethod") == "" {
			assign(configs[0], "properties.privateIPAllocationMethod", "Dynamic")
		}
		network = networkOf(subnet)
	}
	if !strings.EqualFold(groupOf(network), groupOf(text(c.Document, "id"))) {
		return unsuitable("The bastion host and its virtual network must be in the same resource group.")
	}
	for _, used := range []string{network, network + "/subnets/AzureBastionSubnet"} {
		hosts, err := c.Referrers(used, bastionType)
		if err != nil {
			return err
		}
		if len(hosts) > 0 {
			return unsuitable("The virtual network '%s' already has the bastion host '%s'.", network, hosts[0]["name"])
		}
	}
	for _, rule := range rules {
		if !addressOrPrefix(text(rule, "addressPrefix")) {
			return unsuitable("'%s' is not an IP address or prefix.", text(rule, "addressPrefix"))
		}
	}
	return nil
}
