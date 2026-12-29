//! Read-only Unix adapter for trusted local preparation storage.
#![allow(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "native private guest receipt inspection"
)]
use super::*;
use rustix::fs::{Mode, OFlags, open};
use std::{fs, io::Read, os::unix::fs::MetadataExt};

pub(super) fn check_directory(path: &Path) -> Result<()> {
    // Path equality itself ignores trailing slashes and redundant components.
    ensure!(
        fs::canonicalize(path)?.as_os_str() == path.as_os_str(),
        "guest directory aliases a symlink"
    );
    let meta = fs::symlink_metadata(path)?;
    ensure!(
        meta.is_dir() && meta.mode() & 0o777 == 0o700,
        "guest directory is not private"
    );
    Ok(())
}

pub(super) fn check_disk(path: &Path) -> Result<()> {
    let meta = fs::symlink_metadata(path)?;
    ensure!(
        meta.is_file() && meta.mode() & 0o777 == 0o600 && meta.len() >= 72,
        "invalid private guest disk"
    );
    Ok(())
}

pub(super) fn read_private(ctx: &Context, path: &Path, limit: u64) -> Result<Vec<u8>> {
    let before = fs::symlink_metadata(path)?;
    ensure!(
        before.is_file() && before.mode() & 0o777 == 0o400 && (1..=limit).contains(&before.len()),
        "invalid private guest file"
    );
    let flags = OFlags::RDONLY | OFlags::CLOEXEC | OFlags::NOFOLLOW | OFlags::NONBLOCK;
    let file: fs::File = open(path, flags, Mode::empty())?.into();
    super::super::prepare::with_file(file, |file| read_checked(ctx, file, &before, limit))
}

fn read_checked(
    ctx: &Context,
    file: &fs::File,
    before: &fs::Metadata,
    limit: u64,
) -> Result<Vec<u8>> {
    let after = file.metadata()?;
    ensure!(
        before.dev() == after.dev() && before.ino() == after.ino(),
        "guest file changed during inspection"
    );
    let mut reader = file.take(limit + 1);
    let mut data = Vec::with_capacity(before.len() as usize);
    let mut buf = [0; 8192];
    loop {
        ctx.check()?;
        let n = reader.read(&mut buf)?;
        if n == 0 {
            break;
        }
        data.extend_from_slice(&buf[..n]);
    }
    ensure!(
        data.len() as u64 == before.len(),
        "guest file size changed during inspection"
    );
    Ok(data)
}
