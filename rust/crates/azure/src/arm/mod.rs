//! Azure Resource Manager resource providers whose contracts come from pinned
//! official specifications.
//!
//! One engine serves all of them. Requests name ARM resource IDs under one
//! synthetic subscription, are checked against the official definitions and
//! are answered in the shape of the official responses. An official operation
//! outside of the reviewed definitions is refused with HTTP 501. Stored
//! resources are configuration metadata: no workload, network or real Azure
//! call runs. The configured local owner is the only authority, not Azure RBAC.
use http::{Request, Response};
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_core::Host;

mod call;
mod deployments;
mod describe;
mod elements;
mod hooks;
mod model;
mod read;
mod records;
mod related;
mod spec;
mod store;
mod template;
#[cfg(test)]
mod tests;
mod value;
mod whatif;
mod write;

pub use describe::capabilities;

/// The external prefix of every path of this provider.
const BASE: &str = "/_simulator/providers/azure-arm";

type Result<T> = std::result::Result<T, Failure>;
type Map = serde_json::Map<String, Value>;
/// A status with the body of the answer, if it has one.
type Answer = (u16, Option<Value>);

/// The error of an ARM answer.
#[derive(Clone, Debug)]
struct Failure {
    status: u16,
    code: Box<str>,
    message: String,
    target: Box<str>,
    details: Vec<Failure>,
    /// The entries of additionalInfo.
    info: Vec<Value>,
}

impl Failure {
    fn body(&self) -> Value {
        let mut out = json!({"code":self.code,"message":self.message});
        if !self.target.is_empty() {
            out["target"] = json!(self.target);
        }
        if !self.details.is_empty() {
            out["details"] = self.details.iter().map(Self::body).collect();
        }
        if !self.info.is_empty() {
            out["additionalInfo"] = json!(self.info);
        }
        out
    }
}

impl From<rusqlite::Error> for Failure {
    fn from(_: rusqlite::Error) -> Self {
        internal()
    }
}

fn fail(status: u16, code: &str, message: impl Into<String>) -> Failure {
    Failure {
        status,
        code: code.into(),
        message: message.into(),
        target: "".into(),
        details: Vec::new(),
        info: Vec::new(),
    }
}

fn internal() -> Failure {
    fail(
        500,
        "InternalServerError",
        "Simulator ARM state operation failed.",
    )
}

/// A request body that does not fit its definition.
fn malformed(message: impl std::fmt::Display) -> Failure {
    refuse(format!(
        "The request content was invalid and could not be deserialized: {message}"
    ))
}

/// A request body that the rules of a resource type refuse.
fn refuse(message: impl Into<String>) -> Failure {
    fail(400, "InvalidRequestContent", message)
}

fn query_refused(message: impl Into<String>) -> Failure {
    fail(400, "InvalidQueryParameterValue", message)
}

/// Serve one request on a path below the provider. The caller opens the
/// database only for a request that got past all other checks.
pub fn handle<'a, E>(
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
    open: impl FnOnce() -> std::result::Result<&'a mut Connection, E>,
) -> std::result::Result<Response<Vec<u8>>, E> {
    let mut operation = None;
    let prepared = call::prepare(host, subject, request, &mut operation);
    let result = match prepared {
        Ok(call) => call.serve(open()?),
        Err(failure) => Err(failure),
    };
    let (status, body, headers) = match result {
        Ok(reply) => reply,
        Err(failure) => (
            failure.status,
            Some(json!({"error":failure.body()})),
            Vec::new(),
        ),
    };
    let mut reply = Response::builder()
        .status(status)
        .header("x-ms-request-id", call::uuid(host).unwrap_or_default());
    if let Some(operation) = operation {
        // Names the official operation, so that a test can prove which one a
        // client reached. It grants nothing.
        reply = reply.header("x-simulator-azure-operation", operation);
    }
    for (name, value) in headers {
        reply = reply.header(name, value);
    }
    let bytes = match body {
        Some(body) => {
            reply = reply.header("content-type", "application/json; charset=utf-8");
            body.to_string().into_bytes()
        }
        None => Vec::new(),
    };
    Ok(reply.body(bytes).expect("valid header values"))
}
