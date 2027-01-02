use serde_json::{Value, json};
use std::{
    sync::{Arc, Mutex, atomic::AtomicBool},
    time::Duration,
};
use tenka_sim_aws::{
    bedrock_runtime::{
        self, Backend, Error, Inference, Limit, Operation, Prompt, Reason, Text, ollama, prepare,
    },
    claudeplatform::{self, Caller},
};
use tenka_sim_rules::{
    policy::{ADMINISTRATOR, Decision},
    startup::Bedrock,
};

fn settings<'a>(models: &'a [String], claude: &'a [String]) -> Bedrock<'a> {
    Bedrock {
        backend: Some("ollama"),
        models,
        claude,
        ..Default::default()
    }
}

/// Encodes and decodes as the Ollama backend does, without a socket.
#[derive(Clone, Default)]
struct Scripted {
    status: u16,
    media: String,
    reply: Arc<Mutex<Vec<u8>>>,
    seen: Arc<Mutex<Vec<Vec<u8>>>>,
}

impl Backend for Scripted {
    fn name(&self) -> &'static str {
        "ollama"
    }
    fn generate(&self, model: &str, prompt: &Prompt, _: &Limit<'_>) -> Result<Text, Error> {
        self.seen
            .lock()
            .unwrap()
            .push(ollama::encode(model, prompt)?);
        ollama::decode(self.status, &self.media, &self.reply.lock().unwrap())
    }
}

/// Zero entropy, and a clock that moves 12 ms at each look.
#[derive(Default)]
struct Fixed(std::sync::atomic::AtomicU64);
impl tenka_sim_core::Host for Fixed {
    fn unix_millis(&self) -> i64 {
        0
    }
    fn elapsed(&self) -> Duration {
        Duration::from_millis(self.0.fetch_add(12, std::sync::atomic::Ordering::Relaxed))
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
        bytes.fill(0);
        Ok(())
    }
    fn sleep(&self, _: Duration) -> tenka_sim_core::Task {
        unreachable!()
    }
    fn spawn(&self, _: tenka_sim_core::Task) {
        unreachable!()
    }
    fn log(&self, _: &str) {
        unreachable!()
    }
}

#[test]
fn text_routes_send_the_chat_and_give_the_answer_of_go() {
    let models = ["anthropic.demo-v1:0=local:1b".into()];
    let claude = ["claude-demo=local:2b".into()];
    let backend = Scripted {
        status: 200,
        media: "application/json".into(),
        ..Default::default()
    };
    let inference =
        Inference::with_backend(&settings(&models, &claude), Box::new(backend.clone())).unwrap();
    let state = tenka_sim_core::schema::initialize(
        rusqlite::Connection::open_in_memory().unwrap(),
        |tx| {
            tx.execute_batch(include_str!("../../../generated/schema/default.sql"))?;
            tx.execute("INSERT INTO aws_claude_workspaces(id,region,name,color,compartment,tags,created_ms) VALUES('wrkspc_01Demo','us-east-1','Demo','#000000','','{}',1)", [])?;
            Ok(())
        },
    );
    let state = Mutex::new(state.unwrap());
    let caller = Caller {
        principal: ADMINISTRATOR,
        ordinary: true,
    };
    // Fixed Go a1349057, with the wire-length IDs used by each gateway. The
    // body, chat, reply and answer are parsed JSON.
    let mut lengths = [245, 188, 169, 234, 232, 273, 215, 262].into_iter();
    for line in include_str!("bedrock_runtime/turns.jsonl").lines() {
        let case: Value = serde_json::from_str(line).unwrap();
        *backend.reply.lock().unwrap() = serde_json::to_vec(&case["reply"]).unwrap();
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
        let host = Fixed::default();
        let messages = request.uri().path() == "/v1/messages";
        let response = if messages {
            assert!(claudeplatform::matches(&request));
            claudeplatform::handle(&state, &host, Some(&inference), &caller, &request).unwrap()
        } else {
            assert!(bedrock_runtime::selected(
                request.headers(),
                request.uri().path()
            ));
            bedrock_runtime::handle(&host, Some(&inference), "learner", &request, |_, _| {
                Ok(Decision::Allowed)
            })
            .unwrap()
        };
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
        if messages {
            assert_eq!(
                response.headers()["anthropic-workspace-id"],
                "wrkspc_01Demo"
            );
            assert_eq!(
                response.headers()["request-id"],
                "req_01AAAAAAAAAAAAAAAAAAAAAA"
            );
        }
        let sent = backend.seen.lock().unwrap().pop();
        if let Some(problem) = case["invalid"].as_str() {
            assert_eq!((response.status().as_u16(), sent), (400, None));
            assert_eq!(value.get("error").unwrap_or(&value)["message"], problem);
            continue;
        }
        assert_eq!(response.status(), 200);
        let sent = sent.unwrap();
        assert_eq!(
            serde_json::from_slice::<Value>(&sent).unwrap(),
            case["chat"]
        );
        // The string literals observed at Go's loopback server.
        let encoded = std::str::from_utf8(&sent).unwrap();
        for part in case["encoded_text"].as_array().unwrap() {
            assert!(encoded.contains(part.as_str().unwrap()));
        }
        assert_eq!(Some(response.body().len()), lengths.next());
        let mut expected = case["answer"].clone();
        if expected.get("id").is_some() {
            expected["id"] = if messages {
                "msg_01AAAAAAAAAAAAAAAAAAAAAA".into()
            } else {
                "msg_bdrk_000000000000000000000000".into()
            };
        }
        assert_eq!(value, expected);
        for (name, values) in case["headers"].as_object().unwrap() {
            assert_eq!(
                response.headers()[name.as_str()],
                values[0].as_str().unwrap()
            );
        }
    }
    assert_eq!(lengths.next(), None);
}

#[test]
fn only_an_opted_in_operator_mapping_can_prepare_a_call() {
    let op = Operation::Converse("anthropic.demo");
    let body = br#"{"messages":[{"role":"user","content":[{"text":"Hello"}]}]}"#;
    let start = |config: &Bedrock<'_>| Inference::with_backend(config, Box::<Scripted>::default());
    let models = ["anthropic.demo=small:1b".into()];
    let mut config = settings(&models, &[]);
    let inference = start(&config).unwrap();
    assert!(prepare(&inference, op, body).is_ok());
    let claude = Operation::Claude("2026-10-21");
    assert_eq!(
        prepare(&inference, claude, body).err(),
        Some(Error::Disabled)
    );
    assert_eq!(
        prepare(&inference, op, &vec![b' '; (1 << 20) + 1]).err(),
        Some(Error::TooLarge)
    );
    config.unauthenticated = true;
    assert!(start(&config).is_err());
    config.unauthenticated = false;
    config.url = Some("http://example.invalid:11434");
    assert!(start(&config).is_err());
    let other = ["anthropic.other=small:1b".into()];
    assert_eq!(
        prepare(&start(&settings(&other, &[])).unwrap(), op, body).err(),
        Some(Error::MissingModel("anthropic.demo".into()))
    );
    let cloud = ["anthropic.demo=small:cloud".into()];
    assert!(start(&settings(&cloud, &[])).is_err());
}

#[test]
fn incomplete_or_unsupported_model_output_never_becomes_a_message() {
    let decode = |value: &Value| {
        let text = ollama::decode(200, "application/json", &serde_json::to_vec(value).unwrap());
        text.map(|text| text.text).err()
    };
    assert_eq!(
        decode(&json!({})),
        Some(Error::Backend(200, Reason::Incomplete))
    );
    let reply =
        json!({"done":true,"done_reason":"stop","message":{"role":"assistant","content":"Sample"}});
    assert_eq!(decode(&reply), None);
    for (path, value, reason) in [
        ("/remote_host", json!("example.invalid"), Reason::Remote),
        ("/remote_model", json!("external"), Reason::Remote),
        ("/done", json!(false), Reason::Incomplete),
        ("/done_reason", json!("unknown"), Reason::Completion),
        ("/error", json!("reported failure"), Reason::Reported),
        ("/message/tool_calls", json!([{}]), Reason::NonText),
    ] {
        let mut changed = reply.clone();
        let (parent, name) = path.rsplit_once('/').unwrap();
        changed.pointer_mut(parent).unwrap()[name] = value;
        assert_eq!(decode(&changed), Some(Error::Backend(200, reason)));
    }
}

#[test]
fn local_failures_match_both_go_error_envelopes() {
    // Go f3f4e8cb, Ollama response decoder and the two error writers.
    let cases = include_str!("bedrock_runtime/errors.jsonl");
    assert_eq!(cases.lines().count(), 11);
    for line in cases.lines() {
        let case: Value = serde_json::from_str(line).unwrap();
        for (key, op, header) in [
            (
                "bedrock",
                Operation::Converse("anthropic.demo"),
                "x-amzn-errortype",
            ),
            ("claude", Operation::Claude("2026-10-21"), "x-should-retry"),
        ] {
            let failure = ollama::decode(
                case["status"].as_u64().unwrap() as u16,
                case["media"].as_str().unwrap(),
                case["body"].as_str().unwrap().as_bytes(),
            )
            .err()
            .unwrap();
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
fn limits_name_their_value_in_both_envelopes() {
    let deadline = |seconds: f64| Error::Timeout(Duration::from_secs_f64(seconds));
    for (error, claude, status, text) in [
        (
            deadline(60.0),
            false,
            408,
            "The local backend did not finish before the request deadline (at most 1m0s).",
        ),
        (
            deadline(1.25),
            true,
            504,
            "The local backend did not finish before the request deadline (at most 1.25s).",
        ),
        (
            Error::SlotsBusy(3),
            true,
            529,
            "All 3 local inference slots are busy; retry later.",
        ),
    ] {
        let operation = if claude {
            Operation::Claude("2026-10-21")
        } else {
            Operation::Converse("anthropic.demo")
        };
        let reply = error.response(operation, "req_sample").unwrap();
        let body = reply.body();
        assert_eq!(reply.status(), status);
        assert_eq!(body.get("error").unwrap_or(body)["message"], text);
    }
}

// A listener of this test answers as the local engine. No model runs.
#[cfg(not(target_family = "wasm"))]
mod transport {
    #![expect(
        clippy::disallowed_methods,
        clippy::disallowed_types,
        reason = "a loopback listener and its threads stand in for the local engine"
    )]
    use super::*;
    use std::{
        io::{Read, Write},
        net::TcpListener,
        sync::atomic::Ordering,
        time::Instant,
    };

    const BODY: &[u8] = br#"{"messages":[{"role":"user","content":[{"text":"Hello"}]}]}"#;
    const MODEL: &str = "anthropic.demo";

    fn start(listener: &TcpListener, timeout_ms: i64, slots: i64) -> Inference {
        let models = [format!("{MODEL}=small:1b")];
        let url = format!("http://{}/", listener.local_addr().unwrap());
        Inference::start(
            &Bedrock {
                url: Some(&url),
                timeout_ns: Some(timeout_ms * 1_000_000),
                concurrency: Some(slots),
                ..settings(&models, &[])
            },
            None,
        )
        .unwrap()
    }

    fn ask(inference: &Inference, gone: Option<&AtomicBool>) -> Result<Value, Error> {
        inference
            .answer(&Fixed::default(), Operation::Converse(MODEL), BODY, gone)
            .map(http::Response::into_body)
    }

    fn accept(listener: &TcpListener) -> std::net::TcpStream {
        let (mut socket, _) = listener.accept().unwrap();
        let mut head = Vec::new();
        while !head.ends_with(b"}\n") {
            let mut byte = [0];
            socket.read_exact(&mut byte).unwrap();
            head.push(byte[0]);
        }
        let head = String::from_utf8(head).unwrap();
        assert!(head.starts_with("POST /api/chat HTTP/1.1\r\n"), "{head}");
        socket
    }

    #[test]
    fn one_exchange_is_bounded_and_goes_to_the_configured_address_only() {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let inference = start(&listener, 60_000, 1);
        let good =
            r#"{"done":true,"done_reason":"stop","message":{"role":"assistant","content":"Hi"}}"#;
        let json = "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n";
        let long = "x".repeat(1 << 20);
        let unread = Error::Backend(200, Reason::Unread);
        for (reply, expected) in [
            (
                format!("{json}Content-Length: {}\r\n\r\n{good}", good.len()),
                None,
            ),
            (
                format!(
                    "{json}Transfer-Encoding: chunked\r\n\r\n{:x}\r\n{good}\r\n0\r\n\r\n",
                    good.len()
                ),
                None,
            ),
            (
                "HTTP/1.1 307 Temporary Redirect\r\nLocation: http://127.0.0.1:9/\r\nContent-Length: 0\r\n\r\n".into(),
                Some(Error::Backend(307, Reason::Http)),
            ),
            (format!("{json}Content-Length: 99\r\n\r\n{good}"), Some(unread)),
            (
                format!("{json}\r\n{good}{long}"),
                Some(Error::Backend(200, Reason::Oversize)),
            ),
            (
                format!("{json}X-Long: {}\r\n\r\n{good}", &long[..20_000]),
                Some(Error::Unavailable),
            ),
            ("garbage\r\n\r\n".into(), Some(Error::Unavailable)),
            (String::new(), Some(Error::Unavailable)),
        ] {
            std::thread::scope(|scope| {
                scope.spawn(|| {
                    // The client may close before the last byte of a refused reply.
                    let _ = accept(&listener).write_all(reply.as_bytes());
                });
                assert_eq!(ask(&inference, None).err(), expected, "{:.60}", reply);
            });
        }
        drop(listener);
        assert_eq!(ask(&inference, None), Err(Error::Unavailable));
    }

    #[test]
    fn a_generation_ends_with_its_deadline_its_caller_or_the_simulator() {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let inference = start(&listener, 1_000, 1);
        let gone = AtomicBool::new(false);
        for (expected, stop) in [
            (Error::Timeout(Duration::from_secs(1)), None),
            (Error::Canceled, Some(&gone)),
            (Error::Canceled, None),
        ] {
            let close = expected == Error::Canceled && stop.is_none();
            std::thread::scope(|scope| {
                let waiting = scope.spawn(|| ask(&inference, stop));
                // The headers arrived. The one deadline covers the body too.
                let mut socket = accept(&listener);
                socket
                    .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\n{")
                    .unwrap();
                assert_eq!(ask(&inference, None), Err(Error::SlotsBusy(1)));
                let started = Instant::now();
                if close {
                    inference.close();
                }
                if let Some(flag) = stop {
                    flag.store(true, Ordering::Release);
                }
                assert_eq!(waiting.join().unwrap(), Err(expected));
                assert!(started.elapsed() < Duration::from_secs(5));
                // The connection ends with the exchange.
                assert_eq!(socket.read(&mut [0]).unwrap(), 0);
            });
        }
        assert_eq!(ask(&inference, None), Err(Error::Canceled));
    }
}
