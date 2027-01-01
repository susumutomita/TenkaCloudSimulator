//! Through the API and the worker, as a client sees them.
#![allow(clippy::disallowed_methods)] // The tests need the real clock and threads.
use super::*;
use crate::{
    OWNER,
    jobs::{Work, transact},
};
use std::{
    fmt::Write,
    sync::{
        Mutex,
        atomic::{AtomicBool, AtomicU64, Ordering},
    },
    thread,
    time::{Duration, Instant, SystemTime},
};
use worker::Pool;

const ANSWER: &str = r#"[{"r": {"return": "${sys.get_env(\"COLOR\")}"}}]"#;
const SLEEP: &str = r#"[{"s": {"call": "sys.sleep", "args": {"seconds": 1000}}}]"#;
const MOST: (Duration, &str) = (Duration::from_secs(60), "1m0s");

struct Clock(Instant, AtomicU64);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        (self.unix_nanos() / 1_000_000) as i64
    }
    fn unix_nanos(&self) -> i128 {
        let now = SystemTime::now().duration_since(SystemTime::UNIX_EPOCH);
        now.unwrap().as_nanos() as i128
    }
    fn elapsed(&self) -> Duration {
        self.0.elapsed()
    }
    /// Another number for each call.
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        let count = self.1.fetch_add(0x9E37_79B9_7F4A_7C15, Ordering::Relaxed);
        for (i, b) in bytes.iter_mut().enumerate() {
            *b = count.rotate_left(i as u32 * 5).to_be_bytes()[0];
        }
        Ok(())
    }
    fn sleep(&self, _: Duration) -> tenka_sim_core::Task {
        Box::pin(async {})
    }
    fn blocking_sleep(&self, duration: Duration) -> std::result::Result<(), String> {
        thread::sleep(duration);
        Ok(())
    }
    fn spawn(&self, _: tenka_sim_core::Task) {}
    fn log(&self, line: &str) {
        panic!("{line}")
    }
}

struct Fixture {
    db: Mutex<Connection>,
    host: Clock,
}

impl Fixture {
    fn new() -> Self {
        static RUN: AtomicU64 = AtomicU64::new(1);
        let db = Connection::open_in_memory().unwrap();
        db.execute_batch("PRAGMA foreign_keys=ON").unwrap();
        db.execute_batch(include_str!(concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../../generated/schema/default.sql"
        )))
        .unwrap();
        let run = RUN.fetch_add(1 << 20, Ordering::Relaxed);
        Self {
            db: db.into(),
            host: Clock(Instant::now(), run.into()),
        }
    }

    fn send(&self, subject: &str, method: &str, path: &str, body: Value) -> (u16, Value) {
        let body = match body {
            Value::Null => Vec::new(),
            body => body.to_string().into(),
        };
        let request = Request::builder()
            .method(method)
            .uri(path)
            .header("content-type", "application/json")
            .body(body)
            .unwrap();
        let reply = handle(&mut self.db.lock().unwrap(), &self.host, subject, &request);
        let code = reply.status().as_u16();
        (code, serde_json::from_slice(reply.body()).unwrap())
    }

    #[track_caller]
    fn call(&self, code: u16, method: &str, path: &str, body: Value) -> Value {
        let (got, reply) = self.send(OWNER.get(), method, path, body);
        assert_eq!(got, code, "{method} {path}: {:.500}", reply.to_string());
        reply
    }

    #[track_caller]
    fn create(&self, id: &str, source: &str) -> Value {
        let mut body = json!({"sourceContents": source, "labels": {"team": "a"}});
        if source.contains("COLOR") {
            body["userEnvVars"] = json!({"COLOR": "blue"});
        }
        let reply = self.call(200, "POST", &format!("{}?workflowId={id}", base()), body);
        reply["response"].clone()
    }

    /// Begins an execution and returns its path.
    #[track_caller]
    fn start(&self, id: &str, body: Value) -> String {
        let x = self.call(200, "POST", &runs(id), body);
        format!("{EXECUTIONS_PREFIX}{}", x["name"].as_str().unwrap())
    }

    #[track_caller]
    fn get(&self, path: &str) -> Value {
        self.call(200, "GET", path, Value::Null)
    }

    #[track_caller]
    fn until(&self, path: &str, state: &str) -> Value {
        for _ in 0..1000 {
            let x = self.get(path);
            if x["state"] == state {
                return x;
            }
            assert!(x["endTime"].is_null(), "{x}, want {state}");
            thread::sleep(Duration::from_millis(10));
        }
        panic!("{path} did not become {state}")
    }

    fn number(&self, query: &str) -> i64 {
        let db = self.db.lock().unwrap();
        db.query_row(query, [], |r| r.get(0)).unwrap()
    }

    /// Runs the worker while during goes on, and stops it as the end of the
    /// process does.
    fn work(&self, most: (Duration, &'static str), during: impl FnOnce()) {
        struct Close<'a>(&'a AtomicBool);
        impl Drop for Close<'_> {
            fn drop(&mut self) {
                self.0.store(true, Ordering::Relaxed);
            }
        }
        let closing = AtomicBool::new(false);
        thread::scope(|scope| {
            let _close = Close(&closing);
            scope.spawn(|| self.step(&closing, |work| Pool::new(most).run(work)));
            during();
        });
    }

    fn step<T>(&self, closing: &AtomicBool, step: impl FnOnce(&Work<'_>) -> T) -> T {
        step(&Work {
            db: &self.db,
            host: &self.host,
            closing: &|| closing.load(Ordering::Relaxed),
            #[cfg(feature = "python")]
            python: &|| None,
        })
    }
}

fn base() -> String {
    format!("{PREFIX}projects/{PROJECT}/locations/us-central1/workflows")
}
fn runs(id: &str) -> String {
    format!("{EXECUTIONS_PREFIX}projects/{PROJECT}/locations/us-central1/workflows/{id}/executions")
}
fn said(reply: &Value) -> &str {
    reply["error"]["message"].as_str().unwrap()
}

// A stop in a wait changes nothing: the next process repeats what the last one
// did, without a second effect, and goes on.
#[test]
fn an_execution_goes_on_after_a_restart() {
    let f = Fixture::new();
    f.create(
        "sleeper",
        r#"
main:
  params: [args]
  steps:
    - first:
        assign:
          - id: ${uuid.generate()}
          - began: ${sys.now()}
    - short:
        call: sys.sleep
        args: {seconds: 0.2}
    - two:
        parallel:
          branches:
            - long: {call: sys.sleep, args: {seconds: 1}}
            - quick: {assign: [{x: 1}]}
    - r:
        return: {id: "${id}", waited: "${sys.now() - began >= 1.2}", name: "${args.name}"}
"#,
    );
    let mut path = String::new();
    f.work(MOST, || {
        path = f.start("sleeper", json!({"argument": r#"{"name":"a<b"}"#}));
        while f.number("SELECT saved FROM gcp_workflows_executions") < 2 {
            thread::sleep(Duration::from_millis(5));
        }
    });
    let steps = format!("{path}/stepEntries");
    let before = f.get(&steps)["stepEntries"].clone();
    assert_eq!(f.get(&path)["state"], "ACTIVE");
    let before = before.as_array().unwrap();
    assert_eq!(before.len(), 7);
    let mut x = Value::Null;
    f.work(MOST, || x = f.until(&path, "SUCCEEDED"));
    let result: Value = serde_json::from_str(x["result"].as_str().unwrap()).unwrap();
    assert!(valid_id("executions", result["id"].as_str().unwrap()));
    assert_eq!(
        (&result["waited"], &result["name"]),
        (&json!(true), &json!("a<b"))
    );
    assert_eq!(x["labels"], json!({"team": "a"}));
    let end = json!({"currentSteps": [{"routine": "main", "step": "r"}]});
    assert_eq!(x["status"], end);
    assert!(x["duration"].is_string() && x["workflowRevisionId"].is_string());
    let reply = f.get(&steps);
    let after = reply["stepEntries"].as_array().unwrap();
    assert_eq!((after.len(), &reply["totalSize"]), (8, &json!(8)));
    for (a, b) in before.iter().zip(after) {
        assert_eq!(
            (&a["step"], &a["createTime"]),
            (&b["step"], &b["createTime"])
        );
    }
    assert_eq!(after[2]["stepType"], "STEP_PARALLEL_BRANCH");
    let way = json!({"children": ["4", "6"], "next": "4", "previous": "2"});
    assert_eq!(after[2]["navigationInfo"], way);
    assert_eq!(f.get(&format!("{steps}/1")), after[0]);
    f.call(404, "GET", &format!("{steps}/77"), Value::Null);
    f.call(
        200,
        "POST",
        &format!("{path}:deleteExecutionHistory"),
        json!({}),
    );
    assert_eq!(f.get(&steps), json!({}));
}

#[test]
fn a_cancel_makes_room_and_a_delete_takes_all() {
    let f = Fixture::new();
    f.create("sleeper", SLEEP);
    f.create("quick", ANSWER);
    f.work(MOST, || {
        let active: Vec<String> = (0..store::MOST_ACTIVE)
            .map(|_| f.start("sleeper", Value::Null))
            .collect();
        let waiting = f.start("quick", Value::Null);
        thread::sleep(Duration::from_millis(100)); // The worker has seen it.
        let x = f.get(&waiting);
        assert!(x["state"] == "QUEUED" && x["startTime"].is_null(), "{x}");
        let now = json!({"disableConcurrencyQuotaOverflowBuffering": true});
        f.call(429, "POST", &runs("quick"), now);
        let cancel = format!("{}:cancel", active[0]);
        let x = f.call(200, "POST", &cancel, json!({}));
        assert!(x["state"] == "CANCELLED" && x["endTime"].is_string(), "{x}");
        f.call(400, "POST", &cancel, Value::Null);
        assert_eq!(f.until(&waiting, "SUCCEEDED")["result"], r#""blue""#);
        f.call(200, "DELETE", &format!("{}/sleeper", base()), Value::Null);
        f.call(404, "GET", &active[1], Value::Null);
        for table in ["executions", "revisions"] {
            let query =
                format!("SELECT COUNT(*) FROM gcp_workflows_{table} WHERE workflow='sleeper'");
            assert_eq!(f.number(&query), 0);
        }
        // Ten new ones run at once only when the old ones have stopped.
        f.create(
            "short",
            r#"[{"s": {"call": "sys.sleep", "args": {"seconds": 0.1}}}]"#,
        );
        let short: Vec<String> = (0..12).map(|_| f.start("short", Value::Null)).collect();
        for path in short {
            f.until(&path, "SUCCEEDED");
        }
    });
}

#[test]
fn a_changed_source_makes_a_revision() {
    let f = Fixture::new();
    let first = f.create("one", ANSWER)["revisionId"].clone();
    let path = format!("{}/one", base());
    let patch = |mask: &str, body: Value| {
        let path = format!("{path}?updateMask={mask}");
        f.call(200, "PATCH", &path, body)["response"].clone()
    };
    let w = patch("labels,description", json!({"description": "d"}));
    assert!(w["labels"].is_null() && w["revisionId"] == first && w["sourceContents"] == ANSWER);
    let source = |n: i32| json!({"sourceContents": format!(r#"[{{"r": {{"return": {n}}}}}]"#)});
    let second = patch("source_contents", source(2))["revisionId"].clone();
    let (first, second) = (first.as_str().unwrap(), second.as_str().unwrap());
    assert!(first.starts_with("000001-") && second.starts_with("000002-"));
    let old = f.get(&format!("{path}?revisionId={first}"));
    assert!(old["sourceContents"] == ANSWER && old["description"] == "d");
    let page = f.get(&format!("{path}:listRevisions?pageSize=1"));
    assert_eq!(page["workflows"][0]["revisionId"], second);
    let token = page["nextPageToken"].as_str().unwrap();
    let page = f.get(&format!("{path}:listRevisions?pageToken={token}"));
    assert_eq!(page["workflows"][0]["revisionId"], first);
    for i in 0..25 {
        patch("sourceContents", source(i));
    }
    let all = f.get(&format!("{path}:listRevisions"));
    assert_eq!(all["workflows"].as_array().unwrap().len(), 20);
    let operations = base().replace("/workflows", "/operations");
    let operations = f.get(&operations.replace("/operations/v1", "/workflows/v1"));
    let name = operations["operations"][0]["name"].as_str().unwrap();
    assert_eq!(
        f.get(&format!("{PREFIX}{name}"))["metadata"]["verb"],
        "update"
    );
}

#[test]
fn refusals_say_why_and_store_nothing() {
    let f = Fixture::new();
    f.create("one", ANSWER);
    let (new, one) = (
        format!("{}?workflowId=a", base()),
        format!("{}/one", base()),
    );
    let with = |member: &str, value: Value| json!({"sourceContents": ANSWER, member: value});
    let many: Map<String, Value> = (0..21).map(|i| (format!("V{i}"), "x".into())).collect();
    let quoted = |n: usize| json!({"argument": format!("\"{}\"", "x".repeat(n))});
    let deep = json!({"argument": "[".repeat(200) + &"]".repeat(200)});
    for (code, method, path, body, want) in [
        (
            409,
            "POST",
            new.replace("=a", "=one"),
            with("name", "x".into()),
            "already exists",
        ),
        (
            400,
            "POST",
            new.replace("=a", "=1a"),
            with("name", "x".into()),
            "workflowId",
        ),
        (
            400,
            "POST",
            new.clone(),
            json!({}),
            "sourceContents is required",
        ),
        (
            400,
            "POST",
            new.clone(),
            json!({"sourceContents": "- a:\n    call: http.get\n    args: {url: x}"}),
            "failed to build: error in step a: The simulator makes no HTTP requests",
        ),
        (
            400,
            "POST",
            new.clone(),
            with("serviceAccount", "a@b".into()),
            "no service accounts",
        ),
        (
            400,
            "POST",
            new.clone(),
            with("callLogLevel", "LOG_ALL_CALLS".into()),
            "no Cloud Logging",
        ),
        (
            400,
            "POST",
            new.clone(),
            with("userEnvVars", json!({"GOOGLE_X": "1"})),
            "GOOGLE",
        ),
        (
            400,
            "POST",
            new.clone(),
            with("description", "é".repeat(1001).into()),
            "more than 1000 characters",
        ),
        (
            400,
            "POST",
            new.clone(),
            with("userEnvVars", json!({"A": "x".repeat(4095)})),
            "at most 4096 bytes with its name",
        ),
        (
            400,
            "POST",
            new.clone(),
            with("userEnvVars", many.into()),
            "at most 20 environment variables",
        ),
        (
            404,
            "GET",
            format!("{}/none", base()),
            Value::Null,
            "does not exist",
        ),
        (
            400,
            "PATCH",
            format!("{one}?updateMask=name"),
            json!({}),
            "cannot be changed",
        ),
        (
            400,
            "PATCH",
            one,
            json!({"description": "x"}),
            "sourceContents is required",
        ),
        (
            400,
            "POST",
            runs("one"),
            json!({"argument": "{"}),
            "must be a JSON text",
        ),
        (400, "POST", runs("one"), quoted(512 << 10), "larger than"),
        (
            400,
            "POST",
            runs("one"),
            quoted((256 << 10) + 1),
            "The string is larger than",
        ),
        (400, "POST", runs("one"), deep, "at most 100 lists and maps"),
        (404, "POST", runs("none"), json!({}), "does not exist"),
        (
            501,
            "GET",
            runs("one") + "/00000000-0000-0000-0000-000000000000:exportData",
            Value::Null,
            "export",
        ),
        (400, "GET", base() + "?filter=x", Value::Null, "filter"),
    ] {
        let reply = f.call(code, method, &path, body);
        assert!(said(&reply).contains(want), "{method} {path}: {reply}");
    }
    for path in [format!("{}/none", base()), runs("one")] {
        let (code, reply) = f.send("someone", "GET", &path, Value::Null);
        assert_eq!(
            (code, &reply["error"]["status"]),
            (403, &json!("PERMISSION_DENIED"))
        );
    }
    let left = "SELECT (SELECT COUNT(*) FROM gcp_workflows)+(SELECT COUNT(*) FROM gcp_workflows_executions)";
    assert_eq!(f.number(left), 1);
}

#[test]
fn the_store_is_bounded() {
    let f = Fixture::new();
    f.create("one", ANSWER);
    let argument = json!({"argument": format!("\"{}\"", "x".repeat(256 << 10))});
    for _ in 0..31 {
        f.start("one", argument.clone());
    }
    let reply = f.call(429, "POST", &runs("one"), argument);
    assert!(
        said(&reply).contains("are larger than the limit"),
        "{reply}"
    );
    for _ in 31..110 {
        f.start("one", Value::Null);
    }
    let reply = f.call(429, "POST", &runs("one"), Value::Null);
    assert!(said(&reply).contains("100 executions wait"), "{reply}");
    f.call(200, "DELETE", &format!("{}/one", base()), Value::Null);

    let line = format!("\n#{}", "x".repeat(99));
    let large = ANSWER.to_owned() + &line.repeat((128 << 10) / line.len() - 1);
    let count = (4 << 20) / large.len();
    for i in 0..count {
        f.create(&format!("large{i}"), &large);
    }
    let more = format!("{}?workflowId=more", base());
    let reply = f.call(429, "POST", &more, json!({"sourceContents": large}));
    assert!(
        said(&reply).contains("bytes of source and environment variables in all"),
        "{reply}"
    );
    f.call(200, "DELETE", &format!("{}/large0", base()), Value::Null);
    for i in count - 1..100 {
        f.create(&format!("small{i}"), ANSWER);
    }
    let reply = f.call(429, "POST", &more, json!({"sourceContents": ANSWER}));
    assert!(said(&reply).contains("at most 100 workflows"), "{reply}");
    f.call(404, "GET", &format!("{}/more", base()), Value::Null);
}

/// A source whose every step takes much time.
fn busy(rest: &str) -> String {
    let mut map = String::new();
    for i in 0..8000 {
        write!(map, "{}\"p{i}\":1", if i > 0 { "," } else { "" }).unwrap();
    }
    format!(r#"[{{"a":{{"assign":[{{"m":{{{map}}}}}]}}}},{rest}]"#)
}

#[test]
fn a_run_that_computes_can_be_stopped() {
    let f = Fixture::new();
    let id = r#"{"x":"${uuid.generate()}"}"#;
    f.create(
        "busy",
        &format!(r#"[{{"b":{{"assign":[{id},{id},{id}],"next":"b"}}}}]"#),
    );
    let computes = |path: &str| {
        thread::sleep(Duration::from_millis(50));
        let x = f.get(path);
        assert_eq!(x["state"], "ACTIVE", "it ended by itself: {x}");
    };
    let (mut path, mut stopped) = (String::new(), Instant::now());
    f.work(MOST, || {
        let first = f.start("busy", Value::Null);
        computes(&first);
        f.call(200, "POST", &format!("{first}:cancel"), Value::Null);
        path = f.start("busy", Value::Null);
        computes(&path);
        stopped = Instant::now();
    });
    assert!(stopped.elapsed() < Duration::from_secs(2));
    f.work((Duration::from_millis(50), "50ms"), || {
        let x = f.until(&path, "FAILED")["error"].to_string();
        assert!(x.contains("computed for more than 50ms"), "{x}");
    });
}

#[test]
fn waits_give_no_more_time_to_compute() {
    let f = Fixture::new();
    f.create("one", &busy(r#"{"b":{"for":{"value":"i","range":[1,75],"steps":[{"k":{"assign":[{"l":"${keys(m)}"}]}},{"s":{"call":"sys.sleep","args":{"seconds":0.01}}}]}}}"#));
    f.work((Duration::from_millis(60), "60ms"), || {
        let x = f.until(&f.start("one", Value::Null), "FAILED")["error"].to_string();
        assert!(x.contains("computed for more than 60ms"), "{x}");
    });
}

// An execution whose runs all stop, as when it brings down the process, fails.
#[test]
fn an_execution_does_not_stop_the_simulator_forever() {
    let f = Fixture::new();
    f.create("one", ANSWER);
    let path = f.start("one", Value::Null);
    for _ in 0..10 {
        let job = f.step(&AtomicBool::new(false), |work| Pool::new(MOST).take(work));
        assert!(job.unwrap().is_some());
    }
    f.work(MOST, || {
        let x = f.until(&path, "FAILED")["error"].to_string();
        assert!(x.contains("in each of 10 runs"), "{x}");
    });
}

// The history has room for new executions, however many ended before, and the
// one that ended last stays, however old it is.
#[test]
fn the_history_is_bounded() {
    let f = Fixture::new();
    f.create("one", ANSWER);
    let end = |i: usize, result: String| {
        transact(&f.db, |tx| {
            let new = store::New {
                argument: &i.to_string(),
                ..Default::default()
            };
            let x = store::start(tx, &f.host, "us-central1", "one", &new)?;
            let how = store::Outcome {
                state: "SUCCEEDED",
                result,
                error: Value::Null,
            };
            store::finish(tx, &f.host, x.seq, &how)
        })
        .unwrap()
    };
    let old: Vec<String> = (0..2).map(|_| f.start("one", Value::Null)).collect();
    for i in 0..202 {
        assert!(end(i, "1".into()));
    }
    let count = "SELECT COUNT(*) FROM gcp_workflows_executions";
    assert_eq!(f.number(count), 202);
    let change = "UPDATE gcp_workflows_executions SET ended=substr(ended,1,19)||iif(seq%2,'Z','.5Z') WHERE ended<>''";
    f.db.lock().unwrap().execute(change, []).unwrap();
    f.call(200, "POST", &format!("{}:cancel", old[0]), Value::Null);
    assert_eq!(f.number(count), 201);
    // The same when the others take all the room and the clock went back since.
    let change = "UPDATE gcp_workflows_executions SET size=16<<20, ended='2999-01-02T03:04:05Z' WHERE ended<>''";
    f.db.lock().unwrap().execute(change, []).unwrap();
    f.call(200, "POST", &format!("{}:cancel", old[1]), Value::Null);
    assert_eq!(f.get(&old[1])["state"], "CANCELLED");
    f.db.lock()
        .unwrap()
        .execute("DELETE FROM gcp_workflows_executions", [])
        .unwrap();
    for i in 0..2 {
        end(i, "1".repeat((16 << 20) * 2 / 3));
    }
    let page = f.get(&format!("{}?view=FULL", runs("one")));
    assert_eq!(page["executions"].as_array().unwrap().len(), 1);
    assert_eq!(page["executions"][0]["argument"], "1");
}

#[test]
fn an_event_starts_an_execution() {
    let f = Fixture::new();
    f.create(
        "one",
        "main:\n  params: [e]\n  steps:\n    - r: {return: \"${e.type}\"}\n",
    );
    f.work(MOST, || {
        let found = |id| exists(&f.db.lock().unwrap(), "us-central1", id).unwrap();
        assert!(found("one") && !found("two"));
        let event = r#"{"type":"t"}"#;
        transact(&f.db, |tx| start(tx, &f.host, "us-central1", "one", event)).unwrap();
        notify();
        let x = f.get(&runs("one"))["executions"][0]["name"].clone();
        let path = format!("{EXECUTIONS_PREFIX}{}", x.as_str().unwrap());
        assert_eq!(f.until(&path, "SUCCEEDED")["result"], r#""t""#);
    });
}
