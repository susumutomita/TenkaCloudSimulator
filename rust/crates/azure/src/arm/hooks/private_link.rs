//! Private endpoints, private link services and their connections.
use super::{Change, Check, network::unsuitable, unported};
use crate::arm::{Result, call::Call, related::Derive, value::text};
use rusqlite::Transaction;
use serde_json::Value;

pub(super) const LINK_SERVICE: &str = "Microsoft.Network/privateLinkServices";

pub(super) fn rule(_: &str) -> Option<Check> {
    None
}

pub(super) fn derived(_: &str, _: &str) -> Option<Derive> {
    None
}

pub(super) fn created(_: &Call<'_>, _: &Transaction<'_>, _: &Value) -> Result<()> {
    Err(unported("A private endpoint"))
}

/// Keep the setting of a subnet that private link services need.
pub(super) fn subnet_link(c: &Change<'_>) -> Result<()> {
    let policies = "properties.privateLinkServiceNetworkPolicies";
    if text(c.previous, policies) != "Disabled" || c.text(policies) == "Disabled" {
        return Ok(());
    }
    if c.referrers(c.text("id"), LINK_SERVICE)?.is_empty() {
        return Ok(());
    }
    Err(unsuitable(format!(
        "The privateLinkServiceNetworkPolicies of '{}' must stay Disabled, because a private link service uses the subnet.",
        c.name
    )))
}
