use super::{handle, jobs::Kind, worker};
use crate::delivery::{Outcome, testing::Client};
use crate::jobs::transact;
use serde_json::{Value, json};
use std::{cell::RefCell, ops::Deref};

const ONE: &str = "us-central1/jobs/one";
const KINDS: [Kind; 2] = [Kind::PubSub, Kind::AppEngine];

struct Jobs(Client);

impl Deref for Jobs {
    type Target = Client;
    fn deref(&self) -> &Client {
        &self.0
    }
}

impl Jobs {
    fn new() -> Self {
        Self(Client::new(handle, "/cloudscheduler/v1"))
    }
    /// Takes one step of a worker. The target answers with code. during runs
    /// while it works. Returns what was sent.
    fn step(&self, kind: Kind, code: u16, during: &dyn Fn()) -> Option<String> {
        let sent = RefCell::new(None);
        let next = worker::run_next(&self.db, &self.clock, kind, &|job| {
            during();
            let text = if let Some(target) = &job.spec.pubsub_target {
                let data = String::from_utf8_lossy(&target.data.0);
                let k = target.attributes.get("k").cloned().unwrap_or_default();
                format!(
                    "{} {data} {k}",
                    target.topic_name.rsplit('/').next().unwrap()
                )
            } else {
                let target = job.spec.app_engine_http_target.as_ref().unwrap();
                let planned = crate::moment::stamp_ms(job.plan.planned);
                format!(
                    "{} {} {} {planned}",
                    target.http_method, target.relative_uri, job.id
                )
            };
            sent.replace(Some(text));
            Ok(Outcome::new(code, "no"))
        });
        next.unwrap();
        sent.take()
    }
    /// Runs all that is due at a time and checks what was sent.
    fn at(&self, time: &str, code: u16, want: &[&str]) {
        self.set(time);
        let mut sent = Vec::new();
        for kind in KINDS {
            sent.extend(std::iter::from_fn(|| self.step(kind, code, &|| ())));
        }
        assert_eq!(sent, want, "at {time}");
    }
    /// What a start of the program does first.
    fn resume(&self) {
        for kind in KINDS {
            transact(&self.db, |tx| worker::resume(tx, &self.clock, kind)).unwrap();
        }
    }
    fn create(&self, job: Value) -> Value {
        self.call(200, "POST", "us-central1/jobs", job)
    }
    fn act(&self, verb: &str) -> Value {
        self.call(200, "POST", &format!("{ONE}:{verb}"), json!({}))
    }
    fn shows(&self, member: &str, want: Value) {
        assert_eq!(self.get(ONE)[member], want, "{member}");
    }
}

fn topic(data: &str) -> Value {
    json!({"topicName": "projects/tenkacloud-local/topics/topic", "data": data, "attributes": {"k": "v"}})
}

#[test]
fn a_job_runs_on_its_schedule_and_retries() {
    let c = Jobs::new();
    let made = c.create(json!({
        "name": "@/jobs/one", "schedule": "*/10 * * * *",
        "appEngineHttpTarget": {"httpMethod": "GET", "relativeUri": "/tick#x"},
        "retryConfig": {"retryCount": 2, "minBackoffDuration": "120s"},
    }));
    assert_eq!(made["scheduleTime"], "2026-01-02T03:10:00Z");
    assert_eq!(made["timeZone"], "UTC");
    c.at("03:09:59", 200, &[]);
    let (first, second) = (
        "GET /tick#x one 2026-01-02T03:10:00Z",
        "GET /tick#x one 2026-01-02T03:20:00Z",
    );
    c.at("03:10:00", 500, &[first]);
    c.shows("scheduleTime", json!("2026-01-02T03:12:00Z"));
    c.shows(
        "status",
        json!({"code": 13, "message": "HTTP status code 500: no"}),
    );
    c.at("03:11:59", 500, &[]);
    c.at("03:12:00", 500, &[first]);
    c.at("03:16:00", 500, &[first]); // The last retry.
    c.shows("scheduleTime", json!("2026-01-02T03:20:00Z"));
    // App Engine is not ready: that does not count, but the next time ends it.
    c.at("03:20:00", 503, &[second]);
    c.at("03:22:00", 503, &[second]);
    c.at("03:26:00", 503, &[second]);
    c.at("03:29:59", 503, &[]);
    c.at("03:30:00", 200, &["GET /tick#x one 2026-01-02T03:30:00Z"]);
    c.shows("status", json!({}));
    c.shows("lastAttemptTime", json!("2026-01-02T03:30:00Z"));

    // A stop skips the times that pass, but not an execution that it interrupted.
    c.set("04:30:00");
    c.resume();
    c.shows("scheduleTime", json!("2026-01-02T04:40:00Z"));
    c.set("04:40:00");
    let stopped = worker::run_next(&c.db, &c.clock, Kind::AppEngine, &|_| Err("the end".into()));
    assert!(stopped.is_err());
    c.set("05:40:00");
    c.resume();
    let old = "GET /tick#x one 2026-01-02T04:40:00Z";
    c.at("05:45:00", 500, &[old]);
    c.at("05:49:00", 200, &[old]); // The retries go on as well.
    c.shows("scheduleTime", json!("2026-01-02T05:50:00Z"));
}

#[test]
fn a_pause_a_run_and_a_change_keep_their_order() {
    let c = Jobs::new();
    let sent = "topic hi v";
    c.create(
        json!({"name": "@/jobs/one", "schedule": "*/10 * * * *", "pubsubTarget": topic("aGk=")}),
    );
    c.call(400, "POST", &format!("{ONE}:resume"), json!({}));
    c.act("pause");
    c.call(400, "POST", &format!("{ONE}:pause"), json!({}));
    c.at("03:10:00", 200, &[]);
    c.act("run");
    c.at("03:10:01", 404, &[sent]);
    c.shows(
        "status",
        json!({"code": 5, "message": "HTTP status code 404: no"}),
    );
    c.shows("state", json!("PAUSED"));
    c.shows("scheduleTime", Value::Null);
    c.at("03:20:00", 200, &[]);
    c.act("resume");
    c.at("03:30:00", 200, &[sent]);
    c.act("run");
    c.at("03:31:00", 200, &[sent]);
    c.shows("scheduleTime", json!("2026-01-02T03:40:00Z"));
    // A change before the worker comes does not take the run away.
    c.act("run");
    c.act("pause");
    c.at("03:32:00", 200, &[sent]);
    c.at("03:40:00", 200, &[]);
    c.act("run");
    c.call(
        200,
        "PATCH",
        &format!("{ONE}?updateMask=description"),
        json!({"description": "d"}),
    );
    c.at("03:41:00", 200, &[sent]);
    c.act("resume");
    c.call(
        400,
        "PATCH",
        &format!("{ONE}?updateMask=state"),
        json!({"state": "PAUSED"}),
    );
    let changed = c.call(
        200,
        "PATCH",
        &format!("{ONE}?updateMask=appEngineHttpTarget,schedule,retryConfig.retryCount"),
        json!({"schedule": "5 4 * * *", "appEngineHttpTarget": {"body": "aGk="}, "retryConfig": {"retryCount": 1}}),
    );
    assert_eq!(changed["pubsubTarget"], Value::Null);
    assert_eq!(changed["scheduleTime"], "2026-01-02T04:05:00Z");
    assert_eq!(changed["appEngineHttpTarget"]["relativeUri"], "/");
    assert_eq!(changed["retryConfig"]["retryCount"], 1);

    // The end of an attempt undoes neither a change that came meanwhile nor a
    // run that was asked for.
    c.set("04:05:00");
    let path = format!("{ONE}?updateMask=schedule");
    c.step(Kind::AppEngine, 500, &|| {
        c.call(200, "PATCH", &path, json!({"schedule": "0 5 * * *"}));
    });
    c.shows("scheduleTime", json!("2026-01-02T05:00:00Z"));
    c.shows("status", json!({}));
    c.set("05:00:00");
    c.step(Kind::AppEngine, 200, &|| {
        c.act("run");
    });
    c.shows("scheduleTime", json!("2026-01-02T05:00:00Z"));
    c.call(200, "DELETE", ONE, Value::Null);
    c.call(404, "GET", ONE, Value::Null);
}

#[test]
fn an_interrupted_run_goes_on_and_a_damaged_job_holds_back_no_other() {
    let c = Jobs::new();
    let target = json!({"topicName": "projects/tenkacloud-local/topics/topic", "data": "aGk="});
    c.create(json!({"name": "@/jobs/bad", "schedule": "* * * * *", "pubsubTarget": target}));
    c.create(json!({"name": "@/jobs/one", "schedule": "0 * * * *", "pubsubTarget": target, "retryConfig": {"retryCount": 1}}));
    c.sql("UPDATE gcp_cloudscheduler_jobs SET spec='{}' WHERE id='bad'");
    c.call(500, "GET", "us-central1/jobs", Value::Null);
    c.act("pause");
    c.set("04:04:05");
    c.act("run");
    let stopped = worker::run_next(&c.db, &c.clock, Kind::PubSub, &|_| Err("the end".into()));
    assert!(stopped.is_err());
    c.resume();
    c.at("04:05:00", 500, &["topic hi "]);
    c.shows("scheduleTime", json!("2026-01-02T04:05:10Z"));
    c.at("04:05:10", 500, &["topic hi "]);
    c.shows("scheduleTime", Value::Null);
    c.at("06:00:00", 200, &[]);
    c.call(200, "DELETE", "us-central1/jobs/bad", Value::Null);
    c.call(404, "DELETE", "us-central1/jobs/bad", Value::Null);
}

#[test]
fn zones_are_names_of_the_database() {
    let c = Jobs::new();
    let job = |zone: &str| json!({"schedule": "30 9 * * *", "timeZone": zone, "pubsubTarget": topic("aGk=")});
    for (zone, at) in [
        ("", "2026-01-02T09:30:00Z"),
        ("utc", "2026-01-02T09:30:00Z"),
        ("Asia/Tokyo", "2026-01-03T00:30:00Z"),
        ("America/New_York", "2026-01-02T14:30:00Z"),
        ("Asia/Kathmandu", "2026-01-02T03:45:00Z"),
    ] {
        assert_eq!(c.create(job(zone))["scheduleTime"], at, "{zone}");
    }
    for zone in [
        "Local",
        "localtime",
        "posixrules",
        "asia/tokyo",
        "../../etc/passwd",
        "Asia",
        "Asia/Nowhere",
    ] {
        c.call(400, "POST", "us-central1/jobs", job(zone));
    }
    for name in jiff_tzdb::available() {
        let (_, file) = jiff_tzdb::get(name).unwrap();
        assert!(super::rules::zone::Zone::read(file).is_some(), "{name}");
    }
}
