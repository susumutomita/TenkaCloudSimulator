#![allow(
    clippy::disallowed_methods,
    reason = "local configuration validation in an ephemeral private directory only"
)]
use super::*;
use serde_json::{Value, json};
use std::{
    fs,
    os::unix::fs::{PermissionsExt, symlink},
    path::PathBuf,
};

const NOW: i64 = 1_700_000_000_000;
fn config(dir: &Path) -> Value {
    json!({
        "bundleManifest":dir.join("manifest.json"),
        "bundleArchive":dir.join("assets.tar.gz"),
        "manifestSha256":"a".repeat(64),
        "runtimeDirectory":dir,
        "layout":{"emulator":"qemu","firmware":"firmware","baseDisk":"disk"},
        "imageIds":["ami-12345678"],
        "clock":{"domain":"operator-qualified","validFromMs":NOW,"validUntilMs":NOW+MAX_LIFETIME_MS}
    })
}
struct Fixture {
    _tmp: tempfile::TempDir,
    dir: PathBuf,
    path: PathBuf,
}
impl Fixture {
    fn new() -> Result<Self> {
        let tmp = tempfile::Builder::new()
            .permissions(fs::Permissions::from_mode(0o700))
            .tempdir()?;
        let dir = tmp.path().canonicalize()?;
        let path = dir.join("runtime.json");
        fs::write(&path, [])?;
        fs::set_permissions(&path, fs::Permissions::from_mode(0o600))?;
        Ok(Self {
            _tmp: tmp,
            dir,
            path,
        })
    }
    fn check(&self, v: &Value) -> Result<RuntimeFile> {
        fs::write(&self.path, serde_json::to_vec(v)?)?;
        read_runtime_file(&self.path, NOW)
    }
}

#[test]
fn read_only_and_lifetime_bounds() -> Result<()> {
    let f = Fixture::new()?;
    let mut v = config(&f.dir);
    let cfg = f.check(&v)?;
    assert_eq!(cfg.lifetime_until_ms, NOW + 8 * 3600 * 1000);
    assert!(cfg.session_image_sha256.is_empty());
    assert_eq!(cfg.clock.domain, "operator-qualified");
    assert_eq!(cfg.layout.base_disk, "disk");
    assert_eq!(cfg.image_ids, ["ami-12345678"]);
    assert_eq!(fs::read_dir(&f.dir)?.count(), 1);
    let until = NOW + 24 * 3600 * 1000;
    for ms in [NOW + 1, until] {
        v["lifetimeUntilMs"] = json!(ms);
        v["clock"]["validUntilMs"] = json!(ms);
        v["sessionImageSha256"] = json!("b".repeat(64));
        assert_eq!(f.check(&v)?.lifetime_until_ms, ms);
    }
    for ms in [NOW - 1, NOW, until + 1] {
        v["lifetimeUntilMs"] = json!(ms);
        v["clock"]["validUntilMs"] = json!(until + 2);
        assert!(f.check(&v).is_err());
    }
    Ok(())
}

#[test]
fn ordered_validation_and_private_storage() -> Result<()> {
    let f = Fixture::new()?;
    let mut v = config(&f.dir);
    v["manifestSha256"] = json!("A".repeat(64));
    v["sessionImageSha256"] = json!("abcd");
    v["runtimeDirectory"] = json!("runtime");
    assert_eq!(f.check(&v).unwrap_err().to_string(), "invalid manifest pin");
    v["manifestSha256"] = json!("a".repeat(64));
    assert_eq!(
        f.check(&v).unwrap_err().to_string(),
        "invalid session image pin"
    );
    v["sessionImageSha256"] = json!("B".repeat(64));
    assert!(f.check(&v).is_err());
    v["sessionImageSha256"] = Value::Null;
    assert_eq!(
        f.check(&v).unwrap_err().to_string(),
        "absolute private runtime directory required"
    );
    let link = f.dir.join("link");
    symlink(&f.dir, &link)?;
    for invalid in [
        link,
        f.path.clone(),
        f.dir.join("missing"),
        f.dir.join("sub/.."),
        f.dir.join(""),
    ] {
        v["runtimeDirectory"] = json!(invalid);
        assert!(f.check(&v).is_err());
    }
    let v = config(&f.dir);
    f.check(&v)?;
    fs::set_permissions(&f.dir, fs::Permissions::from_mode(0o750))?;
    assert_eq!(
        f.check(&v).unwrap_err().to_string(),
        "private nonsymlink runtime directory required"
    );
    fs::set_permissions(&f.dir, fs::Permissions::from_mode(0o700))?;
    fs::set_permissions(&f.path, fs::Permissions::from_mode(0o644))?;
    assert_eq!(f.check(&v).unwrap_err().to_string(), "invalid runtime file");
    let data = fs::read(&f.path)?;
    assert_eq!(bounded_regular(&f.path, data.len(), false)?, data);
    assert!(bounded_regular(&f.path, data.len() - 1, false).is_err());
    let alias = f.dir.join("alias");
    symlink(&f.path, &alias)?;
    for path in [
        alias,
        f.dir.clone(),
        f.dir.join("./runtime.json"),
        "relative".into(),
    ] {
        assert!(bounded_regular(&path, MAX_CONFIG_BYTES, false).is_err());
    }
    Ok(())
}

#[test]
fn aliases_layout_and_clock() -> Result<()> {
    let f = Fixture::new()?;
    let mut ok = config(&f.dir);
    ok["imageIds"] = json!((0..16).map(|i| format!("ami-{i:032x}")).collect::<Vec<_>>());
    ok["clock"]["validFromMs"] = json!(1);
    ok["clock"]["validUntilMs"] = json!((1i64 << 53) - 1);
    ok["clock"]["domain"] = json!("A-_0".repeat(16));
    f.check(&ok)?;
    for (pointer, bad) in [
        ("/clock/validFromMs", json!(0)),
        ("/clock/validFromMs", json!(NOW + 1)),
        ("/clock/validUntilMs", json!(NOW + DEFAULT_LIFETIME_MS - 1)),
        ("/clock/validUntilMs", json!(1i64 << 53)),
        ("/clock/domain", json!("bad domain")),
        ("/clock/domain", json!("a".repeat(65))),
        ("/imageIds", Value::Null),
        ("/imageIds", json!([])),
        ("/imageIds", json!(vec!["ami-12345678"; 17])),
        ("/imageIds", json!(["ami-12345678", "ami-12345678"])),
        ("/imageIds", json!([null])),
        ("/imageIds", json!(["ami-ABCDEFGH"])),
        ("/imageIds", json!(["ami-1234567"])),
        ("/imageIds", json!([format!("ami-{}", "1".repeat(33))])),
        ("/layout/baseDisk", json!(".")),
        ("/layout/baseDisk", json!("firmware")),
        ("/layout/emulator", json!("a//b")),
        ("/layout/firmware", json!("../firmware")),
    ] {
        let mut v = ok.clone();
        *v.pointer_mut(pointer).unwrap() = bad;
        assert!(f.check(&v).is_err(), "{pointer}");
    }
    Ok(())
}

#[test]
fn structural_checks_precede_unknown_fields() {
    for data in [
        r#"{"clock":{"domain":"a","domain":"b"}}"#,
        r#"{"imageIds":[],"ImageIDs":[]}"#,
        r#"{"unknown":[{"A":1,"\u0061":2}]}"#,
    ] {
        assert_eq!(
            document::runtime(data.as_bytes()).unwrap_err().to_string(),
            "duplicate runtime key"
        );
    }
    for data in [
        r#"{"clock":{"unknown":0}}"#,
        r#"{"extra":1}"#,
        r#"{"layout":{"other":true}}"#,
        r#"{"imageIds":[[1,]}"#,
        r#"{"clock":[]"#,
        r#"{1:2}"#,
        r#"]"#,
        r#"{"imageIds":[1e999]}"#,
    ] {
        assert!(document::runtime(data.as_bytes()).is_err());
    }
    assert_eq!(
        strict_runtime_document(b"{} {}").unwrap_err().to_string(),
        "trailing runtime JSON"
    );
    assert_eq!(
        strict_runtime_document(b"\"\xff\"")
            .unwrap_err()
            .to_string(),
        "invalid runtime UTF-8"
    );
    assert!(strict_runtime_document(br#"{"values":[[1,2],[3]]}"#).is_ok());
    for n in [8, 9] {
        let data = format!("{}1{}", "[".repeat(n), "]".repeat(n));
        let result = strict_runtime_document(data.as_bytes());
        if n == 8 {
            assert!(result.is_ok());
        } else {
            assert_eq!(result.unwrap_err().to_string(), "runtime JSON depth");
        }
    }
}

#[test]
fn go_member_folding_and_manifest_checks() -> Result<()> {
    let cfg = document::runtime(
        br#"{"CLOCK":{"DOMAIN":"\udfff"},"imageIDs":[null],"LifetimeUntilMS":null}"#,
    )?;
    assert_eq!(cfg.clock.domain, "\u{fffd}");
    assert_eq!(cfg.image_ids, [""]);
    assert_eq!(cfg.lifetime_until_ms, 0);
    assert_eq!(
        strict_manifest(br#"{"OS":"linux","files":[{"path":"disk","size":7}]}"#)?.files[0].size,
        7
    );
    assert!(strict_manifest(br#"{"files":[{"path":"disk","Path":"other"}]}"#).is_err());
    assert!(strict_manifest(br#"{"files":[{"unknown":false}]}"#).is_err());
    assert_eq!(validate_platform().is_ok(), platform_supported());
    Ok(())
}

#[test]
fn integer_tokens_are_not_floating_point() {
    let raw = br#"{"lifetimeUntilMs":-0,"clock":{"validUntilMs":9007199254740993}}"#;
    let cfg = document::runtime(raw).unwrap();
    assert_eq!(cfg.lifetime_until_ms, 0);
    assert_eq!(cfg.clock.valid_until_ms, 9_007_199_254_740_993);
    for token in ["1.0", "1e3", "9223372036854775808", "\"1\""] {
        let raw = format!(r#"{{"lifetimeUntilMs":{token}}}"#);
        assert!(document::runtime(raw.as_bytes()).is_err());
    }
}

#[test]
fn manifest_sizes_use_go_integer_syntax() -> Result<()> {
    for (literal, expected) in [("-0", 0), ("null", 0), ("9223372036854775807", i64::MAX)] {
        let raw = format!(r#"{{"files":[{{"size":{literal}}}]}}"#);
        assert_eq!(strict_manifest(raw.as_bytes())?.files[0].size, expected);
    }
    for literal in ["-0.0", "0e0", "9223372036854775808", r#""0""#] {
        let raw = format!(r#"{{"files":[{{"size":{literal}}}]}}"#);
        assert!(strict_manifest(raw.as_bytes()).is_err());
    }
    Ok(())
}
