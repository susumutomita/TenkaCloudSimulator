//! What Queue and Table share besides the account: the table of a service that
//! names the account, and their refusals.
use super::*;
use crate::OWNER;
use rusqlite::Transaction;
use tenka_sim_core::Host;
use tenka_sim_rules::azure::{ACCOUNT, ENV};

pub(crate) const HEADER: Error = refuse(400, "InvalidHeaderValue");
pub(crate) const UNSUPPORTED: Error = refuse(501, "NotImplemented");
pub(crate) const QUOTA: Error = refuse(409, "QuotaExceeded");
pub(crate) const MISSING: Error = refuse(404, "ResourceNotFound");
pub(crate) fn empty(code: u16) -> Reply {
    Response::builder().status(code).body(vec![]).unwrap()
}
/// Whether the table that binds the state of a service names the account.
pub(crate) fn bound(tx: &Transaction<'_>, scope: &str) -> Result<bool> {
    Ok(tx.query_row(
        &format!(
            "SELECT EXISTS(SELECT 1 FROM {scope}
             WHERE singleton=1 AND account=? AND environment=? AND owner=?)"
        ),
        [ACCOUNT, ENV, OWNER.get()],
        |row| row.get(0),
    )?)
}
pub(crate) fn uuid(host: &dyn Host) -> Result<String> {
    let mut b = [0; 16];
    host.random(&mut b).map_err(|_| INTERNAL)?;
    b[6] = (b[6] & 15) | 64;
    b[8] = (b[8] & 63) | 128;
    Ok(format!(
        "{:08x}-{:04x}-{:04x}-{:04x}-{:012x}",
        u32::from_be_bytes(b[..4].try_into().unwrap()),
        u16::from_be_bytes([b[4], b[5]]),
        u16::from_be_bytes([b[6], b[7]]),
        u16::from_be_bytes([b[8], b[9]]),
        u128::from_be_bytes(b) & 0xffffffffffff
    ))
}
