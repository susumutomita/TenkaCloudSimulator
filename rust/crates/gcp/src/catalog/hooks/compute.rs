//! Compute Engine: requests that the official schema lets pass although the
//! service, or the simulator, does not.
use super::{
    given, list, members, needs, number, object, objects, private_connect, range, refuse, text, yes,
};
use crate::catalog::{Map, Result, invalid, write};
use std::{
    collections::BTreeSet,
    net::{IpAddr, Ipv4Addr},
};
use tenka_sim_rules::gcp::catalog::network::Range;

fn bad(field: &str, rest: impl std::fmt::Display) -> super::Failure {
    invalid(format!("Invalid value for field '{field}': {rest}"))
}

/// Keys that a customer brings are never stored, and there are no tags that
/// the input-only `params` could bind.
fn secrets(body: &Map) -> Result<()> {
    members(body, "", &mut |_, key, _| {
        if matches!(key, "rawKey" | "rsaEncryptedKey") {
            return Err(invalid(format!(
                "Field '{key}' is refused: customer-supplied encryption keys are never stored by the simulator; use kmsKeyName."
            )));
        }
        Ok(())
    })?;
    refuse(
        body,
        "resource manager tags are not simulated.",
        &["params"],
    )
}

/// Only reviewed fields may stand at the top of the body.
fn only(body: &Map, reason: &str, fields: &[&str]) -> Result<()> {
    match body.keys().find(|key| !fields.contains(&key.as_str())) {
        Some(other) => refuse(body, reason, &[other]),
        None => Ok(()),
    }
}

/// Names in a list of objects are there and different.
fn names<'a>(body: &'a Map, field: &str) -> Result<BTreeSet<&'a str>> {
    let mut names = BTreeSet::new();
    for (i, item) in objects(body, field) {
        let name = text(item, "name");
        if name.is_empty() || !names.insert(name) {
            return Err(invalid(format!(
                "Field '{field}[{i}].name' must be present and unique."
            )));
        }
    }
    Ok(names)
}

fn network(body: &Map) -> Result<()> {
    secrets(body)?;
    if body.get("autoCreateSubnetworks") != Some(&false.into()) {
        return Err(invalid(
            "Field 'autoCreateSubnetworks' must be false: only custom mode VPC networks are simulated, and their subnetworks are created explicitly.",
        ));
    }
    refuse(
        body,
        "IPv6 ranges and network profiles are not allocated.",
        &["IPv4Range", "internalIpv6Range", "networkProfile"],
    )?;
    if yes(body, "enableUlaInternalIpv6") {
        return Err(invalid(
            "Field 'enableUlaInternalIpv6' is not supported by the simulator: no IPv6 range is allocated.",
        ));
    }
    match number(body, "mtu") {
        Some(mtu) if !(1300..=8896).contains(&mtu) => Err(bad(
            "mtu",
            format!("{mtu}. The MTU must be between 1300 and 8896."),
        )),
        _ => Ok(()),
    }
}

fn subnetwork(body: &Map) -> Result<()> {
    secrets(body)?;
    needs(body, &["network", "ipCidrRange"])?;
    refuse(
        body,
        "IPv6 and BYOIP ranges are not allocated.",
        &[
            "ipCollection",
            "reservedInternalRange",
            "externalIpv6Prefix",
            "internalIpv6Prefix",
            "ipv6AccessType",
        ],
    )?;
    if !matches!(text(body, "stackType"), "" | "IPV4_ONLY") {
        return Err(invalid(
            "Field 'stackType' must be IPV4_ONLY: no IPv6 range is allocated by the simulator.",
        ));
    }
    ranges_apart(body)
}

/// The primary range of a subnetwork and then its secondary ones.
fn ranges(body: &Map) -> Result<Vec<Range>> {
    let primary = range("ipCidrRange", text(body, "ipCidrRange"), false)?;
    if !primary.address.is_ipv4() || !(8..=29).contains(&primary.bits) {
        return Err(bad(
            "ipCidrRange",
            format!("'{primary}'. Subnetwork ranges must be IPv4 prefixes from /8 to /29."),
        ));
    }
    let mut out = vec![primary];
    for (i, secondary) in objects(body, "secondaryIpRanges") {
        let at = format!("secondaryIpRanges[{i}]");
        if secondary.contains_key("reservedInternalRange") {
            return Err(invalid(format!(
                "Field '{at}.reservedInternalRange' is not supported by the simulator."
            )));
        }
        if text(secondary, "rangeName").is_empty() {
            return Err(invalid(format!("Field '{at}.rangeName' is required.")));
        }
        let field = format!("{at}.ipCidrRange");
        out.push(range(&field, text(secondary, "ipCidrRange"), false)?);
    }
    Ok(out)
}

fn ranges_apart(body: &Map) -> Result<()> {
    let ranges = ranges(body)?;
    for (i, a) in ranges.iter().enumerate() {
        if let Some(b) = ranges[i + 1..].iter().find(|b| a.overlaps(**b)) {
            return Err(invalid(format!(
                "Invalid IPCidrRange: {b} conflicts with {a} in the same subnetwork."
            )));
        }
    }
    Ok(())
}

/// Subnetworks of one network do not share addresses.
pub(super) fn subnetworks_apart(document: &Map, other: &Map) -> Result<()> {
    if document.get("network") != other.get("network") {
        return Ok(());
    }
    let theirs = ranges(other).unwrap_or_default();
    for a in ranges(document)? {
        if let Some(b) = theirs.iter().find(|b| a.overlaps(**b)) {
            return Err(invalid(format!(
                "Invalid IPCidrRange: {a} conflicts with existing subnetwork '{}' ({b}).",
                text(other, "name")
            )));
        }
    }
    Ok(())
}

fn expand(current: &Map, body: &Map) -> Result<()> {
    let next = range("ipCidrRange", text(body, "ipCidrRange"), false)?;
    let previous =
        Range::parse(text(current, "ipCidrRange")).ok_or_else(crate::catalog::internal)?;
    if next.bits < 8 || next.bits >= previous.bits || !next.covers(previous) {
        return Err(invalid(format!(
            "The new range {next} must contain the current range {previous} and be larger."
        )));
    }
    Ok(())
}

fn firewall(body: &Map) -> Result<()> {
    let has = |field| !list(body, field).is_empty();
    if has("allowed") == has("denied") {
        return Err(invalid(
            "Exactly one of 'allowed' or 'denied' must be specified.",
        ));
    }
    let field = if has("allowed") { "allowed" } else { "denied" };
    for (i, rule) in objects(body, field) {
        let given = text(rule, "IPProtocol");
        let protocol = given.to_lowercase();
        let named = matches!(
            protocol.as_str(),
            "tcp" | "udp" | "icmp" | "esp" | "ah" | "sctp" | "ipip" | "all"
        );
        if !named && protocol.parse::<u8>().is_err() {
            return Err(bad(
                &format!("rules[{i}].IPProtocol"),
                format!("'{given}'."),
            ));
        }
        if !list(rule, "ports").is_empty() && !matches!(protocol.as_str(), "tcp" | "udp" | "sctp") {
            return Err(invalid(
                "Ports may be specified only for tcp, udp or sctp rules.",
            ));
        }
    }
    if let Some(priority) = number(body, "priority").filter(|n| !(0..=65535).contains(n)) {
        return Err(bad(
            "priority",
            format!("{priority}. Must be between 0 and 65535."),
        ));
    }
    for field in ["sourceRanges", "destinationRanges"] {
        for value in list(body, field) {
            range(field, value.as_str().unwrap_or_default(), true)?;
        }
    }
    if has("sourceTags") && has("sourceServiceAccounts")
        || has("targetTags") && has("targetServiceAccounts")
    {
        return Err(invalid(
            "Tags and service accounts cannot be combined in one firewall rule.",
        ));
    }
    let named = has("sourceTags") || has("sourceServiceAccounts");
    if text(body, "direction") == "EGRESS" {
        if named {
            return Err(invalid(
                "Egress firewall rules cannot use source tags or source service accounts.",
            ));
        }
    } else if !named && !has("sourceRanges") {
        return Err(invalid(
            "Ingress firewall rules need sourceRanges, sourceTags or sourceServiceAccounts.",
        ));
    }
    Ok(())
}

fn route(body: &Map) -> Result<()> {
    range("destRange", text(body, "destRange"), false)?;
    if !number(body, "priority").is_some_and(|n| (0..=65535).contains(&n)) {
        return Err(bad("priority", "must be between 0 and 65535."));
    }
    refuse(
        body,
        "instances, internal load balancers and peer networks are not simulated as next hops.",
        &["nextHopInstance", "nextHopIlb", "nextHopNetwork"],
    )?;
    let hops = ["nextHopGateway", "nextHopIp", "nextHopVpnTunnel"];
    if hops
        .iter()
        .filter(|hop| !text(body, hop).is_empty())
        .count()
        != 1
    {
        return Err(invalid(
            "Exactly one of nextHopGateway, nextHopIp or nextHopVpnTunnel must be specified.",
        ));
    }
    let gateway = text(body, "nextHopGateway");
    if !gateway.is_empty() && !gateway.ends_with("global/gateways/default-internet-gateway") {
        return Err(invalid(
            "Field 'nextHopGateway' may name only global/gateways/default-internet-gateway.",
        ));
    }
    let ip = text(body, "nextHopIp");
    if !ip.is_empty() && ip.parse::<IpAddr>().is_err() {
        return Err(bad("nextHopIp", format!("'{ip}'.")));
    }
    Ok(())
}

/// The published types of Persistent Disk and Hyperdisk.
const DISK_TYPES: [&str; 8] = [
    "pd-standard",
    "pd-balanced",
    "pd-ssd",
    "pd-extreme",
    "hyperdisk-balanced",
    "hyperdisk-throughput",
    "hyperdisk-extreme",
    "hyperdisk-ml",
];
const LARGEST_DISK: i64 = 65536;

fn disk(body: &Map) -> Result<()> {
    secrets(body)?;
    refuse(
        body,
        "the disk holds no data, replica, pool or import in the simulator.",
        &[
            "sourceStorageObject",
            "asyncPrimaryDisk",
            "storagePool",
            "replicaZones",
            "sourceInstantSnapshot",
        ],
    )?;
    let kind = text(body, "type");
    let known = kind
        .split_once("diskTypes/")
        .is_some_and(|(_, name)| DISK_TYPES.contains(&name));
    if !kind.is_empty() && !known {
        return Err(bad(
            "type",
            format!("'{kind}'. Use zones/{{zone}}/diskTypes/{{type}}, for example pd-balanced."),
        ));
    }
    let sources = ["sourceImage", "sourceSnapshot", "sourceDisk"]
        .iter()
        .filter(|field| !text(body, field).is_empty())
        .count();
    if sources > 1 {
        return Err(invalid(
            "At most one of sourceImage, sourceSnapshot or sourceDisk may be specified.",
        ));
    }
    match number(body, "sizeGb") {
        None if sources == 1 => Err(invalid(
            "Field 'sizeGb' is required with a source: the simulator does not know source sizes.",
        )),
        Some(size) if !(1..=LARGEST_DISK).contains(&size) => Err(bad(
            "sizeGb",
            format!("{size}. Must be between 1 and {LARGEST_DISK}."),
        )),
        _ => Ok(()),
    }
}

fn grow(current: &Map, body: &Map) -> Result<()> {
    let next = number(body, "sizeGb").unwrap_or_default();
    let previous = number(current, "sizeGb").unwrap_or_default();
    if next <= previous || next > LARGEST_DISK {
        return Err(bad(
            "sizeGb",
            format!(
                "{next}. The new size must be larger than {previous} GB and at most {LARGEST_DISK} GB."
            ),
        ));
    }
    Ok(())
}

fn snapshot(body: &Map) -> Result<()> {
    secrets(body)?;
    needs(body, &["sourceDisk"])?;
    refuse(
        body,
        "only snapshots of a disk are simulated.",
        &["sourceInstantSnapshot", "sourceDiskForRecoveryCheckpoint"],
    )?;
    if yes(body, "guestFlush") {
        return Err(invalid(
            "Field 'guestFlush' is not supported by the simulator: no guest operating system runs.",
        ));
    }
    Ok(())
}

fn template(body: &Map) -> Result<()> {
    secrets(body)?;
    refuse(
        body,
        "instances are not simulated.",
        &["sourceInstance", "sourceInstanceParams"],
    )?;
    let properties = object(body, "properties")
        .filter(|properties| !text(properties, "machineType").is_empty())
        .ok_or_else(|| invalid("Field 'properties.machineType' is required."))?;
    refuse(
        body,
        "resource manager tags are not simulated.",
        &["properties.resourceManagerTags"],
    )?;
    for (i, nic) in objects(properties, "networkInterfaces") {
        let at = format!("properties.networkInterfaces[{i}]");
        if text(nic, "network").is_empty() && text(nic, "subnetwork").is_empty() {
            return Err(invalid(format!(
                "Field '{at}' needs a network or subnetwork: the simulator has no default network."
            )));
        }
        if nic.contains_key("networkAttachment") {
            return Err(invalid(format!(
                "Field '{at}.networkAttachment' is not supported by the simulator."
            )));
        }
    }
    Ok(())
}

/// Fields of the items of a list that the simulator has no effect for.
fn refuse_items(at: &str, item: &Map, fields: &[&str], reason: &str) -> Result<()> {
    match fields.iter().find(|f| item.contains_key(**f)) {
        Some(field) => Err(invalid(format!(
            "Field '{at}.{field}' is not supported by the simulator{reason}"
        ))),
        None => Ok(()),
    }
}

fn private_asn(asn: i64) -> bool {
    asn == 16550 || (64512..=65534).contains(&asn) || (4_200_000_000..=4_294_967_294).contains(&asn)
}

fn router(body: &Map) -> Result<()> {
    refuse(
        body,
        "MD5 keys are secrets and Network Connectivity Center gateways are not simulated.",
        &["md5AuthenticationKeys", "nccGateway"],
    )?;
    if let Some(bgp) = object(body, "bgp") {
        let asn = number(bgp, "asn").unwrap_or_default();
        if !private_asn(asn) {
            return Err(bad(
                "bgp.asn",
                format!(
                    "{asn}. Use a private ASN (64512-65534 or 4200000000-4294967294) or 16550."
                ),
            ));
        }
    }
    let interfaces = names(body, "interfaces")?;
    for (i, interface) in objects(body, "interfaces") {
        if !text(interface, "linkedVpnTunnel").is_empty()
            && !text(interface, "linkedInterconnectAttachment").is_empty()
        {
            return Err(invalid(format!(
                "Field 'interfaces[{i}]' may link one VPN tunnel or one VLAN attachment."
            )));
        }
        let addresses = text(interface, "ipRange");
        if !addresses.is_empty() && Range::parse(addresses).is_none() {
            return Err(bad(
                &format!("interfaces[{i}].ipRange"),
                format!("'{addresses}'."),
            ));
        }
    }
    names(body, "bgpPeers")?;
    for (i, peer) in objects(body, "bgpPeers") {
        let at = format!("bgpPeers[{i}]");
        refuse_items(
            &at,
            peer,
            &[
                "md5AuthenticationKeyName",
                "routerApplianceInstance",
                "importPolicies",
                "exportPolicies",
            ],
            ": MD5 keys, router appliances and route policies are not simulated.",
        )?;
        if !interfaces.contains(text(peer, "interfaceName")) {
            return Err(invalid(format!(
                "Field '{at}.interfaceName' must name an interface of this router."
            )));
        }
        if number(peer, "peerAsn").is_none() {
            return Err(invalid(format!("Field '{at}.peerAsn' is required.")));
        }
        let ip = text(peer, "peerIpAddress");
        if !ip.is_empty() && ip.parse::<IpAddr>().is_err() {
            return Err(bad(&format!("{at}.peerIpAddress"), format!("'{ip}'.")));
        }
    }
    names(body, "nats")?;
    for (i, nat) in objects(body, "nats") {
        address_translation(&format!("nats[{i}]"), nat)?;
    }
    Ok(())
}

fn address_translation(at: &str, nat: &Map) -> Result<()> {
    refuse_items(
        at,
        nat,
        &[
            "natIps",
            "drainNatIps",
            "nat64Subnetworks",
            "sourceSubnetworkIpRangesToNat64",
            "rules",
        ],
        ": static NAT addresses, NAT64 and NAT rules are not simulated.",
    )?;
    if text(nat, "natIpAllocateOption") != "AUTO_ONLY" {
        return Err(invalid(format!(
            "Field '{at}.natIpAllocateOption' must be AUTO_ONLY."
        )));
    }
    if text(nat, "type") == "PRIVATE" {
        return Err(invalid(format!(
            "Field '{at}.type' must be PUBLIC: Private NAT is not simulated."
        )));
    }
    let mode = text(nat, "sourceSubnetworkIpRangesToNat");
    let listed = !list(nat, "subnetworks").is_empty();
    if mode.is_empty() || (mode == "LIST_OF_SUBNETWORKS") != listed {
        return Err(invalid(format!(
            "Field '{at}.sourceSubnetworkIpRangesToNat' is required, and LIST_OF_SUBNETWORKS needs subnetworks."
        )));
    }
    Ok(())
}

fn vpn_gateway(body: &Map) -> Result<()> {
    secrets(body)?;
    refuse(
        body,
        "HA VPN over Cloud Interconnect is not simulated.",
        &["vpnInterfaces"],
    )?;
    if !matches!(text(body, "stackType"), "" | "IPV4_ONLY")
        || text(body, "gatewayIpVersion") == "IPV6"
    {
        return Err(invalid(
            "HA VPN gateways must be IPv4 only: no IPv6 address is allocated by the simulator.",
        ));
    }
    Ok(())
}

fn external_gateway(body: &Map) -> Result<()> {
    secrets(body)?;
    let wanted = match text(body, "redundancyType") {
        "SINGLE_IP_INTERNALLY_REDUNDANT" => 1,
        "TWO_IPS_REDUNDANCY" => 2,
        "FOUR_IPS_REDUNDANCY" => 4,
        _ => 0,
    };
    let count = list(body, "interfaces").len();
    if count != wanted {
        return Err(invalid(
            "Field 'interfaces' must list 1, 2 or 4 interfaces as redundancyType states.",
        ));
    }
    let mut seen = BTreeSet::new();
    for (i, interface) in objects(body, "interfaces") {
        let id = number(interface, "id").unwrap_or_default();
        if !(0..count as i64).contains(&id) || !seen.insert(id) {
            return Err(invalid(format!(
                "Field 'interfaces[{i}].id' must be unique and below {count}."
            )));
        }
        if text(interface, "ipAddress").parse::<Ipv4Addr>().is_err() {
            return Err(invalid(format!(
                "Field 'interfaces[{i}].ipAddress' must be an IPv4 address."
            )));
        }
    }
    Ok(())
}

fn vpn_tunnel(body: &Map) -> Result<()> {
    secrets(body)?;
    refuse(
        body,
        "shared secrets are never stored; the simulator runs no IKE session.",
        &["sharedSecret", "sharedSecretHash"],
    )?;
    refuse(
        body,
        "Classic VPN and traffic selectors are not simulated.",
        &[
            "targetVpnGateway",
            "peerIp",
            "localTrafficSelector",
            "remoteTrafficSelector",
        ],
    )?;
    needs(body, &["vpnGateway", "router"])?;
    if !matches!(number(body, "vpnGatewayInterface"), Some(0 | 1)) {
        return Err(invalid("Field 'vpnGatewayInterface' must be 0 or 1."));
    }
    let external = !text(body, "peerExternalGateway").is_empty();
    if external != text(body, "peerGcpGateway").is_empty() {
        return Err(invalid(
            "Exactly one of peerExternalGateway or peerGcpGateway must be specified.",
        ));
    }
    if external != number(body, "peerExternalGatewayInterface").is_some() {
        return Err(invalid(
            "Field 'peerExternalGatewayInterface' is required with peerExternalGateway only.",
        ));
    }
    if !matches!(number(body, "ikeVersion"), None | Some(1 | 2)) {
        return Err(invalid("Field 'ikeVersion' must be 1 or 2."));
    }
    Ok(())
}

/// Cloud Armor adds this rule to a policy without rules.
const DEFAULT_RULE: i64 = i32::MAX as i64;

fn security_policy(body: &Map) -> Result<()> {
    secrets(body)?;
    refuse(
        body,
        "network edge and organization policies are not simulated.",
        &["userDefinedFields", "associations", "shortName"],
    )?;
    if !matches!(text(body, "type"), "" | "CLOUD_ARMOR" | "CLOUD_ARMOR_EDGE") {
        return Err(invalid(
            "Field 'type' must be CLOUD_ARMOR or CLOUD_ARMOR_EDGE.",
        ));
    }
    if !body.contains_key("rules") {
        return Ok(());
    }
    let mut priorities = BTreeSet::new();
    for (i, rule) in objects(body, "rules") {
        let at = format!("rules[{i}]");
        refuse_items(
            &at,
            rule,
            &["networkMatch"],
            ": network edge policies are not simulated.",
        )?;
        if !number(rule, "priority")
            .is_some_and(|n| (0..=DEFAULT_RULE).contains(&n) && priorities.insert(n))
        {
            return Err(invalid(format!(
                "Field '{at}.priority' must be unique and between 0 and {DEFAULT_RULE}."
            )));
        }
        if text(rule, "action").is_empty() {
            return Err(invalid(format!("Field '{at}.action' is required.")));
        }
        if !object(rule, "match").is_some_and(|m| given(m, &["versionedExpr", "expr"]) == 1) {
            return Err(invalid(format!(
                "Field '{at}.match' needs exactly one of versionedExpr or expr."
            )));
        }
    }
    if !priorities.contains(&DEFAULT_RULE) {
        return Err(invalid(format!(
            "Field 'rules' must include the default rule with priority {DEFAULT_RULE}."
        )));
    }
    Ok(())
}

fn health_check(body: &Map) -> Result<()> {
    let probe = match text(body, "type") {
        "TCP" => "tcpHealthCheck",
        "SSL" => "sslHealthCheck",
        "HTTP" => "httpHealthCheck",
        "HTTPS" => "httpsHealthCheck",
        "HTTP2" => "http2HealthCheck",
        "GRPC" => "grpcHealthCheck",
        "GRPC_WITH_TLS" => "grpcTlsHealthCheck",
        _ => "",
    };
    if !body.contains_key(probe) {
        return Err(invalid(
            "Field 'type' is required and needs its matching configuration, for example HTTP with httpHealthCheck.",
        ));
    }
    let interval = number(body, "checkIntervalSec").unwrap_or(5);
    if number(body, "timeoutSec").is_some_and(|timeout| timeout > interval) {
        return Err(invalid(
            "Field 'timeoutSec' must not exceed checkIntervalSec.",
        ));
    }
    Ok(())
}

pub(super) fn one_health_check(body: &Map) -> Result<()> {
    if list(body, "healthChecks").len() > 1 {
        return Err(invalid(
            "Field 'healthChecks' may name at most one health check.",
        ));
    }
    Ok(())
}

fn backend_service(body: &Map) -> Result<()> {
    secrets(body)?;
    refuse(
        body,
        "instance groups, network endpoint groups, mTLS policies and service bindings are not simulated.",
        &[
            "backends",
            "securitySettings",
            "serviceBindings",
            "serviceLbPolicy",
            "tlsSettings",
            "haPolicy",
            "failoverPolicy",
        ],
    )?;
    if object(body, "iap").is_some_and(|iap| iap.contains_key("oauth2ClientSecret")) {
        return Err(invalid(
            "Field 'iap.oauth2ClientSecret' is refused: client secrets are never stored by the simulator.",
        ));
    }
    if text(body, "loadBalancingScheme") == "INTERNAL" {
        return Err(invalid(
            "Field 'loadBalancingScheme' INTERNAL needs a regional backend service: use regionBackendServices.",
        ));
    }
    one_health_check(body)?;
    content_delivery(body)
}

/// Cloud CDN serves external Application Load Balancers alone.
fn content_delivery(body: &Map) -> Result<()> {
    let scheme = text(body, "loadBalancingScheme");
    if yes(body, "enableCDN") && !matches!(scheme, "" | "EXTERNAL" | "EXTERNAL_MANAGED") {
        return Err(invalid(
            "Field 'enableCDN' is available only for EXTERNAL or EXTERNAL_MANAGED backend services.",
        ));
    }
    Ok(())
}

fn url_map(body: &Map) -> Result<()> {
    let destination = |map: &Map| {
        text(map, "defaultService").is_empty() == map.contains_key("defaultUrlRedirect")
    };
    refuse(
        body,
        "route actions and URL map tests need request evaluation, which is not simulated.",
        &[
            "defaultRouteAction",
            "tests",
            "defaultCustomErrorResponsePolicy",
        ],
    )?;
    if !destination(body) {
        return Err(invalid(
            "Exactly one of defaultService or defaultUrlRedirect must be specified.",
        ));
    }
    let matchers = names(body, "pathMatchers")?;
    for (i, matcher) in objects(body, "pathMatchers") {
        let at = format!("pathMatchers[{i}]");
        refuse_items(
            &at,
            matcher,
            &[
                "defaultRouteAction",
                "routeRules",
                "defaultCustomErrorResponsePolicy",
            ],
            ".",
        )?;
        if !destination(matcher) {
            return Err(invalid(format!(
                "Field '{at}' needs exactly one of defaultService or defaultUrlRedirect."
            )));
        }
        for (j, rule) in objects(matcher, "pathRules") {
            refuse_items(&format!("{at}.pathRules[{j}]"), rule, &["routeAction"], ".")?;
        }
    }
    for (i, rule) in objects(body, "hostRules") {
        if !matchers.contains(text(rule, "pathMatcher")) {
            return Err(invalid(format!(
                "Field 'hostRules[{i}].pathMatcher' must name a path matcher of this URL map."
            )));
        }
    }
    Ok(())
}

fn premium(body: &Map) -> Result<()> {
    if !matches!(text(body, "networkTier"), "" | "PREMIUM") {
        return Err(invalid(
            "Field 'networkTier' must be PREMIUM: global forwarding rules use the Premium network tier.",
        ));
    }
    Ok(())
}

fn port_range(text: &str) -> bool {
    let (low, high) = text.split_once('-').unwrap_or((text, ""));
    let high = if high.is_empty() { low } else { high };
    match (low.parse::<u16>(), high.parse::<u16>()) {
        (Ok(low), Ok(high)) => 1 <= low && low <= high,
        _ => false,
    }
}

fn forwarding_rule(body: &Map) -> Result<()> {
    secrets(body)?;
    premium(body)?;
    needs(body, &["target", "IPAddress"])?;
    refuse(
        body,
        "only global external Application Load Balancer forwarding rules are simulated.",
        &[
            "backendService",
            "subnetwork",
            "ipCollection",
            "serviceDirectoryRegistrations",
            "allowGlobalAccess",
            "allowPscGlobalAccess",
            "noAutomateDnsZone",
            "isMirroringCollector",
            "ports",
            "allPorts",
            "sourceIpRanges",
        ],
    )?;
    if text(body, "IPAddress").parse::<Ipv4Addr>().is_err() {
        return Err(invalid(
            "Field 'IPAddress' must be an IPv4 address: the simulator allocates no address.",
        ));
    }
    let ports = text(body, "portRange");
    if !ports.is_empty() && !port_range(ports) {
        return Err(bad("portRange", format!("'{ports}'.")));
    }
    if !matches!(text(body, "IPProtocol"), "" | "TCP") {
        return Err(invalid(
            "Field 'IPProtocol' must be TCP for a target HTTP proxy.",
        ));
    }
    Ok(())
}

fn attachment_size(body: &Map) -> Result<()> {
    match number(body, "mtu") {
        None | Some(1440 | 1460 | 1500 | 8896) => Ok(()),
        Some(_) => Err(invalid("Field 'mtu' must be 1440, 1460, 1500 or 8896.")),
    }
}

fn attachment(body: &Map) -> Result<()> {
    secrets(body)?;
    attachment_size(body)?;
    needs(body, &["router", "edgeAvailabilityDomain"])?;
    refuse(
        body,
        "only Partner Interconnect VLAN attachments are simulated; no partner, physical link, address or pairing key exists.",
        &[
            "interconnect",
            "pairingKey",
            "partnerAsn",
            "partnerMetadata",
            "ipsecInternalAddresses",
            "l2Forwarding",
            "vlanTag8021q",
            "bandwidth",
            "candidateSubnets",
            "candidateIpv6Subnets",
            "candidateCloudRouterIpAddress",
            "candidateCustomerRouterIpAddress",
            "candidateCloudRouterIpv6Address",
            "candidateCustomerRouterIpv6Address",
            "subnetLength",
            "cloudRouterIpv6InterfaceId",
            "customerRouterIpv6InterfaceId",
        ],
    )?;
    if text(body, "type") != "PARTNER" {
        return Err(invalid(
            "Field 'type' must be PARTNER: Dedicated, Cross-Cloud and Cross-Site Interconnect need physical links.",
        ));
    }
    if !matches!(text(body, "encryption"), "" | "NONE") || text(body, "stackType") == "IPV4_IPV6" {
        return Err(invalid(
            "HA VPN over Cloud Interconnect encryption and IPv6 are not simulated.",
        ));
    }
    Ok(())
}

pub(super) fn check(method: &str, body: &Map) -> Result<bool> {
    let (collection, verb) = method.split_once('.').unwrap_or((method, ""));
    match (collection, verb) {
        (_, "setLabels") => needs(body, &["labelFingerprint"])?,
        ("networks", "insert") => network(body)?,
        ("subnetworks", "insert") => subnetwork(body)?,
        ("subnetworks" | "regionBackendServices" | "serviceAttachments", "patch") => {
            needs(body, &["fingerprint"])?;
        }
        ("firewalls", "insert") => {
            secrets(body)?;
            firewall(body)?;
        }
        ("routes", "insert") => {
            secrets(body)?;
            route(body)?;
        }
        ("disks", "insert") => disk(body)?,
        ("disks", "resize") => needs(body, &["sizeGb"])?,
        ("snapshots", "insert") => snapshot(body)?,
        ("instanceTemplates", "insert") => template(body)?,
        ("routers", "insert") => {
            secrets(body)?;
            router(body)?;
        }
        ("vpnGateways", "insert") => vpn_gateway(body)?,
        ("externalVpnGateways", "insert") => external_gateway(body)?,
        ("vpnTunnels", "insert") => vpn_tunnel(body)?,
        ("securityPolicies", "insert") => security_policy(body)?,
        ("healthChecks", "insert") => {
            secrets(body)?;
            health_check(body)?;
        }
        ("backendServices", "insert" | "patch") => backend_service(body)?,
        ("backendBuckets", "insert") => {
            secrets(body)?;
            needs(body, &["bucketName"])?;
        }
        ("urlMaps", "insert") => {
            secrets(body)?;
            url_map(body)?;
        }
        ("targetHttpProxies", "insert") => {
            secrets(body)?;
            needs(body, &["urlMap"])?;
        }
        ("globalForwardingRules", "insert") => forwarding_rule(body)?,
        ("globalForwardingRules", "patch") => {
            secrets(body)?;
            premium(body)?;
        }
        ("globalForwardingRules", "setTarget") => needs(body, &["target"])?,
        ("regionBackendServices", "insert") => {
            only(
                body,
                "no backend, proxy or failover exists for a regional backend service.",
                &[
                    "name",
                    "description",
                    "loadBalancingScheme",
                    "protocol",
                    "healthChecks",
                    "timeoutSec",
                    "sessionAffinity",
                    "connectionDraining",
                    "fingerprint",
                ],
            )?;
            private_connect::backend_service(body)?;
        }
        ("forwardingRules", "insert") => {
            only(
                body,
                "only internal passthrough Network Load Balancers and Private Service Connect endpoints are simulated, without DNS or Service Directory registration.",
                &[
                    "name",
                    "description",
                    "IPAddress",
                    "IPProtocol",
                    "ipVersion",
                    "networkTier",
                    "loadBalancingScheme",
                    "backendService",
                    "target",
                    "network",
                    "subnetwork",
                    "ports",
                    "allPorts",
                    "allowGlobalAccess",
                    "allowPscGlobalAccess",
                    "labels",
                    "fingerprint",
                    "labelFingerprint",
                ],
            )?;
            private_connect::rule(body)?;
        }
        ("serviceAttachments", "insert") => only(
            body,
            "name the published forwarding rule in targetService; no DNS name is registered.",
            &[
                "name",
                "description",
                "targetService",
                "natSubnets",
                "connectionPreference",
                "consumerAcceptLists",
                "consumerRejectLists",
                "reconcileConnections",
                "enableProxyProtocol",
                "natIpsPerEndpoint",
                "propagatedConnectionLimit",
                "metadata",
                "fingerprint",
            ],
        )?,
        ("interconnectAttachments", "insert") => attachment(body)?,
        ("interconnectAttachments", "patch") => {
            secrets(body)?;
            attachment_size(body)?;
        }
        (
            "networks" | "firewalls" | "routers" | "securityPolicies" | "healthChecks"
            | "backendBuckets" | "urlMaps" | "targetHttpProxies",
            "patch",
        ) => secrets(body)?,
        _ => return Ok(false),
    }
    Ok(true)
}

/// What a patch would store: the current resource with the body merged in.
fn merged(current: &Map, body: &Map) -> Map {
    let mut document = current.clone();
    write::merge(&mut document, body.clone());
    document
}

pub(super) fn transition(method: &str, current: &Map, body: &Map) -> Result<bool> {
    let next = || merged(current, body);
    match method {
        "subnetworks.patch" => ranges_apart(&next())?,
        "subnetworks.expandIpCidrRange" => expand(current, body)?,
        "firewalls.patch" => firewall(&next())?,
        "disks.resize" => grow(current, body)?,
        "routers.patch" => router(&next())?,
        "healthChecks.patch" => health_check(&next())?,
        "backendServices.patch" => content_delivery(&next())?,
        "urlMaps.patch" => url_map(&next())?,
        "regionBackendServices.patch" => private_connect::backend_service(&next())?,
        "forwardingRules.patch" => private_connect::foreign(current, body)?,
        _ => return Ok(false),
    }
    Ok(true)
}
