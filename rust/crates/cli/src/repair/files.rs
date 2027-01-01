//! POSIX file witnesses are kept open through SQLite close. Dropping another
//! descriptor for the same file while a transaction is live can release locks.
#![allow(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "The offline CLI holds private state files and enforces a wall time budget"
)]
use rusqlite::{Connection, DEFAULT_NAME, FileControl, OpenFlags};
use sha2::{Digest, Sha256};
use std::{
    fs::{self, File, Metadata},
    io::ErrorKind,
    os::unix::fs::{FileExt, MetadataExt},
    path::{Path, PathBuf},
    time::{Duration, Instant},
};
use tenka_simulator::repair::{self, FORMAT, Plan, Result};

const SIZE: std::ops::RangeInclusive<u64> = 100..=256 << 20;
pub(super) fn deadline() -> Instant {
    Instant::now() + Duration::from_secs(30)
}
fn owned(m: &Metadata) -> bool {
    m.uid() == rustix::process::geteuid().as_raw() && (m.is_dir() || m.nlink() == 1)
}
// Preserve the Go driver's SQLite error category and optional detail for
// offline diagnostics. Operator refusals already have their public wording.
pub(super) fn diagnostic(e: repair::Error) -> repair::Error {
    let Some(sql) = e.downcast_ref::<rusqlite::Error>() else {
        return e;
    };
    let Some(code) = sql.sqlite_error() else {
        return e;
    };
    let category = match code.extended_code.get() & 255 {
        1 => "SQL logic error",
        5 => "database is locked",
        6 => "database table is locked",
        8 => "attempt to write a readonly database",
        9 => "interrupted",
        10 => "disk I/O error",
        11 => "database disk image is malformed",
        13 => "database or disk is full",
        14 => "unable to open database file",
        19 => "constraint failed",
        26 => "file is not a database",
        _ => return e,
    };
    let detail = sql.to_string();
    if detail == category {
        format!("sqlite3: {category}").into()
    } else {
        format!("sqlite3: {category}: {detail}").into()
    }
}

fn same(a: &Metadata, b: &Metadata) -> bool {
    a.ino() == b.ino() && a.dev() == b.dev()
}
fn mode(m: &Metadata) -> u32 {
    m.mode() & 0o777
}

pub(super) struct State {
    path: PathBuf,
    file: File,
    info: Metadata,
    until: Instant,
}
impl State {
    pub(super) fn open(path: &str, until: Instant) -> Result<Self> {
        if path.is_empty() || path == ":memory:" || path.starts_with("file:") {
            return Err("repair requires an existing private SQLite filepath".into());
        }
        // filepath.Abs cleans parent components before EvalSymlinks.
        let mut abs = PathBuf::new();
        for component in std::path::absolute(path)?.components() {
            if component == std::path::Component::ParentDir {
                abs.pop();
            } else {
                abs.push(component);
            }
        }
        let private = "repair files must be in an operator-owned private directory";
        let parent = abs.parent().ok_or(private)?;
        let dir = parent.canonicalize().map_err(|e| -> repair::Error {
            if e.kind() == ErrorKind::NotFound {
                let first = parent
                    .ancestors()
                    .take_while(|p| !p.exists())
                    .last()
                    .unwrap_or(parent);
                return format!("lstat {}: no such file or directory", first.display()).into();
            }
            e.into()
        })?;
        if !dir
            .metadata()
            .is_ok_and(|m| m.is_dir() && owned(&m) && mode(&m) & 0o077 == 0)
        {
            return Err(private.into());
        }
        let bad = "repair needs an owned 0400/0600 regular SQLite file of at most 256 MiB; no symlink or hard link";
        let path = dir.join(abs.file_name().ok_or(bad)?);
        let info = fs::symlink_metadata(&path).map_err(|_| bad)?;
        if !info.is_file()
            || !owned(&info)
            || !matches!(mode(&info), 0o400 | 0o600)
            || !SIZE.contains(&info.len())
        {
            return Err(bad.into());
        }
        let file = File::open(&path)?;
        let selected = Self {
            path,
            file,
            info,
            until,
        };
        selected.identity(true)?;
        let mut header = [0; 100];
        if selected.file.read_exact_at(&mut header, 0).is_err()
            || &header[..16] != b"SQLite format 3\0"
            || header[18..20] != [1, 1]
        {
            return Err(
                "repair accepts only existing rollback-journal SQLite state, never WAL".into(),
            );
        }
        Ok(selected)
    }
    pub(super) fn same(&self, other: &Self) -> bool {
        same(&self.info, &other.info)
    }
    fn identity(&self, quiet: bool) -> Result<()> {
        let changed = "repair file identity changed";
        let link = fs::symlink_metadata(&self.path).map_err(|_| changed)?;
        if !link.is_file()
            || !owned(&link)
            || !same(&self.info, &link)
            || mode(&self.info) != mode(&link)
        {
            return Err(changed.into());
        }
        if !self.file.metadata().is_ok_and(|m| same(&link, &m)) {
            return Err("repair file handle no longer identifies the selected state".into());
        }
        if quiet {
            for ext in ["-journal", "-wal", "-shm"] {
                let mut sidecar = self.path.clone().into_os_string();
                sidecar.push(ext);
                if !matches!(fs::symlink_metadata(sidecar), Err(e) if e.kind()==ErrorKind::NotFound)
                {
                    return Err("repair requires stopped state without SQLite sidecars".into());
                }
            }
        }
        Ok(())
    }
    pub(super) fn fingerprint(&self) -> Result<[u8; 32]> {
        self.identity(true)?;
        let before = self.file.metadata()?;
        if !SIZE.contains(&before.len()) {
            return Err("repair file size is out of bounds".into());
        }
        let mut hash = Sha256::new();
        let mut buf = vec![0; 64 << 10];
        let mut offset = 0;
        while offset < before.len() {
            if Instant::now() >= self.until {
                return Err("context deadline exceeded".into());
            }
            let n = (before.len() - offset).min(buf.len() as u64) as usize;
            self.file.read_exact_at(&mut buf[..n], offset)?;
            hash.update(&buf[..n]);
            offset += n as u64;
        }
        let after = self.file.metadata()?;
        if before.len() != after.len() || before.modified()? != after.modified()? {
            return Err("repair file changed while reading".into());
        }
        self.identity(true)?;
        Ok(hash.finalize().into())
    }
    pub(super) fn verify(&self, db: &Connection, writable: bool) -> Result<()> {
        if db.is_readonly("main")? == writable {
            return Err("SQLite opened the wrong repair access mode".into());
        }
        // HAS_MOVED asks the pinned unix VFS to compare its open file to
        // the pathname. Also check that pathname against our held witness.
        self.identity(false)?;
        let mut moved = 1;
        db.file_control(DEFAULT_NAME, FileControl::HasMoved(&mut moved))?;
        if moved != 0 || db.path().map(Path::new) != Some(self.path.as_path()) {
            return Err("live SQLite file does not match the witnessed repair inode".into());
        }
        self.identity(false)
    }
    pub(super) fn database<T>(
        &self,
        writable: bool,
        work: impl FnOnce(&mut Connection) -> Result<T>,
    ) -> Result<T> {
        if writable && mode(&self.info) != 0o600 {
            return Err("the working copy must be writable by its operator (0600)".into());
        }
        self.identity(true)?;
        let access = if writable {
            OpenFlags::SQLITE_OPEN_READ_WRITE
        } else {
            OpenFlags::SQLITE_OPEN_READ_ONLY
        };
        let mut db = Connection::open_with_flags_and_vfs(
            &self.path,
            access | OpenFlags::SQLITE_OPEN_NOFOLLOW | OpenFlags::SQLITE_OPEN_NO_MUTEX,
            "unix",
        )?;
        self.verify(&db, writable)?;
        let until = self.until;
        db.progress_handler(1000, Some(move || Instant::now() >= until))?;
        db.execute_batch(
            "PRAGMA foreign_keys=ON; PRAGMA trusted_schema=OFF; PRAGMA busy_timeout=2000;",
        )
        .map_err(|e| format!("configure offline SQLite connection: {e}"))?;
        let result = work(&mut db);
        if let Err((_, e)) = db.close() {
            return match result {
                Ok(_) => Err(e.into()),
                Err(other) => Err(format!("{other}\n{e}").into()),
            };
        }
        result
    }
    pub(super) fn read_plan(&self, region: &str, vpc: &str) -> Result<(Plan, [u8; 32])> {
        let source = self.fingerprint()?;
        let mut plan = self.database(false, |db| {
            repair::plan(db, region, vpc)
                .map_err(diagnostic)
                .map_err(|e| format!("inspect read-only legacy route state: {e}").into())
        })?;
        if !self.fingerprint().is_ok_and(|hash| hash == source) {
            return Err("repair state changed during read-only plan".into());
        }
        if plan.status == "ready" {
            let mut hash = Sha256::new();
            hash.update(format!("{FORMAT}\0{region}\0{vpc}\0"));
            hash.update(source);
            plan.plan_digest = format!("{:x}", hash.finalize());
        }
        Ok((plan, source))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::unix::fs::PermissionsExt;
    #[test]
    fn holds_the_chosen_local_database_and_refuses_aliases() -> Result<()> {
        let dir = tempfile::tempdir()?;
        fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o700))?;
        let path = dir.path().join("db");
        let name = path.to_str().unwrap();
        let db = Connection::open(&path)?;
        db.execute_batch("CREATE TABLE keep(x INTEGER);")?;
        drop(db);
        fs::set_permissions(&path, fs::Permissions::from_mode(0o600))?;
        let file = State::open(name, deadline())?;
        let source = file.fingerprint()?;
        file.database(false, |db| {
            assert!(db.is_readonly("main")?);
            Ok(())
        })?;
        file.database(true, |db| {
            assert!(!db.is_readonly("main")?);
            Ok(())
        })?;
        assert_eq!(source, file.fingerprint()?);
        let sidecar = dir.path().join("db-wal");
        fs::write(&sidecar, b"occupied")?;
        assert!(file.fingerprint().is_err());
        fs::remove_file(sidecar)?;
        let alias = dir.path().join("alias");
        fs::hard_link(&path, &alias)?;
        assert!(State::open(name, deadline()).is_err());
        fs::remove_file(&alias)?;
        file.database(false, |db| {
            fs::rename(&path, &alias)?;
            fs::copy(&alias, &path)?;
            let replacement = State::open(name, deadline())?;
            assert!(!replacement.same(&file));
            assert!(replacement.verify(db, false).is_err());
            assert!(file.verify(db, false).is_err());
            Ok(())
        })?;
        Ok(())
    }
}
