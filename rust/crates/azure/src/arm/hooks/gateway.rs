//! Application gateways and their web application firewall policies.
use super::{
    Change, Check,
    network::{named, unsuitable, within},
};
use crate::arm::{
    Result,
    call::Call,
    elements::{At, Parts, at, link},
    refuse,
    related::{Derive, identifiers},
    store::referrers,
    value::{
        any_of, assign, collect, flag, lookup, objects, present, same, steps, text, texts, whole,
    },
};
use rusqlite::Transaction;
use serde_json::Value;
use std::{
    collections::{BTreeMap, BTreeSet},
    net::IpAddr,
};
use tenka_sim_rules::{
    azure::{
        gateway::{capacity, path_pattern, vault_secret, web_address},
        network::{address_or_prefix, host_name, is_address},
    },
    policy::lower,
};

pub(super) const GATEWAY: &str = "Microsoft.Network/applicationGateways";
const WAF: &str = "ApplicationGatewayWebApplicationFirewallPolicies";

pub(super) fn rule(name: &str) -> Option<Check> {
    Some(match name {
        "applicationGateways" => gateway,
        WAF => policy,
        _ => return None,
    })
}

pub(super) fn derived(kind: &str, member: &str) -> Option<Derive> {
    Some(match (kind, member) {
        (WAF, "applicationGateways") => Derive::Other(gateways_with),
        (WAF, "httpListeners") => Derive::Users(&["httpListeners"]),
        (WAF, "pathBasedRules") => Derive::Users(&["pathRules"]),
        _ => return None,
    })
}

/// The gateways that use a policy for all of their sites.
fn gateways_with(_: &Call<'_>, tx: &Transaction<'_>, key: &str) -> Result<Option<Value>> {
    let mut list = referrers(tx, key, &lower(GATEWAY), "")?;
    list.retain(|gateway| same(text(gateway, "properties.firewallPolicy.id"), key));
    Ok((!list.is_empty()).then(|| identifiers(&list)))
}

fn gateway(c: &mut Change<'_>) -> Result<()> {
    let sku = c.text("properties.sku.name").to_owned();
    if !any_of(&sku, &["Standard_v2", "WAF_v2"]) {
        return Err(refuse(
            "Member 'properties.sku.name' must be Standard_v2 or WAF_v2; the other SKUs are not simulated.",
        ));
    }
    let tier = c.text("properties.sku.tier");
    if tier.is_empty() {
        assign(c.document, "properties.sku.tier", sku.as_str());
    } else if tier != sku {
        return Err(unsuitable(
            "Member 'properties.sku.tier' must be the same as 'properties.sku.name'.",
        ));
    }
    let scale = |member: &str| {
        whole(
            c.document,
            &format!("properties.autoscaleConfiguration.{member}"),
        )
    };
    capacity(
        whole(c.document, "properties.sku.capacity"),
        scale("minCapacity"),
        scale("maxCapacity"),
    )
    .map_err(unsuitable)?;
    policies(c, sku == "WAF_v2")?;
    let mut parts = Parts::default();
    addresses(c, &mut parts)?;
    backends(c, &mut parts)?;
    listeners(c, &mut parts)?;
    rules(c, &mut parts)
}

/// Only the SKU that has a firewall can use policies. A firewall that once had
/// a policy always has one.
fn policies(c: &Change<'_>, firewall: bool) -> Result<()> {
    let whole = "properties.firewallPolicy.id";
    if !firewall {
        for path in [
            whole,
            "properties.httpListeners[].properties.firewallPolicy.id",
            "properties.urlPathMaps[].properties.pathRules[].properties.firewallPolicy.id",
        ] {
            if !collect(c.document, &steps(path)).is_empty() {
                return Err(unsuitable(
                    "Only an application gateway with the SKU WAF_v2 can use a Web Application Firewall policy.",
                ));
            }
        }
    } else if c.text(whole).is_empty() && !text(c.previous, whole).is_empty() {
        return Err(unsuitable(
            "The Web Application Firewall policy of an application gateway can be replaced but not taken away.",
        ));
    }
    Ok(())
}

fn addresses(c: &mut Change<'_>, parts: &mut Parts) -> Result<()> {
    let places = parts.add(c.document, "gatewayIPConfigurations", &[])?;
    let [place] = places.as_slice() else {
        return Err(unsuitable(
            "An application gateway needs one gatewayIPConfiguration.",
        ));
    };
    let subnet = text(at(c.document, place), "properties.subnet.id").to_owned();
    c.shared_subnet(&subnet)?;
    let mut kinds = BTreeSet::new();
    for place in parts.add(c.document, "frontendIPConfigurations", &[])? {
        if !kinds.insert(frontend(c, &place, &subnet)?) {
            return Err(unsuitable(
                "An application gateway has at most one public and one private frontend for each IP version.",
            ));
        }
    }
    let mut taken = BTreeSet::new();
    for place in parts.add(c.document, "frontendPorts", &[])? {
        let port = at(c.document, &place);
        let number = whole(port, "properties.port").unwrap_or_default();
        if !(1..=65535).contains(&number) || !taken.insert(number) {
            return Err(unsuitable(format!(
                "The frontend port '{}' needs a unique port between 1 and 65535.",
                named(port)
            )));
        }
    }
    Ok(())
}

/// Check one frontend of a gateway. Returns its kind, of which there can be
/// only one.
fn frontend(c: &mut Change<'_>, place: &str, subnet: &str) -> Result<String> {
    let own = at(c.document, place).clone();
    let name = named(&own);
    let address = text(&own, "properties.publicIPAddress.id");
    let private = text(&own, "properties.subnet.id");
    if address.is_empty() == private.is_empty() {
        return Err(unsuitable(format!(
            "The frontend '{name}' needs either a publicIPAddress or a subnet."
        )));
    }
    if !address.is_empty() {
        c.public_ip(address, &["Standard"])?;
        let found = c.resource(address)?;
        let version = text(&found, "properties.publicIPAddressVersion");
        return Ok(format!("public {version}"));
    }
    if !same(private, subnet) {
        return Err(unsuitable(format!(
            "The private frontend '{name}' must be in the subnet of the application gateway."
        )));
    }
    c.private_address(place)?;
    match text(&own, "properties.privateIPAddress").parse() {
        Ok(IpAddr::V4(_)) => Ok("private".into()),
        Ok(IpAddr::V6(_)) => Ok("private IPv6".into()),
        Err(_) => Err(unsuitable(format!(
            "The private frontend '{name}' needs a Static privateIPAddress."
        ))),
    }
}

fn backends(c: &mut Change<'_>, parts: &mut Parts) -> Result<()> {
    for place in parts.add(c.document, "backendAddressPools", &[])? {
        let pool = at(c.document, &place);
        for backend in objects(pool, &steps("properties.backendAddresses[]")) {
            let (host, address) = (text(backend, "fqdn"), text(backend, "ipAddress"));
            if host.is_empty() == address.is_empty()
                || !address.is_empty() && !is_address(address)
                || !host.is_empty() && !host_name(host, false)
            {
                return Err(unsuitable(format!(
                    "Each backend address of '{}' needs either an fqdn or an ipAddress.",
                    named(pool)
                )));
            }
        }
    }
    for place in parts.add(c.document, "probes", &[])? {
        let probe = at(c.document, &place);
        let picked = flag(
            probe,
            "properties.pickHostNameFromBackendHttpSettings",
            true,
        );
        if !any_of(text(probe, "properties.protocol"), &["Http", "Https"])
            || !text(probe, "properties.path").starts_with('/')
            || picked != text(probe, "properties.host").is_empty()
        {
            return Err(unsuitable(format!(
                "The probe '{}' needs the protocol Http or Https, a path that starts with '/', and either a host or pickHostNameFromBackendHttpSettings.",
                named(probe)
            )));
        }
        for (member, high) in [
            ("interval", 86400),
            ("timeout", 86400),
            ("unhealthyThreshold", 20),
            ("port", 65535),
        ] {
            within(probe, &format!("properties.{member}"), 1, high)?;
        }
    }
    for place in parts.add(c.document, "backendHttpSettingsCollection", &[])? {
        let setting = at(c.document, &place);
        if whole(setting, "properties.port").is_none()
            || !any_of(text(setting, "properties.protocol"), &["Http", "Https"])
        {
            return Err(unsuitable(format!(
                "The backend HTTP settings '{}' need a port and the protocol Http or Https.",
                named(setting)
            )));
        }
        within(setting, "properties.port", 1, 65535)?;
        within(setting, "properties.requestTimeout", 1, 86400)?;
        if flag(setting, "properties.pickHostNameFromBackendAddress", true)
            && !text(setting, "properties.hostName").is_empty()
        {
            return Err(unsuitable(format!(
                "The backend HTTP settings '{}' have either a hostName or pickHostNameFromBackendAddress.",
                named(setting)
            )));
        }
        parts.target(c.document, &place, "probe", "probes")?;
    }
    Ok(())
}

fn listeners(c: &mut Change<'_>, parts: &mut Parts) -> Result<()> {
    let certificates = parts.add(c.document, "sslCertificates", &[])?;
    let assigned = lookup(c.document, "identity.userAssignedIdentities")
        .and_then(Value::as_object)
        .map_or(0, |identities| identities.len());
    let kind = c.text("identity.type");
    if assigned > 1 || !kind.is_empty() && !any_of(kind, &["None", "UserAssigned"]) {
        return Err(unsuitable(
            "An application gateway uses at most one managed identity, which is user-assigned.",
        ));
    }
    for place in certificates {
        let certificate = at(c.document, &place);
        if assigned == 0 || !vault_secret(text(certificate, "properties.keyVaultSecretId")) {
            return Err(unsuitable(format!(
                "The certificate '{}' needs a keyVaultSecretId such as https://myvault.vault.azure.net/secrets/mysecret, and the application gateway a user-assigned identity.",
                named(certificate)
            )));
        }
    }
    let (mut protocols, mut sites) = (BTreeMap::new(), BTreeSet::new());
    for place in parts.add(c.document, "httpListeners", &[])? {
        listener(c.document, parts, &place, &mut protocols, &mut sites)?;
    }
    Ok(())
}

/// Check one listener against those before it: the protocol of each frontend
/// with its port, and the host names there.
fn listener(
    document: &mut Value,
    parts: &Parts,
    place: &str,
    protocols: &mut BTreeMap<String, String>,
    sites: &mut BTreeSet<String>,
) -> Result<()> {
    let mut target =
        |member: &str, collection: &str| parts.target(document, place, member, collection);
    let frontend = target("frontendIPConfiguration", "frontendIPConfigurations")?;
    let port = target("frontendPort", "frontendPorts")?;
    let certificate = target("sslCertificate", "sslCertificates")?;
    let listener = at(document, place);
    let name = named(listener);
    let protocol = text(listener, "properties.protocol");
    let needs = || {
        unsuitable(format!(
            "The listener '{name}' needs a frontendIPConfiguration, a frontendPort, the protocol Http or Https, and an sslCertificate exactly for Https."
        ))
    };
    let (Some(frontend), Some(port)) = (frontend, port) else {
        return Err(needs());
    };
    if !any_of(protocol, &["Http", "Https"]) || (protocol == "Https") != certificate.is_some() {
        return Err(needs());
    }
    let here = format!(
        "{} {}",
        text(at(document, &frontend), "id"),
        text(at(document, &port), "id")
    );
    if protocols
        .insert(here.clone(), protocol.to_owned())
        .is_some_and(|before| before != protocol)
    {
        return Err(unsuitable(format!(
            "The listener '{name}' uses the frontend and port of a listener with another protocol."
        )));
    }
    let mut hosts = texts(listener, "properties.hostNames");
    let single = text(listener, "properties.hostName");
    if !single.is_empty() && !hosts.is_empty() || hosts.len() > 5 {
        return Err(unsuitable(format!(
            "The listener '{name}' has either a hostName or at most 5 hostNames."
        )));
    }
    if !single.is_empty() {
        hosts.push(single);
    }
    if let Some(host) = hosts.iter().find(|host| !host_name(host, true)) {
        return Err(unsuitable(format!(
            "The host name '{host}' of the listener '{name}' is not valid."
        )));
    }
    if hosts.is_empty() {
        hosts.push("");
    }
    for host in hosts {
        if !sites.insert(format!("{here} {}", lower(host))) {
            return Err(unsuitable(format!(
                "The listener '{name}' uses the frontend, port and host name of another listener."
            )));
        }
    }
    Ok(())
}

/// Resolve where a rule or path sends requests: to a pool with settings, or to
/// a redirection. `member` names the members of this kind of rule.
fn destination(
    document: &mut Value,
    parts: &Parts,
    rule: &str,
    member: fn(&str) -> String,
    users: &str,
) -> Result<()> {
    let mut target =
        |name: &str, collection: &str| parts.target(document, rule, &member(name), collection);
    let pool = target("backendAddressPool", "backendAddressPools")?;
    let settings = target("backendHttpSettings", "backendHttpSettingsCollection")?;
    let redirect = target("redirectConfiguration", "redirectConfigurations")?;
    target("rewriteRuleSet", "rewriteRuleSets")?;
    let fits = match redirect {
        Some(_) => pool.is_none() && settings.is_none(),
        None => pool.is_some() && settings.is_some(),
    };
    if !fits {
        return Err(unsuitable(format!(
            "'{}' needs either a backend address pool with backend HTTP settings, or a redirectConfiguration.",
            named(at(document, rule))
        )));
    }
    link(document, redirect.as_ref(), users, rule)
}

/// The member of a URL path map for requests that no path rule takes.
fn default(member: &str) -> String {
    let (first, rest) = member.split_at(1);
    format!("default{}{rest}", first.to_ascii_uppercase())
}

fn rules(c: &mut Change<'_>, parts: &mut Parts) -> Result<()> {
    let users = ["requestRoutingRules", "urlPathMaps", "pathRules"];
    for place in parts.add(c.document, "redirectConfigurations", &users)? {
        let listener = parts.target(c.document, &place, "targetListener", "httpListeners")?;
        let redirect = at(c.document, &place);
        let to = text(redirect, "properties.targetUrl");
        if listener.is_none() == to.is_empty()
            || text(redirect, "properties.redirectType").is_empty()
            || !to.is_empty() && !web_address(to)
        {
            return Err(unsuitable(format!(
                "The redirect configuration '{}' needs a redirectType and either a targetListener or an HTTP or HTTPS targetUrl.",
                named(redirect)
            )));
        }
    }
    parts.add(c.document, "rewriteRuleSets", &[])?;
    for place in parts.add(c.document, "urlPathMaps", &[])? {
        path_map(c.document, parts, &place)?;
    }
    let places = parts.add(c.document, "requestRoutingRules", &[])?;
    let (mut priorities, mut served) = (BTreeSet::new(), BTreeSet::new());
    for place in &places {
        let rule = at(c.document, place);
        let name = named(rule).to_owned();
        let priority = whole(rule, "properties.priority");
        if priority.is_none_or(|priority| !priorities.insert(priority)) {
            return Err(unsuitable(format!(
                "The rule '{name}' needs a priority that no other rule of the application gateway has."
            )));
        }
        let listener = parts.target(c.document, place, "httpListener", "httpListeners")?;
        if listener.is_none_or(|listener| !served.insert(listener)) {
            return Err(unsuitable(format!(
                "The rule '{name}' needs a httpListener that no other rule of the application gateway has."
            )));
        }
        let paths = parts.target(c.document, place, "urlPathMap", "urlPathMaps")?;
        match (text(at(c.document, place), "properties.ruleType"), paths) {
            ("Basic", None) => destination(
                c.document,
                parts,
                place,
                str::to_owned,
                "requestRoutingRules",
            )?,
            ("Basic", Some(_)) => {
                return Err(unsuitable(format!(
                    "The rule '{name}' of the type Basic cannot have a urlPathMap."
                )));
            }
            ("PathBasedRouting", Some(_)) => {}
            ("PathBasedRouting", None) => {
                return Err(unsuitable(format!(
                    "The rule '{name}' of the type PathBasedRouting needs a urlPathMap."
                )));
            }
            _ => {
                return Err(refuse(format!(
                    "The ruleType of '{name}' must be Basic or PathBasedRouting; advanced routing is not simulated."
                )));
            }
        }
    }
    if places.is_empty() {
        return Err(unsuitable(
            "An application gateway needs a request routing rule.",
        ));
    }
    Ok(())
}

fn path_map(document: &mut Value, parts: &mut Parts, place: &At) -> Result<()> {
    destination(document, parts, place, default, "urlPathMaps")?;
    let paths = parts.below(document, place, "pathRules", "pathRules", &[])?;
    if paths.is_empty() {
        return Err(unsuitable(format!(
            "The URL path map '{}' needs a path rule.",
            named(at(document, place))
        )));
    }
    for place in &paths {
        let rule = at(document, place);
        let patterns = texts(rule, "properties.paths");
        if let Some(pattern) = patterns.iter().find(|pattern| !path_pattern(pattern)) {
            return Err(unsuitable(format!(
                "The path '{pattern}' of '{}' must start with '/', have a '*' only at the end, and have no '?' or '#'.",
                named(rule)
            )));
        }
        if patterns.is_empty() {
            return Err(unsuitable(format!(
                "The path rule '{}' needs a path.",
                named(rule)
            )));
        }
        destination(document, parts, place, str::to_owned, "pathRules")?;
    }
    Ok(())
}

fn policy(c: &mut Change<'_>) -> Result<()> {
    let rules = objects(c.document, &steps("properties.customRules[]"));
    if rules.len() > 100 {
        return Err(unsuitable(
            "A Web Application Firewall policy has at most 100 custom rules.",
        ));
    }
    let (mut names, mut priorities) = (BTreeSet::new(), BTreeSet::new());
    for rule in rules {
        let name = named(rule);
        let priority = whole(rule, "priority").unwrap_or_default();
        if !(1..=100).contains(&priority)
            || !priorities.insert(priority)
            || !name.is_empty() && !names.insert(lower(name))
        {
            return Err(unsuitable(format!(
                "The custom rule '{name}' needs a unique priority between 1 and 100, and a unique name."
            )));
        }
        custom_rule(rule)?;
    }
    let mut sets = BTreeSet::new();
    for set in objects(
        c.document,
        &steps("properties.managedRules.managedRuleSets[]"),
    ) {
        let kind = text(set, "ruleSetType");
        if !sets.insert(lower(kind)) {
            return Err(unsuitable(format!(
                "The managed rule set '{kind}' is used twice."
            )));
        }
    }
    Ok(())
}

fn custom_rule(rule: &Value) -> Result<()> {
    let name = named(rule);
    let groups = objects(rule, &steps("groupByUserSession[]"));
    match text(rule, "ruleType") {
        "RateLimitRule" => {
            if whole(rule, "rateLimitThreshold").is_none_or(|threshold| threshold < 1)
                || text(rule, "rateLimitDuration").is_empty()
                || groups.is_empty()
            {
                return Err(unsuitable(format!(
                    "The rate limit rule '{name}' needs a rateLimitThreshold, a rateLimitDuration and groupByUserSession."
                )));
            }
        }
        "MatchRule" => {
            if present(rule, "rateLimitThreshold")
                || present(rule, "rateLimitDuration")
                || !groups.is_empty()
            {
                return Err(unsuitable(format!(
                    "Only a rule of the type RateLimitRule can have a rate limit; '{name}' has another type."
                )));
            }
        }
        _ => {
            return Err(unsuitable(format!(
                "The ruleType of '{name}' must be MatchRule or RateLimitRule."
            )));
        }
    }
    let conditions = objects(rule, &steps("matchConditions[]"));
    if conditions.is_empty() {
        return Err(unsuitable(format!(
            "The custom rule '{name}' needs a match condition."
        )));
    }
    for condition in conditions {
        let variables = objects(condition, &steps("matchVariables[]"));
        let values = texts(condition, "matchValues");
        let operator = text(condition, "operator");
        if variables.is_empty() || (operator == "Any") != values.is_empty() {
            return Err(unsuitable(format!(
                "Each match condition of '{name}' needs a match variable, and match values unless the operator is Any."
            )));
        }
        if operator != "IPMatch" {
            continue;
        }
        if variables
            .iter()
            .any(|variable| text(variable, "variableName") != "RemoteAddr")
        {
            return Err(unsuitable(format!(
                "The operator IPMatch of '{name}' can only be used with the match variable RemoteAddr."
            )));
        }
        if let Some(value) = values.iter().find(|value| !address_or_prefix(value)) {
            return Err(unsuitable(format!(
                "The match value '{value}' of '{name}' is not an IP address or range."
            )));
        }
    }
    Ok(())
}
