//! Decisions for customer policies, immutable AWS pins and attachment changes.
use super::{Error, boundary_key, inline_name, managed_text};

fn invalid(message: &str) -> Error {
    Error::new("InvalidInput", message)
}
pub fn customer(name: &str, description: &str) -> Result<(), Error> {
    if !inline_name(name) || !managed_text(description, 1000) {
        return Err(invalid("Use a valid customer policy name and description."));
    }
    Ok(())
}
pub fn writable(arn: &str) -> Result<(), Error> {
    if boundary_key(arn).is_some_and(|key| key.starts_with('/')) {
        return Err(Error::new(
            "UnmodifiableEntity",
            "The pinned AWS-managed policy is read-only.",
        ));
    }
    Ok(())
}

pub fn claim(retired: Option<bool>, stack_owned: bool, count: i64) -> Result<(), Error> {
    if retired == Some(false) {
        return Err(Error::new(
            "EntityAlreadyExists",
            "The customer policy name already exists.",
        ));
    }
    if stack_owned {
        return Err(Error::new(
            "EntityAlreadyExists",
            "The IAM name is reserved by a stack, including drifted resources.",
        ));
    }
    if retired.is_none() && count >= 1000 {
        return Err(Error::limit(
            "Local active and retired customer policy claims are limited to1000.",
        ));
    }
    Ok(())
}

pub fn deletable(attachments: i64, boundaries: i64, versions: usize) -> Result<(), Error> {
    if attachments != 0 || boundaries != 0 || versions != 1 {
        return Err(Error::new(
            "DeleteConflict",
            "Detach the policy from all roles, also as a permissions boundary, and remove its nondefault versions before deleting it.",
        ));
    }
    Ok(())
}
pub fn page(after: &str, limit: usize, attached: bool, builtin_marker: bool) -> Result<(), Error> {
    if !(1..=1001).contains(&limit)
        || !(after.is_empty() || inline_name(after) || attached && builtin_marker)
    {
        return Err(invalid(if attached {
            "Use a bounded attached-policy page."
        } else {
            "Use a bounded policy list page."
        }));
    }
    Ok(())
}

/// A dotted suffix and a number beyond i64 are valid AWS syntax, but
/// neither identifies a saved version in the local store.
pub fn version_number(id: &str) -> Result<Option<i64>, Error> {
    if id.len() > 128 || !super::policies::version_syntax(id) {
        return Err(invalid("Use a valid IAM policy version identifier."));
    }
    Ok(id[1..].parse().ok())
}
pub fn next_version(count: usize, next: i64) -> Result<i64, Error> {
    if count >= 5 || next == i64::MAX {
        return Err(Error::limit(
            "Local managed policies support at most5 live versions and bounded version identifiers.",
        ));
    }
    Ok(next + 1)
}
pub fn remove_version(default: bool) -> Result<(), Error> {
    if default {
        return Err(Error::new(
            "DeleteConflict",
            "The default policy version cannot be deleted.",
        ));
    }
    Ok(())
}
pub fn attachment_capacity(count: usize, total: i64) -> Result<(), Error> {
    if count >= 20 || total >= 20000 {
        return Err(Error::limit(
            "Local roles support20 managed policies and20000 total attachments.",
        ));
    }
    Ok(())
}

pub fn builtin_marker(after: &str) -> bool {
    super::PINS
        .iter()
        .any(|(key, _)| key.to_ascii_lowercase() == after)
}
