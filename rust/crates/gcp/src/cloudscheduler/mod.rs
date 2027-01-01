//! Cloud Scheduler v1. A job publishes to a topic of the simulated Pub/Sub or
//! sends a request to the App Engine application of the project, at the times of
//! its schedule.
use crate::PROJECT;
use crate::delivery::REGIONS;
use crate::front::{Method, Result, Service, unserved};
use crate::jobs::{Bell, Worker};
use crate::regional::{PAGING, locations};
use crate::rest::Checked;
use http::{Request, Response};
use rusqlite::{Connection, Transaction};
use serde_json::{Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::cloudscheduler as rules;
mod jobs;
mod worker;

/// A request to App Engine can wait for other work of the simulator, so the
/// messages to Pub/Sub have a worker of their own.
static PUBSUB_BELL: Bell = Bell::new();
pub static TO_PUBSUB: Worker = Worker {
    name: "Cloud Scheduler",
    bell: &PUBSUB_BELL,
    step: |work| worker::step(work, jobs::Kind::PubSub),
};
static APP_ENGINE_BELL: Bell = Bell::new();
pub static TO_APP_ENGINE: Worker = Worker {
    name: "Cloud Scheduler",
    bell: &APP_ENGINE_BELL,
    step: |work| worker::step(work, jobs::Kind::AppEngine),
};

const BODY: usize = 160 << 10;

const NO_KEY: &str = "The simulator does not encrypt jobs with a key of Cloud KMS.";
const NO_OPERATION: &str = "No served method of Cloud Scheduler starts a long-running operation.";

#[rustfmt::skip]
const METHODS: &[Method] = &[
    ("GET locations", "projects.locations.list", "cloudscheduler.locations.list", PAGING, 0),
    ("GET locations/*", "projects.locations.get", "cloudscheduler.locations.get", &[], 0),
    ("POST locations/*/jobs", "projects.locations.jobs.create", "cloudscheduler.jobs.create", &[], BODY),
    ("GET locations/*/jobs", "projects.locations.jobs.list", "cloudscheduler.jobs.list", PAGING, 0),
    ("GET locations/*/jobs/*", "projects.locations.jobs.get", "cloudscheduler.jobs.get", &[], 0),
    ("PATCH locations/*/jobs/*", "projects.locations.jobs.patch", "cloudscheduler.jobs.update", &["updateMask"], BODY),
    ("DELETE locations/*/jobs/*", "projects.locations.jobs.delete", "cloudscheduler.jobs.delete", &[], 0),
    ("POST locations/*/jobs/*:pause", "projects.locations.jobs.pause", "cloudscheduler.jobs.pause", &[], BODY),
    ("POST locations/*/jobs/*:resume", "projects.locations.jobs.resume", "cloudscheduler.jobs.enable", &[], BODY),
    ("POST locations/*/jobs/*:run", "projects.locations.jobs.run", "cloudscheduler.jobs.run", &[], BODY),
];

const SERVICE: Service = Service {
    name: "Cloud Scheduler",
    prefix: "/cloudscheduler/v1/",
    locations: REGIONS,
    methods: METHODS,
    unserved: &[
        ("GET locations/*/cmekConfig", NO_KEY),
        ("PATCH locations/*/cmekConfig", NO_KEY),
        ("GET locations/*/operations", NO_OPERATION),
        ("GET locations/*/operations/*", NO_OPERATION),
        ("DELETE locations/*/operations/*", NO_OPERATION),
        ("POST locations/*/operations/*:cancel", NO_OPERATION),
    ],
    valid_id: |_, id| rules::is_job(id),
};

pub fn owns(path: &str) -> bool {
    path.starts_with(SERVICE.prefix)
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "console": true, "project": PROJECT, "locations": REGIONS,
        "endpoint": "/_simulator/providers/gcp/cloudscheduler/v1",
        "reference": "/_simulator/docs/gcp-cloud-scheduler.html",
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
            now: host.unix_millis(),
            call,
        };
        let reply = asked.answer()?;
        tx.commit()?;
        Ok(reply)
    });
    if response.status() == 200 && request.method() != http::Method::GET {
        PUBSUB_BELL.ring();
        APP_ENGINE_BELL.ring();
    }
    response
}

/// A checked request with the state that it may use, and its time.
struct Asked<'a> {
    tx: &'a Transaction<'a>,
    host: &'a dyn Host,
    now: i64,
    call: &'a Checked<'a>,
}

impl Asked<'_> {
    fn answer(&self) -> Result<Value> {
        if let Some(reply) = locations(REGIONS, self.call)? {
            return Ok(reply);
        }
        match self.call.key() {
            "POST locations/*/jobs" => self.create(),
            "GET locations/*/jobs" => self.list(),
            "GET locations/*/jobs/*" => self.get(),
            "PATCH locations/*/jobs/*" => self.patch(),
            "DELETE locations/*/jobs/*" => self.delete(),
            "POST locations/*/jobs/*:pause" => self.pause("PauseJobRequest", true),
            "POST locations/*/jobs/*:resume" => self.pause("ResumeJobRequest", false),
            "POST locations/*/jobs/*:run" => self.run(),
            other => Err(unserved(format!("No answer to {other}."))),
        }
    }
}

#[cfg(test)]
mod tests;
