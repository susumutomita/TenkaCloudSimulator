//! Catalog state and visibility of local endpoints. The host owns the live
//! registry. A saved port number is a restart preference, never proof that
//! an endpoint is open.
use crate::{
    authorize::Policy,
    store::{self, Row, read},
    value::Failure,
};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::Serialize;
use std::fmt;

#[cfg(test)]
mod tests;

/// Missing targets request an ephemeral number. Keep the full stored integer
/// so the caller can retry out-of-range numbers with zero without wrapping.
pub fn saved(db: &Connection, id: &str) -> store::Result<i64> {
    Ok(db
        .query_row(
            "SELECT port FROM aws_catalog_ports WHERE target=?",
            [id],
            |r| r.get(0),
        )
        .optional()?
        .unwrap_or(0))
}

/// Call after binding but before publishing. A failed write leaves the caller
/// responsible for closing the unpublished listener.
pub fn remember(db: &Connection, id: &str, previous: i64, number: u16) -> store::Result<()> {
    if previous != i64::from(number) {
        db.execute(
            "INSERT INTO aws_catalog_ports(target,port) VALUES(?,?)
             ON CONFLICT(target) DO UPDATE SET port=excluded.port",
            params![id, number],
        )?;
    }
    Ok(())
}

/// Only forget an open target that reconciliation removed as unwanted.
/// Shutdown, a mode change and a failed service scan keep its number.
pub fn forget(db: &Connection, id: &str) -> store::Result<()> {
    db.execute("DELETE FROM aws_catalog_ports WHERE target=?", [id])?;
    Ok(())
}

#[derive(Debug)]
pub enum Error {
    Gone,
    Store(store::Error),
}
impl From<store::Error> for Error {
    fn from(e: store::Error) -> Self {
        Self::Store(e)
    }
}
impl From<rusqlite::Error> for Error {
    fn from(e: rusqlite::Error) -> Self {
        Self::Store(e.into())
    }
}
impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Gone => f.write_str("the resource of this endpoint no longer exists"),
            Self::Store(e) => write!(f, "{e}"),
        }
    }
}
impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Gone => None,
            Self::Store(e) => Some(e),
        }
    }
}

/// Compare creation sequence, not generation. In-place edits are visible
/// to existing clients, but a replacement using the same ARN is a new owner.
pub fn owned<T>(
    db: &Connection,
    owner: &Row,
    change: impl FnOnce(&Transaction<'_>, Row) -> Result<T, Error>,
) -> Result<T, Error> {
    let tx = db.unchecked_transaction()?;
    let current = match read::find_arn(&tx, &owner.service, &owner.arn) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(Error::Gone);
        }
        other => other?,
    };
    if current.seq != owner.seq {
        return Err(Error::Gone);
    }
    let value = change(&tx, current)?;
    tx.commit()?;
    Ok(value)
}

/// A snapshot taken under the registry lock. The lock must be released
/// before asking the policy backend for any decisions.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Open {
    pub id: String,
    /// Service title from the binding, not its signing name.
    pub service: String,
    pub region: String,
    pub resource: String,
    pub protocol: String,
    pub action: String,
    pub number: u16,
    pub secure: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct View {
    pub service: String,
    pub region: String,
    pub resource: String,
    pub protocol: String,
    pub address: &'static str,
    pub port: u16,
    pub tls: bool,
}

/// Check the exercise identity once per live port, including when the host
/// only needs the authority. Any policy error discards the entire answer.
pub fn open_ports(
    open: &[Open],
    principal: &str,
    policy: &mut dyn Policy,
) -> Result<Vec<View>, Failure> {
    let mut views = Vec::new();
    for entry in open {
        if policy.decide(principal, &entry.action, &entry.resource)? == "allowed" {
            views.push(View {
                service: entry.service.clone(),
                region: entry.region.clone(),
                resource: entry.resource.clone(),
                protocol: entry.protocol.clone(),
                address: "127.0.0.1",
                port: entry.number,
                tls: entry.secure,
            });
        }
    }
    Ok(views)
}

/// Read-side snapshot shared with the authenticated management API.
#[derive(Clone)]
pub struct Directory {
    pub authority: std::sync::Arc<[u8]>,
    pub endpoints: std::sync::Arc<std::sync::RwLock<Vec<Open>>>,
}

/// No SQLite guard may be held while binding a socket or draining its clients.
pub trait Reservations {
    fn saved(&self, id: &str) -> store::Result<i64>;
    fn remember(&self, id: &str, previous: i64, number: u16) -> store::Result<()>;
    fn forget(&self, id: &str) -> store::Result<()>;
}
impl Reservations for Connection {
    fn saved(&self, id: &str) -> store::Result<i64> {
        saved(self, id)
    }
    fn remember(&self, id: &str, previous: i64, number: u16) -> store::Result<()> {
        remember(self, id, previous, number)
    }
    fn forget(&self, id: &str) -> store::Result<()> {
        forget(self, id)
    }
}
