//! Load balancers and NAT gateways.
use super::{
    Change, Check,
    network::{SUBNET, named, network_of, unsuitable},
};
use crate::arm::{
    Result,
    related::Derive,
    value::{objects, same, steps, text},
};
use serde_json::Value;
use std::net::IpAddr;
use tenka_sim_rules::azure::network::{Prefix, contained};

pub(super) const BALANCER: &str = "Microsoft.Network/loadBalancers";

pub(super) fn rule(_: &str) -> Option<Check> {
    None
}

pub(super) fn derived(kind: &str, member: &str) -> Option<Derive> {
    (kind == "natGateways" && member == "subnets").then_some(Derive::Referring(SUBNET))
}

/// The ID of the virtual network of one backend address.
pub(super) fn backend_network<'a>(pool: &'a Value, backend: &'a Value) -> &'a str {
    let own = text(backend, "properties.virtualNetwork.id");
    let subnet = text(backend, "properties.subnet.id");
    if !own.is_empty() {
        own
    } else if !subnet.is_empty() {
        network_of(subnet)
    } else {
        text(pool, "properties.virtualNetwork.id")
    }
}

/// Refuse an address space of a virtual network that leaves out a backend
/// address of a load balancer.
pub(super) fn backends_inside(c: &Change<'_>, space: &[Prefix]) -> Result<()> {
    let network = c.text("id");
    let mut balancers = c.referrers(network, BALANCER)?;
    balancers.extend(c.users(network, BALANCER)?);
    for balancer in &balancers {
        for pool in objects(balancer, &steps("properties.backendAddressPools[]")) {
            for backend in objects(pool, &steps("properties.loadBalancerBackendAddresses[]")) {
                if let Ok(address) = text(backend, "properties.ipAddress").parse::<IpAddr>()
                    && same(network, backend_network(pool, backend))
                    && !contained(space, Prefix::single(address))
                {
                    return Err(unsuitable(format!(
                        "The backend address {address} of the load balancer '{}' would lie outside the new address space.",
                        named(balancer)
                    )));
                }
            }
        }
    }
    Ok(())
}

/// The rules for the NAT gateway of a subnet.
pub(super) fn subnet_nat(c: &Change<'_>) -> Result<()> {
    let id = c.text("properties.natGateway.id");
    if id.is_empty() {
        return Ok(());
    }
    if same(c.name, "GatewaySubnet") {
        return Err(unsuitable(
            "The subnet GatewaySubnet cannot use a NAT gateway.",
        ));
    }
    if c.resource(id)?["location"] != c.parent["location"] {
        return Err(unsuitable(format!(
            "The NAT gateway '{id}' must be in the location of the virtual network."
        )));
    }
    if c.referrers(id, SUBNET)?
        .iter()
        .any(|other| !same(network_of(text(other, "id")), text(c.parent, "id")))
    {
        return Err(unsuitable(format!(
            "The NAT gateway '{id}' already serves subnets of another virtual network."
        )));
    }
    Ok(())
}
