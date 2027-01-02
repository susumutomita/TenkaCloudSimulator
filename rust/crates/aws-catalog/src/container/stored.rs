use crate::store::{self, COLUMNS, Row, read, write};
use rusqlite::{Connection, Params, Transaction};
use std::fmt;

#[derive(Debug)]
pub enum ChangeError {
    Withdrawn,
    NotStarted(String),
    Cancelled,
    Store(store::Error),
}
impl From<store::Error> for ChangeError {
    fn from(e: store::Error) -> Self {
        Self::Store(e)
    }
}
impl From<rusqlite::Error> for ChangeError {
    fn from(e: rusqlite::Error) -> Self {
        Self::Store(e.into())
    }
}
impl fmt::Display for ChangeError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Withdrawn => {
                f.write_str("the job or task was stopped or deleted before its run began")
            }
            Self::NotStarted(reason) => f.write_str(reason),
            Self::Cancelled => f.write_str("context canceled"),
            Self::Store(err) => write!(f, "{err}"),
        }
    }
}
impl std::error::Error for ChangeError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Store(err) => Some(err),
            _ => None,
        }
    }
}

pub fn change_stored(
    db: &Connection,
    service: &str,
    arn: &str,
    change: impl FnOnce(&Transaction<'_>, &mut Row) -> Result<(), ChangeError>,
) -> Result<(), ChangeError> {
    change_stored_while(db, service, arn, || true, change)
}

/// The worker must be able to finish a task even when the aggregate
/// budget is exhausted. Keep the individual size and generation checks.
/// The synchronous callback runs entirely inside this transaction.
pub fn change_stored_while(
    db: &Connection,
    service: &str,
    arn: &str,
    active: impl Fn() -> bool,
    change: impl FnOnce(&Transaction<'_>, &mut Row) -> Result<(), ChangeError>,
) -> Result<(), ChangeError> {
    let check = || {
        if active() {
            Ok(())
        } else {
            Err(ChangeError::Cancelled)
        }
    };
    check()?;
    let tx = db.unchecked_transaction()?;
    let mut row = match read::find_arn(&tx, service, arn) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(ChangeError::Withdrawn);
        }
        result => result?,
    };
    check()?;
    change(&tx, &mut row)?;
    check()?;
    write::update_unchecked(&tx, &row)?;
    check()?;
    tx.commit()?;
    Ok(())
}

/// Worker scans use fixed service predicates and bound parameters. Only
/// decoding failures are local to one row. Query failures abort the scan.
pub fn readable_rows(
    db: &Connection,
    predicate: &'static str,
    args: impl Params,
    mut warn: impl FnMut(&str),
) -> store::Result<Vec<Row>> {
    let mut stmt = db.prepare(&format!(
        "SELECT {COLUMNS} FROM aws_catalog_resources WHERE {predicate} ORDER BY seq"
    ))?;
    let mut rows = stmt.query(args)?;
    let mut found = Vec::new();
    while let Some(raw) = rows.next()? {
        match read::scan_row(raw) {
            Ok(row) => found.push(row),
            Err(error) => warn(&format!(
                "The catalog leaves out a stored job or task: {error}"
            )),
        }
    }
    Ok(found)
}
