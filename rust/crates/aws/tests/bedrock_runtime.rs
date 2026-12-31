// The integration owner will register the module in aws/src/lib.rs.
#[path = "../src/bedrock_runtime/mod.rs"]
mod bedrock_runtime;
use bedrock_runtime::{Error, Operation, prepare_after_admission};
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
        let answer = call
            .finish(
                200,
                "application/json",
                &serde_json::to_vec(&case["reply"]).unwrap(),
                "msg_sample",
                12,
            )
            .unwrap();
        assert_eq!(answer, case["answer"]);
        counts.0 += 1;
    }
    assert_eq!(counts, (5, 7));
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
    assert_eq!(prepare(&settings(&other, &[])), Some(Error::MissingModel));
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
    };
    assert_eq!(finish(404, b""), Err(Error::LocalModelMissing));
    assert_eq!(finish(503, b""), Err(Error::Busy));
    assert_eq!(finish(200, b"{}"), Err(Error::Backend));
    let mut reply =
        json!({"done":true,"done_reason":"stop","message":{"role":"assistant","content":"Sample"}});
    for (path, val, expected) in [
        (
            "remote_host",
            json!("example.invalid"),
            Error::Unrepresentable,
        ),
        ("remote_model", json!("external"), Error::Unrepresentable),
        ("done", json!(false), Error::Backend),
        ("done_reason", json!("unknown"), Error::Backend),
        ("error", json!("reported failure"), Error::Backend),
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
        Err(Error::Unrepresentable)
    );
}
