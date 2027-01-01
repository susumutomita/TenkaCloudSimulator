//! AWS Support uses the selected exercise identity and the team database.
mod store;
use http::{Request, Response};
use rusqlite::Connection;
use serde_json::{Value, json};
use std::sync::OnceLock;
use store::{Error, Store};
use tenka_sim_core::{
    Host, id,
    policy::{Decision, Identities},
};
use tenka_sim_rules::aws::support as rules;
use time::OffsetDateTime;

const TARGET: &str = "AWSSupport_20130415.";
const OPERATIONS: [&str; 7] = [
    "AddAttachmentsToSet",
    "AddCommunicationToCase",
    "CreateCase",
    "DescribeAttachment",
    "DescribeCases",
    "DescribeCommunications",
    "ResolveCase",
];
type Input = Request<Vec<u8>>;
type Reply = Response<Vec<u8>>;

pub fn capabilities() -> Value {
    json!({"operations":OPERATIONS,"protocol":"AWS JSON 1.1","region":"us-east-1","scope":"team","console":false,"reference":"/_simulator/docs/support.html","attachmentBytes":65536,"attachmentFilesPerSet":3})
}
pub fn matches(r: &Input) -> bool {
    let h = r.headers();
    h.get_all("x-amz-target")
        .iter()
        .any(|v| v.as_bytes().starts_with(TARGET.as_bytes()))
        || h.get("x-simulator-service").is_some_and(|v| v == "support")
        || h.get("authorization")
            .and_then(|v| v.to_str().ok())
            .and_then(|v| v.split_once("Credential="))
            .and_then(|(_, s)| s.split('/').nth(3))
            == Some("support")
}
fn operation(r: &Input) -> Result<&str, Error> {
    let h = r.headers();
    for name in [
        "content-type",
        "x-amz-target",
        "authorization",
        "x-amz-security-token",
        "x-simulator-service",
        "x-simulator-region",
        "x-simulator-principal",
    ] {
        if h.get_all(name).iter().count() > 1 {
            return Err(Error::Invalid);
        }
    }
    if r.extensions().get::<crate::sdk::Session>().is_some()
        || h.get("x-amz-security-token").is_some_and(|v| !v.is_empty())
    {
        return Err(Error::AccessDeniedException);
    }
    if r.method() != "POST"
        || r.uri().path() != "/"
        || r.uri().query().is_some()
        || h.get("x-simulator-service").is_some_and(|v| v != "support")
        || h.get("x-simulator-region")
            .is_some_and(|v| v != "us-east-1")
        || !h
            .get("content-type")
            .and_then(|v| v.to_str().ok())
            .is_some_and(tenka_sim_rules::logs::media_type)
    {
        return Err(Error::Invalid);
    }
    let signed = h.get("authorization").filter(|v| !v.is_empty());
    if signed.is_some_and(|v| {
        v.to_str()
            .ok()
            .and_then(|v| crate::shared::wire::local_region(v, "support"))
            != Some("us-east-1")
    }) {
        return Err(Error::AccessDeniedException);
    }
    h.get("x-amz-target")
        .and_then(|v| v.to_str().ok())
        .and_then(|v| v.strip_prefix(TARGET))
        .filter(|op| OPERATIONS.contains(op))
        .ok_or(Error::UnknownOperationException)
}
fn refusal(error: &Error) -> &'static str {
    match error {
        Error::CaseIdNotFound => "The requested support case does not exist.",
        Error::CaseCreationLimitExceeded => "The local case limit has been reached.",
        Error::AttachmentSetIdNotFound => "The requested attachment set does not exist.",
        Error::AttachmentSetExpired => "The attachment set has expired.",
        Error::AttachmentSetSizeLimitExceeded => {
            "An attachment set permits three files of at most 64 KiB each."
        }
        Error::AttachmentLimitExceeded => "The local attachment set limit has been reached.",
        Error::AttachmentIdNotFound => "The requested attachment does not exist.",
        _ => "The AWS Support operation could not be completed.",
    }
}
pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    key: &OnceLock<[u8; 32]>,
    author: &str,
    bound: bool,
    r: &Input,
) -> Reply {
    let mut decision = None;
    let result = (|| {
        if bound || author.is_empty() {
            return Err(Error::AccessDeniedException);
        }
        let op = operation(r)?;
        if key.get().is_none() {
            let mut bytes = [0; 32];
            host.random(&mut bytes).map_err(|_| Error::Internal)?;
            let _ = key.set(bytes);
        }
        let now = OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos())
            .map_err(|_| Error::Internal)?;
        let mut store = Store {
            author,
            now,
            paging_key: key.get().ok_or(Error::Internal)?,
            random: &mut || id::random_text(host).map_err(|_| Error::Internal),
        };
        store.run_checked(db, op, r.body(), |tx, action, resource| {
            let snapshot = Identities::snapshot_in(tx, author).map_err(|_| Error::Internal)?;
            let d = snapshot.decision(action, resource);
            decision = Some(d.as_str());
            Ok(d == Decision::Allowed)
        })
    })();
    let mut builder = Response::builder().header("content-type", "application/x-amz-json-1.1");
    if let Some(d) = decision {
        builder = builder.header("x-simulator-iam-decision", d);
    }
    let value = match result {
        Ok(v) => v,
        Err(e) => {
            let (status, code, message) = match e {
                Error::AccessDeniedException => (
                    403,
                    "AccessDeniedException".into(),
                    "An authenticated local caller is required.",
                ),
                Error::UnknownOperationException => (
                    501,
                    "UnknownOperationException".into(),
                    "This AWS Support operation is unsupported.",
                ),
                Error::Internal => (
                    500,
                    "InternalServerError".into(),
                    "The local support operation could not be completed.",
                ),
                Error::Invalid => (
                    400,
                    "ValidationException".into(),
                    "Invalid AWS Support request.",
                ),
                _ => (400, format!("{e:?}"), refusal(&e)),
            };
            builder = builder.status(status).header("x-amzn-errortype", &code);
            json!({"__type":code,"message":message})
        }
    };
    let mut bytes = value.to_string().into_bytes();
    bytes.push(b'\n');
    builder.body(bytes).expect("static support response")
}
