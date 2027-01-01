//! Decisions of the Cloud SQL Admin API. There is no database server, so an
//! instance stays PENDING_CREATE. What needs the server, a database, a user or
//! a backup, is stored as requested, and its operation stays PENDING.
use alloc::{format, string::String};

mod children;
pub mod flags;
mod instance;
pub mod reference;

pub use children::{BackupRun, Collection, Database, Parent, User, user_key};
pub use instance::Instance;

const MOST_INSTANCES: i64 = 50;
const MOST_CHILDREN: i64 = 100;
const MOST_PAGE: i64 = 100;
/// The most bytes of a text that has no limit of its own.
pub const MOST_TEXT: usize = 1024;
/// The kept operations that have ended.
pub const MOST_OPERATIONS: u32 = 1000;

pub const WITHDRAWN: &str = "The request was withdrawn: its target was deleted before a database server could carry it out.";

/// A refusal in the older form of the Google APIs, with a reason and no status.
#[derive(Debug, PartialEq, Eq)]
pub struct Error {
    pub code: u16,
    pub reason: &'static str,
    pub message: String,
}

pub fn error(code: u16, reason: &'static str, message: impl Into<String>) -> Error {
    Error {
        code,
        reason,
        message: message.into(),
    }
}

pub fn invalid(message: impl Into<String>) -> Error {
    error(400, "invalid", message)
}

/// The owner of the project holds every permission of it, any other identity
/// none. Without a permission every identity can call the method.
pub fn authorize(permission: &str, is_project: bool, is_owner: bool) -> Result<(), Error> {
    if is_project && (is_owner || permission.is_empty()) {
        return Ok(());
    }
    let needed = if permission.is_empty() {
        "access"
    } else {
        permission
    };
    Err(error(
        403,
        "notAuthorized",
        format!(
            "The client is not authorized to make this request. It needs {needed} on the project. Only the owner of the local project has its permissions."
        ),
    ))
}

pub fn page_size(given: &str) -> Result<i64, Error> {
    if given.is_empty() {
        return Ok(MOST_PAGE);
    }
    match given.parse::<i64>() {
        Ok(size) if size > 0 => Ok(size.min(MOST_PAGE)),
        _ => Err(invalid("maxResults must be a positive integer.")),
    }
}

/// stored counts the instances of the project, taken those with this name.
pub fn room(stored: i64, taken: i64) -> Result<(), Error> {
    if taken > 0 {
        return Err(error(
            409,
            "instanceAlreadyExists",
            "The Cloud SQL instance already exists.",
        ));
    }
    if stored >= MOST_INSTANCES {
        return Err(error(
            429,
            "quotaExceeded",
            "The simulator stores at most 50 instances. Delete an instance first.",
        ));
    }
    Ok(())
}

/// Why an operation has not done what it says, or not all of it.
pub fn warning(kind: &str, has_ended: bool) -> Option<&'static str> {
    if !has_ended {
        return Some(
            "The simulator has no database server, so this operation stays PENDING. Passwords are not kept. Cloud SQL itself accepts databases, users, backups and changes only when the instance runs.",
        );
    }
    (kind == "UPDATE").then_some(
        "The simulator has no database server, so only the stored configuration has changed. Cloud SQL itself accepts databases, users, backups and changes only when the instance runs.",
    )
}

/// The classes of characters that core does not tell apart.
#[derive(Clone, Copy)]
pub struct Unicode {
    /// Letters, marks, numbers, signs and the ASCII space.
    pub is_printable: fn(char) -> bool,
    /// Lowercase letters, letters without case and numbers.
    pub is_label: fn(char) -> bool,
    pub is_lowercase: fn(char) -> bool,
}

/// The first characters of a text between quotation marks, as Go writes them.
pub fn quoted(text: &str, most: usize, unicode: Unicode) -> String {
    let mut out = String::from("\"");
    for c in text.chars().take(most) {
        match c {
            '"' | '\\' => out.extend(['\\', c]),
            c if (unicode.is_printable)(c) => out.push(c),
            '\x07' => out.push_str("\\a"),
            '\x08' => out.push_str("\\b"),
            '\x0c' => out.push_str("\\f"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            '\x0b' => out.push_str("\\v"),
            c if c.is_ascii() => out.push_str(&format!("\\x{:02x}", u32::from(c))),
            c if u32::from(c) < 0x10000 => out.push_str(&format!("\\u{:04x}", u32::from(c))),
            c => out.push_str(&format!("\\U{:08x}", u32::from(c))),
        }
    }
    out.push('"');
    out
}

/// Fills in the default of an enumeration, which comes first, and checks it.
fn choose(name: &str, value: &mut String, known: &[&str]) -> Result<(), Error> {
    if value.is_empty() {
        *value = known[0].into();
    }
    if known.contains(&value.as_str()) {
        return Ok(());
    }
    Err(invalid(format!(
        "{name} must be {} in the simulator.",
        known.join(" or ")
    )))
}

/// A 64-bit integer, which protobuf JSON writes as a text.
mod int64 {
    use alloc::string::String;
    use serde::{Deserialize, Deserializer, Serializer, de::Error};

    pub fn serialize<S: Serializer>(n: &i64, to: S) -> Result<S::Ok, S::Error> {
        to.collect_str(n)
    }

    pub fn deserialize<'de, D: Deserializer<'de>>(from: D) -> Result<i64, D::Error> {
        #[derive(Deserialize)]
        #[serde(untagged)]
        enum Given {
            Number(i64),
            Text(String),
        }
        match Given::deserialize(from)? {
            Given::Number(n) => Ok(n),
            Given::Text(text) => text.parse().map_err(D::Error::custom),
        }
    }
}
