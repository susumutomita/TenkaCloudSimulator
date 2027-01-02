//! Unix platform adapter. Resolve each component beneath the new private
//! directory by descriptor. Archive-supplied permissions are never applied.
#![allow(
    clippy::disallowed_types,
    clippy::disallowed_methods,
    reason = "native guest asset storage only"
)]
use super::*;
use rustix::fs::{FlockOperation, Mode, OFlags, fchmod, flock, mkdirat, open, openat, renameat};
use std::{
    fs::{self, Permissions},
    os::{fd::OwnedFd, unix::fs::PermissionsExt},
    sync::Mutex,
};

/// The file in a guest directory that its process keeps locked.
const OWNER: &str = "owner";
/// The directories of this process. The system ends these locks with the
/// process, also when it is killed and nothing could be cleaned.
static OWNED: Mutex<BTreeMap<PathBuf, OwnedFd>> = Mutex::new(BTreeMap::new());

/// Holds the directory until `remove`. Nobody sees the file without its lock.
pub(crate) fn own(path: &Path) -> Result<()> {
    let dir = open(path, DIRECTORY | OFlags::RDONLY, Mode::empty())?;
    let flags = OFlags::CREATE | OFlags::EXCL | OFlags::WRONLY | OFlags::CLOEXEC;
    let file = openat(&dir, "owner.new", flags, Mode::RUSR | Mode::WUSR)?;
    flock(&file, FlockOperation::NonBlockingLockExclusive)?;
    renameat(&dir, "owner.new", &dir, OWNER)?;
    OWNED.lock().unwrap().insert(path.into(), file);
    Ok(())
}

/// Removes the guest directories of processes that ended without cleaning.
/// One without an owner file was made by another program and stays.
pub(crate) fn sweep(parent: &Path) -> Result<()> {
    for entry in fs::read_dir(parent)? {
        let path = entry?.path();
        let guest = path
            .file_name()
            .is_some_and(|name| name.as_encoded_bytes().starts_with(b"guest-"));
        let flags = OFlags::RDONLY | OFlags::NOFOLLOW | OFlags::NONBLOCK | OFlags::CLOEXEC;
        if guest
            && let Ok(dir) = open(&path, DIRECTORY | OFlags::RDONLY, Mode::empty())
            && let Ok(owner) = openat(&dir, OWNER, flags, Mode::empty())
            && flock(&owner, FlockOperation::NonBlockingLockExclusive).is_ok()
        {
            remove(&path)
                .with_context(|| format!("removing {} of an ended run", path.display()))?;
        }
    }
    Ok(())
}

pub(super) fn private(parent: &Path) -> Result<TempDir> {
    let mut builder = tempfile::Builder::new();
    builder
        .prefix("guest-assets-")
        .permissions(Permissions::from_mode(0o700));
    let dir = if parent.as_os_str().is_empty() {
        builder.tempdir()?
    } else {
        builder.tempdir_in(parent)?
    };
    own(dir.path())?;
    Ok(dir)
}

pub(crate) fn remove(path: &Path) -> Result<()> {
    match fs::remove_dir_all(path) {
        Ok(()) => (),
        Err(e) if e.kind() == io::ErrorKind::NotFound => (),
        Err(e) => return Err(e.into()),
    }
    OWNED.lock().unwrap().remove(path);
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
