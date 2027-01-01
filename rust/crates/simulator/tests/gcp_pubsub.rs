#![cfg(all(feature = "gcp-pubsub", not(target_family = "wasm")))]
//! Pub/Sub, each step after a new start.
use base64::{Engine, engine::general_purpose::STANDARD};
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

const PROJECT: &str = "projects/tenkacloud-local";

struct State(tempfile::TempDir);

impl State {
    fn sim(&self) -> Simulator<NativeHost> {
        let host = NativeHost::default();
        let db = schema::open(&self.0.path().join("state.db"), &Default::default(), &host).unwrap();
        Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap()
    }
    fn call(&self, method: &str, path: &str, body: Value) -> (u16, Value) {
        send(&self.sim(), method, path, body)
    }
    fn ok(&self, method: &str, path: &str, body: Value) -> Value {
        let (code, answer) = self.call(method, path, body);
        assert_eq!(code, 200, "{method} {path}: {answer}");
        answer
    }
    /// The texts of the messages that a pull gives at once, and their ack IDs.
    fn pull(&self, subscription: &str) -> (Vec<String>, Vec<Value>) {
        let body = json!({"maxMessages": 10, "returnImmediately": true});
        texts(&self.ok("POST", &format!("subscriptions/{subscription}:pull"), body))
    }
}

fn send(sim: &Simulator<NativeHost>, method: &str, path: &str, body: Value) -> (u16, Value) {
    let request = Request::builder()
        .method(method)
        .uri(format!(
            "/_simulator/providers/gcp/pubsub/v1/{PROJECT}/{path}"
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
    (
        reply.status().as_u16(),
        serde_json::from_slice(reply.body()).unwrap(),
    )
}

fn texts(answer: &Value) -> (Vec<String>, Vec<Value>) {
    let none = vec![];
    let received = answer["receivedMessages"].as_array().unwrap_or(&none);
    let text = |m: &Value| {
        let data = STANDARD
            .decode(m["message"]["data"].as_str().unwrap())
            .unwrap();
        String::from_utf8(data).unwrap()
    };
    (
        received.iter().map(text).collect(),
        received.iter().map(|m| m["ackId"].clone()).collect(),
    )
}

fn message(text: &str, attributes: Value) -> Value {
    json!({"data": STANDARD.encode(text), "attributes": attributes})
}

#[test]
fn messages_reach_the_subscriptions_whose_filter_they_match() {
    let state = State(tempfile::tempdir().unwrap());
    let topic = format!("{PROJECT}/topics/orders");
    state.ok("PUT", "topics/orders", json!({}));
    state.ok("PUT", "subscriptions/all", json!({"topic": topic}));
    let filter = "attributes.kind = \"paid\" AND NOT attributes:test";
    state.ok(
        "PUT",
        "subscriptions/paid",
        json!({"topic": topic, "filter": filter}),
    );
    let (code, refused) = state.call(
        "PUT",
        "subscriptions/bad",
        json!({"topic": topic, "filter": "kind = 1"}),
    );
    assert_eq!(
        (code, &refused["error"]["status"]),
        (400, &json!("INVALID_ARGUMENT"))
    );

    let messages = json!({"messages": [message("one", json!({"kind": "paid"})), message("two", json!({"kind": "open"}))]});
    let sent = state.ok("POST", "topics/orders:publish", messages);
    assert_eq!(sent["messageIds"].as_array().unwrap().len(), 2);
    let (paid, acks) = state.pull("paid");
    assert_eq!(paid, ["one"]);
    state.ok(
        "POST",
        "subscriptions/paid:acknowledge",
        json!({"ackIds": acks}),
    );
    let (all, acks) = state.pull("all");
    assert_eq!(all, ["one", "two"]);
    assert_eq!(state.pull("all").0, [""; 0]);
    // A deadline of zero gives the message back.
    state.ok(
        "POST",
        "subscriptions/all:modifyAckDeadline",
        json!({"ackIds": [acks[1]], "ackDeadlineSeconds": 0}),
    );
    assert_eq!(state.pull("all").0, ["two"]);
}

#[test]
fn a_snapshot_brings_acknowledged_messages_back() {
    let state = State(tempfile::tempdir().unwrap());
    let topic = format!("{PROJECT}/topics/log");
    state.ok("PUT", "topics/log", json!({}));
    state.ok("PUT", "subscriptions/reader", json!({"topic": topic}));
    state.ok(
        "POST",
        "topics/log:publish",
        json!({"messages": [message("kept", json!({}))]}),
    );
    let subscription = format!("{PROJECT}/subscriptions/reader");
    state.ok(
        "PUT",
        "snapshots/before",
        json!({"subscription": subscription}),
    );
    let (_, acks) = state.pull("reader");
    state.ok(
        "POST",
        "subscriptions/reader:acknowledge",
        json!({"ackIds": acks}),
    );
    assert_eq!(state.pull("reader").0, [""; 0]);
    state.ok(
        "POST",
        "subscriptions/reader:seek",
        json!({"snapshot": format!("{PROJECT}/snapshots/before")}),
    );
    assert_eq!(state.pull("reader").0, ["kept"]);
    state.ok("DELETE", "topics/log", Value::Null);
    assert_eq!(
        state.ok("GET", "subscriptions/reader", Value::Null)["topic"],
        "_deleted-topic_"
    );
}

#[allow(clippy::disallowed_methods)] // A pull waits in a thread and in real time.
#[test]
fn a_pull_that_waits_gets_the_message_that_comes_meanwhile() {
    let state = State(tempfile::tempdir().unwrap());
    let sim = state.sim();
    let topic = format!("{PROJECT}/topics/live");
    send(&sim, "PUT", "topics/live", json!({}));
    send(&sim, "PUT", "subscriptions/live", json!({"topic": topic}));
    std::thread::scope(|scope| {
        let pull = scope.spawn(|| {
            send(
                &sim,
                "POST",
                "subscriptions/live:pull",
                json!({"maxMessages": 1}),
            )
        });
        std::thread::sleep(std::time::Duration::from_millis(200));
        let messages = json!({"messages": [message("now", json!({}))]});
        assert_eq!(send(&sim, "POST", "topics/live:publish", messages).0, 200);
        let (code, answer) = pull.join().unwrap();
        assert_eq!((code, texts(&answer).0), (200, vec!["now".to_owned()]));
    });
}
