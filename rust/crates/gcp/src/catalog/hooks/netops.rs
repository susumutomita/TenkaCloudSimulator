//! Networking services apart from Compute Engine, Logging and Monitoring.
use super::{given, list, number, object, specified, text, yes};
use crate::catalog::{Map, Result, invalid};
use serde_json::Value;
use std::net::IpAddr;
use tenka_sim_rules::gcp::catalog::network::Range;

fn annotations(body: &Map, limit: usize) -> Result<()> {
    let total: usize = object(body, "annotations")
        .into_iter()
        .flatten()
        .map(|(key, value)| key.len() + value.as_str().unwrap_or_default().len())
        .sum();
    if total > limit {
        return Err(invalid(format!(
            "Annotations may contain at most {limit} characters in total."
        )));
    }
    Ok(())
}

fn endpoint(body: &Map) -> Result<()> {
    let address = text(body, "address");
    if !address.is_empty() && address.parse::<IpAddr>().is_err() {
        return Err(invalid(format!(
            "Endpoint address {address:?} must be an IPv4 or IPv6 address."
        )));
    }
    if number(body, "port").is_some_and(|port| !(0..=65535).contains(&port)) {
        return Err(invalid("Endpoint port must be within [0, 65535]."));
    }
    annotations(body, 512)
}

/// The field of a spoke that links a resource gives its type.
const LINKS: [(&str, &str); 6] = [
    ("linkedVpnTunnels", "VPN_TUNNEL"),
    ("linkedInterconnectAttachments", "INTERCONNECT_ATTACHMENT"),
    ("linkedRouterApplianceInstances", "ROUTER_APPLIANCE"),
    ("linkedVpcNetwork", "VPC_NETWORK"),
    ("linkedProducerVpcNetwork", "PRODUCER_VPC_NETWORK"),
    ("gateway", "GATEWAY"),
];

fn spoke(body: &mut Map) -> Result<()> {
    if text(body, "hub").is_empty() {
        return Err(invalid("Field 'hub' is required."));
    }
    let mut links = LINKS.iter().filter(|(field, _)| body.contains_key(*field));
    let Some((_, kind)) = links.next() else {
        return Err(invalid(
            "A spoke must link a VPN tunnel, Interconnect attachment, router appliance, VPC network, producer VPC network or gateway.",
        ));
    };
    if links.next().is_some() {
        return Err(invalid("A spoke links exactly one resource type."));
    }
    body.insert("spokeType".into(), (*kind).into());
    Ok(())
}

fn addresses(text: &str) -> bool {
    Range::parse(text).is_some() || text.parse::<IpAddr>().is_ok()
}

fn route(body: &Map, create: bool) -> Result<()> {
    match body.get("ipRange").and_then(Value::as_str) {
        None if create => return Err(invalid("Field 'ipRange' is required.")),
        Some(range) if !addresses(range) => {
            return Err(invalid(format!(
                "ipRange {range:?} must be a CIDR prefix or IP address."
            )));
        }
        _ => {}
    }
    if number(body, "priority").is_some_and(|n| !(0..=65335).contains(&n)) {
        return Err(invalid("priority must be within [0, 65335]."));
    }
    Ok(())
}

/// The field that holds the settings of each type of security profile.
const PROFILES: [(&str, &str); 4] = [
    ("THREAT_PREVENTION", "threatPreventionProfile"),
    ("URL_FILTERING", "urlFilteringProfile"),
    ("CUSTOM_MIRRORING", "customMirroringProfile"),
    ("CUSTOM_INTERCEPT", "customInterceptProfile"),
];

fn profile(body: &Map) -> Result<()> {
    specified(body, "type")?;
    let kind = text(body, "type");
    for (other, field) in PROFILES {
        if other != kind && body.contains_key(field) {
            return Err(invalid(format!(
                "A {kind} security profile cannot set '{field}'."
            )));
        }
    }
    Ok(())
}

fn address_group(body: &Map, create: bool) -> Result<()> {
    if create {
        specified(body, "type")?;
    }
    let items = list(body, "items");
    if number(body, "capacity").is_some_and(|capacity| items.len() as i64 > capacity) {
        return Err(invalid("Address group items exceed its capacity."));
    }
    for item in items {
        let item = item.as_str().unwrap_or_default();
        if !addresses(item) {
            return Err(invalid(format!(
                "Address group item {item:?} must be an IP address or range."
            )));
        }
    }
    Ok(())
}

fn gateway(body: &Map, create: bool) -> Result<()> {
    if create {
        specified(body, "type")?;
    }
    let ports = list(body, "ports");
    if !ports
        .iter()
        .all(|port| port.as_i64().is_some_and(|n| (1..=65535).contains(&n)))
    {
        return Err(invalid("Gateway ports must be within [1, 65535]."));
    }
    if yes(body, "allPorts") && !ports.is_empty() {
        return Err(invalid("allPorts and ports are mutually exclusive."));
    }
    Ok(())
}

/// A field that the official API ignores on writes, although its schema does
/// not mark it as output-only.
fn drop_records(body: &mut Map, fields: &[&str]) {
    for field in fields {
        body.remove(*field);
    }
}

/// Whether the key of a label or a header names a credential.
fn credential(key: &str) -> bool {
    let key = key.to_lowercase();
    [
        "token",
        "password",
        "secret",
        "service_key",
        "authorization",
        "cookie",
        "api-key",
        "api_key",
        "apikey",
    ]
    .iter()
    .any(|word| key.contains(word))
}

fn first_credential<'a>(body: &'a Map, field: &str) -> Option<&'a String> {
    object(body, field)?.keys().find(|key| credential(key))
}

fn channel(body: &mut Map, create: bool) -> Result<()> {
    drop_records(
        body,
        &["creationRecord", "mutationRecords", "verificationStatus"],
    );
    if create && text(body, "type").is_empty() {
        return Err(invalid("Field 'type' is required."));
    }
    if let Some(key) = first_credential(body, "labels") {
        return Err(invalid(format!(
            "Notification channel credential label {key:?} is not stored by the simulator."
        )));
    }
    Ok(())
}

fn uptime(body: &Map, create: bool) -> Result<()> {
    let targets = given(
        body,
        &["monitoredResource", "resourceGroup", "syntheticMonitor"],
    );
    if targets > 1 || create && targets != 1 {
        return Err(invalid(
            "An uptime check names exactly one of monitoredResource, resourceGroup or syntheticMonitor.",
        ));
    }
    if given(body, &["httpCheck", "tcpCheck"]) > 1 {
        return Err(invalid("httpCheck and tcpCheck are mutually exclusive."));
    }
    let Some(check) = object(body, "httpCheck") else {
        return Ok(());
    };
    if object(check, "authInfo").is_some_and(|auth| auth.contains_key("password")) {
        return Err(invalid(
            "Uptime check passwords are not stored by the simulator.",
        ));
    }
    if yes(check, "maskHeaders") {
        return Err(invalid(
            "Masked (secret) uptime check headers are not stored by the simulator.",
        ));
    }
    if let Some(key) = first_credential(check, "headers") {
        return Err(invalid(format!(
            "Uptime check header {key:?} carries a credential and is not stored by the simulator."
        )));
    }
    Ok(())
}

pub(super) fn check(service: &str, method: &str, body: &mut Map) -> Result<bool> {
    let create = method.ends_with(".create");
    match (service, method) {
        ("servicedirectory", "namespaces.services.create" | "namespaces.services.patch") => {
            annotations(body, 2000)?;
        }
        (
            "servicedirectory",
            "namespaces.services.endpoints.create" | "namespaces.services.endpoints.patch",
        ) => endpoint(body)?,
        ("networkconnectivity", "spokes.create") => spoke(body)?,
        (
            "networkconnectivity",
            "spokes.gatewayAdvertisedRoutes.create" | "spokes.gatewayAdvertisedRoutes.patch",
        ) => route(body, create)?,
        ("networkmanagement", "networkMonitoringProviders.create") => {
            if text(body, "providerType") == "PROVIDER_TYPE_UNSPECIFIED" {
                return Err(invalid("Field 'providerType' must be EXTERNAL."));
            }
        }
        ("ids", "endpoints.create") => specified(body, "severity")?,
        ("networksecurity", "securityProfiles.create") => profile(body)?,
        ("networksecurity", "securityProfiles.patch") => {
            if given(body, &PROFILES.map(|(_, field)| field)) > 1 {
                return Err(invalid(
                    "A security profile configures exactly one profile type.",
                ));
            }
        }
        ("networksecurity", "gatewaySecurityPolicies.rules.create") => {
            specified(body, "basicProfile")?;
        }
        ("networksecurity", "addressGroups.create" | "addressGroups.patch") => {
            address_group(body, create)?;
        }
        ("networkservices", "gateways.create" | "gateways.patch") => gateway(body, create)?,
        // The simulator stores no log entries, so a lock on their retention
        // would promise nothing.
        ("logging", "buckets.create" | "buckets.patch") => {
            if yes(body, "locked") {
                return Err(invalid(
                    "Locking log buckets is not supported by the simulator.",
                ));
            }
        }
        ("monitoring", "alertPolicies.create" | "alertPolicies.patch") => {
            drop_records(body, &["creationRecord", "mutationRecord", "validity"]);
        }
        ("monitoring", "notificationChannels.create" | "notificationChannels.patch") => {
            channel(body, create)?;
        }
        ("monitoring", "uptimeCheckConfigs.create" | "uptimeCheckConfigs.patch") => {
            uptime(body, create)?;
        }
        _ => return Ok(false),
    }
    Ok(true)
}
