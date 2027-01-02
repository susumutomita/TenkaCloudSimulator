//! Bounds of Azure Queue Storage, independent of SQLite and the host clock.
pub const WEEK: i64 = 7 * 86400;
/// The greatest request body and the greatest message text, in bytes.
pub const MAX_REQUEST: usize = 512 << 10;
pub const MAX_MESSAGE: usize = 64 << 10;
/// The greatest number of queues and messages, and the bytes of all texts.
pub const MAX_QUEUES: i64 = 1000;
pub const MAX_MESSAGES: i64 = 10000;
pub const MAX_STORED: i64 = 32 << 20;
/// The time of a message that never expires, the last second of year 9999.
pub const NEVER: i64 = 253402300799;

pub fn queue_name(s: &str) -> bool {
    super::resource_name(s)
}
pub fn expiration(now: i64, ttl: i64, delay: i64) -> Option<i64> {
    let end = match ttl {
        -1 => NEVER,
        1..=WEEK => now.checked_add(ttl)?,
        _ => return None,
    };
    ((0..=WEEK).contains(&delay) && now.checked_add(delay)? < end).then_some(end)
}

/// Whether the text of a new message fits, or one that replaces another text.
pub fn fits(messages: i64, stored: i64, replaced: Option<usize>, text: usize) -> bool {
    (replaced.is_some() || messages < MAX_MESSAGES)
        && stored - replaced.unwrap_or(0) as i64 + text as i64 <= MAX_STORED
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
        assert_eq!(expiration(100, -1, WEEK), Some(NEVER));
        assert_eq!(expiration(100, WEEK + 1, 0), None);
        assert_eq!(expiration(100, 0, 0), None);
    }
    #[test]
    fn a_full_account_still_changes_messages() {
        assert!(fits(MAX_MESSAGES - 1, 0, None, 1));
        assert!(!fits(MAX_MESSAGES, 0, None, 1));
        assert!(fits(MAX_MESSAGES, MAX_STORED, Some(5), 5));
        assert!(!fits(1, MAX_STORED, Some(5), 6));
    }
}
