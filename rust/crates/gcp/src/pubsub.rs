//! Local Pub/Sub v1 pull subscriptions. The caller supplies the authenticated
//! principal and the request relative to the GCP provider mount.
use crate::rest::{Api, Checked, Request as RestRequest};
use base64::{
    Engine as Base64Engine,
    engine::general_purpose::{STANDARD, STANDARD_NO_PAD, URL_SAFE_NO_PAD},
};
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::{
    OWNER, PROJECT,
    pubsub::*,
    rest::{Method, Project},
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
pub use waiting::Engine;

#[derive(Debug, Clone, Copy)]
struct Error(u16, &'static str);
type Result<T> = std::result::Result<T, Error>;
const INVALID: Error = Error(400, "INVALID_ARGUMENT");
const CONFLICT: Error = Error(409, "ALREADY_EXISTS");
const MISSING: Error = Error(404, "NOT_FOUND");
const FULL: Error = Error(429, "RESOURCE_EXHAUSTED");
const INTERNAL: Error = Error(500, "INTERNAL");
const UNSERVED: Error = Error(501, "UNIMPLEMENTED");
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        INTERNAL
    }
}
fn one(n: usize) -> Result<()> {
    if n == 1 { Ok(()) } else { Err(INTERNAL) }
}

pub const PREFIX: &str = "/pubsub/v1/";
const CONTROL: usize = 64 << 10;
fn api() -> Api<'static> {
    let methods = [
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
        let query: &[&str] = if permission.ends_with(".list") {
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
            project: PROJECT,
            owner: OWNER,
            locations: &[],
        },
    }
}
pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    actor: &str,
    req: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    attempt(db, host, actor, req, None)
}
#[derive(Clone)]
struct WakePulls;

fn attempt(
    db: &mut Connection,
    host: &dyn Host,
    actor: &str,
    req: &Request<Vec<u8>>,
    wait: Option<&mut Option<std::time::Duration>>,
) -> Response<Vec<u8>> {
    let mut response = Response::builder().header("content-type", "application/json");
    let api = api();
    let mut types = req.headers().get_all("content-type").iter();
    let is_json = types.next().is_some_and(|ty| {
        ty.to_str().is_ok_and(|s| {
            s.split(';')
                .next()
                .unwrap_or("")
                .trim()
                .eq_ignore_ascii_case("application/json")
                && tenka_sim_wire::local::form_media_type(ty.as_bytes()).is_some()
        })
    }) && types.next().is_none();
    let request = RestRequest {
        method: req.method().as_str(),
        escaped_path: req.uri().path(),
        raw_query: req.uri().query().unwrap_or_default(),
        body: req.body(),
        is_json,
    };
    let checked = api.check(Some(actor), request);
    if let Some(permission) = checked.as_ref().err().and_then(|e| e.permission) {
        response = response.header("X-Simulator-GCP-Permission", permission);
    }
    let result = checked.map_err(|e| Error(e.code, e.status));
    let result = result.and_then(|q| {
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
        let forwarded = settle(&tx, now)?;
        let answer = serve(&tx, host, &q, now, wait)?;
        tx.commit()?;
        if forwarded || answer.get("error").is_some() {
            response.extensions_mut().unwrap().insert(WakePulls);
        }
        Ok(answer)
    });
    let (code, body) = match result {
        Ok(doc) if doc.get("error").is_some() => (400, doc),
        Ok(doc) => (200, doc),
        Err(Error(code, status)) => (
            code,
            json!({"error":{"code":code,"status":status,"message":status}}),
        ),
    };
    response
        .status(code)
        .body(body.to_string().into_bytes())
        .unwrap()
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
            [PROJECT, id],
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
        return Err(INVALID);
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
            [PROJECT, id],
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
        [PROJECT],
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
    for id in stmt.query_map([PROJECT], |r| r.get::<_, String>(0))? {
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
             AND s.after<gcp_pubsub_messages.seq)",[PROJECT])?;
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
fn list(tx: &Transaction<'_>, q: &Checked<'_>, collection: &str) -> Result<Value> {
    let size = match q.query.get("pageSize").map(String::as_str) {
        None | Some("") => 100,
        Some(text) => match text.parse::<i32>().map_err(|_| INVALID)? {
            0 => 100,
            n if n > 0 => n.min(100) as usize,
            _ => return Err(INVALID),
        },
    };
    let mut after = String::new();
    if let Some(token) = q.query.get("pageToken").filter(|s| !s.is_empty()) {
        let raw = URL_SAFE_NO_PAD.decode(token).map_err(|_| INVALID)?;
        after = std::str::from_utf8(&raw)
            .map_err(|_| INVALID)?
            .strip_prefix(&format!("{collection}\n"))
            .ok_or(INVALID)?
            .into();
    }
    let mut stmt = tx.prepare(&format!(
        "SELECT id FROM gcp_pubsub_{collection} WHERE project=? ORDER BY id"
    ))?;
    let mut items = Vec::new();
    let mut reply = json!({});
    for id in stmt.query_map([PROJECT], |r| r.get::<_, String>(0))? {
        let id = id?;
        let name = resource(collection, &id);
        if name <= after {
            continue;
        }
        if items.len() == size {
            reply["nextPageToken"] =
                json!(URL_SAFE_NO_PAD.encode(format!("{collection}\n{after}")));
            break;
        }
        items.push(describe(tx, collection, &id)?);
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
    wait: Option<&mut Option<std::time::Duration>>,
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
        return list(tx, q, collection);
    };
    match q.key() {
        "PATCH subscriptions/*" => policy::patch(tx, q, id, now),
        "PUT snapshots/*" => snapshots::create(tx, q, id, now),
        "GET snapshots/*" | "GET topics/*" | "GET subscriptions/*" => describe(tx, collection, id),
        "DELETE snapshots/*" | "DELETE topics/*" | "DELETE subscriptions/*" => {
            if tx.execute(
                &format!("DELETE FROM gcp_pubsub_{collection} WHERE project=? AND id=?"),
                [PROJECT, id],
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
                return Err(INVALID);
            }
            let (exists, count): (bool, i64) = tx.query_row(
                &format!(
                    "SELECT coalesce(max(id=?),0), count(*)
                           FROM gcp_pubsub_{collection} WHERE project=?"
                ),
                [id, PROJECT],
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
                    [PROJECT, id],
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
            let reply = handle(&mut db, &host, OWNER, &req);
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
            let reply = handle(&mut db, &host, OWNER, &req);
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
    fn waiting_pulls_release_the_database_and_wake_after_commit() {
        use std::{
            sync::{
                Arc, Mutex,
                atomic::{AtomicBool, Ordering},
            },
            task::{Context, Poll, Wake, Waker},
        };
        struct Signal(AtomicBool);
        impl Wake for Signal {
            fn wake(self: Arc<Self>) {
                self.0.store(true, Ordering::SeqCst)
            }
        }
        let host = Fixture {
            now: Cell::new(1_800_000_000_120),
            counter: Cell::new(0),
        };
        let db = Arc::new(Mutex::new(database()));
        let engine = Engine::new(db.clone());
        let req = |method: &str, path: &str, body: Value| {
            Request::builder()
                .method(method)
                .uri(format!("{PREFIX}projects/{PROJECT}/{path}"))
                .header("content-type", "application/json")
                .body(body.to_string().into_bytes())
                .unwrap()
        };
        let immediate = |r: &Request<Vec<u8>>| {
            let mut request = Box::pin(engine.handle(&host, OWNER, r));
            let Poll::Ready(response) = request
                .as_mut()
                .poll(&mut Context::from_waker(Waker::noop()))
            else {
                panic!("unexpected wait")
            };
            assert_eq!(response.status(), 200);
            serde_json::from_slice::<Value>(response.body()).unwrap()
        };
        immediate(&req("PUT", "topics/jobs", json!({})));
        immediate(&req(
            "PUT",
            "subscriptions/reader",
            json!({"topic":resource("topics","jobs")}),
        ));
        let request = req(
            "POST",
            "subscriptions/reader:pull",
            json!({"maxMessages":1}),
        );
        let signal = Arc::new(Signal(AtomicBool::new(false)));
        let waker = Waker::from(signal.clone());
        let mut cx = Context::from_waker(&waker);
        let mut pending = (0..32)
            .map(|_| Box::pin(engine.handle(&host, OWNER, &request)))
            .collect::<Vec<_>>();
        for call in &mut pending {
            assert!(call.as_mut().poll(&mut cx).is_pending())
        }
        assert!(db.try_lock().unwrap().is_autocommit());
        assert_eq!(immediate(&request), json!({}));
        pending.clear();
        let mut waiting = Box::pin(engine.handle(&host, OWNER, &request));
        assert!(waiting.as_mut().poll(&mut cx).is_pending());
        immediate(&req(
            "POST",
            "topics/jobs:publish",
            json!({"messages":[{"data":"AQ=="}]}),
        ));
        assert!(signal.0.load(Ordering::SeqCst));
        let Poll::Ready(reply) = waiting.as_mut().poll(&mut cx) else {
            panic!("lost notification")
        };
        let doc: Value = serde_json::from_slice(reply.body()).unwrap();
        assert_eq!(doc["receivedMessages"][0]["message"]["messageId"], "1");
        let mut stop = Box::pin(engine.handle(&host, OWNER, &request));
        assert!(stop.as_mut().poll(&mut cx).is_pending());
        engine.stop();
        assert_eq!(
            stop.as_mut().poll(&mut cx).map(|r| r.into_body()),
            Poll::Ready(b"{}".to_vec())
        );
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
            let r = handle(&mut db, &host, OWNER, &req);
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
            let reply = handle(&mut db, &host, OWNER, &request);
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
