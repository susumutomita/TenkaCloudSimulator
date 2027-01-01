use super::{handle, worker::send_next};
use crate::delivery::{Outcome, Target, testing::Client};
use crate::jobs::Next;
use serde_json::{Value, json};
use std::{cell::RefCell, collections::BTreeMap};

const JOBS: &str = "us-central1/queues/jobs";
const HOUR: i64 = 3_600_000;

struct Queues {
    client: Client,
    sent: RefCell<Option<Target>>,
}
type Headers = BTreeMap<String, String>;

impl std::ops::Deref for Queues {
    type Target = Client;
    fn deref(&self) -> &Client {
        &self.client
    }
}

impl Queues {
    fn new() -> Self {
        Self {
            client: Client::new(handle, "/cloudtasks/v2"),
            sent: RefCell::new(None),
        }
    }
    /// Takes one step of the worker. The application answers with code. during
    /// runs while it works.
    fn step(&self, code: u16, during: &dyn Fn()) -> (Next, Option<Headers>) {
        let with = RefCell::new(None);
        let next = send_next(&self.db, &self.clock, &|target, marks| {
            during();
            let mut headers = target.headers.clone();
            headers.extend(
                marks
                    .iter()
                    .map(|(name, value)| ((*name).into(), value.clone())),
            );
            with.replace(Some(headers));
            self.sent.replace(Some(target.clone()));
            Ok(Outcome::new(code, "said the application"))
        });
        (next.unwrap(), with.take())
    }
    fn idle(&self) {
        assert!(
            self.step(200, &|| ()).1.is_none(),
            "a task was sent too early"
        );
    }
    /// Makes the attempt that is due, and none before the time passes.
    fn send(&self, after: i64, code: u16) -> Headers {
        if after > 0 {
            self.pass(after - 1);
            self.idle();
            self.pass(1);
        }
        self.step(code, &|| ()).1.expect("nothing was sent")
    }
    fn create(&self, queue: Value) -> Value {
        self.call(200, "POST", "us-central1/queues", queue)
    }
    fn add(&self, queue: &str, task: Value) {
        let path = format!("us-central1/queues/{queue}/tasks");
        self.call(200, "POST", &path, json!({ "task": task }));
    }
    fn named(&self, id: &str) {
        let name = format!("@/queues/jobs/tasks/{id}");
        self.add("jobs", json!({"name": name, "appEngineHttpRequest": {}}));
    }
}

#[test]
fn a_task_is_sent_until_a_reply_is_a_success() {
    let q = Queues::new();
    let made = q.create(json!({
        "name": "@/queues/jobs", "retryConfig": {"minBackoff": "2s", "maxBackoff": "5s", "maxDoublings": 1},
        "appEngineRoutingOverride": {"service": "worker", "version": "v1"},
    }));
    assert_eq!(made["state"], "RUNNING");
    assert_eq!(made["retryConfig"]["maxAttempts"], 100);
    let linear = q.create(json!({"name": "@/queues/linear", "retryConfig": {"maxDoublings": 0}}));
    assert_eq!(linear["retryConfig"]["maxDoublings"], 0);

    let tasks = format!("{JOBS}/tasks");
    let task = json!({"task": {
        "name": "@/queues/jobs/tasks/one", "scheduleTime": "2026-01-02T03:04:15Z",
        "appEngineHttpRequest": {
            "relativeUri": "/work?n=1", "body": "aGk=", "headers": {"x-note": "n"},
            "appEngineRouting": {"service": "other"},
        },
    }});
    q.call(200, "POST", &tasks, task.clone());
    q.call(409, "POST", &tasks, task.clone());
    let first = q.send(10_000, 500);
    let sent = q.sent.take().unwrap();
    assert_eq!(sent.app_engine_routing.unwrap().service, "worker");
    assert_eq!(
        (sent.http_method.as_str(), sent.relative_uri.as_str()),
        ("POST", "/work?n=1")
    );
    assert_eq!(sent.body.0, b"hi");
    for (name, value) in [
        ("x-note", "n"),
        ("Content-Type", "application/octet-stream"),
        ("X-AppEngine-QueueName", "jobs"),
        ("X-AppEngine-TaskName", "one"),
        ("X-AppEngine-TaskRetryCount", "0"),
        ("X-AppEngine-TaskExecutionCount", "0"),
        ("X-AppEngine-TaskETA", "1767323055.000000"),
    ] {
        assert_eq!(first[name], value, "{name}");
    }
    assert!(!first.contains_key("X-AppEngine-TaskPreviousResponse"));
    let second = q.send(2000, 404);
    assert_eq!(second["X-AppEngine-TaskRetryCount"], "1");
    assert_eq!(second["X-AppEngine-TaskExecutionCount"], "1");
    assert_eq!(second["X-AppEngine-TaskPreviousResponse"], "500");

    let got = q.get(&format!("{tasks}/one?responseView=FULL"));
    assert_eq!(
        (&got["dispatchCount"], &got["responseCount"]),
        (&json!(2), &json!(2))
    );
    assert_eq!(
        got["lastAttempt"]["responseStatus"],
        json!({"code": 5, "message": "HTTP status code 404: said the application"})
    );
    assert_eq!(got["scheduleTime"], "2026-01-02T03:04:21Z");
    assert_eq!(got["appEngineHttpRequest"]["body"], "aGk=");
    let listed = &q.get(&tasks)["tasks"][0];
    assert_eq!(listed["view"], "BASIC");
    assert_eq!(listed["appEngineHttpRequest"]["body"], Value::Null);
    q.send(4000, 200);
    q.call(404, "GET", &format!("{tasks}/one"), Value::Null);
    q.pass(HOUR - 60_000);
    q.call(409, "POST", &tasks, task.clone());
    q.pass(60_000);
    q.call(200, "POST", &tasks, task);
}

#[test]
fn a_pause_and_the_rate_hold_back_all_but_a_run_by_hand() {
    let q = Queues::new();
    let slow =
        json!({"rateLimits": {"maxDispatchesPerSecond": 0.5}, "retryConfig": {"maxAttempts": 1}});
    q.call(200, "PATCH", JOBS, slow);
    let add = |id: &str| {
        q.named(id);
        q.pass(1);
    };
    add("a");
    add("b");
    q.call(200, "POST", &format!("{JOBS}:pause"), json!({}));
    q.idle();
    q.call(200, "POST", &format!("{JOBS}/tasks/b:run"), json!({}));
    assert_eq!(q.send(0, 500)["X-AppEngine-TaskName"], "b");
    // The only attempt failed.
    q.call(404, "GET", &format!("{JOBS}/tasks/b"), Value::Null);
    q.call(200, "POST", &format!("{JOBS}:resume"), json!({}));
    add("c");
    q.send(0, 200);
    assert_eq!(q.send(2000, 200)["X-AppEngine-TaskName"], "c");

    // Queues take turns: a full one does not hold back the others.
    q.create(json!({"name": "@/queues/full"}));
    q.create(json!({"name": "@/queues/late"}));
    for queue in ["full", "full", "full", "late"] {
        q.add(queue, json!({"appEngineHttpRequest": {}}));
        q.pass(1);
    }
    let turns = [(); 4].map(|()| q.send(0, 200)["X-AppEngine-QueueName"].clone());
    assert_eq!(turns, ["full", "late", "full", "full"]);
    add("d");
    let purged = q.call(200, "POST", &format!("{JOBS}:purge"), json!({}));
    assert!(purged["purgeTime"].is_string());
    assert_eq!(q.get(&format!("{JOBS}/tasks")), json!({}));
}

#[test]
fn an_attempt_that_a_stop_interrupts_is_made_again() {
    let q = Queues::new();
    let failed = |q: &Queues| {
        let stopped = send_next(&q.db, &q.clock, &|_, _| Err("the program ends".into()));
        assert!(stopped.is_err());
    };
    q.create(json!({"name": "@/queues/jobs"}));
    q.named("one");
    failed(&q);
    let again = q.send(0, 500);
    assert_eq!(again["X-AppEngine-TaskRetryCount"], "1");
    assert_eq!(again["X-AppEngine-TaskExecutionCount"], "0");
    // A task that is deleted while it is sent stays deleted.
    q.pass(HOUR);
    let one = format!("{JOBS}/tasks/one");
    q.step(500, &|| {
        q.call(200, "DELETE", &one, Value::Null);
    });
    q.call(404, "GET", &one, Value::Null);

    // So does a run by hand in a paused queue, and once more when a caller asked
    // again during the attempt.
    q.call(200, "POST", &format!("{JOBS}:pause"), json!({}));
    q.named("two");
    let run = format!("{JOBS}/tasks/two:run");
    q.call(200, "POST", &run, json!({}));
    failed(&q);
    let (_, again) = q.step(500, &|| {
        q.call(200, "POST", &run, json!({}));
    });
    assert_eq!(again.unwrap()["X-AppEngine-TaskRetryCount"], "1");
    q.send(0, 500);
    q.pass(HOUR);
    q.idle();
    q.call(200, "DELETE", JOBS, Value::Null);
    q.call(404, "GET", JOBS, Value::Null);
}

#[test]
fn a_queue_or_task_that_cannot_be_read_holds_back_no_other() {
    let q = Queues::new();
    let task = || json!({"appEngineHttpRequest": {}});
    q.create(json!({"name": "@/queues/bad"}));
    q.create(json!({"name": "@/queues/jobs", "rateLimits": {"maxDispatchesPerSecond": "1e-300"}}));
    for queue in ["bad", "jobs", "jobs"] {
        q.add(queue, task());
    }
    q.sql("UPDATE gcp_cloudtasks_queues SET spec='{}' WHERE id='bad'");
    q.call(500, "GET", "us-central1/queues/bad", Value::Null);
    q.send(0, 200);
    q.pass(HOUR);
    q.idle();
    q.sql("UPDATE gcp_cloudtasks_tasks SET spec='' WHERE queue=(SELECT seq FROM gcp_cloudtasks_queues WHERE id='jobs')");
    q.call(
        200,
        "PATCH",
        JOBS,
        json!({"rateLimits": {"maxDispatchesPerSecond": 5}}),
    );
    q.add("jobs", task());
    q.pass(1000);
    q.idle();
    q.send(0, 200);
    q.idle();
    assert!(
        q.clock
            .log
            .borrow()
            .iter()
            .any(|line| line.contains("leaves out a task: the stored task"))
    );
    // Its age ends it.
    q.pass(31 * 24 * HOUR);
    q.idle();
    q.call(200, "DELETE", "us-central1/queues/bad", Value::Null);
    q.call(404, "DELETE", "us-central1/queues/bad", Value::Null);
    assert_eq!(q.get(&format!("{JOBS}/tasks")), json!({}));
}

#[test]
fn a_full_queue_and_an_application_elsewhere_are_refused() {
    let q = Queues::new();
    let task = || json!({"task": {"appEngineHttpRequest": {}}});
    q.create(json!({"name": "@/queues/jobs"}));
    let elsewhere = q.call(400, "POST", "us-east1/queues/jobs/tasks", task());
    assert_eq!(elsewhere["error"]["status"], "FAILED_PRECONDITION");
    let tasks = format!("{JOBS}/tasks");
    q.call(200, "POST", &tasks, task());
    q.sql("WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM n WHERE i<1000)
        INSERT INTO gcp_cloudtasks_tasks(queue,id,named,bytes,created,due,spec,body) SELECT queue,'more'||i,0,bytes,created,due,spec,body FROM gcp_cloudtasks_tasks, n");
    q.call(429, "POST", &tasks, task());
}
