//! Names and keys of Azure Table Storage.
pub fn table_name(s: &str) -> bool {
    (3..=63).contains(&s.len())
        && s.as_bytes()[0].is_ascii_alphabetic()
        && s.bytes().all(|b| b.is_ascii_alphanumeric())
}
#[derive(Debug, PartialEq, Eq)]
pub enum BadKey {
    Long,
    Character,
}
pub fn key(s: &str) -> Result<(), BadKey> {
    if s.encode_utf16().count() > 1024 {
        return Err(BadKey::Long);
    }
    if s.chars()
        .any(|c| c.is_control() || matches!(c, '/' | '\\' | '#' | '?'))
    {
        return Err(BadKey::Character);
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn keys_use_utf16_and_names_do_not_follow_queues() {
        assert!(table_name("Jobs1"));
        assert!(!table_name("job-1"));
        assert_eq!(key("o'clock"), Ok(()));
        assert_eq!(key(&"😀".repeat(512)), Ok(()));
        assert_eq!(key(&"😀".repeat(513)), Err(BadKey::Long));
        assert_eq!(key("a/b"), Err(BadKey::Character));
    }
}
