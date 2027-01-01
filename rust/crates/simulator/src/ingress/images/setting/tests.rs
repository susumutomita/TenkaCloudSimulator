use super::*;
use crate::{NativeHost, schema};
use http::Response;
use serde_json::{Value, json};

const TOKEN: &str = "fixture-operator-token-of-32-characters";
const QUERY: &str = "region=us-east-1&registryId=000000000000&repositoryName=team%2Fapp&repositoryArn=arn%3Aaws%3Aecr%3Aus-east-1%3A000000000000%3Arepository%2Fteam%2Fapp";

fn simulator() -> Simulator<NativeHost> {
    let host = NativeHost::default();
    let db = schema::memory(&Default::default(), &host).unwrap();
    let sim = Simulator::new(host, TOKEN, db).unwrap();
    sim.with_tag_setting("127.0.0.1:4599".parse().unwrap())
}

/// A request of the console. A later header replaces an earlier one.
fn send(
    sim: &Simulator<NativeHost>,
    method: &str,
    path: &str,
    headers: &[(&'static str, &str)],
    body: &str,
) -> Response<Vec<u8>> {
    let mut request = Request::builder()
        .method(method)
        .uri(path)
        .extension("127.0.0.1:50000".parse::<SocketAddr>().unwrap())
        .body(body.as_bytes().to_vec())
        .unwrap();
    let usual = [
        ("host", "127.0.0.1:4599"),
        ("x-simulator-token", TOKEN),
        ("origin", "http://127.0.0.1:4599"),
        ("content-type", "application/json"),
    ];
    for &(name, value) in usual.iter().chain(headers) {
        request.headers_mut().insert(name, value.parse().unwrap());
    }
    sim.handle(request)
}

#[test]
fn only_the_operator_at_this_listener_changes_the_tag_mutability() {
    let sim = simulator();
    let create = json!({"repositoryName": "team/app"}).to_string();
    let aws = [
        (
            "x-amz-target",
            "AmazonEC2ContainerRegistry_V20150921.CreateRepository",
        ),
        ("x-simulator-region", "us-east-1"),
        ("content-type", "application/x-amz-json-1.1"),
    ];
    assert_eq!(send(&sim, "POST", "/", &aws, &create).status(), 200);
    let path = format!("{PATH}?{QUERY}");
    let shown = send(&sim, "GET", &path, &[], "");
    assert_eq!(shown.status(), 200);
    let body: Value = serde_json::from_slice(shown.body()).unwrap();
    assert_eq!(body["imageTagMutability"], "MUTABLE");
    let tag = shown.headers()["etag"].to_str().unwrap();

    let fixed = r#"{"imageTagMutability":"IMMUTABLE"}"#;
    let put = |headers: &[(&'static str, &str)], body: &str| {
        let reply = send(&sim, "PUT", &path, headers, body);
        let body: Value = serde_json::from_slice(reply.body()).unwrap();
        let code = body["code"].as_str().unwrap_or_default();
        (reply.status().as_u16(), code.to_owned())
    };
    let now = ("if-match", tag);
    let twice = r#"{"imageTagMutability":"MUTABLE","imageTagMutability":"IMMUTABLE"}"#;
    let long = format!("{fixed}{}", " ".repeat(128));
    for (headers, body, status, code) in [
        (&[][..], fixed, 428, "RevisionRequired"),
        (&[("if-match", "*")], fixed, 400, "InvalidSelection"),
        (&[now], twice, 400, "InvalidSelection"),
        (&[now], r#"["IMMUTABLE"]"#, 400, "InvalidSelection"),
        (&[now], &long, 413, "RequestTooLarge"),
        (
            &[now, ("content-type", "text/plain")],
            fixed,
            415,
            "UnsupportedMediaType",
        ),
        (&[now, ("x-forwarded-for", "")], fixed, 403, "AccessDenied"),
        (
            &[now, ("x-simulator-principal", "reader")],
            fixed,
            403,
            "AccessDenied",
        ),
        (&[now], fixed, 200, ""),
        (&[now], fixed, 412, "StaleRevision"),
    ] {
        assert_eq!(
            put(headers, body),
            (status, code.into()),
            "{headers:?} {body}"
        );
    }
    assert_eq!(send(&sim, "POST", &path, &[], "").status(), 405);
    let other = path.replace("team%2Fapp", "team%2Fother");
    assert_eq!(send(&sim, "GET", &other, &[], "").status(), 404);

    let marked = |headers: &[(&'static str, &str)]| {
        let reply = send(&sim, "GET", "/_simulator/v1/capabilities", headers, "");
        let body: Value = serde_json::from_slice(reply.body()).unwrap();
        // The console shows the form only in a Region that it finds here.
        assert_eq!(body["regions"], json!(tenka_sim_rules::aws::REGIONS));
        body["services"]["catalog"]["ecrTagMutabilityProfile"].clone()
    };
    assert_eq!(marked(&[]), PROFILE);
    assert_eq!(marked(&[("via", "1.1 proxy")]), Value::Null);
}
