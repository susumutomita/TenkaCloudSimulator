//! VPN gateways, local network gateways and their connections. No tunnel
//! exists.
use super::{
    Change, Check,
    network::{named, network_of, prefixes, space, unsuitable},
};
use crate::arm::{
    Failure, Result,
    elements::{ELEMENTS, Parts, at, at_mut},
    fail, refuse,
    value::{assign, between, collect, flag, objects, present, same, steps, text, texts, whole},
};
use serde_json::Value;
use std::net::Ipv4Addr;
use tenka_sim_rules::azure::{
    network::{Prefix, host_name, is_address, overlapping},
    vpn::{DEFAULT_ASN, generations, protocols, replaced, reserved_asn, tunnels},
};

const GATEWAY: &str = "Microsoft.Network/virtualNetworkGateways";
const CONNECTION: &str = "Microsoft.Network/connections";
const ASN: &str = "properties.bgpSettings.asn";
const BGP: &str = "properties.enableBgp";
const LOCAL_SPACE: &str = "properties.localNetworkAddressSpace.addressPrefixes";

pub(super) fn rule(name: &str) -> Option<Check> {
    Some(match name {
        "virtualNetworkGateways" => gateway,
        "localNetworkGateways" => local_gateway,
        "connections" => connection,
        _ => return None,
    })
}

fn unchangeable(message: impl Into<String>) -> Failure {
    fail(400, "PropertyChangeNotAllowed", message)
}

fn sku_of(gateway: &Value) -> &str {
    text(gateway, "properties.sku.name")
}

fn route_based(gateway: &Value) -> bool {
    text(gateway, "properties.vpnType") == "RouteBased"
}

fn gateway(c: &mut Change<'_>) -> Result<()> {
    if c.text("properties.gatewayType") != "Vpn" {
        return Err(refuse(
            "Member 'properties.gatewayType' must be Vpn; ExpressRoute gateways are not simulated.",
        ));
    }
    let sku = sku_of(c.document).to_owned();
    let Some(generations) = generations(&sku) else {
        return Err(refuse(
            "Member 'properties.sku.name' must be Basic, VpnGw1 to VpnGw5 or VpnGw1AZ to VpnGw5AZ.",
        ));
    };
    match c.text("properties.sku.tier") {
        "" => assign(c.document, "properties.sku.tier", sku.as_str()),
        tier if tier != sku => {
            return Err(unsuitable(
                "Member 'properties.sku.tier' must be the same as 'properties.sku.name'.",
            ));
        }
        _ => {}
    }
    let member = "properties.vpnGatewayGeneration";
    match c.text(member) {
        "" | "None" => {
            let before = text(c.previous, member);
            let kept = generations.iter().find(|g| **g == before);
            assign(c.document, member, *kept.unwrap_or(&generations[0]));
        }
        generation if !generations.contains(&generation) => {
            return Err(unsuitable(format!(
                "The SKU {sku} belongs to {}.",
                generations.join(" and ")
            )));
        }
        _ => {}
    }
    gateway_change(c, &sku)?;
    let (routes, bgp) = (route_based(c.document), flag(c.document, BGP, true));
    if !routes && sku != "Basic" {
        return Err(unsuitable("A policy-based gateway needs the SKU Basic."));
    }
    if bgp && (sku == "Basic" || !routes) {
        return Err(unsuitable(
            "BGP needs a route-based gateway and another SKU than Basic.",
        ));
    }
    let asn = whole(c.document, ASN).unwrap_or_default();
    if asn != DEFAULT_ASN && reserved_asn(asn) {
        return Err(unsuitable(format!(
            "The autonomous system number {asn} is reserved."
        )));
    }
    gateway_addresses(c, &sku)
}

/// Refuse the changes for which Azure needs a new gateway.
fn gateway_change(c: &Change<'_>, sku: &str) -> Result<()> {
    if c.creating() {
        return Ok(());
    }
    for member in ["vpnType", "vpnGatewayGeneration"] {
        let path = format!("properties.{member}");
        if text(c.previous, &path) != c.text(&path) {
            return Err(unchangeable(format!(
                "The {member} of a virtual network gateway cannot change. Create another gateway."
            )));
        }
    }
    let before = sku_of(c.previous);
    if replaced(before, sku) {
        return Err(unchangeable(format!(
            "A gateway of the SKU {before} cannot get the SKU {sku}. Create another gateway."
        )));
    }
    Ok(())
}

fn gateway_addresses(c: &mut Change<'_>, sku: &str) -> Result<()> {
    let configs = Parts::default().add(c.document, "ipConfigurations", &[])?;
    let needed = if flag(c.document, "properties.activeActive", true) {
        2
    } else {
        1
    };
    if configs.len() != needed {
        return Err(unsuitable(
            "A gateway needs one IP configuration, and two if activeActive is true.",
        ));
    }
    let (bits, address) = if sku == "Basic" {
        (29, "Basic")
    } else {
        (27, "Standard")
    };
    let subnet_of = |config: &Value| text(config, "properties.subnet.id").to_owned();
    let subnet = subnet_of(at(c.document, &configs[0]));
    for place in &configs {
        let config = at(c.document, place);
        let public = text(config, "properties.publicIPAddress.id").to_owned();
        if subnet.is_empty() || !same(&subnet_of(config), &subnet) || public.is_empty() {
            return Err(unsuitable(format!(
                "The IP configuration '{}' needs a publicIPAddress and the GatewaySubnet.",
                named(config)
            )));
        }
        c.public_ip(&public, &[address])?;
        let config = at_mut(c.document, place)?;
        let method = "properties.privateIPAllocationMethod";
        match text(config, method) {
            "" => assign(config, method, "Dynamic"),
            "Dynamic" => {}
            _ => {
                return Err(unsuitable(
                    "The privateIPAllocationMethod of a gateway must be Dynamic.",
                ));
            }
        }
    }
    c.service_subnet(&subnet, "GatewaySubnet", bits)?;
    if let Some(other) = c.referrers(&subnet, GATEWAY)?.first() {
        return Err(unsuitable(format!(
            "The virtual network already has the VPN gateway '{}'.",
            named(other)
        )));
    }
    Ok(())
}

fn local_gateway(c: &mut Change<'_>) -> Result<()> {
    let (address, host) = (
        c.text("properties.gatewayIpAddress"),
        c.text("properties.fqdn"),
    );
    if address.is_empty() == host.is_empty() {
        return Err(unsuitable(
            "A local network gateway needs either a gatewayIpAddress or an fqdn.",
        ));
    }
    if address.parse::<Ipv4Addr>().is_err() && !host_name(host, false) {
        return Err(unsuitable(
            "The gatewayIpAddress must be an IPv4 address, and the fqdn a host name.",
        ));
    }
    let space = prefixes(c.document, LOCAL_SPACE)?;
    if space.len() > ELEMENTS {
        return Err(fail(
            409,
            "QuotaExceeded",
            format!(
                "The simulator allows at most {ELEMENTS} address prefixes in a local network gateway."
            ),
        ));
    }
    if let Some((a, b)) = overlapping(&space) {
        return Err(fail(
            400,
            "NetcfgInvalidAddressSpace",
            format!("Address prefixes {a} and {b} overlap."),
        ));
    }
    if present(c.document, "properties.bgpSettings")
        && (!is_address(c.text("properties.bgpSettings.bgpPeeringAddress"))
            || reserved_asn(whole(c.document, ASN).unwrap_or_default()))
    {
        return Err(unsuitable(
            "The bgpSettings of a local network gateway need an asn that is not reserved, and a bgpPeeringAddress.",
        ));
    }
    Ok(())
}

fn connection(c: &mut Change<'_>) -> Result<()> {
    let kind = c.text("properties.connectionType");
    let (ipsec, networks) = (kind == "IPsec", kind == "Vnet2Vnet");
    if !ipsec && !networks {
        return Err(refuse(
            "Member 'properties.connectionType' must be IPsec or Vnet2Vnet; the others are not simulated.",
        ));
    }
    if !matches!(c.text("properties.authenticationType"), "" | "PSK") {
        return Err(refuse(
            "Member 'properties.authenticationType' must be PSK; certificates are not stored.",
        ));
    }
    let first = c.text("properties.virtualNetworkGateway1.id");
    let second = c.text("properties.virtualNetworkGateway2.id");
    let site = c.text("properties.localNetworkGateway2.id");
    if first.is_empty()
        || ipsec == site.is_empty()
        || networks == second.is_empty()
        || same(first, second)
    {
        return Err(unsuitable(
            "A connection of the type IPsec needs virtualNetworkGateway1 and localNetworkGateway2, and one of the type Vnet2Vnet two different virtual network gateways.",
        ));
    }
    let gateway = c.resource(first)?;
    if gateway["location"] != c.document["location"] {
        return Err(unsuitable(format!(
            "The connection must be in the location of the gateway '{first}'."
        )));
    }
    let peer = c.resource(if site.is_empty() { second } else { site })?;
    for end in [&gateway, &peer] {
        tunnels_left(c, end)?;
    }
    spaces(c, &gateway, &peer)?;
    protocol(c, &gateway, &peer)?;
    if flag(c.document, BGP, true) {
        let other = whole(&peer, ASN);
        if !flag(&gateway, BGP, true)
            || networks && !flag(&peer, BGP, true)
            || other.is_none_or(|other| other == whole(&gateway, ASN).unwrap_or_default())
        {
            return Err(unsuitable(
                "A connection with BGP needs BGP at both ends, with different autonomous system numbers.",
            ));
        }
    }
    between(c.document, "properties.dpdTimeoutSeconds", 9, 3600)?;
    between(c.document, "properties.routingWeight", 0, i32::MAX.into())?;
    // There is no tunnel, so the connection never gets another status.
    assign(c.document, "properties.connectionStatus", "NotConnected");
    policies(c, &gateway)
}

/// Apply the documented number of tunnels of each SKU.
fn tunnels_left(c: &Change<'_>, gateway: &Value) -> Result<()> {
    if text(gateway, "type") != GATEWAY {
        return Ok(());
    }
    let (id, limit) = (text(gateway, "id"), tunnels(sku_of(gateway)));
    if c.referrers(id, CONNECTION)?.len() >= limit {
        return Err(fail(
            409,
            "QuotaExceeded",
            format!("The gateway '{id}' can have at most {limit} connections."),
        ));
    }
    Ok(())
}

/// Refuse networks with common addresses at the ends of a connection.
fn spaces(c: &Change<'_>, gateway: &Value, peer: &Value) -> Result<()> {
    let own = gateway_space(c, gateway)?;
    let other = if text(peer, "type") == GATEWAY {
        gateway_space(c, peer)?
    } else {
        prefixes(peer, LOCAL_SPACE)?
    };
    for a in &own {
        if let Some(b) = other.iter().find(|b| a.overlaps(b)) {
            return Err(unsuitable(format!(
                "The address prefixes {a} and {b} at the ends of the connection overlap."
            )));
        }
    }
    Ok(())
}

/// The address space of the virtual network of a gateway.
fn gateway_space(c: &Change<'_>, gateway: &Value) -> Result<Vec<Prefix>> {
    let path = "properties.ipConfigurations[].properties.subnet.id";
    match collect(gateway, &steps(path)).first() {
        Some(subnet) => space(&c.resource(network_of(subnet))?),
        None => Ok(Vec::new()),
    }
}

/// Apply the documented protocols of each SKU and type.
fn protocol(c: &mut Change<'_>, gateway: &Value, peer: &Value) -> Result<()> {
    let member = "properties.connectionProtocol";
    let routes = route_based(gateway);
    let protocols = protocols(routes, sku_of(gateway));
    let before = text(c.previous, member);
    let protocol = [c.text(member), before, protocols[0]]
        .into_iter()
        .find(|protocol| !protocol.is_empty())
        .unwrap_or_default()
        .to_owned();
    assign(c.document, member, protocol.as_str());
    if !protocols.contains(&protocol.as_str()) {
        return Err(unsuitable(format!(
            "The gateway '{}' supports only {}.",
            text(gateway, "id"),
            protocols.join(" and ")
        )));
    }
    if !before.is_empty() && before != protocol {
        return Err(unchangeable(
            "The connectionProtocol of a connection cannot change. Create another connection.",
        ));
    }
    if c.text("properties.connectionMode") != "Default" && protocol != "IKEv2" {
        return Err(unsuitable(
            "Member 'properties.connectionMode' applies only to the protocol IKEv2.",
        ));
    }
    if routes {
        if text(peer, "type") == GATEWAY && !route_based(peer) {
            return Err(unsuitable(
                "A connection between virtual networks needs route-based gateways.",
            ));
        }
        return Ok(());
    }
    if c.text("properties.connectionType") != "IPsec"
        || !c.referrers(text(gateway, "id"), CONNECTION)?.is_empty()
    {
        return Err(unsuitable(
            "A policy-based gateway can have only one connection, of the type IPsec.",
        ));
    }
    Ok(())
}

fn policies(c: &Change<'_>, gateway: &Value) -> Result<()> {
    let policies = objects(c.document, &steps("properties.ipsecPolicies[]"));
    let selectors = objects(c.document, &steps("properties.trafficSelectorPolicies[]"));
    let custom = !policies.is_empty()
        || !selectors.is_empty()
        || flag(
            c.document,
            "properties.usePolicyBasedTrafficSelectors",
            true,
        );
    if custom && sku_of(gateway) == "Basic" {
        return Err(unsuitable(
            "A gateway of the SKU Basic does not support ipsecPolicies or traffic selectors.",
        ));
    }
    if policies.len() > 1 {
        return Err(unsuitable(
            "A connection has at most one of the ipsecPolicies.",
        ));
    }
    for policy in policies {
        let at_least = |member, low| whole(policy, member).unwrap_or_default() >= low;
        if !at_least("saLifeTimeSeconds", 300) || !at_least("saDataSizeKilobytes", 1024) {
            return Err(unsuitable(
                "An IPsec policy needs a saLifeTimeSeconds of at least 300 and a saDataSizeKilobytes of at least 1024.",
            ));
        }
        let (encryption, integrity) = (
            text(policy, "ipsecEncryption"),
            text(policy, "ipsecIntegrity"),
        );
        if (encryption.starts_with("GCM") || integrity.starts_with("GCM"))
            && encryption != integrity
        {
            return Err(unsuitable(
                "An IPsec policy with GCMAES needs the same algorithm for ipsecEncryption and ipsecIntegrity.",
            ));
        }
    }
    for selector in selectors {
        let ranges = ["localAddressRanges", "remoteAddressRanges"]
            .into_iter()
            .flat_map(|member| texts(selector, member));
        for address in ranges {
            if Prefix::parse(address).is_none() {
                return Err(unsuitable(format!("'{address}' is not an address prefix.")));
            }
        }
    }
    Ok(())
}
