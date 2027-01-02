//! A launched job counts the words of the objects of its pattern and writes
//! what the counters say, as the tests of the Go package asked of it.
use http::Request;
use rusqlite::Connection;
use serde_json::{Value, json};
use std::{
    sync::Mutex,
    sync::atomic::{AtomicI64, AtomicU64, Ordering},
    time::Duration,
};
use tenka_sim_core::{Host, Task};
use tenka_sim_gcp::{OWNER, dataflow, jobs, schema, storage::source};

/// Every look at the clock is a microsecond later, and every look at the
/// stopwatch the given seconds.
struct Clock {
    now: AtomicI64,
    pace: AtomicU64,
    passed: AtomicU64,
}
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        (self.unix_nanos() / 1_000_000) as i64
    }
    fn unix_nanos(&self) -> i128 {
        i128::from(self.now.fetch_add(1000, Ordering::Relaxed))
    }
    fn elapsed(&self) -> Duration {
        let pace = self.pace.load(Ordering::Relaxed);
        Duration::from_secs(self.passed.fetch_add(pace, Ordering::Relaxed))
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
        bytes.fill(self.now.load(Ordering::Relaxed) as u8);
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
    fn log(&self, _: &str) {}
}

const PROJECT: &str = "/dataflow/v1b3/projects/tenkacloud-local/";
const TEMPLATE: &str = "gs://dataflow-templates-us-east1/latest/Word_Count";
const INPUT: &str = "gs://texts/in/*";
const OUTPUT: &str = "gs://texts/out/counts";

struct Local {
    db: Mutex<Connection>,
    clock: Clock,
}

impl Local {
    fn new(objects: &[(&str, &str)]) -> Self {
        let mut db = Connection::open_in_memory().unwrap();
        db.execute_batch(include_str!("../../../generated/schema/default.sql"))
            .unwrap();
        let clock = Clock {
            now: AtomicI64::new(1_767_225_600_000_000_000),
            pace: AtomicU64::new(0),
            passed: AtomicU64::new(0),
        };
        let tx = db.transaction().unwrap();
        schema::bind(&tx, &clock).unwrap();
        tx.execute("INSERT INTO gcp_storage_buckets SELECT environment,'texts',id,'US','2026-01-01T00:00:00Z' FROM gcp_storage_projects", []).unwrap();
        for (name, text) in objects {
            source::write_text(&tx, &clock, "texts", name, text.as_bytes()).unwrap();
        }
        tx.commit().unwrap();
        Self {
            db: db.into(),
            clock,
        }
    }

    /// The answer, which must have the code and hold the text. path is that
    /// behind the location, or behind the project after a slash.
    fn call(&self, code: u16, request: &str, body: &str, holds: &str) -> Value {
        let (method, path) = request.split_once(' ').unwrap();
        let path = match path.strip_prefix('/') {
            Some(path) => format!("{PROJECT}{path}"),
            None => format!("{PROJECT}locations/us-east1/{path}"),
        };
        let asked = Request::builder()
            .method(method)
            .uri(path)
            .header("content-type", "application/json")
            .body(body.as_bytes().to_vec())
            .unwrap();
        let mut db = self.db.lock().unwrap();
        let reply = dataflow::handle(&mut db, &self.clock, OWNER.get(), &asked);
        let text = String::from_utf8_lossy(reply.body());
        assert!(
            reply.status() == code && text.contains(holds),
            "{request} {body:.300}: {} {text}, not {code} {holds}",
            reply.status()
        );
        serde_json::from_str(&text).unwrap()
    }

    fn launch(&self, name: &str, input: &str, output: &str) -> String {
        let reply = self.call(200, &launched(""), &body(name, input, output, ""), "QUEUED");
        reply["job"]["id"].as_str().unwrap().into()
    }

    fn run(&self) -> jobs::Next {
        self.run_until(false)
    }

    fn run_until(&self, closing: bool) -> jobs::Next {
        (dataflow::WORKER.step)(&jobs::Work {
            db: &self.db,
            host: &self.clock,
            closing: &|| closing,
            #[cfg(feature = "python")]
            python: &|| None,
        })
        .unwrap()
    }

    /// As if the program had stopped, or a caller came, during the run.
    fn begin(&self) {
        let sql = "UPDATE gcp_dataflow_jobs SET state='RUNNING',attempts=1,started=updated WHERE state='QUEUED'";
        assert_eq!(self.db.lock().unwrap().execute(sql, []).unwrap(), 1);
    }

    fn output(&self, name: &str) -> Option<String> {
        let mut db = self.db.lock().unwrap();
        let tx = db.transaction().unwrap();
        let object = source::read_object(&tx, "texts", name, 1 << 20).ok()?;
        Some(String::from_utf8(object.data).unwrap())
    }
}

fn launched(more: &str) -> String {
    format!("POST templates:launch?gcsPath={TEMPLATE}{more}")
}

fn body(name: &str, input: &str, output: &str, rest: &str) -> String {
    let parameters = json!({"inputFile": input, "output": output});
    format!(r#"{{"jobName":"{name}","parameters":{parameters}{rest}}}"#)
}

const CANCEL: &str = r#"{"requestedState":"JOB_STATE_CANCELLED"}"#;

#[test]
fn a_job_counts_over_cloud_storage_and_writes_once() {
    let local = Local::new(&[
        ("in/a.txt", "\u{feff}Don't stop, stop\r\n \t\nStop 2x"),
        ("in/b.txt", "caf\u{e9} stop\r"),
        ("in/deep/c.txt", "hidden"),
        ("in/", "folder"),
    ]);
    let dry = body("count", INPUT, OUTPUT, "");
    assert_eq!(
        local.call(200, &launched("&validateOnly=true"), &dry, ""),
        json!({})
    );
    let id = local.launch("count", INPUT, OUTPUT);
    for input in [INPUT, "gs://texts/other"] {
        let again = body("count", input, OUTPUT, "");
        let refused = local.call(409, &launched(""), &again, "ALREADY_EXISTS");
        assert!(refused.to_string().contains(&id));
    }
    local.begin();
    assert_eq!(local.run(), jobs::Next::Step);
    assert_eq!(
        local.output("out/counts-00000-of-00001").unwrap(),
        "Don't: 1\nStop: 1\ncaf: 1\nstop: 3\nx: 1\n"
    );
    let job = local.call(200, &format!("GET jobs/{id}"), "", "JOB_STATE_DONE");
    assert!(job["startTime"].is_string());
    let path = format!("GET jobs/{id}/messages?minimumImportance=JOB_MESSAGE_WARNING");
    local.call(200, &path, "", "The pipeline starts again.");
    let metrics = local.call(200, &format!("GET jobs/{id}/metrics"), "", "");
    let counters: Vec<_> = metrics["metrics"]
        .as_array()
        .unwrap()
        .iter()
        .map(|m| m["scalar"].as_i64().unwrap())
        .collect();
    // Empty lines, lines, words, distinct words twice, then the objects.
    assert_eq!(counters, [1, 4, 7, 5, 5, 2, 42, 1, 37]);

    local.launch("missing", "gs://texts/none*", OUTPUT);
    local.run();
    let waiting = format!("PUT jobs/{}", local.launch("waiting", INPUT, OUTPUT));
    local.call(200, &waiting, CANCEL, "JOB_STATE_CANCELLED");
    local.call(400, &waiting, CANCEL, "FAILED_PRECONDITION");
    assert_eq!(local.run(), jobs::Next::Bell);
    let mut token = String::new();
    for name in ["waiting", "missing", "count"] {
        let path = format!("GET jobs?filter=TERMINATED&pageSize=1&pageToken={token}");
        let page = local.call(200, &path, "", name);
        token = page["nextPageToken"].as_str().unwrap_or_default().into();
    }
    assert_eq!(token, "");

    let asked = Request::get(format!("{PROJECT}jobs/none"))
        .body(vec![])
        .unwrap();
    let mut db = local.db.lock().unwrap();
    let denied = dataflow::handle(&mut db, &local.clock, "someone", &asked);
    assert_eq!(denied.status(), 403);
    assert_eq!(
        denied.headers()["x-simulator-gcp-permission"],
        "dataflow.jobs.get"
    );
}

#[test]
fn a_launch_that_the_template_cannot_do_is_refused() {
    let local = Local::new(&[]);
    let long = format!("{OUTPUT}{}", "n".repeat(1200));
    for (input, output, rest, why) in [
        ("texts/in", OUTPUT, "", "must be gs://BUCKET/PATTERN"),
        ("gs://texts/[", OUTPUT, "", "is not a valid pattern."),
        (INPUT, "gs://texts", "", "must be gs://BUCKET/PREFIX."),
        (INPUT, &long, "", "A gs:// path has at most"),
        (
            INPUT,
            OUTPUT,
            r#","environment":{"tempLocation":"tmp"}"#,
            "must be a gs:// path.",
        ),
        (
            INPUT,
            OUTPUT,
            r#","environment":{"enableStreamingEngine":true}"#,
            "environment has a setting that is not supported",
        ),
        (
            INPUT,
            OUTPUT,
            r#","environment":{"additionalUserLabels":{"a":"","a":""}}"#,
            "Labels must be an object of texts",
        ),
        (
            INPUT,
            OUTPUT,
            r#","environment":{"additionalUserLabels":{"A":""}}"#,
            "A label key must match",
        ),
        (
            INPUT,
            OUTPUT,
            r#","environment":{"numWorkers":3}"#,
            "It has no worker VM",
        ),
        (
            INPUT,
            OUTPUT,
            r#","update":true"#,
            "Only a streaming job can be updated",
        ),
        (
            INPUT,
            OUTPUT,
            r#","gcsPath":"gs://a/b""#,
            "takes gcsPath from the query",
        ),
    ] {
        local.call(400, &launched(""), &body("count", input, output, rest), why);
    }
    let good = body("count", INPUT, OUTPUT, "");
    let made = |rest: &str| body("count", INPUT, OUTPUT, rest);
    let elsewhere = made(&format!(
        r#","gcsPath":"{TEMPLATE}","location":"us-central1""#
    ));
    let other = "POST templates:launch?gcsPath=gs://dataflow-templates/latest/GCS_Text_to_BigQuery";
    for (code, request, body, why) in [
        (
            400,
            launched(""),
            made("").replace("count\"", "Count\""),
            "jobName must match",
        ),
        (
            400,
            launched("&validateOnly=maybe"),
            good.clone(),
            "must be true or false.",
        ),
        (
            400,
            launched("&dynamicTemplate.gcsPath=gs://a/b"),
            good.clone(),
            "A dynamic template",
        ),
        (400, other.into(), good.clone(), "gcsPath must be"),
        (
            400,
            "POST templates".into(),
            made(r#","update":false"#),
            "has no member update.",
        ),
        (
            400,
            "POST templates".into(),
            good.clone(),
            "gcsPath is required.",
        ),
        (
            400,
            "POST templates".into(),
            elsewhere,
            "differs from that of the path.",
        ),
        (
            501,
            "POST jobs".into(),
            "{}".into(),
            "the steps that a pipeline SDK made",
        ),
        (
            501,
            "GET snapshots".into(),
            String::new(),
            "does not serve this Dataflow method.",
        ),
        (
            400,
            "GET /locations/europe-west9/jobs".into(),
            String::new(),
            "only in us-central1, us-east1,",
        ),
        (
            400,
            "GET jobs?why=1".into(),
            String::new(),
            "is not supported by this method",
        ),
        (
            400,
            "GET jobs?name=a&name=b".into(),
            String::new(),
            "must appear once.",
        ),
        (
            400,
            "GET jobs?filter=SOME".into(),
            String::new(),
            "filter must be one of UNKNOWN, ALL,",
        ),
        (
            400,
            "GET jobs?pageSize=x".into(),
            String::new(),
            "pageSize must be a whole number",
        ),
        (
            400,
            "GET jobs?pageToken=x".into(),
            String::new(),
            "The page token is not one of this list",
        ),
        (
            400,
            "GET /jobs:aggregated?name=a".into(),
            String::new(),
            "does not filter by name.",
        ),
        (
            400,
            "GET jobs".into(),
            "{}".into(),
            "The request body must be empty.",
        ),
        (
            404,
            "GET jobs/none".into(),
            String::new(),
            "There is no job",
        ),
        (
            400,
            "PUT jobs/none?updateMask=a".into(),
            "{}".into(),
            "updateMask changes the settings",
        ),
        (
            400,
            "PUT jobs/none".into(),
            "{}".into(),
            "requestedState must be",
        ),
    ] {
        local.call(code, &request, &body, why);
    }
}

#[test]
fn a_job_fails_with_its_reason_and_a_cancelled_one_writes_nothing() {
    let local = Local::new(&[("in/a.txt", "one two"), ("zip/a.gz", "one two")]);
    let long = format!("gs://texts/{}", "\u{e9}".repeat(512));
    for (input, output, why) in [
        (
            "gs://texts/zip/*",
            OUTPUT,
            "does not decompress the input zip/a.gz.",
        ),
        ("gs://none/*", OUTPUT, "No files matched spec: gs://none/*."),
        (INPUT, "gs://none/n", "does not exist in this project: none"),
        (INPUT, &long, "or the name is too long."),
    ] {
        let id = local.launch("count", input, output);
        local.run();
        local.call(200, &format!("GET jobs/{id}"), "", "JOB_STATE_FAILED");
        let path = format!("GET jobs/{id}/messages?minimumImportance=JOB_MESSAGE_ERROR");
        local.call(200, &path, "", why);
    }
    let id = local.launch("count", INPUT, OUTPUT);
    local.call(200, "GET /jobs:aggregated?filter=ACTIVE", "", &id);
    local.begin();
    for _ in 0..2 {
        let path = format!("PUT jobs/{id}");
        local.call(200, &path, CANCEL, "JOB_STATE_CANCELLING");
    }
    local.run();
    local.call(200, &format!("GET jobs/{id}"), "", "JOB_STATE_CANCELLED");
    assert!(local.output("out/counts-00000-of-00001").is_none());

    // A run that the end of the program stops is left to the next start.
    let id = local.launch("count", INPUT, OUTPUT);
    local.run_until(true);
    local.call(200, &format!("GET jobs/{id}"), "", "JOB_STATE_RUNNING");
    local.clock.pace.store(61, Ordering::Relaxed);
    local.run();
    let path = format!("GET jobs/{id}/messages");
    local.call(200, &path, "", "over the limit of the simulator, 1m0s.");
    local.clock.pace.store(0, Ordering::Relaxed);

    // A job whose document is broken ends, and the next one runs.
    local.launch("broken", INPUT, OUTPUT);
    let sql = "UPDATE gcp_dataflow_jobs SET spec='{' WHERE name='broken'";
    local.db.lock().unwrap().execute(sql, []).unwrap();
    local.launch("next", INPUT, OUTPUT);
    local.run();
    local.run();
    assert_eq!(
        local.output("out/counts-00000-of-00001").unwrap(),
        "one: 1\ntwo: 1\n"
    );
}
