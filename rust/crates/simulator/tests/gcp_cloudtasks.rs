#![cfg(all(feature = "gcp-cloudtasks", not(target_family = "wasm")))]
//! Cloud Tasks, each step after a new start.
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

const QUEUES: &str = "projects/tenkacloud-local/locations/us-central1/queues";

struct State(tempfile::TempDir);

impl State {
    fn open(&self) -> rusqlite::Connection {
        let path = self.0.path().join("state.db");
        schema::open(&path, &Default::default(), &NativeHost::default()).unwrap()
    }
    fn call(&self, method: &str, path: &str, body: Value) -> (u16, Value) {
        let host = NativeHost::default();
        let address = "127.0.0.1:9000".parse().unwrap();
        let sim = Simulator::development(host, address, self.open()).unwrap();
        let request = Request::builder()
            .method(method)
            .uri(format!(
                "/_simulator/providers/gcp/cloudtasks/v2/{QUEUES}{path}"
            ))
            .header(header::HOST, "127.0.0.1:9000")
            .header(header::CONTENT_TYPE, "application/json")
            .body(if body.is_null() {
                vec![]
            } else {
                body.to_string().into_bytes()
            })
            .unwrap();
        let reply = sim.handle(request);
        let answer = serde_json::from_slice(reply.body()).unwrap();
        (reply.status().as_u16(), answer)
    }
    fn ok(&self, method: &str, path: &str, body: Value) -> Value {
        let (code, answer) = self.call(method, path, body);
        assert_eq!(code, 200, "{method} {path}: {answer}");
        answer
    }
    fn refused(&self, method: &str, path: &str, body: Value, status: &str) {
        let (_, answer) = self.call(method, path, body);
        assert_eq!(
            answer["error"]["status"], status,
            "{method} {path}: {answer}"
        );
    }
}

#[test]
fn a_queue_and_its_tasks_survive_a_start() {
    let state = State(tempfile::tempdir().unwrap());
    let name = format!("{QUEUES}/jobs");
    let retry = json!({"minBackoff": "1s", "maxAttempts": 3});
    let made = state.ok("POST", "", json!({"name": name, "retryConfig": retry}));
    assert_eq!(made["state"], "RUNNING");
    assert_eq!(
        made["rateLimits"],
        json!({"maxDispatchesPerSecond": 500, "maxBurstSize": 100, "maxConcurrentDispatches": 1000})
    );
    state.refused("POST", "", json!({"name": name}), "ALREADY_EXISTS");

    let one = json!({"responseView": "FULL", "task": {
        "name": format!("{name}/tasks/one"),
        "appEngineHttpRequest": {"relativeUri": "/work?n=1", "body": "aGk="},
    }});
    state.refused("POST", "/jobs/tasks", one.clone(), "FAILED_PRECONDITION");
    let application = "INSERT INTO gcp_appengine_applications VALUES('tenkacloud-local','us-central','SERVING','','')";
    state.open().execute(application, []).unwrap();
    state.ok("POST", "/jobs:pause", json!({}));
    let task = state.ok("POST", "/jobs/tasks", one.clone());
    assert_eq!(task["appEngineHttpRequest"]["httpMethod"], "POST");
    assert_eq!(task["appEngineHttpRequest"]["body"], "aGk=");
    state.refused("POST", "/jobs/tasks", one, "ALREADY_EXISTS");
    let shown = state.ok("GET", "/jobs/tasks/one?responseView=FULL", Value::Null);
    assert_eq!(shown, task);

    let faster = json!({"rateLimits": {"maxDispatchesPerSecond": 5}});
    let changed = state.ok(
        "PATCH",
        "/jobs?updateMask=rateLimits.maxDispatchesPerSecond",
        faster,
    );
    assert_eq!(changed["rateLimits"]["maxDispatchesPerSecond"], 5);
    assert_eq!(changed["retryConfig"]["maxAttempts"], 3);
    assert_eq!(changed["state"], "PAUSED");
    state.ok("POST", "/jobs:purge", json!({}));
    assert_eq!(state.ok("GET", "/jobs/tasks", Value::Null), json!({}));
    assert_eq!(
        state.ok("POST", "/jobs:resume", json!({}))["state"],
        "RUNNING"
    );
    state.ok("DELETE", "/jobs", Value::Null);
    state.refused("GET", "/jobs", Value::Null, "NOT_FOUND");
    assert_eq!(state.ok("GET", "", Value::Null), json!({}));
}
