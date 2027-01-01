//! The pull subscriptions of the native Pub/Sub v1 API. A topic really hands
//! every message to its subscriptions, and pulls, deadlines, redelivery,
//! ordering, filters, dead letters and seeks change stored state. There is no
//! background work: a request first brings the state to its own time.
use crate::front::{Fault, Method, Result, Service, exists, list, local_id, missing, one, wrong};
use crate::jobs::{Call, transact};
use crate::message::{Fields, Kind, bytes, decode, merge, nanos, seconds_text};
use crate::{PROJECT, moment, rest};
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Params, Row, Transaction, params};
use serde::{Deserialize, Serialize, de::DeserializeOwned};
use serde_json::{Map, Value, json};
use std::collections::{BTreeMap, BTreeSet};
use std::sync::atomic::{AtomicBool, AtomicI64, AtomicUsize, Ordering};
use std::{sync::Arc, time::Duration};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::pubsub::{self as rules, filter::Filter};

mod deliver;
mod messages;
mod snapshots;
mod subscriptions;
mod topics;
mod waiting;
use messages::Message;
pub use messages::{check_message, publish};
use subscriptions::Subscription;
use topics::Topic;

const PREFIX: &str = "/pubsub/v1/";
const PAGING: &[&str] = &["pageSize", "pageToken"];
const CONTROL: usize = 64 << 10;
/// The most bytes of the messages of a request in base64 with its JSON.
const PUBLISHED: usize = 14 << 20;
const ACKNOWLEDGED: usize = 512 << 10;
const MOST_PAGE: usize = 100;
const MINUTE: i64 = 60_000;
const SCHEMAS: &str = "The simulator checks no message against a schema, so it stores none.";

#[rustfmt::skip]
const METHODS: &[Method] = &[
    ("PUT topics/*", "projects.topics.create", "pubsub.topics.create", &[], CONTROL),
    ("GET topics", "projects.topics.list", "pubsub.topics.list", PAGING, 0),
    ("GET topics/*", "projects.topics.get", "pubsub.topics.get", &[], 0),
    ("PATCH topics/*", "projects.topics.patch", "pubsub.topics.update", &[], CONTROL),
    ("DELETE topics/*", "projects.topics.delete", "pubsub.topics.delete", &[], 0),
    ("POST topics/*:publish", "projects.topics.publish", "pubsub.topics.publish", &[], PUBLISHED),
    ("GET topics/*/subscriptions", "projects.topics.subscriptions.list", "pubsub.topics.get", PAGING, 0),
    ("GET topics/*/snapshots", "projects.topics.snapshots.list", "pubsub.topics.get", PAGING, 0),
    ("PUT subscriptions/*", "projects.subscriptions.create", "pubsub.subscriptions.create", &[], CONTROL),
    ("GET subscriptions", "projects.subscriptions.list", "pubsub.subscriptions.list", PAGING, 0),
    ("GET subscriptions/*", "projects.subscriptions.get", "pubsub.subscriptions.get", &[], 0),
    ("PATCH subscriptions/*", "projects.subscriptions.patch", "pubsub.subscriptions.update", &[], CONTROL),
    ("DELETE subscriptions/*", "projects.subscriptions.delete", "pubsub.subscriptions.delete", &[], 0),
    ("POST subscriptions/*:pull", "projects.subscriptions.pull", "pubsub.subscriptions.consume", &[], CONTROL),
    ("POST subscriptions/*:acknowledge", "projects.subscriptions.acknowledge", "pubsub.subscriptions.consume", &[], ACKNOWLEDGED),
    ("POST subscriptions/*:modifyAckDeadline", "projects.subscriptions.modifyAckDeadline", "pubsub.subscriptions.consume", &[], ACKNOWLEDGED),
    ("POST subscriptions/*:seek", "projects.subscriptions.seek", "pubsub.subscriptions.consume", &[], CONTROL),
    ("POST subscriptions/*:detach", "projects.subscriptions.detach", "pubsub.topics.detachSubscription", &[], 0),
    ("PUT snapshots/*", "projects.snapshots.create", "pubsub.snapshots.create", &[], CONTROL),
    ("GET snapshots", "projects.snapshots.list", "pubsub.snapshots.list", PAGING, 0),
    ("GET snapshots/*", "projects.snapshots.get", "pubsub.snapshots.get", &[], 0),
    ("PATCH snapshots/*", "projects.snapshots.patch", "pubsub.snapshots.update", &[], CONTROL),
    ("DELETE snapshots/*", "projects.snapshots.delete", "pubsub.snapshots.delete", &[], 0),
];

const SERVICE: Service = Service {
    name: "Pub/Sub",
    prefix: PREFIX,
    locations: &[],
    methods: METHODS,
    unserved: &[
        (
            "POST subscriptions/*:modifyPushConfig",
            "The simulator has only pull subscriptions. It sends nothing to an endpoint.",
        ),
        ("PUT schemas/*", SCHEMAS),
        ("POST schemas", SCHEMAS),
        ("GET schemas", SCHEMAS),
        ("GET schemas/*", SCHEMAS),
        ("POST schemas:validate", SCHEMAS),
        ("POST schemas:validateMessage", SCHEMAS),
    ],
    valid_id: rules::valid_id,
};

pub fn owns(path: &str) -> bool {
    path.starts_with(PREFIX)
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "console": true, "project": PROJECT,
        "endpoint": "/_simulator/providers/gcp/pubsub/v1",
        "reference": "/_simulator/docs/gcp-pubsub.html",
        "methods": SERVICE.ids(),
    })))
}

pub fn handle(call: &Call<'_>, subject: &str, request: &Request<Vec<u8>>) -> Response<Vec<u8>> {
    // The caller may be gone while its pull waits.
    let gone = || {
        let closed = request.extensions().get::<Arc<AtomicBool>>();
        closed.is_some_and(|closed| closed.load(Ordering::Acquire))
    };
    let mut late = Vec::new();
    let reply = SERVICE.serve(subject, request, |q| {
        if q.key() == "POST subscriptions/*:pull" {
            return waiting::pull(call, q, &gone);
        }
        State::transact(call, |state| state.answer(q, &mut late))
    });
    if late.is_empty() {
        return reply;
    }
    // What the acknowledgments that were not late did stands.
    let failed: Map<String, Value> = late
        .into_iter()
        .map(|id| (id, "PERMANENT_FAILURE_INVALID_ACK_ID".into()))
        .collect();
    rest::reply(
        400,
        &json!({"error": {
            "code": 400, "status": "INVALID_ARGUMENT",
            "message": "Some acknowledgment IDs in the request were invalid. This could be because the acknowledgment IDs have expired or the acknowledgment IDs were malformed.",
            "details": [{
                "@type": "type.googleapis.com/google.rpc.ErrorInfo",
                "reason": "EXACTLY_ONCE_ACKID_FAILURE",
                "domain": "pubsub.googleapis.com",
                "metadata": failed,
            }],
        }}),
    )
}

/// The stored state of the project at one time, in milliseconds.
struct State<'a> {
    tx: &'a Transaction<'a>,
    now: i64,
}

/// When the last removal of old messages was.
static TRIMMED: AtomicI64 = AtomicI64::new(i64::MIN);

impl<'a> State<'a> {
    /// The state after everything that had to happen until now.
    fn settled(tx: &'a Transaction<'a>, host: &dyn Host, trim: bool) -> Result<Self> {
        let state = Self {
            tx,
            now: host.unix_millis(),
        };
        state.settle(trim)?;
        Ok(state)
    }

    fn transact<T>(call: &Call<'_>, work: impl FnOnce(&State<'_>) -> Result<T>) -> Result<T> {
        // Once a minute is enough: nothing delivers a message that is too old.
        let now = call.host.unix_millis();
        let trim = !(0..MINUTE).contains(&now.saturating_sub(TRIMMED.load(Ordering::Acquire)));
        let done = transact(call.db, |tx| work(&State::settled(tx, call.host, trim)?))?;
        if trim {
            TRIMMED.store(now, Ordering::Release);
        }
        Ok(done)
    }

    fn answer(&self, q: &rest::Checked<'_>, late: &mut Vec<String>) -> Result<Value> {
        let id = q.ids.first().map_or("", String::as_str);
        match q.key() {
            "PUT topics/*" => self.create_topic(id, q.body),
            "GET topics" => self.list_topics(&q.query),
            "GET topics/*" => Ok(self.topic(id)?.shown()),
            "PATCH topics/*" => self.patch_topic(id, q.body),
            "DELETE topics/*" => self.delete_topic(id),
            "POST topics/*:publish" => self.publish_to(id, q.body),
            "GET topics/*/subscriptions" => self.names_of(id, "subscriptions", &q.query),
            "GET topics/*/snapshots" => self.names_of(id, "snapshots", &q.query),
            "PUT subscriptions/*" => self.create_subscription(id, q.body),
            "GET subscriptions" => self.list_subscriptions(&q.query),
            "GET subscriptions/*" => self.subscription(id)?.shown(),
            "PATCH subscriptions/*" => self.patch_subscription(id, q.body),
            "DELETE subscriptions/*" => self.delete_subscription(id),
            "POST subscriptions/*:detach" => self.detach(id),
            "POST subscriptions/*:acknowledge" => self.acknowledge(id, q.body, late),
            "POST subscriptions/*:modifyAckDeadline" => self.change_deadline(id, q.body, late),
            "POST subscriptions/*:seek" => self.seek(id, q.body),
            "PUT snapshots/*" => self.create_snapshot(id, q.body),
            "GET snapshots" => self.list_snapshots(&q.query),
            "GET snapshots/*" => Ok(self.snapshot(id)?.shown()),
            "PATCH snapshots/*" => self.patch_snapshot(id, q.body),
            "DELETE snapshots/*" => self.delete_snapshot(id),
            other => Err(format!("{other} has no answer").into()),
        }
    }

    fn rows<T>(
        &self,
        query: &str,
        values: impl Params,
        read: impl FnMut(&Row<'_>) -> rusqlite::Result<T>,
    ) -> Result<Vec<T>> {
        let mut statement = self.tx.prepare(query)?;
        let rows = statement.query_map(values, read)?;
        Ok(rows.collect::<rusqlite::Result<_>>()?)
    }

    /// Refuses an ID that is taken.
    fn absent(&self, table: &str, id: &str) -> Result<()> {
        let taken: bool = self.tx.query_row(
            &format!("SELECT EXISTS(SELECT 1 FROM gcp_pubsub_{table} WHERE project=? AND id=?)"),
            [PROJECT.get(), id],
            |r| r.get(0),
        )?;
        if taken {
            return Err(exists(format!(
                "Resource already exists in the project (resource={id})."
            )));
        }
        Ok(())
    }

    fn room_for(&self, table: &str, most: usize) -> Result<()> {
        let stored: i64 = self.tx.query_row(
            &format!("SELECT count(*) FROM gcp_pubsub_{table} WHERE project=?"),
            [PROJECT.get()],
            |r| r.get(0),
        )?;
        Ok(rules::another(table, stored as usize, most)?)
    }
}

fn name(collection: &str, id: &str) -> String {
    format!("projects/{PROJECT}/{collection}/{id}")
}

/// The ID that a member of a request names. wanted is the last part of the form.
fn referred<'n>(collection: &str, name: &'n str, member: &str, wanted: &str) -> Result<&'n str> {
    local_id(collection, name)
        .filter(|id| rules::valid_id(collection, id))
        .ok_or_else(|| {
            wrong(format!(
                "{member} must be projects/{PROJECT}/{collection}/{wanted}"
            ))
        })
}

fn absent(collection: &str, id: &str) -> Fault {
    let kind = &collection[..collection.len() - 1];
    missing(format!(
        "Resource not found (resource={id}). There is no such {kind} in the project."
    ))
}

fn stamp(millis: i64) -> String {
    moment::stamp(i128::from(millis) * 1_000_000)
}

/// A stored or checked message as a struct, and a struct as its members.
fn typed<T: DeserializeOwned>(members: Map<String, Value>) -> Result<T> {
    Ok(serde_json::from_value(Value::Object(members))?)
}
fn members(spec: &impl Serialize) -> Result<Map<String, Value>> {
    match serde_json::to_value(spec)? {
        Value::Object(members) => Ok(members),
        _ => Err("a specification is not an object".into()),
    }
}

/// A member that holds a message, empty when it is not given.
fn inner(given: &mut Map<String, Value>, member: &str) -> Map<String, Value> {
    match given.remove(member) {
        Some(Value::Object(members)) => members,
        _ => Map::new(),
    }
}
fn text<'v>(given: &'v Map<String, Value>, member: &str) -> &'v str {
    given.get(member).and_then(Value::as_str).unwrap_or("")
}

fn time(text: Option<&String>) -> Result<Option<i64>> {
    Ok(text.map(|text| nanos(text)).transpose()?)
}

fn is_default<T: Default + PartialEq>(value: &T) -> bool {
    *value == T::default()
}
