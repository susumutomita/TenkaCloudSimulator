#[path = "../../rules/src/gcp/pubsub.rs"]
mod rules;
use rules::*;
#[test]
fn pubsub_names_leases_and_wire_limits() {
    assert!(valid_id("topics", "jobs-v1"));
    assert!(!valid_id("topics", "goog-jobs"));
    assert!(!valid_id("subscriptions", "ab"));
    assert!(!valid_id("topics", "a/b"));
    assert!(attribute(&"表".repeat(85), "ok"));
    assert!(!attribute(&"表".repeat(86), "ok"));
    assert!(!attribute("goog-id", "value"));
    assert_eq!((deadline(0), deadline(600)), (Some(10), Some(600)));
    assert_eq!((deadline(9), deadline(601)), (None, None));
    assert_eq!((MAX_MESSAGES, MAX_BYTES), (1000, 10_000_000));
    assert_eq!((RETENTION_MS, EXPIRY_MS), (604800000, 2678400000));
}
