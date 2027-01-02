// SPDX-License-Identifier: MIT
// Historical notice retained for earlier, replaced Kumo adaptations:
// Copyright (c) 2025 sivchari
// Original permission and historical provenance: third_party/KUMO-LICENSE.txt
// and the corresponding third_party/kumo-*.json record.
use super::*;
use serde_json::{Value, json};
use std::{
    sync::atomic::{AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_core::{Task, policy::Policy};

#[derive(Default)]
struct Fixture(AtomicU8);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1_700_000_000_123
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
        b.fill(self.0.fetch_add(1, Ordering::Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
}

fn request(method: &str, path: &str, body: &str) -> Input {
    Request::builder()
        .method(method)
        .uri(path)
        .body(body.as_bytes().to_vec())
        .unwrap()
}

#[test]
fn authorization_precedes_query_and_body() {
    let mut db = crate::schema::test_db().unwrap();
    let host = Fixture::default();
    let policy=Policy::parse(br#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"apigateway:GET","Resource":"arn:aws:apigateway:us-east-1::/restapis"},{"Effect":"Deny","Action":"apigateway:POST","Resource":"*"}]}"#).unwrap();
    Identities::new(&mut db).create("reader", &policy).unwrap();
    let mut send =
        |principal, bound, region, r| handle(&mut db, &host, principal, bound, region, &r);
    let denied = send(
        "reader",
        false,
        "us-east-1",
        request("POST", "/restapis?x=%", "bad"),
    );
    assert_eq!(denied.status(), 403);
    assert_eq!(denied.headers()["x-simulator-iam-decision"], "explicitDeny");
    assert_eq!(
        denied.headers()["x-amzn-errortype"],
        "AccessDeniedException"
    );
    assert_eq!(
        denied.body(),
        b"{\"message\":\"Management action is denied.\"}\n"
    );
    let get = || request("GET", "/rest%61pis", "");
    assert_eq!(
        send("reader", false, "us-east-1", get()).body(),
        b"{\"item\":[]}\n"
    );
    for denied in [
        send("reader", false, "us-west-2", get()),
        send(ADMINISTRATOR, true, "us-east-1", get()),
    ] {
        assert_eq!(denied.status(), 403);
        assert_eq!(denied.headers()["x-simulator-iam-decision"], "implicitDeny");
    }
    let invalid = send(
        "reader",
        false,
        "us-east-1",
        request("GET", "/restapisx", ""),
    );
    assert_eq!(invalid.status(), 501);
    assert!(!invalid.headers().contains_key("x-simulator-iam-decision"));
}

#[test]
fn ordered_case_sensitive_fields_and_pagination() {
    let decode = |b: &[u8]| input::decode(b, &["name", "tags", "endpointConfiguration"]);
    for bad in [
        b"null".as_slice(),
        br#"{"Name":"bad"}"#,
        br#"{"name":1,"name":"ok"}"#,
        br#"{"tags":{"x":1,"x":"ok"}}"#,
        br#"{"endpointConfiguration":{"other":null}}"#,
        br#"{} {}"#,
        b"{\"name\":\"\xff\"}",
    ] {
        assert!(decode(bad).is_err());
    }
    let form=decode(br#"{"name":"first","name":null,"tags":{"x":"A"},"tags":{"y":null},"endpointConfiguration":{"Types":["REGIONAL"]}}"#).unwrap();
    assert_eq!(form.get("name"), "first");
    assert_eq!(form.types, ["REGIONAL"]);
    assert_eq!(form.strings["x"], "A");
    assert_eq!(form.strings["y"], "");
    assert_eq!(
        input::query("limit=500&position=a+b", true).unwrap(),
        (500, "a b".into())
    );
    for raw in [
        "limit=0",
        "limit=501",
        "limit=abc",
        "limit=1&limit=2",
        "position=%",
        "extra",
        "limit=1;b=2",
    ] {
        assert_eq!(
            input::query(raw, true).unwrap_err().0,
            "BadRequestException"
        );
    }
    assert!(input::query("position=", false).is_err());
    let mut db = crate::schema::test_db().unwrap();
    let res = handle(
        &mut db,
        &Fixture::default(),
        ADMINISTRATOR,
        false,
        "us-east-1",
        &request("POST", "/restapis", &" ".repeat((128 << 10) + 1)),
    );
    assert_eq!(res.status(), 400);
    assert_eq!(res.headers()["connection"], "close");
    assert_eq!(
        res.body(),
        b"{\"message\":\"REST API request exceeds128KiB.\"}\n"
    );
}

#[test]
fn regional_management_lifecycle() {
    let mut db = crate::schema::test_db().unwrap();
    let host = Fixture::default();
    let mut call = |method: &str, path: &str, body: &str, status: u16| {
        let reply = handle(
            &mut db,
            &host,
            ADMINISTRATOR,
            false,
            "us-east-1",
            &request(method, path, body),
        );
        assert_eq!(
            reply.status(),
            status,
            "{method} {path}: {:?}",
            String::from_utf8_lossy(reply.body())
        );
        assert_eq!(reply.headers()["x-simulator-iam-decision"], "allowed");
        assert_eq!(reply.headers()["content-type"], "application/json");
        if status == 202 {
            assert!(reply.body().is_empty());
            Value::Null
        } else {
            assert_eq!(reply.body().last(), Some(&b'\n'));
            serde_json::from_slice(reply.body()).unwrap()
        }
    };
    let create = r#"{"name":"Sample","endpointConfiguration":{"types":["REGIONAL"]}}"#;
    let api = call("POST", "/restapis", create, 201);
    let id = api["id"].as_str().unwrap();
    let root = api["rootResourceId"].as_str().unwrap();
    let base = format!("/restapis/{id}");
    assert_eq!(call("GET", &base, "", 200), api);
    let second = call("POST", "/restapis", create, 201);
    assert_eq!(
        call("GET", "/restapis?limit=1", "", 200),
        json!({"item":[api],"position":id})
    );
    assert_eq!(
        call("GET", &format!("/restapis?position={id}"), "", 200),
        json!({"item":[second]})
    );
    let resources = format!("{base}/resources");
    let entry = call(
        "POST",
        &format!("{resources}/{root}"),
        r#"{"pathPart":"hello"}"#,
        201,
    );
    let child = format!("{resources}/{}", entry["id"].as_str().unwrap());
    assert_eq!(call("GET", &child, "", 200), entry);
    assert_eq!(
        call("GET", &format!("{resources}?limit=1"), "", 200)["position"],
        root
    );
    let method = format!("{child}/methods/GET");
    call("GET", &method, "", 404);
    let method_body = r#"{"authorizationType":"NONE"}"#;
    let definition = call("PUT", &method, method_body, 201);
    assert_eq!(call("GET", &method, "", 200), definition);
    call("PUT", &method, method_body, 409);
    let deployments = format!("{base}/deployments");
    call("POST", &deployments, "{}", 400);
    let integration = r#"{"type":"AWS_PROXY","httpMethod":"POST","uri":"arn:aws:apigateway:us-east-1:lambda:path/2015-03-31/functions/arn:aws:lambda:us-east-1:000000000000:function:example/invocations"}"#;
    call("PUT", &format!("{method}/integration"), integration, 201);
    let deployment = call("POST", &deployments, "{}", 201);
    let deploy = deployment["id"].as_str().unwrap();
    assert_eq!(
        call("GET", &format!("{deployments}/{deploy}"), "", 200),
        deployment
    );
    let stages = format!("{base}/stages");
    let stage = call(
        "POST",
        &stages,
        &json!({"stageName":"dev","deploymentId":deploy,"variables":{"k":"v"}}).to_string(),
        201,
    );
    let dev = format!("{stages}/dev");
    assert_eq!(call("GET", &dev, "", 200), stage);
    call("DELETE", &dev, "", 202);
    call("DELETE", &child, "", 202);
    call("DELETE", &base, "", 202);
    call("GET", &base, "", 404);
}
