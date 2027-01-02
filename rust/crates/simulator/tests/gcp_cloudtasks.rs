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
        self.request(method, &format!("{QUEUES}{path}"), body)
    }
    fn request(&self, method: &str, path: &str, body: Value) -> (u16, Value) {
        let host = NativeHost::default();
        let address = "127.0.0.1:9000".parse().unwrap();
        let sim = Simulator::development(host, address, self.open()).unwrap();
        let request = Request::builder()
            .method(method)
            .uri(format!("/_simulator/providers/gcp/cloudtasks/v2/{path}"))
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
fn queue_definitions_survive_a_start() {
    let state = State(tempfile::tempdir().unwrap());
    let locations = "projects/tenkacloud-local/locations";
    let (code, all) = state.request("GET", locations, Value::Null);
    assert_eq!(code, 200, "{all}");
    assert_eq!(all["locations"].as_array().unwrap().len(), 5);
    let (code, place) = state.request("GET", &format!("{locations}/us-central1"), Value::Null);
    assert_eq!(code, 200, "{place}");
    assert_eq!(place["locationId"], "us-central1");
    assert_eq!(state.ok("GET", "", Value::Null), json!({}));
    state.refused("GET", "/jobs", Value::Null, "NOT_FOUND");
    let name = format!("{QUEUES}/jobs");
    let retry = json!({"minBackoff": "1s", "maxAttempts": 3});
    let made = state.ok("POST", "", json!({"name": name, "retryConfig": retry}));
    assert_eq!(made["state"], "RUNNING");
    assert_eq!(
        made["rateLimits"],
        json!({"maxDispatchesPerSecond": 500, "maxBurstSize": 100, "maxConcurrentDispatches": 1000})
    );
    state.refused("POST", "", json!({"name": name}), "ALREADY_EXISTS");
    assert_eq!(state.ok("GET", "/jobs", Value::Null), made);
    state.refused(
        "PATCH",
        "/jobs?updateMask=retryConfig.maxAttempts",
        json!({"retryConfig":{"maxAttempts":-2}}),
        "INVALID_ARGUMENT",
    );
    state.refused(
        "PATCH",
        "/jobs?updateMask=rateLimits.maxDispatchesPerSecond",
        json!({"rateLimits":{"maxDispatchesPerSecond":501}}),
        "INVALID_ARGUMENT",
    );
    let (status, refused) = state.call("PATCH", "/jobs?updateMask=state", json!({}));
    assert_eq!(status, 400);
    assert_eq!(refused["error"]["status"], "INVALID_ARGUMENT");
    assert_eq!(
        refused["error"]["message"],
        "updateMask: state cannot be changed. The fields that can are rateLimits, retryConfig."
    );
    assert_eq!(state.ok("GET", "/jobs", Value::Null), made);
    assert_eq!(state.ok("PATCH", "/jobs", made.clone()), made);
    let faster = json!({"rateLimits": {"maxDispatchesPerSecond": 5}});
    let changed = state.ok(
        "PATCH",
        "/jobs?updateMask=rateLimits.maxDispatchesPerSecond",
        faster,
    );
    assert_eq!(changed["rateLimits"]["maxDispatchesPerSecond"], 5);
    assert_eq!(changed["retryConfig"]["maxAttempts"], 3);

    assert_eq!(state.ok("GET", "/jobs", Value::Null), changed);
    assert_eq!(changed["rateLimits"]["maxBurstSize"], 5);
    let other = state.ok(
        "PATCH",
        "/test",
        json!({"rateLimits":{"maxDispatchesPerSecond":2.5}}),
    );
    assert_eq!(other["rateLimits"]["maxBurstSize"], 3);
    let first = state.ok("GET", "?pageSize=1", Value::Null);
    assert_eq!(first["queues"], json!([changed]));
    let next = first["nextPageToken"].as_str().unwrap();
    assert_eq!(
        state.ok("GET", &format!("?pageToken={next}"), Value::Null)["queues"],
        json!([other])
    );
    assert_eq!(state.ok("DELETE", "/jobs", Value::Null), json!({}));
    state.refused("DELETE", "/jobs", Value::Null, "NOT_FOUND");
    state.refused("GET", "/jobs", Value::Null, "NOT_FOUND");
    // Historical names must not be deleted by a queue configuration change.
    let db = state.open();
    db.execute("INSERT INTO gcp_cloudtasks_names(queue,id,ended) SELECT seq,'previous',1 FROM gcp_cloudtasks_queues WHERE id='test'",[]).unwrap();
    drop(db);
    for method in ["PATCH", "DELETE"] {
        assert_eq!(state.call(method, "/test", Value::Null).0, 501);
    }
    assert_eq!(state.ok("GET", "/test", Value::Null), other);
}

#[test]
fn a_task_without_history_blocks_queue_changes_across_reopens() {
    let state = State(tempfile::tempdir().unwrap());
    let name = format!("{QUEUES}/occupied");
    let original = state.ok("POST", "", json!({"name":name}));
    // Inert child row only. No target, payload, retained name or task API.
    let inserted = state
        .open()
        .execute(
            "INSERT INTO gcp_cloudtasks_tasks(queue,id,named,bytes,created,due,spec,body)
         SELECT seq,'fixture',0,0,1,9223372036854775807,'{}',X''
         FROM gcp_cloudtasks_queues WHERE id='occupied'",
            [],
        )
        .unwrap();
    assert_eq!(inserted, 1);
    for (method, path, body) in [
        (
            "PATCH",
            "/occupied?updateMask=retryConfig.maxAttempts",
            json!({"retryConfig":{"maxAttempts":3}}),
        ),
        ("DELETE", "/occupied", Value::Null),
    ] {
        let (status, answer) = state.call(method, path, body);
        assert_eq!(status, 501, "{method}: {answer}");
        assert_eq!(
            answer["error"]["message"],
            "Only empty queues without task history can be changed."
        );
        assert_eq!(state.ok("GET", "/occupied", Value::Null), original);
        let counts: (i64, i64) = state
            .open()
            .query_row(
                "SELECT (SELECT count(*) FROM gcp_cloudtasks_tasks WHERE id='fixture'),
                    (SELECT count(*) FROM gcp_cloudtasks_names)",
                [],
                |row| Ok((row.get(0)?, row.get(1)?)),
            )
            .unwrap();
        assert_eq!(counts, (1, 0));
    }
}
