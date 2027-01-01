#![allow(
    clippy::disallowed_types,
    clippy::disallowed_methods,
    reason = "native operator files require descriptor identity and Unix mode checks"
)]
use super::admission::canonical;
use anyhow::{Result, bail, ensure};
use rustix::fs::{Mode, OFlags, open};
use std::{
    fs::{self, File},
    io::Read,
    os::unix::fs::MetadataExt,
    path::Path,
};

pub(super) fn private_directory(path: &Path) -> Result<()> {
    ensure!(
        fs::symlink_metadata(path).is_ok_and(|m| m.is_dir() && m.mode() & 0o077 == 0),
        "private nonsymlink runtime directory required"
    );
    Ok(())
}

/// Read at most the selected configuration or manifest bound. Match the
/// opened descriptor to the regular file before reading any operator bytes.
pub fn bounded_regular(path: &Path, limit: usize, private: bool) -> Result<Vec<u8>> {
    ensure!(
        canonical(path.as_os_str().as_encoded_bytes()),
        "absolute canonical runtime path required"
    );
    let info = fs::symlink_metadata(path)?;
    ensure!(
        info.is_file() && info.len() <= limit as u64 && (!private || info.mode() & 0o077 == 0),
        "invalid runtime file"
    );
    let flags = OFlags::RDONLY | OFlags::NOFOLLOW | OFlags::NONBLOCK | OFlags::CLOEXEC;
    let file = File::from(open(path, flags, Mode::empty())?);
    ensure!(
        file.metadata()
            .is_ok_and(|actual| info.ino() == actual.ino() && info.dev() == actual.dev()),
        "runtime file changed"
    );
    let mut raw = Vec::new();
    if file
        .take((limit as u64).saturating_add(1))
        .read_to_end(&mut raw)
        .is_err()
        || raw.len() > limit
    {
        bail!("runtime file too large");
    }
    Ok(raw)
}
