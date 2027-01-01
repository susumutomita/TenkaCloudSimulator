//! Azure Blob Storage for the configured local owner: the account of the
//! configuration and the ones that the resource catalog made.
pub mod accounts;
mod list;
mod request;
mod store;
mod structured;

use crate::OWNER;
use crate::storage::{Error, INTERNAL, Input, Reply, Result, because, escape};
use base64::{Engine, engine::general_purpose::STANDARD};
use http::{HeaderValue, Response, header as names, response::Builder};
use request::{Admitted, Operation, Refused, conditions, header, text};
use rusqlite::Connection;
use serde_json::{Value, json};
use std::sync::atomic::{AtomicU64, Ordering};
use store::{Account, Blob, Entity, md5, stamp};
use tenka_sim_core::Host;
use tenka_sim_rules::azure::{ACCOUNT, blob as rules};

const OPERATIONS: [&str; 9] = [
    "CreateContainer",
    "ListContainers",
    "GetContainerProperties",
    "DeleteContainer",
    "PutBlob",
    "GetBlob",
    "GetBlobProperties",
    "ListBlobs",
    "DeleteBlob",
];
const DENIED: Error = because(
    403,
    "AuthorizationPermissionMismatch",
    "The actor is not authorized for this operation.",
);

pub fn capabilities() -> Value {
    json!({
        "service": "Blob Storage", "account": ACCOUNT, "apiVersion": request::VERSION,
        "endpoint": format!("/_simulator/providers/azure/{ACCOUNT}"),
        "operations": OPERATIONS,
        "authorization": "Local configured account owner only; not Azure RBAC",
        "unsupported": ["Azure credentials/Entra/SharedKey/SAS", "block staging/commit", "asynchronous container deletion"]
    })
}

/// The actor is the identity that the host has authenticated.
pub fn handle(db: &mut Connection, host: &dyn Host, actor: &str, r: &Input) -> Reply {
    static REQUESTS: AtomicU64 = AtomicU64::new(0);
    let head = r.method() == http::Method::HEAD;
    if actor.trim().is_empty() || actor.len() > 256 {
        return refusal(
            because(
                DENIED.status,
                DENIED.code,
                "Trusted Azure actor binding is required.",
            ),
            head,
        );
    }
    let mut frame = Frame {
        version: request::VERSION,
        id: None,
    };
    let mut reply =
        serve(db, host, actor, r, &mut frame).unwrap_or_else(|error| refusal(error, head));
    let headers = reply.headers_mut();
    headers.insert("x-ms-version", HeaderValue::from_static(frame.version));
    let number = REQUESTS.fetch_add(1, Ordering::Relaxed) + 1;
    if let Ok(value) = HeaderValue::from_str(&format!("{number:016x}")) {
        headers.insert("x-ms-request-id", value);
    }
    if let Some(Ok(value)) = frame.id.map(HeaderValue::from_str) {
        headers.insert("x-ms-client-request-id", value);
    }
    reply
}

/// What every answer carries, also a refusal.
struct Frame<'a> {
    version: &'static str,
    id: Option<&'a str>,
}

fn refusal(error: Error, head: bool) -> Reply {
    let out = Response::builder()
        .status(error.status)
        .header("x-ms-error-code", error.code);
    let message = match error.status {
        500 => "The local Azure Blob operation failed.",
        _ => error.message(),
    };
    let body = format!(
        "<Error><Code>{}</Code><Message>{}</Message></Error>",
        error.code,
        escape(message)
    );
    out.header(names::CONTENT_TYPE, "application/xml")
        .header(names::CONTENT_LENGTH, body.len())
        .body(if head { vec![] } else { body.into_bytes() })
        .expect("constant headers")
}

fn serve<'a>(
    db: &mut Connection,
    host: &dyn Host,
    actor: &str,
    r: &'a Input,
    frame: &mut Frame<'a>,
) -> Result<Reply> {
    let admitted = Admitted::read(r).map_err(|Refused(error, id)| {
        frame.id = id;
        error
    })?;
    frame.id = admitted.id;
    let owner = || {
        if actor == OWNER { Ok(()) } else { Err(DENIED) }
    };
    let tx = db.transaction()?;
    let target = &admitted.target;
    let account = Account::at(&tx, &target.account);
    if target.account != ACCOUNT {
        // Only the owner learns whether an account exists.
        owner()?;
        account.cursor_key()?.ok_or(because(
            404,
            "ResourceNotFound",
            "Configured synthetic account not found.",
        ))?;
    }
    let conditions = conditions(r)?;
    let structured = admitted.structured()?;
    if structured {
        frame.version = request::STRUCTURED;
    }
    let (operation, fields) = admitted.call(&conditions)?;
    let enter = || {
        owner()?;
        account.cursor_key()?.ok_or(INTERNAL)
    };
    let container = target.container.as_str();
    let Some(name) = target.blob.as_deref() else {
        let reply = match operation {
            Operation::ListBlobs | Operation::ListContainers => {
                let listing = admitted.listing()?;
                let body = listing.xml(&account, &enter()?)?;
                Response::builder()
                    .header(names::CONTENT_TYPE, "application/xml")
                    .header(names::CONTENT_LENGTH, body.len())
                    .body(body.into_bytes())
                    .map_err(|_| INTERNAL)?
            }
            Operation::CreateContainer => {
                enter()?;
                let new = account.create_container(host, container, &fields)?;
                empty(201, &new, None)?
            }
            Operation::DeleteContainer => {
                enter()?;
                empty(202, &account.remove_container(container)?, None)?
            }
            _ => {
                enter()?;
                empty(200, &account.parent(container)?, None)?
            }
        };
        tx.commit()?;
        return Ok(reply);
    };
    let upload = if operation == Operation::PutBlob {
        Some(upload(r)?)
    } else {
        None
    };
    enter()?;
    let download = rules::Headers {
        range: selector(r, "range"),
        native_range: selector(r, "x-ms-range"),
        md5: selector(r, "x-ms-range-get-content-md5"),
        crc64: selector(r, "x-ms-range-get-content-crc64"),
    }
    .admit()?;
    account.parent(container)?;
    let old = account.blob(container, name)?;
    // A reader gets bytes only while they are what was written.
    let data = match &old {
        Some(blob) if operation == Operation::GetBlob => account.body(container, blob)?,
        _ => vec![],
    };
    if old.is_none() && upload.is_none() {
        return Err(rules::NO_BLOB.into());
    }
    let read = matches!(operation, Operation::GetBlob | Operation::GetBlobProperties);
    let current = old.as_ref().map(|blob| rules::Revision {
        etag: &blob.entity.etag,
        modified: blob.entity.modified,
    });
    if let Err(refused) = conditions.check(current, read) {
        return match &old {
            Some(blob) if refused == rules::NOT_MODIFIED => {
                let mut reply = empty(304, &blob.entity, Some(&blob.md5))?;
                reply
                    .headers_mut()
                    .insert("x-ms-error-code", HeaderValue::from_static(refused.code));
                Ok(reply)
            }
            _ => Err(refused.into()),
        };
    }
    let reply = match (upload, old) {
        (Some(upload), old) => {
            let media = upload
                .media
                .filter(|media| rules::content_type(media))
                .ok_or_else(|| header("Invalid content type."))?;
            let new = Blob {
                entity: Entity::new(host, name, &fields)?,
                media: media.to_owned(),
                md5: upload.md5,
                length: r.body().len() as i64,
            };
            account.put_blob(container, &new, r.body(), old.as_ref())?;
            empty(201, &new.entity, Some(&new.md5))?
        }
        (None, Some(blob)) if operation == Operation::DeleteBlob => {
            account.remove_blob(container, name)?;
            empty(202, &blob.entity, Some(&blob.md5))?
        }
        (None, Some(blob)) if operation == Operation::GetBlob => {
            selected(&blob, &data, &download, structured)?
        }
        (None, Some(blob)) => media(entity(200, &blob.entity, Some(&blob.md5))?, &blob)
            .header(names::CONTENT_LENGTH, blob.length)
            .body(vec![])
            .map_err(|_| INTERNAL)?,
        (None, None) => return Err(rules::NO_BLOB.into()),
    };
    tx.commit()?;
    Ok(reply)
}

struct Upload<'a> {
    media: Option<&'a str>,
    md5: String,
}

fn upload(r: &Input) -> Result<Upload<'_>> {
    if text(r, "x-ms-blob-type") != "BlockBlob" {
        return Err(because(
            400,
            "InvalidBlobType",
            "Only BlockBlob is supported.",
        ));
    }
    let first = |names: [&'static str; 2]| {
        names
            .into_iter()
            .map(|name| text(r, name))
            .find(|value| !value.is_empty())
    };
    // A parameter may hold any bytes here. What is stored has to be text, and
    // that is refused only after the conditions.
    let media = ["x-ms-blob-content-type", "content-type"]
        .into_iter()
        .filter_map(|name| r.headers().get(name))
        .map(|value| value.as_bytes())
        .find(|value| !value.is_empty())
        .unwrap_or(b"application/octet-stream");
    if tenka_sim_wire::local::content_type(&String::from_utf8_lossy(media)).is_none() {
        return Err(header("Invalid blob content type."));
    }
    let md5 = md5(r.body());
    if first(["x-ms-blob-content-md5", "content-md5"]).is_some_and(|sent| sent != md5) {
        return Err(because(
            400,
            "Md5Mismatch",
            "The content hash does not match the body.",
        ));
    }
    Ok(Upload {
        media: std::str::from_utf8(media).ok(),
        md5,
    })
}

fn selector<'a>(r: &'a Input, name: &str) -> Option<&'a str> {
    r.headers().contains_key(name).then(|| text(r, name))
}

/// The headers that name a revision.
fn entity(status: u16, entity: &Entity, md5: Option<&str>) -> Result<Builder> {
    let mut out = Response::builder()
        .status(status)
        .header(names::ETAG, &entity.etag)
        .header(names::LAST_MODIFIED, stamp(entity.modified)?);
    if let Some(md5) = md5 {
        out = out.header("content-md5", md5);
    }
    for (name, value) in &entity.metadata {
        out = out.header(format!("x-ms-meta-{name}"), value);
    }
    Ok(out)
}

fn empty(status: u16, item: &Entity, md5: Option<&str>) -> Result<Reply> {
    entity(status, item, md5)?
        .body(vec![])
        .map_err(|_| INTERNAL)
}

/// A browser never runs or shows what somebody has stored.
fn media(out: Builder, blob: &Blob) -> Builder {
    out.header(names::CONTENT_TYPE, blob.media.as_bytes())
        .header(names::CONTENT_DISPOSITION, "attachment")
        .header(
            names::CONTENT_SECURITY_POLICY,
            "default-src 'none'; sandbox; frame-ancestors 'none'",
        )
        .header(names::X_CONTENT_TYPE_OPTIONS, "nosniff")
        .header("x-ms-blob-type", "BlockBlob")
        .header(names::ACCEPT_RANGES, "bytes")
}

/// The whole blob or a part of it. Content-MD5 always covers the bytes of the
/// body, so a part and a structured message leave out the one of the blob.
fn selected(
    blob: &Blob,
    data: &[u8],
    download: &rules::Admitted<'_>,
    structured: bool,
) -> Result<Reply> {
    let (bytes, out) = match download.select(data)? {
        rules::Download::Full(bytes) => {
            let sum = (!structured).then_some(blob.md5.as_str());
            (bytes, entity(200, &blob.entity, sum)?)
        }
        rules::Download::Partial {
            first,
            bytes,
            checksum,
        } => {
            let last = first + bytes.len() - 1;
            let sum = (checksum == rules::Checksum::Md5).then(|| md5(bytes));
            let mut out = entity(206, &blob.entity, sum.as_deref())?
                .header("x-ms-blob-content-md5", &blob.md5)
                .header(
                    names::CONTENT_RANGE,
                    format!("bytes {first}-{last}/{}", data.len()),
                );
            if checksum == rules::Checksum::Crc64 {
                let sum = STANDARD.encode(structured::crc64(bytes));
                out = out.header("x-ms-content-crc64", sum);
            }
            (bytes, out)
        }
    };
    let out = media(out, blob);
    if !structured {
        return out
            .header(names::CONTENT_LENGTH, bytes.len())
            .body(bytes.to_vec())
            .map_err(|_| INTERNAL);
    }
    let wire = structured::message(bytes)?;
    out.header(request::STRUCTURED_BODY, request::MARKER)
        .header("x-ms-structured-content-length", bytes.len())
        .header(names::CONTENT_LENGTH, wire.len())
        .body(wire)
        .map_err(|_| INTERNAL)
}
