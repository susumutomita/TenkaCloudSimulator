//! Cloud Tasks v2.
use crate::jobs::{Bell, Next, Worker};
use http::{Request, Response};
use rusqlite::Connection;
use serde_json::Value;
use tenka_sim_core::Host;
pub mod store;

pub static WORKER_BELL: Bell = Bell::new();
pub static WORKER: Worker = Worker {
    name: "Cloud Tasks",
    bell: &WORKER_BELL,
    step: |_| Ok(Next::Bell),
};

pub fn owns(path: &str) -> bool {
    path.starts_with("/cloudtasks/v2/")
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
