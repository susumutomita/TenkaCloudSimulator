//! Azure Firewall, its policies, IP groups and DDoS protection plans.
use super::{
    Change, Check,
    network::{named, network_of, unsuitable},
};
use crate::arm::{
    Result,
    elements::{Parts, at, network_name},
    refuse,
    related::Derive,
    value::{any_of, flag, objects, present, same, steps, text, texts, whole},
};
use serde_json::Value;
use std::collections::BTreeSet;
use tenka_sim_rules::{
    azure::{
        gateway::policy_supports,
        network::{address_text, is_address, port_range},
    },
    policy::lower,
};

const FIREWALL: &str = "Microsoft.Network/azureFirewalls";
const POLICY: &str = "Microsoft.Network/firewallPolicies";
const RULE_GROUP: &str = "Microsoft.Network/firewallPolicies/ruleCollectionGroups";

pub(super) fn rule(name: &str) -> Option<Check> {
    Some(match name {
        "azureFirewalls" => firewall,
        "firewallPolicies" => policy,
        "firewallPolicies/ruleCollectionGroups" => rule_group,
        "ipGroups" => ip_group,
        _ => return None,
    })
}

pub(super) fn derived(kind: &str, member: &str) -> Option<Derive> {
    Some(match (kind, member) {
        ("firewallPolicies", "ruleCollectionGroups") => Derive::Containing(RULE_GROUP),
        ("firewallPolicies", "firewalls") => Derive::Referring(FIREWALL),
        ("firewallPolicies", "childPolicies") => Derive::Referring(POLICY),
        ("ipGroups", "firewallPolicies") => Derive::ParentsReferring(RULE_GROUP),
        ("ddosProtectionPlans", "virtualNetworks") => {
            Derive::Referring("Microsoft.Network/virtualNetworks")
        }
        ("ddosProtectionPlans", "publicIPAddresses") => {
            Derive::Referring("Microsoft.Network/publicIPAddresses")
        }
        _ => return None,
    })
}

/// The ID of the resource group of a resource.
fn group_of(id: &str) -> &str {
    id.match_indices('/')
        .nth(4)
        .map_or(id, |(end, _)| &id[..end])
}

fn firewall(c: &mut Change<'_>) -> Result<()> {
    const COLLECTION: &str = "azureFirewallIpConfigurations";
    const MANAGEMENT: &str = "/properties/managementIpConfiguration";
    if c.text("properties.sku.name") != "AZFW_VNet" {
        return Err(refuse(
            "Member 'properties.sku.name' must be AZFW_VNet; a firewall in a Virtual WAN hub is not simulated.",
        ));
    }
    let tier = c.text("properties.sku.tier").to_owned();
    let mut parts = Parts::default();
    let mut configs = parts.below(c.document, "", "ipConfigurations", COLLECTION, &[])?;
    let managed = c.document.pointer(MANAGEMENT).is_some();
    let mut network = "";
    for place in &configs {
        let subnet = text(at(c.document, place), "properties.subnet.id");
        if subnet.is_empty() {
            continue;
        }
        if !network.is_empty() {
            return Err(unsuitable(
                "Only one IP configuration of a firewall has a subnet.",
            ));
        }
        network = network_of(subnet);
        c.service_subnet(subnet, "AzureFirewallSubnet", 26)?;
    }
    if !configs.is_empty() && network.is_empty() {
        return Err(unsuitable(
            "One IP configuration of a firewall needs the subnet AzureFirewallSubnet.",
        ));
    }
    let network = network.to_owned();
    if managed {
        parts.named(c.document, "", MANAGEMENT, COLLECTION)?;
        let config = at(c.document, MANAGEMENT);
        let subnet = text(config, "properties.subnet.id");
        if text(config, "properties.publicIPAddress.id").is_empty()
            || !same(network_of(subnet), &network)
        {
            return Err(unsuitable(
                "The managementIpConfiguration needs a publicIPAddress, and a subnet in the virtual network of the firewall.",
            ));
        }
        c.service_subnet(subnet, "AzureFirewallManagementSubnet", 26)?;
        configs.push(MANAGEMENT.into());
    } else if tier == "Basic" {
        return Err(unsuitable(
            "A firewall of the tier Basic needs a managementIpConfiguration.",
        ));
    }
    // A network in another group could be deleted without this firewall.
    if !network.is_empty() && !same(group_of(&network), group_of(c.text("id"))) {
        return Err(unsuitable(
            "The firewall and its virtual network must be in the same resource group.",
        ));
    }
    for place in &configs {
        let config = at(c.document, place);
        let address = text(config, "properties.publicIPAddress.id");
        if !address.is_empty() {
            c.public_ip(address, &["Standard"])?;
        } else if !managed || text(config, "properties.subnet.id").is_empty() {
            return Err(unsuitable(format!(
                "The IP configuration '{}' needs a publicIPAddress.",
                named(config)
            )));
        }
    }
    let low = whole(c.document, "properties.autoscaleConfiguration.minCapacity");
    if whole(c.document, "properties.autoscaleConfiguration.maxCapacity")
        .is_some_and(|high| high < low.unwrap_or_default())
    {
        return Err(unsuitable(
            "The maxCapacity of the autoscaleConfiguration must not be below its minCapacity.",
        ));
    }
    let id = c.text("properties.firewallPolicy.id");
    if id.is_empty() {
        return Ok(());
    }
    let policy = c.resource(id)?;
    let other = text(&policy, "properties.sku.tier");
    if !policy_supports(other, &tier) {
        return Err(unsuitable(format!(
            "The firewall policy '{id}' of the tier {other} does not work with a firewall of the tier {tier}."
        )));
    }
    Ok(())
}

/// Refuse the first text that is no address, prefix or range.
fn all_addresses<'a>(list: impl IntoIterator<Item = &'a str>) -> Result<()> {
    match list.into_iter().find(|address| !address_text(address)) {
        Some(address) => Err(unsuitable(format!(
            "'{address}' is not an IP address, prefix or range."
        ))),
        None => Ok(()),
    }
}

fn policy(c: &mut Change<'_>) -> Result<()> {
    let tier = c.text("properties.sku.tier");
    if !c.creating() && text(c.previous, "properties.sku.tier") != tier {
        if let Some(firewall) = c
            .referrers(c.text("id"), FIREWALL)?
            .iter()
            .find(|firewall| !policy_supports(tier, text(firewall, "properties.sku.tier")))
        {
            return Err(unsuitable(format!(
                "The tier {tier} does not work with the firewall '{}'.",
                text(firewall, "id")
            )));
        }
        for group in c
            .children
            .get("firewallPolicies/ruleCollectionGroups")
            .into_iter()
            .flatten()
        {
            tier_allows(tier, group)?;
        }
    }
    if tier == "Basic"
        && (c.text("properties.threatIntelMode") == "Deny"
            || present(c.document, "properties.dnsSettings"))
    {
        return Err(unsuitable(
            "A policy of the tier Basic has no DNS settings, and threat intelligence only alerts.",
        ));
    }
    if let Some(server) = texts(c.document, "properties.dnsSettings.servers")
        .into_iter()
        .find(|server| !is_address(server))
    {
        return Err(unsuitable(format!(
            "The DNS server '{server}' is not an IP address."
        )));
    }
    all_addresses(texts(
        c.document,
        "properties.threatIntelWhitelist.ipAddresses",
    ))?;
    all_addresses(
        texts(c.document, "properties.snat.privateRanges")
            .into_iter()
            .filter(|range| *range != "IANAPrivateRanges"),
    )?;
    let mut seen = BTreeSet::from([lower(c.text("id"))]);
    let mut base = c.text("properties.basePolicy.id").to_owned();
    while !base.is_empty() {
        if !seen.insert(lower(&base)) {
            return Err(unsuitable(format!(
                "The policy '{}' cannot be its own base policy.",
                c.name
            )));
        }
        base = text(&c.resource(&base)?, "properties.basePolicy.id").to_owned();
    }
    Ok(())
}

fn ip_group(c: &mut Change<'_>) -> Result<()> {
    all_addresses(texts(c.document, "properties.ipAddresses"))
}

fn rule_group(c: &mut Change<'_>) -> Result<()> {
    let Some(priority) = whole(c.document, "properties.priority") else {
        return Err(unsuitable("A rule collection group needs a priority."));
    };
    if let Some(other) = c
        .siblings
        .iter()
        .find(|other| whole(other, "properties.priority").unwrap_or_default() == priority)
    {
        return Err(unsuitable(format!(
            "The rule collection group '{}' already has the priority {priority}.",
            named(other)
        )));
    }
    let (mut names, mut priorities) = (BTreeSet::new(), BTreeSet::new());
    for collection in objects(c.document, &steps("properties.ruleCollections[]")) {
        let name = named(collection);
        if !network_name(name)
            || !names.insert(lower(name))
            || whole(collection, "priority").is_none_or(|priority| !priorities.insert(priority))
        {
            return Err(unsuitable(
                "Each rule collection needs a unique valid name and a unique priority.",
            ));
        }
        rule_collection(collection)?;
    }
    tier_allows(text(c.parent, "properties.sku.tier"), c.document)
}

/// Check the members of rules that only some tiers have.
fn tier_allows(tier: &str, group: &Value) -> Result<()> {
    for rule in objects(group, &steps("properties.ruleCollections[].rules[]")) {
        if !texts(rule, "targetUrls").is_empty() && tier != "Premium" {
            return Err(unsuitable(format!(
                "The rule '{}' filters URLs, which needs a policy of the tier Premium.",
                named(rule)
            )));
        }
        if !texts(rule, "webCategories").is_empty() && tier == "Basic" {
            return Err(unsuitable(format!(
                "The rule '{}' uses web categories, which a policy of the tier Basic does not have.",
                named(rule)
            )));
        }
    }
    Ok(())
}

/// How many texts the lists of a rule have together.
fn count(rule: &Value, lists: &[&str]) -> usize {
    lists.iter().map(|list| texts(rule, list).len()).sum()
}

fn rule_collection(collection: &Value) -> Result<()> {
    let label = named(collection);
    let action = text(collection, "action.type");
    let nat = text(collection, "ruleCollectionType") == "FirewallPolicyNatRuleCollection";
    let actions: &[&str] = if nat { &["DNAT"] } else { &["Allow", "Deny"] };
    if !any_of(action, actions) {
        return Err(unsuitable(format!(
            "The rule collection '{label}' needs the action DNAT for NAT rules, and Allow or Deny for others."
        )));
    }
    let (mut kind, mut names) = ("", BTreeSet::new());
    for rule in objects(collection, &steps("rules[]")) {
        let name = named(rule);
        if name.is_empty() || !names.insert(lower(name)) {
            return Err(unsuitable(format!(
                "Each rule of '{label}' needs a unique name."
            )));
        }
        let own = text(rule, "ruleType");
        if kind.is_empty() {
            kind = own;
        }
        if own != kind || (kind == "NatRule") != nat {
            return Err(unsuitable(format!(
                "The rules of '{label}' must have one type, and it must be NatRule exactly in a NAT rule collection."
            )));
        }
        let sources = ["sourceAddresses", "sourceIpGroups", "sourceGeoLocations"];
        if count(rule, &sources) == 0 {
            return Err(unsuitable(format!("The rule '{name}' needs a source.")));
        }
        if let Some(address) = texts(rule, "sourceAddresses")
            .into_iter()
            .find(|address| *address != "*" && !address_text(address))
        {
            return Err(unsuitable(format!(
                "The source '{address}' of the rule '{name}' is not '*', an IP address, a prefix or a range."
            )));
        }
        match kind {
            "ApplicationRule" => application_rule(rule)?,
            "NetworkRule" => network_rule(rule)?,
            _ => nat_rule(rule)?,
        }
    }
    Ok(())
}

fn application_rule(rule: &Value) -> Result<()> {
    let name = named(rule);
    if flag(rule, "terminateTLS", true) {
        return Err(refuse(format!(
            "The rule '{name}' cannot set terminateTLS: TLS inspection is not simulated."
        )));
    }
    let tags = count(rule, &["fqdnTags"]);
    let targets = count(rule, &["targetFqdns", "targetUrls", "webCategories"]);
    if (targets == 0) == (tags == 0) {
        return Err(unsuitable(format!(
            "The application rule '{name}' needs either fqdnTags, or targetFqdns, targetUrls or webCategories."
        )));
    }
    if tags == 0 && objects(rule, &steps("protocols[]")).is_empty() {
        return Err(unsuitable(format!(
            "The application rule '{name}' needs a protocol."
        )));
    }
    Ok(())
}

fn network_rule(rule: &Value) -> Result<()> {
    let name = named(rule);
    let targets = [
        "destinationAddresses",
        "destinationIpGroups",
        "destinationFqdns",
        "destinationGeoLocations",
    ];
    let ports = texts(rule, "destinationPorts");
    if count(rule, &targets) == 0 || ports.is_empty() || count(rule, &["ipProtocols"]) == 0 {
        return Err(unsuitable(format!(
            "The network rule '{name}' needs a destination, destinationPorts and ipProtocols."
        )));
    }
    if let Some(port) = ports.iter().find(|port| **port != "*" && !port_range(port)) {
        return Err(unsuitable(format!(
            "The destination port '{port}' of the rule '{name}' is not '*', a port or a range of ports."
        )));
    }
    Ok(())
}

fn nat_rule(rule: &Value) -> Result<()> {
    let name = named(rule);
    let address = text(rule, "translatedAddress");
    let port = text(rule, "translatedPort");
    let ports = texts(rule, "destinationPorts");
    if address.is_empty() == text(rule, "translatedFqdn").is_empty()
        || count(rule, &["destinationAddresses"]) != 1
        || ports.len() != 1
        || !port_range(ports[0])
        || port.contains('-')
        || !port_range(port)
    {
        return Err(unsuitable(format!(
            "The NAT rule '{name}' needs one destination address, one destination port, a translatedPort and either a translatedAddress or a translatedFqdn."
        )));
    }
    if !address.is_empty() && !is_address(address) {
        return Err(unsuitable(format!(
            "The translatedAddress '{address}' of the rule '{name}' is not an IP address."
        )));
    }
    let protocols = texts(rule, "ipProtocols");
    if protocols
        .iter()
        .any(|protocol| !any_of(protocol, &["TCP", "UDP"]))
    {
        return Err(unsuitable(format!(
            "The NAT rule '{name}' can only have the protocols TCP and UDP."
        )));
    }
    if protocols.is_empty() {
        return Err(unsuitable(format!(
            "The NAT rule '{name}' needs ipProtocols."
        )));
    }
    Ok(())
}
