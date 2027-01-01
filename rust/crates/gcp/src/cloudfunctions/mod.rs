//! Cloud Functions v2.
use http::{Request, Response};
use rusqlite::Connection;
use serde_json::Value;

pub mod store;

pub fn owns(path: &str) -> bool {
    path.starts_with("/cloudfunctions/")
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(None)
}

pub fn handle(
    _call: &crate::jobs::Call<'_>,
    _subject: &str,
    _request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    crate::front::plain(Err(crate::front::unserved("Not ported yet.")), "")
}
