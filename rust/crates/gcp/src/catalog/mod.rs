//! Google Cloud resource APIs whose contracts come from pinned official
//! discovery documents.
//!
//! One engine serves all of them. Requests are checked against the official
//! schemas, answers are stored resources, and a method outside of the
//! reviewed definitions is refused. Stored resources are configuration
//! metadata: no workload, network or data plane runs, and no call leaves
//! this process.
use http::{Request, Response};
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::catalog as rules;

mod call;
mod describe;
mod hooks;
mod model;
mod operations;
mod read;
mod reference;
mod spec;
mod store;
#[cfg(test)]
mod tests;
mod value;
mod write;

pub use describe::capabilities;

type Result<T> = std::result::Result<T, Failure>;
type Map = serde_json::Map<String, Value>;

/// A google.rpc.Status.
#[derive(Debug)]
struct Failure {
    code: &'static str,
    message: String,
}

fn failure(code: &'static str, message: impl Into<String>) -> Failure {
    Failure {
        code,
        message: message.into(),
    }
}

fn internal() -> Failure {
    failure("INTERNAL", "Simulator catalog state operation failed.")
}

fn invalid(message: impl Into<String>) -> Failure {
    failure("INVALID_ARGUMENT", message)
}

fn missing(message: impl Into<String>) -> Failure {
    failure("NOT_FOUND", message)
}

fn precondition(message: impl Into<String>) -> Failure {
    failure("FAILED_PRECONDITION", message)
}

/// The name of a resource of this project with the ID of the project.
pub(crate) fn normalize(name: &str) -> String {
    rules::normalize(name, &crate::PROJECT, &crate::NUMBER)
}

/// Whether an API has a resource of this collection, for the services that refer to one.
pub(crate) fn exists(
    tx: &rusqlite::Transaction<'_>,
    api: &str,
    collection: &str,
    name: &str,
) -> rusqlite::Result<bool> {
    if !crate::schema::has(tx, "gcp_catalog_resources")? {
        return Ok(false);
    }
    tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_catalog_resources WHERE api=? AND collection=? AND name=?)",
        [api, collection, name],
        |r| r.get(0),
    )
}

/// Whether the first segment of the path names a reviewed API.
pub fn handles(req: &Request<Vec<u8>>) -> bool {
    spec::service(req.uri().path()).is_some()
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    selected: &str,
    console_scoped: bool,
    req: &Request<Vec<u8>>,
) -> Option<Response<Vec<u8>>> {
    let service = spec::service(req.uri().path())?;
    let mut permission = None;
    let subject = if console_scoped { "" } else { selected };
    let result = call::prepare(service, host, subject, req, &mut permission).and_then(|call| {
        let tx = db.transaction()?;
        let answer = call.run(&tx)?;
        tx.commit()?;
        Ok(answer)
    });
    let (status, body) = match result {
        Ok(answer) => (200, answer),
        Err(Failure { code, message }) => {
            let status = rules::http_status(code);
            let error = json!({"code":status,"message":message,"status":code});
            (status, json!({"error":error}))
        }
    };
    let mut reply = Response::builder()
        .status(status)
        .header("Content-Type", "application/json; charset=UTF-8");
    if let Some(permission) = permission {
        reply = reply.header("X-Simulator-GCP-Permission", permission);
    }
    Some(
        reply
            .body(body.to_string().into_bytes())
            .expect("fixed headers"),
    )
}
