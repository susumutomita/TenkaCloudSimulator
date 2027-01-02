//! Cloud Bigtable: what instances, tables, rows and filters may be and what a
//! request makes of them. The caller reads and saves them, and gives the time,
//! the random texts and the regular expressions.
pub mod admin;
pub mod filter;
pub mod row;
pub mod table;
#[cfg(test)]
mod tests;

use super::rest::{Refusal, invalid, quoted};
use alloc::{
    format,
    string::{String, ToString},
};

pub type Result<T> = core::result::Result<T, Refusal<'static>>;

fn refusal(code: u16, status: &'static str, message: impl Into<String>) -> Refusal<'static> {
    Refusal {
        code,
        status,
        message: message.into(),
        permission: None,
    }
}
pub fn missing(what: &str) -> Refusal<'static> {
    refusal(404, "NOT_FOUND", format!("{what} was not found."))
}
pub fn exists(what: &str) -> Refusal<'static> {
    refusal(409, "ALREADY_EXISTS", format!("{what} already exists."))
}
pub fn exhausted(message: impl Into<String>) -> Refusal<'static> {
    refusal(429, "RESOURCE_EXHAUSTED", message)
}
pub fn precondition(message: impl Into<String>) -> Refusal<'static> {
    refusal(400, "FAILED_PRECONDITION", message)
}

/// The number of a refusal in gRPC, which the status of an entry has.
pub fn grpc(refusal: &Refusal<'_>) -> u8 {
    match refusal.status {
        "INVALID_ARGUMENT" => 3,
        "NOT_FOUND" => 5,
        "RESOURCE_EXHAUSTED" => 8,
        "FAILED_PRECONDITION" => 9,
        _ => 13,
    }
}

/// Refuses a message that names another resource than the path.
pub fn same(member: &str, given: &str, path: &str) -> Result<()> {
    if given.is_empty() || given == path {
        return Ok(());
    }
    Err(invalid(format!(
        "{member} must be {path}, as in the path, or absent."
    )))
}

/// The value of an enumeration, or the first one if it is unset.
pub fn choose(member: &str, given: &str, values: &'static [&'static str]) -> Result<&'static str> {
    if given.is_empty() || given.ends_with("_UNSPECIFIED") {
        return Ok(values[0]);
    }
    values
        .iter()
        .find(|v| **v == given)
        .copied()
        .ok_or_else(|| invalid(format!("{member} must be {}.", values.join(" or "))))
}

/// Gives each field that updateMask names to set, which returns false for one
/// that cannot change. The API writes fields as in JSON or as in the reference
/// of its messages.
fn change(mask: &str, mut set: impl FnMut(&str) -> bool) -> Result<()> {
    for field in mask.split(',') {
        let mut name = String::new();
        let mut rest = field.chars().peekable();
        while let Some(c) = rest.next() {
            match rest.next_if(|next| c == '_' && next.is_ascii_lowercase()) {
                Some(next) => name.push(next.to_ascii_uppercase()),
                None => name.push(c),
            }
        }
        if !set(&name) {
            return Err(invalid(format!(
                "updateMask must name fields that the simulator changes here; {} is not one.",
                quoted(field, 64)
            )));
        }
    }
    Ok(())
}

/// The ID of a table and of an app profile.
fn is_short_id(id: &str) -> bool {
    (1..=50).contains(&id.len()) && !id.starts_with(['-', '.']) && id.bytes().all(is_id_byte)
}

fn is_id_byte(b: u8) -> bool {
    b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-' | b'.')
}

/// Lowercase letters, digits and hyphens after a letter.
fn is_host_id(id: &str, lengths: core::ops::RangeInclusive<usize>) -> bool {
    lengths.contains(&id.len())
        && id.starts_with(|c: char| c.is_ascii_lowercase())
        && id
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}

/// Micros of a duration in protobuf JSON, from one millisecond up.
pub fn micros(text: &str) -> core::result::Result<i64, &'static str> {
    let wrong = "maxAge must be a duration such as \"86400s\".";
    let digits = |text: &str, most: usize| {
        (1..=most).contains(&text.len()) && text.bytes().all(|b| b.is_ascii_digit())
    };
    let number = text.strip_suffix('s').ok_or(wrong)?;
    let (whole, part) = number.split_once('.').unwrap_or((number, "0"));
    if !digits(whole, 12) || !digits(part, 9) {
        return Err(wrong);
    }
    let part: String = part.chars().chain("000000".chars()).take(6).collect();
    format!("{whole}{part}")
        .parse()
        .ok()
        .filter(|n| (1000..=315_576_000_000_000_000).contains(n))
        .ok_or("maxAge must be from one millisecond to 315,576,000,000 seconds.")
}

/// A duration as the API writes it, with no, three or six decimals.
fn seconds(micros: i64) -> String {
    let (whole, part) = (micros / 1_000_000, micros % 1_000_000);
    let text = match part {
        0 => whole.to_string(),
        _ if part % 1000 == 0 => format!("{whole}.{:03}", part / 1000),
        _ => format!("{whole}.{part:06}"),
    };
    text + "s"
}
