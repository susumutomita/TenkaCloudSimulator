use super::*;
use alloc::{format, vec::Vec};

fn tag(key: &str, value: &str) -> Tag {
    Tag {
        key: key.into(),
        value: value.into(),
    }
}

#[test]
fn unicode_categories_and_limits() {
    assert!(validate(&[tag(&"界".repeat(128), &"字".repeat(256))]).is_ok());
    assert!(validate(&[tag(" number⁵ⅰ", "_.:/=+-@\u{00a0}\u{2028}\u{2029}")]).is_ok());
    for item in [
        tag(&"界".repeat(129), ""),
        tag("x", &"字".repeat(257)),
        tag("aWs:system", "yes"),
        tag("", ""),
        tag("x", "\t"),
        tag("x", "e\u{0301}"),
        tag("y", "\u{0345}"),
        tag("y", "\u{1c89}"),
    ] {
        assert_eq!(validate(&[item]).unwrap_err().code, "InvalidTag");
    }
    assert!(validate(&[tag("a", ""), tag("A", "")]).is_ok());
    assert_eq!(
        validate(&[tag("a", "one"), tag("a", "two")])
            .unwrap_err()
            .code,
        "InvalidTag"
    );
    let many: Vec<_> = (0..51).map(|n| tag(&format!("k{n}"), "")).collect();
    assert!(validate(&many[..50]).is_ok());
    assert_eq!(
        validate(&many).unwrap_err().message,
        "A bucket supports at most 50 user tags."
    );
}

#[test]
fn selectors_precede_method_and_checksum_checks() {
    let selectors = [
        ("default-storage-class".into(), "bad".into()),
        ("tagging".into(), String::new()),
    ];
    assert_eq!(
        operation("example", "POST", &selectors)
            .unwrap_err()
            .message,
        "Incompatible bucket query: default-storage-class"
    );
    assert_eq!(
        operation("example", "POST", &selectors[..1])
            .unwrap_err()
            .message,
        "Bucket subresource must not have a value."
    );
    assert_eq!(
        operation("example", "DELETE", &selectors[1..]).unwrap(),
        Operation::DeleteTags
    );
}

#[test]
fn compatible_version_cursors_do_not_mask_the_conflicting_selector() {
    let mixed = [
        ("versions".into(), String::new()),
        ("prefix".into(), "a".into()),
        ("tagging".into(), String::new()),
    ];
    assert_eq!(
        operation("example", "GET", &mixed).unwrap_err().message,
        "Incompatible bucket query: tagging"
    );
    let with_delete = [
        ("tagging".into(), String::new()),
        ("delete".into(), String::new()),
    ];
    assert_eq!(
        operation("example", "GET", &with_delete)
            .unwrap_err()
            .message,
        "Use POST with an empty delete query and no other selector."
    );
}
