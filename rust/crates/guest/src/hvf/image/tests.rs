use super::*;
use std::{
    io::{Read, Seek, Write},
    os::unix::fs::{PermissionsExt, symlink},
};

fn word(b: &mut [u8], i: usize, n: u32) {
    b[i..i + 4].copy_from_slice(&n.to_be_bytes());
}
fn base() -> [u8; 512] {
    let mut b = [0; 512];
    b[..4].copy_from_slice(b"QFI\xfb");
    for (offset, n) in [(4, 3), (20, 9), (28, 4096), (96, 4), (100, 104)] {
        word(&mut b, offset, n);
    }
    b
}
fn valid(b: &[u8], size: u64) -> bool {
    header(size, |offset, buf| {
        let start = offset as usize;
        if let Some(data) = b.get(start..start + buf.len()) {
            buf.copy_from_slice(data);
            true
        } else {
            false
        }
    })
    .is_ok()
}

#[test]
fn strict_header_fields_and_dimensions() {
    assert!(valid(&base(), 512));
    assert!(!valid(&base(), 511));
    for off in [0, 4, 8, 16, 32, 60, 64, 72, 80, 88, 96, 100] {
        let mut b = base();
        b[off + 3] ^= 1;
        assert!(!valid(&b, 512));
    }
    for bits in [0, 8, 22, 32] {
        let mut b = base();
        word(&mut b, 20, bits);
        assert!(!valid(&b, 512));
    }
    for size in [0, MAX_SIZE, MAX_SIZE + 1] {
        let mut b = base();
        b[24..32].copy_from_slice(&size.to_be_bytes());
        assert_eq!(valid(&b, 512), size == MAX_SIZE);
    }
    let mut b = base();
    word(&mut b, 100, 112);
    assert!(valid(&b, 512));
    for off in 104..112 {
        let mut bad = b;
        bad[off] = 1;
        assert!(!valid(&bad, 512));
    }
    word(&mut b, 100, 120);
    assert!(!valid(&b, 512));
}

#[test]
fn display_table_alone_with_complete_terminator() {
    for start in [104, 112] {
        let mut b = base();
        word(&mut b, 100, start as u32);
        for kind in [
            0xe2792aca, 0x44415441, 0x0537be77, 0x23852875, 0x12345678, TABLE,
        ] {
            word(&mut b, start, kind);
            assert!(!valid(&b, 512));
        }
        for length in [1, 4096, 432, u32::MAX, 48] {
            word(&mut b, start + 4, length);
            assert_eq!(valid(&b, 512), length == 48);
        }
        let end = start + 56;
        for n in 0..end + 8 {
            assert!(!valid(&b[..n], 512));
        }
        assert!(valid(&b[..end + 8], 512));
        word(&mut b, end + 4, 48);
        for kind in [0, 0x44415441, TABLE] {
            word(&mut b, end, kind);
            assert!(!valid(&b, 512));
        }
    }
}

fn mode(path: &Path, mode: u32) {
    fs::set_permissions(path, fs::Permissions::from_mode(mode)).unwrap();
}

#[test]
fn read_only_independent_private_copy() {
    let tmp = tempfile::tempdir().unwrap();
    let dir = tmp.path().canonicalize().unwrap();
    mode(&dir, 0o700);
    let (source, path, alias) = (
        dir.join("original"),
        dir.join("candidate"),
        dir.join("alias"),
    );
    let bytes = base();
    let digest = format!("{:x}", Sha256::digest(bytes));
    for file in [&source, &path] {
        fs::write(file, bytes).unwrap();
        mode(file, 0o600);
    }
    let mut original = File::open(&source).unwrap();
    let check = |p: &Path| open_independent_image(p, &digest, &original);
    let mut f = check(&path).unwrap();
    assert_eq!(f.stream_position().unwrap(), 0);
    assert!(f.write_all(b"x").is_err());
    let mut copy = vec![];
    f.read_to_end(&mut copy).unwrap();
    assert_eq!(copy, bytes);
    assert!(check(&source).is_err());
    for pin in [
        "",
        "bad",
        &digest.to_uppercase(),
        &format!("{digest}00"),
        &"0".repeat(64),
    ] {
        assert!(open_independent_image(&path, pin, &original).is_err());
    }
    symlink(&path, &alias).unwrap();
    assert!(check(&alias).is_err());
    fs::remove_file(&alias).unwrap();
    assert!(check(&dir.join("./candidate")).is_err());
    fs::hard_link(&path, &alias).unwrap();
    assert!(check(&path).is_err());
    fs::remove_file(&alias).unwrap();
    mode(&path, 0o644);
    assert!(check(&path).is_err());
    mode(&path, 0o600);
    mode(&dir, 0o755);
    assert!(check(&path).is_err());
    assert_eq!(original.stream_position().unwrap(), 0);
    assert_eq!(fs::read(source).unwrap(), bytes);
}

#[test]
fn reject_non_regular_and_short_files_without_blocking() {
    let tmp = tempfile::tempdir().unwrap();
    let dir = tmp.path().canonicalize().unwrap();
    mode(&dir, 0o700);
    let fifo = dir.join("fifo");
    rustix::fs::mkfifoat(rustix::fs::CWD, &fifo, Mode::RUSR | Mode::WUSR).unwrap();
    let short = dir.join("short");
    fs::write(&short, &base()[..511]).unwrap();
    mode(&short, 0o600);
    let folder = dir.join("folder");
    fs::create_dir(&folder).unwrap();
    let original = tempfile::tempfile().unwrap();
    for path in [fifo, short, folder] {
        assert!(matches!(
            open_independent_image(&path, &"0".repeat(64), &original),
            Err(Error::Plan)
        ));
    }
}
