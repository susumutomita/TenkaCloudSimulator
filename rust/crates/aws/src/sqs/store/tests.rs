use super::*;
use std::{
    sync::atomic::{AtomicI64, AtomicU8, Ordering::Relaxed},
    time::Duration,
};
use tenka_sim_core::Task;

#[derive(Default)]
struct Clock {
    now: AtomicI64,
    sequence: AtomicU8,
}
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        self.now.load(Relaxed)
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(self.sequence.fetch_add(1, Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!()
    }
    fn spawn(&self, _: Task) {
        panic!()
    }
}

const REGION: &str = "us-east-1";
fn queue(name: &str) -> Queue {
    Queue {
        name: name.into(),
        retention_seconds: 60,
        visibility_timeout: 30,
        ..Default::default()
    }
}

#[test]
fn fanout_delay_receipts_and_redrive() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let host = Clock::default();
    create(&tx, &host, REGION, queue("dead")).unwrap();
    let mut q = queue("source");
    q.delay_seconds = 3;
    q.redrive = Redrive {
        dead_letter_queue: "dead".into(),
        max_receive_count: 1,
    };
    let old = create(&tx, &host, REGION, q.clone()).unwrap();
    assert_eq!(old, create(&tx, &host, REGION, q).unwrap());
    assert_eq!(list(&tx, REGION, "so").unwrap(), [old]);
    let sent = send(&tx, &host, REGION, "source", "hello", None, -1).unwrap();
    assert_eq!(sent.md5_of_body, "5d41402abc4b2a76b9719d911017c592");
    assert_eq!(
        tx.query_row("SELECT attributes FROM aws_sqs_messages", [], |r| r
            .get::<_, String>(0))
            .unwrap(),
        "null"
    );
    assert_eq!(counts(&tx, &host, REGION, "source").unwrap(), (0, 0));
    host.now.store(3000, Relaxed);
    let claimed = receive(&tx, &host, REGION, "source", 1, 30)
        .unwrap()
        .pop()
        .unwrap();
    assert_eq!(claimed.id, sent.id);
    assert_eq!(counts(&tx, &host, REGION, "source").unwrap(), (0, 1));
    change_visibility(&tx, &host, REGION, "source", &claimed.receipt_handle, 0).unwrap();
    assert!(
        receive(&tx, &host, REGION, "source", 1, 0)
            .unwrap()
            .is_empty()
    );
    let moved = receive(&tx, &host, REGION, "dead", 1, 10)
        .unwrap()
        .pop()
        .unwrap();
    assert_eq!(moved.id, sent.id);
    assert_eq!(moved.sent, sent.sent);
    assert_eq!(moved.receive_count, 2);
    assert_ne!(moved.receipt_handle, claimed.receipt_handle);
    delete_message(&tx, &host, REGION, "dead", &moved.receipt_handle).unwrap();
    delete(&tx, REGION, "source").unwrap();
    check(&tx).unwrap();
}

#[test]
fn stored_attributes_expiry_and_duplicate_batch_receipts() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let host = Clock::default();
    create(&tx, &host, REGION, queue("q")).unwrap();
    let attrs = Attributes::from([(
        "b".into(),
        Attribute {
            data_type: "Binary.demo".into(),
            binary_value: Some("AQI=".into()),
            string_value: None,
        },
    )]);
    let sent = send(&tx, &host, REGION, "q", "one", Some(&attrs), 0).unwrap();
    let first = receive(&tx, &host, REGION, "q", 1, 60)
        .unwrap()
        .pop()
        .unwrap();
    assert_eq!(sent.md5_of_attributes, first.md5_of_attributes);
    assert_eq!(first.attributes, Some(attrs));
    host.now.store(60000, Relaxed);
    send(&tx, &host, REGION, "q", "two", None, 0).unwrap();
    let second = receive(&tx, &host, REGION, "q", 1, 10)
        .unwrap()
        .pop()
        .unwrap();
    let entries = [
        first.receipt_handle,
        second.receipt_handle.clone(),
        second.receipt_handle,
    ]
    .into_iter()
    .enumerate()
    .map(|(i, receipt_handle)| Entry {
        id: i.to_string(),
        receipt_handle,
    })
    .collect::<Vec<_>>();
    let batch = delete_batch(&tx, &host, REGION, "q", &entries).unwrap();
    assert_eq!(batch.successful[0].id, "1");
    assert_eq!(batch.failed[0].id, "0");
    assert_eq!(batch.failed[1].id, "2");
    assert_eq!(counts(&tx, &host, REGION, "q").unwrap(), (0, 0));
}

#[test]
fn ignored_batch_write_rolls_back_first_deletion() {
    let mut db = crate::schema::test_db().unwrap();
    let host = Clock::default();
    let tx = db.transaction().unwrap();
    create(&tx, &host, REGION, queue("q")).unwrap();
    for body in ["first", "second"] {
        send(&tx, &host, REGION, "q", body, None, 0).unwrap();
    }
    let entries = receive(&tx, &host, REGION, "q", 2, 30)
        .unwrap()
        .into_iter()
        .map(|m| Entry {
            id: m.body,
            receipt_handle: m.receipt_handle,
        })
        .collect::<Vec<_>>();
    tx.execute_batch("CREATE TRIGGER skipped BEFORE DELETE ON aws_sqs_messages WHEN OLD.body='second' BEGIN SELECT RAISE(IGNORE); END;").unwrap();
    tx.commit().unwrap();
    let tx = db.transaction().unwrap();
    assert!(delete_batch(&tx, &host, REGION, "q", &entries).is_err());
    tx.rollback().unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(counts(&tx, &host, REGION, "q").unwrap(), (0, 2));
}
