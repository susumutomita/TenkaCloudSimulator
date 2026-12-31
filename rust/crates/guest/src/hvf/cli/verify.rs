//! The CLI fixes both the byte count and publisher checksum. An independent
//! copy is admitted only after its original matched both. Operator-owned
//! storage with no concurrent mutation is a precondition.
#![allow(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "native developer tool validates a local image and a temporary copy"
)]
use rustix::fs::{Mode, OFlags, open};
use sha2::{Digest, Sha256, Sha512};
use std::{
    fs::{self, File},
    io::{self, Read, Write},
    os::unix::fs::PermissionsExt,
    path::{Component, Path, PathBuf},
};
use tenka_sim_guest::hvf::open_independent_image;

const SIZE: u64 = 338_231_296;
const SHA512: &str = "4a166ab9a73f27857896b799dff913199ea982e2379889340e60734ba43bea83840c1317f6257a9a8ca466b2293862181a597edc5cdb5d19d4cb704a85b4130a";

pub(super) struct Receipt(String);
impl Receipt {
    // The sole variable field is generated lowercase hexadecimal.
    pub(super) fn json(&self) -> String {
        format!(
            "{{\"result\":\"pinned-arm-image-preflight-pass\",\"copySha256\":\"{}\",\"copyRemoved\":true,\"battleReady\":false}}\n",
            self.0
        )
    }
}

pub(super) fn official(original: &Path, scratch: &Path) -> io::Result<Receipt> {
    verify(original, scratch, SIZE, SHA512)
}

// Go's EvalSymlinks also permits clean relative spellings, including leading
// parent references. Reject aliases and redundant components lexically.
fn canonical(path: &Path) -> bool {
    if path == Path::new(".") {
        return path.as_os_str() == ".";
    }
    let mut dest = PathBuf::new();
    let mut normal = false;
    for component in path.components() {
        match component {
            Component::ParentDir if normal || path.is_absolute() => return false,
            Component::CurDir => return false,
            Component::Normal(_) => normal = true,
            _ => {}
        }
        dest.push(component);
        if !fs::symlink_metadata(&dest).is_ok_and(|m| !m.is_symlink()) {
            return false;
        }
    }
    dest.as_os_str() == path.as_os_str()
}

// Keep the primary failure and every descriptor or directory cleanup failure.
fn finish<T>(value: io::Result<T>, cleanup: io::Result<()>) -> io::Result<T> {
    match (value, cleanup) {
        (value, Ok(())) => value,
        (Ok(_), Err(e)) => Err(e),
        (Err(a), Err(b)) => Err(io::Error::other(format!("{a}\n{b}"))),
    }
}

fn close(file: File) -> io::Result<()> {
    nix::unistd::close(file).map_err(io::Error::from)
}

pub(super) fn verify(path: &Path, scratch: &Path, size: u64, pin: &str) -> io::Result<Receipt> {
    if path.as_os_str().is_empty() || scratch.as_os_str().is_empty() {
        return Err(io::Error::other("original and scratch are required"));
    }
    if !canonical(path) {
        return Err(io::Error::other(
            "original must be canonical and not symlinked",
        ));
    }
    let flags = OFlags::RDONLY | OFlags::NONBLOCK | OFlags::NOFOLLOW | OFlags::CLOEXEC;
    let original = File::from(open(path, flags, Mode::empty())?);
    let result = verify_open(&original, scratch, size, pin);
    finish(result, close(original))
}

fn verify_open(original: &File, scratch: &Path, size: u64, pin: &str) -> io::Result<Receipt> {
    let meta = original.metadata()?;
    if !meta.is_file() || meta.len() != size {
        return Err(io::Error::other("unexpected original type/size"));
    }
    let tmp = tempfile::Builder::new()
        .prefix("hvf-asset-check-")
        .permissions(fs::Permissions::from_mode(0o700))
        .tempdir_in(scratch)?;
    // tempfile stores an absolute path even when the operator supplied a
    // relative scratch parent. Preserve that spelling for image admission.
    let dir = scratch.join(tmp.path().file_name().expect("temporary directory name"));
    let result = copy_and_check(original, &dir, size, pin);
    let hash = finish(result, tmp.close())?;
    if !matches!(fs::symlink_metadata(&dir),Err(e) if e.kind()==io::ErrorKind::NotFound) {
        return Err(io::Error::other("test copy cleanup not confirmed"));
    }
    Ok(Receipt(hash))
}

// EvalSymlinks preserves relative paths unless expansion encounters an
// absolute target. A relative path must still go through copy/pin validation
// before open_independent_image rejects it. Never promote it via current_dir.
fn resolve_directory(dir: &Path) -> io::Result<PathBuf> {
    if dir.is_absolute() {
        return fs::canonicalize(dir);
    }
    let mut pending: Vec<_> = dir.iter().rev().map(|s| s.to_owned()).collect();
    let mut prefix = PathBuf::new();
    let mut links = 0;
    while let Some(component) = pending.pop() {
        prefix.push(component);
        if !fs::symlink_metadata(&prefix)?.is_symlink() {
            continue;
        }
        links += 1;
        if links > 255 {
            return Err(io::Error::other("EvalSymlinks: too many links"));
        }
        let target = fs::read_link(&prefix)?;
        if target.is_absolute() {
            return fs::canonicalize(dir);
        }
        prefix.pop();
        pending.extend(target.iter().rev().map(|s| s.to_owned()));
    }
    Ok(prefix)
}

fn copy_and_check(original: &File, dir: &Path, size: u64, pin: &str) -> io::Result<String> {
    let dir = resolve_directory(dir)?;
    fs::set_permissions(&dir, fs::Permissions::from_mode(0o700))?;
    let path = dir.join("candidate.qcow2");
    let flags = OFlags::WRONLY | OFlags::CREATE | OFlags::EXCL | OFlags::CLOEXEC;
    let mut copy = File::from(open(&path, flags, Mode::RUSR | Mode::WUSR)?);
    let result = copy_hashes(original, &mut copy, size);
    let (n, sha256, sha512) = finish(result, close(copy))?;
    if n != size || sha512 != pin {
        return Err(io::Error::other("official original pin mismatch"));
    }
    let verified = open_independent_image(&path, &sha256, original).map_err(io::Error::other)?;
    close(verified)?;
    Ok(sha256)
}

fn copy_hashes(original: &File, copy: &mut File, size: u64) -> io::Result<(u64, String, String)> {
    let mut bounded = original.take(size + 1);
    let mut buf = vec![0; 64 << 10];
    let (mut sha256, mut sha512) = (Sha256::new(), Sha512::new());
    let mut n = 0;
    loop {
        let count = bounded.read(&mut buf)?;
        if count == 0 {
            break;
        }
        copy.write_all(&buf[..count])?;
        sha256.update(&buf[..count]);
        sha512.update(&buf[..count]);
        n += count as u64;
    }
    Ok((
        n,
        format!("{:x}", sha256.finalize()),
        format!("{:x}", sha512.finalize()),
    ))
}
