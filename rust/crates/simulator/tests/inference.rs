//! What a comparison of answers does not show: other requests are served while
//! a model generates, and one question leaves one event and no text.
#![cfg(feature = "aws")]
use serde_json::{Value, json};
use std::sync::{Arc, Mutex, OnceLock, Weak};
use tenka_sim_aws::bedrock_runtime::{Backend, Error, Inference, Limit, Prompt, Stop, Text};
use tenka_simulator::{NativeHost, Simulator, schema};

const TOKEN: &str = "0123456789012345678901234567890123456789012345678901234567890123";

type Sim = Simulator<NativeHost>;

fn send(sim: &Sim, method: &str, path: &str, body: &str) -> (u16, Value) {
    let request = http::Request::builder()
        .method(method)
        .uri(path)
        .header("Host", "127.0.0.1:9000")
        .header("x-simulator-token", TOKEN)
        .header("x-simulator-service", "qbusiness")
        .header("content-type", "application/json")
        .body(body.as_bytes().to_vec())
        .unwrap();
    let reply = sim.handle(request);
    let body = serde_json::from_slice(reply.body()).unwrap_or_default();
    (reply.status().as_u16(), body)
}

/// Reads an application while it generates.
#[derive(Default)]
struct Busy {
    sim: OnceLock<Weak<Sim>>,
    path: Mutex<String>,
    asked: Mutex<Vec<String>>,
}
struct Engine(Arc<Busy>);
impl Backend for Engine {
    fn name(&self) -> &'static str {
        "ollama"
    }
    fn generate(&self, model: &str, prompt: &Prompt, limit: &Limit<'_>) -> Result<Text, Error> {
        let busy = &self.0;
        assert!(!limit.canceled());
        let sim = busy.sim.get().and_then(Weak::upgrade).unwrap();
        let path = busy.path.lock().unwrap().clone();
        assert_eq!(send(&sim, "GET", &path, "").0, 200);
        assert_eq!(prompt.turns.len(), 1);
        assert_eq!(prompt.turns[0].text, "synthetic question");
        busy.asked.lock().unwrap().push(model.to_owned());
        Ok(Text {
            text: "synthetic answer".into(),
            stop: Stop::End,
            input_tokens: 3,
            output_tokens: 2,
        })
    }
}

#[test]
#[expect(
    clippy::disallowed_methods,
    reason = "looks for text in the state files"
)]
fn a_question_holds_no_database_and_leaves_one_event_without_its_text() {
    let dir = tempfile::tempdir().unwrap();
    let file = dir.path().join("state.db");
    let host = NativeHost::default();
    let db = schema::open(&file, &Default::default(), &host).unwrap();
    let backend = Arc::new(Busy::default());
    let models = ["local.amazon-q-business=synthetic:latest".into()];
    let config = tenka_sim_rules::startup::Bedrock {
        backend: Some("ollama"),
        models: &models,
        ..Default::default()
    };
    let inference = Inference::with_backend(&config, Box::new(Engine(backend.clone()))).unwrap();
    let sim = Simulator::new(host, TOKEN, db)
        .unwrap()
        .with_inference(Some(Arc::new(inference)))
        .unwrap();
    let sim = Arc::new(sim);
    backend.sim.set(Arc::downgrade(&sim)).unwrap();
    let app = json!({"displayName":"a","identityType":"ANONYMOUS"});
    let (_, app) = send(&sim, "POST", "/applications", &app.to_string());
    let path = format!("/applications/{}", app["applicationId"].as_str().unwrap());
    backend.path.lock().unwrap().clone_from(&path);

    let question = json!({"userMessage":"synthetic question","chatMode":"CREATOR_MODE"});
    let (code, answer) = send(
        &sim,
        "POST",
        &format!("{path}/conversations?sync"),
        &question.to_string(),
    );
    assert_eq!(
        (code, &answer["systemMessage"]),
        (200, &json!("synthetic answer")),
        "{answer}"
    );
    let asked = backend.asked.lock().unwrap();
    assert_eq!(asked.len(), 1);
    assert_eq!(asked[0], "synthetic:latest");

    let db = rusqlite::Connection::open(&file).unwrap();
    let events: i64 = db
        .query_row(
            "SELECT count(*) FROM aws_cloudtrail_events WHERE name='ChatSync'",
            [],
            |row| row.get(0),
        )
        .unwrap();
    assert_eq!(events, 1);
    drop((db, sim));
    for entry in dir.path().read_dir().unwrap() {
        let stored = std::fs::read(entry.unwrap().path()).unwrap();
        for text in ["synthetic question", "synthetic answer"] {
            assert!(
                !stored
                    .windows(text.len())
                    .any(|part| part == text.as_bytes())
            );
        }
    }
}
