//! Azure storage account-local bounds, independent of SQLite and the host clock.
pub const WEEK: i64 = 7 * 86400;
pub fn queue_name(s: &str) -> bool {
    (3..=63).contains(&s.len())
        && !s.starts_with('-')
        && !s.ends_with('-')
        && !s.contains("--")
        && s.bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}
pub fn expiration(now: i64, ttl: i64, delay: i64) -> Option<i64> {
    let end = match ttl {
        -1 => 253402300799,
        1..=WEEK => now.checked_add(ttl)?,
        _ => return None,
    };
    ((0..=WEEK).contains(&delay) && now.checked_add(delay)? < end).then_some(end)
}
pub fn table_name(s: &str) -> bool {
    (3..=63).contains(&s.len())
        && s.as_bytes()[0].is_ascii_alphabetic()
        && s.bytes().all(|b| b.is_ascii_alphanumeric())
}
pub fn key(s: &str) -> bool {
    s.encode_utf16().count() <= 1024
        && !s
            .chars()
            .any(|c| c.is_control() || matches!(c, '/' | '\\' | '#' | '?'))
}
