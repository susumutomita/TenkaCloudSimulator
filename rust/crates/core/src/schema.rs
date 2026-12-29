//! SQLite state shared by all enabled providers. The seven startup switches
//! correspond to the groups in the Go export (generated/schema/startup.json).
use std::time::Duration;

pub type Database = rusqlite::Connection;
use rusqlite::{Connection, OptionalExtension, TransactionBehavior};

type Result<T> = std::result::Result<T, Box<dyn std::error::Error + Send + Sync>>;

/// Immutable exercise configuration, never taken from an HTTP request.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Sakura<'a> {
    pub environment: &'a str,
    pub project: &'a str,
    pub zone: &'a str,
    pub owner: &'a str,
}

#[derive(Debug, Default, Clone, Copy)]
pub struct Options<'a> {
    pub sakura: Option<Sakura<'a>>,
    pub cost_explorer: bool,
    pub license_manager: bool,
    pub telco_automation: bool,
    pub rosa: Option<&'a str>,
    pub vmware_cloud: bool,
    /// Enabled principal=accessor bindings in command-line order. A binding
    /// omitted at restart stays reserved in the database but is inactive.
    pub repostspace: &'a [String],
}

#[cfg(feature = "aws")]
mod aws;
#[cfg(feature = "azure")]
mod azure;
#[cfg(feature = "gcp")]
mod gcp;
#[cfg(feature = "aws")]
mod iam;

pub fn memory(options: &Options<'_>, host: &dyn crate::Host) -> Result<Connection> {
    initialize(Connection::open_in_memory()?, options, Some(host))
}

// Schema and store tests also exercise component initialization in isolation.
#[cfg(test)]
pub(crate) fn unbound_memory(options: &Options<'_>) -> Result<Connection> {
    initialize(Connection::open_in_memory()?, options, None)
}

#[cfg(not(target_family = "wasm"))]
pub fn open(
    path: &std::path::Path,
    options: &Options<'_>,
    host: &dyn crate::Host,
) -> Result<Connection> {
    open_file(path, options, Some(host))
}

#[cfg(all(test, not(target_family = "wasm")))]
pub(crate) fn unbound_file(path: &std::path::Path, options: &Options<'_>) -> Result<Connection> {
    open_file(path, options, None)
}

#[cfg(not(target_family = "wasm"))]
#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "native state file creation with owner-only permissions"
)]
fn open_file(
    path: &std::path::Path,
    options: &Options<'_>,
    host: Option<&dyn crate::Host>,
) -> Result<Connection> {
    use rusqlite::OpenFlags;

    if path.as_os_str().is_empty() || path.as_os_str() == ":memory:" {
        return initialize(Connection::open_in_memory()?, options, host);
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
        host,
    )
}

fn initialize(
    mut db: Connection,
    options: &Options<'_>,
    host: Option<&dyn crate::Host>,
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
    // Inspect existing namespaces before IF NOT EXISTS can create a
    // missing half of a pair. Never adopt even an empty unbound pair.
    #[cfg(feature = "sakura")]
    let new_namespaces = options.sakura.map(|scope| scope.check(&tx)).transpose()?;
    // Legacy catalogs have no trustworthy creation date. Record the
    // origin of a new one in the same transaction as the catalog DDL.
    #[cfg(feature = "aws")]
    let new_catalog = !tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='aws_catalog_resources')",
        [], |row| row.get::<_, bool>(0))?;
    for (enabled, sql) in include!(concat!(env!("OUT_DIR"), "/startup.rs")) {
        if enabled {
            if sql.is_empty() {
                return Err("startup option requires a provider omitted from this build".into());
            }
            tx.execute_batch(sql)?;
        }
    }
    #[cfg(feature = "sakura")]
    if let (Some(scope), Some(new)) = (options.sakura, new_namespaces) {
        for (kind, fresh) in ["disk", "server"].into_iter().zip(new) {
            if fresh {
                tx.execute(
                    &format!("INSERT INTO sakura_{kind}_scope VALUES(1,1,?,?,?,?,1)"),
                    [scope.environment, scope.project, scope.zone, scope.owner],
                )?;
            }
        }
    }
    #[cfg(feature = "partners")]
    if let Some(owner) = options.rosa {
        if !(1..=64).contains(&owner.len())
            || !owner
                .bytes()
                .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'_' | b'-'))
        {
            return Err("ROSA requires a database and a valid local owner".into());
        }
        tx.execute(
            "INSERT INTO rosa_scope VALUES(1,?) ON CONFLICT DO NOTHING",
            [owner],
        )?;
        let saved: String =
            tx.query_row("SELECT owner FROM rosa_scope WHERE singleton=1", [], |r| {
                r.get(0)
            })?;
        if saved != owner {
            return Err("this database is bound to a different ROSA owner".into());
        }
    }
    #[cfg(feature = "aws")]
    if !options.repostspace.is_empty() {
        bind_repost_members(&tx, options.repostspace)?;
    }
    if let Some(host) = host {
        #[cfg(feature = "aws")]
        {
            if new_catalog {
                aws::bind_origin(&tx, host)?;
            }
            aws::bind(&tx, host)?;
            iam::bind(&tx, host)?;
        }
        #[cfg(feature = "gcp")]
        gcp::bind(&tx, host)?;
        #[cfg(feature = "azure")]
        azure::bind(&tx, host)?;
        #[cfg(not(any(feature = "azure", feature = "gcp", feature = "aws")))]
        let _ = host;
    }
    tx.commit()?;
    Ok(db)
}

// Match OpenRePostMembers: omission never transfers an accessor to someone
// else. Check and reserve all requested pairs in the startup transaction.
#[cfg(feature = "aws")]
fn bind_repost_members(tx: &rusqlite::Transaction<'_>, entries: &[String]) -> Result<()> {
    const INVALID: &str = "--repostspace-member requires a unique participant=accessor-id";
    const CONFLICT: &str =
        "cannot bind re:Post Private member, each participant and accessor must be unique";
    if entries.len() > 1000 {
        return Err("re:Post Private accepts up to 1000 member bindings".into());
    }
    let mut seen = std::collections::BTreeSet::new();
    let mut saved = tx.prepare("SELECT accessor FROM aws_repost_member_ids WHERE principal=?")?;
    let mut insert =
        tx.prepare("INSERT INTO aws_repost_member_ids(principal,accessor) VALUES(?,?)")?;
    for entry in entries {
        let (name, id) = entry.split_once('=').ok_or(INVALID)?;
        if !(1..=64).contains(&name.len())
            || !name
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
            || name == "simulator-admin"
            || !seen.insert(name)
            || matches!(id, "" | "." | "..")
            || id.chars().count() > 128
            || id
                .chars()
                .any(|c| c == '=' || c.is_control() || c.is_whitespace())
        {
            return Err(INVALID.into());
        }
        match saved
            .query_row([name], |row| row.get::<_, String>(0))
            .optional()?
        {
            Some(prior) if prior != id => {
                return Err("cannot reassign a re:Post Private member in this database".into());
            }
            Some(_) => {}
            None => {
                insert.execute([name, id]).map_err(|_| CONFLICT)?;
            }
        }
    }
    let count: i64 = tx.query_row("SELECT count(*) FROM aws_repost_member_ids", [], |r| {
        r.get(0)
    })?;
    if count > 1000 {
        return Err(
            "the re:Post Private database already has its maximum of 1000 member bindings".into(),
        );
    }
    Ok(())
}

#[cfg(feature = "sakura")]
impl Sakura<'_> {
    fn check(&self, tx: &rusqlite::Transaction<'_>) -> Result<[bool; 2]> {
        const MISMATCH: &str = "disk database configuration mismatch or unbound state";
        for value in [self.environment, self.project, self.zone, self.owner] {
            if !(1..=128).contains(&value.chars().count())
                || value.trim() != value
                || value.chars().any(char::is_control)
            {
                return Err("invalid disk configuration".into());
            }
        }
        let mut new = [false; 2];
        for (kind, fresh) in ["disk", "server"].into_iter().zip(&mut new) {
            let scope = format!("sakura_{kind}_scope");
            let resources = format!("sakura_{kind}s");
            let count: i64 = tx.query_row(
                "SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN (?,?)",
                [&scope, &resources],
                |r| r.get(0),
            )?;
            match count {
                0 => {
                    *fresh = true;
                    continue;
                }
                2 => {}
                _ => return Err(MISMATCH.into()),
            }
            let query = format!(
                "SELECT version,environment,project,zone,owner,next_id FROM {scope} WHERE singleton=1"
            );
            let mut statement = tx.prepare(&query)?;
            let mut rows = statement.query([])?;
            let row = rows.next()?.ok_or(MISMATCH)?;
            if row.get::<_, i64>(0)? != 1
                || row.get::<_, String>(1)? != self.environment
                || row.get::<_, String>(2)? != self.project
                || row.get::<_, String>(3)? != self.zone
                || row.get::<_, String>(4)? != self.owner
            {
                return Err(MISMATCH.into());
            }
            let next: i64 = row.get(5)?;
            let max: i64 = tx.query_row(
                &format!("SELECT COALESCE(MAX(id),0) FROM {resources}"),
                [],
                |r| r.get(0),
            )?;
            if next <= 0 || max >= next {
                return Err("invalid persisted disk state".into());
            }
        }
        Ok(new)
    }
}

#[cfg(all(test, not(target_family = "wasm")))]
mod tests {
    use super::unbound_file as open;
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

    #[cfg(feature = "sakura")]
    #[test]
    fn sakura_never_adopts_unbound_or_mismatched_state() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("state.db");
        let scope = Sakura {
            environment: "local",
            project: "team",
            zone: "is1a",
            owner: "alice",
        };
        let options = Options {
            sakura: Some(scope),
            ..Options::default()
        };
        let db = open(&path, &options)?;
        let changed = Options {
            sakura: Some(Sakura {
                owner: "bob",
                ..scope
            }),
            ..options
        };
        assert!(open(&path, &changed).is_err());
        drop(open(&path, &options)?);
        db.execute_batch("DELETE FROM sakura_disk_scope")?;
        assert!(open(&path, &options).is_err());
        let count: i64 =
            db.query_row("SELECT count(*) FROM sakura_disk_scope", [], |r| r.get(0))?;
        assert_eq!(count, 0);
        Ok(())
    }

    #[cfg(feature = "aws")]
    #[test]
    fn repost_members_preserve_omitted_bindings_and_roll_back_failed_batches() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("state.db");
        let restart = |repostspace: &[String]| {
            open(
                &path,
                &Options {
                    repostspace,
                    ..Options::default()
                },
            )
        };
        let alice = ["alice=user-1".to_owned()];
        drop(restart(&alice)?);
        drop(restart(&[])?);
        for invalid in ["alice=user-2", "carol=user-1", "bob=user-3"] {
            assert!(restart(&["bob=user-2".into(), invalid.into()]).is_err());
        }
        let db = restart(&alice)?;
        let rows: i64 = db.query_row("SELECT count(*) FROM aws_repost_member_ids", [], |r| {
            r.get(0)
        })?;
        assert_eq!(rows, 1);
        drop(db);

        let rest: Vec<_> = (2..=1000)
            .map(|id| format!("participant-{id}=user-{id}"))
            .collect();
        drop(restart(&rest)?);
        assert!(restart(&["extra=user-1001".into()]).is_err());
        let db = restart(&alice)?;
        let count: i64 = db.query_row("SELECT count(*) FROM aws_repost_member_ids", [], |r| {
            r.get(0)
        })?;
        assert_eq!(count, 1000);
        Ok(())
    }

    #[cfg(feature = "partners")]
    #[test]
    fn rosa_keeps_the_first_owner() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("state.db");
        let options = Options {
            rosa: Some("alice"),
            ..Options::default()
        };
        drop(open(&path, &options)?);
        assert!(
            open(
                &path,
                &Options {
                    rosa: Some("bob"),
                    ..options
                }
            )
            .is_err()
        );
        drop(open(&path, &options)?);
        Ok(())
    }
}
