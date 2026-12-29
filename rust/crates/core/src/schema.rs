//! SQLite state shared by all enabled providers. The seven startup switches
//! correspond to the groups in the Go export (generated/schema/startup.json).
use std::time::Duration;

use rusqlite::{Connection, OptionalExtension, TransactionBehavior};

type Result<T> = std::result::Result<T, Box<dyn std::error::Error + Send + Sync>>;

#[derive(Debug, Default, Clone, Copy)]
pub struct Options {
    pub sakura: bool,
    pub cost_explorer: bool,
    pub license_manager: bool,
    pub telco_automation: bool,
    pub rosa: bool,
    pub vmware_cloud: bool,
    pub repostspace: bool,
}

pub fn memory(options: &Options) -> Result<Connection> {
    initialize(Connection::open_in_memory()?, options)
}

#[cfg(not(target_family = "wasm"))]
#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "native state file creation with owner-only permissions"
)]
pub fn open(path: &std::path::Path, options: &Options) -> Result<Connection> {
    use rusqlite::OpenFlags;

    if path.as_os_str().is_empty() || path.as_os_str() == ":memory:" {
        return memory(options);
    }
    if path.as_os_str().as_encoded_bytes().starts_with(b"file:") {
        return Err("--state accepts a file path, not a SQLite URI".into());
    }
    let mut file = std::fs::OpenOptions::new();
    file.create(true).read(true).write(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        file.mode(0o600);
    }
    if !file.open(path)?.metadata()?.is_file() {
        return Err("state must be a regular file".into());
    }
    initialize(
        Connection::open_with_flags(path, OpenFlags::SQLITE_OPEN_READ_WRITE)?,
        options,
    )
}

fn initialize(mut db: Connection, options: &Options) -> Result<Connection> {
    db.busy_timeout(Duration::from_secs(5))?;
    db.pragma_update(None, "foreign_keys", true)?;
    db.set_transaction_behavior(TransactionBehavior::Immediate);

    let tx = db.transaction()?;
    if let Some(view) = tx
        .query_row(
            "SELECT name FROM sqlite_master WHERE type='view' LIMIT 1",
            [],
            |r| r.get::<_, String>(0),
        )
        .optional()?
    {
        return Err(format!(
            "the state file has the view {view:?}, which is not from the simulator"
        )
        .into());
    }
    let version: i64 = tx.pragma_query_value(None, "user_version", |r| r.get(0))?;
    match version {
        0 => {
            let tables: i64 = tx.query_row(
                "SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'",
                [], |r| r.get(0),
            )?;
            if tables != 0 {
                return Err("state file is not an empty or versioned simulator database".into());
            }
            tx.pragma_update(None, "user_version", 1)?;
        }
        1 => {}
        _ => return Err(format!("unsupported simulator schema version {version}").into()),
    }
    for (enabled, sql) in include!(concat!(env!("OUT_DIR"), "/startup.rs")) {
        if enabled {
            if sql.is_empty() {
                return Err("startup option requires a provider omitted from this build".into());
            }
            tx.execute_batch(sql)?;
        }
    }
    tx.commit()?;
    Ok(db)
}

#[cfg(all(test, not(target_family = "wasm")))]
mod tests {
    use super::*;

    #[test]
    fn independent_writers_reserve_the_database_before_reading() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("state.db");
        let options = Options::default();
        let mut first = open(&path, &options)?;
        let mut second = open(&path, &options)?;
        let timeout: i64 = second.pragma_query_value(None, "busy_timeout", |r| r.get(0))?;
        assert_eq!(timeout, 5000);
        second.busy_timeout(Duration::ZERO)?;
        let tx = first.transaction()?;
        let err = second.transaction().unwrap_err();
        assert_eq!(
            err.sqlite_error_code(),
            Some(rusqlite::ErrorCode::DatabaseBusy)
        );
        tx.execute("INSERT INTO identity_policies VALUES ('a','{}')", [])?;
        tx.commit()?;
        let tx = second.transaction()?;
        assert_eq!(
            tx.execute("DELETE FROM identity_policies WHERE name='a'", [])?,
            1
        );
        tx.commit()?;
        Ok(())
    }

    #[test]
    fn rejects_foreign_databases_without_changing_them() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("state.db");
        let options = Options::default();
        assert!(open("file:state.db?mode=memory".as_ref(), &options).is_err());
        assert!(open(dir.path(), &options).is_err());
        let db = Connection::open(&path)?;
        for ddl in [
            "CREATE TABLE unrelated (id INTEGER)",
            "PRAGMA user_version=99",
            "PRAGMA user_version=1; CREATE VIEW alias AS SELECT * FROM unrelated",
        ] {
            db.execute_batch(ddl)?;
            let before: i64 = db.pragma_query_value(None, "data_version", |r| r.get(0))?;
            assert!(open(&path, &options).is_err());
            let after: i64 = db.pragma_query_value(None, "data_version", |r| r.get(0))?;
            assert_eq!(before, after);
        }
        Ok(())
    }
}
