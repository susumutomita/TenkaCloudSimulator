//! The condition keys that a request of a role has. They are values: who asks the
//! emulator, and when, is a matter of the callers.
use super::read::Role;
use crate::{form::Form, ports::Principal};
use std::collections::BTreeMap;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub const PRINCIPAL_TAG: &str = "aws:principaltag/";
pub const CLOUDFORMATION: &str = "cloudformation.amazonaws.com";

/// A condition key with its values in IAM's types.
#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct Entry {
    pub kind: &'static str,
    pub values: Vec<String>,
}

impl Entry {
    pub fn one(kind: &'static str, value: impl Into<String>) -> Self {
        Self {
            kind,
            values: vec![value.into()],
        }
    }

    pub fn text(value: impl Into<String>) -> Self {
        Self::one("string", value)
    }

    pub fn list(values: Vec<String>) -> Self {
        Self {
            kind: "stringList",
            values,
        }
    }
}

/// The keys in lower case, because IAM ignores their case.
pub type Entries = BTreeMap<String, Entry>;

/// The account in an ARN.
pub fn account(arn: &str) -> &str {
    arn.split(':').nth(4).unwrap_or_default()
}

/// What any request of a principal tells about it.
pub fn caller_context(
    region: &str,
    principal: &Principal,
    role: &Role,
    now: OffsetDateTime,
) -> Entries {
    let account = account(&principal.arn);
    let second = now.replace_nanosecond(0).unwrap_or(now);
    let truth = |value: bool| Entry::one("boolean", value.to_string());
    let mut entries = Entries::from(
        [
            (
                "aws:currenttime",
                Entry::one("date", second.format(&Rfc3339).unwrap_or_default()),
            ),
            (
                "aws:epochtime",
                Entry::one("numeric", now.unix_timestamp().to_string()),
            ),
            ("aws:principalaccount", Entry::text(account)),
            ("aws:principalarn", Entry::text(&principal.arn)),
            ("aws:principalisawsservice", truth(false)),
            ("aws:principaltype", Entry::text("AssumedRole")),
            ("aws:requestedregion", Entry::text(region)),
            ("aws:resourceaccount", Entry::text(account)),
            ("aws:securetransport", truth(true)),
            ("aws:viaawsservice", truth(principal.forwarded)),
        ]
        .map(|(key, entry)| (key.to_owned(), entry)),
    );
    let mut state = |key: &str, entry| {
        entries.insert(key.to_owned(), entry);
    };
    if principal.forwarded {
        // CloudFormation is the only service that does this here.
        state("aws:calledvia", Entry::list(vec![CLOUDFORMATION.into()]));
        state("aws:calledviafirst", Entry::text(CLOUDFORMATION));
        state("aws:calledvialast", Entry::text(CLOUDFORMATION));
    }
    if !principal.session.is_empty() {
        let user = format!("{}:{}", role.id, principal.session);
        state("aws:userid", Entry::text(user));
    }
    for (key, value) in &principal.stated {
        state(key, Entry::text(value));
    }
    for (key, value) in &role.tags {
        let key = format!("{PRINCIPAL_TAG}{}", key.to_lowercase());
        state(&key, Entry::text(value));
    }
    entries
}

/// Whether a request for an action never has a condition key. A role has no user
/// name. A key of another service belongs to requests to that service, unless it
/// describes where a session comes from.
pub fn absent(key: &str, action: &str) -> bool {
    let (service, name) = key.split_once(':').unwrap_or((key, ""));
    let own = action.split(':').next().unwrap_or_default();
    if service == "aws" {
        return key == "aws:username" || key.starts_with(PRINCIPAL_TAG);
    }
    service != own
        && !name.starts_with("source")
        && !service.contains('.')
        && !["glue", "identitystore", "saml", "sts"].contains(&service)
}

/// Adds the condition keys of a request to a simulation.
pub fn state(form: &mut Form, entries: &Entries) {
    for (i, (key, entry)) in entries.iter().enumerate() {
        let member = format!("ContextEntries.member.{}", i + 1);
        form.set(format!("{member}.ContextKeyName"), key);
        form.set(format!("{member}.ContextKeyType"), entry.kind);
        for (j, value) in entry.values.iter().enumerate() {
            form.set(format!("{member}.ContextKeyValues.member.{}", j + 1), value);
        }
    }
}
