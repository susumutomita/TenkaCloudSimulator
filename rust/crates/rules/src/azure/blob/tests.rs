use super::*;
use alloc::string::ToString;

#[test]
fn a_range_never_changes_the_stored_bytes() {
    let data = b"0123456789";
    let header = |range| Headers {
        range,
        ..Default::default()
    };
    let read = |h: Headers<'_>| h.admit()?.select(data);
    assert_eq!(read(header(None)), Ok(Download::Full(data)));
    for (raw, first, bytes) in [
        ("bytes=2-5", 2, &b"2345"[..]),
        ("bytes=7-", 7, b"789"),
        ("bytes=8-999", 8, b"89"),
    ] {
        let both = Headers {
            native_range: Some(raw),
            md5: Some("true"),
            ..header(Some("ignored"))
        };
        assert_eq!(
            read(both),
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
        assert_eq!(read(header(Some(raw))), Err(RANGE));
    }
    for raw in ["bytes=10-", "bytes=5-2"] {
        assert_eq!(read(header(Some(raw))), Err(NO_RANGE));
    }
    let checked = |md5, crc64| Headers {
        md5,
        crc64,
        ..header(Some("bytes=0-"))
    };
    assert_eq!(
        read(checked(Some("true"), Some("true"))).unwrap_err(),
        CHECKSUMS
    );
    let large = alloc::vec![0; MAX_CHECKED + 1];
    let crc = checked(None, Some("true")).admit().unwrap();
    assert_eq!(crc.select(&large), Err(CHECKSUM_SIZE));
    assert!(crc.select(&large[1..]).is_ok());
}

#[test]
fn a_stored_blob_has_a_valid_name_and_bounded_properties() {
    let tag = "\"0x0123456789abcdef0123456789abcdef\"";
    let valid = |name: &str| stored_properties(name, tag, "text/plain", 8 << 20);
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
    assert!(container_name("sdk-exact"));
    for key in ["a/b", "a--b", "ab", "a.b", "A-b", "a-b-", "雪"] {
        assert!(!container_name(key));
        assert!(blob_name(key));
    }
}

#[test]
fn metadata_names_are_one_name_in_every_case() {
    let check = |fields: &[(&str, &str)]| {
        metadata(
            &fields
                .iter()
                .map(|(k, v)| (k.to_string(), v.to_string()))
                .collect(),
        )
    };
    assert!(check(&[("_x", ""), ("A1", " ~")]).is_ok_and(|m| m.contains_key("a1")));
    for bad in [
        &[("Stage", "a"), ("stage", "b")][..],
        &[("1key", "")],
        &[("x-y", "")],
        &[("x", "\n")],
        &[("x", "界")],
    ] {
        assert_eq!(check(bad).unwrap_err().code, "InvalidMetadata");
    }
}

#[test]
fn a_write_needs_the_selected_revision_and_a_read_may_be_unmodified() {
    for (current, required, excluded, write, read) in [
        (None, Some("*"), None, Err(CONDITION), Err(CONDITION)),
        (None, None, Some("*"), Ok(()), Ok(())),
        (
            Some("a"),
            None,
            Some("*"),
            Err(CONDITION),
            Err(NOT_MODIFIED),
        ),
        (Some("a"), None, Some("b"), Ok(()), Ok(())),
        (Some("a"), Some("b"), None, Err(CONDITION), Err(CONDITION)),
        (Some("a"), Some("a"), None, Ok(()), Ok(())),
    ] {
        let condition = Conditions {
            if_match: required,
            if_none_match: excluded,
            modified_since: None,
        };
        let current = current.map(|etag| Revision { etag, modified: 5 });
        assert_eq!(condition.check(current, false), write);
        assert_eq!(condition.check(current, true), read);
    }
    let since = Conditions {
        modified_since: Some(5),
        ..Default::default()
    };
    let stored = |modified| {
        Some(Revision {
            etag: "a",
            modified,
        })
    };
    assert_eq!(since.check(stored(5), true), Err(NOT_MODIFIED));
    assert_eq!(since.check(stored(6), true), Ok(()));
}

#[test]
fn the_budget_counts_what_a_write_frees() {
    let usage = Usage {
        blobs: MAX_BLOBS,
        bytes: MAX_STORED_BYTES,
    };
    let write = |blobs, bytes, freed| {
        usage.admit(&Write {
            blobs,
            bytes,
            freed,
        })
    };
    assert!(write(0, 5, 5).is_ok());
    assert!(write(0, 5, 4).is_err());
    assert!(write(1, 0, 0).is_err());
}
