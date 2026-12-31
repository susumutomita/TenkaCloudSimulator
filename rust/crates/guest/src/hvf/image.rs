//! Native, read-only admission of a trusted operator's candidate copy.
#![allow(
    clippy::disallowed_types,
    clippy::disallowed_methods,
    reason = "native Linux and macOS validation of an operator-owned file descriptor"
)]
use super::{Error, Result};
use rustix::fs::{Mode, OFlags, open};
use sha2::{Digest, Sha256};
use std::{
    fs::{self, File, Metadata},
    os::unix::fs::{FileExt, MetadataExt},
    path::Path,
};

const MAX_SIZE: u64 = 4 << 30;
const TABLE: u32 = 0x6803f857;

fn same(a: &Metadata, b: &Metadata) -> bool {
    a.dev() == b.dev() && a.ino() == b.ino()
}

/// Retain a verified read-only descriptor. The owner supplies a separately
/// pinned original and must still prevent concurrent same-user mutation.
/// This checks a limited QCOW2 subset, not the correctness of its allocations.
pub fn open_independent_image(path: &Path, digest: &str, original: &File) -> Result<File> {
    let uid = rustix::process::getuid().as_raw();
    if digest.len() != 64
        || !digest.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f'))
        || !path.is_absolute()
        || !fs::canonicalize(path).is_ok_and(|p| p.as_os_str() == path.as_os_str())
    {
        return Err(Error::Plan);
    }
    let parent = fs::metadata(path.parent().ok_or(Error::Plan)?).map_err(|_| Error::Plan)?;
    if !parent.is_dir() || parent.mode() & 0o777 != 0o700 || parent.uid() != uid {
        return Err(Error::Plan);
    }
    let flags = OFlags::RDONLY | OFlags::NOFOLLOW | OFlags::NONBLOCK | OFlags::CLOEXEC;
    let f = File::from(open(path, flags, Mode::empty()).map_err(std::io::Error::from)?);
    match verify_copy(&f, original, path, digest, uid) {
        Ok(()) => Ok(f),
        Err(error) => match nix::unistd::close(f) {
            Ok(()) => Err(error),
            Err(close) => Err(Error::Io(std::io::Error::other(format!(
                "{error}\n{}",
                std::io::Error::from(close)
            )))),
        },
    }
}

fn verify_copy(f: &File, original: &File, path: &Path, digest: &str, uid: u32) -> Result<()> {
    let before = f.metadata()?;
    let old = original.metadata()?;
    if !before.is_file()
        || before.mode() & 0o777 != 0o600
        || before.uid() != uid
        || before.nlink() != 1
        || same(&before, &old)
        || !(512..=MAX_SIZE).contains(&before.len())
    {
        return Err(Error::Plan);
    }
    header(before.len(), |at, b| f.read_exact_at(b, at).is_ok())?;
    // Positional reads leave both the original and candidate offsets intact.
    let mut hash = Sha256::new();
    let mut buffer = vec![0; 64 << 10];
    let mut offset = 0;
    while offset < before.len() {
        let n = f.read_at(&mut buffer, offset)?;
        if n == 0 || n as u64 > before.len() - offset {
            return Err(Error::Plan);
        }
        hash.update(&buffer[..n]);
        offset += n as u64;
    }
    if format!("{:x}", hash.finalize()) != digest {
        return Err(Error::Plan);
    }
    let after = f.metadata()?;
    let current = fs::symlink_metadata(path)?;
    if after.nlink() != 1
        || after.uid() != before.uid()
        || after.mode() != before.mode()
        || after.len() != before.len()
        || after.mtime() != before.mtime()
        || after.mtime_nsec() != before.mtime_nsec()
        || !same(&before, &after)
        || !same(&before, &current)
        || current.is_symlink()
    {
        return Err(Error::Plan);
    }
    Ok(())
}

fn header(size: u64, read: impl Fn(u64, &mut [u8]) -> bool) -> Result<()> {
    let mut h = [0; 104];
    if !read(0, &mut h) {
        return Err(Error::Plan);
    }
    let word = |i: usize| u32::from_be_bytes(h[i..i + 4].try_into().unwrap());
    let virtual_size = u64::from_be_bytes(h[24..32].try_into().unwrap());
    if &h[..4] != b"QFI\xfb"
        || word(4) != 3
        || h[8..20] != [0; 12]
        || word(32) != 0
        || h[60..96] != [0; 36]
        || word(96) != 4
        || !matches!(word(100), 104 | 112)
        || !(9..=21).contains(&word(20))
        || !(1..=MAX_SIZE).contains(&virtual_size)
    {
        return Err(Error::Plan);
    }
    let mut offset = u64::from(word(100));
    let mut ext = [0; 8];
    if offset == 112 && (!read(104, &mut ext) || ext != [0; 8]) {
        return Err(Error::Plan);
    }
    let cluster = 1u64 << word(20);
    if size < cluster {
        return Err(Error::Plan);
    }
    // Only one display-only feature-name table followed by a zero terminator.
    let mut seen = false;
    while offset + 8 <= cluster && read(offset, &mut ext) {
        if ext == [0; 8] {
            return Ok(());
        }
        let length = u32::from_be_bytes(ext[4..].try_into().unwrap());
        if seen || ext[..4] != TABLE.to_be_bytes() || length == 0 || !length.is_multiple_of(48) {
            return Err(Error::Plan);
        }
        seen = true;
        offset += 8 + u64::from(length);
    }
    Err(Error::Plan)
}

#[cfg(test)]
mod tests;
