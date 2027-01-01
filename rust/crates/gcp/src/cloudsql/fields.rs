//! What the API reads of its messages.
use super::{Error, invalid};
use crate::message::{self, Fields, Kind};
use regex::Regex;
use serde_json::{Map, Value};
use std::sync::LazyLock;
use tenka_sim_rules::gcp::cloudsql::{Collection, Instance, MOST_TEXT, Unicode};

const SCOPE: &str = "the simulator stores a part of the instance settings and has no database server, replica or address.";

/// Keeps only that there is a password.
fn password(given: &Value) -> Result<Value, &'static str> {
    match given {
        Value::String(text) if (1..=MOST_TEXT).contains(&text.len()) => Ok(true.into()),
        _ => Err("A password must be a text of 1 to 1024 bytes."),
    }
}

// The output-only members are read too: a returned resource can be sent again.
const INSTANCE: Fields = &[
    ("name", Kind::Text),
    ("region", Kind::Text),
    ("databaseVersion", Kind::Text),
    ("settings", Kind::Object(SETTINGS)),
    ("rootPassword", Kind::Check(password)),
    ("kind", Kind::Text),
    ("state", Kind::Text),
    ("project", Kind::Text),
    ("instanceType", Kind::Text),
    ("backendType", Kind::Text),
    ("connectionName", Kind::Text),
    ("createTime", Kind::Text),
    ("selfLink", Kind::Text),
];
const SETTINGS: Fields = &[
    ("kind", Kind::Text),
    ("settingsVersion", Kind::Long),
    ("tier", Kind::Text),
    ("edition", Kind::Text),
    ("activationPolicy", Kind::Text),
    ("availabilityType", Kind::Text),
    ("pricingPlan", Kind::Text),
    ("dataDiskType", Kind::Text),
    ("dataDiskSizeGb", Kind::Long),
    ("storageAutoResize", Kind::Flag),
    ("storageAutoResizeLimit", Kind::Long),
    ("deletionProtectionEnabled", Kind::Flag),
    (
        "backupConfiguration",
        Kind::Object(&[
            ("kind", Kind::Text),
            ("enabled", Kind::Flag),
            ("startTime", Kind::Text),
            ("binaryLogEnabled", Kind::Flag),
            ("pointInTimeRecoveryEnabled", Kind::Flag),
            ("transactionLogRetentionDays", Kind::Int64),
            (
                "backupRetentionSettings",
                Kind::Object(&[
                    ("retentionUnit", Kind::Text),
                    ("retainedBackups", Kind::Int64),
                ]),
            ),
        ]),
    ),
    (
        "ipConfiguration",
        Kind::Object(&[
            ("ipv4Enabled", Kind::Flag),
            ("sslMode", Kind::Text),
            ("privateNetwork", Kind::Text),
            (
                "authorizedNetworks",
                Kind::List(&Kind::Object(&[
                    ("kind", Kind::Text),
                    ("name", Kind::Text),
                    ("value", Kind::Text),
                ])),
            ),
        ]),
    ),
    (
        "locationPreference",
        Kind::Object(&[
            ("kind", Kind::Text),
            ("zone", Kind::Text),
            ("secondaryZone", Kind::Text),
        ]),
    ),
    (
        "maintenanceWindow",
        Kind::Object(&[
            ("kind", Kind::Text),
            ("day", Kind::Int64),
            ("hour", Kind::Int64),
            ("updateTrack", Kind::Text),
        ]),
    ),
    (
        "databaseFlags",
        Kind::List(&Kind::Object(&[
            ("name", Kind::Text),
            ("value", Kind::Text),
        ])),
    ),
    ("userLabels", Kind::TextMap),
];
const DATABASE: Fields = &[
    ("kind", Kind::Text),
    ("name", Kind::Text),
    ("charset", Kind::Text),
    ("collation", Kind::Text),
    ("instance", Kind::Text),
    ("project", Kind::Text),
    ("selfLink", Kind::Text),
];
const USER: Fields = &[
    ("kind", Kind::Text),
    ("name", Kind::Text),
    ("host", Kind::Text),
    ("type", Kind::Text),
    ("password", Kind::Check(password)),
    ("instance", Kind::Text),
    ("project", Kind::Text),
];
const BACKUP_RUN: Fields = &[
    ("kind", Kind::Text),
    ("id", Kind::Long),
    ("description", Kind::Text),
    ("type", Kind::Text),
    ("status", Kind::Text),
    ("enqueuedTime", Kind::Text),
    ("databaseVersion", Kind::Text),
    ("instance", Kind::Text),
    ("selfLink", Kind::Text),
];

type Members = Map<String, Value>;

fn present<'a>(body: &'a [u8], name: &str) -> Result<&'a [u8], Error> {
    if body.is_empty() {
        return Err(invalid(format!(
            "The request body must be one JSON object, the {name}."
        )));
    }
    Ok(body)
}

pub(super) fn child(of: Collection, body: &[u8]) -> Result<Value, Error> {
    let (name, fields) = match of {
        Collection::Databases => ("database", DATABASE),
        Collection::Users => ("user", USER),
        Collection::BackupRuns => ("backupRun", BACKUP_RUN),
    };
    message::decode(present(body, name)?, name, SCOPE, fields)
        .map(Value::Object)
        .map_err(|refusal| invalid(refusal.message))
}

/// Applies the members of body to a stored instance, or to nothing. As in every
/// patch of a Google API, null removes a member, objects and maps are merged
/// and a list is replaced.
pub(super) fn instance(stored: Option<&Instance>, body: &[u8]) -> super::Result<Instance> {
    const NAME: &str = "instance";
    let refused = |refusal: tenka_sim_rules::gcp::rest::Refusal<'_>| invalid(refusal.message);
    let change = message::change(present(body, NAME)?, NAME, SCOPE, INSTANCE).map_err(refused)?;
    let mut document = match stored.map(serde_json::to_value).transpose()? {
        Some(Value::Object(members)) => members,
        _ => Members::new(),
    };
    merge(&mut document, change);
    let merged = serde_json::to_vec(&document)?;
    let members = message::decode(&merged, NAME, SCOPE, INSTANCE).map_err(refused)?;
    Ok(serde_json::from_value(Value::Object(members))?)
}

fn merge(document: &mut Members, change: Members) {
    for (name, value) in change {
        match value {
            Value::Null => {
                document.remove(&name);
            }
            Value::Object(change) => {
                // Also a new object goes through merge, which leaves out its nulls.
                let mut held = match document.remove(&name) {
                    Some(Value::Object(held)) => held,
                    _ => Members::new(),
                };
                merge(&mut held, change);
                document.insert(name, held.into());
            }
            other => {
                document.insert(name, other);
            }
        }
    }
}

fn is(class: &Regex, c: char) -> bool {
    class.is_match(c.encode_utf8(&mut [0; 4]))
}

pub(super) const UNICODE: Unicode = Unicode {
    is_printable: |c| {
        static CLASS: LazyLock<Regex> =
            LazyLock::new(|| Regex::new(r"[\pL\pM\pN\pP\pS ]").expect("a fixed expression"));
        is(&CLASS, c)
    },
    is_label: |c| {
        static CLASS: LazyLock<Regex> =
            LazyLock::new(|| Regex::new(r"[\p{Ll}\p{Lo}\pN_-]").expect("a fixed expression"));
        is(&CLASS, c)
    },
    is_lowercase: |c| {
        static CLASS: LazyLock<Regex> =
            LazyLock::new(|| Regex::new(r"\p{Ll}").expect("a fixed expression"));
        is(&CLASS, c)
    },
};

#[cfg(test)]
mod tests {
    use super::*;
    use tenka_sim_rules::gcp::cloudsql::quoted;

    #[test]
    fn a_text_is_quoted_like_in_go() {
        let text = "a\"\\'\u{e9}\u{301}\u{200b}\u{a0}\u{1}\u{7f}\t\u{e0001}\u{1f600}";
        assert_eq!(
            quoted(text, 64, UNICODE),
            "\"a\\\"\\\\'\u{e9}\u{301}\\u200b\\u00a0\\x01\\x7f\\t\\U000e0001\u{1f600}\""
        );
        assert_eq!(quoted("abc", 2, UNICODE), "\"ab\"");
    }
}
