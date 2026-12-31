//! Native-only filesystem boundary. The owner keeps ancestors protected
//! against replacement throughout preparation and the deployment lifetime.
#![allow(
    clippy::disallowed_types,
    clippy::disallowed_methods,
    reason = "private native guest preparation only"
)]
use super::*;
use rustix::fs::{Mode, OFlags, open};
use std::{
    fs::{self, File, OpenOptions, Permissions},
    io::{Read, Write},
    os::unix::fs::{OpenOptionsExt, PermissionsExt},
};

pub(super) fn private(
    parent: &Path,
    write: impl FnOnce(&Path) -> Result<Record>,
) -> Result<(PathBuf, Record)> {
    let dir = tempfile::Builder::new()
        .prefix("guest-")
        .permissions(Permissions::from_mode(0o700))
        .tempdir_in(parent)?;
    match write(dir.path()) {
        Ok(value) => Ok((dir.keep(), value)),
        Err(e) => match dir.close() {
            Ok(()) => Err(e),
            Err(cleanup) => Err(e.context(format!("guest preparation cleanup: {cleanup}"))),
        },
    }
}
pub(super) fn remove(path: &Path) -> Result<()> {
    match fs::remove_dir_all(path) {
        Ok(()) => Ok(()),
        Err(e) if e.kind() == io::ErrorKind::NotFound => Ok(()),
        Err(e) => Err(e.into()),
    }
}
pub(super) fn sync(path: &Path) -> Result<()> {
    with_file(File::open(path)?, |file| Ok(file.sync_all()?))
}

pub(in crate::vm) fn with_file<T>(
    mut file: File,
    f: impl FnOnce(&mut File) -> Result<T>,
) -> Result<T> {
    match (f(&mut file), nix::unistd::close(file)) {
        (Ok(t), Ok(())) => Ok(t),
        (Err(e), Ok(())) => Err(e),
        (Ok(_), Err(e)) => Err(e.into()),
        (Err(e), Err(close)) => Err(e.context(format!("closing guest preparation file: {close}"))),
    }
}
pub(super) fn verify(
    ctx: &Context,
    bundle: &Bundle,
    name: &str,
    executable: bool,
    mut output: Option<&mut File>,
) -> Result<PathBuf> {
    let info = bundle.info(name)?;
    ensure!(
        info.executable == executable,
        "invalid guest asset executable role"
    );
    let path = bundle.path(name)?;
    ensure!(
        path.is_absolute()
            && path
                .to_str()
                .is_some_and(|s| !s.contains([',', ':', '\0', '\r', '\n'])),
        "unsafe guest asset path"
    );
    let stat = fs::symlink_metadata(&path)?;
    ensure!(
        stat.is_file() && stat.len() == info.size as u64,
        "guest asset changed after extraction"
    );
    let file = File::from(open(
        &path,
        OFlags::RDONLY | OFlags::CLOEXEC | OFlags::NOFOLLOW,
        Mode::empty(),
    )?);
    with_file(file, |file| {
        let mut input = file.take(info.size as u64 + 1);
        let mut buffer = [0; 32768];
        let mut hash = Sha256::new();
        let mut total = 0;
        loop {
            ctx.check()?;
            let n = input.read(&mut buffer)?;
            if n == 0 {
                break;
            }
            if let Some(out) = output.as_mut() {
                out.write_all(&buffer[..n])?;
            }
            hash.update(&buffer[..n]);
            total += n as i64;
        }
        ensure!(
            total == info.size && format!("{:x}", hash.finalize()) == info.sha256,
            "guest asset integrity mismatch during preparation"
        );
        Ok(())
    })?;
    Ok(path)
}
pub(super) fn disk(
    ctx: &Context,
    dir: &Path,
    bundle: &Bundle,
    name: &str,
    size: i64,
) -> Result<()> {
    use std::os::unix::fs::FileExt;
    let disk = OpenOptions::new()
        .read(true)
        .write(true)
        .create_new(true)
        .mode(0o600)
        .open(dir.join("root.qcow2"))?;
    with_file(disk, |disk| {
        verify(ctx, bundle, name, false, Some(disk))?;
        let mut header = [0; 104];
        let n = header.len().min(usize::try_from(size)?);
        disk.read_exact_at(&mut header[..n], 0)?;
        validate_disk(&header[..n], size)?;
        disk.sync_all()?;
        Ok(())
    })
}
pub(super) fn seal(path: &Path, bytes: &[u8]) -> Result<()> {
    let f = OpenOptions::new()
        .create_new(true)
        .write(true)
        .mode(0o600)
        .open(path)?;
    with_file(f, |f| {
        f.write_all(bytes)?;
        f.set_permissions(Permissions::from_mode(0o400))?;
        f.sync_all()?;
        Ok(())
    })
}
