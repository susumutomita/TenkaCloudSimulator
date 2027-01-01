//! The jobs, their targets and schedules.
use super::{Asked, rules};
use crate::PROJECT;
use crate::delivery::{Bytes, Span, TARGET, Target, is_zero, members, message, route};
use crate::front::{
    Result, empty, exhausted, exists, list, missing, one, parameter, precondition, wrong,
};
use crate::message::{Fields, Kind as Is, decode, merge, quoted};
use crate::{moment, pubsub, regional::resource, rest::go_json};
use rules::{
    Plan, Retry,
    cron::{Cron, MAX_SCHEDULE, Schedule, Wrong},
    zone::Zone,
};
use rusqlite::{OptionalExtension, Row, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value, json};
use std::collections::BTreeMap;

const WHY: &str = "a job of the simulator has a name, a description, a schedule, a timeZone, a pubsubTarget or an appEngineHttpTarget, a retryConfig and an attemptDeadline. It has no HTTP target.";
/// The fields of a job that updateMask can name.
const CHANGEABLE: &[&str] = &[
    "description",
    "pubsubTarget",
    "appEngineHttpTarget",
    "schedule",
    "timeZone",
    "retryConfig",
    "attemptDeadline",
];
const MOST_PAGE: usize = 500; // documented

/// A client may send back what it read, so the output only members are known.
const FIELDS: Fields = &[
    ("name", Is::Text),
    ("description", Is::Text),
    (
        "pubsubTarget",
        Is::Object(&[
            ("topicName", Is::Text),
            ("data", Is::Bytes),
            ("attributes", Is::Texts),
        ]),
    ),
    ("appEngineHttpTarget", Is::Object(TARGET)),
    ("schedule", Is::Text),
    ("timeZone", Is::Text),
    (
        "retryConfig",
        Is::Object(&[
            ("retryCount", Is::Int64),
            ("maxRetryDuration", Is::Duration),
            ("minBackoffDuration", Is::Duration),
            ("maxBackoffDuration", Is::Duration),
            ("maxDoublings", Is::Int64),
        ]),
    ),
    ("attemptDeadline", Is::Duration),
    ("state", Is::Any),
    ("status", Is::Any),
    ("userUpdateTime", Is::Any),
    ("scheduleTime", Is::Any),
    ("lastAttemptTime", Is::Any),
];

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct Spec {
    #[serde(skip_serializing_if = "String::is_empty")]
    description: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub pubsub_target: Option<PubSubTarget>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub app_engine_http_target: Option<Target>,
    #[serde(skip_serializing_if = "String::is_empty")]
    schedule: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    time_zone: String,
    retry_config: RetryConfig,
    #[serde(skip_serializing_if = "Option::is_none")]
    attempt_deadline: Option<Span>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct PubSubTarget {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub topic_name: String,
    #[serde(skip_serializing_if = "Bytes::is_empty")]
    pub data: Bytes,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub attributes: BTreeMap<String, String>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
struct RetryConfig {
    #[serde(skip_serializing_if = "is_zero")]
    retry_count: i64,
    #[serde(skip_serializing_if = "Option::is_none")]
    max_retry_duration: Option<Span>,
    #[serde(skip_serializing_if = "Option::is_none")]
    min_backoff_duration: Option<Span>,
    #[serde(skip_serializing_if = "Option::is_none")]
    max_backoff_duration: Option<Span>,
    #[serde(skip_serializing_if = "Option::is_none")]
    max_doublings: Option<i64>,
}

impl RetryConfig {
    fn rule(&self) -> std::result::Result<Retry, &'static str> {
        let nanos = |span: Option<Span>| span.map(|s| s.0);
        Retry::new(
            self.retry_count,
            nanos(self.max_retry_duration),
            nanos(self.min_backoff_duration),
            nanos(self.max_backoff_duration),
            self.max_doublings,
        )
    }
    fn is_complete(&self) -> bool {
        self.max_retry_duration.is_some()
            && self.min_backoff_duration.is_some()
            && self.max_backoff_duration.is_some()
            && self.max_doublings.is_some()
    }
}

/// The clocks of a zone of the tz database, of which the program has a copy so
/// that the zones do not depend on the host.
fn zone(name: &str) -> Option<Zone> {
    if name.is_empty() || name.eq_ignore_ascii_case("utc") {
        return Some(Zone::UTC);
    }
    let (found, file) = jiff_tzdb::get(name)?;
    // The names have a letter case.
    (found == name).then(|| Zone::read(file))?
}

impl Spec {
    fn cron(&self) -> Result<Cron> {
        let schedule = Schedule::read(&self.schedule).map_err(|reason| {
            wrong(match reason {
                Wrong::Long => format!("Job.schedule is longer than {MAX_SCHEDULE} characters."),
                Wrong::Fields => "Job.schedule must have the five fields of the unix-cron format, such as \"*/5 * * * *\". The simulator does not read English-like schedules.".into(),
                Wrong::Value(text, field) => format!(
                    "Job.schedule: {} is not a valid {}. It must be *, a value, a range or a list of them, from {} to {}. A step can follow * and a range.",
                    quoted(text, 64), field.name, field.first, field.last
                ),
            })
        })?;
        let zone = zone(&self.time_zone).ok_or_else(|| {
            wrong("Job.timeZone must be a name of the tz database, such as \"Asia/Tokyo\".")
        })?;
        Ok(Cron { schedule, zone })
    }
    fn has_one_target(&self) -> bool {
        self.pubsub_target.is_some() != self.app_engine_http_target.is_some()
    }
}

/// Which of the workers runs a job.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Kind {
    PubSub = 0,
    AppEngine = 1,
}

pub struct Job {
    pub seq: i64,
    location: String,
    pub id: String,
    pub plan: Plan,
    /// A google.rpc.Status in JSON, empty before the first attempt ended.
    pub status: String,
    pub spec: Spec,
    pub cron: Cron,
    pub retry: Retry,
}

pub const COLUMNS: &str = "SELECT seq,location,id,spec,updated,paused,forced,next,due,planned,started,attempt,tries,retries,last,status FROM gcp_cloudscheduler_jobs WHERE ";

/// A stored job, or why it cannot be read. It still can be deleted.
pub fn read(row: &Row<'_>) -> rusqlite::Result<std::result::Result<Job, String>> {
    let (location, id): (String, String) = (row.get(1)?, row.get(2)?);
    let spec: String = row.get(3)?;
    let spec: Option<Spec> = serde_json::from_str(&spec).ok();
    let spec = spec.filter(|spec| spec.retry_config.is_complete() && spec.has_one_target());
    let found = spec.and_then(|spec| {
        let (cron, retry) = (spec.cron().ok()?, spec.retry_config.rule().ok()?);
        Some((spec, cron, retry))
    });
    let Some((spec, cron, retry)) = found else {
        return Ok(Err(format!("the stored job {location}/{id} is damaged")));
    };
    Ok(Ok(Job {
        seq: row.get(0)?,
        location,
        id,
        plan: Plan {
            updated: row.get(4)?,
            paused: row.get(5)?,
            forced: row.get(6)?,
            next: row.get(7)?,
            due: row.get(8)?,
            planned: row.get(9)?,
            started: row.get(10)?,
            attempt: row.get(11)?,
            tries: row.get(12)?,
            retries: row.get(13)?,
            last: row.get(14)?,
        },
        status: row.get(15)?,
        spec,
        cron,
        retry,
    }))
}

impl Job {
    fn name(&self) -> String {
        resource(&self.location, "jobs", &self.id)
    }

    /// Stores all of a job that can change.
    pub fn save(&self, tx: &Transaction<'_>) -> Result<()> {
        let kind = match self.spec.app_engine_http_target {
            Some(_) => Kind::AppEngine,
            None => Kind::PubSub,
        };
        let plan = &self.plan;
        one(tx.execute(
            "UPDATE gcp_cloudscheduler_jobs SET kind=?, spec=?, updated=?, paused=?, forced=?, next=?, due=?, planned=?, started=?, attempt=?, tries=?, retries=?, last=?, status=? WHERE seq=?",
            params![
                kind as i64, go_json(&self.spec)?, plan.updated, plan.paused, plan.forced, plan.next, plan.due,
                plan.planned, plan.started, plan.attempt, plan.tries, plan.retries, plan.last, self.status, self.seq,
            ],
        )?)
    }

    fn reply(&self, tx: &Transaction<'_>) -> Result<Value> {
        let stamp = |millis| Value::from(moment::stamp_ms(millis));
        let (spec, plan) = (&self.spec, &self.plan);
        let mut reply = members(spec)?;
        let mut set = |name: &str, value: Value| reply.insert(name.into(), value);
        set("name", self.name().into());
        set(
            "state",
            if plan.paused { "PAUSED" } else { "ENABLED" }.into(),
        );
        set("userUpdateTime", stamp(plan.updated));
        if let Some(at) = plan.scheduled() {
            set("scheduleTime", stamp(at));
        }
        if plan.last > 0 {
            set("lastAttemptTime", stamp(plan.last));
        }
        if !self.status.is_empty() {
            set("status", serde_json::from_str(&self.status)?);
        }
        if let Some(target) = &spec.app_engine_http_target {
            let mut target = target.clone();
            let routing = route(tx, target.app_engine_routing.as_ref())?.routing;
            target.app_engine_routing = Some(routing);
            set("appEngineHttpTarget", json!(target));
        }
        if spec.attempt_deadline == Some(Span(0)) {
            reply.remove("attemptDeadline");
        }
        Ok(Value::Object(reply))
    }
}

impl Asked<'_> {
    /// The specification with what a member that was not given stands for, and
    /// its rules.
    fn checked(&self, mut spec: Spec) -> Result<(Spec, Cron, Retry)> {
        rules::description(&spec.description).map_err(wrong)?;
        let cron = spec.cron()?;
        if cron.next(self.now).is_err() {
            return Err(wrong("Job.schedule never comes."));
        }
        if spec.time_zone.is_empty() {
            spec.time_zone = "UTC".into();
        }
        let retry = spec.retry_config.rule().map_err(wrong)?;
        spec.retry_config = RetryConfig {
            retry_count: retry.count,
            max_retry_duration: Some(Span(retry.limit)),
            min_backoff_duration: Some(Span(retry.backoff.min)),
            max_backoff_duration: Some(Span(retry.backoff.max)),
            max_doublings: Some(retry.backoff.doublings),
        };
        if !spec.has_one_target() {
            return Err(wrong(
                "Job must have one target, pubsubTarget or appEngineHttpTarget.",
            ));
        }
        if let Some(target) = &spec.pubsub_target {
            pubsub::check_message(&target.topic_name, &target.data.0, &target.attributes)?;
        }
        if let Some(target) = &mut spec.app_engine_http_target {
            target.check("Job.appEngineHttpTarget")?;
            let deadline = spec.attempt_deadline.map(|d| d.0);
            rules::app_engine(&target.http_method, deadline).map_err(wrong)?;
            let location = &self.call.ids[0];
            let region = route(self.tx, None)?.region;
            if region != Some(location) {
                return Err(precondition(format!(
                    "A job with an App Engine target needs an App Engine application of the project in the region of the job, {location}. The region of the application is \"{}\".",
                    region.unwrap_or_default()
                )));
            }
        }
        Ok((spec, cron, retry))
    }

    /// The job in the path.
    fn job(&self) -> Result<Job> {
        let id = &self.call.ids[1];
        let found = self
            .tx
            .query_row(
                &format!("{COLUMNS} project=? AND location=? AND id=?"),
                [PROJECT.get(), &self.call.ids[0], id],
                read,
            )
            .optional()?;
        Ok(found.ok_or_else(|| no_job(id))??)
    }

    fn save(&self, job: &Job) -> Result<Value> {
        job.save(self.tx)?;
        job.reply(self.tx)
    }

    pub fn create(&self) -> Result<Value> {
        let location = &self.call.ids[0];
        let (name, given) = given(self.call.body)?;
        let id = if name.is_empty() {
            let mut random = [0; 8];
            self.host.random(&mut random)?;
            u64::from_be_bytes(random).to_string()
        } else {
            let parent = resource(location, "jobs", "");
            let id = name.strip_prefix(&parent).filter(|id| rules::is_job(id));
            id.ok_or_else(|| {
                wrong(format!("Job.name must be {parent}JOB_ID. The ID has at most 500 letters, digits, hyphens and underscores."))
            })?
            .into()
        };
        let (spec, cron, retry) = self.checked(message(given)?)?;
        let mut plan = Plan {
            updated: self.now,
            ..Plan::default()
        };
        plan.renew(&cron, self.now);
        let (stored, taken): (i64, bool) = self.tx.query_row(
            "SELECT count(*), coalesce(max(location=? AND id=?), 0) FROM gcp_cloudscheduler_jobs WHERE project=?",
            [location, &id, PROJECT.get()],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        if taken {
            return Err(exists(format!("Job already exists (job={id:.80}).")));
        }
        if stored >= rules::MAX_JOBS {
            return Err(exhausted(format!(
                "The project already has {stored} jobs, the most that the simulator holds."
            )));
        }
        self.tx.execute(
            "INSERT INTO gcp_cloudscheduler_jobs(project,location,id,spec,updated,next,due) VALUES(?,?,?,'{}',?,0,0)",
            params![PROJECT, location, id, plan.updated],
        )?;
        self.save(&Job {
            seq: self.tx.last_insert_rowid(),
            location: location.clone(),
            id,
            plan,
            status: String::new(),
            spec,
            cron,
            retry,
        })
    }

    pub fn list(&self) -> Result<Value> {
        let found = self
            .tx
            .prepare(&format!("{COLUMNS} project=? AND location=? ORDER BY id"))?
            .query_map([PROJECT.get(), &self.call.ids[0]], read)?
            .collect::<rusqlite::Result<std::result::Result<Vec<Job>, String>>>()??;
        let all = found
            .iter()
            .map(|job| Ok((job.name(), job.reply(self.tx)?)))
            .collect::<Result<Vec<_>>>()?;
        let query = &self.call.query;
        list(
            query,
            "jobs",
            MOST_PAGE,
            all,
            |j| j.0.clone(),
            |j| j.1.clone(),
        )
    }

    pub fn get(&self) -> Result<Value> {
        self.job()?.reply(self.tx)
    }

    pub fn patch(&self) -> Result<Value> {
        let (name, given) = given(self.call.body)?;
        if !name.is_empty() && name != resource(&self.call.ids[0], "jobs", &self.call.ids[1]) {
            return Err(wrong("Job.name differs from the name in the path."));
        }
        let mut job = self.job()?;
        let mask = parameter(&self.call.query, "updateMask");
        let mut spec: Spec = message(given)?;
        if !mask.is_empty() {
            let (stored, given) = (members(&job.spec)?, members(&spec)?);
            spec = message(merge(mask, CHANGEABLE, FIELDS, &stored, &given)?)?;
            // Only one target can be set: a new one replaces the other.
            if spec.pubsub_target.is_some() && spec.app_engine_http_target.is_some() {
                if job.spec.pubsub_target.is_some() {
                    spec.pubsub_target = None;
                } else {
                    spec.app_engine_http_target = None;
                }
            }
        }
        (job.spec, job.cron, job.retry) = self.checked(spec)?;
        job.plan.change(&job.cron, self.now);
        self.save(&job)
    }

    pub fn delete(&self) -> Result<Value> {
        let id = &self.call.ids[1];
        let deleted = self.tx.execute(
            "DELETE FROM gcp_cloudscheduler_jobs WHERE project=? AND location=? AND id=?",
            [PROJECT.get(), &self.call.ids[0], id],
        )?;
        if deleted == 0 {
            return Err(no_job(id));
        }
        Ok(empty())
    }

    pub fn pause(&self, message: &str, paused: bool) -> Result<Value> {
        decode(self.call.body, message, "it is empty.", &[])?;
        let mut job = self.job()?;
        let paused = job.plan.pause(paused, &job.cron, self.now);
        paused.map_err(precondition)?;
        self.save(&job)
    }

    pub fn run(&self) -> Result<Value> {
        decode(self.call.body, "RunJobRequest", "it is empty.", &[])?;
        let mut job = self.job()?;
        job.plan.run(self.now);
        self.save(&job)
    }
}

fn no_job(id: &str) -> crate::front::Fault {
    missing(format!("Job not found (job={id:.80})."))
}

/// The name in a given job, and its other members.
fn given(body: &[u8]) -> Result<(String, Map<String, Value>)> {
    let mut given = decode(body, "Job", WHY, FIELDS)?;
    let name = match given.remove("name") {
        Some(Value::String(name)) => name,
        _ => String::new(),
    };
    Ok((name, given))
}
