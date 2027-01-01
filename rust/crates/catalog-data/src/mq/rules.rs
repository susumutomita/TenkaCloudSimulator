//! What Amazon MQ allows in a request. These functions take values and answer
//! with values or the refusal.
use super::{broker::Broker, invalid, unsupported};
use std::{collections::BTreeSet, ops::RangeInclusive};
use tenka_sim_aws_catalog::{attach::text, dispatch::Fields, raw::Raw, value::Failure};

/// Simulator choices, not AWS quotas.
pub(super) const BROKERS: i64 = 50;
pub(super) const CONFIGURATIONS: i64 = 100;
pub(super) const REVISIONS: i64 = 100;
pub(super) const USERS: usize = 100;
const TAGS: usize = 50;
const GROUPS: usize = 20;

pub(super) fn flag(fields: &Fields, member: &str) -> Option<bool> {
    match fields.get(member) {
        Some(Raw::Bool(flag)) => Some(*flag),
        _ => None,
    }
}

pub(super) fn strings(value: Option<&Raw>) -> Vec<String> {
    let Some(Raw::Array(items)) = value else {
        return Vec::new();
    };
    items
        .iter()
        .filter_map(|item| match item {
            Raw::String(text) => Some(text.clone()),
            _ => None,
        })
        .collect()
}

/// Letters, digits and these characters.
pub(super) fn word(text: &str, length: RangeInclusive<usize>, others: &[u8]) -> bool {
    length.contains(&text.len())
        && text
            .bytes()
            .all(|c| c.is_ascii_alphanumeric() || others.contains(&c))
}

pub(super) fn tags(input: &Fields) -> Result<std::collections::BTreeMap<String, String>, Failure> {
    let Some(Raw::Object(tags)) = input.get("Tags") else {
        return Ok(Default::default());
    };
    if tags.len() > TAGS {
        return Err(super::refused(
            "tags",
            format!("At most {TAGS} tags are supported per resource."),
        ));
    }
    if tags.contains_key("") {
        return Err(invalid("A tag key must not be empty."));
    }
    Ok(tags
        .keys()
        .map(|key| (key.clone(), text(tags, key).into()))
        .collect())
}

/// The members of a broker request that ask for something that does not exist
/// here.
pub(super) fn supported(input: &Fields, members: &[&str]) -> Result<(), Failure> {
    for member in members {
        if input.contains_key(*member) {
            return Err(unsupported(format!(
                "{member} is not supported by the simulator."
            )));
        }
    }
    if !matches!(text(input, "DataReplicationMode"), "" | "NONE") {
        return Err(unsupported(
            "Data replication is not supported; only DataReplicationMode NONE is accepted.",
        ));
    }
    strategy(input)?;
    if let Some(Raw::Object(logs)) = input.get("Logs")
        && (flag(logs, "General") == Some(true) || flag(logs, "Audit") == Some(true))
    {
        return Err(unsupported(
            "CloudWatch log delivery is not supported; Logs may only disable logging.",
        ));
    }
    Ok(())
}

pub(super) const STRATEGY: &str = "SIMPLE";

pub(super) fn strategy(input: &Fields) -> Result<(), Failure> {
    if !matches!(text(input, "AuthenticationStrategy"), "" | STRATEGY) {
        return Err(unsupported(
            "Only the SIMPLE authentication strategy is supported.",
        ));
    }
    Ok(())
}

/// A `major.minor` series or a `major.minor.patch` release. Whether AWS
/// offers it is not checked.
fn version(text: &str) -> Option<Vec<u64>> {
    let parts = text
        .split('.')
        .map(|part| {
            let digits = part.bytes().all(|c| c.is_ascii_digit())
                && (part.len() == 1 || !part.starts_with('0'));
            part.parse().ok().filter(|_| digits)
        })
        .collect::<Option<Vec<u64>>>()?;
    matches!(parts.len(), 2 | 3).then_some(parts)
}

pub(super) fn upgrade(broker: &Broker) -> Result<(), Failure> {
    const FORM: &str = "EngineVersion must be major.minor or major.minor.patch.";
    let current = version(&broker.engine_version);
    let pending = &broker.pending_engine_version;
    // A broker saved before the syntax was checked may need a valid replacement.
    if !broker.engine_version.is_empty() && current.is_none() && pending.is_empty() {
        return Err(invalid(FORM));
    }
    let mut versions = Vec::from_iter(current.clone());
    if !pending.is_empty() {
        let next = version(pending).ok_or_else(|| invalid(FORM))?;
        // A series does not name a patch, so only the parts of both count.
        let lower = current.as_ref().is_some_and(|current| {
            let parts = current.len().min(next.len());
            next[..parts] < current[..parts]
        });
        if lower {
            return Err(invalid(
                "EngineVersion cannot be lower than the current broker version.",
            ));
        }
        versions.push(next);
    }
    if broker.auto_minor_version_upgrade {
        return Ok(());
    }
    // The switch takes effect at once, before a pending upgrade is applied.
    if current.is_none() {
        return Err(invalid(
            "EngineVersion is required when AutoMinorVersionUpgrade is false: the simulator does not know the default latest version, which may require the upgrade.",
        ));
    }
    let automatic: [u64; 2] = match broker.engine_type.as_str() {
        "ACTIVEMQ" => [5, 18],
        "RABBITMQ" => [3, 13],
        _ => return Ok(()),
    };
    if versions.iter().any(|version| version[..2] >= automatic[..]) {
        return Err(invalid(
            "AutoMinorVersionUpgrade must be true for ActiveMQ 5.18 and above and RabbitMQ 3.13 and above.",
        ));
    }
    Ok(())
}

/// The stored form of a maintenance window.
pub(super) fn maintenance(value: &Raw) -> Result<Fields, Failure> {
    let none = Fields::new();
    let window = match value {
        Raw::Object(window) => window,
        _ => &none,
    };
    if !matches!(text(window, "TimeZone"), "" | "UTC") {
        return Err(invalid("Only the UTC time zone is supported."));
    }
    let time = matches!(
        text(window, "TimeOfDay").as_bytes(),
        [b'0'..=b'1', b'0'..=b'9', b':', b'0'..=b'5', b'0'..=b'9']
            | [b'2', b'0'..=b'3', b':', b'0'..=b'5', b'0'..=b'9']
    );
    if !time {
        return Err(invalid("TimeOfDay must use the 24-hour HH:MM format."));
    }
    let part = |member: &str| window.get(member).cloned().unwrap_or(Raw::Null);
    Ok(Fields::from([
        ("DayOfWeek".into(), part("DayOfWeek")),
        ("TimeOfDay".into(), part("TimeOfDay")),
        ("TimeZone".into(), Raw::String("UTC".into())),
    ]))
}

pub(super) fn security_groups(input: &Fields, most: usize) -> Result<Option<Vec<String>>, Failure> {
    if !input.contains_key("SecurityGroups") {
        return Ok(None);
    }
    let groups = strings(input.get("SecurityGroups"));
    if groups.is_empty() || groups.len() > most {
        return Err(invalid(format!(
            "SecurityGroups must hold 1 to {most} groups."
        )));
    }
    if groups.iter().any(|group| !(1..=255).contains(&group.len())) {
        return Err(invalid(
            "A security group identifier must be 1 to 255 characters.",
        ));
    }
    Ok(Some(groups))
}

/// The subnets that a deployment mode needs.
pub(super) fn deployment(broker: &Broker) -> Result<(), Failure> {
    let (mode, engine) = (broker.deployment_mode.as_str(), broker.engine_type.as_str());
    let subnets = broker.subnet_ids.len();
    let of = |name| {
        invalid(format!(
            "{mode} is a deployment mode of {name} brokers only."
        ))
    };
    match mode {
        "CLUSTER_MULTI_AZ" if engine != "RABBITMQ" => Err(of("RabbitMQ")),
        "ACTIVE_STANDBY_MULTI_AZ" if engine != "ACTIVEMQ" => Err(of("ActiveMQ")),
        "SINGLE_INSTANCE" if subnets != 1 => {
            Err(invalid("A SINGLE_INSTANCE deployment requires one subnet."))
        }
        "ACTIVE_STANDBY_MULTI_AZ" if subnets != 2 => Err(invalid(
            "An ACTIVE_STANDBY_MULTI_AZ ActiveMQ deployment requires two subnets.",
        )),
        "CLUSTER_MULTI_AZ" if !broker.publicly_accessible && subnets < 1 => Err(invalid(
            "A CLUSTER_MULTI_AZ RabbitMQ deployment without public accessibility requires at least one subnet.",
        )),
        _ => Ok(()),
    }
}

fn password(password: &str) -> Result<(), Failure> {
    if password.chars().count() < 12 || password.contains([',', ':', '=']) {
        return Err(invalid(
            "A password must be at least 12 characters and must not contain commas, colons or equal signs.",
        ));
    }
    if password.chars().collect::<BTreeSet<_>>().len() < 4 {
        return Err(invalid(
            "A password must contain at least 4 unique characters.",
        ));
    }
    Ok(())
}

/// What is kept of a user: never the password or that there is one.
pub(super) struct User {
    pub name: String,
    pub console: bool,
    pub groups: Vec<String>,
}

pub(super) fn user(engine: &str, input: &Fields) -> Result<User, Failure> {
    let name = text(input, "Username");
    if engine == "RABBITMQ" {
        if !word(name, 2..=100, b"._-") || name == "guest" {
            return Err(invalid(
                "A RabbitMQ username is 2-100 letters, digits, dashes, periods or underscores and is not guest.",
            ));
        }
        for member in ["ConsoleAccess", "Groups"] {
            if input.contains_key(member) {
                return Err(invalid(format!(
                    "{member} does not apply to RabbitMQ brokers."
                )));
            }
        }
    } else if !word(name, 2..=100, b"._~-") {
        return Err(invalid(
            "An ActiveMQ username is 2-100 letters, digits, dashes, periods, underscores or tildes.",
        ));
    }
    if let Some(Raw::String(text)) = input.get("Password") {
        password(text)?;
    }
    if flag(input, "ReplicationUser") == Some(true) {
        return Err(unsupported("Data replication users are not supported."));
    }
    let groups = strings(input.get("Groups"));
    if groups.len() > GROUPS {
        return Err(invalid(format!(
            "A user belongs to at most {GROUPS} groups."
        )));
    }
    if groups.iter().any(|group| !word(group, 2..=100, b"._~-")) {
        return Err(invalid(
            "A group is 2-100 letters, digits, dashes, periods, underscores or tildes.",
        ));
    }
    Ok(User {
        name: name.into(),
        console: flag(input, "ConsoleAccess") == Some(true),
        groups,
    })
}

/// The users of a new broker.
pub(super) fn users(engine: &str, value: Option<&Raw>) -> Result<Vec<User>, Failure> {
    let list = match value {
        Some(Raw::Array(list)) => list.as_slice(),
        _ => &[],
    };
    if list.len() > USERS || (engine == "RABBITMQ" && list.len() != 1) {
        return Err(invalid(format!(
            "An ActiveMQ broker takes at most {USERS} users; a RabbitMQ broker takes exactly one administrative user."
        )));
    }
    let mut users = Vec::<User>::new();
    for item in list {
        let Raw::Object(item) = item else { continue };
        let user = user(engine, item)?;
        if users.iter().any(|other| other.name == user.name) {
            return Err(invalid(format!("Username {} is listed twice.", user.name)));
        }
        users.push(user);
    }
    Ok(users)
}

/// The number of a revision in the path of a request.
pub(super) fn revision(text: &str) -> Result<i64, Failure> {
    let valid =
        text.len() <= 9 && !text.starts_with('0') && text.bytes().all(|c| c.is_ascii_digit());
    text.parse()
        .ok()
        .filter(|_| valid)
        .ok_or_else(|| invalid("ConfigurationRevision must be a positive integer."))
}
