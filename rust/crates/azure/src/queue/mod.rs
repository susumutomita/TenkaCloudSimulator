//! Azure Queue Storage for the configured local owner: the account of the
//! configuration and the ones that the resource catalog made.
pub mod accounts;
mod body;
mod store;

use crate::OWNER;
use crate::storage::{
    Error, HEADER, INTERNAL, Input, MISSING, QUERY, Reply, Result, UNSUPPORTED, because, bound,
    empty, escape, options, plain, refuse,
};
use accounts::NAME;
use http::{HeaderValue, Response};
use rusqlite::{Connection, Transaction};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use store::{Message, now, stamp};
use tenka_sim_core::Host;
use tenka_sim_rules::azure::{ACCOUNT, ENV, account_name, queue::*};

const VERSION: &str = "2023-11-03";
const OPERATIONS: [&str; 8] = [
    "CreateQueue",
    "DeleteQueue",
    "PutMessage",
    "GetMessages",
    "PeekMessages",
    "UpdateMessage",
    "DeleteMessage",
    "ClearMessages",
];
/// The rows belong to another account or owner than the configured ones.
const DRIFT: Error = because(500, "InternalError", "InternalError");
const REQUIRED: Error = refuse(400, "MissingRequiredQueryParameter");

pub fn capabilities() -> Value {
    json!({
        "service": "Queue Storage", "account": ACCOUNT, "apiVersion": VERSION,
        "endpoint": format!("/_simulator/providers/azure-queue/{ACCOUNT}"),
        "operations": OPERATIONS,
        "authorization": "Local configured account owner only; not Azure RBAC",
        "unsupported": ["Azure credentials/Entra/SharedKey/SAS", "queue metadata", "list queues"]
    })
}

/// What the console page of the queues needs.
pub fn console() -> Value {
    json!({
        "console": true, "account": ACCOUNT, "apiVersion": VERSION,
        "endpoint": format!("/_simulator/providers/azure-queue/{ACCOUNT}"),
        "reference": "/_simulator/docs/azure-queue.html",
        "operations": OPERATIONS
    })
}

pub fn handle(db: &mut Connection, host: &dyn Host, actor: &str, r: &Input) -> Reply {
    let mut out = serve(db, host, actor, r).unwrap_or_else(|error| {
        let text = match error.status {
            500 if error.text.is_empty() => "Local storage operation failed",
            _ => error.message(),
        };
        xml(
            error.status,
            &format!(
                "<Error><Code>{}</Code><Message>{text}</Message></Error>",
                error.code
            ),
        )
    });
    out.headers_mut()
        .insert("x-ms-version", HeaderValue::from_static(VERSION));
    out
}

fn xml(status: u16, body: &str) -> Reply {
    let mut out = empty(status);
    out.headers_mut().insert(
        http::header::CONTENT_TYPE,
        HeaderValue::from_static("application/xml"),
    );
    *out.body_mut() = format!("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n{body}").into_bytes();
    out
}

/// The operation and the options that it may have.
enum Operation<'a> {
    Create,
    Delete,
    Clear,
    Put,
    Get,
    Update(&'a str),
    Remove(&'a str),
}
use Operation::*;

impl<'a> Operation<'a> {
    fn read(method: &str, rest: &'a [String]) -> Result<(Self, &'static [&'static str])> {
        Ok(match (rest, method) {
            ([], "PUT") => (Create, &[]),
            ([], "DELETE") => (Delete, &[]),
            ([_], "DELETE") => (Clear, &[]),
            ([_], "POST") => (Put, &["visibilitytimeout", "messagettl"]),
            ([_], "GET") => (Get, &["peekonly", "numofmessages", "visibilitytimeout"]),
            ([_, id], "PUT") => (Update(id), &["popreceipt", "visibilitytimeout"]),
            ([_, id], "DELETE") => (Remove(id), &["popreceipt"]),
            _ => return Err(UNSUPPORTED),
        })
    }
}

/// The checks come before the storage is read, in a fixed order, so that a
/// request with one fault always gets the same answer.
fn serve(db: &mut Connection, host: &dyn Host, actor: &str, r: &Input) -> Result<Reply> {
    if actor != OWNER {
        return Err(refuse(403, "AuthorizationFailure"));
    }
    let headers = r.headers();
    if headers
        .get("x-ms-version")
        .is_none_or(|v| v.as_bytes() != VERSION.as_bytes())
    {
        return Err(HEADER);
    }
    let declared = headers
        .get(http::header::CONTENT_LENGTH)
        .and_then(|v| v.to_str().ok()?.parse::<u64>().ok());
    if declared.is_some_and(|size| size > MAX_REQUEST as u64) {
        return Err(refuse(413, "RequestBodyTooLarge"));
    }
    if headers
        .keys()
        .any(|name| name.as_str().starts_with("x-ms-meta-"))
    {
        return Err(UNSUPPORTED);
    }
    let path = plain(r.uri().path(), false).ok_or(QUERY)?;
    let parts = path
        .strip_prefix('/')
        .unwrap_or(&path)
        .split('/')
        .map(str::to_owned)
        .collect::<Vec<_>>();
    let (account, name, rest) = match parts.as_slice() {
        [account, name, rest @ ..] if rest.len() < 3 && account_name(account) => {
            (account, name, rest)
        }
        _ => return Err(MISSING),
    };
    if !queue_name(name) {
        return Err(NAME);
    }
    if rest.first().is_some_and(|part| part != "messages") {
        return Err(UNSUPPORTED);
    }
    let given = options(r.uri().query().unwrap_or_default()).ok_or(QUERY)?;
    let (operation, allowed) = Operation::read(r.method().as_str(), rest)?;
    let mut values = Values::new();
    for (key, mut all) in given {
        if !allowed.contains(&key.as_str()) {
            return Err(UNSUPPORTED);
        }
        let (1, Some(value)) = (all.len(), all.pop()) else {
            return Err(QUERY);
        };
        values.insert(key, value);
    }
    let text = match operation {
        Put => body::text(r.body(), false)?,
        Update(_) => body::text(r.body(), true)?,
        // Without a declared size, the limit counts for an unread body too.
        _ if r.body().len() > MAX_REQUEST => return Err(refuse(413, "RequestBodyTooLarge")),
        _ => None,
    };
    let tx = db.transaction()?;
    if !bound(&tx, "azure_queue_scope")? {
        return Err(DRIFT);
    }
    let queue = if account == ACCOUNT {
        name.to_owned()
    } else {
        // The accounts of both services are the same rows.
        let known: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM azure_blob_accounts WHERE environment=? AND account=? AND owner=?)",
            [ENV, account, OWNER.get()],
            |r| r.get(0),
        )?;
        if !known {
            return Err(MISSING);
        }
        accounts::scoped(account, name)
    };
    let reply = execute(&tx, host, &queue, operation, &values, text)?;
    tx.commit()?;
    Ok(reply)
}

type Values = BTreeMap<String, String>;

fn number(values: &Values, key: &str, default: i64, min: i64, max: i64) -> Result<i64> {
    values.get(key).map_or(Ok(default), |value| {
        value
            .parse()
            .ok()
            .filter(|n| (min..=max).contains(n))
            .ok_or(QUERY)
    })
}

fn execute(
    tx: &Transaction<'_>,
    host: &dyn Host,
    queue: &str,
    operation: Operation<'_>,
    values: &Values,
    text: Option<String>,
) -> Result<Reply> {
    if matches!(operation, Create) {
        return Ok(empty(if store::create(tx, queue)? { 201 } else { 204 }));
    }
    if !store::exists(tx, queue)? {
        return Err(refuse(404, "QueueNotFound"));
    }
    if matches!(operation, Delete) {
        store::delete(tx, queue)?;
        return Ok(empty(204));
    }
    let now = now(host);
    // A new text counts against the limits of the whole account, so the
    // expired messages of every queue go first.
    store::expire(tx, text.is_none().then_some(queue), now)?;
    match operation {
        Create | Delete => Err(INTERNAL),
        Clear => {
            store::clear(tx, queue)?;
            Ok(empty(204))
        }
        Put => put(tx, host, queue, values, text.unwrap_or_default(), now),
        Get => get(tx, host, queue, values, now),
        Remove(id) => {
            open(tx, queue, id, values, now)?.delete(tx, queue)?;
            Ok(empty(204))
        }
        Update(id) => {
            let mut message = open(tx, queue, id, values, now)?;
            if !values.contains_key("visibilitytimeout") {
                return Err(REQUIRED);
            }
            message.visible = now + number(values, "visibilitytimeout", 0, 0, WEEK)?;
            if message.visible > message.expires {
                return Err(QUERY);
            }
            if let Some(text) = text {
                store::budget(tx, Some(&message.text), &text)?;
                message.text = text;
            }
            message.renew(host)?;
            message.update(tx, queue)?;
            Response::builder()
                .status(204)
                .header("x-ms-popreceipt", message.receipt)
                .header("x-ms-time-next-visible", stamp(message.visible)?)
                .body(vec![])
                .map_err(|_| INTERNAL)
        }
    }
}

fn open(tx: &Transaction<'_>, queue: &str, id: &str, values: &Values, now: i64) -> Result<Message> {
    let receipt = values
        .get("popreceipt")
        .filter(|receipt| !receipt.is_empty())
        .ok_or(REQUIRED)?;
    Message::open(tx, queue, id, receipt, now)
}

fn put(
    tx: &Transaction<'_>,
    host: &dyn Host,
    queue: &str,
    values: &Values,
    text: String,
    now: i64,
) -> Result<Reply> {
    let ttl = number(values, "messagettl", WEEK, -1, WEEK)?;
    let delay = number(values, "visibilitytimeout", 0, 0, WEEK)?;
    let expires = expiration(now, ttl, delay).ok_or(QUERY)?;
    store::budget(tx, None, &text)?;
    let message = Message::new(host, text, now, expires, now + delay)?;
    message.insert(tx, queue)?;
    list(201, &[message], false, true)
}

fn get(
    tx: &Transaction<'_>,
    host: &dyn Host,
    queue: &str,
    values: &Values,
    now: i64,
) -> Result<Reply> {
    let peek = match values.get("peekonly").map(String::as_str) {
        None => false,
        Some("true") if !values.contains_key("visibilitytimeout") => true,
        Some(_) => return Err(QUERY),
    };
    let count = number(values, "numofmessages", 1, 1, 32)?;
    let delay = number(values, "visibilitytimeout", 30, 1, WEEK)?;
    let mut messages = Message::visible(tx, queue, now, count)?;
    if !peek {
        for message in &mut messages {
            message.dequeues = message.dequeues.checked_add(1).ok_or(INTERNAL)?;
            message.visible = now + delay;
            message.renew(host)?;
            message.update(tx, queue)?;
        }
    }
    list(200, &messages, true, !peek)
}

/// The sender already has the text, and a peek gives no receipt.
fn list(status: u16, messages: &[Message], text: bool, receipt: bool) -> Result<Reply> {
    let mut out = String::from("<QueueMessagesList>");
    for m in messages {
        out.push_str(&format!(
            "<QueueMessage><MessageId>{}</MessageId><InsertionTime>{}</InsertionTime><ExpirationTime>{}</ExpirationTime>",
            escape(&m.id),
            stamp(m.inserted)?,
            stamp(m.expires)?
        ));
        if receipt {
            out.push_str(&format!(
                "<PopReceipt>{}</PopReceipt><TimeNextVisible>{}</TimeNextVisible>",
                escape(&m.receipt),
                stamp(m.visible)?
            ));
        }
        if text {
            out.push_str(&format!(
                "<MessageText>{}</MessageText><DequeueCount>{}</DequeueCount>",
                escape(&m.text),
                m.dequeues
            ));
        }
        out.push_str("</QueueMessage>");
    }
    out.push_str("</QueueMessagesList>");
    Ok(xml(status, &out))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::storage::testing::fixture;

    #[test]
    fn message_update_rotates_receipt_without_dequeuing() {
        let mut send = fixture(VERSION, "application/xml", handle);
        send("PUT", "jobs", "", None, 201);
        let body = "<QueueMessage><MessageText>one</MessageText></QueueMessage>";
        send("POST", "jobs/messages", body, None, 201);
        let read = send("GET", "jobs/messages", "", None, 200);
        let xml = String::from_utf8(read.into_body()).unwrap();
        let field = |key: &str| {
            let (_, rest) = xml.split_once(&format!("<{key}>")).unwrap();
            rest.split_once("</").unwrap().0
        };
        let base = format!("jobs/messages/{}?popreceipt=", field("MessageId"));
        let old = format!("{base}{}", field("PopReceipt"));
        let updated = send(
            "PUT",
            &format!("{old}&visibilitytimeout=0"),
            &body.replace("one", "two"),
            None,
            204,
        );
        send("DELETE", &old, "", None, 400);
        let peek = send("GET", "jobs/messages?peekonly=true", "", None, 200);
        let xml = std::str::from_utf8(peek.body()).unwrap();
        assert!(
            xml.contains("<DequeueCount>1</DequeueCount>")
                && xml.contains("<MessageText>two</MessageText>")
        );
        let receipt = updated.headers()["x-ms-popreceipt"].to_str().unwrap();
        send("DELETE", &format!("{base}{receipt}"), "", None, 204);
    }

    #[test]
    fn a_body_over_the_limit_changes_nothing() {
        let mut send = fixture(VERSION, "application/xml", handle);
        let long = "x".repeat(MAX_REQUEST + 1);
        send("PUT", "jobs", &long, None, 413);
        send("GET", "jobs/messages", "", None, 404);
        send("PUT", "jobs", &long[1..], None, 201);
        for (method, path) in [
            ("GET", "jobs/messages"),
            ("DELETE", "jobs/messages"),
            ("DELETE", "jobs"),
        ] {
            send(method, path, &long, None, 413);
        }
        send("GET", "jobs/messages", "", None, 200);
    }
}
