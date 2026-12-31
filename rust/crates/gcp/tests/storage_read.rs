#[path = "../../rules/src/gcp/storage.rs"]
mod storage;
use storage::{Media::*, Refusal::*, check_version, media};

#[test]
fn media_uses_the_selected_revision() {
    let bytes = b"0123456789";
    let tag = "\"v2\"";
    let current = [tag];
    let read = |range, known| media(bytes, tag, range, known);
    for r in ["bytes=-3", "bytes=7-", "bytes=7-999999999999999999"] {
        assert_eq!(
            read(r, &current),
            Ok(Partial {
                first: 7,
                bytes: b"789"
            })
        );
    }
    for stale in [
        &["W/\"v2\""][..],
        &["\"v1\""],
        &[tag, tag],
        &["Wed, 23 Dec 2026 00:00:00 GMT"],
    ] {
        assert_eq!(media(bytes, tag, "invalid", stale), Ok(Full(bytes)));
    }
    for malformed in [
        "bytes=5-2",
        "bytes=+2-",
        "bytes=-",
        "bytes=0-1,2-3",
        "bytes=0000000000000000000-",
    ] {
        assert_eq!(read(malformed, &[]), Err(Invalid));
    }
    for range in ["bytes=-0", "bytes=10-"] {
        assert_eq!(read(range, &[]), Err(RequestedRangeNotSatisfiable));
    }
    assert_eq!(
        media(b"", tag, "bytes=-1", &[]),
        Err(RequestedRangeNotSatisfiable)
    );
    assert_eq!(check_version(None, Some(0), None), Ok(()));
    assert_eq!(check_version(None, Some(0), Some(1)), Err(ConditionNotMet));
    assert_eq!(
        check_version(Some((7, 2)), Some(7), Some(1)),
        Err(ConditionNotMet)
    );
    assert_eq!(check_version(Some((7, 2)), Some(7), Some(2)), Ok(()));
}

#[test]
fn persisted_revision_bounds_use_bytes_and_both_generation_counters() {
    use storage::{StoredRevision, valid_metadata};
    let key = "界".repeat(21);
    let value = "é".repeat(128);
    let fields: Vec<_> = (0..16).map(|i| format!("{i:x}{key}")).collect();
    assert!(valid_metadata(
        fields.iter().map(|k| (k.as_str(), value.as_str()))
    ));
    assert!(!valid_metadata(
        fields
            .iter()
            .map(|k| (k.as_str(), ""))
            .chain([("extra", "")])
    ));
    for (name, text) in [
        ("", ""),
        (&format!("{key}aa"), ""),
        ("a", &format!("{value}x")),
        ("x\0", ""),
        ("a", "\r"),
    ] {
        assert!(!valid_metadata([(name, text)]));
    }
    let mut r = StoredRevision {
        generation: 1,
        metageneration: 2,
        bytes: 10,
        content_type: "text/plain",
    };
    assert!(r.valid(10, true, true));
    assert!(!r.valid(9, true, true));
    assert!(!r.valid(10, false, true));
    assert!(!r.valid(10, true, false));
    r.metageneration = 0;
    assert!(!r.valid(10, true, true));
    r.metageneration = 1;
    r.generation = 0;
    assert!(!r.valid(10, true, true));
}

#[test]
fn bucket_and_exact_object_names_have_distinct_rules() {
    use storage::{bucket_name, object_name};
    assert!(bucket_name("sdk-exact.us"));
    for bad in [
        "ab",
        "a..bc",
        "127.0.0.1",
        "google-local",
        "bad/segment",
        "-test",
    ] {
        assert!(!bucket_name(bad))
    }
    for key in ["a/b", "a//b", "a%2Fb", "a/../b", "雪", "/leading", "tail/"] {
        assert!(object_name(key))
    }
    for key in [".", "..", "no\n", "", &"雪".repeat(342)] {
        assert!(!object_name(key))
    }
}

#[test]
fn upload_ranges_only_extend_the_accepted_prefix() {
    use storage::{
        MAX_UPLOADS, OBJECT_BYTES, Part, SESSION_SECONDS,
        UploadError::{Invalid, TooLarge},
    };
    let unit = 256 << 10;
    let first = Part::parse("bytes 0-262143/*", unit).unwrap();
    assert_eq!(first.advance(0, None, false), Ok((0, false)));
    assert_eq!(first.advance(unit, None, false), Ok((unit, false)));
    assert_eq!(first.advance(0, None, true), Err(Invalid));
    let last = Part::parse("bytes 262143-262145/262146", 3).unwrap();
    assert_eq!(last.advance(0, None, false), Err(Invalid));
    assert_eq!(last.advance(unit, None, true), Ok((1, true)));
    assert_eq!(last.advance(unit, Some(262147), false), Err(Invalid));
    assert_eq!(
        Part::parse("bytes */262144", 0)
            .unwrap()
            .advance(unit, None, false),
        Ok((0, true))
    );
    assert_eq!(
        Part::parse("bytes 0-1/*", 2)
            .unwrap()
            .advance(0, None, false),
        Err(Invalid)
    );
    assert_eq!(
        Part::parse("bytes */1048577", 0)
            .unwrap()
            .advance(0, None, false),
        Err(TooLarge)
    );
    assert!(matches!(Part::parse("", OBJECT_BYTES + 1), Err(TooLarge)));
    for range in [
        "bytes */*",
        "bytes 0-1/2",
        "bytes 0-0/0",
        "bytes +0-0/*",
        "bytes 0-0/9999999999999999999",
    ] {
        assert!(matches!(Part::parse(range, 1), Err(Invalid)));
    }
    assert_eq!((SESSION_SECONDS, MAX_UPLOADS), (604800, 100));
}

#[test]
fn selection_and_grouping_use_whole_response_members_and_exact_names() {
    use storage::{listing_key, valid_fields};
    for selector in ["*", "name,size", "crc32c,md5Hash", "prefixes,nextPageToken"] {
        assert!(valid_fields(selector));
    }
    for selector in [
        "",
        ",",
        "name,",
        "*,name",
        "items(name)",
        "metadata/key",
        "1name",
        "na me",
    ] {
        assert!(!valid_fields(selector));
    }
    for name in ["親/子/", "親/子/a", "親/子/b/c"] {
        assert_eq!(listing_key(name, "親/", "/"), Some(("親/子/", true)));
        assert_eq!(listing_key(name, "親/", ""), Some((name, false)));
    }
    assert_eq!(listing_key("親/子", "親/", "/"), Some(("親/子", false)));
    assert_eq!(listing_key("親/子", "他/", "/"), None);
}
