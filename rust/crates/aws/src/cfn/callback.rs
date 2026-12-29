//! Per-team CloudFormation custom-resource callback lifecycle. Issue, inspect,
//! cancel and retire share the caller's stack checkpoint transaction. Start
//! and answer acquire an independent writer before checking the deadline.
use rusqlite::{Connection, Transaction, TransactionBehavior, params};
use sha2::{Digest, Sha256};
use std::{fmt, time::Duration};
use tenka_sim_core::{Host, id::random_text};

mod exchange;
pub(crate) mod guest;
#[cfg(test)]
mod tests;

pub const PENDING: &str = "PENDING";
pub const SUCCEEDED: &str = "SUCCESS";
pub const FAILED: &str = "FAILED";
pub const EXPIRED: &str = "EXPIRED";
pub const CANCELLED: &str = "CANCELLED";
const HOUR: Duration = Duration::from_secs(3600);

#[derive(Debug)]
pub enum Error {
    Invalid,
    CannotIssue,
    NotPending,
    NotTerminal,
    Database(rusqlite::Error),
    Entropy,
}
impl From<rusqlite::Error> for Error {
    fn from(e: rusqlite::Error) -> Self {
        Self::Database(e)
    }
}
impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(match self {
            Self::Invalid => "invalid custom resource callback",
            Self::CannotIssue => "callback request already exists or team callback limit reached",
            Self::NotPending => "callback is absent or no longer pending",
            Self::NotTerminal => "callback is absent or has not reached a terminal state",
            Self::Database(e) => return e.fmt(f),
            Self::Entropy => "callback entropy unavailable",
        })
    }
}
impl std::error::Error for Error {}
pub type Result<T> = std::result::Result<T, Error>;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Ref {
    pub stack_id: String,
    pub request_id: String,
    pub invocation_id: String,
}
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Request {
    pub reference: Ref,
    pub request_type: String,
    pub logical_id: String,
    pub physical_id: String,
    /// Unix nanoseconds for latest allowed start, or latest answer after start.
    pub deadline: i64,
}
/// Private checkpoint data. A response may contain NoEcho fields.
pub struct Record {
    pub request: Request,
    pub state: String,
    pub response: Option<Vec<u8>>,
}
/// Only the invocation's guest event receives the transient response URL.
pub struct Sink {
    request: Request,
    host: String,
    url: String,
    digest: [u8; 32],
}

fn physical(id: &str) -> bool {
    id.len() <= 1024 && !id.trim().is_empty() && !id.chars().any(char::is_control)
}
fn identifier(id: &str) -> bool {
    (1..=128).contains(&id.len()) && id.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
}
fn stack_region(stack: &str) -> Option<&str> {
    let (region, path) = stack
        .strip_prefix("arn:aws:cloudformation:")?
        .split_once(":000000000000:stack/")?;
    let (prefix, suffix) = region.rsplit_once('-')?;
    let (name, id) = path.split_once('/')?;
    (prefix.len() <= 63
        && prefix.as_bytes().first()?.is_ascii_lowercase()
        && prefix
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
        && !suffix.is_empty()
        && suffix.bytes().all(|b| b.is_ascii_digit())
        && identifier(name)
        && name.as_bytes()[0].is_ascii_alphabetic()
        && identifier(id))
    .then_some(region)
}
fn now(host: &dyn Host) -> Result<i64> {
    host.unix_nanos().try_into().map_err(|_| Error::Invalid)
}

pub fn issue(tx: &Transaction<'_>, host: &dyn Host, request: Request) -> Result<Sink> {
    let now = now(host)?;
    let r = &request.reference;
    let region = stack_region(&r.stack_id).ok_or(Error::Invalid)?;
    let key = &request.logical_id;
    let valid_type = match request.request_type.as_str() {
        "Create" => request.physical_id.is_empty(),
        "Update" | "Delete" => physical(&request.physical_id),
        _ => false,
    };
    if !valid_type
        || [&r.request_id, &r.invocation_id]
            .iter()
            .any(|id| !identifier(id) || id.starts_with('-'))
        || !(1..=255).contains(&key.len())
        || !key.as_bytes()[0].is_ascii_alphabetic()
        || !key.bytes().all(|b| b.is_ascii_alphanumeric())
        || request.deadline <= now
        || request.deadline > now.saturating_add(HOUR.as_nanos() as i64)
    {
        return Err(Error::Invalid);
    }
    let domain = format!("cloudformation-custom-resource-response.s3.{region}.amazonaws.com");
    let url = format!(
        "https://{domain}/{}",
        random_text(host).map_err(|_| Error::Entropy)?
    );
    let digest: [u8; 32] = Sha256::digest(url.as_bytes()).into();
    let changed = tx.execute(
        "INSERT INTO aws_cfn_custom_callbacks
        (stack_id,request_id,invocation_id,request_type,logical_id,physical_id,deadline,nonce_hash,state)
        SELECT ?,?,?,?,?,?,?,?,? WHERE (SELECT count(*) FROM aws_cfn_custom_callbacks)<1024
        ON CONFLICT(stack_id,request_id) DO NOTHING",
        params![
            r.stack_id, r.request_id, r.invocation_id, request.request_type, key,
            request.physical_id, request.deadline, digest.as_slice(), PENDING
        ],
    )?;
    if changed == 0 {
        return Err(Error::CannotIssue);
    }
    Ok(Sink {
        request,
        host: domain,
        url,
        digest,
    })
}

pub fn start(db: &Connection, host: &dyn Host, r: &Ref, limit: Duration) -> Result<()> {
    if limit.is_zero() || limit > HOUR {
        return Err(Error::Invalid);
    }
    let tx = Transaction::new_unchecked(db, TransactionBehavior::Immediate)?;
    let now = now(host)?;
    let deadline = now
        .checked_add(limit.as_nanos() as i64)
        .ok_or(Error::Invalid)?;
    let changed = tx.execute(
        "UPDATE aws_cfn_custom_callbacks SET deadline=?
        WHERE stack_id=? AND request_id=? AND invocation_id=? AND state=? AND deadline>?",
        params![
            deadline,
            r.stack_id,
            r.request_id,
            r.invocation_id,
            PENDING,
            now
        ],
    )?;
    if changed == 0 {
        return Err(Error::NotPending);
    }
    Ok(tx.commit()?)
}

pub fn inspect(tx: &Transaction<'_>, host: &dyn Host, r: &Ref) -> Result<Record> {
    tx.execute(
        "UPDATE aws_cfn_custom_callbacks SET state=?
        WHERE stack_id=? AND request_id=? AND invocation_id=? AND state=? AND deadline<=?",
        params![
            EXPIRED,
            r.stack_id,
            r.request_id,
            r.invocation_id,
            PENDING,
            now(host)?
        ],
    )?;
    Ok(tx.query_row(
        "SELECT request_type,logical_id,physical_id,deadline,state,response
        FROM aws_cfn_custom_callbacks WHERE stack_id=? AND request_id=? AND invocation_id=?",
        [&r.stack_id, &r.request_id, &r.invocation_id],
        |row| {
            Ok(Record {
                request: Request {
                    reference: r.clone(),
                    request_type: row.get(0)?,
                    logical_id: row.get(1)?,
                    physical_id: row.get(2)?,
                    deadline: row.get(3)?,
                },
                state: row.get(4)?,
                response: row.get(5)?,
            })
        },
    )?)
}

pub fn cancel(tx: &Transaction<'_>, host: &dyn Host, r: &Ref) -> Result<()> {
    let changed = tx.execute(
        "UPDATE aws_cfn_custom_callbacks SET state=CASE WHEN deadline<=? THEN ? ELSE ? END
        WHERE stack_id=? AND request_id=? AND invocation_id=? AND state=?",
        params![
            now(host)?,
            EXPIRED,
            CANCELLED,
            r.stack_id,
            r.request_id,
            r.invocation_id,
            PENDING
        ],
    )?;
    if changed == 0 {
        return Err(Error::NotPending);
    }
    Ok(())
}
pub fn retire(tx: &Transaction<'_>, r: &Ref) -> Result<()> {
    let changed = tx.execute(
        "DELETE FROM aws_cfn_custom_callbacks
        WHERE stack_id=? AND request_id=? AND invocation_id=? AND state<>?",
        params![r.stack_id, r.request_id, r.invocation_id, PENDING],
    )?;
    if changed == 0 {
        return Err(Error::NotTerminal);
    }
    Ok(())
}
