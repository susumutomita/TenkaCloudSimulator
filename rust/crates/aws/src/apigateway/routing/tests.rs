use super::*;
use serde_json::{Value, json};
use std::sync::atomic::AtomicU64;

const BASE: &str = "/_execute-api/us-east-1/abcdef0123/live";
fn target(r: &Input) -> Target {
    assert!(matches(r));
    let Endpoint::Invoke(t) = endpoint(r).unwrap() else {
        panic!()
    };
    t
}
fn proxy() -> Resource {
    Resource {
        path: "/{proxy+}".into(),
        resource_methods: [(
            "ANY".into(),
            Method {
                method_integration: Some(Default::default()),
                http_method: "ANY".into(),
                ..Default::default()
            },
        )]
        .into(),
        ..Default::default()
    }
}
fn route(t: &Target) -> Route {
    selected(
        Api {
            id: t.api.clone(),
            ..Default::default()
        },
        Stage {
            stage_name: t.stage.clone(),
            ..Default::default()
        },
        &[proxy()],
        &t.path,
        "POST",
    )
    .unwrap()
}

#[test]
fn control_and_immutable_route() {
    let control = Request::builder()
        .uri("/restapis")
        .header("x-simulator-service", "apigateway")
        .body(vec![])
        .unwrap();
    assert!(matches!(endpoint(&control),Ok(Endpoint::Control(region)) if region=="us-east-1"));
    let mut r = Request::builder()
        .uri(format!("{BASE}/fixed"))
        .method("POST")
        .body(vec![])
        .unwrap();
    let t = target(&r);
    assert_eq!(t.region, "us-east-1");
    let fixed = Resource {
        path: "/fixed".into(),
        ..Default::default()
    };
    assert!(matches!(
        selected(
            Default::default(),
            Default::default(),
            &[proxy(), fixed],
            &t.path,
            "POST"
        ),
        Err(Error("MissingAuthenticationTokenException", _))
    ));
    assert_eq!(route(&t).method.http_method, "ANY");
    r.headers_mut()
        .insert("x-simulator-service", "s3".parse().unwrap());
    assert!(!matches(&r));
    assert!(endpoint(&r).is_err());
    for query in [
        "X-Amz-Credential=a",
        "X-Amz-%41lgorithm=b",
        "a=%zz&X-Amz-Security-Token=d",
    ] {
        let r = Request::builder()
            .uri(format!("{BASE}/fixed?{query}"))
            .body(vec![])
            .unwrap();
        assert!(matches!(endpoint(&r), Err(Error("BadRequestException", _))));
    }
}

#[test]
fn application_projection_and_event_budget() {
    let mut r = Request::builder()
        .uri(format!("{BASE}/a%2Fb///?a=one+two&a=%E9%9B%AA&b="))
        .method("POST")
        .header("x-application", "first")
        .header("X-Application", "last")
        .header("authorization", "Bearer app")
        .header("cookie", "excluded-cookie")
        .header("x-simulator-token", "excluded-token")
        .header("proxy-authorization", "excluded-proxy")
        .header("connection", "excluded-connection")
        .body(b"<data>".to_vec())
        .unwrap();
    let t = target(&r);
    let selected = route(&t);
    let seq = AtomicU64::new(15);
    let bytes = event(&r, &t, &selected, &seq).unwrap();
    let text = std::str::from_utf8(&bytes).unwrap();
    assert!(!text.contains("excluded"));
    assert!(text.contains(r"\u003cdata\u003e"));
    let v: Value = serde_json::from_slice(&bytes).unwrap();
    assert_eq!(
        v["multiValueHeaders"]["x-application"],
        json!(["first", "last"])
    );
    assert_eq!(
        v["headers"],
        json!({"authorization":"Bearer app","x-application":"last"})
    );
    assert_eq!(
        v["multiValueQueryStringParameters"]["a"],
        json!(["one two", "雪"])
    );
    assert_eq!(v["queryStringParameters"], json!({"a":"雪","b":""}));
    assert_eq!(v["pathParameters"], json!({"proxy":"a/b///"}));
    assert!(v["stageVariables"].is_null());
    assert_eq!(v["requestContext"]["path"], "/live/a/b///");
    assert_eq!(
        v["requestContext"]["requestId"],
        "TCSIMREST0000000000000010"
    );
    let overhead = bytes.len() - r"\u003cdata\u003e".len();
    *r.body_mut() = vec![b'x'; rules::EVENT_LIMIT - overhead];
    assert_eq!(
        event(&r, &t, &selected, &seq).unwrap().len(),
        rules::EVENT_LIMIT
    );
    r.body_mut().push(b'x');
    assert!(event(&r, &t, &selected, &seq).is_err());
    *r.body_mut() = vec![0xff];
    assert!(event(&r, &t, &selected, &seq).is_err());
    r.body_mut().clear();
    for query in ["x=one;two", "x=%zz", "%ff=a", "a=%ff"] {
        *r.uri_mut() = format!("{BASE}/a?{query}").parse().unwrap();
        assert!(event(&r, &t, &selected, &seq).is_err());
    }
}

#[test]
fn response_projection_and_validation() {
    let raw=br#"{"statusCode":422,"headers":{"X-App-A":"old","Content-Type":"text/html","Location":"ignored","Set-Cookie":"ignored"},"multiValueHeaders":{"x-app-a":["one","two"]},"body":"text"}"#;
    let download = response(raw, false).unwrap();
    assert_eq!(download.status(), 422);
    assert_eq!(
        download.headers()["content-type"],
        "application/octet-stream"
    );
    assert!(!download.headers().contains_key("location"));
    assert!(!download.headers().contains_key("set-cookie"));
    assert_eq!(
        download
            .headers()
            .get_all("x-app-a")
            .iter()
            .map(|v| v.to_str().unwrap())
            .collect::<Vec<_>>(),
        ["one", "two"]
    );
    assert_eq!(
        response(raw, true).unwrap().headers()["content-type"],
        "text/html"
    );
    for invalid in [
        "null",
        "{}",
        r#"{"statusCode":200} {}"#,
        r#"{"statusCode":600}"#,
        r#"{"statusCode":199}"#,
        r#"{"statusCode":200,"isBase64Encoded":true}"#,
        r#"{"statusCode":200,"extra":false}"#,
        r#"{"statusCode":200,"multiValueHeaders":{"bad name":[]}}"#,
        r#"{"statusCode":200,"headers":{"x-test":"a\r\nb"}}"#,
        r#"{"statusCode":200,"body":{},"body":"text"}"#,
    ] {
        assert!(response(invalid.as_bytes(), false).is_err(), "{invalid}");
    }
    let raw =
        json!({"statusCode":200,"multiValueHeaders":{"A".repeat(100):vec!["";3000]}}).to_string();
    assert!(raw.len() < rules::EVENT_LIMIT);
    assert!(response(raw.as_bytes(), true).is_err());
}
