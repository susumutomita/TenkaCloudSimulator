use super::secrets_manager::http::{initialize, serve};
use http::Request;
use rusqlite::Connection;
use serde_json::{Value, json};
use std::{cell::Cell, time::Duration};
use tenka_sim_core::{
    Host, Task,
    policy::{ADMINISTRATOR, Identities, Policy},
};
#[derive(Default)]
struct Local {
    now: Cell<i64>,
    sequence: Cell<u8>,
}
impl Host for Local {
    fn unix_millis(&self) -> i64 {
        self.now.get()
    }
    fn random(&self, data: &mut [u8]) -> Result<(), String> {
        let next = self.sequence.get() + 1;
        self.sequence.set(next);
        data.fill(next);
        Ok(())
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn sleep(&self, _: Duration) -> Task {
        panic!()
    }
    fn spawn(&self, _: Task) {
        panic!()
    }
    fn log(&self, _: &str) {
        panic!("unexpected logging")
    }
}
fn setup(db: &mut Connection, host: &Local) {
    let tx = db.transaction().unwrap();
    tx.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    initialize(&tx, host).unwrap();
    tx.commit().unwrap()
}
fn request(op: &str, body: Value) -> Request<Vec<u8>> {
    Request::post("/")
        .header("content-type", "application/x-amz-json-1.1")
        .header("x-amz-target", format!("secretsmanager.{op}"))
        .body(serde_json::to_vec(&body).unwrap())
        .unwrap()
}
fn call(db: &mut Connection, h: &Local, op: &str, body: Value, code: u16) -> Value {
    let reply = serve(db, &request(op, body), ADMINISTRATOR, h);
    assert_eq!(reply.status(), code, "{op}");
    assert_eq!(reply.headers()["cache-control"], "no-store");
    assert_eq!(reply.headers()["x-simulator-encryption"], "none");
    let value: Value = serde_json::from_slice(reply.body()).unwrap();
    if op != "GetSecretValue" || code != 200 {
        assert!(!value.to_string().contains("SYNTHETIC_"));
    }
    if code != 200 {
        assert_eq!(
            reply.headers()["x-amzn-errortype"],
            value["__type"].as_str().unwrap()
        )
    }
    value
}
fn create(name: &str) -> Value {
    json!({"Name":name,"SecretString":"SYNTHETIC_ONE","ClientRequestToken":"a".repeat(32)})
}
#[test]
fn version_lifecycle_checks_real_policy_and_rolls_back_failed_promotions() {
    let mut db = Connection::open_in_memory().unwrap();
    let h = Local::default();
    setup(&mut db, &h);
    let cid = create("training");
    let first = call(&mut db, &h, "CreateSecret", cid.clone(), 200);
    assert_eq!(first, call(&mut db, &h, "CreateSecret", cid, 200));
    let arn = &first["ARN"];
    let policy=Policy::parse(&serde_json::to_vec(&json!({"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"secretsmanager:DescribeSecret","Resource":arn}]})).unwrap()).unwrap();
    Identities::new(&mut db)
        .set("metadata-reader", &policy)
        .unwrap();
    let by_id = json!({"SecretId":arn});
    let read = serve(
        &mut db,
        &request("DescribeSecret", by_id.clone()),
        "metadata-reader",
        &h,
    );
    assert_eq!(read.status(), 200);
    assert!(!String::from_utf8_lossy(read.body()).contains("SYNTHETIC_"));
    let denied = serve(
        &mut db,
        &request("GetSecretValue", by_id.clone()),
        "metadata-reader",
        &h,
    );
    assert_eq!(denied.status(), 403);
    assert_eq!(denied.headers()["x-simulator-iam-decision"], "implicitDeny");
    assert!(!String::from_utf8_lossy(denied.body()).contains("SYNTHETIC_"));
    let put = json!({"SecretId":"training","ClientRequestToken":"b".repeat(32),"SecretString":"SYNTHETIC_TWO","VersionStages":["AWSCURRENT"]});
    db.execute_batch("CREATE TRIGGER ignore_current BEFORE INSERT ON aws_secret_stages WHEN NEW.stage='AWSCURRENT' BEGIN SELECT RAISE(IGNORE); END;").unwrap();
    call(&mut db, &h, "PutSecretValue", put.clone(), 500);
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_secret_versions", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        1
    );
    db.execute_batch("DROP TRIGGER ignore_current").unwrap();
    let second = call(&mut db, &h, "PutSecretValue", put.clone(), 200);
    let mut conflict = put.clone();
    conflict["SecretString"] = json!("SYNTHETIC_OTHER");
    assert_eq!(
        call(&mut db, &h, "PutSecretValue", conflict, 400)["__type"],
        "ResourceExistsException"
    );
    let get = call(&mut db, &h, "GetSecretValue", by_id.clone(), 200);
    assert_eq!(get["SecretString"], "SYNTHETIC_TWO");
    let stale = json!({"SecretId":arn,"VersionId":first["VersionId"],"VersionStage":"AWSCURRENT"});
    assert_eq!(
        call(&mut db, &h, "GetSecretValue", stale, 400)["__type"],
        "InvalidRequestException"
    );
    let promotion = json!({"SecretId":arn,"VersionStage":"AWSCURRENT","MoveToVersionId":first["VersionId"],"RemoveFromVersionId":second["VersionId"]});
    call(
        &mut db,
        &h,
        "UpdateSecretVersionStage",
        promotion.clone(),
        200,
    );
    call(&mut db, &h, "UpdateSecretVersionStage", promotion, 400);
    assert_eq!(
        call(&mut db, &h, "PutSecretValue", put, 200)["VersionStages"],
        json!(["AWSPREVIOUS"])
    );
    assert_eq!(
        call(&mut db, &h, "GetSecretValue", by_id.clone(), 200)["SecretString"],
        "SYNTHETIC_ONE"
    );
    call(
        &mut db,
        &h,
        "UpdateSecret",
        json!({"SecretId":arn,"Description":"updated"}),
        200,
    );
    let meta = call(&mut db, &h, "DescribeSecret", by_id.clone(), 200);
    assert_eq!(meta["Description"], "updated");
    assert_eq!(
        meta["VersionIdsToStages"][&"a".repeat(32)],
        json!(["AWSCURRENT"])
    );
    call(
        &mut db,
        &h,
        "DeleteSecret",
        json!({"SecretId":arn,"ForceDeleteWithoutRecovery":true}),
        200,
    );
    assert_eq!(
        call(&mut db, &h, "GetSecretValue", by_id, 400)["__type"],
        "ResourceNotFoundException"
    );
}
#[test]
fn cursor_scope_expiry_and_restart() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let h = Local::default();
    let mut db = Connection::open(file.path()).unwrap();
    setup(&mut db, &h);
    for name in ["second", "first"] {
        call(&mut db, &h, "CreateSecret", create(name), 200);
    }
    for v in ["b", "c"] {
        call(
            &mut db,
            &h,
            "PutSecretValue",
            json!({"SecretId":"first","ClientRequestToken":v.repeat(32),"SecretString":"SYNTHETIC_NEXT"}),
            200,
        );
    }
    let first = call(
        &mut db,
        &h,
        "ListSecrets",
        json!({"MaxResults":1,"SortBy":"name"}),
        200,
    );
    assert_eq!(first["SecretList"][0]["Name"], "first");
    assert!(
        first["SecretList"][0]
            .get("SecretVersionsToStages")
            .is_some()
    );
    let versions = call(
        &mut db,
        &h,
        "ListSecretVersionIds",
        json!({"SecretId":"first","MaxResults":1,"IncludeDeprecated":true}),
        200,
    );
    assert_eq!(versions["Versions"][0]["VersionId"], "a".repeat(32));
    assert!(versions["Versions"][0].get("VersionStages").is_none());
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    initialize(&db, &h).unwrap();
    let q = json!({"NextToken":first["NextToken"],"SortBy":"name"});
    assert_eq!(
        call(&mut db, &h, "ListSecrets", q.clone(), 200)["SecretList"][0]["Name"],
        "second"
    );
    call(
        &mut db,
        &h,
        "ListSecrets",
        json!({"NextToken":first["NextToken"],"SortOrder":"desc"}),
        400,
    );
    let mut page =
        json!({"SecretId":"first","NextToken":versions["NextToken"],"IncludeDeprecated":true});
    assert_eq!(
        call(&mut db, &h, "ListSecretVersionIds", page.clone(), 200)["Versions"]
            .as_array()
            .unwrap()
            .len(),
        2
    );
    page["SecretId"] = json!("second");
    assert_eq!(
        call(&mut db, &h, "ListSecretVersionIds", page.clone(), 400)["__type"],
        "InvalidNextTokenException"
    );
    page["SecretId"] = json!("first");
    h.now.set(86_400_000);
    call(&mut db, &h, "ListSecretVersionIds", page, 400);
    call(&mut db, &h, "ListSecrets", q, 400);
}

#[test]
fn invalid_input_failed_create_and_version_limit_leave_existing_state_unchanged() {
    let mut db = Connection::open_in_memory().unwrap();
    let h = Local::default();
    setup(&mut db, &h);
    let mut duplicate = request("CreateSecret", create("demo"));
    duplicate
        .body_mut()
        .splice(1..1, br#""Name":"duplicate","#.iter().copied());
    assert_eq!(serve(&mut db, &duplicate, ADMINISTRATOR, &h).status(), 400);
    db.execute_batch("CREATE TRIGGER skip_version BEFORE INSERT ON aws_secret_versions BEGIN SELECT RAISE(IGNORE); END;").unwrap();
    call(&mut db, &h, "CreateSecret", create("demo"), 500);
    for table in [
        "aws_secret_arns",
        "aws_secrets",
        "aws_secret_versions",
        "aws_secret_stages",
    ] {
        let n: i64 = db
            .query_row(&format!("SELECT count(*) FROM {table}"), [], |r| r.get(0))
            .unwrap();
        assert_eq!(n, 0);
    }
    db.execute_batch("DROP TRIGGER skip_version").unwrap();
    call(&mut db, &h, "CreateSecret", create("demo"), 200);
    let put = |n: usize| json!({"SecretId":"demo","ClientRequestToken":format!("{n:032}"),"SecretString":"SYNTHETIC_NEW"});
    for n in 1..100 {
        call(&mut db, &h, "PutSecretValue", put(n), 200);
    }
    call(&mut db, &h, "PutSecretValue", put(99), 200);
    assert_eq!(
        call(&mut db, &h, "PutSecretValue", put(100), 400)["__type"],
        "LimitExceededException"
    );
    let current = call(
        &mut db,
        &h,
        "GetSecretValue",
        json!({"SecretId":"demo"}),
        200,
    );
    assert_eq!(current["VersionId"], put(99)["ClientRequestToken"]);
}

#[test]
fn narrow_profile_persists_the_first_page_binding() -> rusqlite::Result<()> {
    let file = tempfile::NamedTempFile::new().unwrap();
    let h = Local::default();
    let mut db = Connection::open(file.path())?;
    // The narrow profile installs the schema without the full AWS initializer.
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))?;
    for name in ["first", "second"] {
        call(&mut db, &h, "CreateSecret", create(name), 200);
    }
    let query = json!({"MaxResults":1,"SortBy":"name"});
    let first = call(&mut db, &h, "ListSecrets", query.clone(), 200);
    assert_eq!(first["SecretList"][0]["Name"], "first");
    assert!(first["NextToken"].is_string());
    drop(db);
    let mut db = Connection::open(file.path())?;
    let mut resume = query;
    resume["NextToken"] = first["NextToken"].clone();
    let second = call(&mut db, &h, "ListSecrets", resume, 200);
    assert_eq!(second["SecretList"][0]["Name"], "second");
    assert!(second.get("NextToken").is_none());
    Ok(())
}
