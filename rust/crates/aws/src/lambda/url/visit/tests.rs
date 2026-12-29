use super::*;
use serde_json::Value;
use std::sync::atomic::AtomicU64;
const ADDRESS: &str = "/_lambda-url/us-east-1/00000000000000000000000000000000";

#[test]
fn local_application_event() {
    let mut r = http::Request::builder()
        .uri(format!("{ADDRESS}/a%20b?x=1&x=2&z=a+b"))
        .method("POST")
        .header("content-type", "application/json; charset=UTF-8")
        .header("cookie", "ignored")
        .header("x-simulator-value", "ignored")
        .header("x-amz-security-token", "ignored")
        .header("x-forwarded-for", "192.0.2.1")
        .header("user-agent", "example")
        .header("x-application", "one")
        .header("x-application", "two")
        .body(br#"{"k":1}"#.to_vec())
        .unwrap();
    r.extensions_mut()
        .insert("127.0.0.1:1234".parse::<std::net::SocketAddr>().unwrap());
    let raw = event::build(&r, &target(&r).unwrap(), 123, &AtomicU64::new(0)).unwrap();
    let event: Value = serde_json::from_slice(&raw).unwrap();
    assert_eq!(event["rawPath"], "/a%20b");
    assert_eq!(event["queryStringParameters"], json!({"x":"1,2","z":"a b"}));
    assert_eq!(
        event["requestContext"]["time"],
        "01/Jan/1970:00:00:00 +0000"
    );
    assert_eq!(
        event["requestContext"]["requestId"],
        "TCSIMURL0000000000000001"
    );
    assert_eq!(event["requestContext"]["http"]["protocol"], "HTTP/1.1");
    assert_eq!(event["headers"]["x-forwarded-for"], "192.0.2.1, 127.0.0.1");
    assert_eq!(event["headers"]["x-application"], "one,two");
    assert!(!String::from_utf8(raw).unwrap().contains("ignored"));
    assert_eq!(event["body"], r#"{"k":1}"#);
}

#[test]
fn binary_and_bounds() {
    let build = |query: &str, data: Vec<u8>| {
        let r = http::Request::builder()
            .uri(format!("{ADDRESS}?{query}"))
            .body(data)
            .unwrap();
        event::build(&r, &target(&r).unwrap(), 0, &AtomicU64::new(0))
    };
    let event: Value = serde_json::from_slice(&build("", b"a=1".to_vec()).unwrap()).unwrap();
    assert_eq!(event["body"], "YT0x");
    assert_eq!(event["isBase64Encoded"], true);
    assert_eq!(
        build("x=%ff", vec![]).unwrap_err(),
        "the query is not UTF-8"
    );
    for field in ["a=b;c=d", "a=%zz", "a=%ff&b=%"] {
        assert!(
            build(field, vec![])
                .unwrap_err()
                .contains("percent-encoding")
        );
    }
    assert_eq!(build("", vec![1; LIMIT]).unwrap_err(), "it exceeds 256 KiB");
}

#[test]
fn download_only() {
    for payload in [r#""text""#, r#"{"a":1}"#] {
        let reply = response::parse(payload.as_bytes()).unwrap();
        assert_eq!(reply.status(), 200);
        assert_eq!(reply.body(), payload.as_bytes());
    }
    let reply=response::parse(br#"{"statusCode":201,"body":"aGk=","isBase64Encoded":true,"cookies":["a=b"],"headers":{"Set-Cookie":"bad","X-App-A":"ok","Location":"bad","Content-Type":"text/html"}}"#).unwrap();
    assert_eq!(reply.status(), 201);
    assert_eq!(reply.body(), b"hi");
    assert_eq!(reply.headers()["content-type"], "application/octet-stream");
    assert_eq!(reply.headers()["x-app-a"], "ok");
    assert!(!reply.headers().contains_key("location"));
    assert!(!reply.headers().contains_key("set-cookie"));
    for invalid in [
        r#"{"statusCode":"200"}"#,
        r#"{"statusCode":199}"#,
        r#"{"statusCode":600}"#,
        r#"{"statusCode":200,"cookies":"a=b"}"#,
        r#"{"statusCode":200,"body":"*","isBase64Encoded":true}"#,
        r#"{"statusCode":200,"multiValueHeaders":{"a":["b"]}}"#,
        r#"{"statusCode":200,"headers":{"X-App-A":"a\nb"}}"#,
        r#"{"statusCode":200,"extra":true}"#,
    ] {
        assert!(response::parse(invalid.as_bytes()).is_none(), "{invalid}");
    }
}

#[test]
fn both_permissions_and_live_binding_are_required() {
    let mut db = crate::schema::test_db().unwrap();
    let r = http::Request::builder().uri(ADDRESS).body(vec![]).unwrap();
    let t = target(&r).unwrap();
    db.execute(
        "INSERT INTO aws_lambda_functions VALUES(?,'fn','{}',0)",
        [t.region],
    )
    .unwrap();
    db.execute(
        "INSERT INTO aws_lambda_urls VALUES(?,?,'fn','stamp')",
        [t.id, t.region],
    )
    .unwrap();
    let mut statements = vec![];
    assert_eq!(
        permitted(&mut db, &t, "fn").unwrap_err().0,
        "AccessDeniedException"
    );
    for action in ["lambda:InvokeFunctionUrl", "lambda:InvokeFunction"] {
        statements.push(json!({"Sid":action,"Effect":"Allow","Principal":"*","Resource":store::arn(t.region,"fn"),"Action":action,"Condition":{}}));
        let raw = json!({"Version":"2012-10-17","Id":"default","Statement":statements}).to_string();
        db.execute(
            "INSERT OR REPLACE INTO aws_lambda_resource_policies VALUES(?,'fn','1',?)",
            [t.region, &raw],
        )
        .unwrap();
        assert_eq!(permitted(&mut db, &t, "fn").is_ok(), statements.len() == 2);
    }
    db.execute("DELETE FROM aws_lambda_urls", []).unwrap();
    assert_eq!(
        permitted(&mut db, &t, "fn").unwrap_err().0,
        "ResourceNotFoundException"
    );
}
