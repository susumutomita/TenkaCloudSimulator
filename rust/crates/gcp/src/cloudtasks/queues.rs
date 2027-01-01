//! The queues and what they let through.
use super::{Asked, rules};
use crate::PROJECT;
use crate::delivery::{ROUTING, Routing, Span, is_zero, members, message, route};
use crate::front::{Result, empty, exhausted, exists, list, missing, one, parameter, wrong};
use crate::message::{Fields, Kind, decode, merge};
use crate::{moment, regional::resource, rest::go_json};
use rusqlite::{OptionalExtension, Row, Transaction, params};
use serde::{Deserialize, Serialize, Serializer};
use serde_json::{Map, Value, json};

const WHY: &str = "a queue of the simulator has appEngineRoutingOverride with a service and a version, rateLimits and retryConfig. It has no HTTP target and writes no logs.";
/// The fields of a queue that updateMask can name.
const CHANGEABLE: &[&str] = &["appEngineRoutingOverride", "rateLimits", "retryConfig"];
const MOST_PAGE: usize = 100;

/// A client may send back what it read, so the output only members are known.
const FIELDS: Fields = &[
    ("name", Kind::Text),
    ("appEngineRoutingOverride", Kind::Object(ROUTING)),
    (
        "rateLimits",
        Kind::Object(&[
            ("maxDispatchesPerSecond", Kind::Decimal),
            ("maxBurstSize", Kind::Int64),
            ("maxConcurrentDispatches", Kind::Int64),
        ]),
    ),
    (
        "retryConfig",
        Kind::Object(&[
            ("maxAttempts", Kind::Int64),
            ("maxRetryDuration", Kind::Duration),
            ("minBackoff", Kind::Duration),
            ("maxBackoff", Kind::Duration),
            ("maxDoublings", Kind::Int64),
        ]),
    ),
    ("state", Kind::Any),
    ("purgeTime", Kind::Any),
];

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct Spec {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub app_engine_routing_override: Option<Routing>,
    rate_limits: RateLimits,
    retry_config: RetryConfig,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
struct RateLimits {
    #[serde(skip_serializing_if = "is_none", serialize_with = "number")]
    max_dispatches_per_second: f64,
    #[serde(skip_serializing_if = "is_zero")]
    max_burst_size: i64,
    #[serde(skip_serializing_if = "is_zero")]
    max_concurrent_dispatches: i64,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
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
        if let Some(routing) = &mut self.app_engine_routing_override {
            routing.check("Queue.appEngineRoutingOverride")?;
        }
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

pub struct Queue {
    pub seq: i64,
    location: String,
    pub id: String,
    pub paused: bool,
    purged: i64,
    pub bucket: rules::Bucket,
    /// Orders the queues by their last turn.
    pub served: i64,
    pub spec: Spec,
    pub limits: rules::Limits,
    pub retry: rules::Retry,
}

pub const COLUMNS: &str = "SELECT seq,location,id,spec,paused,purged,tokens,refilled,served FROM gcp_cloudtasks_queues WHERE project=?";

/// A stored queue, or why it cannot be read. It still can be deleted, which
/// deletes its tasks.
pub fn read(row: &Row<'_>) -> rusqlite::Result<std::result::Result<Queue, String>> {
    let (location, id): (String, String) = (row.get(1)?, row.get(2)?);
    let spec: String = row.get(3)?;
    let spec: Option<Spec> = serde_json::from_str(&spec).ok();
    let spec = spec.filter(|spec| {
        let retry = &spec.retry_config;
        retry.min_backoff.is_some()
            && retry.max_backoff.is_some()
            && retry.max_doublings.is_some()
            && spec.rate_limits.max_dispatches_per_second > 0.0
    });
    let rules = spec.and_then(|spec| {
        let limits = rules::Limits {
            rate: spec.rate_limits.max_dispatches_per_second,
            concurrent: spec.rate_limits.max_concurrent_dispatches,
        };
        Some((limits.checked().ok()?, spec.retry_config.rule().ok()?, spec))
    });
    let Some((limits, retry, spec)) = rules else {
        return Ok(Err(format!("the stored queue {location}/{id} is damaged")));
    };
    Ok(Ok(Queue {
        seq: row.get(0)?,
        location,
        id,
        paused: row.get(4)?,
        purged: row.get(5)?,
        bucket: rules::Bucket {
            tokens: row.get(6)?,
            refilled: row.get(7)?,
        },
        served: row.get(8)?,
        spec,
        limits,
        retry,
    }))
}

impl Queue {
    pub fn name(&self) -> String {
        resource(&self.location, "queues", &self.id)
    }

    fn reply(&self, tx: &Transaction<'_>) -> Result<Value> {
        let mut reply = members(&self.spec)?;
        reply.insert("name".into(), self.name().into());
        let state = if self.paused { "PAUSED" } else { "RUNNING" };
        reply.insert("state".into(), state.into());
        if self.purged > 0 {
            reply.insert("purgeTime".into(), moment::stamp_ms(self.purged).into());
        }
        if let Some(routing) = &self.spec.app_engine_routing_override {
            let full = route(tx, Some(routing))?.routing;
            reply.insert("appEngineRoutingOverride".into(), json!(full));
        }
        Ok(Value::Object(reply))
    }
}

/// Ends the tasks of a queue that the condition selects. A name that the caller
/// gave stays taken for a while.
pub fn end_tasks(
    tx: &Transaction<'_>,
    queue: i64,
    condition: &str,
    value: i64,
    now: i64,
) -> Result<()> {
    tx.execute(
        &format!("INSERT OR REPLACE INTO gcp_cloudtasks_names(queue,id,ended) SELECT queue,id,? FROM gcp_cloudtasks_tasks WHERE named=1 AND queue=? AND {condition}"),
        [now, queue, value],
    )?;
    tx.execute(
        &format!("DELETE FROM gcp_cloudtasks_tasks WHERE queue=? AND {condition}"),
        [queue, value],
    )?;
    tx.execute(
        "DELETE FROM gcp_cloudtasks_names WHERE queue=? AND ended<=?",
        [queue, now - rules::NAME_WINDOW_MS],
    )?;
    tx.execute(
        "DELETE FROM gcp_cloudtasks_names WHERE queue=?1 AND seq<=(SELECT seq FROM gcp_cloudtasks_names WHERE queue=?1 ORDER BY seq DESC LIMIT 1 OFFSET ?2)",
        [queue, rules::MAX_NAMES],
    )?;
    Ok(())
}

impl Asked<'_> {
    fn find_queue(&self, id: &str) -> Result<Option<Queue>> {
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
    pub fn queue(&self) -> Result<Queue> {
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

    pub fn create_queue(&self) -> Result<Value> {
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
        queue.reply(self.tx)
    }

    pub fn get_queue(&self) -> Result<Value> {
        self.queue()?.reply(self.tx)
    }

    pub fn list_queues(&self) -> Result<Value> {
        let found = self
            .tx
            .prepare(&format!("{COLUMNS} AND location=? ORDER BY id"))?
            .query_map([PROJECT.get(), &self.call.ids[0]], read)?
            .collect::<rusqlite::Result<std::result::Result<Vec<Queue>, String>>>()??;
        let all = found
            .iter()
            .map(|queue| Ok((queue.name(), queue.reply(self.tx)?)))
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
    pub fn patch_queue(&self) -> Result<Value> {
        let (name, given) = given(self.call.body)?;
        let id = &self.call.ids[1];
        if !name.is_empty() && name != resource(&self.call.ids[0], "queues", id) {
            return Err(wrong("Queue.name differs from the name in the path."));
        }
        let found = self.find_queue(id)?;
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

    pub fn delete_queue(&self) -> Result<Value> {
        let id = &self.call.ids[1];
        let deleted = self.tx.execute(
            "DELETE FROM gcp_cloudtasks_queues WHERE project=? AND location=? AND id=?",
            [PROJECT.get(), &self.call.ids[0], id],
        )?;
        if deleted == 0 {
            return Err(no_queue(id));
        }
        Ok(empty())
    }

    pub fn pause_queue(&self, paused: bool) -> Result<Value> {
        decode(self.call.body, "request", "it is empty.", &[])?;
        let mut queue = self.queue()?;
        queue.paused = paused;
        self.tx.execute(
            "UPDATE gcp_cloudtasks_queues SET paused=? WHERE seq=?",
            params![paused, queue.seq],
        )?;
        queue.reply(self.tx)
    }

    pub fn purge_queue(&self) -> Result<Value> {
        decode(self.call.body, "PurgeQueueRequest", "it is empty.", &[])?;
        let mut queue = self.queue()?;
        queue.purged = self.now_ms();
        end_tasks(self.tx, queue.seq, "queue=?", queue.seq, queue.purged)?;
        self.tx.execute(
            "UPDATE gcp_cloudtasks_queues SET purged=? WHERE seq=?",
            [queue.purged, queue.seq],
        )?;
        queue.reply(self.tx)
    }
}

fn no_queue(id: &str) -> crate::front::Fault {
    missing(format!("Queue does not exist (queue={id})."))
}

/// The name in a given queue, and its other members.
fn given(body: &[u8]) -> Result<(String, Map<String, Value>)> {
    let mut given = decode(body, "Queue", WHY, FIELDS)?;
    let name = match given.remove("name") {
        Some(Value::String(name)) => name,
        _ => String::new(),
    };
    Ok((name, given))
}
