//! Constraints for local AlloyDB configuration metadata (AIP-122).
pub fn valid_id(id: &str) -> bool {
    id.len() <= 63
        && id.as_bytes().first().is_some_and(u8::is_ascii_lowercase)
        && !id.ends_with('-')
        && id
            .bytes()
            .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == b'-')
}

pub fn collection(kind: &str) -> Option<(&'static str, i64, &'static str)> {
    Some(match kind {
        "clusters" => ("clusterId", 20, "Cluster"),
        "instances" => ("instanceId", 20, "Instance"),
        "users" => ("userId", 50, "User"),
        _ => return None,
    })
}

pub fn mutable(kind: &str, field: &str) -> bool {
    matches!(
        (kind, field),
        ("clusters" | "instances", "labels")
            | ("clusters", "displayName")
            | ("users", "databaseRoles")
    )
}
