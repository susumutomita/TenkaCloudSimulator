#![cfg(any(feature = "aws", feature = "aws-bedrock-runtime"))]
use tenka_simulator::{NativeHost, Simulator, schema};

#[test]
fn text_operations_remain_disabled_without_inference() {
    let host = NativeHost::default();
    let db = schema::memory(&Default::default(), &host).unwrap();
    let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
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
        let reply = sim.handle(
            http::Request::post(path)
                .header("Host", "127.0.0.1:9000")
                .header("x-simulator-service", hint)
                .header("anthropic-version", "2023-06-01")
                .header("anthropic-workspace-id", "wrkspc_01Demo")
                .header("content-type", "application/json")
                .body(serde_json::to_vec(&line["body"]).unwrap())
                .unwrap(),
        );
        assert_eq!(reply.status(), 501);
        assert_eq!(reply.headers()["x-amzn-requestid"].len(), 36);
        let val: serde_json::Value = serde_json::from_slice(reply.body()).unwrap();
        if path == "/v1/messages" {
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
