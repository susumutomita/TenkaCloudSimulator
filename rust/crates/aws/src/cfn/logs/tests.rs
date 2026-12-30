use super::*;
use serde_json::json;
use std::time::Duration;
use tenka_sim_core::{Task, policy::Identities};

struct Fixture;
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        123
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, buf: &mut [u8]) -> std::result::Result<(), String> {
        buf.fill(7);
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

fn record() -> Record {
    Record {
        id: "stack-id".into(),
        name: "Stack".into(),
        region: "us-east-1".into(),
        ..Default::default()
    }
}

#[test]
fn group_names_class_and_retention() {
    let stack = record();
    assert_eq!(
        compile(&stack, "App", &Value::Null).unwrap(),
        "Stack-App-94b60942d440"
    );
    assert!(valid(&"a".repeat(512)));
    assert!(!valid(&"a".repeat(513)));
    assert_eq!(
        retention(&json!({"RetentionInDays":"+003"})).unwrap(),
        Some(3)
    );
    assert!(retention(&json!({"RetentionInDays":2})).is_err());
    for (props, msg) in [
        (json!({"Tags":[]}), "unsupported log group property Tags"),
        (
            json!({"LogGroupName":"invalid:name"}),
            "invalid LogGroupName",
        ),
        (
            json!({"LogGroupClass":"INFREQUENT_ACCESS"}),
            "only the log group class STANDARD is supported",
        ),
        (
            json!({"RetentionInDays":"1.0"}),
            "RetentionInDays must be a whole number",
        ),
    ] {
        assert_eq!(
            compile(&stack, "App", &props).unwrap_err().1,
            format!("App: {msg}")
        );
    }
}

#[test]
fn group_retention_and_cleanup_share_the_transaction() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let stack = record();
    let props =
        json!({"LogGroupName":"/app/#logs_1","LogGroupClass":"STANDARD","RetentionInDays":"3653"});
    let mut group = Resource {
        physical_id: compile(&stack, "App", &props).unwrap(),
        properties: props,
        ..Default::default()
    };
    let absent = Identities::snapshot_in(&tx, "unknown").unwrap();
    for (deleting, op) in [(false, "CreateLogGroup"), (true, "DeleteLogGroup")] {
        assert_eq!(
            permissions(&absent, &stack, &group, deleting)
                .unwrap_err()
                .1,
            format!(
                "Identity policy does not allow logs:{op} on arn:aws:logs:us-east-1:000000000000:log-group:/app/#logs_1."
            )
        );
    }
    create(&tx, &Fixture, &stack, &group).unwrap();
    assert_eq!(
        create(&tx, &Fixture, &stack, &group).unwrap_err().0,
        "AlreadyExistsException"
    );
    let actual: (String,i64,i64) = tx.query_row(
        "SELECT generation,created,days FROM aws_logs_groups JOIN aws_logs_retention USING(region,name)", [],
        |row| Ok((row.get(0)?,row.get(1)?,row.get(2)?))).unwrap();
    assert_eq!(actual, ("H".repeat(26), 123, 3653));
    assert!(removed(&tx, &stack, &group).is_err());
    delete(&tx, &stack, &group).unwrap();
    removed(&tx, &stack, &group).unwrap();
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_logs_retention", [], |row| row
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
    group.physical_id = compile(&stack, "App", &json!({"LogGroupName":"aws/reserved"})).unwrap();
    assert_eq!(
        create(&tx, &Fixture, &stack, &group).unwrap_err().0,
        "AlreadyExistsException"
    );
    group.physical_id = "valid".into();
    tx.execute_batch("CREATE TRIGGER ignore_retention BEFORE INSERT ON aws_logs_retention BEGIN SELECT RAISE(IGNORE); END").unwrap();
    assert_eq!(
        create(&tx, &Fixture, &stack, &group).unwrap_err().0,
        "InternalFailure"
    );
    tx.rollback().unwrap();
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_logs_groups", [], |row| row
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}
