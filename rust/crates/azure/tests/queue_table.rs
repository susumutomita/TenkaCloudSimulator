#[path = "../../rules/src/azure/queue_table.rs"]
mod rules;
use rules::*;

#[test]
fn queue_visibility_must_begin_before_expiration() {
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

#[test]
fn table_keys_use_utf16_and_do_not_follow_queue_naming() {
    assert!(table_name("Jobs1"));
    assert!(!table_name("job-1"));
    assert!(key("o'clock"));
    assert!(key(&"😀".repeat(512)));
    assert!(!key(&"😀".repeat(513)));
    assert!(!key("a/b"));
}
