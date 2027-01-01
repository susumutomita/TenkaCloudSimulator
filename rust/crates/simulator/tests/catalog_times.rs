//! Times of a request reach the functions on plain JSON, and their times reach the answer.
#![cfg(feature = "aws")]
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

const EVENTS: &str = r#"{
 "eventTypes":[{"service":"EC2","code":"AWS_EC2_OPERATIONAL_ISSUE","category":"issue"}],
 "events":[{"arn":"arn:aws:health:us-east-1::event/EC2/AWS_EC2_OPERATIONAL_ISSUE/1",
  "startTime":"2026-11-05T00:00:00Z","lastUpdatedTime":"2026-11-05T01:00:00.250Z",
  "eventScopeCode":"PUBLIC","description":"Synthetic issue","entities":[]}]
}"#;

#[test]
fn filters_take_times_and_answers_show_them() {
    let host = NativeHost::default();
    let db = schema::memory(&Default::default(), &host).unwrap();
    let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db)
        .unwrap()
        .with_health_events(Some(EVENTS.into()))
        .unwrap();
    let send = |service: &str, method: &str, path: &str, target: &str, body: Value| {
        let mut request = http::Request::builder()
            .method(method)
            .uri(path)
            .header("Host", "127.0.0.1:9000")
            .header("x-simulator-service", service);
        let mut data = Vec::new();
        if !target.is_empty() {
            request = request
                .header("content-type", "application/x-amz-json-1.1")
                .header("x-amz-target", target);
            data = body.to_string().into_bytes();
        }
        let reply = sim.handle(request.body(data).unwrap());
        let body: Value = serde_json::from_slice(reply.body()).unwrap();
        (reply.status().as_u16(), body)
    };
    let events = |from: f64| {
        let filter = json!({"filter":{"startTimes":[{"from":from}]}});
        let target = "AWSHealth_20160804.DescribeEvents";
        let (code, body) = send("health", "POST", "/", target, filter);
        assert_eq!(code, 200, "{body}");
        body["events"].clone()
    };
    let start = 1_793_836_800.;
    let found = events(start);
    assert_eq!(found[0]["startTime"].as_f64(), Some(start));
    assert_eq!(found[0]["lastUpdatedTime"].as_f64(), Some(start + 3600.25));
    assert_eq!(events(start + 1.), json!([]));

    let (code, body) = send(
        "config",
        "POST",
        "/",
        "StarlingDoveService.GetResourceConfigHistory",
        json!({"resourceType":"AWS::S3::Bucket","resourceId":"none",
            "earlierTime":start,"laterTime":start + 1.}),
    );
    assert_eq!(code, 400);
    assert_eq!(body["__type"], "ResourceNotDiscoveredException", "{body}");

    for (query, expected) in [("", 200), ("?byProvider=Local", 400)] {
        let path = format!("/foundation-models{query}");
        let (code, body) = send("bedrock", "GET", &path, "", Value::Null);
        assert_eq!(code, expected, "{body}");
    }
}
