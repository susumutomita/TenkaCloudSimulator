//! Project-local, pull-only Pub/Sub v1 bounds.
pub const MAX_MESSAGES: usize = 1000;
pub const MAX_BYTES: usize = 10_000_000;
pub const RETENTION_MS: i64 = 7 * 86_400_000;
pub const EXPIRY_MS: i64 = 31 * 86_400_000;

pub fn valid_id(_: &str, id: &str) -> bool {
    (3..=255).contains(&id.len())
        && id.as_bytes()[0].is_ascii_alphabetic()
        && !id.starts_with("goog")
        && id
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"._~+%-".contains(&b))
}

pub fn deadline(seconds: i64) -> Option<i64> {
    match seconds {
        0 => Some(10),
        10..=600 => Some(seconds),
        _ => None,
    }
}
pub fn attribute(key: &str, value: &str) -> bool {
    (1..=256).contains(&key.len()) && !key.starts_with("goog") && value.len() <= 1024
}
