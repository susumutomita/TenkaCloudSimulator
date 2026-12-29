use super::*;
use std::{
    sync::atomic::{AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_core::Task;

const ID: &str = "i-1234567890abcdef1";
const ROLE: &str = "AROA0000000000000001";
const STAMP: &str = "2024-02-29T01:02:03Z";
struct Fixture(AtomicU8);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(self.0.fetch_add(1, Ordering::Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected spawn")
    }
}
impl ManagedNodes for Fixture {
    fn current(&self, _: &Transaction<'_>, region: &str, instance: &str) -> Result<Node> {
        Ok(Node {
            region: region.into(),
            instance: instance.into(),
            deployment: "stack".into(),
            plan: "plan".into(),
            fence: "a".repeat(64),
            lease: "held".into(),
            record: "record".into(),
        })
    }
}
fn opened() -> Connection {
    let db = Connection::open_in_memory().unwrap();
    db.execute_batch("CREATE TABLE aws_ec2_guest_leases(account,region,instance,record,lease);
        CREATE TABLE aws_ec2_instance_runtime(region,stack_id,instance,state,plan);
        INSERT INTO aws_ec2_guest_leases VALUES('000000000000','us-east-1','i-1234567890abcdef1','record','held');
        INSERT INTO aws_ec2_instance_runtime VALUES('us-east-1','stack','i-1234567890abcdef1','ready','plan');").unwrap();
    db
}
fn put(entries: Value) -> Value {
    json!({"InstanceId":ID,"Items":[{"TypeName":"Custom:Rack","SchemaVersion":"1.0","CaptureTime":STAMP,"Content":entries}]})
}
fn list(token: &str) -> Value {
    let mut body = json!({"InstanceId":ID,"TypeName":"Custom:Rack","MaxResults":1});
    if !token.is_empty() {
        body["NextToken"] = json!(token);
    }
    body
}
fn run(db: &mut Connection, host: &Fixture, role: &str, input: Value) -> Result<Value> {
    let (id, op) = wire::decode(input.get("Items").is_some(), encode(&input).as_bytes())?;
    let tx = db.transaction().unwrap();
    let node = host.current(&tx, "us-east-1", &id)?;
    let result = state::apply(&tx, host, host, &node, role, &op)?;
    tx.commit().unwrap();
    Ok(result)
}

#[test]
fn standalone_rejects_local_principal_before_body() {
    let host = Fixture(AtomicU8::new(0));
    let mut db = Connection::open_in_memory().unwrap();
    for target in ["AmazonSSM.PutInventory", "AmazonSSM.ListInventoryEntries"] {
        let request = Request::post("/")
            .header("x-amz-target", target)
            .body(vec![b'?'; rules::LIMIT + 1])
            .unwrap();
        let response = handle(
            &mut db,
            &host,
            Principal::Local("simulator-admin"),
            &request,
        );
        assert_eq!(response.status(), 403);
        assert_eq!(response.body(),b"{\"__type\":\"AccessDeniedException\",\"message\":\"A verified temporary role session is required.\"}\n");
    }
}

#[test]
fn bounded_input_and_invalid_attribute_spelling() {
    let decode = |v: Value| wire::decode(true, encode(&put(v)).as_bytes());
    assert!(decode(json!([])).is_ok());
    assert!(decode(json!([{"Name":"界".repeat(4096)}])).is_ok());
    assert!(decode(json!(vec![json!({"Name":"A"}); 128])).is_ok());
    for rows in [
        json!([{"Name":"界".repeat(4097)}]),
        json!([{}]),
        json!([{"Name":"a"},{"name":"b"}]),
        json!([{"Name":1}]),
        json!(vec![json!({"Name":"A"}); 129]),
    ] {
        assert_eq!(
            decode(rows).unwrap_err().code,
            "InvalidItemContentException"
        );
    }
    assert_eq!(
        wire::decode(
            false,
            br#"{"TypeName":"Custom:Rack","TypeName":"Custom:Other"}"#
        )
        .unwrap_err()
        .code,
        "ValidationException"
    );
    for stamp in [
        "1999-12-31T12:00:00Z",
        "2023-02-29T12:00:00Z",
        "2024-02-29T01:02:03.0Z",
        "2100-01-01T00:00:00Z",
    ] {
        assert!(!wire::valid_second(stamp));
    }
}

#[test]
fn page_identity_replay_replacement_and_retirement() {
    let host = Fixture(AtomicU8::new(1));
    let mut db = opened();
    let call = |db: &mut Connection, body| run(db, &host, ROLE, body);
    assert_eq!(call(&mut db, list("")).unwrap()["Entries"], json!([]));
    assert!(!db.table_exists(None, "aws_ssm_inventory").unwrap());
    let original = put(json!([{"Rack":"North"},{"Rack":"South"}]));
    assert_eq!(call(&mut db, original.clone()).unwrap(), json!({}));
    let first = call(&mut db, list("")).unwrap();
    assert_eq!(first["Entries"], json!([{"Rack":"North"}]));
    let token = first["NextToken"].as_str().unwrap();
    call(&mut db, original).unwrap();
    assert_eq!(host.0.load(Ordering::Relaxed), 2);
    assert_eq!(
        call(&mut db, list(token)).unwrap()["Entries"],
        json!([{"Rack":"South"}])
    );
    assert_eq!(
        run(&mut db, &host, "other", list(token)).unwrap_err().code,
        "InvalidNextToken"
    );
    assert_eq!(
        call(&mut db, put(json!([{"Other":"x"}]))).unwrap_err().code,
        "ItemContentMismatchException"
    );
    call(&mut db, put(json!([{"Rack":"A"},{"Rack":"B"}]))).unwrap();
    assert_eq!(
        call(&mut db, list(token)).unwrap_err().code,
        "InvalidNextToken"
    );
    call(&mut db, put(json!([]))).unwrap();
    call(&mut db, put(json!([{"Other":"x"}]))).unwrap();
    db.execute_batch("UPDATE aws_ec2_guest_leases SET lease='new'")
        .unwrap();
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_ssm_inventory", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
    assert_eq!(
        call(&mut db, list("")).unwrap_err().code,
        "InvalidInstanceId"
    );
}

#[test]
fn silent_writes_and_lost_readiness_rollback() {
    let host = Fixture(AtomicU8::new(1));
    let mut db = opened();
    let original = put(json!([{"Rack":"North"}]));
    run(&mut db, &host, ROLE, original).unwrap();
    for (sql, code) in [
        (
            "BEFORE UPDATE ON aws_ssm_inventory BEGIN SELECT RAISE(IGNORE); END",
            "InternalServerError",
        ),
        (
            "AFTER UPDATE ON aws_ssm_inventory BEGIN UPDATE aws_ec2_instance_runtime SET state='stopped'; END",
            "InvalidInstanceId",
        ),
    ] {
        db.execute_batch(&format!("CREATE TRIGGER changed {sql}"))
            .unwrap();
        assert_eq!(
            run(&mut db, &host, ROLE, put(json!([{"Rack":"South"}])))
                .unwrap_err()
                .code,
            code
        );
        assert_eq!(
            run(&mut db, &host, ROLE, list("")).unwrap()["Entries"],
            json!([{"Rack":"North"}])
        );
        db.execute_batch("DROP TRIGGER changed").unwrap();
    }
}
