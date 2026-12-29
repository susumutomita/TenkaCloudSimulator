//! A participant can be omitted on restart, but an existing reservation
//! cannot be transferred to another participant or accessor.
use crate::access::participant;

const LIMIT: usize = 1000;
pub const INVALID: &str = "--repostspace-member requires a unique participant=accessor-id";
pub const CONFLICT: &str =
    "cannot bind re:Post Private member, each participant and accessor must be unique";

pub fn requested(count: usize) -> Result<bool, &'static str> {
    if count > LIMIT {
        return Err("re:Post Private accepts up to 1000 member bindings");
    }
    Ok(count != 0)
}

pub fn validate(name: &str, id: &str, duplicate: bool) -> Result<(), &'static str> {
    if !participant(name)
        || duplicate
        || matches!(id, "" | "." | "..")
        || id.chars().count() > 128
        || id
            .chars()
            .any(|c| c == '=' || c.is_control() || c.is_whitespace())
    {
        return Err(INVALID);
    }
    Ok(())
}

pub fn reserve(saved: Option<&str>, requested: &str) -> Result<bool, &'static str> {
    match saved {
        None => Ok(true),
        Some(id) if id == requested => Ok(false),
        Some(_) => Err("cannot reassign a re:Post Private member in this database"),
    }
}

pub fn capacity(total: i64) -> Result<(), &'static str> {
    if total > LIMIT as i64 {
        return Err("the re:Post Private database already has its maximum of 1000 member bindings");
    }
    Ok(())
}

#[test]
fn binding_limits_and_unicode_accessors() {
    assert_eq!(requested(0), Ok(false));
    assert_eq!(requested(1000), Ok(true));
    assert!(requested(1001).is_err());
    assert!(capacity(1000).is_ok());
    assert!(capacity(1001).is_err());
    assert!(validate("alice", &"名".repeat(128), false).is_ok());
    for id in ["", ".", "..", "a=b", "a b", "a\u{7f}", &"名".repeat(129)] {
        assert_eq!(validate("alice", id, false), Err(INVALID));
    }
    assert_eq!(validate("simulator-admin", "A", false), Err(INVALID));
    assert_eq!(validate("alice", "A", true), Err(INVALID));
}
