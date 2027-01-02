//! Local Pub/Sub v1 pull subscriptions. The caller supplies the authenticated
//! principal and the request relative to the GCP provider mount.
use crate::rest::{self, Api, Checked};
use crate::{OWNER, PROJECT};
use base64::{
    Engine as Base64Engine,
    engine::general_purpose::{STANDARD, STANDARD_NO_PAD, URL_SAFE_NO_PAD},
};
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::{
    pubsub::*,
    rest::{Method, Project, Refusal},
};
use tenka_sim_wire::google_azure_json::{Protocol, Shape};
mod filter;
use filter::Filter;
mod messages;
mod ordering;
mod policy;
use policy::Policy;
mod snapshots;
mod waiting;
pub use waiting::handle;

#[derive(Debug)]
enum Failure {
    Error(u16, &'static str, &'static str),
    Validation(Refusal<'static>),
}
use Failure::Error;
type Result<T> = std::result::Result<T, Failure>;

impl From<Refusal<'static>> for Failure {
    fn from(reason: Refusal<'static>) -> Self {
        Self::Validation(reason)
    }
}

const INVALID: Failure = Error(
    400,
    "INVALID_ARGUMENT",
    "The request is not valid, or uses a field that the simulator does not support.",
);
const SUBSCRIPTION_NAME: Failure = Error(
    400,
    "INVALID_ARGUMENT",
    "Subscription.name differs from the name in the path.",
);
const CONFLICT: Failure = Error(
    409,
    "ALREADY_EXISTS",
    "The resource already exists or is in use.",
);
const MISSING: Failure = Error(404, "NOT_FOUND", "The requested resource was not found.");
const FULL: Failure = Error(
    429,
    "RESOURCE_EXHAUSTED",
    "The local limit of this exercise is reached.",
);
const INTERNAL: Failure = Error(500, "INTERNAL", "The local operation did not complete.");
const UNSERVED: Failure = Error(
    501,
    "UNIMPLEMENTED",
    "The simulator does not serve this method.",
);
impl From<rusqlite::Error> for Failure {
    fn from(_: rusqlite::Error) -> Self {
        INTERNAL
    }
}
fn one(n: usize) -> Result<()> {
    if n == 1 { Ok(()) } else { Err(INTERNAL) }
}

pub const PREFIX: &str = "/pubsub/v1/";
/// The served methods, with their names in the Google API description.
pub const METHODS: &[&str] = &[
    "projects.snapshots.create",
    "projects.snapshots.delete",
    "projects.snapshots.get",
    "projects.snapshots.list",
    "projects.snapshots.patch",
    "projects.subscriptions.acknowledge",
    "projects.subscriptions.create",
    "projects.subscriptions.delete",
    "projects.subscriptions.get",
    "projects.subscriptions.list",
    "projects.subscriptions.modifyAckDeadline",
    "projects.subscriptions.patch",
    "projects.subscriptions.pull",
    "projects.subscriptions.seek",
    "projects.topics.create",
    "projects.topics.delete",
    "projects.topics.get",
    "projects.topics.list",
    "projects.topics.publish",
    "projects.topics.snapshots.list",
    "projects.topics.subscriptions.list",
];
const CONTROL: usize = 64 << 10;
fn api() -> Api<'static> {
    let methods = [
        ("PATCH snapshots/*", "pubsub.snapshots.update", CONTROL),
        ("PUT snapshots/*", "pubsub.snapshots.create", CONTROL),
        ("GET snapshots/*", "pubsub.snapshots.get", 0),
        ("GET snapshots", "pubsub.snapshots.list", 0),
        ("DELETE snapshots/*", "pubsub.snapshots.delete", 0),
        (
            "POST subscriptions/*:seek",
            "pubsub.subscriptions.consume",
            CONTROL,
        ),
        (
            "POST subscriptions/*:modifyAckDeadline",
            "pubsub.subscriptions.consume",
            512 << 10,
        ),
        ("PUT topics/*", "pubsub.topics.create", CONTROL),
        ("GET topics/*/subscriptions", "pubsub.topics.get", 0),
        ("GET topics/*/snapshots", "pubsub.topics.get", 0),
        ("GET topics/*", "pubsub.topics.get", 0),
        ("GET topics", "pubsub.topics.list", 0),
        ("DELETE topics/*", "pubsub.topics.delete", 0),
        ("POST topics/*:publish", "pubsub.topics.publish", 14 << 20),
        (
            "PUT subscriptions/*",
            "pubsub.subscriptions.create",
            CONTROL,
        ),
        (
            "PATCH subscriptions/*",
            "pubsub.subscriptions.update",
            CONTROL,
        ),
        ("GET subscriptions/*", "pubsub.subscriptions.get", 0),
        ("GET subscriptions", "pubsub.subscriptions.list", 0),
        ("DELETE subscriptions/*", "pubsub.subscriptions.delete", 0),
        (
            "POST subscriptions/*:pull",
            "pubsub.subscriptions.consume",
            CONTROL,
        ),
        (
            "POST subscriptions/*:acknowledge",
            "pubsub.subscriptions.consume",
            512 << 10,
        ),
    ]
    .into_iter()
    .map(|(key, permission, body_limit)| {
        let query: &[&str] = if permission.ends_with(".list")
            || matches!(key, "GET topics/*/subscriptions" | "GET topics/*/snapshots")
        {
            &["pageSize", "pageToken"]
        } else {
            &[]
        };
        (
            key,
            Method {
                permission,
                query,
                body_limit,
            },
        )
    })
    .collect();
    Api {
        prefix: PREFIX,
        methods,
        valid_id,
        unserved: Default::default(),
        config: Project {
            service: "Pub/Sub",
            project: PROJECT.get(),
            owner: OWNER.get(),
            locations: &[],
        },
    }
}
pub fn capabilities() -> Value {
    json!({
        "console": false, "project": PROJECT,
        "endpoint": "/_simulator/providers/gcp/pubsub/v1",
        "methods": METHODS
    })
}

fn failed(failure: Failure) -> Response<Vec<u8>> {
    match failure {
        Error(code, status, text) => rest::error(code, status, text),
        Failure::Validation(reason) => rest::refused(&reason),
    }
}

/// Answer once. A pull that may wait leaves the time to look again in `wait`.
fn attempt(
    db: &mut Connection,
    host: &dyn Host,
    actor: &str,
    req: &Request<Vec<u8>>,
    wait: &mut Option<std::time::Duration>,
) -> Response<Vec<u8>> {
    let api = api();
    let q = match api.admit(actor, req) {
        Ok(q) => q,
        Err(refusal) => return *refusal,
    };
    let result = (|| {
        if !req.uri().path().starts_with(PREFIX)
            || req.uri().path().contains("/projects//")
            || req.uri().path().ends_with(':')
        {
            return Err(INVALID);
        }
        let tx = db.transaction()?;
        let now = host.unix_millis();
        if !(0..=253402300799999 - EXPIRY_MS).contains(&now) {
            return Err(INTERNAL);
        }
        settle(&tx, now)?;
        let answer = serve(&tx, host, &q, now, wait)?;
        tx.commit()?;
        Ok(answer)
    })();
    match result {
        Ok(doc) => rest::reply(if doc.get("error").is_some() { 400 } else { 200 }, &doc),
        Err(Error(409, "ALREADY_EXISTS", _))
            if matches!(
                q.key(),
                "PUT topics/*" | "PUT subscriptions/*" | "PUT snapshots/*"
            ) =>
        {
            rest::error(
                409,
                "ALREADY_EXISTS",
                &format!(
                    "Resource already exists in the project (resource={}).",
                    q.ids[0]
                ),
            )
        }
        Err(refusal @ Error(code @ 404, status @ "NOT_FOUND", _)) => {
            let kind = match q.key() {
                "GET topics/*"
                | "DELETE topics/*"
                | "GET topics/*/subscriptions"
                | "GET topics/*/snapshots" => "topic",
                "GET subscriptions/*" | "DELETE subscriptions/*" => "subscription",
                "GET snapshots/*" | "DELETE snapshots/*" | "PATCH snapshots/*" => "snapshot",
                _ => return failed(refusal),
            };
            rest::error(
                code,
                status,
                &format!(
                    "Resource not found (resource={:.255}). There is no such {kind} in the project.",
                    q.ids[0]
                ),
            )
        }
        Err(refusal) => failed(refusal),
    }
}

fn object(q: &Checked<'_>, fields: &[(&str, Shape<'_>)]) -> Result<Value> {
    let body = if q.body.is_empty() { b"{}" } else { q.body };
    Protocol::Protobuf
        .object(body, "PubSub", fields)
        .map_err(|_| INVALID)
}
fn resource(collection: &str, id: &str) -> String {
    format!("projects/{PROJECT}/{collection}/{id}")
}
fn topic(tx: &Transaction<'_>, id: &str) -> Result<i64> {
    let (seq, raw): (i64, String) = tx
        .query_row(
            "SELECT seq,spec FROM gcp_pubsub_topics WHERE project=? AND id=?",
            [PROJECT.get(), id],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?
        .ok_or(MISSING)?;
    if raw != "{}" {
        return Err(UNSERVED);
    }
    Ok(seq)
}
fn spec(
    seconds: i64,
    retention: i64,
    retain: bool,
    filter: &Filter,
    ordered: bool,
    policy: &Policy,
) -> Value {
    let mut doc = json!({"ackDeadlineSeconds":seconds,"expirationPolicy":{"ttl":"2678400s"},"messageRetentionDuration":format!("{}s",retention/1000)});
    policy.write(&mut doc);
    if !filter.text.is_empty() {
        doc["filter"] = json!(filter.text)
    }
    if ordered {
        doc["enableMessageOrdering"] = json!(true)
    }
    if retain {
        doc["retainAckedMessages"] = json!(true)
    }
    doc
}
// Only canonical whole-second retention periods are currently served.
fn duration(value: &Value) -> Result<i64> {
    let text = value
        .as_str()
        .and_then(|s| s.strip_suffix('s'))
        .ok_or(INVALID)?;
    if !text.bytes().all(|c| c.is_ascii_digit()) {
        return Err(INVALID);
    }
    let seconds = text.parse::<i64>().map_err(|_| INVALID)?;
    if !(600..=EXPIRY_MS / 1000).contains(&seconds) {
        return Err(Error(
            400,
            "INVALID_ARGUMENT",
            "Subscription.messageRetentionDuration must be from 10 minutes to 31 days.",
        ));
    }
    Ok(seconds * 1000)
}
fn active(tx: &Transaction<'_>, id: &str, now: i64) -> Result<Subscription> {
    let s = subscription(tx, id)?;
    tx.execute(
        "UPDATE gcp_pubsub_subscriptions SET expires=?1 WHERE seq=?2 AND ?1-expires>=60000",
        params![now + EXPIRY_MS, s.seq],
    )?;
    Ok(s)
}
struct Subscription {
    id: String,
    policy: Policy,
    seq: i64,
    topic: i64,
    deadline: i64,
    retention: i64,
    retain: bool,
    filter: Filter,
    ordered: bool,
}
fn subscription(tx: &Transaction<'_>, id: &str) -> Result<Subscription> {
    let (seq, topic, raw, detached): (i64, i64, String, bool) = tx
        .query_row(
            "SELECT seq,topic,spec,detached FROM gcp_pubsub_subscriptions WHERE project=? AND id=?",
            [PROJECT.get(), id],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?)),
        )
        .optional()?
        .ok_or(MISSING)?;
    let saved: Value = serde_json::from_str(&raw).map_err(|_| INTERNAL)?;
    let seconds = saved["ackDeadlineSeconds"].as_i64().ok_or(INTERNAL)?;
    let retention = duration(&saved["messageRetentionDuration"]).map_err(|_| UNSERVED)?;
    let retain = saved["retainAckedMessages"] == true;
    let filter =
        Filter::parse(saved["filter"].as_str().unwrap_or_default()).map_err(|_| INTERNAL)?;
    let ordered = saved["enableMessageOrdering"] == true;
    let policy = Policy::parse(&saved).map_err(|_| UNSERVED)?;
    if detached
        || deadline(seconds) != Some(seconds)
        || saved != spec(seconds, retention, retain, &filter, ordered, &policy)
    {
        return Err(UNSERVED);
    }
    Ok(Subscription {
        id: id.into(),
        policy,
        seq,
        topic,
        deadline: seconds,
        retention,
        retain,
        filter,
        ordered,
    })
}

// Fail closed on stored policies for which expiry or delivery rules differ.
fn settle(tx: &Transaction<'_>, now: i64) -> Result<bool> {
    if tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_pubsub_topics WHERE project=?1 AND spec<>'{}')",
        [PROJECT.get()],
        |r| r.get::<_, bool>(0),
    )? {
        return Err(UNSERVED);
    }
    tx.execute(
        "DELETE FROM gcp_pubsub_snapshots WHERE project=? AND expires<=?",
        params![PROJECT, now],
    )?;
    tx.execute(
        "DELETE FROM gcp_pubsub_subscriptions WHERE project=? AND expires>0 AND expires<=?",
        params![PROJECT, now],
    )?;
    let mut stmt = tx.prepare("SELECT id FROM gcp_pubsub_subscriptions WHERE project=?")?;
    for id in stmt.query_map([PROJECT.get()], |r| r.get::<_, String>(0))? {
        let s = subscription(tx, &id?)?;
        let trimmed = tx.execute(
            "DELETE FROM gcp_pubsub_deliveries WHERE subscription=? AND message IN
            (SELECT seq FROM gcp_pubsub_messages WHERE topic=? AND published<?)",
            params![s.seq, s.topic, now - s.retention],
        )?;
        if trimmed > 0 {
            ordering::advance(tx, &s)?;
        }
    }
    collect(tx)?;
    messages::expire(tx, now)
}
fn collect(tx: &Transaction<'_>) -> Result<()> {
    tx.execute("DELETE FROM gcp_pubsub_messages WHERE project=? AND NOT EXISTS
         (SELECT 1 FROM gcp_pubsub_deliveries WHERE message=gcp_pubsub_messages.seq)
         AND NOT EXISTS(SELECT 1 FROM gcp_pubsub_snapshot_messages WHERE message=gcp_pubsub_messages.seq)
         AND NOT EXISTS(SELECT 1 FROM gcp_pubsub_snapshots s WHERE s.topic=gcp_pubsub_messages.topic
             AND s.after<gcp_pubsub_messages.seq)",[PROJECT.get()])?;
    Ok(())
}
fn describe(tx: &Transaction<'_>, collection: &str, id: &str) -> Result<Value> {
    if collection == "snapshots" {
        return snapshots::describe(tx, id);
    }
    let name = resource(collection, id);
    if collection == "topics" {
        topic(tx, id)?;
        return Ok(json!({"name":name,"state":"ACTIVE"}));
    }
    let s = subscription(tx, id)?;
    let parent = tx
        .query_row(
            "SELECT id FROM gcp_pubsub_topics WHERE project=? AND seq=?",
            params![PROJECT, s.topic],
            |r| r.get::<_, String>(0),
        )
        .optional()?;
    let mut doc = spec(
        s.deadline,
        s.retention,
        s.retain,
        &s.filter,
        s.ordered,
        &s.policy,
    );
    doc["topic"] = json!(
        parent
            .map(|id| resource("topics", &id))
            .unwrap_or_else(|| "_deleted-topic_".into())
    );
    doc["name"] = json!(name);
    doc["state"] = json!("ACTIVE");
    doc["pushConfig"] = json!({});
    Ok(doc)
}
fn list(
    tx: &Transaction<'_>,
    q: &Checked<'_>,
    collection: &str,
    parent: Option<i64>,
) -> Result<Value> {
    const SIZE: Failure = Error(
        400,
        "INVALID_ARGUMENT",
        "pageSize must be a whole number that is not negative.",
    );
    const TOKEN: Failure = Error(
        400,
        "INVALID_ARGUMENT",
        "The page token is not one of this list.",
    );
    let size = match q.query.get("pageSize").map(String::as_str) {
        None | Some("") => 100,
        Some(text) => match text.parse::<i32>().map_err(|_| SIZE)? {
            0 => 100,
            n if n > 0 => n.min(100) as usize,
            _ => return Err(SIZE),
        },
    };
    let mut after = String::new();
    if let Some(token) = q.query.get("pageToken").filter(|s| !s.is_empty()) {
        let raw = URL_SAFE_NO_PAD.decode(token).map_err(|_| TOKEN)?;
        after = std::str::from_utf8(&raw)
            .map_err(|_| TOKEN)?
            .strip_prefix(&format!("{collection}\n"))
            .ok_or(TOKEN)?
            .into();
    }
    // Use the topic sequence, not its reusable name. A detached
    // subscription still exists, but no longer belongs to this list.
    let condition = match (parent, collection) {
        (None, _) => "",
        (Some(_), "subscriptions") => " AND topic=?2 AND detached=0",
        (Some(_), "snapshots") => " AND topic=?2",
        _ => return Err(INTERNAL),
    };
    let mut stmt = tx.prepare(&format!(
        "SELECT id FROM gcp_pubsub_{collection} WHERE project=?1{condition} ORDER BY id"
    ))?;
    let mut rows = match parent {
        Some(seq) => stmt.query(params![PROJECT, seq])?,
        None => stmt.query([PROJECT.get()])?,
    };
    let mut items = Vec::new();
    let mut reply = json!({});
    while let Some(row) = rows.next()? {
        let id: String = row.get(0)?;
        let name = resource(collection, &id);
        if name <= after {
            continue;
        }
        if items.len() == size {
            reply["nextPageToken"] =
                json!(URL_SAFE_NO_PAD.encode(format!("{collection}\n{after}")));
            break;
        }
        items.push(if parent.is_some() {
            json!(name)
        } else {
            describe(tx, collection, &id)?
        });
        after = name;
    }
    if !items.is_empty() {
        reply[collection] = Value::Array(items)
    }
    Ok(reply)
}
fn serve(
    tx: &Transaction<'_>,
    host: &dyn Host,
    q: &Checked<'_>,
    now: i64,
    wait: &mut Option<std::time::Duration>,
) -> Result<Value> {
    use Shape::*;
    let collection = match q.key() {
        "GET topics"
        | "PUT topics/*"
        | "GET topics/*"
        | "DELETE topics/*"
        | "POST topics/*:publish" => "topics",
        "GET snapshots" | "GET snapshots/*" | "DELETE snapshots/*" | "PUT snapshots/*" => {
            "snapshots"
        }
        _ => "subscriptions",
    };
    let Some(id) = q.ids.first() else {
        return list(tx, q, collection, None);
    };
    match q.key() {
        "GET topics/*/subscriptions" => list(tx, q, "subscriptions", Some(topic(tx, id)?)),
        "GET topics/*/snapshots" => list(tx, q, "snapshots", Some(topic(tx, id)?)),
        "PATCH snapshots/*" => snapshots::patch(tx, q, id),
        "PATCH subscriptions/*" => policy::patch(tx, q, id, now),
        "PUT snapshots/*" => snapshots::create(tx, q, id, now),
        "GET snapshots/*" | "GET topics/*" | "GET subscriptions/*" => describe(tx, collection, id),
        "DELETE snapshots/*" | "DELETE topics/*" | "DELETE subscriptions/*" => {
            if tx.execute(
                &format!("DELETE FROM gcp_pubsub_{collection} WHERE project=? AND id=?"),
                [PROJECT.get(), id],
            )? == 0
            {
                return Err(MISSING);
            }
            collect(tx)?;
            Ok(json!({}))
        }
        "PUT topics/*" | "PUT subscriptions/*" => {
            let fields: &[(&str, Shape<'_>)] = if collection == "topics" {
                &[("name", Text)]
            } else {
                policy::FIELDS
            };
            let body = object(q, fields)?;
            if body["name"]
                .as_str()
                .is_some_and(|v| !v.is_empty() && v != resource(collection, id))
            {
                return Err(if collection == "topics" {
                    Error(
                        400,
                        "INVALID_ARGUMENT",
                        "Topic.name differs from the name in the path.",
                    )
                } else {
                    SUBSCRIPTION_NAME
                });
            }
            let (exists, count): (bool, i64) = tx.query_row(
                &format!(
                    "SELECT coalesce(max(id=?),0), count(*)
                           FROM gcp_pubsub_{collection} WHERE project=?"
                ),
                [id, PROJECT.get()],
                |r| Ok((r.get(0)?, r.get(1)?)),
            )?;
            if exists {
                return Err(CONFLICT);
            }
            if count >= 100 {
                return Err(FULL);
            }
            if collection == "topics" {
                one(tx.execute(
                    "INSERT INTO gcp_pubsub_topics(project,id,spec) VALUES(?,?,'{}')",
                    [PROJECT.get(), id],
                )?)?;
            } else {
                let parent = body["topic"]
                    .as_str()
                    .and_then(|s| s.strip_prefix(&resource("topics", "")))
                    .filter(|s| valid_id("topics", s))
                    .ok_or(INVALID)?;
                let seq = topic(tx, parent)?;
                let policy = Policy::parse(&body)?;
                let seconds = policy.deadline(&body)?;
                policy.check(tx, seq, None)?;
                if tx.query_row(
                    "SELECT count(*)>=20 FROM gcp_pubsub_subscriptions WHERE topic=?",
                    [seq],
                    |r| r.get::<_, bool>(0),
                )? {
                    return Err(FULL);
                }
                let retention = if body["messageRetentionDuration"].is_null() {
                    RETENTION_MS
                } else {
                    duration(&body["messageRetentionDuration"])?
                };
                let filter = Filter::parse(body["filter"].as_str().unwrap_or_default())?;
                let settings = spec(
                    seconds,
                    retention,
                    body["retainAckedMessages"] == true,
                    &filter,
                    body["enableMessageOrdering"] == true,
                    &policy,
                );
                one(tx.execute(
                    "INSERT INTO gcp_pubsub_subscriptions(project,id,topic,expires,spec)
                    VALUES(?,?,?,?,?)",
                    params![PROJECT, id, seq, now + EXPIRY_MS, settings.to_string()],
                )?)?;
            }
            describe(tx, collection, id)
        }
        "POST topics/*:publish" => messages::publish(tx, q, topic(tx, id)?, now),
        "POST subscriptions/*:pull" => {
            messages::pull(tx, host, q, &active(tx, id, now)?, now, wait)
        }
        "POST subscriptions/*:seek" => snapshots::seek(tx, q, &active(tx, id, now)?, now),
        "POST subscriptions/*:acknowledge" | "POST subscriptions/*:modifyAckDeadline" => {
            messages::answer(tx, q, &active(tx, id, now)?, now)
        }
        _ => Err(UNSERVED),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::{cell::Cell, time::Duration};
    use tenka_sim_core::Task;

    struct Fixture {
        now: Cell<i64>,
        counter: Cell<u8>,
    }
    impl Host for Fixture {
        fn unix_millis(&self) -> i64 {
            self.now.get()
        }
        fn elapsed(&self) -> Duration {
            Duration::from_millis(self.now.get() as u64)
        }
        fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
            self.counter.set(self.counter.get() + 1);
            bytes.fill(self.counter.get());
            Ok(())
        }
        fn sleep(&self, _: Duration) -> Task {
            Box::pin(std::future::pending())
        }
        fn spawn(&self, _: Task) {
            unreachable!()
        }
        fn log(&self, _: &str) {}
    }

    #[test]
    fn snapshot_labels_and_topic_membership_follow_local_state() {
        let mut db = database();
        let host = Fixture {
            now: Cell::new(1_800_000_000_120),
            counter: Cell::new(0),
        };
        let mut call = |method: &str, path: &str, body: Value, status: u16| {
            let request = Request::builder()
                .method(method)
                .uri(format!("{PREFIX}projects/{PROJECT}/{path}"))
                .header("content-type", "application/json")
                .body(if body.is_null() {
                    Vec::new()
                } else {
                    body.to_string().into_bytes()
                })
                .unwrap();
            let response = handle(&mut db, &host, OWNER.get(), &request);
            let value: Value = serde_json::from_slice(response.body()).unwrap();
            assert_eq!(response.status(), status, "{method} {path}: {value}");
            value
        };
        let snap = "snapshots/checkpoint";
        let snapshots = "topics/orders/snapshots";
        let subscriptions = "topics/orders/subscriptions";
        let patch = |labels: Value| json!({"snapshot":{"labels":labels},"updateMask":"labels"});
        // The native schema starts empty.
        for path in [snapshots, subscriptions] {
            assert_eq!(
                call("GET", path, Value::Null, 404)["error"]["message"],
                "Resource not found (resource=orders). There is no such topic in the project."
            );
        }
        call("PATCH", snap, patch(json!({"stage":"new"})), 404);
        let topic = resource("topics", "orders");
        let sub = resource("subscriptions", "orders-a");
        let name = resource("snapshots", "checkpoint");
        // Create parents through the public metadata methods.
        call("PUT", "topics/orders", json!({}), 200);
        call("PUT", "topics/other", json!({}), 200);
        for path in [snapshots, subscriptions] {
            assert_eq!(call("GET", path, Value::Null, 200), json!({}));
        }
        for id in ["orders-b", "orders-a"] {
            call(
                "PUT",
                &format!("subscriptions/{id}"),
                json!({"topic":topic}),
                200,
            );
        }
        let page = call(
            "GET",
            &format!("{subscriptions}?pageSize=1"),
            Value::Null,
            200,
        );
        assert_eq!(page["subscriptions"], json!([sub]));
        let token = page["nextPageToken"].as_str().unwrap();
        assert_eq!(
            call(
                "GET",
                &format!("{subscriptions}?pageToken={token}"),
                Value::Null,
                200
            ),
            json!({"subscriptions":[resource("subscriptions","orders-b")]})
        );
        call(
            "GET",
            &format!("{snapshots}?pageToken={token}"),
            Value::Null,
            400,
        );
        let invalid = |message: &str| json!({"error":{"code":400,"status":"INVALID_ARGUMENT","message":message}});
        let label_error = invalid(
            "A label has at most 63 characters in its key and in its value. They hold lowercase letters, digits, underscores and dashes, and a key begins with a letter.",
        );
        assert_eq!(
            call(
                "PUT",
                snap,
                json!({"subscription":sub,"labels":{"Invalid":"value"}}),
                400
            ),
            label_error
        );
        let too_many: serde_json::Map<String, Value> =
            (0..65).map(|i| (format!("tag{i}"), json!("val"))).collect();
        assert_eq!(
            call(
                "PUT",
                snap,
                json!({"subscription":sub,"labels":too_many}),
                400
            ),
            invalid("A resource has at most 64 labels.")
        );
        let mut doc = call(
            "PUT",
            snap,
            json!({"subscription":sub,"labels":{"stage":"new"}}),
            200,
        );
        assert_eq!(doc["labels"], json!({"stage":"new"}));
        assert_eq!(doc["topic"], topic);
        assert_eq!(
            call("GET", snapshots, Value::Null, 200),
            json!({"snapshots":[name]})
        );
        assert_eq!(
            call("GET", "topics/other/snapshots", Value::Null, 200),
            json!({})
        );
        doc["labels"] = json!({"color":"blue"});
        assert_eq!(call("PATCH", snap, patch(doc["labels"].clone()), 200), doc);
        assert_eq!(
            call(
                "PATCH",
                snap,
                json!({"snapshot":{"topic":topic},"updateMask":"topic"}),
                400
            ),
            invalid("updateMask: topic cannot be changed. The fields that can are labels.")
        );
        assert_eq!(
            call("PATCH", snap, json!({"snapshot":{},"updateMask":""}), 400),
            invalid("updateMask must name the fields to change, at most 32.")
        );
        assert_eq!(
            call("PATCH", snap, patch(json!({"bad":"UPPER"})), 400),
            label_error
        );
        assert_eq!(call("GET", snap, Value::Null, 200), doc);
        assert_eq!(
            call("GET", "snapshots", Value::Null, 200),
            json!({"snapshots":[doc]})
        );
        doc.as_object_mut().unwrap().remove("labels");
        assert_eq!(
            call(
                "PATCH",
                snap,
                json!({"snapshot":{},"updateMask":"labels"}),
                200
            ),
            doc
        );
        assert_eq!(call("GET", snap, Value::Null, 200), doc);
        call("DELETE", "topics/orders", Value::Null, 200);
        call("PUT", "topics/orders", json!({}), 200);
        for path in [snapshots, subscriptions] {
            assert_eq!(call("GET", path, Value::Null, 200), json!({}));
        }
        call("DELETE", snap, Value::Null, 200);
        call("GET", snap, Value::Null, 404);
    }

    #[test]
    fn delete_errors_identify_the_missing_resource() {
        let mut db = database();
        let host = Fixture {
            now: Cell::new(1_800_000_000_120),
            counter: Cell::new(0),
        };
        for kind in ["topic", "subscription", "snapshot"] {
            let req = Request::delete(format!("{PREFIX}projects/{PROJECT}/{kind}s/missing-demo"))
                .body(Vec::new())
                .unwrap();
            let reply = handle(&mut db, &host, OWNER.get(), &req);
            assert_eq!(reply.status(), 404);
            assert_eq!(
                serde_json::from_slice::<Value>(reply.body()).unwrap(),
                json!({"error":{
                    "code":404, "status":"NOT_FOUND",
                    "message":format!("Resource not found (resource=missing-demo). There is no such {kind} in the project.")
                }})
            );
        }
    }

    #[test]
    fn resource_errors_identify_duplicate_names_and_invalid_metadata() {
        let mut db = database();
        let host = Fixture {
            now: Cell::new(1_800_000_000_120),
            counter: Cell::new(0),
        };
        let mut call = |method: &str, path: &str, body: Value, code: u16| {
            let req = Request::builder()
                .method(method)
                .uri(format!("{PREFIX}projects/{PROJECT}/{path}"))
                .header("content-type", "application/json")
                .body(body.to_string().into_bytes())
                .unwrap();
            let reply = handle(&mut db, &host, OWNER.get(), &req);
            let doc = serde_json::from_slice::<Value>(reply.body()).unwrap();
            assert_eq!(reply.status(), code, "{path}: {doc}");
            doc
        };
        let topic = resource("topics", "demo-topic");
        let subscription = resource("subscriptions", "demo-sub");
        for (path, id, body) in [
            ("topics/demo-topic", "demo-topic", json!({})),
            ("subscriptions/demo-sub", "demo-sub", json!({"topic":topic})),
            (
                "snapshots/demo-snapshot",
                "demo-snapshot",
                json!({"subscription":subscription}),
            ),
        ] {
            call("PUT", path, body.clone(), 200);
            assert_eq!(
                call("PUT", path, body, 409),
                json!({"error":{
                    "code":409,"status":"ALREADY_EXISTS",
                    "message":format!("Resource already exists in the project (resource={id}).")
                }})
            );
        }
        let deadline = "Subscription.ackDeadlineSeconds must be from 10 to 600.";
        let mismatch = "Subscription.name differs from the name in the path.";
        for (method, path, body, message) in [
            (
                "PUT",
                "topics/other",
                json!({"name":topic}),
                "Topic.name differs from the name in the path.",
            ),
            (
                "PUT",
                "subscriptions/other",
                json!({"name":subscription,"topic":topic}),
                mismatch,
            ),
            (
                "PUT",
                "subscriptions/other",
                json!({"topic":topic,"ackDeadlineSeconds":9}),
                deadline,
            ),
            (
                "PUT",
                "subscriptions/other",
                json!({"topic":topic,"messageRetentionDuration":"599s"}),
                "Subscription.messageRetentionDuration must be from 10 minutes to 31 days.",
            ),
            (
                "PATCH",
                "subscriptions/demo-sub",
                json!({"updateMask":"ackDeadlineSeconds","subscription":{"ackDeadlineSeconds":601}}),
                deadline,
            ),
            (
                "PATCH",
                "subscriptions/demo-sub",
                json!({"updateMask":"ackDeadlineSeconds","subscription":{"name":resource("subscriptions","other"),"ackDeadlineSeconds":20}}),
                mismatch,
            ),
        ] {
            assert_eq!(
                call(method, path, body, 400),
                json!({"error":{"code":400,"status":"INVALID_ARGUMENT","message":message}})
            );
        }
    }

    #[test]
    fn read_errors_identify_the_resource_or_paging_argument() {
        let mut db = database();
        let host = Fixture {
            now: Cell::new(1_800_000_000_120),
            counter: Cell::new(0),
        };
        for id in ["demo-a", "demo-b"] {
            db.execute(
                "INSERT INTO gcp_pubsub_topics(project,id,spec) VALUES (?,?,'{}')",
                [PROJECT.get(), id],
            )
            .unwrap();
        }
        let mut get = |path: &str, code: u16| {
            let req = Request::get(format!("{PREFIX}projects/{PROJECT}/{path}"))
                .body(Vec::new())
                .unwrap();
            assert_eq!(handle(&mut db, &host, "another", &req).status(), 403);
            let reply = handle(&mut db, &host, OWNER.get(), &req);
            assert_eq!(reply.status(), code, "{path}");
            serde_json::from_slice::<Value>(reply.body()).unwrap()
        };
        let page = get("topics?pageSize=1", 200);
        let token = page["nextPageToken"].as_str().unwrap();
        assert_eq!(
            get(&format!("topics?pageToken={token}"), 200)["topics"][0],
            get("topics/demo-b", 200)
        );
        for kind in ["topic", "subscription", "snapshot"] {
            assert_eq!(
                get(&format!("{kind}s/missing-demo"), 404),
                json!({"error":{"code":404,"status":"NOT_FOUND","message":format!("Resource not found (resource=missing-demo). There is no such {kind} in the project.")}})
            );
            for (param, message) in [
                (
                    "pageSize=-1",
                    "pageSize must be a whole number that is not negative.",
                ),
                (
                    "pageSize=abc",
                    "pageSize must be a whole number that is not negative.",
                ),
                ("pageToken=!", "The page token is not one of this list."),
            ] {
                assert_eq!(
                    get(&format!("{kind}s?{param}"), 400),
                    json!({"error":{"code":400,"status":"INVALID_ARGUMENT","message":message}})
                );
            }
        }
        assert_eq!(
            get(&format!("subscriptions?pageToken={token}"), 400)["error"]["message"],
            "The page token is not one of this list."
        );
        assert_eq!(get("snapshots?pageSize=0", 200), json!({}));
    }

    #[test]
    fn delivery_policies_retry_forward_and_commit_only_current_ids() {
        let mut db = database();
        let host = Fixture {
            now: Cell::new(1800000000120),
            counter: Cell::new(0),
        };
        let mut call = |method: &str, path: &str, body: Value, code: u16| {
            let req = Request::builder()
                .method(method)
                .uri(format!("{PREFIX}projects/{PROJECT}/{path}"))
                .header("content-type", "application/json")
                .body(body.to_string().into_bytes())
                .unwrap();
            assert_eq!(handle(&mut db, &host, "another", &req).status(), 403);
            let reply = handle(&mut db, &host, OWNER.get(), &req);
            assert_eq!(reply.status(), code, "{path}");
            serde_json::from_slice::<Value>(reply.body()).unwrap()
        };

        call("PUT", "topics/jobs", json!({}), 200);
        call("PUT", "topics/dead", json!({}), 200);
        let source = "subscriptions/jobs";
        let dead = resource("topics", "dead");
        call("PUT", "subscriptions/sink", json!({"topic":dead}), 200);
        let created = call(
            "PUT",
            source,
            json!({"topic":resource("topics","jobs"),
 "enableExactlyOnceDelivery":true,"retryPolicy":{"minimumBackoff":"0.250s"},
 "deadLetterPolicy":{"deadLetterTopic":dead}}),
            200,
        );
        assert_eq!(created["ackDeadlineSeconds"], 60);
        assert_eq!(created["deadLetterPolicy"]["maxDeliveryAttempts"], 5);
        for (max, code) in [("0.5s", 200), ("0.1s", 400)] {
            call(
                "PATCH",
                source,
                json!({"updateMask":"retryPolicy.maximumBackoff","subscription":{"retryPolicy":{"maximumBackoff":max}}}),
                code,
            );
        }
        call(
            "POST",
            "topics/jobs:publish",
            json!({"messages":[{"data":"YQ=="},{"data":"Yg=="}]}),
            200,
        );
        let pull = json!({"returnImmediately":true,"maxMessages":2});
        let path = "subscriptions/jobs:pull";
        let first = call("POST", path, pull.clone(), 200);
        let ids = &first["receivedMessages"];
        let ack = "subscriptions/jobs:acknowledge";
        call("POST", ack, json!({"ackIds":[ids[0]["ackId"],"bad"]}), 400);
        call("POST", ack, json!({"ackIds":[ids[0]["ackId"]]}), 200);
        let stale = ids[0]["ackId"].as_str().unwrap();
        let mut current = ids[1].clone();
        for attempt in 1..=5 {
            assert_eq!(current["deliveryAttempt"], attempt);
            let err = call(
                "POST",
                "subscriptions/jobs:modifyAckDeadline",
                json!({"ackIds":[stale,current["ackId"]],"ackDeadlineSeconds":0}),
                400,
            );
            assert_eq!(
                err["error"]["details"][0]["metadata"],
                json!({(stale):"PERMANENT_FAILURE_INVALID_ACK_ID"})
            );
            host.now
                .set(host.now.get() + if attempt == 1 { 249 } else { 499 });
            assert_eq!(call("POST", path, pull.clone(), 200), json!({}));
            host.now.set(host.now.get() + 1);
            if attempt < 5 {
                current = call("POST", path, pull.clone(), 200)["receivedMessages"][0].clone();
            }
        }
        let forwarded = call("POST", "subscriptions/sink:pull", pull, 200);
        let message = &forwarded["receivedMessages"][0]["message"];
        assert_eq!(message["data"], "Yg==");
        assert_eq!(
            message["attributes"]["CloudPubSubDeadLetterSourceDeliveryCount"],
            "5"
        );
        assert_eq!(
            message["attributes"]["CloudPubSubDeadLetterSourceSubscription"],
            "jobs"
        );
    }

    #[test]
    fn fanout_and_lease_changes_are_atomic_and_subscription_local() {
        let mut db = database();
        let host = Fixture {
            now: Cell::new(1800000000120),
            counter: Cell::new(0),
        };
        let mut call = |method: &str, path: &str, body: Value, code: u16| {
            let req = Request::builder()
                .method(method)
                .uri(format!("{PREFIX}projects/{PROJECT}/{path}"))
                .header("content-type", "application/json")
                .body(body.to_string().into_bytes())
                .unwrap();
            assert_eq!(handle(&mut db, &host, "another", &req).status(), 403);
            let reply = handle(&mut db, &host, OWNER.get(), &req);
            assert_eq!(reply.status(), code, "{path}");
            serde_json::from_slice::<Value>(reply.body()).unwrap()
        };
        call("PUT", "topics/jobs", json!({}), 200);
        for sub in ["one", "two"] {
            call(
                "PUT",
                &format!("subscriptions/{sub}"),
                json!({"topic":resource("topics","jobs")}),
                200,
            );
        }
        call(
            "POST",
            "topics/jobs:publish",
            json!({"messages":[{"data":"AQ=="},{}]}),
            400,
        );
        let ids = call(
            "POST",
            "topics/jobs:publish",
            json!({"messages":[{"data":"AQ=="}]}),
            200,
        );
        assert_eq!(ids["messageIds"], json!(["1"]));
        let pull = json!({"maxMessages":1,"returnImmediately":true});
        let first = call("POST", "subscriptions/one:pull", pull.clone(), 200);
        let other = call("POST", "subscriptions/two:pull", pull.clone(), 200);
        let a = &first["receivedMessages"][0];
        let b = &other["receivedMessages"][0];
        assert_eq!(a["message"], b["message"]);
        assert_ne!(a["ackId"], b["ackId"]);
        call(
            "POST",
            "subscriptions/one:acknowledge",
            json!({"ackIds":[a["ackId"],b["ackId"]]}),
            400,
        );
        call(
            "POST",
            "subscriptions/two:acknowledge",
            json!({"ackIds":[b["ackId"]]}),
            200,
        );
        host.now.set(host.now.get() + 10_000);
        assert_eq!(
            call("POST", "subscriptions/two:pull", pull.clone(), 200),
            json!({})
        );
        let redelivery = call("POST", "subscriptions/one:pull", pull, 200);
        let current = &redelivery["receivedMessages"][0];
        assert_eq!(current["message"], a["message"]);
        assert_ne!(current["ackId"], a["ackId"]);
        call(
            "POST",
            "subscriptions/one:acknowledge",
            json!({"ackIds":[current["ackId"]]}),
            200,
        );
        assert_eq!(
            db.query_row("SELECT count(*) FROM gcp_pubsub_messages", [], |r| r
                .get::<_, i64>(0))
                .unwrap(),
            0
        );
    }
    fn handle(
        db: &mut Connection,
        host: &dyn Host,
        actor: &str,
        req: &Request<Vec<u8>>,
    ) -> Response<Vec<u8>> {
        attempt(db, host, actor, req, &mut None)
    }
    fn database() -> Connection {
        let db = Connection::open_in_memory().unwrap();
        db.execute_batch("PRAGMA foreign_keys=ON").unwrap();
        db.execute_batch(include_str!(concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../../generated/schema/default.sql"
        )))
        .unwrap();
        db
    }
    #[test]
    #[allow(clippy::disallowed_methods)] // This test needs the real clock and a second thread.
    fn a_waiting_pull_releases_the_database_and_sees_the_next_message() {
        use std::{
            sync::Mutex,
            time::{Duration, Instant},
        };
        struct Clock(Instant);
        impl Host for Clock {
            fn unix_millis(&self) -> i64 {
                1_800_000_000_120
            }
            fn elapsed(&self) -> Duration {
                self.0.elapsed()
            }
            fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
                bytes.fill(1);
                Ok(())
            }
            fn sleep(&self, _: Duration) -> tenka_sim_core::Task {
                Box::pin(async {})
            }
            fn blocking_sleep(&self, duration: Duration) -> std::result::Result<(), String> {
                std::thread::sleep(duration);
                Ok(())
            }
            fn spawn(&self, _: tenka_sim_core::Task) {}
            fn log(&self, _: &str) {}
        }
        let host = Clock(Instant::now());
        let db = Mutex::new(database());
        let call = |method: &str, path: &str, body: Value| {
            let request = Request::builder()
                .method(method)
                .uri(format!("{PREFIX}projects/{PROJECT}/{path}"))
                .header("content-type", "application/json")
                .body(body.to_string().into_bytes())
                .unwrap();
            let reply = super::handle(&db, &host, OWNER.get(), &request);
            assert_eq!(reply.status(), 200);
            serde_json::from_slice::<Value>(reply.body()).unwrap()
        };
        call("PUT", "topics/jobs", json!({}));
        call(
            "PUT",
            "subscriptions/reader",
            json!({"topic":resource("topics","jobs")}),
        );
        let received = std::thread::scope(|scope| {
            let pull = scope.spawn(|| {
                call(
                    "POST",
                    "subscriptions/reader:pull",
                    json!({"maxMessages":1}),
                )
            });
            std::thread::sleep(Duration::from_millis(120));
            assert!(!pull.is_finished());
            call(
                "POST",
                "topics/jobs:publish",
                json!({"messages":[{"data":"AQ=="}]}),
            );
            pull.join().unwrap()
        });
        assert_eq!(received["receivedMessages"][0]["message"]["messageId"], "1");
    }
    #[test]
    fn snapshot_keeps_backlog_and_new_messages_across_subscription_deletion() {
        let mut db = database();
        let host = Fixture {
            now: Cell::new(1_800_000_000_120),
            counter: Cell::new(0),
        };
        let mut call = |method: &str, path: &str, doc: Value| {
            let req = Request::builder()
                .method(method)
                .uri(format!("{PREFIX}projects/{PROJECT}/{path}"))
                .header("content-type", "application/json")
                .body(if doc.is_null() {
                    vec![]
                } else {
                    doc.to_string().into_bytes()
                })
                .unwrap();
            let r = handle(&mut db, &host, OWNER.get(), &req);
            assert_eq!(r.status(), 200, "{path}");
            serde_json::from_slice::<Value>(r.body()).unwrap()
        };
        let spec = json!({"topic":resource("topics","jobs"),"retainAckedMessages":true});
        call("PUT", "topics/jobs", json!({}));
        call("PUT", "subscriptions/old", spec.clone());
        call(
            "POST",
            "topics/jobs:publish",
            json!({"messages":[{"data":"YQ=="},{"data":"Yg=="}]}),
        );
        let get = json!({"maxMessages":10,"returnImmediately":true});
        let received = call("POST", "subscriptions/old:pull", get.clone());
        call(
            "POST",
            "subscriptions/old:acknowledge",
            json!({"ackIds":[received["receivedMessages"][0]["ackId"]]}),
        );
        let snap = call(
            "PUT",
            "snapshots/checkpoint",
            json!({"subscription":resource("subscriptions","old")}),
        );
        call("DELETE", "subscriptions/old", Value::Null);
        call(
            "POST",
            "topics/jobs:publish",
            json!({"messages":[{"data":"Yw=="}]}),
        );
        call("PUT", "subscriptions/new", spec);
        call(
            "POST",
            "subscriptions/new:seek",
            json!({"snapshot":snap["name"]}),
        );
        call("DELETE", "snapshots/checkpoint", Value::Null);
        let restored = call("POST", "subscriptions/new:pull", get);
        let ids = restored["receivedMessages"]
            .as_array()
            .unwrap()
            .iter()
            .map(|v| v["message"]["messageId"].as_str().unwrap())
            .collect::<Vec<_>>();
        assert_eq!(ids, ["2", "3"]);
    }
    #[test]
    fn ordered_subscription_holds_later_acks_and_replays_only_the_failed_key() {
        let mut db = database();
        let host = Fixture {
            now: Cell::new(1_800_000_000_120),
            counter: Cell::new(0),
        };
        let mut call = |path: &str, body: Value| {
            let method = if path.contains(':') { "POST" } else { "PUT" };
            let request = Request::builder()
                .method(method)
                .uri(format!("{PREFIX}projects/{PROJECT}/{path}"))
                .header("content-type", "application/json")
                .body(body.to_string().into_bytes())
                .unwrap();
            let reply = handle(&mut db, &host, OWNER.get(), &request);
            assert_eq!(reply.status(), 200, "{path}");
            serde_json::from_slice::<Value>(reply.body()).unwrap()
        };
        call("topics/jobs", json!({}));
        call(
            "subscriptions/ordered",
            json!({"topic":resource("topics","jobs"),"filter":"attributes:keep","enableMessageOrdering":true}),
        );
        let message = |key: &str| json!({"attributes":{"keep":"y"},"orderingKey":key});
        call(
            "topics/jobs:publish",
            json!({"messages":[message("k"),{"data":"AA==","orderingKey":"k"},message("k")]}),
        );
        let pull = json!({"maxMessages":10,"returnImmediately":true});
        let first = call("subscriptions/ordered:pull", pull.clone());
        let received = &first["receivedMessages"];
        assert_eq!(received.as_array().unwrap().len(), 2);
        assert_eq!(received[1]["message"]["messageId"], "3");
        call(
            "subscriptions/ordered:acknowledge",
            json!({"ackIds":[received[1]["ackId"]]}),
        );
        for key in ["k", "other"] {
            call("topics/jobs:publish", json!({"messages":[message(key)]}));
        }
        let free = call("subscriptions/ordered:pull", pull.clone());
        assert_eq!(free["receivedMessages"][0]["message"]["messageId"], "5");
        call(
            "subscriptions/ordered:modifyAckDeadline",
            json!({"ackIds":[received[0]["ackId"]],"ackDeadlineSeconds":0}),
        );
        let replay = call("subscriptions/ordered:pull", pull);
        let messages = replay["receivedMessages"].as_array().unwrap();
        let ids = messages
            .iter()
            .map(|m| m["message"]["messageId"].as_str().unwrap())
            .collect::<Vec<_>>();
        assert_eq!(ids, ["1", "3", "4"]);
        assert_ne!(messages[1]["ackId"], received[1]["ackId"]);
        for index in [2usize, 1, 0] {
            call(
                "subscriptions/ordered:acknowledge",
                json!({"ackIds":[messages[index]["ackId"]]}),
            );
        }
        assert_eq!(
            db.query_row("SELECT count(*) FROM gcp_pubsub_deliveries", [], |r| r
                .get::<_, i64>(0))
                .unwrap(),
            1
        );
    }
}
