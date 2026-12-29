//! Unix platform adapter. Resolve each component beneath the new private
//! directory by descriptor. Archive-supplied permissions are never applied.
#![allow(
    clippy::disallowed_types,
    clippy::disallowed_methods,
    reason = "native guest asset storage only"
)]
use super::*;
use rustix::fs::{Mode, OFlags, fchmod, mkdirat, open, openat};
use std::{
    fs::{self, Permissions},
    os::unix::fs::PermissionsExt,
};

pub(super) fn private(parent: &Path) -> Result<TempDir> {
    let mut builder = tempfile::Builder::new();
    builder
        .prefix("guest-assets-")
        .permissions(Permissions::from_mode(0o700));
    Ok(if parent.as_os_str().is_empty() {
        builder.tempdir()?
    } else {
        builder.tempdir_in(parent)?
    })
}

pub(super) fn remove(dir: &mut TempDir) -> Result<()> {
    match fs::remove_dir_all(dir.path()) {
        Ok(()) => (),
        Err(e) if e.kind() == io::ErrorKind::NotFound => (),
        Err(e) => return Err(e.into()),
    }
    dir.disable_cleanup(true);
    Ok(())
}

pub(super) struct Root(std::os::fd::OwnedFd);

const DIRECTORY: OFlags = OFlags::DIRECTORY
    .union(OFlags::NOFOLLOW)
    .union(OFlags::CLOEXEC);

impl Root {
    pub(super) fn open(dir: &Path) -> Result<Self> {
        Ok(Self(open(dir, DIRECTORY | OFlags::RDONLY, Mode::empty())?))
    }

    pub(super) fn create(&self, path: &str) -> Result<fs::File> {
        let mut dir = self.0.try_clone()?;
        let mut components = path.split('/');
        let name = components.next_back().context("empty guest asset path")?;
        for part in components {
            match mkdirat(&dir, part, Mode::RWXU) {
                Ok(()) | Err(rustix::io::Errno::EXIST) => (),
                Err(e) => return Err(e.into()),
            }
            dir = openat(&dir, part, DIRECTORY | OFlags::RDONLY, Mode::empty())?;
        }
        let flags =
            OFlags::WRONLY | OFlags::CREATE | OFlags::EXCL | OFlags::NOFOLLOW | OFlags::CLOEXEC;
        Ok(openat(dir, name, flags, Mode::RUSR | Mode::WUSR)?.into())
    }
}

pub(super) fn seal(file: fs::File, executable: bool) -> Result<()> {
    file.sync_all()?;
    fchmod(
        &file,
        if executable {
            Mode::RUSR | Mode::XUSR
        } else {
            Mode::RUSR
        },
    )?;
    nix::unistd::close(file)?;
    Ok(())
}
