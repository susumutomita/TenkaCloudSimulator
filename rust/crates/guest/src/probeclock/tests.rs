#![allow(
    clippy::disallowed_methods,
    reason = "synthetic monotonic anchors, no wall clock"
)]
use super::*;
use ::http::{Request, Response};

fn clock(n: u8) -> Clock {
    Clock::new_platform(Instant::now(), 100_000, &[n; 48][..], LINUX_MONOTONIC).unwrap()
}

#[test]
fn anchored_deadlines_and_negative_floor() {
    let anchor = Instant::now();
    let ticks = 105 * DAY_MS;
    let c = Clock::new_platform(anchor, ticks, &[8; 48][..], LINUX_MONOTONIC).unwrap();
    for delta in [7999, -1, 0, -DAY_MS, DAY_MS] {
        let v = c.time_at(ticks + delta).unwrap();
        assert_eq!(c.millis(v).unwrap(), ticks + delta);
    }
    assert_eq!(
        c.time_at(ticks + 7999).unwrap() - anchor,
        Duration::from_millis(7999)
    );
    assert_eq!(
        c.millis(anchor - Duration::from_nanos(1)).unwrap(),
        ticks - 1
    );
    assert_eq!(
        c.millis(anchor - Duration::from_nanos(1_000_001)).unwrap(),
        ticks - 2
    );
    assert_eq!(
        c.millis(anchor + Duration::from_nanos(999_999)).unwrap(),
        ticks
    );
    assert!(c.time_at(ticks + DAY_MS + 1).is_err());
    assert!(c.time_at(ticks - DAY_MS - 1).is_err());
    for bad in [0, -1, MAX_TICKS + 1] {
        assert!(c.time_at(bad).is_err());
        assert!(Clock::new_platform(anchor, bad, &[1; 48][..], LINUX_MONOTONIC).is_err());
    }
    let max = Clock::new_platform(anchor, MAX_TICKS, &[2; 48][..], DARWIN_UPTIME_RAW).unwrap();
    assert!(max.millis(anchor + Duration::from_millis(1)).is_err());
    let min = Clock::new_platform(anchor, 1, &[2; 48][..], DARWIN_UPTIME_RAW).unwrap();
    assert!(min.millis(anchor - Duration::from_nanos(1)).is_err());
}

#[test]
fn platform_entropy_and_bootstrap() {
    let anchor = Instant::now();
    for name in ["", "wall", "CLOCK_MONOTONIC", "linux-clock-monotonic-extra"] {
        assert!(Clock::new_platform(anchor, 1, &[1; 48][..], name).is_err());
    }
    for n in [0, 15, 16, 47] {
        assert!(Clock::new_platform(anchor, 1, &[1; 48][..n], LINUX_MONOTONIC).is_err());
    }
    for kind in [LINUX_MONOTONIC, DARWIN_UPTIME_RAW] {
        let bytes: Vec<u8> = (0..48).collect();
        let c = Clock::new_platform(anchor, 1, bytes.as_slice(), kind).unwrap();
        let b = c.bootstrap();
        assert_eq!(b.domain, "mono-000102030405060708090a0b0c0d0e0f");
        assert_eq!(b.clock, kind);
        assert_eq!(b.version, 2);
        assert_eq!(
            b.key,
            "101112131415161718191a1b1c1d1e1f202122232425262728292a2b2c2d2e2f"
        );
    }
    assert_ne!(clock(3).domain(), clock(4).domain());
}

#[test]
fn sample_wire_contract() {
    let c = clock(3);
    let nonce = "ab".repeat(32);
    let sample = c.sample_at(&nonce, c.anchor).unwrap();
    assert_eq!(sample.valid_until_ms - sample.ticks_ms, 30_000);
    // Independent HMAC-SHA256 vectors for the synthetic bootstrap bytes.
    assert_eq!(
        sample.mac,
        "44a34e53c5b2ceadea04468597c0d035ef18239196455810fb8b988f1d12cb0e"
    );
    let json = serde_json::to_value(sample).unwrap();
    assert_eq!(json["ticksMs"], 100000);
    assert_eq!(json["validUntilMs"], 130000);
    assert_eq!(json["version"], 2);
    assert_eq!(json["domain"], c.domain());
    assert_eq!(json["nonce"], nonce);
    assert!(json.get("key").is_none());
    for invalid in [
        "",
        "bad",
        &"z".repeat(64),
        &"AB".repeat(32),
        &"01".repeat(31),
    ] {
        assert!(c.sample(invalid).is_err());
    }
}

fn request(path: &str, body: Vec<u8>) -> Request<Vec<u8>> {
    Request::post(path)
        .header("x-simulator-clock-nonce", "ab".repeat(32))
        .body(body)
        .unwrap()
}

#[test]
fn response_authenticates_escaped_path_status_request_and_binary_reply() {
    for (n, path, input, body, expected) in [
        (
            5,
            "/probe/read",
            b"".as_slice(),
            b"retained".as_slice(),
            "d9d899890fbd63cf9371355abd5e9ad75887e1f0f8a21ea3386e8beb242c37a7",
        ),
        (
            8,
            "/probe/a%2fb?q=suffix",
            b"input",
            b"\x00\xff\n",
            "053511b063a04a7c317a500e43d247a5177d1a036f95a4be887f4bc64ed3ee21",
        ),
    ] {
        let c = clock(n);
        let r = c.signed_handler(request(path, input.to_vec()), |req| {
            assert_eq!(req.body(), input);
            Response::builder().status(202).body(body.to_vec()).unwrap()
        });
        assert_eq!(r.status(), 202);
        assert_eq!(r.body(), body);
        assert_eq!(r.headers()["x-simulator-clock-mac"], expected);
        assert_eq!(r.headers()["x-simulator-clock-domain"], c.domain());
    }
}

#[test]
fn preserves_only_json_or_plain_text_and_bounds_each_direction() {
    let c = clock(6);
    for kind in [
        "application/json",
        "text/html; charset=utf-8",
        "application/json; charset=utf-8",
        "",
    ] {
        let r = c.signed_handler(request("/", vec![0; 8192]), |_| {
            Response::builder()
                .header("content-type", kind)
                .header("cache-control", "no-store")
                .body(vec![0; 65536])
                .unwrap()
        });
        assert_eq!(r.status(), 200);
        assert_eq!(r.body().len(), 65536);
        assert_eq!(
            r.headers()["content-type"],
            if kind == "application/json" {
                kind
            } else {
                "text/plain; charset=utf-8"
            }
        );
        assert_eq!(r.headers()["cache-control"], "no-store");
        assert_eq!(r.headers()["x-content-type-options"], "nosniff");
    }
    let missing = c.signed_handler(Request::new(vec![]), |_| unreachable!());
    let large = c.signed_handler(request("/", vec![0; 8193]), |_| unreachable!());
    let overflow = c.signed_handler(request("/", vec![]), |_| Response::new(vec![0; 65537]));
    for (r, code, body) in [
        (missing, 400, "Clock nonce required\n"),
        (large, 400, "Clock request exceeds bound\n"),
        (overflow, 500, "Clock reply exceeds bound\n"),
    ] {
        assert_eq!(r.status(), code);
        assert_eq!(r.body(), body.as_bytes());
        assert!(!r.headers().contains_key("x-simulator-clock-mac"));
        assert_eq!(r.headers()["x-content-type-options"], "nosniff");
    }
}

#[test]
fn request_stream_is_bounded_and_read_failures_are_unsigned() {
    use std::io::{self, Cursor};
    struct Broken;
    impl io::Read for Broken {
        fn read(&mut self, _: &mut [u8]) -> io::Result<usize> {
            Err(io::Error::other("synthetic error"))
        }
    }
    let c = clock(7);
    let mut input = Cursor::new(vec![0; 1 << 16]);
    let r = c.signed_reader(request("/", vec![]).map(|_| &mut input), |_| unreachable!());
    assert_eq!(input.position(), 8193);
    assert_eq!(r.status(), 400);
    let r = c.signed_reader(request("/", vec![]).map(|_| Broken), |_| unreachable!());
    assert_eq!(r.body(), b"Clock request exceeds bound\n");
    assert!(!r.headers().contains_key("x-simulator-clock-domain"));
    let r = c.signed_reader(Request::new(Broken), |_| unreachable!());
    assert_eq!(r.body(), b"Clock nonce required\n");
}
