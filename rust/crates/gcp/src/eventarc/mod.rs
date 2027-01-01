//! Eventarc v1.
use crate::jobs::{Bell, Next, Worker};
use http::{Request, Response};
use rusqlite::Connection;
use serde_json::Value;
use tenka_sim_core::Host;

mod triggers;
mod worker;

pub use triggers::{Binding, bind, unbind};
pub use worker::{Event, Outcome};

pub static TO_WORKFLOWS_BELL: Bell = Bell::new();
pub static TO_WORKFLOWS: Worker = Worker {
    name: "Eventarc",
    bell: &TO_WORKFLOWS_BELL,
    step: |_| Ok(Next::Bell),
};

pub static TO_FUNCTIONS_BELL: Bell = Bell::new();
pub static TO_FUNCTIONS: Worker = Worker {
    name: "Eventarc",
    bell: &TO_FUNCTIONS_BELL,
    step: |_| Ok(Next::Bell),
};

pub fn owns(path: &str) -> bool {
    path.starts_with("/eventarc/v1/")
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
