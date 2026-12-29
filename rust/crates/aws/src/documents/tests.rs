use super::*;
use std::time::Duration;
use tenka_sim_core::Task;
struct Fixture(i64);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        self.0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, _: &mut [u8]) -> Result<(), String> {
        panic!("unexpected random")
    }
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected spawn")
    }
    fn log(&self, _: &str) {}
}
fn send(
    db: &mut Connection,
    host: &dyn Host,
    principal: Principal<'_>,
    op: &str,
    data: &str,
) -> Response<Vec<u8>> {
    let req = Request::post("/")
        .header("X-Amz-Target", format!("AmazonSSM.{op}"))
        .body(data.as_bytes().to_vec())
        .unwrap();
    handle(db, host, principal, &req)
}

const ADMIN: Principal<'static> = Principal::Local("");
fn content(text: &str) -> String {
    json!({"schemaVersion":"2.2","mainSteps":[{"name":"example","action":"aws:runShellScript","inputs":{"runCommand":[text]}}]}).to_string()
}
fn call(db: &mut Connection, op: &str, value: Value, status: u16) -> Value {
    let response = send(db, &Fixture(1234567), ADMIN, op, &value.to_string());
    assert_eq!(
        response.status(),
        status,
        "{}",
        String::from_utf8_lossy(response.body())
    );
    assert_eq!(
        response.headers()["Content-Type"],
        "application/x-amz-json-1.1"
    );
    if op == "DeleteDocument" && status == 200 {
        assert!(response.body().is_empty());
        Value::Null
    } else {
        serde_json::from_slice(response.body()).unwrap()
    }
}
fn create(db: &mut Connection, name: &str) {
    let result = call(
        db,
        "CreateDocument",
        json!({"Name":name,"Content":content("first")}),
        200,
    );
    assert_eq!(result["DocumentDescription"]["DefaultVersion"], "1");
    assert_eq!(result["DocumentDescription"]["CreatedDate"], 1234.567);
}

#[test]
fn snapshot_pagination_and_default_version() {
    let mut db = crate::schema::test_db().unwrap();
    for name in ["bbb", "aaa"] {
        create(&mut db, name)
    }
    let first = call(&mut db, "ListDocuments", json!({"MaxResults":1}), 200);
    assert_eq!(first["DocumentIdentifiers"][0]["Name"], "aaa");
    let next = json!({"MaxResults":1,"NextToken":first["NextToken"]});
    let second = call(&mut db, "ListDocuments", next.clone(), 200);
    assert_eq!(second["DocumentIdentifiers"][0]["Name"], "bbb");
    assert!(second.get("NextToken").is_none());
    let update = json!({"Name":"aaa","DocumentVersion":"1","Content":content("second")});
    let updated = call(&mut db, "UpdateDocument", update.clone(), 200);
    assert_eq!(updated["DocumentDescription"]["LatestVersion"], "2");
    assert_eq!(
        call(&mut db, "UpdateDocument", update, 400)["__type"],
        "InvalidDocumentVersion"
    );
    assert_eq!(
        call(&mut db, "ListDocuments", next, 400)["__type"],
        "InvalidNextToken"
    );
    let current = call(&mut db, "GetDocument", json!({"Name":"aaa"}), 200);
    assert_eq!(current["Content"], content("first"));
    let latest = call(
        &mut db,
        "DescribeDocument",
        json!({"Name":"aaa","DocumentVersion":"$LATEST"}),
        200,
    );
    assert_eq!(latest["Document"]["DocumentVersion"], "2");
    let page = call(
        &mut db,
        "ListDocumentVersions",
        json!({"Name":"aaa","MaxResults":1}),
        200,
    );
    assert!(page["DocumentVersions"][0].get("Content").is_none());
    let page = call(
        &mut db,
        "ListDocumentVersions",
        json!({"Name":"aaa","MaxResults":1,"NextToken":page["NextToken"]}),
        200,
    );
    assert_eq!(page["DocumentVersions"][0]["IsDefaultVersion"], false);
    call(&mut db, "DeleteDocument", json!({"Name":"aaa"}), 200);
    assert_eq!(
        call(&mut db, "ListDocumentVersions", json!({"Name":"aaa"}), 400)["__type"],
        "InvalidDocument"
    );
}

#[test]
fn update_needs_read_and_scoped_sessions_cannot_manage_documents() {
    use tenka_sim_core::policy::Policy;
    use tenka_sim_rules::handoff::{Scope, Target};
    let mut db = crate::schema::test_db().unwrap();
    create(&mut db, "doc");
    let policy=Policy::parse(br#"{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"ssm:UpdateDocument","Resource":"*"}}"#).unwrap();
    Identities::new(&mut db).set("author", &policy).unwrap();
    let data = json!({"Name":"doc","Content":content("second"),"DocumentVersion":"$LATEST"});
    let result = send(
        &mut db,
        &Fixture(1000),
        Principal::Local("author"),
        "UpdateDocument",
        &data.to_string(),
    );
    assert_eq!(result.status(), 403);
    assert_eq!(result.headers()["X-Simulator-IAM-Decision"], "implicitDeny");
    let scope = Scope {
        region: "us-east-1".into(),
        target: Target::ParameterName("doc".into()),
    };
    let role = Principal::Role {
        policy: &policy,
        user_id: "local",
        scope: Some(&scope),
    };
    let result = send(&mut db, &Fixture(1000), role, "GetDocument", "invalid");
    assert_eq!(result.status(), 403);
    assert!(!result.headers().contains_key("X-Simulator-IAM-Decision"));
    let doc = call(&mut db, "DescribeDocument", json!({"Name":"doc"}), 200);
    assert_eq!(doc["Document"]["LatestVersion"], "1");
}

#[test]
fn strict_envelope_and_content() {
    let mut db = crate::schema::test_db().unwrap();
    for (body, message) in [
        (r#"{"Name":"abc","Name":"abc"}"#, "duplicate object field"),
        (r#"{"Name":null}"#, "null is unsupported"),
        (r#"{"name":"abc"}"#, "unsupported field: name"),
        ("{}{}", "trailing JSON"),
    ] {
        let result = send(&mut db, &Fixture(1000), ADMIN, "GetDocument", body);
        assert_eq!(result.status(), 400);
        assert_eq!(
            serde_json::from_slice::<Value>(result.body()).unwrap()["message"],
            message
        );
        assert!(!result.headers().contains_key("X-Simulator-IAM-Decision"));
    }
    let deep = format!("{}0{}", "[".repeat(17), "]".repeat(17));
    for invalid in [
        content("{{value}}"),
        content("nul\0"),
        deep,
        content("x").replace("runCommand", "RunCommand"),
        content("x").replace("\"name\":", "\"name\":\"duplicate\",\"name\":"),
    ] {
        assert_eq!(
            call(
                &mut db,
                "CreateDocument",
                json!({"Name":"doc","Content":invalid}),
                400
            )["__type"],
            "InvalidDocumentContent"
        );
    }
    let big = send(
        &mut db,
        &Fixture(1000),
        ADMIN,
        "CreateDocument",
        &" ".repeat(rules::REQUEST_LIMIT + 1),
    );
    assert_eq!(big.status(), 400);
    assert_eq!(big.headers()["Connection"], "close");
    create(&mut db, "doc");
}

#[test]
fn ignored_write_and_inconsistent_history_fail_closed() {
    let mut db = crate::schema::test_db().unwrap();
    create(&mut db, "doc");
    db.execute_batch("CREATE TRIGGER ignored BEFORE INSERT ON aws_ssm_document_versions BEGIN SELECT RAISE(IGNORE); END").unwrap();
    let update = json!({"Name":"doc","Content":content("second"),"DocumentVersion":"$LATEST"});
    call(&mut db, "UpdateDocument", update.clone(), 500);
    let out = call(&mut db, "DescribeDocument", json!({"Name":"doc"}), 200);
    assert_eq!(out["Document"]["LatestVersion"], "1");
    db.execute_batch("DROP TRIGGER ignored").unwrap();
    call(&mut db, "UpdateDocument", update, 200);
    db.execute_batch("DELETE FROM aws_ssm_document_versions WHERE version=1")
        .unwrap();
    call(&mut db, "ListDocumentVersions", json!({"Name":"doc"}), 500);
}

#[test]
fn shape_precedes_type_and_types_follow_input_order() {
    for (raw, op, message) in [
        (
            r#"{"MaxResults":1e2}"#,
            Operation::List,
            "json: cannot unmarshal number 1e2 into Go struct field ssmDocumentRequest.MaxResults of type int",
        ),
        (
            r#"{"MaxResults":-0}"#,
            Operation::List,
            "MaxResults must be 1 to 50.",
        ),
        (
            r#"{"Name":7,"Content":false}"#,
            Operation::Create,
            "json: cannot unmarshal number into Go struct field ssmDocumentRequest.Name of type string",
        ),
    ] {
        assert_eq!(
            strict::input(raw.as_bytes(), op).err().unwrap().message,
            message
        );
    }
    assert_eq!(
        strict::definition(br#"{"schemaVersion":1,"mainSteps":{}}"#)
            .err()
            .unwrap()
            .message,
        "expected array"
    );
}
