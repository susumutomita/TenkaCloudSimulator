#![allow(
    clippy::disallowed_methods,
    reason = "verify private native extraction and cleanup under a test-owned root"
)]
use super::*;
use flate2::{Compression, write::GzEncoder};
use sha2::{Digest, Sha256};
use std::{cell::Cell, fs, io::Write, os::unix::fs::PermissionsExt};
use tar::{Builder, EntryType, Header};

const BIN: &str = "bin/emulator";
const IMAGE: &str = "images/base";

fn hash(data: &[u8]) -> String {
    format!("{:x}", Sha256::digest(data))
}
fn compressed(raw: &[u8]) -> Vec<u8> {
    let mut encoder = GzEncoder::new(Vec::new(), Compression::fast());
    encoder.write_all(raw).unwrap();
    encoder.finish().unwrap()
}

fn header(name: &str, size: usize) -> Header {
    let mut h = Header::new_ustar();
    h.set_path(name).unwrap();
    h.set_size(size as u64);
    h.set_mode(0o777);
    h.set_uid(0);
    h.set_gid(0);
    h.set_mtime(0);
    h.set_cksum();
    h
}

fn fixture() -> (Vec<u8>, Manifest) {
    let mut builder = Builder::new(Vec::new());
    let mut m = Manifest {
        os: manifest::OS.into(),
        arch: manifest::ARCH.into(),
        ..Default::default()
    };
    for (path, data, executable) in [(BIN, "runtime", true), (IMAGE, "disk", false)] {
        builder
            .append(&header(path, data.len()), data.as_bytes())
            .unwrap();
        m.files.push(File {
            path: path.into(),
            size: data.len() as i64,
            sha256: hash(data.as_bytes()),
            executable,
        });
    }
    let raw = builder.into_inner().unwrap();
    m.archive_sha256 = hash(&compressed(&raw));
    (raw, m)
}

fn empty(parent: &Path) {
    assert!(fs::read_dir(parent).unwrap().next().is_none());
}

#[test]
fn only_manifest_paths_become_visible_until_close() -> Result<()> {
    let (raw, m) = fixture();
    let gz = compressed(&raw);
    let data = serde_json::to_vec(&m)?;
    let assets = BTreeMap::from([
        ("manifest.json", data.as_slice()),
        ("assets.tar.gz", gz.as_slice()),
    ]);
    let parent = tempfile::tempdir()?;
    let mut bundle = extract_fs(&|| false, parent.path(), &assets)?;
    let other = extract(&|| false, parent.path(), &gz[..], &m)?;
    assert_ne!(bundle.path(BIN)?, other.path(BIN)?);
    for f in &m.files {
        let p = bundle.path(&f.path)?;
        assert_eq!(hash(&fs::read(&p)?), f.sha256);
        let mode = |p: &Path| fs::metadata(p).unwrap().permissions().mode() & 0o777;
        assert_eq!(mode(&p), if f.executable { 0o500 } else { 0o400 });
        assert_eq!(mode(p.parent().unwrap()), 0o700);
        assert_eq!(mode(p.parent().unwrap().parent().unwrap()), 0o700);
        assert_eq!(&bundle.info(&f.path)?, f);
    }
    let mut copy = bundle.info(BIN)?;
    copy.sha256.clear();
    assert_ne!(bundle.info(BIN)?, copy);
    assert!(bundle.path("../outside").is_err() && bundle.info("absent").is_err());
    bundle.require_explicit_close();
    bundle.close()?;
    bundle.close()?;
    assert!(bundle.path(BIN).is_err() && bundle.info(BIN).is_err());
    assert_eq!(fs::read(other.path(IMAGE)?)?, b"disk");
    drop(other);
    empty(parent.path());

    // An abandoned runtime handle cannot certify that the guest has exited.
    let mut retained = extract(&|| false, parent.path(), &gz[..], &m)?;
    retained.require_explicit_close();
    let image = retained.path(IMAGE)?;
    drop(retained);
    assert_eq!(fs::read(image)?, b"disk");
    parent.close()?;
    Ok(())
}

#[test]
fn only_what_a_killed_process_left_is_swept() -> Result<()> {
    let parent = tempfile::tempdir()?;
    let dir = |name: &str| parent.path().join(name);
    for name in ["guest-dead", "guest-used", "guest-foreign", "other"] {
        fs::create_dir(dir(name))?;
    }
    storage::own(&dir("guest-used"))?;
    // A lock ends with its process. The file stays.
    for name in ["guest-dead", "other"] {
        fs::write(dir(name).join("owner"), "")?;
    }
    storage::sweep(parent.path())?;
    let kept = |name: &str| dir(name).exists();
    assert!(kept("guest-used") && kept("guest-foreign") && kept("other"));
    assert!(!kept("guest-dead"));
    storage::remove(&dir("guest-used"))?;
    assert!(!kept("guest-used"));
    Ok(())
}

#[test]
fn reject_invalid_manifests_and_enforce_exact_limits() {
    let (_, m) = fixture();
    let bad = |modify: fn(&mut Manifest)| {
        let mut copy = m.clone();
        modify(&mut copy);
        assert!(copy.validate().is_err());
    };
    bad(|m| m.os = "other".into());
    bad(|m| m.arch = "other".into());
    bad(|m| m.archive_sha256.truncate(63));
    bad(|m| m.files[0].sha256 = "A".repeat(64));
    bad(|m| m.files[0].size = -1);
    bad(|m| m.files[0].size = MAX_BYTES + 1);
    bad(|m| m.files[0].size = MAX_BYTES);
    bad(|m| m.files.push(m.files[0].clone()));
    bad(|m| m.files.clear());
    bad(|m| m.files[0].path = "images".into());
    for name in [
        "", ".", "..", "../x", "x/.", "x/../y", "x//y", "x/", "/x", "x:y", "x\0y", "x\\y",
    ] {
        let mut copy = m.clone();
        copy.files[0].path = name.into();
        assert!(copy.validate().is_err());
    }
    let mut full = m;
    full.files = (0..MAX_FILES)
        .map(|n| File {
            path: n.to_string(),
            size: MAX_BYTES / MAX_FILES as i64,
            sha256: hash(&[]),
            executable: false,
        })
        .collect();
    assert!(full.validate().is_ok());
    full.files.push(File {
        path: "extra".into(),
        size: 0,
        ..full.files[0].clone()
    });
    assert!(full.validate().is_err());
}

#[test]
fn only_expected_regular_entries_even_with_matching_archive_pin() {
    let (raw, mut m) = fixture();
    let parent = tempfile::tempdir().unwrap();
    let mut reject = |bytes: &[u8]| {
        m.archive_sha256 = hash(bytes);
        assert!(extract(&|| false, parent.path(), bytes, &m).is_err());
        empty(parent.path());
    };
    let mut second = header(IMAGE, 4);
    for kind in [
        EntryType::Symlink,
        EntryType::Link,
        EntryType::Directory,
        EntryType::Char,
        EntryType::Block,
        EntryType::Fifo,
        EntryType::GNUSparse,
        EntryType::XHeader,
        EntryType::XGlobalHeader,
        EntryType::Continuous,
        EntryType::Regular,
    ] {
        second.set_entry_type(kind);
        if matches!(
            kind,
            EntryType::Regular | EntryType::Link | EntryType::Symlink
        ) {
            second.set_link_name("elsewhere").unwrap();
        }
        second.set_cksum();
        let mut invalid = raw.clone();
        invalid[1024..1536].copy_from_slice(second.as_bytes());
        reject(&compressed(&invalid));
    }
    for name in [BIN, "unknown"] {
        let mut invalid = raw.clone();
        invalid[1024..1536].copy_from_slice(header(name, 4).as_bytes());
        reject(&compressed(&invalid));
    }
    // Even correctly checksummed headers cannot carry overflowing sizes or
    // invalid numeric metadata. Keep the four-byte body and its pin intact.
    for (offset, byte) in [(124, 0x81), (100, b'x')] {
        let mut invalid = raw.clone();
        let mut h = header(IMAGE, 4);
        if offset == 124 {
            h.as_old_mut().size.fill(0);
            h.as_old_mut().size[11] = 4;
        }
        h.as_mut_bytes()[offset] = byte;
        h.set_cksum();
        invalid[1024..1536].copy_from_slice(h.as_bytes());
        reject(&compressed(&invalid));
    }
    let mut damaged = raw.clone();
    damaged[1024] ^= 1;
    reject(&compressed(&damaged));
    reject(&compressed(&raw[..1024]));
    reject(&compressed(&raw[..1538]));
    reject(&compressed(&[&raw[..], b"extra"].concat()));
    let gz = compressed(&raw);
    reject(&gz[..gz.len() - 3]);
    reject(&[&gz[..], b"junk"].concat());
    reject(&[&gz[..], &gz[..]].concat());
    let mut damaged = gz;
    let crc = damaged.len() - 8;
    damaged[crc] ^= 1;
    reject(&damaged);
}

#[test]
fn checks_both_digests_and_cancels_during_extraction() {
    let (raw, m) = fixture();
    let gz = compressed(&raw);
    let parent = tempfile::tempdir().unwrap();
    for modify in [
        (|m: &mut Manifest| m.archive_sha256 = hash(b"other")) as fn(&mut Manifest),
        |m| m.files[1].sha256 = hash(b"other"),
        |m| m.files[1].size += 1,
        |m| m.files.truncate(1),
        |m| {
            m.files.push(File {
                path: "missing".into(),
                ..m.files[0].clone()
            })
        },
    ] {
        let mut copy = m.clone();
        modify(&mut copy);
        assert!(extract(&|| false, parent.path(), &gz[..], &copy).is_err());
        empty(parent.path());
    }
    for limit in [0, 4] {
        let checks = Cell::new(0);
        let stop = || {
            checks.set(checks.get() + 1);
            checks.get() > limit
        };
        let error = extract(&stop, parent.path(), &gz[..], &m).unwrap_err();
        assert_eq!(error.to_string(), "context canceled");
        empty(parent.path());
    }
    assert!(extract(&|| false, &parent.path().join("missing"), &gz[..], &m).is_err());
}

#[test]
fn embedded_manifest_must_be_single_bounded_and_known() {
    let (raw, m) = fixture();
    let gz = compressed(&raw);
    let parent = tempfile::tempdir().unwrap();
    let json = serde_json::to_vec(&m).unwrap();
    let mut unknown = serde_json::to_value(&m).unwrap();
    unknown["files"][1]["future"] = true.into();
    for data in [
        b"{".to_vec(),
        b"null".to_vec(),
        serde_json::to_vec(&unknown).unwrap(),
        [&json[..], b" {}"].concat(),
        [&json[..], b"!"].concat(),
        vec![b' '; MAX_MANIFEST_BYTES + 1],
    ] {
        let assets = BTreeMap::from([
            ("manifest.json", data.as_slice()),
            ("assets.tar.gz", gz.as_slice()),
        ]);
        assert!(extract_fs(&|| false, parent.path(), &assets).is_err());
    }
    for (name, data) in [
        ("manifest.json", json.as_slice()),
        ("assets.tar.gz", gz.as_slice()),
    ] {
        assert!(extract_fs(&|| false, parent.path(), &BTreeMap::from([(name, data)])).is_err());
    }
    empty(parent.path());
}

struct Faults {
    target: &'static str,
    fault: &'static str,
    manifest: Vec<u8>,
    archive: Vec<u8>,
}
struct Reader<'a>(&'a [u8], &'a str);
impl Read for Reader<'_> {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        if self.1 == "read" {
            return Err(io::Error::other("asset read"));
        }
        self.0.read(buf)
    }
}
impl Asset for Reader<'_> {
    fn stat(&self) -> Result<(bool, i64)> {
        Ok(match self.1 {
            "stat" => anyhow::bail!("asset stat"),
            "negative" => (true, -1),
            "oversized" => (true, MAX_ARCHIVE_BYTES + 1),
            "nonregular" => (false, 0),
            _ => (true, self.0.len() as i64),
        })
    }
    fn close(self) -> Result<()> {
        ensure!(self.1 != "close", "asset close");
        Ok(())
    }
}
impl Assets for Faults {
    type Reader<'a> = Reader<'a>;
    fn open(&self, name: &str) -> Result<Reader<'_>> {
        let data = if name == "manifest.json" {
            &self.manifest
        } else {
            &self.archive
        };
        Ok(Reader(
            data,
            if name == self.target { self.fault } else { "" },
        ))
    }
}

#[test]
fn embedded_io_errors_and_nonregular_assets_leave_no_output() {
    let (raw, m) = fixture();
    let parent = tempfile::tempdir().unwrap();
    for target in ["manifest.json", "assets.tar.gz"] {
        for fault in [
            "stat",
            "read",
            "close",
            "oversized",
            "negative",
            "nonregular",
        ] {
            let assets = Faults {
                target,
                fault,
                manifest: serde_json::to_vec(&m).unwrap(),
                archive: compressed(&raw),
            };
            let error = extract_fs(&|| false, parent.path(), &assets).unwrap_err();
            if matches!(fault, "stat" | "read" | "close") {
                assert!(error.to_string().contains(fault));
            }
            empty(parent.path());
        }
    }
}

#[test]
fn manifest_requires_objects_and_applies_members_in_order() {
    for bad in [
        r#"["linux","amd64","",[]]"#,
        r#"{"files":[["bin",1,"",true]]}"#,
        r#"{"files":[{"other":false}]}"#,
    ] {
        assert!(serde_json::from_str::<Manifest>(bad).is_err());
    }
    let m:Manifest=serde_json::from_str(r#"{"OS":"x","os":"linux","Os":null,"files":[{"PATH":"x","size":1}],"Files":[{"SIZE":3,"path":null,"executable":true}]}"#).unwrap();
    assert_eq!(m.os, "linux");
    assert_eq!(
        m.files,
        vec![File {
            path: "x".into(),
            size: 3,
            executable: true,
            ..Default::default()
        }]
    );
}

#[test]
fn repeated_files_reuses_the_slice_until_empty() {
    let m: Manifest =
        serde_json::from_str(r#"{"files":[{},{"path":"B"}],"files":[{}],"files":[{},null]}"#)
            .unwrap();
    assert_eq!(m.files[1].path, "B");
    let m: Manifest =
        serde_json::from_str(r#"{"files":[{"path":"A"}],"files":[],"files":[null]}"#).unwrap();
    assert_eq!(m.files[0], File::default());
}
