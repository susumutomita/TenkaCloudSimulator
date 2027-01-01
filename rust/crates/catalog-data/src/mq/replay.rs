//! What makes two CreateBroker requests the same one. Passwords have no part
//! in it, so nothing that comes from one is hashed or stored. A replay that
//! differs in a password alone answers with the existing broker.
use super::rules::{STRATEGY, flag};
use tenka_sim_aws_catalog::{
    attach::text,
    dispatch::Fields,
    raw::{Fault, Raw},
    store,
    value::Canonical,
};

const MEMBERS: [&str; 17] = [
    "BrokerName",
    "EngineType",
    "EngineVersion",
    "HostInstanceType",
    "DeploymentMode",
    "PubliclyAccessible",
    "AutoMinorVersionUpgrade",
    "AuthenticationStrategy",
    "StorageType",
    "SubnetIds",
    "SecurityGroups",
    "MaintenanceWindowStartTime",
    "Configuration",
    "EncryptionOptions",
    "Logs",
    "Tags",
    "DataReplicationMode",
];
const WINDOW: &str = "MaintenanceWindowStartTime";

fn sent(input: &Fields) -> Fields {
    let sent = |member: &&str| Some((String::from(*member), input.get(*member)?.clone()));
    MEMBERS.iter().filter_map(sent).collect()
}

fn users(input: &Fields, identity: impl Fn(&Fields) -> Fields) -> Raw {
    let users = match input.get("Users") {
        Some(Raw::Array(users)) => users.as_slice(),
        _ => &[],
    };
    let users = users.iter().filter_map(|user| match user {
        Raw::Object(user) => Some(Raw::Object(identity(user))),
        _ => None,
    });
    Raw::Array(users.collect())
}

/// Whether a member says what its absence says too.
fn same_as_omitted(member: &str, value: &Raw) -> bool {
    match (member, value) {
        ("AuthenticationStrategy", Raw::String(strategy)) => strategy == STRATEGY,
        ("AutoMinorVersionUpgrade", Raw::Bool(on)) => *on,
        ("DataReplicationMode", Raw::String(mode)) => mode == "NONE",
        ("Logs", Raw::Object(logs)) => {
            flag(logs, "General") != Some(true) && flag(logs, "Audit") != Some(true)
        }
        ("Tags", Raw::Object(tags)) => tags.is_empty(),
        ("SubnetIds", Raw::Array(subnets)) => subnets.is_empty(),
        _ => false,
    }
}

fn identity(input: &Fields) -> Fields {
    let mut out = sent(input);
    out.retain(|member, value| !same_as_omitted(member, value));
    if let Some(Raw::Object(window)) = out.get_mut(WINDOW)
        && matches!(text(window, "TimeZone"), "" | "UTC")
    {
        window.remove("TimeZone");
    }
    let users = users(input, |user| {
        let mut out = Fields::from([("Username".into(), member(user, "Username"))]);
        if flag(user, "ConsoleAccess") == Some(true) {
            out.insert("ConsoleAccess".into(), Raw::Bool(true));
        }
        if let Some(Raw::Array(groups)) = user.get("Groups")
            && !groups.is_empty()
        {
            out.insert("Groups".into(), Raw::Array(groups.clone()));
        }
        out
    });
    out.insert("Users".into(), users);
    out
}

fn member(user: &Fields, name: &str) -> Raw {
    user.get(name).cloned().unwrap_or(Raw::Null)
}

fn digest(identity: Fields) -> Result<String, Fault> {
    let identity = identity
        .into_iter()
        .map(|(member, value)| (member, Canonical::Document(value)))
        .collect();
    store::fingerprint(&identity, &[])
}

pub(super) fn fingerprint(input: &Fields) -> Result<String, Fault> {
    digest(identity(input))
}

/// The fingerprints that brokers of earlier releases have for the same
/// request: with the maintenance window as it was sent, and with every member
/// as it was sent and null for what a user does not have.
pub(super) fn earlier(input: &Fields) -> Result<[String; 2], Fault> {
    let mut zone = identity(input);
    if let Some(window) = input.get(WINDOW) {
        zone.insert(WINDOW.into(), window.clone());
    }
    let mut whole = sent(input);
    if text(&whole, "DataReplicationMode") == "NONE" {
        whole.remove("DataReplicationMode");
    }
    let users = users(input, |user| {
        ["Username", "ConsoleAccess", "Groups"]
            .map(|name| (name.into(), member(user, name)))
            .into()
    });
    whole.insert("Users".into(), users);
    Ok([digest(zone)?, digest(whole)?])
}
