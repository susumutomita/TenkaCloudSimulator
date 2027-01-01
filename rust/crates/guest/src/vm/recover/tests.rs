#![allow(clippy::disallowed_methods, reason = "private local receipt fixtures")]
use super::*;
use crate::lease::Intent;
use std::{
    fs,
    os::unix::fs::{PermissionsExt, symlink},
};
use tempfile::TempDir;

fn write(dir: &Path, name: &str, data: &[u8], mode: u32) {
    let file = dir.join(name);
    if file.try_exists().unwrap() {
        fs::remove_file(&file).unwrap();
    }
    fs::write(&file, data).unwrap();
    fs::set_permissions(file, fs::Permissions::from_mode(mode)).unwrap();
}

pub(in crate::vm) fn fixture() -> (TempDir, Record) {
    let fence = "a".repeat(64);
    let seed = b"immutable seed";
    let record = Record {
        session_image_sha256: String::new(),
        version: 1,
        intent: Intent {
            fence: fence.clone(),
            operation: 1,
            action: Action::Acquire,
            lease: String::new(),
        },
        lease: format!("vm-{fence}"),
        uuid: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee".into(),
        base_sha256: "b".repeat(64),
        seed_sha256: format!("{:x}", Sha256::digest(seed)),
    };
    let dir = tempfile::Builder::new()
        .permissions(fs::Permissions::from_mode(0o700))
        .tempdir_in(Path::new("/tmp").canonicalize().unwrap())
        .unwrap();
    write(
        dir.path(),
        "prepared.json",
        &serde_json::to_vec(&record).unwrap(),
        0o400,
    );
    write(dir.path(), "seed.iso", seed, 0o400);
    write(dir.path(), "root.qcow2", &[0; 72], 0o600);
    (dir, record)
}

#[test]
fn accepts_only_authoritative_receipt_with_mutable_disk() {
    let (dir, record) = fixture();
    let inspect = |expected: &Record| inspect_prepared(&Context::default(), dir.path(), expected);
    let recovered = inspect(&record).unwrap();
    assert!(valid_receipt(&record));
    assert_eq!(recovered.record(), &record);
    assert_eq!(recovered.directory(), dir.path());
    assert_eq!(recovered.qmp_socket(), dir.path().join("qmp.sock"));
    assert_eq!(recovered.qga_socket(), dir.path().join("qga.sock"));
    write(dir.path(), "root.qcow2", &[1; 99], 0o600);
    inspect(&record).unwrap();
    let expected = format!(
        r#"{{"version":1,"intent":{{"Fence":"{}","Operation":1,"Action":"acquire","Lease":""}},"lease":"{}","uuid":"{}","baseSha256":"{}","seedSha256":"{}"}}"#,
        record.intent.fence, record.lease, record.uuid, record.base_sha256, record.seed_sha256
    );
    assert_eq!(
        fs::read(dir.path().join("prepared.json")).unwrap(),
        expected.as_bytes()
    );
    let cases: &[fn(&mut Record)] = &[
        |r| r.version = 2,
        |r| r.intent.operation = 0,
        |r| r.intent.action = Action::Release,
        |r| r.intent.lease = "other".into(),
        |r| r.intent.fence = "A".repeat(64),
        |r| r.lease.clear(),
        |r| r.uuid.replace_range(14..15, "5"),
        |r| r.uuid.replace_range(19..20, "7"),
        |r| r.seed_sha256.truncate(63),
        |r| r.base_sha256 = "Z".repeat(64),
        |r| r.session_image_sha256 = "c".repeat(64),
    ];
    for change in cases {
        let mut wrong = record.clone();
        change(&mut wrong);
        assert!(!valid_receipt(&wrong));
        write(
            dir.path(),
            "prepared.json",
            &serde_json::to_vec(&wrong).unwrap(),
            0o400,
        );
        assert!(inspect(&wrong).is_err());
    }
    let mut pinned = record.clone();
    pinned.session_image_sha256 = record.base_sha256.clone();
    write(
        dir.path(),
        "prepared.json",
        &serde_json::to_vec(&pinned).unwrap(),
        0o400,
    );
    assert!(inspect(&record).is_err());
    inspect(&pinned).unwrap();
    let ctx = Context::default();
    ctx.cancel();
    assert!(matches!(
        inspect_prepared(&ctx, dir.path(), &pinned)
            .unwrap_err()
            .downcast_ref(),
        Some(crate::qga::Error::Cancelled)
    ));
}

#[test]
fn rejects_damaged_files_without_repair() {
    let (dir, record) = fixture();
    let inspect = |path: &Path| inspect_prepared(&Context::default(), path, &record);
    let raw = serde_json::to_string(&record).unwrap();
    for bad in [
        "{".into(),
        format!("{raw}\n"),
        format!(r#"{{"version":1,{}"#, &raw[1..]),
        format!(r#"{{"unknown":1,{}"#, &raw[1..]),
        " ".repeat(4097),
    ] {
        write(dir.path(), "prepared.json", bad.as_bytes(), 0o400);
        assert!(inspect(dir.path()).is_err());
        assert_eq!(
            fs::read(dir.path().join("prepared.json")).unwrap(),
            bad.as_bytes()
        );
    }
    write(dir.path(), "prepared.json", raw.as_bytes(), 0o400);
    for (name, bad, mode) in [
        ("prepared.json", vec![], 0o400),
        ("seed.iso", vec![1], 0o400),
        ("seed.iso", vec![0; 65537], 0o400),
        ("root.qcow2", vec![0; 71], 0o600),
    ] {
        let file = dir.path().join(name);
        let data = fs::read(&file).unwrap();
        write(dir.path(), name, &data, 0o644);
        assert!(inspect(dir.path()).is_err());
        write(dir.path(), name, &bad, mode);
        assert!(inspect(dir.path()).is_err());
        fs::remove_file(&file).unwrap();
        assert!(inspect(dir.path()).is_err());
        let target = dir.path().join("target");
        write(dir.path(), "target", &data, mode);
        symlink(target, &file).unwrap();
        assert!(inspect(dir.path()).is_err());
        write(dir.path(), name, &data, mode);
        inspect(dir.path()).unwrap();
    }
    for suffix in ["/", "/.", "/../", ",", ":", "\r", "\n"] {
        assert!(inspect(Path::new(&format!("{}{suffix}", dir.path().display()))).is_err());
    }
    let other = tempfile::tempdir().unwrap();
    let link = other.path().join("link");
    symlink(dir.path(), &link).unwrap();
    assert!(inspect(&link).is_err());
    fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o755)).unwrap();
    assert!(inspect(dir.path()).is_err());
}
