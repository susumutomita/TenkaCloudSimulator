//! Cloud Tasks v2. A queue keeps its tasks and sends each to the App Engine
//! application of the project, again and again until a reply is a success or the
//! retries of the queue end.
use crate::delivery::REGIONS;
use crate::front::{Method, Result, Service, unserved};
use crate::jobs::{Bell, Worker};
use crate::regional::{PAGING, locations};
use crate::rest::Checked;
use crate::{PROJECT, moment};
use http::{Request, Response};
use rusqlite::{Connection, Transaction};
use serde_json::{Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::cloudtasks as rules;
mod queues;
mod tasks;
mod worker;

static BELL: Bell = Bell::new();
pub static WORKER: Worker = Worker {
    name: "Cloud Tasks",
    bell: &BELL,
    step: worker::step,
};

/// The largest body of a task in base64 with its headers, and of a queue.
const TASK: usize = 160 << 10;
const QUEUE: usize = 16 << 10;

const NO_HTTP: &str = "The simulator sends tasks only to the App Engine application of the project, not to an HTTP target.";
const NO_KEY: &str = "The simulator does not encrypt tasks with a key of Cloud KMS.";

#[rustfmt::skip]
const METHODS: &[Method] = &[
    ("GET locations", "projects.locations.list", "cloudtasks.locations.list", PAGING, 0),
    ("GET locations/*", "projects.locations.get", "cloudtasks.locations.get", &[], 0),
    ("POST locations/*/queues", "projects.locations.queues.create", "cloudtasks.queues.create", &[], QUEUE),
    ("GET locations/*/queues", "projects.locations.queues.list", "cloudtasks.queues.list", PAGING, 0),
    ("GET locations/*/queues/*", "projects.locations.queues.get", "cloudtasks.queues.get", &[], 0),
    ("PATCH locations/*/queues/*", "projects.locations.queues.patch", "cloudtasks.queues.update", &["updateMask"], QUEUE),
    ("DELETE locations/*/queues/*", "projects.locations.queues.delete", "cloudtasks.queues.delete", &[], 0),
    ("POST locations/*/queues/*:pause", "projects.locations.queues.pause", "cloudtasks.queues.pause", &[], QUEUE),
    ("POST locations/*/queues/*:resume", "projects.locations.queues.resume", "cloudtasks.queues.resume", &[], QUEUE),
    ("POST locations/*/queues/*:purge", "projects.locations.queues.purge", "cloudtasks.queues.purge", &[], QUEUE),
    ("POST locations/*/queues/*/tasks", "projects.locations.queues.tasks.create", "cloudtasks.tasks.create", &[], TASK),
    ("GET locations/*/queues/*/tasks", "projects.locations.queues.tasks.list", "cloudtasks.tasks.list", &["responseView", "pageSize", "pageToken"], 0),
    ("GET locations/*/queues/*/tasks/*", "projects.locations.queues.tasks.get", "cloudtasks.tasks.get", &["responseView"], 0),
    ("DELETE locations/*/queues/*/tasks/*", "projects.locations.queues.tasks.delete", "cloudtasks.tasks.delete", &[], 0),
    ("POST locations/*/queues/*/tasks/*:run", "projects.locations.queues.tasks.run", "cloudtasks.tasks.run", &[], QUEUE),
];

const SERVICE: Service = Service {
    name: "Cloud Tasks",
    prefix: "/cloudtasks/v2/",
    locations: REGIONS,
    methods: METHODS,
    unserved: &[
        ("POST locations/*/queues/*/tasks:buffer", NO_HTTP),
        ("POST locations/*/queues/*/tasks/*:buffer", NO_HTTP),
        ("GET locations/*/cmekConfig", NO_KEY),
        ("PATCH locations/*/cmekConfig", NO_KEY),
    ],
    valid_id: |collection, id| match collection {
        "tasks" => rules::is_task(id),
        _ => rules::is_queue(id),
    },
};

pub fn owns(path: &str) -> bool {
    path.starts_with(SERVICE.prefix)
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "console": true, "project": PROJECT, "locations": REGIONS,
        "endpoint": "/_simulator/providers/gcp/cloudtasks/v2",
        "reference": "/_simulator/docs/gcp-cloud-tasks.html",
        "methods": SERVICE.ids(),
    })))
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let response = SERVICE.serve(subject, request, |call| {
        let tx = db.transaction()?;
        let asked = Asked {
            tx: &tx,
            host,
            now: host.unix_nanos(),
            call,
        };
        let reply = asked.answer()?;
        tx.commit()?;
        Ok(reply)
    });
    if response.status() == 200 && request.method() != http::Method::GET {
        BELL.ring();
    }
    response
}

/// A checked request with the state that it may use, and its time.
struct Asked<'a> {
    tx: &'a Transaction<'a>,
    host: &'a dyn Host,
    now: i128,
    call: &'a Checked<'a>,
}

impl Asked<'_> {
    fn answer(&self) -> Result<Value> {
        if let Some(reply) = locations(REGIONS, self.call)? {
            return Ok(reply);
        }
        match self.call.key() {
            "POST locations/*/queues" => self.create_queue(),
            "GET locations/*/queues" => self.list_queues(),
            "GET locations/*/queues/*" => self.get_queue(),
            "PATCH locations/*/queues/*" => self.patch_queue(),
            "DELETE locations/*/queues/*" => self.delete_queue(),
            "POST locations/*/queues/*:pause" => self.pause_queue(true),
            "POST locations/*/queues/*:resume" => self.pause_queue(false),
            "POST locations/*/queues/*:purge" => self.purge_queue(),
            "POST locations/*/queues/*/tasks" => self.create_task(),
            "GET locations/*/queues/*/tasks" => self.list_tasks(),
            "GET locations/*/queues/*/tasks/*" => self.get_task(),
            "DELETE locations/*/queues/*/tasks/*" => self.delete_task(),
            "POST locations/*/queues/*/tasks/*:run" => self.run_task(),
            other => Err(unserved(format!("No answer to {other}."))),
        }
    }
    fn now_ms(&self) -> i64 {
        moment::millis(self.now)
    }
}

#[cfg(test)]
mod tests;
