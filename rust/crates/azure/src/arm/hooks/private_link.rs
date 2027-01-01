//! Private endpoints, private link services and their connections.
use super::{
    Change, Check,
    network::{last, named, network_of, unsuitable},
};
use crate::arm::{
    Result,
    call::{Call, parse_id, uuid},
    elements::{ELEMENTS, Parts, at, at_mut, network_name},
    fail, internal, refuse,
    related::Derive,
    spec::{Kind, find_type},
    store::{find, rows},
    value::{assign, collect, flag, items, lookup, present, remove, same, steps, text, texts},
};
use rusqlite::{Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeSet;
use tenka_sim_rules::{
    azure::{
        network::host_name,
        private_link::{
            CONFIGURATIONS, MESSAGE, SERVICE, ZONES, groups, status, transition, without_endpoints,
        },
    },
    policy::lower,
};

pub(super) const LINK_SERVICE: &str = SERVICE;
const CONNECTION: &str = "Microsoft.Network/privateLinkServices/privateEndpointConnections";
const STATE: &str = "properties.privateLinkServiceConnectionState";
const AUTOMATIC: &str = "privateLinkServiceConnections";
const MANUAL: &str = "manualPrivateLinkServiceConnections";

pub(super) fn rule(name: &str) -> Option<Check> {
    Some(match name {
        "privateEndpoints" => endpoint,
        "privateEndpoints/privateDnsZoneGroups" => zone_group,
        "privateLinkServices" => service,
        "privateLinkServices/privateEndpointConnections" => connection,
        _ => return None,
    })
}

pub(super) fn derived(kind: &str, member: &str) -> Option<Derive> {
    Some(match (kind, member) {
        ("privateEndpoints", AUTOMATIC) => Derive::Other(|_, tx, key| states(tx, key, AUTOMATIC)),
        ("privateEndpoints", MANUAL) => Derive::Other(|_, tx, key| states(tx, key, MANUAL)),
        ("privateLinkServices", "privateEndpointConnections") => Derive::Nested(CONNECTION),
        _ => return None,
    })
}

/// An endpoint has one connection, which stays the same for its life.
fn endpoint(c: &mut Change<'_>) -> Result<()> {
    c.shared_subnet(c.text("properties.subnet.id"))?;
    match c.text("properties.ipVersionType") {
        "" => assign(c.document, "properties.ipVersionType", "IPv4"),
        "IPv4" => {}
        _ => {
            return Err(refuse(
                "Member 'properties.ipVersionType' must be IPv4; the other versions are not simulated.",
            ));
        }
    }
    let mut p = Parts::default();
    let mut connections = p.add(c.document, AUTOMATIC, &[])?;
    connections.extend(p.add(c.document, MANUAL, &[])?);
    let [place] = &connections[..] else {
        return Err(unsuitable(
            "A private endpoint needs one connection, in either privateLinkServiceConnections or manualPrivateLinkServiceConnections.",
        ));
    };
    // The state belongs to the owner of the service.
    remove(at_mut(c.document, place)?, STATE);
    let connection = at(c.document, place);
    target(c, connection)?;
    if text(connection, "properties.requestMessage").len() > MESSAGE {
        return Err(unsuitable(format!(
            "The requestMessage of '{}' can have at most {MESSAGE} characters.",
            named(connection)
        )));
    }
    if !c.creating() && fixed(c.previous) != fixed(c.document) {
        return Err(fail(
            400,
            "PropertyChangeNotAllowed",
            "The subnet and the connection of a private endpoint cannot change. Create another private endpoint.",
        ));
    }
    Ok(())
}

/// What a private endpoint cannot change.
fn fixed(document: &Value) -> Vec<String> {
    let mut out = vec![lower(text(document, "properties.subnet.id"))];
    for member in [AUTOMATIC, MANUAL] {
        out.push(member.to_owned());
        for connection in items(document, &format!("properties.{member}")) {
            out.push(lower(named(connection)));
            out.push(lower(text(connection, "properties.privateLinkServiceId")));
            out.extend(
                texts(connection, "properties.groupIds")
                    .into_iter()
                    .map(lower),
            );
        }
    }
    out
}

/// Check what the connection of an endpoint leads to.
fn target(c: &Change<'_>, connection: &Value) -> Result<()> {
    let id = text(connection, "properties.privateLinkServiceId");
    if id.is_empty() {
        return Err(unsuitable(format!(
            "The connection '{}' needs a privateLinkServiceId.",
            named(connection)
        )));
    }
    let target = c.resource(id)?;
    let kind = text(&target, "type");
    let chosen = texts(connection, "properties.groupIds");
    if kind == SERVICE {
        if !chosen.is_empty() {
            return Err(unsuitable(
                "A connection to a private link service has no groupIds.",
            ));
        }
        return Ok(());
    }
    let allowed = groups(kind);
    if chosen.len() != 1 || !allowed.iter().any(|group| same(group, chosen[0])) {
        return Err(unsuitable(format!(
            "The connection to '{id}' needs one of these groupIds: {}.",
            allowed.join(", ")
        )));
    }
    let sku = text(&target, "sku.name");
    if without_endpoints(kind, sku) {
        return Err(unsuitable(format!(
            "'{id}' has the SKU {sku}, which does not support private endpoints."
        )));
    }
    Ok(())
}

fn approved() -> Value {
    json!({"status":"Approved","description":"Auto-Approved","actionsRequired":"None"})
}

/// Make the connection at the private link service that a new endpoint names.
/// The one owner of the simulator also owns the service, so an automatic
/// connection is approved; a manual one waits for the approval.
pub(super) fn created(call: &Call<'_>, tx: &Transaction<'_>, endpoint: &Value) -> Result<()> {
    let first = |member| items(endpoint, &format!("properties.{member}")).first();
    let (link, state) = match (first(AUTOMATIC), first(MANUAL)) {
        (Some(link), _) => (link, approved()),
        (None, Some(link)) => (
            link,
            json!({"status":"Pending","description":text(link, "properties.requestMessage"),"actionsRequired":"None"}),
        ),
        _ => return Err(internal()),
    };
    let named_service = parse_id(text(link, "properties.privateLinkServiceId"));
    let Some((key, _)) = named_service.filter(|(_, kind)| *kind == lower(SERVICE)) else {
        return Ok(());
    };
    let service = find(tx, &key)?.ok_or_else(internal)?.document;
    let bound = find_type(&lower(CONNECTION))
        .and_then(|t| t.operation(Kind::Put))
        .ok_or_else(internal)?;
    let name = format!("{}.{}", named(endpoint), call.uuid()?);
    let mut inner = call.inner(bound, vec![named(&service).to_owned(), name]);
    inner.group = text(&service, "id")
        .split('/')
        .nth(4)
        .unwrap_or_default()
        .to_owned();
    let body = json!({"properties":{
        "privateEndpoint":{"id":endpoint["id"]},
        "privateEndpointLocation":endpoint["location"],
        "privateLinkServiceConnectionState":state,
    }});
    inner.write(tx, &Value::Null, body, None)?;
    Ok(())
}

/// The connections of an endpoint with their state, which a private link
/// service holds. A connection to another resource is approved until that
/// resource is deleted.
fn states(tx: &Transaction<'_>, key: &str, member: &str) -> Result<Option<Value>> {
    let endpoint = find(tx, key)?.ok_or_else(internal)?.document;
    let list = items(&endpoint, &format!("properties.{member}"));
    let Some(mut link) = list.first().cloned() else {
        return Ok(None);
    };
    let held = rows(
        tx,
        "type=? AND key IN (SELECT source FROM azure_arm_references WHERE target=?)",
        params![lower(CONNECTION), key],
    )?;
    let (target, kind) =
        parse_id(text(&link, "properties.privateLinkServiceId")).unwrap_or_default();
    let live: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM azure_arm_references WHERE source=? AND target=?)",
        [key, &target],
        |row| row.get(0),
    )?;
    let state = if let Some(held) = held.first() {
        lookup(&held.document, STATE).cloned().unwrap_or_default()
    } else if live && kind != lower(SERVICE) {
        approved()
    } else {
        json!({"status":"Disconnected","description":"The connection was removed.","actionsRequired":"None"})
    };
    assign(&mut link, STATE, state);
    Ok(Some(json!([link])))
}

/// The owner of a service approves or rejects a connection.
fn connection(c: &mut Change<'_>) -> Result<()> {
    if c.text("properties.privateEndpoint.id").is_empty() {
        return Err(fail(
            404,
            "ResourceNotFound",
            format!(
                "The private endpoint connection '{}' was not found. A private endpoint makes its connection.",
                c.name
            ),
        ));
    }
    let actions = format!("{STATE}.actionsRequired");
    if c.text(&actions).is_empty() {
        assign(c.document, &actions, "None");
    }
    if c.creating() {
        return Ok(());
    }
    let member = format!("{STATE}.status");
    let before = text(c.previous, &member);
    let next = status(before, c.text(&member)).to_owned();
    let allowed = transition(before, &next).map_err(unsuitable);
    assign(c.document, &member, next);
    allowed
}

fn zone_group(c: &mut Change<'_>) -> Result<()> {
    if !c.siblings.is_empty() {
        return Err(unsuitable(
            "A private endpoint can have only one private DNS zone group.",
        ));
    }
    let configs = items(c.document, "properties.privateDnsZoneConfigs");
    if !(1..=ZONES).contains(&configs.len()) {
        return Err(unsuitable(
            "A private DNS zone group needs one to five zones.",
        ));
    }
    let (mut names, mut zones) = (BTreeSet::new(), BTreeSet::new());
    for config in configs {
        let label = named(config);
        let zone = last(text(config, "properties.privateDnsZoneId"));
        if !network_name(label)
            || zone.is_empty()
            || !names.insert(lower(label))
            || !zones.insert(lower(zone))
        {
            return Err(unsuitable(
                "Each zone of a private DNS zone group needs a unique valid name and a private DNS zone with a name that no other has.",
            ));
        }
    }
    Ok(())
}

fn service(c: &mut Change<'_>) -> Result<()> {
    let frontends = collect(
        c.document,
        &steps("properties.loadBalancerFrontendIpConfigurations[].id"),
    );
    if !(1..=ELEMENTS).contains(&frontends.len()) {
        return Err(unsuitable(format!(
            "A private link service needs between 1 and {ELEMENTS} frontends of a load balancer."
        )));
    }
    for frontend in &frontends {
        service_frontend(c, frontend)?;
    }
    let configs = Parts::default().add(c.document, "ipConfigurations", &[])?;
    if !(1..=CONFIGURATIONS).contains(&configs.len()) {
        return Err(unsuitable(
            "A private link service needs one to eight ipConfigurations.",
        ));
    }
    let first = text(at(c.document, &configs[0]), "properties.subnet.id");
    let network = network_of(first).to_owned();
    let mut primary = 0;
    for place in &configs {
        let config = at_mut(c.document, place)?;
        if flag(config, "properties.primary", true) {
            primary += 1;
        } else {
            assign(config, "properties.primary", false);
        }
        service_address(c, place, &network)?;
    }
    if primary > 1 {
        return Err(unsuitable(
            "Only one IP configuration of a private link service can be the primary one.",
        ));
    }
    if primary == 0 {
        assign(at_mut(c.document, &configs[0])?, "properties.primary", true);
    }
    if let Some(host) = texts(c.document, "properties.fqdns")
        .into_iter()
        .find(|host| !host_name(host, false))
    {
        return Err(unsuitable(format!("'{host}' is not a host name.")));
    }
    if !present(c.document, "properties.enableProxyProtocol") {
        assign(c.document, "properties.enableProxyProtocol", false);
    }
    let alias = match text(c.previous, "properties.alias") {
        "" => format!(
            "{}.{}.{}.azure.privatelinkservice",
            c.name,
            uuid(c.host)?,
            c.text("location")
        ),
        alias => alias.to_owned(),
    };
    assign(c.document, "properties.alias", alias);
    Ok(())
}

/// Check the load balancer of a frontend. Its backend pools can only have
/// network interfaces, not addresses.
fn service_frontend(c: &Change<'_>, id: &str) -> Result<()> {
    let owner = id.rsplitn(3, '/').nth(2).unwrap_or_default();
    let balancer = c.resource(owner)?;
    if balancer["location"] != c.document["location"] {
        return Err(unsuitable(format!(
            "The load balancer of '{id}' must be in the location '{}'.",
            c.text("location")
        )));
    }
    for rule in items(&balancer, "properties.loadBalancingRules") {
        if !same(text(rule, "properties.frontendIPConfiguration.id"), id) {
            continue;
        }
        let pools = items(&balancer, "properties.backendAddressPools").iter();
        for pool in pools.filter(|pool| {
            same(
                text(pool, "id"),
                text(rule, "properties.backendAddressPool.id"),
            )
        }) {
            if !items(pool, "properties.loadBalancerBackendAddresses").is_empty() {
                return Err(unsuitable(format!(
                    "The backend pool '{}' has IP addresses, which a private link service does not support.",
                    text(pool, "id")
                )));
            }
        }
    }
    Ok(())
}

fn service_address(c: &mut Change<'_>, place: &str, network: &str) -> Result<()> {
    let config = at(c.document, place);
    let id = text(config, "properties.subnet.id").to_owned();
    if id.is_empty() || !same(network_of(&id), network) {
        return Err(unsuitable(format!(
            "The IP configuration '{}' needs a subnet, in the same virtual network as the others.",
            named(config)
        )));
    }
    let version = "properties.privateIPAddressVersion";
    match text(config, version) {
        "" => assign(at_mut(c.document, place)?, version, "IPv4"),
        "IPv4" => {}
        _ => return Err(unsuitable("A private link service supports IPv4 only.")),
    }
    if text(
        &c.resource(&id)?,
        "properties.privateLinkServiceNetworkPolicies",
    ) != "Disabled"
    {
        return Err(unsuitable(format!(
            "The subnet '{id}' must have privateLinkServiceNetworkPolicies Disabled."
        )));
    }
    c.private_address(place)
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
