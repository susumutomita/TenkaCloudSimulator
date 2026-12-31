//! Provider-relative catalog handler. Registration is intentionally separate.
use http::{Request, Response};
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_rules::gcp::{
    PROJECT,
    catalog::{self, Action},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

mod dataplex;
mod spec;
pub use spec::capabilities;
mod store;
#[cfg(test)]
mod tests;

type Result<T> = std::result::Result<T, Failure>;
#[derive(Debug)]
struct Failure(u16, &'static str, String);
impl From<rusqlite::Error> for Failure {
    fn from(_: rusqlite::Error) -> Self {
        internal()
    }
}
fn internal() -> Failure {
    Failure(
        500,
        "INTERNAL",
        "Simulator catalog state operation failed.".into(),
    )
}
fn invalid(message: &str) -> Failure {
    Failure(400, "INVALID_ARGUMENT", message.into())
}
fn unsupported() -> Failure {
    Failure(
        501,
        "UNIMPLEMENTED",
        "Catalog method is not implemented by the simulator.".into(),
    )
}

/// Probe before acquiring the simulator's shared connection. Let other
/// handlers see unported methods before the standard GCP 501 fallback.
pub fn handles(req: &Request<Vec<u8>>) -> bool {
    let path = req.uri().path();
    spec::owns(path)
        && !matches!(
            spec::decoded_path(path).and_then(|p| spec::resolve(req, &p).map(|_| ())),
            Err(Failure(501, _, _))
        )
}

pub fn handle(
    db: &mut Connection,
    host: &dyn tenka_sim_core::Host,
    selected: &str,
    console_scoped: bool,
    req: &Request<Vec<u8>>,
) -> Option<Response<Vec<u8>>> {
    let path = req.uri().path();
    if !spec::owns(path) {
        return None;
    }
    let mut permission = None;
    let result = (|| {
        let decoded = spec::decoded_path(path)?;
        let op = spec::resolve(req, &decoded)?;
        if selected.is_empty() {
            return Err(Failure(
                401,
                "UNAUTHENTICATED",
                "Request had invalid authentication credentials.".into(),
            ));
        }
        let name = format!(
            "{}.{}",
            op.collection["Permission"].as_str().ok_or_else(internal)?,
            op.action.permission()
        );
        permission = Some(name.clone());
        if !catalog::authorized(selected, console_scoped, op.project) {
            return Err(Failure(
                403,
                "PERMISSION_DENIED",
                format!(
                    "Permission '{name}' denied on resource '{}' (or it may not exist).",
                    op.resource
                ),
            ));
        }
        let input = op.input(req)?;
        let stamp =
            OffsetDateTime::from_unix_timestamp_nanos(i128::from(host.unix_millis()) * 1_000_000)
                .map_err(|_| internal())?
                .format(&Rfc3339)
                .map_err(|_| internal())?;
        let tx = db.transaction()?;
        let dry =
            op.api == "dataplex" && input.query.get("validateOnly").is_some_and(|v| v == "true");
        let mut answer = store::run(&tx, &op, input, &stamp, host, dry)?;
        if op.api == "dataplex" {
            answer = dataplex::history::complete(&tx, host, &op, answer, dry)?;
        }
        tx.commit()?;
        Ok(answer)
    })();
    let (code, body) = match result {
        Ok(v) => (200, v),
        Err(Failure(code, status, message)) => (
            code,
            json!({"error":{"code":code,"status":status,"message":message}}),
        ),
    };
    let mut reply = Response::builder()
        .status(code)
        .header("Content-Type", "application/json; charset=UTF-8");
    if let Some(p) = permission {
        reply = reply.header("X-Simulator-GCP-Permission", p)
    }
    Some(
        reply
            .body(body.to_string().into_bytes())
            .expect("fixed headers"),
    )
}
