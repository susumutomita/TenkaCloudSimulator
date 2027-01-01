//! Data Studio of the project that the operator chose.
use http::{Request, Response};
use rusqlite::Connection;
use serde_json::Value;
use tenka_sim_core::Host;

pub fn owns(path: &str) -> bool {
    path.starts_with("/datastudio/")
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(None)
}

pub fn handle(
    _db: &mut Connection,
    _host: &dyn Host,
    _subject: &str,
    _request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    crate::front::plain(Err(crate::front::unserved("Not ported yet.")), "")
}
