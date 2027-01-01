//! Private Service Connect inside one project. A service attachment publishes
//! an internal forwarding rule of a producer network; a regional forwarding
//! rule in another network that targets the attachment is an endpoint of it.
//! Only the control plane exists: a connection is decided and stored, and no
//! packet is forwarded.
use super::{compute::one_health_check, list, number, objects, refuse, text, yes};
use crate::catalog::{
    Map, Result,
    call::Call,
    internal, invalid, missing, precondition, reference,
    store::{self, Row},
};
use rusqlite::Transaction;
use serde_json::{Value, json};
use std::{
    collections::{BTreeMap, BTreeSet},
    net::Ipv4Addr,
};
use tenka_sim_rules::gcp::{
    NUMBER, PROJECT,
    catalog::{self as rules, network::Range, psc},
};

/// The regional backend service of an internal passthrough Network Load
/// Balancer is the only regional kind here.
pub(super) fn backend_service(body: &Map) -> Result<()> {
    if text(body, "loadBalancingScheme") != "INTERNAL" {
        return Err(invalid(
            "Field 'loadBalancingScheme' must be INTERNAL: only the regional backend service of an internal passthrough Network Load Balancer is simulated.",
        ));
    }
    if !matches!(text(body, "protocol"), "" | "TCP" | "UDP" | "UNSPECIFIED") {
        return Err(invalid(
            "Field 'protocol' must be TCP, UDP or UNSPECIFIED for an internal passthrough Network Load Balancer.",
        ));
    }
    let affinity = text(body, "sessionAffinity");
    if !matches!(
        affinity,
        "" | "NONE"
            | "CLIENT_IP"
            | "CLIENT_IP_PROTO"
            | "CLIENT_IP_PORT_PROTO"
            | "CLIENT_IP_NO_DESTINATION"
    ) {
        return Err(invalid(format!(
            "Field 'sessionAffinity' does not allow {affinity} for an internal passthrough Network Load Balancer."
        )));
    }
    one_health_check(body)
}

/// Fields of the other kind of regional forwarding rule: an endpoint has a
/// target, a load balancer has not.
pub(super) fn foreign(rule: &Map, body: &Map) -> Result<()> {
    if text(rule, "target").is_empty() {
        return refuse(
            body,
            "only a Private Service Connect endpoint has it.",
            &["allowPscGlobalAccess"],
        );
    }
    refuse(
        body,
        "a Private Service Connect endpoint reaches every port of its service and has no load balancing scheme.",
        &[
            "loadBalancingScheme",
            "backendService",
            "IPProtocol",
            "ports",
            "allPorts",
            "allowGlobalAccess",
        ],
    )
}

/// A new regional rule: an endpoint, or the front end of an internal
/// passthrough Network Load Balancer.
pub(super) fn rule(body: &Map) -> Result<()> {
    if text(body, "IPAddress").parse::<Ipv4Addr>().is_err() {
        return Err(invalid(
            "Field 'IPAddress' must be an IPv4 address: the simulator allocates no address and has no reserved addresses.",
        ));
    }
    for (field, only) in [("ipVersion", "IPV4"), ("networkTier", "PREMIUM")] {
        let value = text(body, field);
        if !value.is_empty() && value != only {
            return Err(invalid(format!(
                "Field '{field}' must be {only}: only internal IPv4 addresses are simulated."
            )));
        }
    }
    foreign(body, body)?;
    let empty = |field| text(body, field).is_empty();
    if !empty("target") {
        if empty("network") && empty("subnetwork") {
            return Err(invalid(
                "Field 'network' or 'subnetwork' is required: the simulator has no default network.",
            ));
        }
        return Ok(());
    }
    if text(body, "loadBalancingScheme") != "INTERNAL"
        || empty("backendService")
        || empty("subnetwork")
    {
        return Err(invalid(
            "A regional forwarding rule needs a 'target' that names a service attachment, or loadBalancingScheme INTERNAL with 'backendService' and 'subnetwork': no other regional load balancer is simulated.",
        ));
    }
    let protocol = text(body, "IPProtocol");
    if !matches!(protocol, "" | "TCP" | "UDP" | "L3_DEFAULT") {
        return Err(invalid(
            "Field 'IPProtocol' must be TCP, UDP or L3_DEFAULT for an internal passthrough Network Load Balancer.",
        ));
    }
    let (ports, all) = (list(body, "ports"), yes(body, "allPorts"));
    if ports.is_empty() != all || ports.len() > 5 || protocol == "L3_DEFAULT" && !all {
        return Err(invalid(
            "An internal forwarding rule needs either one to five 'ports' or 'allPorts' true; L3_DEFAULT needs 'allPorts'.",
        ));
    }
    let mut seen = BTreeSet::new();
    for (i, port) in ports.iter().enumerate() {
        let port = port.as_str().and_then(|port| port.parse::<u16>().ok());
        if !port.is_some_and(|port| port != 0 && seen.insert(port)) {
            return Err(invalid(format!(
                "Field 'ports[{i}]' must be a different port number from 1 to 65535."
            )));
        }
    }
    Ok(())
}

/// Each address of a network belongs to one regional rule.
pub(super) fn addresses_apart(document: &Map, other: &Map) -> Result<()> {
    let same = |field| document.get(field) == other.get(field);
    if same("network") && same("IPAddress") {
        return Err(invalid(format!(
            "Invalid value for field 'IPAddress': '{}'. The address is in use by forwarding rule '{}'.",
            text(document, "IPAddress"),
            text(other, "name")
        )));
    }
    Ok(())
}

/// A NAT subnetwork belongs to one service attachment.
pub(super) fn subnetworks_apart(document: &Map, other: &Map) -> Result<()> {
    let used = list(other, "natSubnets");
    match list(document, "natSubnets")
        .iter()
        .find(|s| used.contains(s))
    {
        Some(subnet) => Err(invalid(format!(
            "Subnetwork '{}' is already a NAT subnetwork of service attachment '{}'.",
            subnet.as_str().unwrap_or_default(),
            text(other, "name")
        ))),
        None => Ok(()),
    }
}

/// The resource that a resolved reference names, in the region of the call.
fn regional(call: &Call<'_>, tx: &Transaction<'_>, field: &str, link: &str) -> Result<Row> {
    let name = link
        .strip_prefix(&call.service.api.self_link)
        .unwrap_or(link);
    if !name.starts_with(&format!("{}/", call.root())) {
        return Err(invalid(format!(
            "Field '{field}' must name a resource in {}.",
            call.place
        )));
    }
    store::find(tx, call.service.name(), name)?
        .ok_or_else(|| missing("The requested resource was not found."))
}

/// Find the subnetwork that holds the address of a rule and record it with
/// its network, so that neither can be deleted under the rule.
fn place(call: &Call<'_>, tx: &Transaction<'_>, rule: &mut Map) -> Result<()> {
    let address: Ipv4Addr = text(rule, "IPAddress").parse().map_err(|_| internal())?;
    let subnets = match text(rule, "subnetwork") {
        "" => store::children(tx, call.service.name(), &call.root(), "subnetworks")?,
        link => vec![regional(call, tx, "subnetwork", link)?],
    };
    for subnet in subnets {
        let network = subnet.document.get("network");
        let wanted = rule.get("network");
        if wanted.is_some() && wanted != network || text(&subnet.document, "purpose") != "PRIVATE" {
            continue;
        }
        if Range::parse(text(&subnet.document, "ipCidrRange")).is_some_and(|r| r.usable(address)) {
            let network = network.cloned().unwrap_or_default();
            rule.insert("network".into(), network);
            rule.insert("subnetwork".into(), call.link(&subnet.name).into());
            return Ok(());
        }
    }
    Err(invalid(format!(
        "Invalid value for field 'IPAddress': '{address}'. It must be a usable address of a subnetwork with purpose PRIVATE in {}, in the network of the rule.",
        call.place
    )))
}

/// Place a new regional rule and open the connection of an endpoint. What
/// this decides on never changes afterwards.
pub(super) fn fit_rule(
    call: &Call<'_>,
    tx: &Transaction<'_>,
    previous: Option<&Map>,
    rule: &mut Map,
) -> Result<()> {
    if previous.is_some() {
        return Ok(());
    }
    place(call, tx, rule)?;
    if text(rule, "target").is_empty() {
        let service = regional(call, tx, "backendService", text(rule, "backendService"))?;
        rule.entry("IPProtocol").or_insert_with(|| "TCP".into());
        let (own, theirs) = (
            text(rule, "IPProtocol"),
            text(&service.document, "protocol"),
        );
        if theirs != "UNSPECIFIED" && theirs != own {
            return Err(invalid(format!(
                "Forwarding rule protocol {own} needs a backend service with the same protocol or UNSPECIFIED, not {theirs}."
            )));
        }
        return Ok(());
    }
    let attachment = regional(call, tx, "target", text(rule, "target"))?;
    let published = text(&attachment.document, "targetService");
    let service = regional(call, tx, "targetService", published)?;
    if service.document.get("network") == rule.get("network") {
        return Err(invalid(
            "Field 'network' must differ from the network of the published service: an endpoint connects from another VPC network.",
        ));
    }
    rule.insert("pscConnectionId".into(), call.number()?.into());
    rule.insert("pscConnectionStatus".into(), "PENDING".into());
    Ok(())
}

/// Check the published service, the NAT subnetworks and the consumer lists
/// of a service attachment as they would be stored.
pub(super) fn fit_attachment(
    call: &Call<'_>,
    tx: &Transaction<'_>,
    previous: Option<&Map>,
    attachment: &mut Map,
) -> Result<()> {
    let service = regional(call, tx, "targetService", text(attachment, "targetService"))?.document;
    let network = service.get("network");
    if text(&service, "loadBalancingScheme") != "INTERNAL"
        || text(&service, "IPProtocol") == "L3_DEFAULT"
    {
        return Err(invalid(
            "Field 'targetService' must name the forwarding rule of an internal load balancer with IPProtocol TCP or UDP: neither L3_DEFAULT nor an endpoint can be published.",
        ));
    }
    let subnets = list(attachment, "natSubnets");
    if subnets.is_empty() {
        return Err(invalid(
            "Field 'natSubnets' needs at least one subnetwork with purpose PRIVATE_SERVICE_CONNECT.",
        ));
    }
    let mut usable = BTreeMap::new();
    for (i, link) in subnets.iter().enumerate() {
        let field = format!("natSubnets[{i}]");
        let link = link.as_str().unwrap_or_default();
        let subnet = regional(call, tx, &field, link)?.document;
        if usable.contains_key(link)
            || text(&subnet, "purpose") != "PRIVATE_SERVICE_CONNECT"
            || subnet.get("network") != network
        {
            return Err(invalid(format!(
                "Field '{field}' must name a different subnetwork with purpose PRIVATE_SERVICE_CONNECT in the network of the target service."
            )));
        }
        let range = Range::parse(text(&subnet, "ipCidrRange")).ok_or_else(internal)?;
        usable.insert(link, psc::addresses(range.bits));
    }
    let per_endpoint = number(attachment, "natIpsPerEndpoint").unwrap_or_default();
    if !(1..=2).contains(&per_endpoint) {
        return Err(invalid("Field 'natIpsPerEndpoint' must be 1 or 2."));
    }
    let Some(previous) = previous else {
        let id = json!({"high": call.number()?, "low": call.number()?});
        attachment.insert("pscServiceAttachmentId".into(), id);
        return consumers(call, attachment);
    };
    if number(previous, "natIpsPerEndpoint").is_some_and(|before| per_endpoint < before) {
        return Err(invalid("Field 'natIpsPerEndpoint' cannot be decreased."));
    }
    let replaced = regional(call, tx, "targetService", text(previous, "targetService"))?.document;
    let global = |rule: &Map| yes(rule, "allowGlobalAccess");
    if replaced.get("network") != network || global(&replaced) != global(&service) {
        return Err(invalid(
            "Field 'targetService' must name a rule with the network and the allowGlobalAccess of the current target service.",
        ));
    }
    addresses_in_use(call, tx, previous, &usable)?;
    consumers(call, attachment)
}

/// Refuse to take NAT subnetworks away when those of the current ones that
/// stay cannot hold the address of every accepted endpoint: then a removed
/// one certainly is in use. Which one an endpoint uses is otherwise unknown,
/// as no address is allocated.
fn addresses_in_use(
    call: &Call<'_>,
    tx: &Transaction<'_>,
    current: &Map,
    usable: &BTreeMap<&str, i64>,
) -> Result<()> {
    let kept: Vec<Option<&i64>> = list(current, "natSubnets")
        .iter()
        .map(|link| usable.get(link.as_str().unwrap_or_default()))
        .collect();
    if kept.iter().all(Option::is_some) {
        return Ok(());
    }
    let capacity: i64 = kept.into_iter().flatten().sum();
    let accepted = endpoints(call, tx, &call.target)?
        .iter()
        .filter(|endpoint| text(&endpoint.document, "pscConnectionStatus") == "ACCEPTED")
        .count();
    if capacity < accepted as i64 {
        return Err(precondition(
            "Field 'natSubnets' cannot leave out a subnetwork whose addresses are in use: the current subnetworks that stay cannot hold the accepted connections.",
        ));
    }
    Ok(())
}

/// The kinds of consumers, by the field of an accept list entry.
const KINDS: [&str; 3] = ["projectIdOrNum", "networkUrl", "endpointUrl"];

/// The kind of a consumer and the form it is stored and compared in. One
/// that can never connect here, such as another project, is refused.
fn consumer(call: &Call<'_>, value: &str) -> Result<(&'static str, String)> {
    let name = call.resolve(value);
    let project = match &name {
        Some(name) => name.split('/').nth(1).unwrap_or_default(),
        None if value.contains('/') => PROJECT,
        None => value,
    };
    if !matches!(project, PROJECT | NUMBER) {
        return Err(missing(format!(
            "The resource 'projects/{project}' was not found."
        )));
    }
    if !value.contains('/') {
        return Ok((KINDS[0], PROJECT.into()));
    }
    let name = name.unwrap_or_default();
    let below = |parent: String| name.strip_prefix(&parent).unwrap_or_default();
    if rules::resource_id(below(format!("projects/{PROJECT}/global/networks/"))) {
        return Ok((KINDS[1], call.link(&name)));
    }
    if below(format!("{}/forwardingRules/", call.root()))
        .parse::<u64>()
        .is_ok()
    {
        return Ok((KINDS[2], call.link(&name)));
    }
    Err(invalid(format!(
        "Consumer '{value}' must be a project, the URL of a network or the selfLinkWithId of an endpoint in {}.",
        call.place
    )))
}

/// The consumer that an entry of the accept list names.
fn accepted(entry: &Map) -> &str {
    KINDS
        .iter()
        .map(|field| text(entry, field))
        .find(|name| !name.is_empty())
        .unwrap_or_default()
}

/// Check the connection preference with its consumer lists and store every
/// consumer in one form.
fn consumers(call: &Call<'_>, attachment: &mut Map) -> Result<()> {
    let accept = list(attachment, "consumerAcceptLists").len();
    let reject = list(attachment, "consumerRejectLists").len();
    match text(attachment, "connectionPreference") {
        "ACCEPT_MANUAL" => {}
        "ACCEPT_AUTOMATIC" if accept + reject == 0 => return Ok(()),
        "ACCEPT_AUTOMATIC" => {
            return Err(invalid(
                "Fields 'consumerAcceptLists' and 'consumerRejectLists' must be empty with ACCEPT_AUTOMATIC.",
            ));
        }
        _ => {
            return Err(invalid(
                "Field 'connectionPreference' must be ACCEPT_AUTOMATIC or ACCEPT_MANUAL.",
            ));
        }
    }
    if accept > 5000 || reject > 64 {
        return Err(invalid(
            "A service attachment has at most 5000 consumers in 'consumerAcceptLists' and 64 in 'consumerRejectLists'.",
        ));
    }
    let mut kinds = BTreeSet::new();
    for field in ["consumerAcceptLists", "consumerRejectLists"] {
        let mut seen = BTreeSet::new();
        for member in ["", KINDS[0], KINDS[1], KINDS[2]] {
            let path = if member.is_empty() {
                format!("{field}[]")
            } else {
                format!("{field}[].{member}")
            };
            reference::inside(attachment, &path, &mut |value| {
                let (kind, name) = consumer(call, value)?;
                if !member.is_empty() && member != kind || !seen.insert(name.clone()) {
                    return Err(invalid(format!(
                        "Field '{field}' names '{value}' twice or in the wrong field."
                    )));
                }
                kinds.insert(kind);
                *value = name;
                Ok(())
            })?;
        }
    }
    if kinds.len() > 1 {
        return Err(invalid(
            "The consumer accept and reject lists must hold only projects, only networks or only endpoints.",
        ));
    }
    let single = kinds.contains(KINDS[2]);
    for (i, entry) in objects(attachment, "consumerAcceptLists") {
        let limit = number(entry, "connectionLimit").unwrap_or_default();
        if accepted(entry).is_empty() || single && limit > 1 || !single && limit < 1 {
            return Err(invalid(format!(
                "Field 'consumerAcceptLists[{i}]' needs a consumer and a connectionLimit: at least 1 for a project or network, at most 1 for an endpoint."
            )));
        }
    }
    Ok(())
}

/// The endpoints of a service attachment, oldest first. The connection is
/// stored on the endpoint alone; one that was closed when its attachment was
/// deleted belongs to no later attachment of that name.
fn endpoints(call: &Call<'_>, tx: &Transaction<'_>, attachment: &str) -> Result<Vec<Row>> {
    let (parent, _) = attachment
        .split_once("/serviceAttachments/")
        .ok_or_else(internal)?;
    let target = call.link(attachment);
    let mut rows = store::children(tx, call.service.name(), parent, "forwardingRules")?;
    rows.retain(|row| {
        text(&row.document, "target") == target
            && text(&row.document, "pscConnectionStatus") != "CLOSED"
    });
    Ok(rows)
}

/// Show on a service attachment the endpoints that target it.
pub(super) fn connected(call: &Call<'_>, tx: &Transaction<'_>, row: &mut Row) -> Result<()> {
    let connected: Vec<Value> = endpoints(call, tx, &row.name)?
        .iter()
        .map(|endpoint| {
            let d = &endpoint.document;
            json!({
                "endpoint": d.get("selfLink"), "endpointWithId": d.get("selfLinkWithId"),
                "consumerNetwork": d.get("network"), "pscConnectionId": d.get("pscConnectionId"),
                "status": d.get("pscConnectionStatus"),
            })
        })
        .collect();
    if !connected.is_empty() {
        row.document
            .insert("connectedEndpoints".into(), connected.into());
    }
    Ok(())
}

/// Settle the attachment that a changed or deleted endpoint targets.
pub(super) fn settle_rule(call: &Call<'_>, tx: &Transaction<'_>, rule: &Map) -> Result<()> {
    match text(rule, "target").strip_prefix(&call.service.api.self_link) {
        Some(name) => settle(call, tx, name),
        None => Ok(()),
    }
}

/// Decide every connection of one attachment from its stored settings. This
/// is the only writer of a decision, and running it again changes nothing,
/// so every write that can matter calls it.
pub(super) fn settle(call: &Call<'_>, tx: &Transaction<'_>, name: &str) -> Result<()> {
    let mut endpoints = endpoints(call, tx, name)?;
    let stored = store::find(tx, call.service.name(), name)?;
    let attachment = stored.as_ref().map(|row| {
        let d = &row.document;
        psc::Attachment {
            automatic: text(d, "connectionPreference") == "ACCEPT_AUTOMATIC",
            reconcile: yes(d, "reconcileConnections"),
            // The limit of an entry for one endpoint has no effect.
            limits: objects(d, "consumerAcceptLists")
                .map(|(_, e)| {
                    (
                        accepted(e),
                        number(e, "connectionLimit").unwrap_or(1).max(1),
                    )
                })
                .collect(),
            rejected: list(d, "consumerRejectLists")
                .iter()
                .filter_map(Value::as_str)
                .collect(),
        }
    });
    let states: Vec<psc::Endpoint<'_>> = endpoints
        .iter()
        .map(|endpoint| psc::Endpoint {
            status: text(&endpoint.document, "pscConnectionStatus"),
            network: text(&endpoint.document, "network"),
            id: text(&endpoint.document, "selfLinkWithId"),
        })
        .collect();
    let decided: Vec<Option<String>> = psc::decide(PROJECT, attachment.as_ref(), &states)
        .into_iter()
        .zip(&states)
        .map(|(next, state)| (next != state.status).then(|| next.to_owned()))
        .collect();
    for (endpoint, next) in endpoints.iter_mut().zip(decided) {
        if let Some(next) = next {
            endpoint
                .document
                .insert("pscConnectionStatus".into(), next.into());
            store::update(tx, endpoint)?;
        }
    }
    Ok(())
}
