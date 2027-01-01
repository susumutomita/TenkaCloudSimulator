//! Private directories, held open. Each operation names one entry of such a
//! directory and follows no link, so that nothing outside of it is reached.
use rustix::{
    fd::{AsFd, BorrowedFd, OwnedFd},
    fs::{self, AtFlags, CWD, FileType, Mode, OFlags, Stat},
    io::{Errno, retry_on_intr},
};
use std::path::Path;

/// What stands under one name at one moment.
pub(crate) struct Entry(Stat);

impl Entry {
    pub(crate) fn is_same(&self, other: &Self) -> bool {
        self.0.st_dev == other.0.st_dev && self.0.st_ino == other.0.st_ino
    }
    pub(crate) fn kind(&self) -> FileType {
        FileType::from_raw_mode(self.0.st_mode)
    }
    fn permissions(&self) -> Mode {
        Mode::from_raw_mode(self.0.st_mode) & (Mode::RWXU | Mode::RWXG | Mode::RWXO)
    }
    /// Nobody but the owner has any permission.
    pub(crate) fn is_private(&self) -> bool {
        !self.permissions().intersects(Mode::RWXG | Mode::RWXO)
    }
    /// A file of its owner with the usual permissions, and with at most `limit` bytes.
    pub(crate) fn is_private_file(&self, limit: u64) -> bool {
        self.kind().is_file()
            && self.permissions() == Mode::RUSR | Mode::WUSR
            && self.size() <= limit
    }
    pub(crate) fn size(&self) -> u64 {
        u64::try_from(self.0.st_size).unwrap_or(u64::MAX)
    }
}

pub(crate) struct PrivateDirectory(OwnedFd);

fn open_directory(parent: BorrowedFd, name: impl rustix::path::Arg) -> Result<OwnedFd, Errno> {
    let flags = OFlags::RDONLY | OFlags::DIRECTORY | OFlags::NOFOLLOW | OFlags::CLOEXEC;
    fs::openat(parent, name, flags, Mode::empty())
}

/// An absolute path without detours, as an operator has to write it.
pub(crate) fn is_exact(path: &str) -> bool {
    let plain = |part: &str| !matches!(part, "" | "." | "..");
    path == "/"
        || path
            .strip_prefix('/')
            .is_some_and(|rest| rest.split('/').all(plain))
}

/// The directory and the last name of an exact path.
pub(crate) fn split(path: &str) -> (&str, &str) {
    match path.rsplit_once('/') {
        Some(("", name)) => ("/", name),
        Some(pair) => pair,
        None => ("", path),
    }
}

impl PrivateDirectory {
    /// An existing directory with the mode 0700. No part of its path is a link.
    pub(crate) fn exact(path: &str) -> Option<Self> {
        let link = |part: &Path| fs::lstat(part).map(|stat| Entry(stat).kind().is_symlink());
        if !is_exact(path) || !Path::new(path).ancestors().all(|p| link(p) == Ok(false)) {
            return None;
        }
        Self::existing(path).filter(|directory| {
            directory
                .itself()
                .is_ok_and(|e| e.permissions() == Mode::RWXU)
        })
    }

    /// An existing directory that only its owner can use, and not a link to one.
    pub(crate) fn existing(path: &str) -> Option<Self> {
        let seen = Entry(fs::lstat(path).ok()?);
        let directory = Self(open_directory(CWD, path).ok()?);
        let opened = directory.itself().ok()?;
        (seen.is_same(&opened) && opened.is_private()).then_some(directory)
    }

    pub(crate) fn itself(&self) -> Result<Entry, Errno> {
        fs::fstat(&self.0).map(Entry)
    }

    /// Another handle of the same directory.
    pub(crate) fn again(&self) -> Result<Self, Errno> {
        open_directory(self.0.as_fd(), ".").map(Self)
    }

    /// The entry itself, also if it is a link.
    pub(crate) fn look(&self, name: &str) -> Result<Entry, Errno> {
        fs::statat(&self.0, name, AtFlags::SYMLINK_NOFOLLOW).map(Entry)
    }

    pub(crate) fn is_free(&self, name: &str) -> bool {
        self.look(name).is_err_and(|e| e == Errno::NOENT)
    }

    /// Makes a new directory.
    pub(crate) fn make(&self, name: &str) -> Result<(), Errno> {
        fs::mkdirat(&self.0, name, Mode::RWXU)
    }

    pub(crate) fn enter(&self, name: &str) -> Result<Self, Errno> {
        open_directory(self.0.as_fd(), name).map(Self)
    }

    pub(crate) fn remove_directory(&self, name: &str) -> Result<(), Errno> {
        fs::unlinkat(&self.0, name, AtFlags::REMOVEDIR)
    }

    pub(crate) fn remove_file(&self, name: &str) -> Result<(), Errno> {
        fs::unlinkat(&self.0, name, AtFlags::empty())
    }

    /// Replaces what stands under the name `to`.
    pub(crate) fn rename(&self, from: &str, to: &str) -> Result<(), Errno> {
        fs::renameat(&self.0, from, &self.0, to)
    }

    /// Writes a new file with the mode 0600. An error tells how much is in it.
    /// `None` means that there is no file of this call.
    pub(crate) fn create(&self, name: &str, contents: &[u8]) -> Result<(), Option<usize>> {
        let flags = OFlags::WRONLY | OFlags::CREATE | OFlags::EXCL | OFlags::CLOEXEC;
        let file = fs::openat(&self.0, name, flags, Mode::RUSR | Mode::WUSR).map_err(|_| None)?;
        let mut done = 0;
        while done < contents.len() {
            match retry_on_intr(|| rustix::io::write(&file, &contents[done..])) {
                Ok(0) | Err(_) => return Err(Some(done)),
                Ok(count) => done += count,
            }
        }
        Ok(())
    }

    /// The contents of the file that `seen` describes, up to one byte more than
    /// `limit`. `None` if another file took its place.
    pub(crate) fn read(&self, name: &str, seen: &Entry, limit: usize) -> Option<Vec<u8>> {
        // Opening a pipe or a device must not wait for its other side.
        let flags = OFlags::RDONLY | OFlags::NOFOLLOW | OFlags::NONBLOCK | OFlags::CLOEXEC;
        let file = fs::openat(&self.0, name, flags, Mode::empty()).ok()?;
        let opened = Entry(fs::fstat(&file).ok()?);
        if !opened.is_same(seen) || opened.permissions() != seen.permissions() {
            return None;
        }
        let mut contents = Vec::new();
        let mut part = [0; 4096];
        while contents.len() <= limit {
            let count = retry_on_intr(|| rustix::io::read(&file, &mut part)).ok()?;
            if count == 0 {
                break;
            }
            contents.extend_from_slice(&part[..count]);
        }
        contents.truncate(limit + 1);
        Some(contents)
    }

    /// The names of the directories among the first 256 entries, in order.
    pub(crate) fn directories(&self) -> Vec<String> {
        let Ok(entries) = fs::Dir::read_from(&self.0) else {
            return Vec::new();
        };
        let mut names: Vec<String> = entries
            .map_while(Result::ok)
            .filter_map(|entry| entry.file_name().to_str().map(str::to_owned).ok())
            .filter(|name| name != "." && name != "..")
            .take(256)
            .filter(|name| self.look(name).is_ok_and(|e| e.kind().is_dir()))
            .collect();
        names.sort();
        names
    }

    /// The text of a small file without the white space around it, or nothing.
    pub(crate) fn line(&self, name: &str) -> String {
        const LIMIT: u64 = 4096;
        self.look(name)
            .ok()
            .filter(|entry| entry.kind().is_file() && entry.size() <= LIMIT)
            .and_then(|entry| self.read(name, &entry, LIMIT as usize))
            .map(|data| String::from_utf8_lossy(&data).trim().to_owned())
            .unwrap_or_default()
    }
}

/// A fresh private directory for a test.
#[cfg(test)]
pub(super) fn for_test() -> (tempfile::TempDir, std::path::PathBuf, PrivateDirectory) {
    use std::os::unix::fs::PermissionsExt;
    let parent = tempfile::Builder::new()
        .permissions(PermissionsExt::from_mode(0o700))
        .tempdir()
        .unwrap();
    #[expect(
        clippy::disallowed_methods,
        reason = "a temporary directory can be a link"
    )]
    let path = parent.path().canonicalize().unwrap();
    let root = PrivateDirectory::exact(path.to_str().unwrap()).unwrap();
    (parent, path, root)
}
