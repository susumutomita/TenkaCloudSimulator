#![cfg(any(feature = "aws", feature = "aws-bedrock-runtime"))]
use tenka_simulator::{NativeHost, Simulator, schema};

const TOKEN: &str = "0123456789012345678901234567890123456789012345678901234567890123";

#[test]
fn text_operations_remain_disabled_without_inference() {
    let host = NativeHost::default();
    let db = || schema::memory(&Default::default(), &host).unwrap();
    let sim = Simulator::new(NativeHost::default(), TOKEN, db()).unwrap();
    let address = "127.0.0.1:9000".parse().unwrap();
    let open = Simulator::development(NativeHost::default(), address, db()).unwrap();
    let cases: Vec<serde_json::Value> = include_str!("../../aws/tests/bedrock_runtime/turns.jsonl")
        .lines()
        .map(|line| serde_json::from_str(line).unwrap())
        .collect();
    for (hint, path, operation) in [
        (
            "bedrock-runtime",
            "/model/anthropic.demo-v1:0/invoke",
            "InvokeModel",
        ),
        ("bedrock", "/model/anthropic.demo-v1:0/converse", "Converse"),
        ("aws-external-anthropic", "/v1/messages", "2023-06-01"),
    ] {
        let line = cases
            .iter()
            .find(|c| c["operation"] == operation && c.get("answer").is_some())
            .unwrap();
        let request = || {
            http::Request::post(path)
                .header("Host", "127.0.0.1:9000")
                .header("x-simulator-token", TOKEN)
                .header("x-simulator-service", hint)
                .header("anthropic-version", "2023-06-01")
                .header("anthropic-workspace-id", "wrkspc_01Demo")
                .header("content-type", "application/json")
                .body(serde_json::to_vec(&line["body"]).unwrap())
                .unwrap()
        };
        // Claude Platform on AWS needs an identity, which an open simulator lacks.
        let claude = path == "/v1/messages";
        let expected = if claude { 401 } else { 501 };
        assert_eq!(open.handle(request()).status(), expected);
        let reply = sim.handle(request());
        assert_eq!(reply.status(), 501);
        assert_eq!(reply.headers()["x-amzn-requestid"].len(), 36);
        let val: serde_json::Value = serde_json::from_slice(reply.body()).unwrap();
        if claude {
            assert_eq!(val["error"]["type"], "api_error");
            assert_eq!(
                val["request_id"],
                reply.headers()["request-id"].to_str().unwrap()
            );
            assert_eq!(reply.headers()["x-should-retry"], "false");
            assert_eq!(reply.headers()["anthropic-workspace-id"], "wrkspc_01Demo");
        } else {
            assert_eq!(
                reply.headers()["x-amzn-errortype"],
                "UnknownOperationException"
            );
        }
    }
}

/// A generation takes long. Other requests of the team need the database then.
#[test]
fn a_generation_holds_no_database_lock() {
    use std::sync::{Arc, Mutex, Weak, mpsc};
    use tenka_sim_aws::bedrock_runtime::{Backend, Error, Inference, Limit, Prompt, Stop, Text};
    const MODEL: &str = "anthropic.demo-v1:0";
    type Sim = Simulator<NativeHost>;
    fn send(sim: &Sim, path: &str, principal: &str) -> http::Response<Vec<u8>> {
        sim.handle(
            http::Request::post(path)
                .header("Host", "127.0.0.1:9000")
                .header("x-simulator-token", TOKEN)
                .header("x-simulator-service", "bedrock")
                .header("x-simulator-principal", principal)
                .header("content-type", "application/json")
                .body(br#"{"messages":[{"role":"user","content":[{"text":"Hello"}]}]}"#.to_vec())
                .unwrap(),
        )
    }
    // The engine asks the simulator for an IAM decision before it answers.
    struct Asks(Arc<Mutex<Weak<Sim>>>);
    impl Backend for Asks {
        fn name(&self) -> &'static str {
            "ollama"
        }
        fn generate(&self, model: &str, _: &Prompt, _: &Limit<'_>) -> Result<Text, Error> {
            let sim = self.0.lock().unwrap().upgrade().unwrap();
            let reply = send(&sim, "/model/other.demo/converse", "learner");
            assert_eq!(reply.status(), 403);
            assert_eq!(reply.headers()["x-simulator-iam-decision"], "implicitDeny");
            Ok(Text {
                text: model.into(),
                stop: Stop::End,
                input_tokens: 1,
                output_tokens: 1,
            })
        }
    }
    let host = NativeHost::default();
    let db = schema::memory(&Default::default(), &host).unwrap();
    let models = [format!("{MODEL}=small:1b")];
    let config = tenka_sim_rules::startup::Bedrock {
        backend: Some("ollama"),
        models: &models,
        ..Default::default()
    };
    let link = Arc::new(Mutex::new(Weak::new()));
    let inference = Inference::with_backend(&config, Box::new(Asks(link.clone()))).unwrap();
    let sim = Arc::new(
        Simulator::new(host, TOKEN, db)
            .unwrap()
            .with_inference(Some(Arc::new(inference)))
            .unwrap(),
    );
    *link.lock().unwrap() = Arc::downgrade(&sim);
    let (done, answer) = mpsc::channel();
    #[expect(
        clippy::disallowed_methods,
        reason = "a held lock would block this thread forever"
    )]
    std::thread::spawn(move || {
        done.send(send(&sim, &format!("/model/{MODEL}/converse"), ""))
            .unwrap();
    });
    let reply = answer
        .recv_timeout(std::time::Duration::from_secs(20))
        .expect("the generation ends");
    assert_eq!(reply.status(), 200);
    let value: serde_json::Value = serde_json::from_slice(reply.body()).unwrap();
    assert_eq!(value["output"]["message"]["content"][0]["text"], "small:1b");
}
