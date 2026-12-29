//! Legacy identity policy writes and native role ownership.
use crate::policy::{self, ADMINISTRATOR, SaveError};

/// The control API rejects the exact administrator spelling at the path
/// boundary. A case alias reaches the ownership check on writes.
pub fn valid_principal(name: &str) -> bool {
    (1..=64).contains(&name.len())
        && name
            .bytes()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'_' | b'-'))
        && !policy::is_administrator(name)
}

#[derive(Debug, PartialEq, Eq)]
pub enum Conflict {
    Reserved,
    NativeRole,
}

pub fn check_name(name: &str) -> Result<(), Conflict> {
    // Match Go's simple Unicode folding even for non-HTTP callers.
    let folded = name
        .chars()
        .map(|c| unicode_case_mapping::case_folded(c).map_or(c as u32, |v| v.get()));
    if folded.eq(ADMINISTRATOR.bytes().map(u32::from)) {
        return Err(Conflict::Reserved);
    }
    Ok(())
}

#[derive(Debug, PartialEq, Eq)]
pub enum Mutation<T> {
    Delete,
    Create(T),
    Upsert(T),
}

pub fn mutation<T>(
    native_owned: bool,
    policy: Option<T>,
    create_only: bool,
) -> Result<Mutation<T>, Conflict> {
    if native_owned {
        return Err(Conflict::NativeRole);
    }
    Ok(match policy {
        None => Mutation::Delete,
        Some(p) if create_only => Mutation::Create(p),
        Some(p) => Mutation::Upsert(p),
    })
}

pub fn capacity(count: i64, exists: bool) -> Result<(), SaveError> {
    if policy::requires_existing(count) {
        policy::existing_at_capacity(exists)?;
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn path_validation_precedes_folded_ownership() {
        for name in ["", ADMINISTRATOR, "a.b", "a/b", "名字", &"a".repeat(65)] {
            assert!(!valid_principal(name));
        }
        for name in ["_", "-A09", "SIMULATOR-admin", &"z".repeat(64)] {
            assert!(valid_principal(name));
        }
        for name in [ADMINISTRATOR, "SIMULATOR-ADMIN", "ſimulator-admin"] {
            assert_eq!(check_name(name), Err(Conflict::Reserved));
        }
    }
}
