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
use serde_json::json;

fn table(name: &str, kind: &str) -> Table {
    Table {
        name: name.into(),
        region: REGION.into(),
        key_schema: vec![KeyElement {
            attribute_name: "id".into(),
            key_type: "HASH".into(),
        }],
        definitions: BTreeMap::from([("id".into(), kind.into())]),
        billing_mode: "PAY_PER_REQUEST".into(),
        ..Default::default()
    }
}

#[test]
fn snapshots_paging_and_integrity() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let host = Clock::default();
    let old = create(&tx, &host, table("orders", "S")).unwrap();
    let raw: String = tx
        .query_row("SELECT schema FROM aws_dynamodb_tables", [], |r| r.get(0))
        .unwrap();
    assert_eq!(
        raw,
        r#"{"definitions":{"id":"S"},"keySchema":[{"AttributeName":"id","KeyType":"HASH"}]}"#
    );
    assert_eq!(get(&tx, REGION, "orders").unwrap(), old);
    create(&tx, &host, table("sales", "S")).unwrap();
    let (names, last) = list(&tx, REGION, "", 1).unwrap();
    assert_eq!(names, ["orders"]);
    assert_eq!(
        list(&tx, REGION, &last, 1).unwrap(),
        (vec!["sales".into()], String::new())
    );
    delete(&tx, &old).unwrap();
    let fresh = create(&tx, &host, table("orders", "B")).unwrap();
    assert_ne!(old.table_id, fresh.table_id);
    assert_eq!(stats(&tx, &old).unwrap_err().0, "ResourceNotFoundException");
    assert_eq!(
        delete(&tx, &old).unwrap_err().0,
        "ResourceNotFoundException"
    );
    assert!(put(&tx, &old, b"S\0k", b"", r#"{"id":{"S":"k"}}"#, "").is_err());
    let mut changed = fresh.clone();
    changed.definitions.insert("id".into(), "N".into());
    assert!(delete_item(&tx, &changed, b"", b"", "").is_err());
    check(&tx).unwrap();
    tx.execute(
        "INSERT INTO aws_dynamodb_items VALUES('us-east-1','orphan','pk','','{}')",
        [],
    )
    .unwrap();
    assert!(check(&tx).is_err());
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_dynamodb_items", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        1
    );
}

#[test]
fn text_affinity_and_binary_identity_with_conditions() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let host = Clock::default();
    let mut t = table("binary", "B");
    t.key_schema.push(KeyElement {
        attribute_name: "sort".into(),
        key_type: "RANGE".into(),
    });
    t.definitions.insert("sort".into(), "S".into());
    let t = create(&tx, &host, t).unwrap();
    let item = json!({"id":{"B":"/wA="},"sort":{"S":"x"}});
    let (pk, sk) = t.key_for(&item).unwrap();
    assert_eq!(pk, b"B\0\xff\0");
    assert_eq!(sk, b"S\0x");
    let raw = encode(&item);
    put(&tx, &t, &pk, &sk, &raw, "not_exists").unwrap();
    let key: String = tx
        .query_row(
            "SELECT typeof(pk)||':'||hex(pk)||':'||hex(sk) FROM aws_dynamodb_items",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(key, "text:4200FF00:530078");
    assert_eq!(stats(&tx, &t).unwrap(), (1, 9));
    assert_eq!(
        put(&tx, &t, &pk, &sk, &raw, "not_exists").unwrap_err().0,
        "ConditionalCheckFailedException"
    );
    assert_eq!(get_item(&tx, &t, &pk, &sk).unwrap(), Some(item));
    assert!(put(&tx, &t, &pk, b"S\0y", &raw, "").is_err());
    delete_item(&tx, &t, &pk, &sk, "exists").unwrap();
    delete_item(&tx, &t, &pk, &sk, "").unwrap();
    assert!(get_item(&tx, &t, &pk, &sk).unwrap().is_none());
    assert!(
        t.key_for(&json!({"id":{"B":"/wA="},"sort":{"S":"é".repeat(513)}}))
            .is_err()
    );
}

#[test]
fn ignored_parent_delete_rolls_back_item_removal() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let t = create(&tx, &Clock::default(), table("items", "S")).unwrap();
    put(&tx, &t, b"S\0k", b"", r#"{"id":{"S":"k"}}"#, "").unwrap();
    tx.execute_batch(
        "CREATE TRIGGER skip BEFORE DELETE ON aws_dynamodb_tables BEGIN SELECT RAISE(IGNORE); END;",
    )
    .unwrap();
    tx.commit().unwrap();
    let tx = db.transaction().unwrap();
    assert!(delete(&tx, &t).is_err());
    tx.rollback().unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(stats(&tx, &t).unwrap(), (1, 3));
}
