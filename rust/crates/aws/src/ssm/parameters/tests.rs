use super::*;
use serde_json::Value;
use std::{
    sync::atomic::{AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_core::Task;
use tenka_sim_rules::handoff::{Scope, Target};

struct Fixture;
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1_750_000_000_012
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        static SEQUENCE: AtomicU8 = AtomicU8::new(0);
        bytes.fill(SEQUENCE.fetch_add(1, Ordering::Relaxed));
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected spawn")
    }
    fn log(&self, _: &str) {}
}
const KEY: &[u8; 32] = &[7; 32];
const ADMIN: Principal<'static> = Principal::Local("");
fn call(db: &mut Connection, p: Principal<'_>, op: &str, data: &str, status: u16) -> Value {
    let req = Request::post("/")
        .header("x-amz-target", format!("AmazonSSM.{op}"))
        .body(data.as_bytes().to_vec())
        .unwrap();
    let response = handle(db, &Fixture, Some(KEY), p, &req);
    let body = serde_json::from_slice(response.body()).unwrap();
    assert_eq!(response.status(), status, "{body}");
    assert_eq!(
        response.headers()["Content-Type"],
        "application/x-amz-json-1.1"
    );
    assert!(response.body().ends_with(b"\n"));
    if response.headers().contains_key("X-Amzn-RequestId") {
        assert_eq!(op, "PutParameter");
        let id = response.headers()["X-Amzn-RequestId"].to_str().unwrap();
        assert_eq!(id.len(), 36);
        assert!(
            db.prepare(
                "SELECT 1 FROM aws_cloudtrail_events WHERE json_extract(record,'$.requestID')=?"
            )
            .unwrap()
            .exists([id])
            .unwrap()
        );
    }
    body
}
fn put(db: &mut Connection, name: &str) {
    let input = json!({"Name":name,"Value":"demo","Type":"String","Description":"first"});
    assert_eq!(
        call(db, ADMIN, "PutParameter", &input.to_string(), 200),
        json!({"Version":1,"Tier":"Standard"})
    );
}

#[test]
fn crud_and_cursor() {
    let mut db = crate::schema::test_db().unwrap();
    for n in ["/a", "/a/child", "/b", "plain"] {
        put(&mut db, n)
    }
    let out = call(
        &mut db,
        ADMIN,
        "PutParameter",
        r#"{"Name":" /a ","Value":"\ud800","Overwrite":true}"#,
        200,
    );
    assert_eq!(out["Version"], 2);
    let page = call(
        &mut db,
        ADMIN,
        "GetParametersByPath",
        r#"{"Path":"/","MaxResults":1}"#,
        200,
    );
    assert_eq!(
        page["Parameters"][0],
        json!({"Name":"/a","Value":"�","Version":2,"Type":"String","LastModifiedDate":1750000000.012,"ARN":"arn:aws:ssm:us-east-1:000000000000:parameter/a","DataType":"text"})
    );
    let mut next = json!({"Path":"/","NextToken":page["NextToken"]});
    let page = call(
        &mut db,
        ADMIN,
        "GetParametersByPath",
        &next.to_string(),
        200,
    );
    assert_eq!(page["Parameters"][0]["Name"], "/b");
    assert!(page.get("NextToken").is_none());
    next["Recursive"] = json!(true);
    call(
        &mut db,
        ADMIN,
        "GetParametersByPath",
        &next.to_string(),
        400,
    );
    let desc = call(&mut db, ADMIN, "DescribeParameters", "{}", 200);
    assert_eq!(desc["Parameters"][0]["Description"], "first");
    assert!(desc["Parameters"][0].get("Value").is_none());
    let result = call(
        &mut db,
        ADMIN,
        "GetParameters",
        r#"{"Names":["/b","missing","/b"]}"#,
        200,
    );
    assert_eq!(result["Parameters"].as_array().unwrap().len(), 2);
    assert_eq!(result["InvalidParameters"], json!(["missing"]));
    call(
        &mut db,
        ADMIN,
        "DeleteParameter",
        r#"{"Name":"plain"}"#,
        200,
    );
    assert_eq!(
        call(&mut db, ADMIN, "GetParameter", r#"{"Name":"plain"}"#, 400)["__type"],
        "ParameterNotFound"
    );
}

#[test]
fn scope_and_identity_are_checked_before_writes() {
    let mut db = crate::schema::test_db().unwrap();
    let policy=Policy::parse(br#"{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"ssm:*","Resource":"*","Condition":{"StringEquals":{"aws:userid":"session"}}}}"#).unwrap();
    let scope = Scope {
        region: "us-east-1".into(),
        target: Target::ParameterName("/x".into()),
    };
    let role = |user_id| Principal::Role {
        policy: &policy,
        user_id,
        scope: Some(&scope),
    };
    let write = r#"{"Name":"/x","Value":"private","Type":"String","Description":"hidden"}"#;
    call(&mut db, role("wrong"), "PutParameter", write, 403);
    call(&mut db, role("session"), "PutParameter", write, 200);
    call(
        &mut db,
        role("session"),
        "GetParameter",
        r#"{"Name":"/x"}"#,
        200,
    );
    call(
        &mut db,
        role("session"),
        "GetParameter",
        r#"{"Name":"x"}"#,
        403,
    );
    call(
        &mut db,
        role("session"),
        "DeleteParameter",
        r#"{"Name":"/x"}"#,
        403,
    );
    let events: String = db
        .query_row(
            "SELECT group_concat(record) FROM aws_cloudtrail_events",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert!(events.contains("AccessDeniedException"));
    assert!(!events.contains("private") && !events.contains("hidden"));
}

#[test]
fn duplicate_keys_and_batch_rollback() {
    let mut db = crate::schema::test_db().unwrap();
    for n in ["a", "b"] {
        put(&mut db, n)
    }
    let batch = r#"{"Names":["a","b","b","c","c"]}"#;
    call(
        &mut db,
        ADMIN,
        "DeleteParameters",
        r#"{"Names":["a"],"Names":["b"]}"#,
        400,
    );
    let policy=Policy::parse(br#"{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"ssm:DeleteParameters","Resource":"arn:aws:ssm:us-east-1:000000000000:parameter/a"}}"#).unwrap();
    tenka_sim_core::policy::Identities::new(&mut db)
        .set("limited", &policy)
        .unwrap();
    call(
        &mut db,
        Principal::Local("limited"),
        "DeleteParameters",
        batch,
        403,
    );
    db.execute_batch("CREATE TRIGGER resurrect AFTER DELETE ON aws_ssm_parameters WHEN old.name='b' BEGIN INSERT INTO aws_ssm_parameters VALUES(old.region,'a','String','new','',1,0); END").unwrap();
    call(&mut db, ADMIN, "DeleteParameters", batch, 500);
    db.execute_batch("DROP TRIGGER resurrect").unwrap();
    assert_eq!(
        call(&mut db, ADMIN, "DeleteParameters", batch, 200),
        json!({"DeletedParameters":["a","b"],"InvalidParameters":["c"]})
    );
}

#[test]
fn secure_storage_checks_restart_binding_and_denies() {
    let mut db = crate::schema::test_db().unwrap();
    let write =
        r#"{"Name":"/x","Value":"local-value","Type":"SecureString","KeyId":"alias/aws/ssm"}"#;
    call(&mut db, ADMIN, "PutParameter", write, 200);
    let read = r#"{"Name":"/x","WithDecryption":true}"#;
    assert_ne!(
        call(&mut db, ADMIN, "GetParameter", r#"{"Name":"/x"}"#, 200)["Parameter"]["Value"],
        "local-value"
    );
    assert_eq!(
        call(&mut db, ADMIN, "GetParameter", read, 200)["Parameter"]["Value"],
        "local-value"
    );
    call(
        &mut db,
        ADMIN,
        "PutParameter",
        r#"{"Name":"/x","Value":"test","Type":"String","Overwrite":true}"#,
        400,
    );
    let policy=Policy::parse(br#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ssm:*","Resource":"*"},{"Effect":"Deny","Action":"kms:Decrypt","Resource":"arn:aws:kms:us-east-1:000000000000:alias/aws/ssm"}]}"#).unwrap();
    tenka_sim_core::policy::Identities::new(&mut db)
        .set("reader", &policy)
        .unwrap();
    call(
        &mut db,
        Principal::Local("reader"),
        "GetParameter",
        read,
        403,
    );
    check_key(&db, Some(KEY)).unwrap();
    assert!(check_key(&db, None).is_err());
    assert!(check_key(&db, Some(&[9; 32])).is_err());
    db.execute("UPDATE aws_ssm_parameters SET name='x'", [])
        .unwrap();
    assert!(check_key(&db, Some(KEY)).is_err());
}
