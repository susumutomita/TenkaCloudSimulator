#[path = "../../rules/src/azure/blob.rs"]
mod blob;
use blob::{Checksum, Conditions, Download, Headers, Refusal::*};

#[test]
fn conditional_range_never_changes_the_stored_bytes() {
    let data = b"0123456789";
    let header = |range| Headers {
        range,
        native_range: None,
        md5: None,
        crc64: None,
    };
    let read = |h: Headers<'_>, cond| h.admit()?.select(data, "tag", 5, cond);
    assert_eq!(
        read(header(None), Conditions::default()),
        Ok(Download::Full(data))
    );
    for (raw, first, bytes) in [
        ("bytes=2-5", 2, &b"2345"[..]),
        ("bytes=7-", 7, b"789"),
        ("bytes=8-999", 8, b"89"),
    ] {
        assert_eq!(
            read(
                Headers {
                    native_range: Some(raw),
                    md5: Some("true"),
                    ..header(Some("ignored"))
                },
                Conditions::default()
            ),
            Ok(Download::Partial {
                first,
                bytes,
                checksum: Checksum::Md5
            })
        );
    }
    for raw in [
        "bytes=-3",
        "bytes=+1-2",
        "bytes=0-1,2-3",
        "bytes=9223372036854775808-",
        "",
    ] {
        assert_eq!(
            read(header(Some(raw)), Conditions::default()),
            Err(InvalidHeaderValue)
        );
    }
    let past = || header(Some("bytes=10-"));
    assert_eq!(read(past(), Conditions::default()), Err(InvalidRange));
    assert_eq!(
        read(header(Some("bytes=5-2")), Conditions::default()),
        Err(InvalidRange)
    );
    assert_eq!(
        read(
            past(),
            Conditions {
                if_match: Some("old"),
                ..Default::default()
            }
        ),
        Err(ConditionNotMet)
    );
    assert_eq!(
        read(
            past(),
            Conditions {
                if_none_match: Some("*"),
                ..Default::default()
            }
        ),
        Err(NotModified)
    );
    assert_eq!(
        read(
            past(),
            Conditions {
                modified_since: Some(5),
                ..Default::default()
            }
        ),
        Err(NotModified)
    );
    assert!(
        Headers {
            md5: Some("true"),
            crc64: Some("true"),
            ..past()
        }
        .admit()
        .is_err()
    );
    let large = vec![0; (4 << 20) + 1];
    let crc = || {
        Headers {
            crc64: Some("true"),
            ..header(Some("bytes=0-"))
        }
        .admit()
        .unwrap()
    };
    assert_eq!(
        crc().select(&large, "tag", 0, Conditions::default()),
        Err(OutOfRangeInput)
    );
    assert!(matches!(
        crc().select(&large[1..], "tag", 0, Conditions::default()),
        Ok(Download::Partial {
            checksum: Checksum::Crc64,
            ..
        })
    ));
}

#[test]
fn stored_blob_requires_canonical_keys_and_bounded_properties() {
    use blob::{stored_metadata, stored_properties};
    let tag = "\"0x0123456789abcdef0123456789abcdef\"";
    let valid = |name: &str| stored_properties(name, tag, "application/octet-stream", 8 << 20);
    assert!(valid(&"界".repeat(1024)));
    assert!(valid(&"/".repeat(253)));
    for name in [
        "",
        "x\u{0080}",
        "x\u{ffff}",
        &"a".repeat(1025),
        &"/".repeat(254),
    ] {
        assert!(!valid(name));
    }
    assert!(!stored_properties(
        "a",
        &tag.to_ascii_uppercase(),
        "text/plain",
        0
    ));
    assert!(!stored_properties("a", tag, "text/plain", (8 << 20) + 1));
    assert!(!stored_properties("a", tag, " ", 0));
    assert!(stored_metadata(8192, [("_x", ""), ("a1", " ~")]));
    assert!(!stored_metadata(8193, [("x", "")]));
    assert!(!stored_metadata(12, [("a", ""), ("a", "")]));
    for pair in [("Upper", ""), ("x", "\n"), ("x", "界"), ("1key", "")] {
        assert!(!stored_metadata(15, [pair]));
    }
}

#[test]
fn a_blob_path_is_not_a_container_name() {
    assert!(blob::container_name("sdk-exact"));
    for key in ["a/b", "a--b", "ab", "a.b", "A-b", "a-b-", "雪"] {
        assert!(!blob::container_name(key));
        assert!(blob::blob_name(key));
    }
}

#[test]
fn metadata_replacement_and_delete_require_the_selected_revision() {
    for (current, required, excluded, expected) in [
        (None, Some("*"), None, Err(ConditionNotMet)),
        (None, None, Some("*"), Ok(())),
        (Some("a"), None, Some("*"), Err(ConditionNotMet)),
        (Some("a"), None, Some("a"), Err(ConditionNotMet)),
        (Some("a"), None, Some("b"), Ok(())),
        (Some("a"), Some("b"), None, Err(ConditionNotMet)),
        (Some("a"), Some("a"), None, Ok(())),
        (Some("a"), Some("*"), None, Ok(())),
    ] {
        assert_eq!(
            Conditions {
                if_match: required,
                if_none_match: excluded,
                modified_since: None
            }
            .check_write(current),
            expected
        );
    }
}
