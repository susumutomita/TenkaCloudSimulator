//! What a request may say and what it changes, apart from any stored row.
use regex::Regex;
use std::sync::LazyLock;
use tenka_sim_aws_catalog::{
    attach::{Checked, fault, text},
    dispatch::Fields,
    raw::Raw,
    references::Result,
    store::Row,
    value::Failure,
};

/// The documented hard mailbox size of 50 GB, in MB.
const QUOTA: i64 = 50 * 1024;
/// The attributes that CreateUser and UpdateUser store as given.
const ATTRIBUTES: &[&str] = &[
    "DisplayName",
    "FirstName",
    "LastName",
    "Initials",
    "Telephone",
    "Street",
    "JobTitle",
    "City",
    "Company",
    "ZipCode",
    "Department",
    "Country",
    "Office",
];
const ACTIONS: &[&str] = &[
    "ActiveSync",
    "AutoDiscover",
    "EWS",
    "IMAP",
    "SMTP",
    "WindowsOutlook",
    "WebMail",
];

fn refuse(code: &str, message: impl Into<String>) -> Failure {
    fault("validation", code, message)
}
fn invalid(message: impl Into<String>) -> Failure {
    refuse("InvalidParameterException", message)
}
fn string(value: impl Into<String>) -> Raw {
    Raw::String(value.into())
}

/// An organization here uses no directory, no mail domain and no key.
pub(super) fn organization(input: &mut Fields) -> Checked {
    for member in ["DirectoryId", "Domains", "KmsKeyArn"] {
        if input.contains_key(member) {
            return Err(invalid(format!(
                "{member} is not supported: an organization uses no directory of AWS Directory Service, no mail domain and no key."
            )));
        }
    }
    static ALIAS: LazyLock<Regex> =
        LazyLock::new(|| Regex::new("^[0-9A-Za-z]+(-[0-9A-Za-z]+)*$").unwrap());
    if let Some(Raw::String(alias)) = input.get("Alias")
        && (alias.starts_with("d-") || !ALIAS.is_match(alias))
    {
        return Err(invalid(
            "Alias must be letters and digits joined by single hyphens and must not start with d-.",
        ));
    }
    Ok(())
}

/// The documented form of the free test domain.
pub(super) fn domain(document: &mut Fields) {
    if let Some(Raw::String(alias)) = document.get("Alias")
        && !alias.is_empty()
    {
        let domain = format!("{}.awsapps.com", alias.to_lowercase());
        document.insert("DefaultMailDomain".into(), string(domain));
    }
}

/// Only the Lambda provider: the other one carries an Exchange password.
pub(super) fn availability(input: &mut Fields) -> Checked {
    if input.contains_key("EwsProvider") {
        return Err(invalid(
            "EwsProvider is not supported: the simulator never stores an Exchange password.",
        ));
    }
    if !input.contains_key("LambdaProvider") {
        return Err(invalid(
            "The request must contain exactly one provider definition, here a LambdaProvider.",
        ));
    }
    input.insert("ProviderType".into(), string("LAMBDA"));
    Ok(())
}

fn texts<'a>(input: &'a Fields, member: &str) -> impl Iterator<Item = &'a str> {
    let items = match input.get(member) {
        Some(Raw::Array(items)) => items.as_slice(),
        _ => &[],
    };
    items.iter().map(|item| match item {
        Raw::String(text) => text.as_str(),
        _ => "",
    })
}

fn ipv4_range(text: &str) -> bool {
    text.rsplit_once('/').is_some_and(|(address, size)| {
        address.parse::<std::net::Ipv4Addr>().is_ok()
            && size.bytes().all(|digit| digit.is_ascii_digit())
            && (size.len() == 1 || !size.starts_with('0'))
            && size.parse::<u8>().is_ok_and(|size| size <= 32)
    })
}

pub(super) fn access(input: &mut Fields) -> Checked {
    for member in ["IpRanges", "NotIpRanges"] {
        if !texts(input, member).all(ipv4_range) {
            return Err(invalid(format!(
                "{member} must hold IPv4 CIDR ranges such as 192.0.2.0/24."
            )));
        }
    }
    for member in ["Actions", "NotActions"] {
        if !texts(input, member).all(|action| ACTIONS.contains(&action)) {
            return Err(invalid(format!(
                "{member} values are {}.",
                ACTIONS.join(", ")
            )));
        }
    }
    Ok(())
}

/// What no user here can have, before anything is authorized or read.
pub(super) fn user(input: &mut Fields) -> Checked {
    if input.contains_key("Password") {
        return Err(invalid(
            "Password is not supported: the simulator never stores a password.",
        ));
    }
    if !text(input, "IdentityProviderUserId").is_empty() {
        return Err(invalid(
            "IdentityProviderUserId is not supported: no IAM Identity Center configuration exists in the simulator.",
        ));
    }
    if matches!(text(input, "Role"), "SYSTEM_USER" | "RESOURCE") {
        return Err(invalid(
            "The SYSTEM_USER and RESOURCE roles cannot be passed in this request.",
        ));
    }
    for member in ["Name", "UserId", "EntityId", "Email"]
        .iter()
        .chain(ATTRIBUTES)
    {
        if text(input, member).chars().any(|c| c.is_ascii_control()) {
            return Err(invalid(format!(
                "{member} must not contain control characters."
            )));
        }
    }
    Ok(())
}

fn given(document: &mut Fields, input: &Fields) {
    if let Some(role @ Raw::String(_)) = input.get("Role") {
        document.insert("UserRole".into(), role.clone());
    }
    for member in ["HiddenFromGlobalAddressList"].iter().chain(ATTRIBUTES) {
        if let Some(value) = input.get(*member) {
            document.insert((*member).into(), value.clone());
        }
    }
}

pub(super) fn created(id: &str, name: &str, input: &Fields) -> Fields {
    let mut document = Fields::from([
        ("UserId".into(), string(id)),
        ("Name".into(), string(name)),
        ("State".into(), string("DISABLED")),
        ("UserRole".into(), string("USER")),
        ("MailboxQuota".into(), Raw::Number(QUOTA.to_string())),
    ]);
    given(&mut document, input);
    document
}

/// Each prefix compares case-sensitively and all filters have to hold. No
/// user has an IAM Identity Center ID, so that filter keeps none.
pub(super) fn matches(document: &Fields, filters: Option<&Fields>) -> bool {
    let Some(filters) = filters else {
        return true;
    };
    let prefixes = [
        ("UsernamePrefix", "Name"),
        ("DisplayNamePrefix", "DisplayName"),
        ("PrimaryEmailPrefix", "Email"),
        ("IdentityProviderUserIdPrefix", "IdentityProviderUserId"),
    ];
    prefixes
        .iter()
        .all(|(filter, member)| match filters.get(*filter) {
            Some(Raw::String(prefix)) => matches!(
                document.get(*member),
                Some(Raw::String(value)) if value.starts_with(prefix.as_str())
            ),
            _ => true,
        })
        && match filters.get("State") {
            state @ Some(Raw::String(_)) => document.get("State") == state,
            _ => true,
        }
}

pub(super) fn summary(mut user: Row) -> Fields {
    let mut summary = Fields::from([("Id".into(), Raw::String(user.id))]);
    for member in [
        "Email",
        "Name",
        "DisplayName",
        "State",
        "UserRole",
        "EnabledDate",
        "DisabledDate",
    ] {
        if let Some(value) = user.document.remove(member) {
            summary.insert(member.into(), value);
        }
    }
    summary
}

/// Case-insensitive, as the comparison of addresses and domains.
fn same(a: &str, b: &str) -> bool {
    let mut left = a.chars();
    let mut right = b.chars();
    loop {
        match (left.next(), right.next()) {
            (None, None) => return true,
            (Some(a), Some(b))
                if a == b
                    || a.to_lowercase().eq(b.to_lowercase())
                    || a.to_uppercase().eq(b.to_uppercase()) => {}
            _ => return false,
        }
    }
}

/// Whether the user holds this address.
pub(super) fn holds(document: &Fields, address: &str) -> bool {
    matches!(document.get("Email"), Some(Raw::String(held)) if same(held, address))
}

pub(super) enum Outcome {
    /// Nothing changes.
    Answer(Fields),
    Store(Fields),
    Delete,
}

/// An operation on one user of an active organization.
pub(super) struct Change<'a> {
    pub operation: &'a str,
    pub input: &'a Fields,
    pub identifier: &'a str,
    pub organization: &'a Row,
    pub now: &'a str,
}
impl Change<'_> {
    /// `taken` says whether another user of the organization holds an address.
    pub fn decide(
        &self,
        document: &Fields,
        taken: impl FnOnce(&str) -> Result<bool>,
    ) -> Result<Outcome> {
        let state = text(document, "State");
        let user = self.identifier;
        let mut next = document.clone();
        match self.operation {
            "DescribeUser" => return Ok(Outcome::Answer(next)),
            "GetMailboxDetails" => {
                if state != "ENABLED" {
                    return Err(self.unregistered("EntityNotFoundException"));
                }
                let mut out = Fields::from([("MailboxSize".into(), Raw::Number("0".into()))]);
                if let Some(quota) = next.remove("MailboxQuota") {
                    out.insert("MailboxQuota".into(), quota);
                }
                return Ok(Outcome::Answer(out));
            }
            "UpdateMailboxQuota" => {
                if state != "ENABLED" {
                    return Err(self.unregistered("EntityStateException"));
                }
                let quota = match self.input.get("MailboxQuota") {
                    Some(Raw::Number(quota)) => quota.parse::<i64>().unwrap_or_default(),
                    _ => 0,
                };
                if quota > QUOTA {
                    return Err(invalid(format!(
                        "MailboxQuota must be at most {QUOTA} MB, the 50 GB mailbox size quota."
                    ))
                    .into());
                }
                next.insert("MailboxQuota".into(), Raw::Number(quota.to_string()));
            }
            "UpdateUser" => given(&mut next, self.input),
            "RegisterToWorkMail" => {
                if state == "ENABLED" {
                    return Err(refuse(
                        "EntityAlreadyRegisteredException",
                        format!(
                            "The user {user} is already registered to WorkMail; nothing changed."
                        ),
                    )
                    .into());
                }
                self.register(&mut next, taken)?;
            }
            "DeregisterFromWorkMail" => {
                if state != "ENABLED" {
                    return Err(refuse(
                        "EntityStateException",
                        format!("The user {user} is not registered to WorkMail."),
                    )
                    .into());
                }
                next.insert("State".into(), string("DISABLED"));
                for date in ["DisabledDate", "MailboxDeprovisionedDate"] {
                    next.insert(date.into(), string(self.now));
                }
                next.remove("Email");
            }
            "DeleteUser" => {
                if state != "DISABLED" {
                    return Err(refuse(
                        "EntityStateException",
                        format!("The user {user} must be DISABLED before it is deleted."),
                    )
                    .into());
                }
                return Ok(Outcome::Delete);
            }
            _ => return Err(tenka_sim_aws_catalog::attach::internal().into()),
        }
        Ok(Outcome::Store(next))
    }

    fn unregistered(&self, code: &str) -> tenka_sim_aws_catalog::references::Error {
        refuse(
            code,
            format!(
                "The user {} has no mailbox: it is not registered to WorkMail.",
                self.identifier
            ),
        )
        .into()
    }

    fn register(&self, next: &mut Fields, taken: impl FnOnce(&str) -> Result<bool>) -> Result<()> {
        let email = text(self.input, "Email");
        let domain = email.rsplit_once('@').map_or(email, |(_, domain)| domain);
        if !same(
            domain,
            text(&self.organization.document, "DefaultMailDomain"),
        ) {
            return Err(refuse(
                "MailDomainNotFoundException",
                format!(
                    "The mail domain {domain} is not a domain of the organization {}.",
                    self.organization.id
                ),
            )
            .into());
        }
        if taken(email)? {
            return Err(refuse(
                "EmailAddressInUseException",
                format!("The email address {email} is already used by another user."),
            )
            .into());
        }
        next.insert("State".into(), string("ENABLED"));
        next.insert("Email".into(), string(email));
        for date in ["EnabledDate", "MailboxProvisionedDate"] {
            next.insert(date.into(), string(self.now));
        }
        for date in ["DisabledDate", "MailboxDeprovisionedDate"] {
            next.remove(date);
        }
        Ok(())
    }
}
