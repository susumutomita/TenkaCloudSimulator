#![cfg(all(feature = "gcp-universalledger", not(target_family = "wasm")))]
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

const KEY: &str = "-----BEGIN PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE8f+Tz311ErHrRJeabJkjkagKJXhN
cmC5ulKqtsdNpp8JxXEtaL/ZKBIWprM3UnMSAQwcgUAPoQWs8dOjfS946w==
-----END PUBLIC KEY-----
";
const OTHER: &str = "-----BEGIN PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEcFJzHa3Q4oZXOPIKM/IfL4OE6xCg
Ck7yqle5+w61SRniyMWXIrd7BZh/wXGbbNjyTFijvU5b/21lpcbxjBCtkQ==
-----END PUBLIC KEY-----
";

#[test]
fn a_start_with_the_key_of_the_operator_creates_the_ledger_once() {
    let dir = tempfile::tempdir().unwrap();
    let open = |key: Option<&str>| {
        let options = schema::Options {
            universal_ledger_key: key.map(str::as_bytes),
            ..Default::default()
        };
        schema::open(&dir.path().join("s.db"), &options, &NativeHost::default())
    };
    for (key, enabled) in [(None, false), (Some(KEY), true), (None, true)] {
        let db = open(key).unwrap();
        let address = "127.0.0.1:9000".parse().unwrap();
        let sim = Simulator::development(NativeHost::default(), address, db).unwrap();
        let call = |method: &str, path: &str, body: Value| {
            let request = Request::builder()
                .method(method)
                .uri(format!("/_simulator/{path}"))
                .header(header::HOST, "127.0.0.1:9000")
                .header(header::CONTENT_TYPE, "application/json");
            let body = match body {
                Value::Null => vec![],
                body => body.to_string().into_bytes(),
            };
            let reply = sim.handle(request.body(body).unwrap());
            let value: Value = serde_json::from_slice(reply.body()).unwrap();
            (reply.status().as_u16(), value)
        };
        let (_, about) = call("GET", "v1/capabilities", Value::Null);
        let about = &about["gcpUniversalLedger"];
        assert_eq!(
            about["methods"].as_array().map(Vec::len),
            enabled.then_some(7)
        );
        let base = "providers/gcp/universalledger/v1/projects/tenkacloud-local/locations/us-central1/endpoints";
        let (status, endpoints) = call("GET", base, Value::Null);
        assert_eq!(status, if enabled { 200 } else { 403 }, "{endpoints}");
        // The account of the operator, in a query without a signature:
        // message 1 {field 3 {field 1: "platform-operator"}}.
        let query = "ChUaEwoRcGxhdGZvcm0tb3BlcmF0b3I=";
        let (status, answer) = call(
            "POST",
            &format!("{base}/local-testing:queryData"),
            json!({"serializedSignedQueryRequest": query}),
        );
        assert_eq!(status, if enabled { 200 } else { 403 }, "{answer}");
        assert_eq!(
            answer["account"]["sequenceNumber"].as_str(),
            enabled.then_some("0")
        );
    }
    for (key, why) in [
        (OTHER, "began with another key"),
        ("no key", "one PEM block"),
    ] {
        let refused = open(Some(key)).unwrap_err().to_string();
        assert!(refused.contains(why), "{refused}");
    }
}
