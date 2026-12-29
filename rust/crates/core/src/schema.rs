//! Generic SQLite file and transaction lifecycle.
use std::time::Duration;

pub type Database = rusqlite::Connection;
use rusqlite::{Connection, OptionalExtension, TransactionBehavior};

pub type Result<T> = std::result::Result<T, Box<dyn std::error::Error + Send + Sync>>;

#[cfg(not(target_family = "wasm"))]
#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "native state file creation with owner-only permissions"
)]
pub fn open_file(
    path: &std::path::Path,
    setup: impl FnOnce(&rusqlite::Transaction<'_>) -> Result<()>,
) -> Result<Connection> {
    use rusqlite::OpenFlags;

    if path.as_os_str().is_empty() || path.as_os_str() == ":memory:" {
        return initialize(Connection::open_in_memory()?, setup);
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
        setup,
    )
}

pub fn initialize(
    mut db: Connection,
    setup: impl FnOnce(&rusqlite::Transaction<'_>) -> Result<()>,
) -> Result<Connection> {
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
    setup(&tx)?;
    tx.commit()?;
    Ok(db)
}

#[cfg(test)]
fn test_tables(tx: &rusqlite::Transaction<'_>) -> Result<()> {
    for ddl in include_str!("../../../generated/schema/default.sql").split("\nCREATE ") {
        let ddl = ddl.strip_prefix("CREATE ").unwrap_or(ddl);
        if [
            "TABLE buckets(",
            "TABLE objects(",
            "TABLE identity_policies(",
        ]
        .iter()
        .any(|name| ddl.starts_with(name))
        {
            tx.execute_batch(&format!("CREATE TABLE IF NOT EXISTS {}", &ddl[6..]))?;
        }
    }
    Ok(())
}
#[cfg(test)]
pub(crate) fn unbound_memory() -> Result<Connection> {
    initialize(Connection::open_in_memory()?, test_tables)
}
#[cfg(all(test, not(target_family = "wasm")))]
pub(crate) fn unbound_file(path: &std::path::Path) -> Result<Connection> {
    open_file(path, test_tables)
}
