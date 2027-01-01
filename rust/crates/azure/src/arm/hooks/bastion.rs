//! Azure Bastion.
use super::{
    Change, Check,
    network::{named, network_of, unsuitable},
};
use crate::arm::{
    Result,
    elements::{At, Parts, at, at_mut},
    refuse,
    value::{assign, collect, flag, objects, same, steps, text, whole},
};
use serde_json::Value;
use tenka_sim_rules::azure::network::address_or_prefix;

const BASTION: &str = "Microsoft.Network/bastionHosts";
/// The SKUs in order: a host can be upgraded but not downgraded.
const TIERS: [&str; 4] = ["Developer", "Basic", "Standard", "Premium"];

pub(super) fn rule(name: &str) -> Option<Check> {
    (name == "bastionHosts").then_some(host as Check)
}

fn tier(sku: &str) -> Option<usize> {
    TIERS.iter().position(|tier| *tier == sku)
}

fn host(c: &mut Change<'_>) -> Result<()> {
    let sku = c.text("sku.name").to_owned();
    let before = text(c.previous, "sku.name");
    if !before.is_empty() && tier(&sku) < tier(before) {
        return Err(unsuitable(format!(
            "A bastion host cannot be downgraded from {before} to {sku}."
        )));
    }
    let enabled = |member: &&str| flag(c.document, &format!("properties.{member}"), true);
    if let Some(member) = ["enableShareableLink", "enableSessionRecording"]
        .iter()
        .find(|m| enabled(m))
    {
        return Err(refuse(format!(
            "Member 'properties.{member}' must be false: no session exists in the simulator."
        )));
    }
    if tier(&sku) < tier("Standard")
        && let Some(member) = [
            "disableCopyPaste",
            "enableFileCopy",
            "enableIpConnect",
            "enableTunneling",
        ]
        .iter()
        .find(|m| enabled(m))
    {
        return Err(unsuitable(format!(
            "Member 'properties.{member}' needs the SKU Standard or Premium."
        )));
    }
    let private = enabled(&"enablePrivateOnlyBastion");
    if private && sku != "Premium" {
        return Err(unsuitable(
            "A private-only bastion host needs the SKU Premium.",
        ));
    }
    if !c.creating() && before != "Developer" && private != public_address(c.previous).is_empty() {
        return Err(unsuitable(
            "A bastion host cannot change between a regular and a private-only deployment.",
        ));
    }
    let configs = Parts::default().below(
        c.document,
        "",
        "ipConfigurations",
        "bastionHostIpConfigurations",
        &[],
    )?;
    let developer = sku == "Developer";
    place(c, developer, private, &configs)?;
    match whole(c.document, "properties.scaleUnits") {
        Some(_) if developer => Err(unsuitable(
            "A bastion host of the SKU Developer has no scaleUnits.",
        )),
        Some(units) if sku == "Basic" && units != 2 => Err(unsuitable(
            "A bastion host of the SKU Basic has 2 scaleUnits.",
        )),
        None if !developer => {
            assign(c.document, "properties.scaleUnits", 2);
            Ok(())
        }
        _ => Ok(()),
    }
}

/// The public IP address of a host, empty without one.
fn public_address(document: &Value) -> String {
    let path = "properties.ipConfigurations[].properties.publicIPAddress.id";
    collect(document, &steps(path))
        .into_iter()
        .next()
        .unwrap_or_default()
}

/// The ID of the resource group of a resource.
fn group(id: &str) -> &str {
    id.match_indices('/')
        .nth(4)
        .map_or(id, |(end, _)| &id[..end])
}

/// Check where a host is: the SKU Developer names a virtual network, the
/// others have a subnet of their own in one.
fn place(c: &mut Change<'_>, developer: bool, private: bool, configs: &[At]) -> Result<()> {
    let mut network = c.text("properties.virtualNetwork.id").to_owned();
    let rules: Vec<String> = objects(c.document, &steps("properties.networkAcls.ipRules[]"))
        .iter()
        .map(|rule| text(rule, "addressPrefix").to_owned())
        .collect();
    if developer {
        if network.is_empty() || !configs.is_empty() {
            return Err(unsuitable(
                "A bastion host of the SKU Developer needs a virtualNetwork and has no ipConfigurations.",
            ));
        }
        c.near(&network)?;
    } else {
        let [config] = configs else {
            return Err(one_configuration());
        };
        if !network.is_empty() || !rules.is_empty() {
            return Err(one_configuration());
        }
        let subnet = text(at(c.document, config), "properties.subnet.id").to_owned();
        let address = public_address(c.document);
        c.service_subnet(&subnet, "AzureBastionSubnet", 26)?;
        if address.is_empty() != private {
            return Err(unsuitable(
                "A bastion host needs a publicIPAddress, unless enablePrivateOnlyBastion is true.",
            ));
        }
        if !address.is_empty() {
            c.public_ip(&address, &["Standard"])?;
        }
        let config = at_mut(c.document, config)?;
        let method = "properties.privateIPAllocationMethod";
        if text(config, method).is_empty() {
            assign(config, method, "Dynamic");
        }
        network = network_of(&subnet).to_owned();
    }
    if !same(group(&network), group(c.text("id"))) {
        return Err(unsuitable(
            "The bastion host and its virtual network must be in the same resource group.",
        ));
    }
    for used in [
        network.clone(),
        format!("{network}/subnets/AzureBastionSubnet"),
    ] {
        if let Some(other) = c.referrers(&used, BASTION)?.first() {
            return Err(unsuitable(format!(
                "The virtual network '{network}' already has the bastion host '{}'.",
                named(other)
            )));
        }
    }
    if let Some(rule) = rules.iter().find(|rule| !address_or_prefix(rule)) {
        return Err(unsuitable(format!(
            "'{rule}' is not an IP address or prefix."
        )));
    }
    Ok(())
}

fn one_configuration() -> crate::arm::Failure {
    unsuitable(
        "A bastion host needs one IP configuration. Only the SKU Developer has a virtualNetwork and networkAcls.",
    )
}
