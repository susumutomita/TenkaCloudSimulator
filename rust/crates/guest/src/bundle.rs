//! Verify a pinned guest asset bundle in private host storage. Only trusted
//! runtime owners receive the paths. Nothing in this module starts a guest.
mod archive;
mod embedded;
mod manifest;
pub(crate) mod storage;
#[cfg(test)]
mod tests;

use anyhow::{Context, Result, ensure};
use std::{
    collections::BTreeMap,
    io::{self, Read},
    path::{Path, PathBuf},
};
use tempfile::TempDir;

pub use embedded::{Asset, Assets, extract_fs};
pub use manifest::{File, Manifest};

pub const MAX_FILES: usize = 4096;
pub const MAX_BYTES: i64 = 4 << 30;
pub const MAX_ARCHIVE_BYTES: i64 = 4 << 30;
pub const MAX_MANIFEST_BYTES: usize = 2 << 20;

fn check(cancelled: &dyn Fn() -> bool) -> io::Result<()> {
    if cancelled() {
        Err(io::Error::other("context canceled"))
    } else {
        Ok(())
    }
}

/// Retain until all users have stopped. Cleanup is not proof of containment.
#[derive(Debug)]
pub struct Bundle {
    directory: Option<TempDir>,
    files: BTreeMap<String, File>,
}

impl Bundle {
    /// Transfer cleanup to the runtime before sharing assets with a guest.
    /// Dropping a handle is not confirmation that the guest has stopped.
    pub(crate) fn require_explicit_close(&mut self) {
        if let Some(dir) = &mut self.directory {
            dir.disable_cleanup(true);
        }
    }

    fn lookup(&self, name: &str) -> Result<(&Path, &File)> {
        let dir = self.directory.as_ref().context("guest bundle is closed")?;
        let file = self
            .files
            .get(name)
            .with_context(|| format!("unknown guest asset {name:?}"))?;
        Ok((dir.path(), file))
    }

    pub fn path(&self, name: &str) -> Result<PathBuf> {
        let (root, file) = self.lookup(name)?;
        Ok(root.join(&file.path))
    }

    pub fn info(&self, name: &str) -> Result<File> {
        Ok(self.lookup(name)?.1.clone())
    }

    pub fn close(&mut self) -> Result<()> {
        if let Some(dir) = &self.directory {
            storage::remove(dir.path())?;
            // Do not let TempDir attempt another removal after success.
            self.require_explicit_close();
            self.directory = None;
        }
        Ok(())
    }
}

/// The archive is a finite, nonblocking local reader. As in the Go loader,
/// cancellation is checked between reads, never inside the caller's reader.
pub fn extract(
    cancelled: &dyn Fn() -> bool,
    parent: &Path,
    archive: impl Read,
    manifest: &Manifest,
) -> Result<Bundle> {
    check(cancelled)?;
    let files = manifest.validate()?;
    let directory = storage::private(parent)?;
    let mut bundle = Bundle {
        directory: Some(directory),
        files,
    };
    if let Err(error) = archive::verify(cancelled, archive, manifest, &bundle) {
        if let Err(cleanup) = bundle.close() {
            return Err(error.context(format!("guest bundle cleanup: {cleanup}")));
        }
        return Err(error);
    }
    Ok(bundle)
}
