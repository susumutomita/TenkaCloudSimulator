// The integration owner will register the module in aws/src/lib.rs.
#[path = "../src/bedrock_runtime/mod.rs"]
mod bedrock_runtime;
use bedrock_runtime::{Error, Operation, Reason, Stream, prepare_after_admission};
use serde_json::{Value, json};
use tenka_sim_rules::startup::Bedrock;

fn settings<'a>(models: &'a [String], claude: &'a [String]) -> Bedrock<'a> {
    Bedrock {
        backend: Some("ollama"),
        models,
        claude,
        ..Default::default()
    }
}

#[test]
fn local_chat_matches_go() {
    let models = ["anthropic.demo-v1:0=local:1b".into()];
    let claude = ["claude-demo=local:2b".into()];
    let config = settings(&models, &claude);
    // Go main f3f4e8cb. The body, chat, reply and answer are parsed JSON.
    // The two host-supplied values are fixed to msg_sample and 12 ms.
    let mut counts = (0, 0);
    for line in include_str!("bedrock_runtime/turns.jsonl").lines() {
        let case: Value = serde_json::from_str(line).unwrap();
        let id = "anthropic.demo-v1:0";
        let op = match case["operation"].as_str().unwrap() {
            "InvokeModel" => Operation::InvokeModel(id),
            "Converse" => Operation::Converse(id),
            version => Operation::Claude(version),
        };
        let call =
            prepare_after_admission(&config, op, &serde_json::to_vec(&case["body"]).unwrap());
        if let Some(error) = case["invalid"].as_str() {
            assert_eq!(call.err(), Some(Error::Invalid(error.to_owned())));
            counts.1 += 1;
            continue;
        }
        let call = call.unwrap();
        let actual: Value = serde_json::from_slice(call.payload()).unwrap();
        assert_eq!(actual, case["chat"]);
        // Check the actual JSON string literals observed at Go's loopback
        // server, independently of object key order or number formatting.
        let encoded = std::str::from_utf8(call.payload()).unwrap();
        for part in case["encoded_text"].as_array().unwrap() {
            assert!(encoded.contains(part.as_str().unwrap()));
        }
        let answer = call
            .finish(
                200,
                "application/json",
                &serde_json::to_vec(&case["reply"]).unwrap(),
                "msg_sample",
                12,
            )
            .unwrap();
        assert_eq!(answer.status(), 200);
        let expected = case["headers"].as_object().unwrap();
        assert_eq!(answer.headers().len(), expected.len());
        for (name, values) in expected {
            assert_eq!(
                answer.headers()[name.as_str()].to_str().unwrap(),
                values[0].as_str().unwrap()
            );
        }
        assert_eq!(answer.into_body(), case["answer"]);
        counts.0 += 1;
    }
    assert_eq!(counts, (8, 7));
}

#[test]
fn only_an_opted_in_operator_mapping_can_prepare_a_call() {
    let op = Operation::Converse("anthropic.demo");
    let body = br#"{"messages":[{"role":"user","content":[{"text":"Hello"}]}]}"#;
    let prepare = |config: &Bedrock<'_>| prepare_after_admission(config, op, body).err();
    assert_eq!(prepare(&Bedrock::default()), Some(Error::Disabled));
    let models = ["anthropic.demo=small:1b".into()];
    let mut config = settings(&models, &[]);
    assert_eq!(prepare(&config), None);
    config.unauthenticated = true;
    assert_eq!(prepare(&config), Some(Error::Configuration));
    config.unauthenticated = false;
    config.url = Some("http://example.invalid:11434");
    assert_eq!(prepare(&config), Some(Error::Configuration));
    let other = ["anthropic.other=small:1b".into()];
    assert_eq!(
        prepare(&settings(&other, &[])),
        Some(Error::MissingModel("anthropic.demo".into()))
    );
    let cloud = ["anthropic.demo=small:cloud".into()];
    assert_eq!(prepare(&settings(&cloud, &[])), Some(Error::Configuration));
    let apple = ["anthropic.demo=system".into()];
    assert_eq!(
        prepare(&Bedrock {
            backend: Some("apple"),
            helper: true,
            apple_supported: true,
            models: &apple,
            ..Default::default()
        }),
        Some(Error::Disabled)
    );
}

#[test]
fn incomplete_or_unsupported_model_output_never_becomes_a_message() {
    let models = ["anthropic.demo=small".into()];
    let config = settings(&models, &[]);
    let prepare =
        |data: &[u8]| prepare_after_admission(&config, Operation::Converse("anthropic.demo"), data);
    let request = br#"{"messages":[{"role":"user","content":[{"text":"Hello"}]}]}"#;
    assert_eq!(
        prepare(&vec![b' '; (1 << 20) + 1]).err(),
        Some(Error::TooLarge)
    );
    let duplicate = br#"{"messages":[{"role":"user","role":"user","content":[{"text":"Hello"}]}]}"#;
    assert_eq!(
        prepare(duplicate).err(),
        Some(Error::Invalid(
            r#"messages[0] member "role" is repeated."#.into()
        ))
    );
    let finish = |status, body: &[u8]| {
        prepare(request)
            .unwrap()
            .finish(status, "application/json", body, "", 0)
            .map(http::Response::into_body)
    };
    assert_eq!(finish(404, b""), Err(Error::LocalModelMissing));
    assert_eq!(finish(503, b""), Err(Error::Busy));
    assert_eq!(
        finish(200, b"{}"),
        Err(Error::Backend(200, Reason::Incomplete))
    );
    let mut reply =
        json!({"done":true,"done_reason":"stop","message":{"role":"assistant","content":"Sample"}});
    for (path, val, expected) in [
        (
            "remote_host",
            json!("example.invalid"),
            Error::Backend(200, Reason::Remote),
        ),
        (
            "remote_model",
            json!("external"),
            Error::Backend(200, Reason::Remote),
        ),
        (
            "done",
            json!(false),
            Error::Backend(200, Reason::Incomplete),
        ),
        (
            "done_reason",
            json!("unknown"),
            Error::Backend(200, Reason::Completion),
        ),
        (
            "error",
            json!("reported failure"),
            Error::Backend(200, Reason::Reported),
        ),
    ] {
        let mut changed = reply.clone();
        changed[path] = val;
        assert_eq!(
            finish(200, &serde_json::to_vec(&changed).unwrap()),
            Err(expected)
        );
    }
    reply["message"]["tool_calls"] = json!([{}]);
    assert_eq!(
        finish(200, &serde_json::to_vec(&reply).unwrap()),
        Err(Error::Backend(200, Reason::NonText))
    );
}

#[test]
fn local_failures_match_both_go_error_envelopes() {
    // Go f3f4e8cb, Ollama response decoder and the two error writers.
    // No live backend or generated request ID is needed for this comparison.
    let models = ["anthropic.demo=small".into()];
    let claude = ["claude-demo=small".into()];
    let config = settings(&models, &claude);
    let bedrock = br#"{"messages":[{"role":"user","content":[{"text":"Hello"}]}]}"#;
    let messages=br#"{"model":"claude-demo","max_tokens":64,"messages":[{"role":"user","content":"Hello"}]}"#;
    let cases = include_str!("bedrock_runtime/errors.jsonl");
    assert_eq!(cases.lines().count(), 11);
    for line in cases.lines() {
        let case: Value = serde_json::from_str(line).unwrap();
        for (key, op, body, header) in [
            (
                "bedrock",
                Operation::Converse("anthropic.demo"),
                bedrock.as_slice(),
                "x-amzn-errortype",
            ),
            (
                "claude",
                Operation::Claude("2026-10-21"),
                messages.as_slice(),
                "x-should-retry",
            ),
        ] {
            let call = prepare_after_admission(&config, op, body).unwrap();
            let failure = call
                .finish(
                    case["status"].as_u64().unwrap() as u16,
                    case["media"].as_str().unwrap(),
                    case["body"].as_str().unwrap().as_bytes(),
                    "msg_sample",
                    12,
                )
                .unwrap_err();
            let reply = failure.response(op, "req_sample").unwrap();
            let value = reply
                .headers()
                .get(header)
                .map(|v| v.to_str().unwrap())
                .unwrap_or_default();
            assert_eq!(
                json!([reply.status().as_u16(), value, reply.body()]),
                case[key]
            );
            assert_eq!(reply.headers()["content-type"], "application/json");
        }
    }
}

#[test]
fn streaming_is_an_explicit_refusal_and_sampling_is_per_call() {
    for stream in [
        Stream::InvokeResponse,
        Stream::Converse,
        Stream::InvokeBidirectional,
    ] {
        let reply = stream.refusal();
        assert_eq!(reply.status(), 501);
        assert_eq!(
            reply.headers()["x-amzn-errortype"],
            "UnknownOperationException"
        );
    }
    let claude = ["claude-demo=local:2b".into()];
    let config = settings(&[], &claude);
    let op = Operation::Claude("2023-06-01");
    let mut request = json!({"model":"claude-demo","max_tokens":64,"messages":[{"role":"user","content":"Hello"}],"stream":true});
    let prepare = |request: &Value| {
        prepare_after_admission(&config, op, &serde_json::to_vec(request).unwrap())
    };
    let refusal = prepare(&request)
        .err()
        .unwrap()
        .response(op, "req_sample")
        .unwrap();
    assert_eq!(refusal.status(), 400);
    assert_eq!(refusal.body()["error"]["type"], "invalid_request_error");
    request["stream"] = false.into();
    let mut tuned = request.clone();
    tuned["temperature"] = json!(0.25);
    tuned["top_p"] = json!(0.75);
    tuned["top_k"] = json!(3);
    for body in [&tuned, &request, &tuned] {
        let chat: Value = serde_json::from_slice(prepare(body).unwrap().payload()).unwrap();
        assert_eq!(chat["model"], "local:2b");
        assert_eq!(chat["stream"], false);
        let expected = if body.get("top_k").is_some() {
            json!({"num_predict":64,"temperature":0.25,"top_p":0.75,"top_k":3})
        } else {
            json!({"num_predict":64})
        };
        assert_eq!(chat["options"], expected);
    }
}

#[test]
fn limits_survive_translation_without_becoming_model_options() {
    use std::time::Duration;
    let models = ["anthropic.demo=local:1b".into()];
    let claude = ["claude-demo=local:2b".into()];
    let mut config = settings(&models, &claude);
    let op = Operation::Converse("anthropic.demo");
    let request = br#"{"messages":[{"role":"user","content":[{"text":"Hello"}]}]}"#;
    let first = prepare_after_admission(&config, op, request).unwrap();
    assert_eq!(
        (first.timeout, first.concurrency),
        (Duration::from_secs(60), 2)
    );
    config.timeout_ns = Some(1_250_000_000);
    config.concurrency = Some(3);
    let next = prepare_after_admission(&config, op, request).unwrap();
    assert_eq!(first.payload(), next.payload());
    let messages = Operation::Claude("2026-10-21");
    let body=br#"{"model":"claude-demo","max_tokens":64,"messages":[{"role":"user","content":"Hello"}]}"#;
    let other = prepare_after_admission(&config, messages, body).unwrap();
    assert_eq!(
        (next.timeout, next.concurrency),
        (Duration::from_millis(1250), 3)
    );
    assert_eq!(
        (other.timeout, other.concurrency),
        (next.timeout, next.concurrency)
    );
    let deadline = Error::Timeout(first.timeout).response(op, "").unwrap();
    assert_eq!(deadline.status(), 408);
    assert_eq!(
        deadline.headers()["x-amzn-errortype"],
        "ModelTimeoutException"
    );
    assert_eq!(
        deadline.body()["message"],
        "The local backend did not finish before the request deadline (at most 1m0s)."
    );
    let deadline = Error::Timeout(other.timeout)
        .response(messages, "req_sample")
        .unwrap();
    assert_eq!(deadline.status(), 504);
    assert_eq!(deadline.headers()["x-should-retry"], "false");
    assert_eq!(
        deadline.body()["error"]["message"],
        "The local backend did not finish before the request deadline (at most 1.25s)."
    );
    let busy = Error::SlotsBusy(other.concurrency)
        .response(messages, "req_sample")
        .unwrap();
    assert_eq!(busy.status(), 529);
    assert_eq!(
        busy.body()["error"]["message"],
        "All 3 local inference slots are busy; retry later."
    );
    for error in [Error::Unavailable, Error::Canceled] {
        let reply = error.response(op, "").unwrap();
        assert_eq!(reply.status(), 503);
        assert_eq!(
            reply.headers()["x-amzn-errortype"],
            "ServiceUnavailableException"
        );
    }
}

#[test]
fn text_routes_preserve_go_replies_without_a_listener() {
    struct Fixed;
    impl tenka_sim_core::Host for Fixed {
        fn unix_millis(&self) -> i64 {
            0
        }
        fn elapsed(&self) -> std::time::Duration {
            std::time::Duration::ZERO
        }
        fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
            bytes.fill(0);
            Ok(())
        }
        fn sleep(&self, _: std::time::Duration) -> tenka_sim_core::Task {
            unreachable!()
        }
        fn spawn(&self, _: tenka_sim_core::Task) {
            unreachable!()
        }
        fn log(&self, _: &str) {
            unreachable!()
        }
    }
    let models = ["anthropic.demo-v1:0=local:1b".into()];
    let claude = ["claude-demo=local:2b".into()];
    let config = settings(&models, &claude);
    // Fixed Go a1349057, with the wire-length IDs used by each gateway.
    let mut lengths = [245, 188, 169, 234, 232, 273, 215, 262].into_iter();
    for line in include_str!("bedrock_runtime/turns.jsonl").lines() {
        let case: Value = serde_json::from_str(line).unwrap();
        let request = match case["operation"].as_str().unwrap() {
            "InvokeModel" => http::Request::post("/model/anthropic.demo-v1%3A0/invoke")
                .header("x-simulator-service", "bedrock-runtime"),
            "Converse" => http::Request::post("/model/anthropic.demo-v1:0/converse")
                .header("x-simulator-service", "bedrock"),
            version => http::Request::post("/v1/messages")
                .header("anthropic-version", version)
                .header("anthropic-workspace-id", "wrkspc_01Demo"),
        }
        .header("content-type", "application/json")
        .body(serde_json::to_vec(&case["body"]).unwrap())
        .unwrap();
        let message_id = if request.uri().path() == "/v1/messages" {
            "msg_01AAAAAAAAAAAAAAAAAAAAAA"
        } else {
            "msg_bdrk_000000000000000000000000"
        };
        let response = bedrock_runtime::handle(&Fixed, &request, true, |op, body| {
            let call = prepare_after_admission(&config, op, body)?;
            assert_eq!(
                serde_json::from_slice::<Value>(call.payload()).unwrap(),
                case["chat"]
            );
            call.finish(
                200,
                "application/json",
                &serde_json::to_vec(&case["reply"]).unwrap(),
                message_id,
                12,
            )
        })
        .unwrap()
        .unwrap();
        assert_eq!(
            response.headers()["x-amzn-requestid"],
            "00000000-0000-0000-0000-000000000000"
        );
        assert_eq!(
            response.headers()["content-length"],
            response.body().len().to_string()
        );
        assert_eq!(response.body().last(), Some(&b'\n'));
        let value: Value = serde_json::from_slice(response.body()).unwrap();
        if request.uri().path() == "/v1/messages" {
            assert_eq!(
                response.headers()["anthropic-workspace-id"],
                "wrkspc_01Demo"
            );
            assert_eq!(
                response.headers()["request-id"],
                "req_01AAAAAAAAAAAAAAAAAAAAAA"
            );
        }
        if let Some(problem) = case["invalid"].as_str() {
            assert_eq!(response.status(), 400);
            assert_eq!(value.get("error").unwrap_or(&value)["message"], problem);
        } else {
            assert_eq!(response.status(), 200);
            assert_eq!(Some(response.body().len()), lengths.next());
            let mut expected = case["answer"].clone();
            if expected.get("id").is_some() {
                expected["id"] = message_id.into();
            }
            assert_eq!(value, expected);
            for (name, values) in case["headers"].as_object().unwrap() {
                assert_eq!(
                    response.headers()[name.as_str()],
                    values[0].as_str().unwrap()
                );
            }
        }
    }
    assert_eq!(lengths.next(), None);
    let unrelated = http::Request::post("/model/demo/invoke")
        .body(vec![])
        .unwrap();
    assert!(
        bedrock_runtime::handle(&Fixed, &unrelated, true, |_, _| unreachable!())
            .unwrap()
            .is_none()
    );
}
