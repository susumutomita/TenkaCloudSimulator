//! App Engine: a part of the Admin API v1, and the local address of the
//! deployed applications, which run as Python 3.12 WSGI applications in the
//! contained CPython. Nothing of this is Google IAM, and no request leaves the
//! simulator.
mod admin;
mod apps;
mod appspot;
mod deploy;
mod firewall;
pub mod internal;
mod model;
mod serve;
mod services;
mod store;
mod target;
mod versions;

use crate::front::{self, Result, unserved};
use crate::jobs::{Bell, Next, Worker};
use crate::{PROJECT, rest};
use admin::{Call, Members};
use http::{Request, Response};
use model::MODEL;
use rusqlite::Connection;
use serde_json::{Value, json};
use std::sync::{
    Mutex,
    atomic::{AtomicBool, Ordering},
};
use store::State;
use tenka_sim_core::Host;
use tenka_sim_python::Native;
use tenka_sim_rules::gcp::appengine::locations::LOCATIONS;

/// Where the applications are, before the name of a host.
const APPSPOT: &str = "/_simulator/providers/gcp/appspot/";

/// Starts the interpreter after a new version, so that the first request to the
/// version does not wait for it.
pub static WORKER: Worker = Worker {
    name: "App Engine",
    bell: &DEPLOYED,
    step: |work| {
        if NEW.swap(false, Ordering::AcqRel) {
            (work.python)();
        }
        Ok(Next::Bell)
    },
};
static DEPLOYED: Bell = Bell::new();
static NEW: AtomicBool = AtomicBool::new(false);

/// Whether a path below the provider is one of this service.
pub fn owns(path: &str) -> bool {
    let first = path.trim_start_matches('/').split('/').next();
    matches!(first, Some("appengine" | "appspot"))
}

/// Answers a request. The state is not locked while an application runs.
pub fn handle<'a>(
    db: &Mutex<Connection>,
    host: &dyn Host,
    python: &(dyn Fn() -> Option<&'a Native> + 'a),
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let state = State { db, host };
    if request.uri().path().starts_with("/appspot") {
        return appspot::handle(state, python, subject, request);
    }
    match answer(state, subject, request) {
        Ok(body) => rest::reply(200, &body),
        Err(front::Fault::Refused(refusal)) => rest::refused(&refusal),
        Err(front::Fault::Internal(_)) => rest::error(
            500,
            "INTERNAL",
            "Simulator App Engine state operation failed.",
        ),
    }
}

fn answer(state: State<'_>, subject: &str, request: &Request<Vec<u8>>) -> Result<Value> {
    let call = &Call::admit(subject, request)?;
    let document = call.document(request)?;
    let body: Members<'_> = admin::object(&document).ok_or("the body was checked")?;
    match call.method {
        "apps.create" => apps::create(state, call, body),
        "apps.get" => apps::get(state, call),
        "apps.patch" => apps::patch(state, call, body),
        "apps.locations.list" => apps::locations(call),
        "apps.locations.get" => apps::get_location(call),
        "apps.operations.list" => apps::operations(state, call),
        "apps.operations.get" => apps::get_operation(state, call),
        "apps.services.list" => services::list(state, call),
        "apps.services.get" => services::get(state, call),
        "apps.services.patch" => services::patch(state, call, body),
        "apps.services.delete" => services::delete(state, call),
        "apps.services.versions.create" => versions::create(state, call, body).inspect(|_| {
            NEW.store(true, Ordering::Release);
            DEPLOYED.ring();
        }),
        "apps.services.versions.list" => versions::list(state, call),
        "apps.services.versions.get" => versions::get(state, call),
        "apps.services.versions.patch" => versions::patch(state, call, body),
        "apps.services.versions.delete" => versions::delete(state, call),
        "apps.firewall.ingressRules.create" => firewall::create(state, body),
        "apps.firewall.ingressRules.list" => firewall::list(state, call),
        "apps.firewall.ingressRules.get" => firewall::get(state, call),
        "apps.firewall.ingressRules.patch" => firewall::patch(state, call, body),
        "apps.firewall.ingressRules.delete" => firewall::delete(state, call),
        "apps.firewall.ingressRules.batchUpdate" => firewall::batch_update(state, body),
        other => Err(unserved(format!(
            "Method appengine.{other} is not implemented by the simulator."
        ))),
    }
}

const BOUNDS: &[&str] = &[
    "Methods follow the official App Engine Admin API v1 paths; long-running operations complete synchronously and stay readable through apps.operations.get/list.",
    "Only the configured project owner may call a method; this is not Google IAM. The application cannot be deleted, as in App Engine.",
    "Versions run python312 in the standard environment only. Deployment copies Python sources from Cloud Storage objects of the configured project (deployment.zip or deployment.files); main.py must define the WSGI callable app.",
    "Requests reach versions through the stored traffic split (IP, COOKIE or RANDOM) and firewall at /_simulator/providers/gcp/appspot/<hostname>/; each request runs once in a fresh sandbox with a 10 second deadline and no network.",
];

pub fn capabilities() -> Value {
    let locations: Vec<Value> = LOCATIONS
        .iter()
        .map(|l| {
            json!({"locationId":l.id,"regionId":l.region_id,"region":l.region,
                "displayName":l.display})
        })
        .collect();
    json!({"service":"App Engine","api":"appengine.v1","project":PROJECT.get(),
        "endpoint":"/_simulator/providers/gcp/appengine/",
        "methods":MODEL.methods.keys().collect::<Vec<_>>(),"officialMethods":MODEL.routes.len(),
        "dataPlane":format!("{APPSPOT}{{hostname}}/"),"runtimes":["python312"],
        "environments":["standard"],"locations":locations,
        "requestTimeoutSeconds":serve::LIMIT.as_secs(),"requestBodyBytes":64 << 10,
        "deploymentSources":"deployment.zip or deployment.files of Cloud Storage objects in the configured project",
        "reference":"/_simulator/docs/gcp-appengine.html","bounds":BOUNDS,
        "authorization":"Admin API: local configured project owner only; not Google IAM. Data plane: any authenticated local session, then the App Engine firewall"})
}
