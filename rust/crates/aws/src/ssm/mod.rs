//! Standalone SSM dispatch. Only the retained guest backend owns the session
//! table. A standalone request must never create a shell, token or session row.
use crate::{
    sdk::{Session, Verified},
    shared::Principal,
};
use http::{Request, Response};
use rusqlite::Connection;
use tenka_sim_core::Host;
use tenka_sim_rules::{
    parameters::{Failure, Result},
    ssm as rules,
};

#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod channel;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod commands;
pub mod documents;
pub mod inventory;
#[cfg(not(target_family = "wasm"))]
pub mod keys;
pub mod parameters;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod sessions;
pub mod state;

pub(crate) fn error(failure: Failure) -> Response<Vec<u8>> {
    parameters::wire::error(failure)
}

pub(crate) fn caller<'a>(
    db: &Connection,
    host: &dyn Host,
    principal: Principal<'a>,
    req: &Request<Vec<u8>>,
) -> Result<&'a Session> {
    // The ingress only inserts Verified for a signed SDK request. Browser
    // handoffs can carry a live role too, but have no independent SDK proof.
    let proof = req.extensions().get::<Verified>().and_then(Verified::role);
    let participant = match principal {
        Principal::Live(session, None)
            if proof.is_some_and(|s| {
                s.user_id() == session.user_id() && s.owner_ref() == session.owner_ref()
            }) =>
        {
            Some(session)
        }
        _ => None,
    };
    let current = participant.filter(|s| s.snapshot(db).is_some());
    rules::participant(current.map(Session::expires), host.unix_millis())?;
    current.ok_or_else(Failure::internal)
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    key: Option<&[u8; 32]>,
    principal: Principal<'_>,
    req: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let target = req
        .headers()
        .get("x-amz-target")
        .map_or(&[][..], |v| v.as_bytes());
    if matches!(
        target,
        b"AmazonSSM.PutInventory" | b"AmazonSSM.ListInventoryEntries"
    ) {
        return crate::inventory::handle(db, host, principal, req);
    }
    if let Some(op) = rules::Native::parse(target) {
        return error(op.standalone(caller(db, host, principal, req).map(Session::user_id)));
    }
    parameters::handle(db, host, key, principal, req)
}
