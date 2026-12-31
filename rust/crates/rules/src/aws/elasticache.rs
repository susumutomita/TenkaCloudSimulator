//! ElastiCache configuration constraints and clock-based lifecycle decisions.
pub fn identifier(name: &str, max: usize) -> bool {
    name.len() <= max
        && name.as_bytes().first().is_some_and(u8::is_ascii_alphabetic)
        && name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
        && !name.ends_with('-')
        && !name.contains("--")
}

pub fn parameter_group(name: &str) -> bool {
    name.len() <= 255
        && name.as_bytes().first().is_some_and(u8::is_ascii_alphabetic)
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b".:-".contains(&b))
}

pub fn topic_arn(arn: &str) -> bool {
    let Some(rest) = arn.strip_prefix("arn:aws:sns:") else {
        return false;
    };
    let mut parts = rest.split(':');
    let (Some(region), Some(account), Some(name)) = (parts.next(), parts.next(), parts.next())
    else {
        return false;
    };
    parts.next().is_none()
        && !region.is_empty()
        && region
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
        && account.len() == 12
        && account.bytes().all(|b| b.is_ascii_digit())
        && (1..=256).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_-".contains(&b))
}

pub fn network_id(id: &str, prefix: &str) -> bool {
    id.strip_prefix(prefix).is_some_and(|s| {
        matches!(s.len(), 8 | 17)
            && s.bytes()
                .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
    })
}

pub fn snapshot_time(value: &str) -> bool {
    matches!(
        value.as_bytes(),
        [b'0'..=b'1', b'0'..=b'9', b':', b'0'..=b'5', b'0'..=b'9']
            | [b'2', b'0'..=b'3', b':', b'0'..=b'5', b'0'..=b'9']
    )
}

pub fn valid_nodes(engine: &str, n: f64) -> bool {
    let max = if matches!(engine, "redis" | "valkey") {
        1.0
    } else {
        40.0
    };
    (1.0..=max).contains(&n) && n == (n as u8) as f64
}

/// Compare the stored instant before rounding to preserve RFC3339Nano precision.
pub fn in_transition(now_ns: i128, since_ns: i128) -> bool {
    now_ns.saturating_sub(since_ns) < 3_000_000_000
}
