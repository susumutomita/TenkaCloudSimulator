use crate::policy::ADMINISTRATOR;
use alloc::string::String;

pub const TTL_MS: i64 = 15 * 60 * 1000;
pub const LIMIT: usize = 1000;

fn valid_name(name: &str) -> bool {
    name.bytes()
        .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
}
pub fn operator_token(value: &str) -> bool {
    (32..=256).contains(&value.len()) && valid_name(value)
}
pub fn participant(name: &str) -> bool {
    (1..=64).contains(&name.len()) && name != ADMINISTRATOR && valid_name(name)
}
pub fn select(authenticated: &str, requested: &[u8], capabilities: bool) -> Option<String> {
    if authenticated == ADMINISTRATOR && !requested.is_empty() {
        Some(String::from_utf8_lossy(requested).into_owned())
    } else if requested.is_empty() || requested == authenticated.as_bytes() || capabilities {
        Some(authenticated.into())
    } else {
        None
    }
}
pub fn expires(now: i64, parent: i64) -> i64 {
    parent.min(now.saturating_add(TTL_MS))
}
pub fn full(count: usize, replacing: bool) -> bool {
    count >= LIMIT && !replacing
}
