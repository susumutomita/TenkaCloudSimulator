//! Bounds of Azure Queue Storage, independent of SQLite and the host clock.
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

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn visibility_must_begin_before_expiration() {
        assert!(queue_name("job-1"));
        for name in ["a--b", "Jobs", "bad-", "-bad", "ab"] {
            assert!(!queue_name(name));
        }
        assert_eq!(expiration(100, 1, 0), Some(101));
        assert_eq!(expiration(100, 2, 2), None);
        assert_eq!(expiration(100, -1, WEEK), Some(253402300799));
        assert_eq!(expiration(100, WEEK + 1, 0), None);
        assert_eq!(expiration(100, 0, 0), None);
    }
}
