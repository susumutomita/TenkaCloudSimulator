//! Cloud Scheduler job decisions. The adapter supplies the next cron instant
//! and a checked target. All persisted timestamps are Unix milliseconds.
pub mod cron;
pub mod zone;
use core::time::Duration;

#[derive(Debug, Default, Clone, Copy)]
pub struct RetryConfig {
    pub count: i64,
    pub max_retry: Option<Duration>,
    pub min_backoff: Option<Duration>,
    pub max_backoff: Option<Duration>,
    pub max_doublings: Option<i64>,
}

impl RetryConfig {
    pub fn normalize(mut self) -> Result<Self, &'static str> {
        self.max_retry.get_or_insert(Duration::ZERO);
        self.min_backoff.get_or_insert(Duration::from_secs(5));
        self.max_backoff.get_or_insert(Duration::from_secs(3600));
        self.max_doublings.get_or_insert(5);
        if !(0..=5).contains(&self.count) {
            return Err("Job.retryConfig.retryCount must be from 0 to 5.");
        }
        if self.max_doublings < Some(0) {
            return Err("Job.retryConfig.maxDoublings must not be negative.");
        }
        if self.min_backoff > self.max_backoff {
            return Err(
                "Job.retryConfig.minBackoffDuration must not be longer than maxBackoffDuration.",
            );
        }
        Ok(self)
    }
}

pub fn description(value: &str) -> Result<(), &'static str> {
    if value.chars().nth(500).is_some() {
        return Err("Job.description must have at most 500 characters.");
    }
    Ok(())
}

#[derive(Debug, PartialEq, Eq)]
pub enum Failure {
    Missing,
    Exists,
    Full(i64),
    AlreadyPaused,
    AlreadyEnabled,
    ConcurrentUpdate,
}

pub fn can_create(count: i64, taken: bool) -> Result<(), Failure> {
    if taken {
        Err(Failure::Exists)
    } else if count >= 100 {
        Err(Failure::Full(count))
    } else {
        Ok(())
    }
}

#[derive(Default, Debug, Clone, Copy)]
pub struct Lifecycle {
    pub updated: i64,
    pub paused: bool,
    pub forced: bool,
    pub next: i64,
    pub due: i64,
    pub started: i64,
    pub attempt: i64,
    pub tries: i64,
    pub retries: i64,
}

impl Lifecycle {
    pub fn new(now: i64, next: i64) -> Self {
        Self {
            updated: now,
            ..Self::default()
        }
        .plan(next)
    }

    fn plan(mut self, next: i64) -> Self {
        self.next = next;
        if !self.forced {
            self.due = next;
        }
        self.started = 0;
        self.tries = 0;
        self.retries = 0;
        self.attempt = self.attempt.wrapping_add(1);
        self
    }

    pub fn set_paused(mut self, paused: bool, next: i64) -> Result<Self, Failure> {
        if self.paused == paused {
            return Err(if paused {
                Failure::AlreadyPaused
            } else {
                Failure::AlreadyEnabled
            });
        }
        self.paused = paused;
        Ok(self.plan(next))
    }

    pub fn patch(mut self, expected: i64, now: i64, next: i64) -> Result<Self, Failure> {
        if self.updated != expected {
            return Err(Failure::ConcurrentUpdate);
        }
        self.updated = now.max(self.updated.wrapping_add(1));
        Ok(self.plan(next))
    }

    pub fn state(&self) -> &'static str {
        if self.paused { "PAUSED" } else { "ENABLED" }
    }

    pub fn schedule_time(&self) -> Option<i64> {
        (!self.paused || self.forced || self.started != 0).then_some(self.due)
    }
}

use alloc::{collections::BTreeMap, format, string::String, vec::Vec};

pub fn valid_id(id: &str) -> bool {
    (1..=500).contains(&id.len())
        && id
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_'))
}

/// An omitted name asks the host to generate a decimal ID.
pub fn create_id<'a>(parent: &str, name: &'a str) -> Result<Option<&'a str>, String> {
    if name.is_empty() {
        return Ok(None);
    }
    name.strip_prefix(parent).filter(|id| valid_id(id)).map(Some).ok_or_else(|| format!(
        "Job.name must be {parent}JOB_ID. The ID has at most 500 letters, digits, hyphens and underscores."
    ))
}

pub fn patch_name(path: &str, name: &str) -> Result<(), &'static str> {
    if !name.is_empty() && name != path {
        return Err("Job.name differs from the name in the path.");
    }
    Ok(())
}

#[derive(Clone, Default, Debug)]
pub struct PubSub {
    pub topic_name: String,
    pub data: Vec<u8>,
    pub attributes: BTreeMap<String, String>,
}

#[derive(Clone, Default, Debug)]
pub struct AppEngine {
    pub http_method: String,
    pub app_engine_routing: Option<Routing>,
    pub relative_uri: String,
    pub headers: BTreeMap<String, String>,
    pub body: Vec<u8>,
}

#[derive(Clone, Default, Debug)]
pub struct Routing {
    pub service: String,
    pub version: String,
    pub host: String,
}

/// Input after the adapter removes name and output-only members.
#[derive(Clone, Default, Debug)]
pub struct Configuration {
    pub description: String,
    pub schedule: String,
    pub time_zone: String,
    pub retry_config: RetryConfig,
    pub attempt_deadline: Option<Duration>,
    pub pubsub_target: Option<PubSub>,
    pub app_engine_http_target: Option<AppEngine>,
}

const CHANGEABLE: &str = "description, pubsubTarget, appEngineHttpTarget, schedule, timeZone, retryConfig, attemptDeadline";

fn camel(path: &str) -> String {
    let mut parts = path.trim().split('_');
    let mut result = String::from(parts.next().unwrap_or_default());
    for part in parts {
        let mut chars = part.chars();
        if let Some(first) = chars.next() {
            result.push(first.to_ascii_uppercase());
            result.push_str(chars.as_str());
        }
    }
    result
}

impl Configuration {
    /// A missing mask replaces the whole job. Within a mask, an omitted
    /// value clears just that member. Do not create a target on a clear.
    pub fn merge(&self, given: Self, mask: &str) -> Result<Self, String> {
        if mask.is_empty() {
            return Ok(given);
        }
        if mask.split(',').count() > 32 {
            return Err("updateMask must name the fields to change, at most 32.".into());
        }
        let mut out = self.clone();
        macro_rules! target {
            ($field:ident, $member:ident, $present:ident) => {{
                let value = given
                    .$field
                    .as_ref()
                    .map(|t| t.$member.clone())
                    .unwrap_or_default();
                if out.$field.is_some() || !value.$present() {
                    out.$field.get_or_insert_with(Default::default).$member = value;
                }
            }};
        }
        for raw in mask.split(',') {
            if raw.len() > 128 {
                return Err("updateMask holds a path that is too long.".into());
            }
            let path = camel(raw);
            match path.as_str() {
                "description" => out.description.clone_from(&given.description),
                "schedule" => out.schedule.clone_from(&given.schedule),
                "timeZone" => out.time_zone.clone_from(&given.time_zone),
                "attemptDeadline" => out.attempt_deadline = given.attempt_deadline,
                "retryConfig" => out.retry_config = given.retry_config,
                "retryConfig.retryCount" => out.retry_config.count = given.retry_config.count,
                "retryConfig.maxRetryDuration" => {
                    out.retry_config.max_retry = given.retry_config.max_retry
                }
                "retryConfig.minBackoffDuration" => {
                    out.retry_config.min_backoff = given.retry_config.min_backoff
                }
                "retryConfig.maxBackoffDuration" => {
                    out.retry_config.max_backoff = given.retry_config.max_backoff
                }
                "retryConfig.maxDoublings" => {
                    out.retry_config.max_doublings = given.retry_config.max_doublings
                }
                "pubsubTarget" => out.pubsub_target.clone_from(&given.pubsub_target),
                "pubsubTarget.topicName" => target!(pubsub_target, topic_name, is_empty),
                "pubsubTarget.data" => target!(pubsub_target, data, is_empty),
                "pubsubTarget.attributes" => target!(pubsub_target, attributes, is_empty),
                "appEngineHttpTarget" => out
                    .app_engine_http_target
                    .clone_from(&given.app_engine_http_target),
                "appEngineHttpTarget.httpMethod" => {
                    target!(app_engine_http_target, http_method, is_empty)
                }
                "appEngineHttpTarget.relativeUri" => {
                    target!(app_engine_http_target, relative_uri, is_empty)
                }
                "appEngineHttpTarget.headers" => target!(app_engine_http_target, headers, is_empty),
                "appEngineHttpTarget.body" => target!(app_engine_http_target, body, is_empty),
                "appEngineHttpTarget.appEngineRouting" => {
                    target!(app_engine_http_target, app_engine_routing, is_none)
                }
                _ => {
                    let short: String = raw.chars().take(64).collect();
                    if path
                        .split_once('.')
                        .is_some_and(|(top, _)| CHANGEABLE.split(", ").any(|s| s == top))
                    {
                        return Err(format!("updateMask: {short} does not name a field."));
                    }
                    return Err(format!(
                        "updateMask: {short} cannot be changed. The fields that can are {CHANGEABLE}."
                    ));
                }
            }
        }
        if out.pubsub_target.is_some() && out.app_engine_http_target.is_some() {
            if self.pubsub_target.is_some() {
                out.pubsub_target = None;
            } else {
                out.app_engine_http_target = None;
            }
        }
        Ok(out)
    }

    /// Call after the description and shared cron checks, before delegating
    /// the specific target checks to Pub/Sub or App Engine.
    pub fn normalize(mut self) -> Result<Self, &'static str> {
        if self.time_zone.is_empty() {
            self.time_zone = "UTC".into();
        }
        self.retry_config = self.retry_config.normalize()?;
        if self.pubsub_target.is_some() == self.app_engine_http_target.is_some() {
            return Err("Job must have one target, pubsubTarget or appEngineHttpTarget.");
        }
        Ok(self)
    }

    /// Scheduler-specific limits after the shared App Engine target check.
    pub fn check_app_engine(&self) -> Result<(), &'static str> {
        let Some(target) = &self.app_engine_http_target else {
            return Ok(());
        };
        if matches!(target.http_method.as_str(), "PATCH" | "OPTIONS") {
            return Err("Job.appEngineHttpTarget.httpMethod must not be PATCH or OPTIONS.");
        }
        if self.attempt_deadline.is_some_and(|d| {
            !d.is_zero() && !(Duration::from_secs(15)..=Duration::from_secs(86415)).contains(&d)
        }) {
            return Err("Job.attemptDeadline must be from 15 seconds to 24 hours and 15 seconds.");
        }
        Ok(())
    }
}

/// The adapter supplies the local application region, or None if absent.
/// A mismatch maps to FAILED_PRECONDITION after the target checks.
pub fn application_region(location: &str, region: Option<&str>) -> Result<(), String> {
    if region == Some(location) {
        return Ok(());
    }
    Err(format!(
        "A job with an App Engine target needs an App Engine application of the project in the region of the job, {location}. The region of the application is {:?}.",
        region.unwrap_or_default()
    ))
}

#[cfg(test)]
mod calendar_tests {
    use super::{cron, zone};
    use cron::Cron;
    use cron::{Schedule, Wrong};
    use zone::{Zone, days};

    fn at(text: &str) -> i64 {
        let n = |range: core::ops::Range<usize>| text[range].parse::<i64>().unwrap();
        let day = days(n(0..4), n(5..7), n(8..10));
        (day * 86_400 + n(11..13) * 3600 + n(14..16) * 60) * 1000
    }

    /// A zone whose clocks follow one rule in all years.
    fn zone(rule: &str) -> Zone {
        let mut file = alloc::vec::Vec::new();
        for _ in 0..2 {
            file.extend(b"TZif2");
            file.extend([0; 15 + 24]);
        }
        file[44 + 39] = 1;
        file.extend([0; 6]);
        file.extend(alloc::format!("\n{rule}\n").bytes());
        Zone::read(&file).unwrap()
    }

    #[test]
    fn a_schedule_follows_the_clocks_of_its_zone() {
        let tokyo = "JST-9";
        let york = "EST5EDT,M3.2.0,M11.1.0";
        let sao_paulo = "<-03>3<-02>,M11.1.0/0,M2.3.0/0";
        let chatham = "<+1245>-12:45<+1345>,M9.5.0/2:45,M4.1.0/3:45";
        let lord_howe = "<+1030>-10:30<+11>-11,M10.1.0/2,M4.1.0/2";
        for (schedule, rule, after, want) in [
            (
                "*/20 * * * *",
                "UTC0",
                "2026-01-02T03:20",
                "2026-01-02T03:40",
            ),
            (
                "0 0-12/2 * * *",
                "UTC0",
                "2026-01-02T12:00",
                "2026-01-03T00:00",
            ),
            (
                "30 9 * * MON-FRI",
                tokyo,
                "2026-01-02T00:30",
                "2026-01-05T00:30",
            ),
            // One of two restricted days is enough.
            (
                "0 0 1 * SAT",
                "UTC0",
                "2026-01-31T00:00",
                "2026-02-01T00:00",
            ),
            (
                "0 0 */10 * 1",
                "UTC0",
                "2026-01-02T00:00",
                "2026-01-05T00:00",
            ),
            ("0 0 * * 7", "UTC0", "2026-01-01T00:00", "2026-01-04T00:00"),
            (
                "0 0 1 JAN,APR,JUL,OCT *",
                "UTC0",
                "2026-01-02T00:00",
                "2026-04-01T00:00",
            ),
            ("0 0 29 2 *", "UTC0", "2096-02-29T00:00", "2104-02-29T00:00"),
            // No 2:30 on the 8th, 1:30 comes twice, no midnight on the 4th.
            ("30 2 * * *", york, "2026-03-07T12:00", "2026-03-09T06:30"),
            ("30 1 * * *", york, "2026-11-01T05:30", "2026-11-01T06:30"),
            // A transition within a skipped hour can revisit a matching minute.
            (
                "45 2 * * *",
                chatham,
                "2026-04-04T13:00",
                "2026-04-04T14:00",
            ),
            (
                "45 2 * * *",
                chatham,
                "2026-04-04T14:00",
                "2026-04-05T14:00",
            ),
            // Lord Howe repeats half an hour; the two 01:45 occurrences are distinct.
            (
                "45 1 * * *",
                lord_howe,
                "2026-04-04T14:45",
                "2026-04-04T15:15",
            ),
            (
                "0 12 4 11 *",
                sao_paulo,
                "2018-11-01T00:00",
                "2018-11-04T14:00",
            ),
            ("0 0 30 2 *", "UTC0", "2026-01-01T00:00", ""),
        ] {
            let cron = Cron {
                schedule: Schedule::read(schedule).unwrap(),
                zone: zone(rule),
            };
            let want = Some(want).filter(|w| !w.is_empty()).map(at);
            assert_eq!(cron.next(at(after)).ok(), want, "{schedule} in {rule}");
        }
    }

    #[test]
    fn other_schedules_are_refused() {
        for text in ["", "* * * *", "* * * * * *", "every 5 minutes", "@daily"] {
            assert_eq!(Schedule::read(text).unwrap_err(), Wrong::Fields, "{text}");
        }
        assert_eq!(Schedule::read(&"1,".repeat(300)).unwrap_err(), Wrong::Long);
        for text in [
            "60 * * * *",
            "* 24 * * *",
            "* * 0 * *",
            "* * * 13 *",
            "* * * * 8",
            "5-5 * * * *",
            "9-3 * * * *",
            "5/10 * * * *",
            "*/0 * * * *",
            "*/60 * * * *",
            ", * * * *",
            "- * * * *",
            "+5 * * * *",
            "* * L * *",
            "* * * jan *",
            "* * * * SAT-SUN",
            "005 * * * *",
            "1-5/ * * * *",
            "*-5 * * * *",
        ] {
            let wrong = Schedule::read(text).unwrap_err();
            assert!(matches!(wrong, Wrong::Value(..)), "{text}");
        }
    }
}
