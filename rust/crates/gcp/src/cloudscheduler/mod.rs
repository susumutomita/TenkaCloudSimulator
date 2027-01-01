//! Cloud Scheduler v1.
use crate::jobs::{Bell, Next, Worker};
use http::{Request, Response};
use rusqlite::Connection;
use serde_json::Value;
use tenka_sim_core::Host;
pub mod store;

pub static TO_PUBSUB_BELL: Bell = Bell::new();
pub static TO_PUBSUB: Worker = Worker {
    name: "Cloud Scheduler",
    bell: &TO_PUBSUB_BELL,
    step: |_| Ok(Next::Bell),
};

pub static TO_APP_ENGINE_BELL: Bell = Bell::new();
pub static TO_APP_ENGINE: Worker = Worker {
    name: "Cloud Scheduler",
    bell: &TO_APP_ENGINE_BELL,
    step: |_| Ok(Next::Bell),
};

pub fn owns(path: &str) -> bool {
    path.starts_with("/cloudscheduler/v1/")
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
