use super::*;
use crate::logs::input::InputEvent;
use std::time::Duration;
use tenka_sim_core::Task;

const REGION: &str = "us-east-1";
const NOW: i64 = 20 * rules::DAY;

struct Fixture;
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        NOW
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
        b.fill(3);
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

fn send(db: &mut Connection, op: &str, input: &Input) -> Result<Option<Value>> {
    let tx = db.transaction()?;
    let result = write(&tx, &Fixture, REGION, op, input)?;
    tx.commit()?;
    Ok(result)
}

fn input(times: &[i64]) -> Input {
    Input {
        log_group_name: "/demo".into(),
        log_stream_name: "テスト".into(),
        log_events: times
            .iter()
            .enumerate()
            .map(|(i, t)| InputEvent {
                timestamp: *t,
                message: format!("item{i}"),
            })
            .collect(),
        ..Default::default()
    }
}

fn setup(db: &mut Connection, input: &Input) {
    for op in ["CreateLogGroup", "CreateLogStream"] {
        assert_eq!(send(db, op, input).unwrap(), None);
        assert_eq!(
            send(db, op, input).unwrap_err().0,
            "ResourceAlreadyExistsException"
        );
    }
}

fn saved(db: &Connection) -> Vec<String> {
    db.prepare("SELECT message FROM aws_logs_events ORDER BY id")
        .unwrap()
        .query_map([], |r| r.get(0))
        .unwrap()
        .collect::<rusqlite::Result<_>>()
        .unwrap()
}

#[test]
fn retention_and_partial_batch_indexes() {
    let mut db = crate::schema::test_db().unwrap();
    let mut req = input(&[
        NOW - 14 * rules::DAY - 1,
        NOW - 14 * rules::DAY,
        NOW - rules::DAY,
        NOW,
        NOW + 7_200_001,
    ]);
    setup(&mut db, &req);
    req.retention_in_days = Some(1);
    send(&mut db, "PutRetentionPolicy", &req).unwrap();
    assert_eq!(
        send(&mut db, "PutLogEvents", &req).unwrap(),
        Some(json!({"rejectedLogEventsInfo":{
            "tooOldLogEventEndIndex":1,"expiredLogEventEndIndex":2,"tooNewLogEventStartIndex":4
        }}))
    );
    assert_eq!(saved(&db), ["item2", "item3"]);
    expire(&db, NOW).unwrap();
    assert_eq!(saved(&db), ["item2", "item3"]);
    expire(&db, NOW + 1).unwrap();
    assert_eq!(saved(&db), ["item3"]);
    req.retention_in_days = None;
    send(&mut db, "DeleteRetentionPolicy", &req).unwrap();
    expire(&db, NOW + 10 * rules::DAY).unwrap();
    assert_eq!(saved(&db), ["item3"]);
    send(&mut db, "DeleteLogGroup", &req).unwrap();
    assert!(saved(&db).is_empty());
    assert_eq!(
        send(&mut db, "DeleteLogStream", &req).unwrap_err().0,
        "ResourceNotFoundException"
    );
}

#[test]
fn ignored_insert_rolls_back_even_after_first_event() {
    let mut db = crate::schema::test_db().unwrap();
    let req = input(&[NOW, NOW]);
    setup(&mut db, &req);
    db.execute_batch(
        "CREATE TRIGGER ignore_item BEFORE INSERT ON aws_logs_events
        WHEN NEW.message='item1' BEGIN SELECT RAISE(IGNORE); END",
    )
    .unwrap();
    assert_eq!(
        send(&mut db, "PutLogEvents", &req).unwrap_err().0,
        "ServiceUnavailableException"
    );
    assert!(saved(&db).is_empty());
}

#[test]
fn stream_cleanup_requires_removal_of_the_events() {
    let mut db = crate::schema::test_db().unwrap();
    let req = input(&[NOW]);
    setup(&mut db, &req);
    assert_eq!(
        send(&mut db, "PutLogEvents", &req).unwrap(),
        Some(json!({}))
    );
    db.execute_batch("PRAGMA foreign_keys=OFF").unwrap();
    assert_eq!(
        send(&mut db, "DeleteLogStream", &req).unwrap_err().0,
        "ServiceUnavailableException"
    );
    assert_eq!(saved(&db), ["item0"]);
    db.execute_batch("PRAGMA foreign_keys=ON").unwrap();
    send(&mut db, "DeleteLogStream", &req).unwrap();
    assert!(saved(&db).is_empty());
    send(&mut db, "CreateLogStream", &req).unwrap();
}

#[test]
fn invalid_batches_and_retention_precede_missing_parent() {
    let mut db = crate::schema::test_db().unwrap();
    let mut req = input(&[]);
    req.retention_in_days = Some(2);
    for op in ["PutRetentionPolicy", "PutLogEvents"] {
        assert_eq!(
            send(&mut db, op, &req).unwrap_err().0,
            "InvalidParameterException"
        );
    }
    assert_eq!(
        send(&mut db, "CreateLogStream", &req).unwrap_err().0,
        "ResourceNotFoundException"
    );
    req.log_group_name = "aws/reserved".into();
    assert_eq!(
        send(&mut db, "CreateLogGroup", &req).unwrap_err().0,
        "InvalidParameterException"
    );
}
