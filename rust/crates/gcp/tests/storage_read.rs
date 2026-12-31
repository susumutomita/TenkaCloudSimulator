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
