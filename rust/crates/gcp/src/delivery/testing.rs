//! A project with an App Engine application in us-central1, and a clock that the
//! test sets.
use super::*;
use http::{Request, Response};
use serde_json::json;
use std::{cell::Cell, cell::RefCell, sync::Mutex, time::Duration};
use tenka_sim_core::{Host, Task};

type Handle = fn(&mut Connection, &dyn Host, &str, &Request<Vec<u8>>) -> Response<Vec<u8>>;

pub struct Client {
    pub db: Mutex<Connection>,
    pub clock: Clock,
    handle: Handle,
    /// The path up to the location of the resources.
    prefix: &'static str,
}

pub struct Clock {
    pub now: Cell<i64>,
    pub log: RefCell<Vec<String>>,
}

impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        self.now.get()
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(self.log.borrow().len() as u8);
        self.log("random");
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
    fn log(&self, line: &str) {
        self.log.borrow_mut().push(line.into());
    }
}

/// A time of 2 January 2026, in milliseconds.
pub fn at(time: &str) -> i64 {
    let time = crate::moment::parse(&format!("2026-01-02T{time}Z"));
    crate::moment::millis(time.expect("a fixed time"))
}

impl Client {
    pub fn new(handle: Handle, prefix: &'static str) -> Self {
        let db = Connection::open_in_memory().unwrap();
        db.pragma_update(None, "foreign_keys", true).unwrap();
        db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
            .unwrap();
        db.execute(
            "INSERT INTO gcp_appengine_applications VALUES(?,'us-central','SERVING','','')",
            [PROJECT.get()],
        )
        .unwrap();
        Self {
            db: Mutex::new(db),
            clock: Clock {
                now: Cell::new(at("03:04:05")),
                log: RefCell::default(),
            },
            handle,
            prefix,
        }
    }

    pub fn set(&self, time: &str) {
        self.clock.now.set(at(time));
    }
    pub fn pass(&self, millis: i64) {
        self.clock.now.set(self.clock.now.get() + millis);
    }
    pub fn sql(&self, text: &str) {
        self.db.lock().unwrap().execute_batch(text).unwrap();
    }

    /// Sends a request and checks the status of the answer. An @ in the body is
    /// the name of the location us-central1.
    pub fn call(&self, code: u16, method: &str, path: &str, body: Value) -> Value {
        let location = format!("projects/{PROJECT}/locations");
        let body = match body {
            Value::Null => String::new(),
            body => body.to_string(),
        };
        let body = body.replace('@', &format!("{location}/us-central1"));
        let request = Request::builder()
            .method(method)
            .uri(format!("{}/{location}/{path}", self.prefix))
            .header("content-type", "application/json")
            .body(body.clone().into_bytes())
            .unwrap();
        let mut db = self.db.lock().unwrap();
        let reply = (self.handle)(&mut db, &self.clock, &crate::OWNER, &request);
        let shown = String::from_utf8_lossy(reply.body());
        assert_eq!(reply.status(), code, "{method} {path} {body:.300}: {shown}");
        serde_json::from_slice(reply.body()).unwrap()
    }
    pub fn get(&self, path: &str) -> Value {
        self.call(200, "GET", path, Value::Null)
    }
}

#[test]
fn a_target_is_checked_and_completed() {
    let long: String = "a".repeat(MAX_HEADERS);
    for (given, reason) in [
        (
            json!({"relativeUri": "work"}),
            "m.relativeUri must begin with a slash and have at most 2083 characters, without spaces.",
        ),
        (
            json!({"relativeUri": "/a%2"}),
            "m.relativeUri is not a valid URI.",
        ),
        (
            json!({"httpMethod": "GET", "body": "aGk="}),
            "m.body is allowed only with the methods POST and PUT.",
        ),
        (
            json!({"headers": {"X-AppEngine-TaskName": "x"}}),
            "m.headers: \"X-AppEngine-TaskName\" cannot be set, or appears twice.",
        ),
        (
            json!({"headers": {"x_appengine_taskname": "x"}}),
            "m.headers: \"x_appengine_taskname\" cannot be set, or appears twice.",
        ),
        (
            json!({"headers": {"A": "1", "a": "2"}}),
            "m.headers: \"a\" cannot be set, or appears twice.",
        ),
        (
            json!({"headers": {"a": long}}),
            "m.headers are larger than 16384 bytes.",
        ),
        (
            json!({"appEngineRouting": {"service": "-a"}}),
            "m.appEngineRouting must hold IDs of a service and a version of App Engine.",
        ),
    ] {
        let mut target: Target = serde_json::from_value(given).unwrap();
        match target.check("m") {
            Err(crate::front::Fault::Refused(refusal)) => assert_eq!(refusal.message, reason),
            other => panic!("{other:?}, not {reason}"),
        }
    }
    let given = json!({"relativeUri": "/a%20b?c=%", "body": "aGk", "headers": {"user-agent": "me"}, "appEngineRouting": {"host": "h"}});
    let mut target: Target = serde_json::from_value(given).unwrap();
    target.check("m").unwrap();
    let complete = json!({
        "httpMethod": "POST", "relativeUri": "/a%20b?c=%", "body": "aGk=", "appEngineRouting": {},
        "headers": {"user-agent": format!("me {AGENT}"), "Content-Type": "application/octet-stream"},
    });
    assert_eq!(json!(target), complete);
    target.check("m").unwrap();
    assert_eq!(json!(target), complete);
}

#[test]
fn a_route_names_the_host_of_the_application() {
    let client = Client::new(|_, _, _, _| unreachable!(), "");
    let host = |service: &str, version: &str| {
        let routing = Routing {
            service: service.into(),
            version: version.into(),
            host: String::new(),
        };
        let found = route(&client.db.lock().unwrap(), Some(&routing)).unwrap();
        (found.region, found.routing.host)
    };
    let known = |host: &str| {
        (
            Some("us-central1"),
            format!("{host}{PROJECT}.uc.r.appspot.com"),
        )
    };
    assert_eq!(host("", ""), known(""));
    assert_eq!(host("a", ""), known("a-dot-"));
    assert_eq!(host("", "v1"), known("v1-dot-default-dot-"));
    client.sql("DELETE FROM gcp_appengine_applications");
    assert_eq!(host("a", ""), (None, String::new()));
}
