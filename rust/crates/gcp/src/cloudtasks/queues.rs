//! Local queue definitions. This adapter has no task routes or worker.
use crate::PROJECT;
use crate::front::{Method, Service, unserved};
use crate::front::{Result, empty, exhausted, exists, list, missing, one, parameter, wrong};
use crate::message;
use crate::message::{Fields, Kind, decode, merge};
use crate::regional::{PAGING, locations};
use crate::rest::Checked;
use crate::{moment, regional::resource, rest::go_json};
use http::{Request, Response};
use rusqlite::Connection;
use rusqlite::{OptionalExtension, Row, Transaction, params};
use serde::{Deserialize, Serialize, Serializer};
use serde::{
    Deserializer,
    de::{DeserializeOwned, Error as _},
};
use serde_json::{Map, Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::cloudtasks as rules;
const REGIONS: &[&str] = &[
    "us-central1",
    "us-east1",
    "us-west1",
    "europe-west1",
    "asia-northeast1",
];
const QUEUE: usize = 16 << 10;
#[rustfmt::skip]
const METHODS: &[Method] = &[
    ("GET locations", "projects.locations.list", "cloudtasks.locations.list", PAGING, 0),
    ("GET locations/*", "projects.locations.get", "cloudtasks.locations.get", &[], 0),
    ("POST locations/*/queues", "projects.locations.queues.create", "cloudtasks.queues.create", &[], QUEUE),
    ("GET locations/*/queues", "projects.locations.queues.list", "cloudtasks.queues.list", PAGING, 0),
    ("GET locations/*/queues/*", "projects.locations.queues.get", "cloudtasks.queues.get", &[], 0),
    ("PATCH locations/*/queues/*", "projects.locations.queues.patch", "cloudtasks.queues.update", &["updateMask"], QUEUE),
    ("DELETE locations/*/queues/*", "projects.locations.queues.delete", "cloudtasks.queues.delete", &[], 0),
];
const SERVICE: Service = Service {
    name: "Cloud Tasks",
    prefix: "/cloudtasks/v2/",
    locations: REGIONS,
    methods: METHODS,
    unserved: &[],
    valid_id: |_, id| rules::is_queue(id),
};
pub fn owns(path: &str) -> bool {
    path.starts_with(SERVICE.prefix)
}
pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "console":false,"project":PROJECT,"locations":REGIONS,
        "endpoint":"/_simulator/providers/gcp/cloudtasks/v2",
        "methods":SERVICE.ids(),
        "bounds":["Queue definitions only. No task processing or delivery."]
    })))
}
pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    SERVICE.serve(subject, request, |call| {
        let tx = db.transaction()?;
        let asked = Asked {
            tx: &tx,
            now: host.unix_nanos(),
            call,
        };
        let reply = asked.answer()?;
        tx.commit()?;
        Ok(reply)
    })
}
struct Asked<'a> {
    tx: &'a Transaction<'a>,
    now: i128,
    call: &'a Checked<'a>,
}
impl Asked<'_> {
    fn answer(&self) -> Result<Value> {
        if let Some(reply) = locations(REGIONS, self.call)? {
            return Ok(reply);
        }
        match self.call.key() {
            "POST locations/*/queues" => self.create_queue(),
            "GET locations/*/queues" => self.list_queues(),
            "GET locations/*/queues/*" => self.get_queue(),
            "PATCH locations/*/queues/*" => self.patch_queue(),
            "DELETE locations/*/queues/*" => self.delete_queue(),

            _ => Err(unserved("Only local queue definitions are supported.")),
        }
    }
    fn now_ms(&self) -> i64 {
        self.now.div_euclid(1_000_000) as i64
    }
}
/// A span of time in nanoseconds, a google.protobuf.Duration in JSON.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct Span(i64);

impl Serialize for Span {
    fn serialize<S: Serializer>(&self, s: S) -> std::result::Result<S::Ok, S::Error> {
        s.serialize_str(&message::seconds_text(self.0))
    }
}
impl<'de> Deserialize<'de> for Span {
    fn deserialize<D: Deserializer<'de>>(d: D) -> std::result::Result<Self, D::Error> {
        let text = String::deserialize(d)?;
        message::nanos(&text).map(Self).map_err(D::Error::custom)
    }
}
fn is_zero(n: &i64) -> bool {
    *n == 0
}

/// The members of a message that are not at their standard values.
fn members(message: &impl Serialize) -> Result<Map<String, Value>> {
    match serde_json::to_value(message)? {
        Value::Object(members) => Ok(members),
        _ => Ok(Map::new()),
    }
}
fn message<T: DeserializeOwned>(members: Map<String, Value>) -> Result<T> {
    Ok(serde_json::from_value(Value::Object(members))?)
}

const WHY: &str = "only rateLimits and retryConfig are supported for local queue definitions.";
const CHANGEABLE: &[&str] = &["rateLimits", "retryConfig"];
const MOST_PAGE: usize = 100;

/// A client may send back what it read, so the output only members are known.
const FIELDS: Fields = &[
    ("name", Kind::Text),
    (
        "rateLimits",
        Kind::Object(&[
            ("maxDispatchesPerSecond", Kind::Decimal),
            ("maxBurstSize", Kind::Int),
            ("maxConcurrentDispatches", Kind::Int),
        ]),
    ),
    (
        "retryConfig",
        Kind::Object(&[
            ("maxAttempts", Kind::Int),
            ("maxRetryDuration", Kind::Duration),
            ("minBackoff", Kind::Duration),
            ("maxBackoff", Kind::Duration),
            ("maxDoublings", Kind::Int),
        ]),
    ),
    ("state", Kind::Any),
    ("purgeTime", Kind::Any),
];

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default, deny_unknown_fields)]
struct Spec {
    rate_limits: RateLimits,
    retry_config: RetryConfig,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default, deny_unknown_fields)]
struct RateLimits {
    #[serde(skip_serializing_if = "is_none", serialize_with = "number")]
    max_dispatches_per_second: f64,
    #[serde(skip_serializing_if = "is_zero")]
    max_burst_size: i64,
    #[serde(skip_serializing_if = "is_zero")]
    max_concurrent_dispatches: i64,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default, deny_unknown_fields)]
struct RetryConfig {
    #[serde(skip_serializing_if = "is_zero")]
    max_attempts: i64,
    #[serde(skip_serializing_if = "Option::is_none")]
    max_retry_duration: Option<Span>,
    #[serde(skip_serializing_if = "Option::is_none")]
    min_backoff: Option<Span>,
    #[serde(skip_serializing_if = "Option::is_none")]
    max_backoff: Option<Span>,
    /// Zero is a linear backoff, not a member that was left out.
    #[serde(skip_serializing_if = "Option::is_none")]
    max_doublings: Option<i64>,
}

fn is_none(n: &f64) -> bool {
    *n == 0.0
}
/// Writes a whole number without a fraction.
fn number<S: Serializer>(n: &f64, s: S) -> std::result::Result<S::Ok, S::Error> {
    if n.fract() == 0.0 {
        s.serialize_i64(*n as i64)
    } else {
        s.serialize_f64(*n)
    }
}

impl RetryConfig {
    fn rule(&self) -> std::result::Result<rules::Retry, &'static str> {
        let nanos = |span: Option<Span>| span.map(|s| s.0);
        rules::Retry::new(
            self.max_attempts,
            nanos(self.max_retry_duration),
            nanos(self.min_backoff),
            nanos(self.max_backoff),
            self.max_doublings,
        )
    }
}

impl Spec {
    /// The specification with what a member that was not given stands for.
    fn checked(mut self) -> Result<Self> {
        let limits = rules::Limits {
            rate: self.rate_limits.max_dispatches_per_second,
            concurrent: self.rate_limits.max_concurrent_dispatches,
        };
        let limits = limits.checked().map_err(wrong)?;
        let retry = self.retry_config.rule().map_err(wrong)?;
        self.rate_limits = RateLimits {
            max_dispatches_per_second: limits.rate,
            max_burst_size: limits.burst(),
            max_concurrent_dispatches: limits.concurrent,
        };
        self.retry_config = RetryConfig {
            max_attempts: retry.attempts,
            max_retry_duration: retry.limit.map(Span),
            min_backoff: Some(Span(retry.backoff.min)),
            max_backoff: Some(Span(retry.backoff.max)),
            max_doublings: Some(retry.backoff.doublings),
        };
        Ok(self)
    }
}

struct Definition {
    seq: i64,
    location: String,
    id: String,
    spec: Spec,
    paused: bool,
    purged: i64,
}
const COLUMNS: &str =
    "SELECT seq,location,id,spec,paused,purged FROM gcp_cloudtasks_queues WHERE project=?";
fn read(row: &Row) -> rusqlite::Result<std::result::Result<Definition, crate::front::Fault>> {
    let spec: String = row.get(3)?;
    let Ok(spec) = serde_json::from_str::<Spec>(&spec) else {
        return Ok(Err(unserved(
            "This stored queue configuration is not supported.",
        )));
    };
    let retry = &spec.retry_config;
    if retry.min_backoff.is_none()
        || retry.max_backoff.is_none()
        || retry.max_doublings.is_none()
        || spec.rate_limits.max_dispatches_per_second <= 0.0
        || spec.clone().checked().is_err()
    {
        return Ok(Err("invalid stored queue definition".into()));
    }
    Ok(Ok(Definition {
        seq: row.get(0)?,
        location: row.get(1)?,
        id: row.get(2)?,
        spec,
        paused: row.get(4)?,
        purged: row.get(5)?,
    }))
}
impl Definition {
    fn ensure_empty(&self, tx: &Transaction<'_>) -> Result<()> {
        // Deleting a queue would otherwise cascade to existing child rows.
        let busy: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM gcp_cloudtasks_tasks WHERE queue=?1)
                OR EXISTS(SELECT 1 FROM gcp_cloudtasks_names WHERE queue=?1)",
            [self.seq],
            |row| row.get(0),
        )?;
        if busy {
            return Err(unserved(
                "Only empty queues without task history can be changed.",
            ));
        }
        Ok(())
    }
    fn name(&self) -> String {
        resource(&self.location, "queues", &self.id)
    }

    fn reply(&self) -> Result<Value> {
        let mut reply = members(&self.spec)?;
        reply.insert("name".into(), self.name().into());
        let state = if self.paused { "PAUSED" } else { "RUNNING" };
        reply.insert("state".into(), state.into());
        if self.purged > 0 {
            reply.insert(
                "purgeTime".into(),
                moment::stamp(i128::from(self.purged) * 1_000_000).into(),
            );
        }
        Ok(Value::Object(reply))
    }
}
impl Asked<'_> {
    fn find_queue(&self, id: &str) -> Result<Option<Definition>> {
        let found = self
            .tx
            .query_row(
                &format!("{COLUMNS} AND location=? AND id=?"),
                [PROJECT.get(), &self.call.ids[0], id],
                read,
            )
            .optional()?;
        Ok(found.transpose()?)
    }

    /// The queue in the path.
    fn queue(&self) -> Result<Definition> {
        let id = &self.call.ids[1];
        self.find_queue(id)?.ok_or_else(|| no_queue(id))
    }

    fn insert_queue(&self, id: &str, spec: &Spec) -> Result<()> {
        let stored: i64 = self.tx.query_row(
            "SELECT count(*) FROM gcp_cloudtasks_queues WHERE project=?",
            [PROJECT.get()],
            |r| r.get(0),
        )?;
        if stored >= rules::MAX_QUEUES {
            return Err(exhausted(format!(
                "The project already has {stored} queues, the most that the simulator holds."
            )));
        }
        self.tx.execute(
            "INSERT INTO gcp_cloudtasks_queues(project,location,id,spec,tokens,refilled) VALUES(?,?,?,?,?,?)",
            params![
                PROJECT,
                self.call.ids[0],
                id,
                go_json(spec)?,
                spec.rate_limits.max_burst_size,
                self.now_ms()
            ],
        )?;
        Ok(())
    }

    fn create_queue(&self) -> Result<Value> {
        let (name, given) = given(self.call.body)?;
        let parent = resource(&self.call.ids[0], "queues", "");
        let id = name.strip_prefix(&parent).filter(|id| rules::is_queue(id));
        let id = id.ok_or_else(|| {
            wrong(format!("Queue.name must be {parent}QUEUE_ID. The ID has at most 100 letters, digits and hyphens."))
        })?;
        let spec = message::<Spec>(given)?.checked()?;
        if self.find_queue(id)?.is_some() {
            return Err(exists(format!("Queue already exists (queue={id}).")));
        }
        self.insert_queue(id, &spec)?;
        self.stored(id)
    }

    /// The reply about a queue that was just stored.
    fn stored(&self, id: &str) -> Result<Value> {
        let queue = self.find_queue(id)?.ok_or("the queue was not stored")?;
        queue.reply()
    }

    fn get_queue(&self) -> Result<Value> {
        self.queue()?.reply()
    }

    fn list_queues(&self) -> Result<Value> {
        let found = self
            .tx
            .prepare(&format!("{COLUMNS} AND location=? ORDER BY id"))?
            .query_map([PROJECT.get(), &self.call.ids[0]], read)?
            .collect::<rusqlite::Result<std::result::Result<Vec<Definition>, crate::front::Fault>>>(
            )??;
        let all = found
            .iter()
            .map(|queue| Ok((queue.name(), queue.reply()?)))
            .collect::<Result<Vec<_>>>()?;
        let query = &self.call.query;
        list(
            query,
            "queues",
            MOST_PAGE,
            all,
            |q| q.0.clone(),
            |q| q.1.clone(),
        )
    }

    /// Changes a queue, or creates it when there is none.
    fn patch_queue(&self) -> Result<Value> {
        let (name, given) = given(self.call.body)?;
        let id = &self.call.ids[1];
        if !name.is_empty() && name != resource(&self.call.ids[0], "queues", id) {
            return Err(wrong("Queue.name differs from the name in the path."));
        }
        let found = self.find_queue(id)?;

        if let Some(queue) = &found {
            queue.ensure_empty(self.tx)?;
        }
        let mask = parameter(&self.call.query, "updateMask");
        let mut spec: Spec = message(given)?;
        if !mask.is_empty() {
            let stored = found.as_ref().map(|q| q.spec.clone()).unwrap_or_default();
            let (stored, given) = (members(&stored)?, members(&spec)?);
            spec = message(merge(mask, CHANGEABLE, FIELDS, &stored, &given)?)?;
        }
        let spec = spec.checked()?;
        match found {
            None => self.insert_queue(id, &spec)?,
            Some(queue) => one(self.tx.execute(
                "UPDATE gcp_cloudtasks_queues SET spec=?, tokens=min(tokens, ?) WHERE seq=?",
                params![go_json(&spec)?, spec.rate_limits.max_burst_size, queue.seq],
            )?)?,
        }
        self.stored(id)
    }

    fn delete_queue(&self) -> Result<Value> {
        let id = &self.call.ids[1];

        self.queue()?.ensure_empty(self.tx)?;
        let deleted = self.tx.execute(
            "DELETE FROM gcp_cloudtasks_queues WHERE project=? AND location=? AND id=?",
            [PROJECT.get(), &self.call.ids[0], id],
        )?;
        if deleted == 0 {
            return Err(no_queue(id));
        }
        Ok(empty())
    }
}
fn no_queue(id: &str) -> crate::front::Fault {
    missing(format!("Queue does not exist (queue={id})."))
}

/// The name in a given queue, and its other members.
fn given(body: &[u8]) -> Result<(String, Map<String, Value>)> {
    let mut given = decode(body, "Queue", WHY, FIELDS)?;
    // Output-only fields may be sent back by a client but are never persisted.
    given.remove("state");
    given.remove("purgeTime");
    let name = match given.remove("name") {
        Some(Value::String(name)) => name,
        _ => String::new(),
    };
    Ok((name, given))
}
