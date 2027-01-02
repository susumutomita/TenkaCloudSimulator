use super::*;
use serde_json::json;

fn parse(suffix: &str, body: &[u8]) -> Result<(), Error> {
    decode(true, "POST", &format!("{PATH}/{suffix}"), "", body, true).map(drop)
}

#[test]
fn trusted_actor_precedes_method_body_and_route() {
    for suffix in [
        "availability",
        "resolve",
        "seal",
        "unknown/api/read",
        "clock",
    ] {
        let path = format!("{PATH}/{suffix}");
        assert_eq!(
            decode(false, "GET", &path, "bad", b"", false).unwrap_err(),
            Error(403, "Operator authentication required")
        );
        for (method, query) in [("GET", ""), ("POST", "x")] {
            assert_eq!(
                precheck(true, method, &path, query),
                Err(Error(400, "Invalid Battle request"))
            );
        }
    }
    assert!(precheck(true, "POST", PATH, "").is_err());
    assert_eq!(
        parse("missing", b"{}"),
        Err(Error(404, "404 page not found"))
    );
    assert_eq!(
        parse("missing", b"{"),
        Err(Error(400, "Invalid Battle body"))
    );
}

#[test]
fn golden_keys_byte_lengths_and_owner_bounds() {
    let cases: Vec<serde_json::Value> = serde_json::from_str(include_str!(
        "../../../../../../internal/server/testdata/battle-deployment-key-v1.json"
    ))
    .unwrap();
    assert_eq!(cases.len(), 2);
    for mut case in cases {
        case["version"] = json!(1);
        let raw = serde_json::to_vec(&case).unwrap();
        let path = format!("{PATH}/resolve");
        let Request::Resolve { mut owner, key } =
            decode(true, "POST", &path, "", &raw, false).unwrap()
        else {
            panic!()
        };
        assert_eq!(owner.key(), key);
        assert_eq!(serde_json::to_value(&owner).unwrap(), case["owner"]);
        parse("seal", &raw).unwrap();
        case["key"] = json!("different");
        assert_eq!(
            parse("seal", &serde_json::to_vec(&case).unwrap()),
            Err(Error(400, "Invalid Battle correlation"))
        );
        for bad in ["", "x\u{85}z", "y\u{fffd}z", "\u{3000}y", "y "] {
            owner.job_id = bad.into();
            assert!(!owner.valid());
        }
        owner.job_id = "é".repeat(512);
        assert!(owner.valid());
        owner.job_id.push('x');
        assert!(!owner.valid());
        owner.job_id = "x".into();
        owner.unit_hash = "A".repeat(64);
        assert!(!owner.valid());
        owner.unit_hash = "0".repeat(64);
        assert!(owner.valid());
        for bad in [-1, 0, 1 << 53] {
            owner.deployed_at = bad;
            assert!(!owner.valid());
        }
    }
}

#[test]
fn exact_duplicates_depth_and_wire_bounds() {
    for raw in [
        r#"{"version":1,"version":2}"#,
        r#"{"owner":{"teamId":"a","team\u0049d":"b"}}"#,
        "{} {}",
        "[",
        "1e999",
        "[[[[[[[[[0]]]]]]]]]",
    ] {
        assert_eq!(
            parse("availability", raw.as_bytes()),
            Err(Error(400, "Invalid Battle body"))
        );
    }
    assert_eq!(
        parse("unknown", b"[[[[[[[[0]]]]]]]]"),
        Err(Error(404, "404 page not found"))
    );
    let mut bytes = br#"{"version":1}"#.to_vec();
    bytes.resize(MAX_BODY, b' ');
    parse("availability", &bytes).unwrap();
    bytes.push(b' ');
    for bad in [&bytes[..], b"\xff" as &[u8]] {
        assert_eq!(
            parse("availability", bad),
            Err(Error(400, "Invalid Battle body"))
        );
    }
}

#[test]
fn go_fold_and_scalar_null_behavior_after_duplicate_pass() {
    parse(
        "availability",
        br#"{"version":2,"VERSION":1,"Version":null}"#,
    )
    .unwrap();
    for body in [
        r#"{"version":1.0}"#,
        r#"{"version":"1"}"#,
        r#"{"version":1,"extra":null}"#,
        "[]",
        "null",
    ] {
        assert_eq!(
            parse("availability", body.as_bytes()),
            Err(Error(400, "Invalid availability request"))
        );
    }
    let path = format!("{PATH}/clock");
    let body = serde_json::to_vec(&json!({"version":2,"nonce":"0".repeat(64)})).unwrap();
    assert_eq!(
        decode(true, "POST", &path, "", &body, false).unwrap_err(),
        Error(400, "Clock unavailable")
    );
    parse("clock", &body).unwrap();
    assert_eq!(
        parse("clock", br#"{"version":2}"#),
        Err(Error(400, "Invalid clock nonce"))
    );
}

#[test]
fn known_slot_precedes_v1_only_command_gate_and_sealed_read() {
    let mut cmd = json!({"version":1,"key":"a".repeat(32),"command":"read","service":"frontend",
        "binding":{"owner":"1".repeat(64),"deployment":"2".repeat(64),"lease":"3".repeat(64),"backendIncarnation":"4".repeat(64)}});
    let path = format!("{PATH}/handle/frontend/read");
    let data = serde_json::to_vec(&cmd).unwrap();
    let Request::Command {
        handle,
        slot,
        action,
        raw,
    } = decode(true, "POST", &path, "", &data, true).unwrap()
    else {
        panic!()
    };
    assert_eq!((handle, slot, action), ("handle", "frontend", "read"));
    check_command(action, raw, true, true).unwrap();
    assert_eq!(
        check_command("start", b"{}", false, true),
        Err(Error(409, "Unknown Battle receipt"))
    );
    assert_eq!(
        check_command("start", raw, true, true),
        Err(Error(400, "Invalid Battle command"))
    );
    cmd["version"] = json!(2);
    assert_eq!(
        check_command(action, &serde_json::to_vec(&cmd).unwrap(), true, false),
        Err(Error(400, "Invalid Battle command"))
    );
    cmd["version"] = json!(1);
    cmd["command"] = json!("start");
    cmd["deadline"] = json!({"domain":"qualified","epochMs":1});
    assert_eq!(
        check_command("start", &serde_json::to_vec(&cmd).unwrap(), true, true),
        Err(Error(409, "Battle admission sealed"))
    );
}
