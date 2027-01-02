//! Load balancers and NAT gateways.
use super::{
    Change, Check,
    network::{SUBNET, named, network_of, space, unsuitable, within},
};
use crate::arm::{
    Result,
    elements::{At, Parts, at, at_mut, link},
    fail, refuse,
    related::Derive,
    value::{
        any_of, assign, between, collect, flag, items, objects, present, same, steps, text, texts,
        whole,
    },
};
use serde_json::{Value, json};
use std::{collections::BTreeSet, net::IpAddr};
use tenka_sim_rules::{
    azure::{
        balancer::{
            ADDRESSES, BACKEND_PORTS, FRONTEND_PORTS, Inbound, MINUTES, OUTBOUND_MINUTES, PROBE,
            Ports, RULE_MINUTES, Range, Taken, allocated, balanced, probe_path,
        },
        network::{Prefix, contained},
    },
    policy::lower,
};

pub(super) const BALANCER: &str = "Microsoft.Network/loadBalancers";

const FRONTENDS: &str = "frontendIPConfigurations";
const POOLS: &str = "backendAddressPools";
const IDLE: &str = "properties.idleTimeoutInMinutes";

pub(super) fn rule(name: &str) -> Option<Check> {
    Some(match name {
        "loadBalancers" => balancer,
        "natGateways" => nat,
        _ => return None,
    })
}

pub(super) fn derived(kind: &str, member: &str) -> Option<Derive> {
    (kind == "natGateways" && member == "subnets").then_some(Derive::Referring(SUBNET))
}

fn balancer(c: &mut Change<'_>) -> Result<()> {
    if !same(c.text("sku.name"), "Standard") {
        return Err(refuse(
            "Member 'sku.name' must be Standard: Azure retired the Basic SKU, and the others are not simulated.",
        ));
    }
    if !same(c.text("sku.tier"), "Regional") {
        return Err(refuse(
            "Member 'sku.tier' must be Regional; cross-region load balancers are not simulated.",
        ));
    }
    let mut p = Parts::default();
    let users = [
        "loadBalancingRules",
        "inboundNatRules",
        "outboundRules",
        "inboundNatPools",
    ];
    let places = p.add(c.document, FRONTENDS, &users)?;
    let network = frontends(c, &places)?;
    let users = [
        "loadBalancingRules",
        "inboundNatRules",
        "outboundRules",
        "outboundRule",
        "backendIPConfigurations",
    ];
    let places = p.add(c.document, POOLS, &users)?;
    pools(c, &places, &network)?;
    for probe in p.add(c.document, "probes", &["loadBalancingRules"])? {
        check_probe(at(c.document, &probe))?;
    }
    let mut ports = Taken::default();
    balancing_rules(c, &mut p, &mut ports, !network.is_empty())?;
    inbound_rules(c, &mut p, &mut ports)?;
    outbound_rules(c, &mut p, !network.is_empty())
}
/// Check the frontends and return the virtual network of an internal load
/// balancer, or nothing for a public one.
fn frontends(c: &mut Change<'_>, places: &[At]) -> Result<String> {
    let (mut network, mut public) = (String::new(), false);
    for place in places {
        let frontend = at(c.document, place);
        let address = text(frontend, "properties.publicIPAddress.id");
        let subnet = text(frontend, "properties.subnet.id").to_owned();
        if address.is_empty() == subnet.is_empty() {
            return Err(unsuitable(format!(
                "The frontend '{}' needs either a publicIPAddress or a subnet.",
                named(frontend)
            )));
        }
        if !address.is_empty() {
            public = true;
            c.public_ip(address, &["Standard"])?;
            continue;
        }
        c.private_address(place)?;
        let of = network_of(&subnet);
        if network.is_empty() {
            network = of.to_owned();
        } else if !same(&network, of) {
            return Err(unsuitable(
                "The frontends of a load balancer must be in one virtual network.",
            ));
        }
    }
    let internal = !network.is_empty();
    if public && internal {
        return Err(unsuitable(
            "A load balancer has either public or internal frontends.",
        ));
    }
    let scope = c.text("properties.scope");
    if !scope.is_empty() && !places.is_empty() && (scope == "Private") != internal {
        return Err(unsuitable(
            "Member 'properties.scope' does not match the frontends.",
        ));
    }
    Ok(network)
}

/// The backend addresses of all pools are in one virtual network, which is
/// that of the internal frontends.
fn pools(c: &Change<'_>, places: &[At], internal: &str) -> Result<()> {
    let mut network = internal.to_owned();
    let mut prefixes = None;
    for place in places {
        let pool = at(c.document, place);
        let shared = text(pool, "properties.virtualNetwork.id");
        let (mut names, mut addresses) = (BTreeSet::new(), BTreeSet::new());
        for backend in items(pool, "properties.loadBalancerBackendAddresses") {
            let own = backend_network(pool, backend);
            let label = lower(named(backend));
            let address = text(backend, "properties.ipAddress")
                .parse::<IpAddr>()
                .ok()
                .filter(|address| {
                    !own.is_empty()
                        && !label.is_empty()
                        && !names.contains(&label)
                        && addresses.insert(*address)
                })
                .ok_or_else(|| {
                    unsuitable(format!(
                        "Each backend address of '{}' needs a unique name, a unique IP address and a virtual network.",
                        named(pool)
                    ))
                })?;
            names.insert(label);
            if network.is_empty() {
                network = own.to_owned();
            }
            if !shared.is_empty() && !same(shared, own) || !same(&network, own) {
                return Err(unsuitable(
                    "The backend addresses of a load balancer must be in one virtual network, that of its internal frontends.",
                ));
            }
            // There is one network, so its address space is read once.
            let prefixes = match &mut prefixes {
                Some(known) => known,
                none => none.insert(space(&c.resource(&network)?)?),
            };
            if !contained(prefixes, Prefix::single(address)) {
                return Err(unsuitable(format!(
                    "The backend address {address} is not in the address space of its virtual network."
                )));
            }
        }
    }
    Ok(())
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

fn bounded(element: &Value, member: &str, (low, high): Range) -> Result<()> {
    within(element, &format!("properties.{member}"), low, high)
}

fn check_probe(probe: &Value) -> Result<()> {
    if !probe_path(
        text(probe, "properties.protocol"),
        text(probe, "properties.requestPath"),
    ) {
        return Err(unsuitable(format!(
            "The probe '{}' needs a requestPath that starts with '/' for Http and Https, and none for Tcp.",
            named(probe)
        )));
    }
    PROBE
        .iter()
        .try_for_each(|(member, range)| bounded(probe, member, *range))
}

/// Refuse two rules for the same port of a frontend.
fn take(ports: &mut Taken, rule: &Value, frontend: &Value, range: Range) -> Result<()> {
    let next = Ports {
        frontend: text(frontend, "id").to_owned(),
        protocol: text(rule, "properties.protocol").to_owned(),
        range,
    };
    if ports.take(next) {
        return Ok(());
    }
    Err(fail(
        400,
        "FrontendPortInUse",
        format!(
            "The rule '{}' uses a port of '{}' that another rule already uses.",
            named(rule),
            named(frontend)
        ),
    ))
}

/// Write out the members that a rule has without a choice.
fn defaults(rule: &mut Value, members: &[&str]) {
    for member in members {
        let path = format!("properties.{member}");
        if !present(rule, &path) {
            assign(rule, &path, false);
        }
    }
    if !present(rule, IDLE) {
        assign(rule, IDLE, MINUTES);
    }
}

fn balancing_rules(
    c: &mut Change<'_>,
    p: &mut Parts,
    ports: &mut Taken,
    internal: bool,
) -> Result<()> {
    for place in p.add(c.document, "loadBalancingRules", &[])? {
        let frontend = p.target(c.document, &place, "frontendIPConfiguration", FRONTENDS)?;
        let Some(frontend) = frontend else {
            return Err(unsuitable(format!(
                "The rule '{}' needs a frontendIPConfiguration.",
                named(at(c.document, &place))
            )));
        };
        link(c.document, Some(&frontend), "loadBalancingRules", &place)?;
        one_pool(c.document, p, &place)?;
        let probe = p.target(c.document, &place, "probe", "probes")?;
        link(c.document, probe.as_ref(), "loadBalancingRules", &place)?;
        let rule = at(c.document, &place);
        let port = |member| whole(rule, member).unwrap_or_default();
        let range = balanced(
            text(rule, "properties.protocol"),
            port("properties.frontendPort"),
            port("properties.backendPort"),
            internal,
        )
        .ok_or_else(|| {
            unsuitable(format!(
                "The rule '{}' needs a frontendPort and a backendPort. Only a rule of an internal load balancer for the protocol All has port 0 for both.",
                named(rule)
            ))
        })?;
        bounded(rule, "frontendPort", (0, FRONTEND_PORTS.1))?;
        bounded(rule, "backendPort", (0, BACKEND_PORTS.1))?;
        bounded(rule, "idleTimeoutInMinutes", RULE_MINUTES)?;
        take(ports, rule, at(c.document, &frontend), range)?;
        let rule = at_mut(c.document, &place)?;
        defaults(
            rule,
            &["enableFloatingIP", "enableTcpReset", "disableOutboundSnat"],
        );
        if text(rule, "properties.loadDistribution").is_empty() {
            assign(rule, "properties.loadDistribution", "Default");
        }
    }
    Ok(())
}

/// Keep the single pool and the list of pools of a rule the same.
fn one_pool(document: &mut Value, p: &Parts, rule: &str) -> Result<()> {
    let single = p.target(document, rule, "backendAddressPool", POOLS)?;
    let list = p.targets(document, rule, POOLS, POOLS)?;
    let pool = list.first().or(single.as_ref());
    if list.len() > 1 || single.is_some() && pool != single.as_ref() {
        return Err(unsuitable(format!(
            "The rule '{}' can have only one backend pool.",
            named(at(document, rule))
        )));
    }
    if let Some(pool) = pool {
        let id = json!({"id":at(document, pool)["id"]});
        let holder = at_mut(document, rule)?;
        assign(holder, "properties.backendAddressPool", id.clone());
        assign(holder, "properties.backendAddressPools", vec![id]);
    }
    link(document, pool, "loadBalancingRules", rule)
}

fn inbound_rules(c: &mut Change<'_>, p: &mut Parts, ports: &mut Taken) -> Result<()> {
    for place in p.add(c.document, "inboundNatRules", &[])? {
        let frontend = p.target(c.document, &place, "frontendIPConfiguration", FRONTENDS)?;
        let pool = p.target(c.document, &place, "backendAddressPool", POOLS)?;
        let rule = at(c.document, &place);
        let frontend = frontend
            .filter(|_| {
                whole(rule, "properties.backendPort").is_some()
                    && any_of(text(rule, "properties.protocol"), &["Tcp", "Udp"])
            })
            .ok_or_else(|| {
                unsuitable(format!(
                    "The inbound NAT rule '{}' needs a frontendIPConfiguration, a backendPort and the protocol Tcp or Udp.",
                    named(rule)
                ))
            })?;
        link(c.document, Some(&frontend), "inboundNatRules", &place)?;
        link(c.document, pool.as_ref(), "inboundNatRules", &place)?;
        let rule = at(c.document, &place);
        let range = Inbound {
            port: whole(rule, "properties.frontendPort"),
            start: whole(rule, "properties.frontendPortRangeStart"),
            end: whole(rule, "properties.frontendPortRangeEnd"),
            pool: pool.is_some(),
        }
        .ports()
        .ok_or_else(|| {
            unsuitable(format!(
                "The inbound NAT rule '{}' needs either a frontendPort, or a backendAddressPool with frontendPortRangeStart and frontendPortRangeEnd.",
                named(rule)
            ))
        })?;
        if range.0 < FRONTEND_PORTS.0 || range.1 > FRONTEND_PORTS.1 {
            return Err(unsuitable(format!(
                "The frontend ports of '{}' must be between {} and {}.",
                named(rule),
                FRONTEND_PORTS.0,
                FRONTEND_PORTS.1
            )));
        }
        bounded(rule, "backendPort", BACKEND_PORTS)?;
        bounded(rule, "idleTimeoutInMinutes", RULE_MINUTES)?;
        take(ports, rule, at(c.document, &frontend), range)?;
        defaults(
            at_mut(c.document, &place)?,
            &["enableFloatingIP", "enableTcpReset"],
        );
    }
    Ok(())
}

fn outbound_rules(c: &mut Change<'_>, p: &mut Parts, internal: bool) -> Result<()> {
    for place in p.add(c.document, "outboundRules", &[])? {
        let pool = p.target(c.document, &place, "backendAddressPool", POOLS)?;
        let frontends = p.targets(c.document, &place, FRONTENDS, FRONTENDS)?;
        let rule = at(c.document, &place);
        if frontends.is_empty() || internal {
            return Err(unsuitable(format!(
                "The outbound rule '{}' needs at least one public frontend.",
                named(rule)
            )));
        }
        bounded(rule, "idleTimeoutInMinutes", OUTBOUND_MINUTES)?;
        if whole(rule, "properties.allocatedOutboundPorts")
            .is_some_and(|ports| !allocated(ports, frontends.len()))
        {
            return Err(unsuitable(format!(
                "The allocatedOutboundPorts of '{}' must be a multiple of 8, and at most 64,000 for each frontend.",
                named(rule)
            )));
        }
        link(c.document, pool.as_ref(), "outboundRules", &place)?;
        for frontend in &frontends {
            link(c.document, Some(frontend), "outboundRules", &place)?;
            let id = text(at(c.document, frontend), "id");
            let translating = items(c.document, "properties.loadBalancingRules")
                .iter()
                .find(|other| {
                    text(other, "properties.frontendIPConfiguration.id") == id
                        && !flag(other, "properties.disableOutboundSnat", true)
                });
            if let Some(other) = translating {
                return Err(fail(
                    400,
                    "LoadBalancingRuleMustDisableSNATSinceSameFrontendIPConfigurationIsReferencedByOutboundRule",
                    format!(
                        "The load balancing rule '{}' must set disableOutboundSnat, because the outbound rule '{}' uses the same frontend.",
                        text(other, "id"),
                        named(at(c.document, &place))
                    ),
                ));
            }
        }
        defaults(at_mut(c.document, &place)?, &[]);
    }
    Ok(())
}

fn nat(c: &mut Change<'_>) -> Result<()> {
    if !same(c.text("sku.name"), "Standard") {
        return Err(refuse(
            "Member 'sku.name' must be Standard; the StandardV2 SKU is not simulated.",
        ));
    }
    if texts(c.document, "zones").len() > 1 {
        return Err(unsuitable(
            "A Standard NAT gateway is in at most one availability zone.",
        ));
    }
    between(c.document, IDLE, OUTBOUND_MINUTES.0, OUTBOUND_MINUTES.1)?;
    let addresses = collect(c.document, &steps("properties.publicIpAddresses[].id"));
    if addresses.len() > ADDRESSES {
        return Err(unsuitable(format!(
            "A NAT gateway has at most {ADDRESSES} public IP addresses."
        )));
    }
    for id in &addresses {
        c.public_ip(id, &["Standard"])?;
        if text(&c.resource(id)?, "properties.publicIPAddressVersion") != "IPv4" {
            return Err(unsuitable(format!(
                "The public IP address '{id}' of a Standard NAT gateway must be IPv4."
            )));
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
