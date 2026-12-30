use super::*;
use crate::store::testing::db;
use std::cell::Cell;

fn string(text: &[u8]) -> Value {
    Value {
        kind: "string".into(),
        text: text.into(),
        ..Value::default()
    }
}

#[test]
fn binary_layout_preserves_numeric_bits_and_go_byte_order() {
    let value = Value::decode("string", b"\0\xff").unwrap();
    assert_eq!(value.encode(), b"\0\xff");
    assert!(value.stored);
    assert!(!string(b"").empty());
    let mut fields = Value::decode("hash", b"\x01z\x00\x01a\x02\xff\0").unwrap();
    assert_eq!(fields.encode(), b"\x01a\x02\xff\0\x01z\0");
    fields.kind = "set".into();
    assert_eq!(fields.encode(), b"\x01a\x01z");
    let set = Value::decode("set", &fields.encode()).unwrap();
    assert!(set.hash.values().all(Vec::is_empty));
    let list = Value {
        kind: "list".into(),
        list: vec![vec![0; 128], vec![]],
        stored: true,
        ..Value::default()
    };
    let data = list.encode();
    assert_eq!(&data[..2], b"\x80\x01");
    assert_eq!(Value::decode("list", &data).unwrap(), list);
    let scores =
        Value::decode("zset", b"\x01z\x80\0\0\0\0\0\0\0\x01a\x3f\xf0\0\0\0\0\0\0").unwrap();
    assert_eq!(
        scores.scores[b"z".as_slice()].to_bits(),
        (-0.0f64).to_bits()
    );
    assert_eq!(scores.scores[b"a".as_slice()], 1.0);
    assert_eq!(
        scores.encode(),
        b"\x01a\x3f\xf0\0\0\0\0\0\0\x01z\x80\0\0\0\0\0\0\0"
    );
}

#[test]
fn malformed_collections_are_not_missing_keys() {
    for (kind, data) in [
        ("list", b"\x80".as_slice()),
        ("list", b"\x02z"),
        ("list", &[0xff; 10]),
        ("set", b"\xff\xff\xff\xff\xff\xff\xff\xff\xff\x01"),
        ("hash", b"\x01a"),
        ("zset", b"\0short"),
        ("other", b"\0"),
    ] {
        assert!(matches!(Value::decode(kind, data), Err(Error::Stored)));
    }
    let db = db();
    let sql = db.unchecked_transaction().unwrap();
    sql.execute("INSERT INTO aws_catalog_redis(owner,db,key,kind,value,size) VALUES(1,0,x'61','list',x'80',2)",[]).unwrap();
    let watches = Watches::default();
    let mut tx = Tx::new(&sql, 1, 0, 0, &|| false, &watches);
    assert_eq!(tx.look(&tx.key(b"a")).unwrap().kind, "list");
    assert!(tx.get(b"a").is_none());
    tx.fail(Error::Time);
    assert!(matches!(tx.tell(), Err(Error::Stored)));
}

#[test]
fn empty_collections_delete_but_empty_strings_round_trip() {
    let db = db();
    let sql = db.unchecked_transaction().unwrap();
    let watches = Watches::default();
    let mut tx = Tx::new(&sql, 1, 0, 0, &|| false, &watches);
    let key = b"\0\xff";
    let mut list = tx.typed(key, "list").unwrap();
    assert!(!list.stored);
    list.list.push(vec![]);
    tx.put(key, &list).unwrap();
    assert_eq!(tx.typed(key, "set").unwrap_err(), WRONG_TYPE);
    list.list.clear();
    tx.put(key, &list).unwrap();
    assert!(tx.get(key).is_none());
    tx.put(key, &string(b"")).unwrap();
    assert!(tx.get(key).unwrap().text.is_empty());
    assert!(tx.remove(key));
    assert!(!tx.remove(key));
    tx.tell().unwrap();
}

#[test]
fn scans_order_by_creation_and_respect_database_and_expiry() {
    let db = db();
    let sql = db.unchecked_transaction().unwrap();
    let watches = Watches::default();
    let mut tx = Tx::new(&sql, 11, 0, 123, &|| false, &watches);
    let mut value = string(b"before");
    for key in [b"z", b"k", b"a"] {
        tx.put(key, &value).unwrap();
    }
    tx.db = 1;
    tx.put(b"other", &value).unwrap();
    tx.db = 0;
    value.expires = 124;
    tx.put(b"k", &value).unwrap();
    assert_eq!(tx.look(&tx.key(b"k")).unwrap().expires, 124);
    tx.put(b"z", &string(b"after")).unwrap();
    let mut seen = Vec::new();
    tx.scan(0, 1, |_, id, key, kind| {
        assert_eq!(kind, "string");
        seen.push((id, key.to_vec()));
    });
    assert_eq!(seen[0].1, b"z");
    tx.now = 124;
    assert!(tx.get(b"k").is_none());
    assert!(!tx.remove(b"k"));
    tx.scan(seen[0].0, -1, |_, id, key, _| seen.push((id, key.to_vec())));
    assert_eq!(seen.len(), 2);
    assert_eq!(seen[1].1, b"a");
    tx.flush(false);
    tx.db = 1;
    assert!(tx.get(b"other").is_some());
    tx.flush(true);
    assert!(tx.get(b"other").is_none());
    tx.tell().unwrap();
}

#[test]
fn command_refusal_discards_writes_and_notifications_but_prunes_all_owners() {
    let db = db();
    let watches = Watches::default();
    let mut watcher = watches.watcher();
    let sql = db.unchecked_transaction().unwrap();
    let mut old = Tx::new(&sql, 99, 0, 0, &|| false, &watches);
    old.put(
        b"expired",
        &Value {
            expires: 50,
            ..string(b"old")
        },
    )
    .unwrap();
    old.tell().unwrap();
    let mut tx = Tx::new(&sql, 1, 0, 50, &|| false, &watches);
    tx.watch(&mut watcher, tx.key(b"refused"));
    let first = tx.begin_write();
    tx.put(b"keep", &string(b"yes")).unwrap();
    tx.end_write(first, false);
    let before = tx.begin_write();
    assert!(tx.remove(b"keep"));
    tx.put(b"refused", &string(b"no")).unwrap();
    tx.end_write(before, true);
    assert!(tx.get(b"keep").is_some());
    assert!(tx.get(b"refused").is_none());
    let usage = tx.usage().unwrap();
    assert_eq!((usage.keys, usage.all_keys, usage.bytes), (1, 1, 7));
    tx.tell().unwrap();
    sql.commit().unwrap();
    assert!(!watcher.touched());
    let count: i64 = db
        .query_row("SELECT count(*) FROM aws_catalog_redis", [], |row| {
            row.get(0)
        })
        .unwrap();
    assert_eq!(count, 1);
}

#[test]
fn watch_tracks_issuance_database_and_even_same_value_rewrites() {
    let db = db();
    let sql = db.unchecked_transaction().unwrap();
    let watches = Watches::default();
    let mut left = watches.watcher();
    let mut right = watches.watcher();
    let mut tx = Tx::new(&sql, 7, 1, 0, &|| false, &watches);
    tx.put(b"k", &string(b"same")).unwrap();
    tx.tell().unwrap();
    let mut tx = Tx::new(&sql, 7, 1, 0, &|| false, &watches);
    tx.watch(&mut left, tx.key(b"k"));
    tx.watch(&mut left, tx.key(b"k"));
    tx.watch(&mut right, tx.key(b"k"));
    assert_eq!(left.len(), 1);
    tx.db = 2;
    tx.put(b"k", &string(b"same")).unwrap();
    tx.tell().unwrap();
    let mut other = Tx::new(&sql, 8, 1, 0, &|| false, &watches);
    other.put(b"k", &string(b"same")).unwrap();
    other.tell().unwrap();
    assert!(!left.touched());
    let mut tx = Tx::new(&sql, 7, 1, 0, &|| false, &watches);
    tx.put(b"k", &string(b"same")).unwrap();
    assert!(!tx.changed(&left));
    right.unwatch();
    tx.tell().unwrap();
    assert!(left.touched());
    assert!(!right.touched());
    left.unwatch();
    assert!(!left.touched());
    assert!(watches.0.lock().unwrap().is_empty());
}

#[test]
fn expiring_and_flushed_keys_invalidate_existing_watches() {
    let db = db();
    let sql = db.unchecked_transaction().unwrap();
    let watches = Watches::default();
    let mut tx = Tx::new(&sql, 1, 0, 1, &|| false, &watches);
    tx.put(
        b"a",
        &Value {
            expires: 2,
            ..string(b"value")
        },
    )
    .unwrap();
    tx.put(b"b", &string(b"value")).unwrap();
    tx.tell().unwrap();
    let mut tx = Tx::new(&sql, 1, 0, 1, &|| false, &watches);
    let mut a = watches.watcher();
    let mut b = watches.watcher();
    let mut c = watches.watcher();
    tx.watch(&mut a, tx.key(b"a"));
    tx.watch(&mut b, tx.key(b"b"));
    tx.watch(&mut c, tx.key(b"c"));
    tx.now = 2;
    assert!(tx.changed(&a));
    assert!(!tx.changed(&b));
    tx.flush(false);
    assert!(tx.changed(&b));
    assert!(!tx.changed(&c));
    drop((a, b, c));
    assert!(watches.0.lock().unwrap().is_empty());
}

#[test]
fn work_and_time_limits_abort_before_notification() {
    let db = db();
    let watches = Watches::default();
    let mut watcher = watches.watcher();
    let sql = db.unchecked_transaction().unwrap();
    let spent = Cell::new(false);
    let clock = || spent.get();
    let mut tx = Tx::new(&sql, 1, 0, 1, &clock, &watches);
    tx.watch(&mut watcher, tx.key(b"a"));
    tx.put(b"a", &string(b"b")).unwrap();
    tx.worked(MAX_WORK - 2);
    assert!(!tx.over());
    assert!(tx.get(b"a").is_some());
    spent.set(true);
    assert!(tx.over());
    assert!(matches!(tx.tell(), Err(Error::Work)));
    assert!(!watcher.touched());
    sql.rollback().unwrap();
    let sql = db.unchecked_transaction().unwrap();
    let mut tx = Tx::new(&sql, 1, 0, 1, &clock, &watches);
    assert!(tx.over());
    assert!(matches!(tx.tell(), Err(Error::Time)));
    spent.set(false);
    let mut tx = Tx::new(&sql, 1, 0, 1, &clock, &watches);
    assert!(tx.get(b"a").is_none());
    tx.tell().unwrap();
}

#[test]
fn size_and_count_limits_reject_growth_but_allow_shrinking() {
    let db = db();
    let watches = Watches::default();
    let sql = db.unchecked_transaction().unwrap();
    let mut tx = Tx::new(&sql, 1, 0, 1, &|| false, &watches);
    assert_eq!(tx.put(b"k", &string(&vec![0; MAX_VALUE])), Err(TOO_BIG));
    tx.put(b"k", &string(&vec![0; MAX_VALUE - 1])).unwrap();
    for (keys, bytes, all_keys, all_bytes) in [
        (CACHE_KEYS, 1, CACHE_KEYS, 1),
        (1, CACHE_BYTES, 1, CACHE_BYTES),
        (1, 1, STORED_KEYS, 1),
        (1, 1, 1, STORED_BYTES),
    ] {
        tx.usage = Some(Usage {
            keys,
            bytes,
            all_keys,
            all_bytes,
        });
        assert_eq!(tx.put(b"more", &string(b"v")), Err(OOM));
    }
    tx.put(b"k", &string(b"")).unwrap();
    assert!(!tx.over());
    tx.tell().unwrap();
}
