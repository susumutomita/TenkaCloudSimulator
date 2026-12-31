//! Persistent owner and namespace bindings.
pub mod sakura_disk;
const MISMATCH: &str = "disk database configuration mismatch or unbound state";

pub fn owner(name: &str) -> bool {
    (1..=64).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
}

pub fn rosa(owner_name: &str) -> Result<(), &'static str> {
    if owner(owner_name) {
        Ok(())
    } else {
        Err("ROSA requires a database and a valid local owner")
    }
}

pub fn rosa_binding(saved: &str, requested: &str) -> Result<(), &'static str> {
    if saved == requested {
        Ok(())
    } else {
        Err("this database is bound to a different ROSA owner")
    }
}

pub fn field(value: &str) -> bool {
    (1..=128).contains(&value.chars().count())
        && value.trim() == value
        && !value.chars().any(char::is_control)
}

pub fn disk_scope(values: [&str; 4]) -> Result<(), &'static str> {
    if values.into_iter().all(field) {
        Ok(())
    } else {
        Err("invalid disk configuration")
    }
}

pub fn fresh(tables: i64) -> Result<bool, &'static str> {
    match tables {
        0 => Ok(true),
        2 => Ok(false),
        _ => Err(MISMATCH),
    }
}

pub fn binding<T>(row: Option<T>) -> Result<T, &'static str> {
    row.ok_or(MISMATCH)
}

pub fn matches<T: PartialEq>(saved: T, expected: T) -> Result<(), &'static str> {
    if saved == expected {
        Ok(())
    } else {
        Err(MISMATCH)
    }
}

pub fn next_id(next: i64, max: i64) -> Result<(), &'static str> {
    if next <= 0 || max >= next {
        Err("invalid persisted disk state")
    } else {
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn scope_requires_a_complete_pair_and_a_fresh_sequence() {
        assert_eq!(fresh(0), Ok(true));
        assert_eq!(fresh(1), Err(MISMATCH));
        assert_eq!(fresh(2), Ok(false));
        assert_eq!(binding::<u8>(None), Err(MISMATCH));
        assert!(next_id(1, 0).is_ok());
        assert!(next_id(1, 1).is_err());
        assert!(next_id(0, -1).is_err());
        assert!(rosa_binding("alice", "bob").is_err());
    }
}
