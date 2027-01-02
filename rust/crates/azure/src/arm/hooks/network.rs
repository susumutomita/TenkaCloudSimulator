//! Virtual networks, subnets, security groups and public IP addresses, with
//! the rules that all network resources share.
use super::{
    Change, Check, Taken,
    balancer::{BALANCER, backends_inside, subnet_nat},
    gateway::GATEWAY,
    private_link::{LINK_SERVICE, subnet_link},
};
use crate::arm::{
    Failure, Result,
    elements::{at, network_name},
    fail, refuse,
    related::Derive,
    value::{
        any_of, assign, between, flag, items, lookup, objects, present, same, steps, text, texts,
        whole,
    },
};
use serde_json::{Value, json};
use std::{collections::BTreeSet, net::IpAddr};
use tenka_sim_rules::{
    azure::network::{Prefix, assignable, contained, is_address, overlapping},
    policy::lower,
};

pub(super) const SUBNET: &str = "Microsoft.Network/virtualNetworks/subnets";

pub(super) fn rule(name: &str) -> Option<Check> {
    Some(match name {
        "virtualNetworks" => network,
        "virtualNetworks/subnets" => subnet,
        "networkSecurityGroups" => security_group,
        "publicIPAddresses" => public_address,
        _ => return None,
    })
}

const HOLDERS: &[&str] = &[
    "frontendIPConfigurations",
    "ipConfigurations",
    "managementIpConfiguration",
];

pub(super) fn derived(kind: &str, member: &str) -> Option<Derive> {
    Some(match (kind, member) {
        ("virtualNetworks/subnets", "ipConfigurations") => Derive::Users(HOLDERS),
        ("virtualNetworks/subnets", "applicationGatewayIPConfigurations") => {
            Derive::Users(&["gatewayIPConfigurations"])
        }
        ("virtualNetworks/subnets", "privateEndpoints") => {
            Derive::SomeReferring("Microsoft.Network/privateEndpoints")
        }
        ("publicIPAddresses", "ipConfiguration") => Derive::User(HOLDERS),
        ("publicIPAddresses", "natGateway") => Derive::Owner("Microsoft.Network/natGateways"),
        _ => return None,
    })
}

/// A request that does not fit the other settings or resources.
pub(super) fn unsuitable(message: impl Into<String>) -> Failure {
    fail(400, "InvalidRequestFormat", message)
}

pub(super) fn prefix(text: &str) -> Result<Prefix> {
    Prefix::network(text).ok_or_else(|| {
        fail(
            400,
            "InvalidAddressPrefixFormat",
            format!("Address prefix '{text}' is not a valid CIDR network prefix."),
        )
    })
}

/// The prefixes in the list at a dotted path.
pub(super) fn prefixes(document: &Value, path: &str) -> Result<Vec<Prefix>> {
    texts(document, path).into_iter().map(prefix).collect()
}

/// The address space of a virtual network.
pub(super) fn space(network: &Value) -> Result<Vec<Prefix>> {
    prefixes(network, "properties.addressSpace.addressPrefixes")
}

pub(super) fn subnet_prefixes(subnet: &Value) -> Result<Vec<Prefix>> {
    let mut list = prefixes(subnet, "properties.addressPrefixes")?;
    let single = text(subnet, "properties.addressPrefix");
    if !single.is_empty() {
        list.push(prefix(single)?);
    }
    Ok(list)
}

/// The ID of the virtual network of a subnet.
pub(super) fn network_of(subnet: &str) -> &str {
    // The IDs of the catalog are ASCII up to the names, and a name keeps its
    // length in lower case, so the place is the same in both texts.
    lower(subnet)
        .rfind("/subnets/")
        .and_then(|end| subnet.get(..end))
        .unwrap_or(subnet)
}

/// The last segment of an ID.
pub(super) fn last(id: &str) -> &str {
    id.rsplit('/').next().unwrap_or_default()
}

/// The quoted name of an element or resource in an error.
pub(super) fn named(element: &Value) -> &str {
    text(element, "name")
}

impl Change<'_> {
    /// Check the SKU and location of a public IP address that exists.
    pub fn public_ip(&self, id: &str, skus: &[&str]) -> Result<()> {
        let address = self.resource(id)?;
        if !any_of(text(&address, "sku.name"), skus) {
            return Err(unsuitable(format!(
                "The public IP address '{id}' must have the SKU {}.",
                skus.join(" or ")
            )));
        }
        if address["location"] != self.document["location"] {
            return Err(unsuitable(format!(
                "The public IP address '{id}' must be in the location '{}'.",
                self.text("location")
            )));
        }
        Ok(())
    }

    /// The virtual network of a subnet has to be in the location of the
    /// resource.
    pub fn near(&self, subnet: &str) -> Result<()> {
        let network = self.resource(network_of(subnet))?;
        let location = self.text("location");
        if !location.is_empty() && text(&network, "location") != location {
            return Err(unsuitable(format!(
                "The virtual network of the subnet '{subnet}' must be in the location '{location}'."
            )));
        }
        Ok(())
    }

    /// Check a subnet that a service needs for itself: it has a fixed name and
    /// at most the given prefix length.
    pub fn service_subnet(&self, id: &str, name: &str, bits: u8) -> Result<()> {
        if !same(last(id), name) {
            return Err(unsuitable(format!(
                "The subnet '{id}' must have the name {name}."
            )));
        }
        self.near(id)?;
        if subnet_prefixes(&self.resource(id)?)?
            .iter()
            .any(|p| p.is_ipv4() && p.bits > bits)
        {
            return Err(unsuitable(format!(
                "The subnet {name} must be a /{bits} or larger."
            )));
        }
        Ok(())
    }

    /// Check the subnet of a resource that is none of the services for which
    /// Azure reserves the name of a subnet.
    pub fn shared_subnet(&self, id: &str) -> Result<()> {
        if id.is_empty() {
            return Err(unsuitable("The resource needs a subnet."));
        }
        if any_of(
            last(id),
            &[
                "GatewaySubnet",
                "AzureBastionSubnet",
                "AzureFirewallSubnet",
                "AzureFirewallManagementSubnet",
            ],
        ) {
            return Err(unsuitable(format!(
                "The subnet '{id}' can only be used by the service that it is named after."
            )));
        }
        self.near(id)
    }

    /// Check the subnet of the IP configuration at a place, and a static
    /// address in it. A dynamic address stays absent, as none is allocated.
    pub fn private_address(&mut self, place: &str) -> Result<()> {
        let config = at(self.document, place).clone();
        let id = text(&config, "properties.subnet.id");
        self.shared_subnet(id)?;
        let method = text(&config, "properties.privateIPAllocationMethod");
        if method.is_empty() {
            let config = crate::arm::elements::at_mut(self.document, place)?;
            assign(config, "properties.privateIPAllocationMethod", "Dynamic");
        }
        let written = text(&config, "properties.privateIPAddress");
        let fixed = method == "Static";
        if fixed == written.is_empty() {
            return Err(unsuitable(format!(
                "The IP configuration '{}' needs a privateIPAddress exactly when the allocation method is Static.",
                named(&config)
            )));
        }
        if !fixed {
            return Ok(());
        }
        let subnet = subnet_prefixes(&self.resource(id)?)?;
        let address = written
            .parse()
            .ok()
            .filter(|address| assignable(&subnet, *address))
            .ok_or_else(|| {
                fail(
                    400,
                    "PrivateIPAddressNotInSubnet",
                    format!(
                        "The private address '{written}' is not an address that can be assigned in the subnet '{id}'."
                    ),
                )
            })?;
        self.address_free(id, address)
    }

    /// Take a static address of a subnet for one IP configuration.
    fn address_free(&mut self, subnet: &str, address: IpAddr) -> Result<()> {
        // The subnets of a resource are in one virtual network, so this reads
        // the others once.
        let network = lower(network_of(subnet));
        let mut taken = self.taken.take().unwrap_or_default();
        if taken.networks.insert(network.clone()) {
            self.addresses_of(&network, &mut taken)?;
        }
        let owner = taken
            .addresses
            .insert((lower(subnet), address), self.name.to_owned());
        self.taken = Some(taken);
        match owner {
            None => Ok(()),
            Some(owner) => Err(fail(
                400,
                "PrivateIPAddressIsAllocated",
                format!(
                    "The private address '{address}' of the subnet '{subnet}' is already allocated to '{owner}'."
                ),
            )),
        }
    }

    /// The static private addresses of the other resources in a network.
    fn addresses_of(&self, network: &str, taken: &mut Taken) -> Result<()> {
        for (kind, holders) in [
            (GATEWAY, "properties.frontendIPConfigurations[].properties"),
            (BALANCER, "properties.frontendIPConfigurations[].properties"),
            (LINK_SERVICE, "properties.ipConfigurations[].properties"),
        ] {
            for other in self.users(network, kind)? {
                for holder in objects(&other, &steps(holders)) {
                    if let Ok(address) = text(holder, "privateIPAddress").parse() {
                        taken.addresses.insert(
                            (lower(text(holder, "subnet.id")), address),
                            text(&other, "id").to_owned(),
                        );
                    }
                }
            }
        }
        Ok(())
    }
}

/// Refuse an integer member of an element outside of the range.
pub(super) fn within(element: &Value, path: &str, low: i64, high: i64) -> Result<()> {
    if whole(element, path).is_some_and(|n| n < low || n > high) {
        return Err(unsuitable(format!(
            "Member '{path}' of '{}' must be between {low} and {high}.",
            named(element)
        )));
    }
    Ok(())
}

fn network(c: &mut Change<'_>) -> Result<()> {
    let space = space(c.document)?;
    if space.is_empty() {
        return Err(fail(
            400,
            "InvalidAddressSpace",
            "The virtual network needs at least one address prefix in properties.addressSpace.addressPrefixes.",
        ));
    }
    if let Some((a, b)) = overlapping(&space) {
        return Err(fail(
            400,
            "NetcfgInvalidAddressSpace",
            format!("Address prefixes {a} and {b} overlap."),
        ));
    }
    if flag(c.document, "properties.enableDdosProtection", true)
        && c.text("properties.ddosProtectionPlan.id").is_empty()
    {
        return Err(unsuitable(
            "Member 'properties.enableDdosProtection' needs a ddosProtectionPlan.",
        ));
    }
    if let Some(server) = texts(c.document, "properties.dhcpOptions.dnsServers")
        .into_iter()
        .find(|server| !is_address(server))
    {
        return Err(refuse(format!(
            "DNS server '{server}' is not an IP address."
        )));
    }
    for subnet in c
        .children
        .get("virtualNetworks/subnets")
        .into_iter()
        .flatten()
    {
        for p in subnet_prefixes(subnet).unwrap_or_default() {
            if !contained(&space, p) {
                return Err(fail(
                    400,
                    "NetcfgSubnetRangeOutsideVnet",
                    format!(
                        "Subnet '{}' prefix {p} would lie outside the new address space.",
                        named(subnet)
                    ),
                ));
            }
        }
    }
    if c.creating() {
        return Ok(());
    }
    backends_inside(c, &space)
}

fn subnet(c: &mut Change<'_>) -> Result<()> {
    let list = subnet_prefixes(c.document)?;
    if !c.creating() && subnet_prefixes(c.previous).unwrap_or_default() != list {
        c.unused(fail(
            400,
            "InUsePrefixCannotBeDeleted",
            format!(
                "The address prefixes of the subnet '{}' cannot change while other resources use it.",
                c.name
            ),
        ))?;
    }
    if list.is_empty()
        || !c.text("properties.addressPrefix").is_empty()
            && !texts(c.document, "properties.addressPrefixes").is_empty()
    {
        return Err(unsuitable(
            "Specify exactly one of properties.addressPrefix or properties.addressPrefixes.",
        ));
    }
    let outer = space(c.parent).unwrap_or_default();
    if let Some(p) = list.iter().find(|p| !contained(&outer, **p)) {
        return Err(fail(
            400,
            "NetcfgSubnetRangeOutsideVnet",
            format!("Subnet prefix {p} is not within the virtual network address space."),
        ));
    }
    if let Some((a, b)) = overlapping(&list) {
        return Err(fail(
            400,
            "NetcfgInvalidSubnet",
            format!("Subnet prefixes {a} and {b} overlap."),
        ));
    }
    for sibling in &c.siblings {
        let others = subnet_prefixes(sibling).unwrap_or_default();
        for p in &list {
            if let Some(o) = others.iter().find(|o| p.overlaps(o)) {
                return Err(fail(
                    400,
                    "NetcfgSubnetRangesOverlap",
                    format!(
                        "Subnet prefix {p} overlaps subnet '{}' ({o}).",
                        named(sibling)
                    ),
                ));
            }
        }
    }
    if let Some(group) = lookup(c.document, "properties.networkSecurityGroup") {
        if group.as_object().is_none_or(|g| g.len() != 1) || group["id"].is_null() {
            return Err(refuse(
                "properties.networkSecurityGroup must contain only the id of an existing network security group.",
            ));
        }
        if same(c.name, "GatewaySubnet") {
            return Err(unsuitable(
                "The subnet GatewaySubnet cannot use a network security group.",
            ));
        }
    }
    subnet_link(c)?;
    subnet_nat(c)
}

fn security_group(c: &mut Change<'_>) -> Result<()> {
    let id = c.text("id").to_owned();
    let (mut names, mut priorities) = (BTreeSet::new(), BTreeSet::new());
    for rule in items(c.document, "properties.securityRules") {
        let name = text(rule, "name");
        if !network_name(name) || !names.insert(lower(name)) {
            return Err(fail(
                400,
                "SecurityRuleNameInvalid",
                "Each security rule needs a unique valid name.",
            ));
        }
        for member in [
            "properties.sourceApplicationSecurityGroups",
            "properties.destinationApplicationSecurityGroups",
        ] {
            if present(rule, member) {
                return Err(refuse(format!(
                    "Security rule member '{member}' is not supported: application security groups are not in the catalog."
                )));
            }
        }
        let priority = whole(rule, "properties.priority")
            .filter(|p| (100..=4096).contains(p))
            .ok_or_else(|| {
                fail(
                    400,
                    "SecurityRuleInvalidPriority",
                    format!("Security rule '{name}' needs a priority between 100 and 4096."),
                )
            })?;
        if !priorities.insert((lower(text(rule, "properties.direction")), priority)) {
            return Err(fail(
                400,
                "SecurityRuleConflict",
                format!("Security rule '{name}' reuses priority {priority} in its direction."),
            ));
        }
    }
    let rules = c
        .document
        .pointer_mut("/properties/securityRules")
        .and_then(Value::as_array_mut);
    for rule in rules.into_iter().flatten() {
        rule["id"] = json!(format!("{id}/securityRules/{}", named(rule)));
        if rule["properties"].is_object() {
            rule["properties"]["provisioningState"] = json!("Succeeded");
        }
    }
    Ok(())
}

fn public_address(c: &mut Change<'_>) -> Result<()> {
    let default = |c: &mut Change<'_>, path: &str, value: &str| {
        if c.text(path).is_empty() {
            assign(c.document, path, value);
        }
    };
    default(c, "sku.name", "Standard");
    let basic = same(c.text("sku.name"), "Basic");
    let method = "properties.publicIPAllocationMethod";
    default(c, method, if basic { "Dynamic" } else { "Static" });
    if !basic && !same(c.text(method), "Static") {
        return Err(fail(
            400,
            "StandardSkuPublicIPAddressCannotBeDynamic",
            "Standard SKU public IP addresses must use Static allocation.",
        ));
    }
    default(c, "properties.publicIPAddressVersion", "IPv4");
    default(c, "sku.tier", "Regional");
    let protected = c.text("properties.ddosSettings.protectionMode") == "Enabled";
    if protected && !same(c.text("sku.name"), "Standard") {
        return Err(unsuitable(
            "DDoS IP Protection needs a public IP address of the Standard SKU.",
        ));
    }
    if !protected
        && !c
            .text("properties.ddosSettings.ddosProtectionPlan.id")
            .is_empty()
    {
        return Err(unsuitable(
            "Member 'properties.ddosSettings.ddosProtectionPlan' needs the protectionMode Enabled.",
        ));
    }
    for member in ["sku.name", "properties.publicIPAddressVersion"] {
        if !c.creating() && !same(text(c.previous, member), c.text(member)) {
            c.unused(unsuitable(format!(
                "Member '{member}' of the public IP address '{}' cannot change while another resource uses it.",
                c.name
            )))?;
        }
    }
    between(c.document, "properties.idleTimeoutInMinutes", 4, 30)
}
