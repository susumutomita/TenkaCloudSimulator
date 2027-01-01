#![cfg(all(
    feature = "gcp-cloudscheduler",
    feature = "gcp-pubsub",
    not(target_family = "wasm")
))]
//! Cloud Scheduler with a topic of Pub/Sub, each step after a new start.
use http::{Request, header};
use serde_json::{Value, json};
use std::sync::Mutex;
use tenka_sim_gcp::cloudscheduler::TO_PUBSUB;
use tenka_simulator::{NativeHost, Simulator, schema};

const PROJECT: &str = "projects/tenkacloud-local";

struct State(tempfile::TempDir);

impl State {
    fn sim(&self) -> Simulator<NativeHost> {
        let host = NativeHost::default();
        let db = schema::open(&self.0.path().join("state.db"), &Default::default(), &host).unwrap();
        Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap()
    }
    fn jobs(&self, method: &str, path: &str, body: Value) -> (u16, Value) {
        send(&self.sim(), method, &job(path), body)
    }
    fn ok(&self, method: &str, path: &str, body: Value) -> Value {
        let (code, answer) = self.jobs(method, path, body);
        assert_eq!(code, 200, "{method} {path}: {answer}");
        answer
    }
    /// Lets the worker go on until an answer has a member. Returns the member.
    fn until(&self, method: &str, path: &str, body: Value, member: &str) -> Value {
        let sim = self.sim();
        let workers = sim.google_workers();
        assert!(workers.iter().any(|w| std::ptr::eq(*w, &TO_PUBSUB)));
        let found = Mutex::new(None);
        sim.run_google_worker(&TO_PUBSUB, &|| {
            let (_, answer) = send(&sim, method, path, body.clone());
            *found.lock().unwrap() = answer.get(member).cloned();
            answer.get(member).is_some()
        });
        found.into_inner().unwrap().unwrap()
    }
}

fn job(path: &str) -> String {
    format!("cloudscheduler/v1/{PROJECT}/locations/us-central1/jobs{path}")
}

fn send(sim: &Simulator<NativeHost>, method: &str, path: &str, body: Value) -> (u16, Value) {
    let request = Request::builder()
        .method(method)
        .uri(format!("/_simulator/providers/gcp/{path}"))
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

#[test]
fn a_job_publishes_when_it_runs_and_keeps_its_plan_over_a_start() {
    let state = State(tempfile::tempdir().unwrap());
    let topic = format!("{PROJECT}/topics/ticks");
    let subscription = format!("pubsub/v1/{PROJECT}/subscriptions/ticks");
    for (path, body) in [
        (format!("pubsub/v1/{topic}"), json!({})),
        (subscription.clone(), json!({"topic": topic})),
    ] {
        assert_eq!(send(&state.sim(), "PUT", &path, body).0, 200);
    }
    let named = |id: &str, topic: &str| {
        json!({
            "name": format!("{PROJECT}/locations/us-central1/jobs/{id}"),
            "schedule": "0 0 1 JAN *", "timeZone": "Asia/Tokyo",
            "pubsubTarget": {"topicName": topic, "data": "aGk=", "attributes": {"k": "v"}},
        })
    };
    let made = state.ok("POST", "", named("tick", &topic));
    let time = made["scheduleTime"].as_str().unwrap();
    assert!(time.ends_with("-12-31T15:00:00Z"), "{made}");
    state.ok("POST", "", named("lost", &format!("{PROJECT}/topics/none")));
    let (code, refused) = state.jobs(
        "PATCH",
        "/tick?updateMask=schedule",
        json!({"schedule": "every 5 minutes"}),
    );
    assert_eq!(
        (code, &refused["error"]["status"]),
        (400, &json!("INVALID_ARGUMENT"))
    );

    // A run by hand, also of a job that is paused, goes on after a start.
    state.ok("POST", "/tick:pause", json!({}));
    state.ok("POST", "/tick:run", json!({}));
    let pull = json!({"maxMessages": 10, "returnImmediately": true});
    let path = format!("{subscription}:pull");
    let received = state.until("POST", &path, pull, "receivedMessages");
    assert_eq!(received.as_array().unwrap().len(), 1, "{received}");
    assert_eq!(received[0]["message"]["data"], "aGk=");
    assert_eq!(received[0]["message"]["attributes"], json!({"k": "v"}));
    let ran = state.ok("GET", "/tick", Value::Null);
    assert_eq!(
        (&ran["state"], &ran["status"]),
        (&json!("PAUSED"), &json!({}))
    );
    let resumed = state.ok("POST", "/tick:resume", json!({}));
    assert_eq!(resumed["scheduleTime"], made["scheduleTime"]);

    state.ok("POST", "/lost:run", json!({}));
    let status = state.until("GET", &job("/lost"), Value::Null, "status");
    assert_eq!(status["code"], 5, "{status}");

    let listed = state.ok("GET", "?pageSize=1", Value::Null);
    assert_eq!(listed["jobs"][0]["status"], status);
    assert!(listed["nextPageToken"].is_string());
    for id in ["/lost", "/tick"] {
        state.ok("DELETE", id, Value::Null);
    }
    assert_eq!(state.ok("GET", "", Value::Null), json!({}));
}
