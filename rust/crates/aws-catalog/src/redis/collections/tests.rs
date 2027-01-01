use super::*;

struct Fixture(rusqlite::Connection);
impl Default for Fixture {
    fn default() -> Self {
        Self(crate::store::testing::db())
    }
}
impl Fixture {
    fn call(&mut self, text: &str) -> Reply {
        let a: Vec<_> = text
            .split_ascii_whitespace()
            .map(|x| x.as_bytes().to_vec())
            .collect();
        let name = std::str::from_utf8(&a[0]).unwrap();
        let sql = self.0.transaction().unwrap();
        let watches = store::Watches::default();
        let mut tx = Tx::new(&sql, 1, 0, 0, &|| false, &watches);
        let reply = run(&mut tx, name, &a);
        tx.tell().unwrap();
        sql.commit().unwrap();
        reply
    }
}
fn b(s: &str) -> Reply {
    Bulk(s.as_bytes().to_vec())
}
fn array(s: &str) -> Reply {
    Array(s.split_ascii_whitespace().map(b).collect())
}

#[test]
fn list_direction_count_and_missing_replies() {
    let mut t = Fixture::default();
    assert_eq!(t.call("lpop k"), Null);
    assert_eq!(t.call("rpop k 2"), NoneArray);
    assert_eq!(t.call("lpush k a b a"), Integer(3));
    assert_eq!(t.call("rpush k c a"), Integer(5));
    assert_eq!(t.call("lrem k -1 a"), Integer(1));
    assert_eq!(t.call("llen k"), Integer(4));
    assert_eq!(t.call("lrange k -3 -1"), array("b a c"));
    assert_eq!(t.call("lindex k -2"), b("a"));
    assert_eq!(t.call("lindex k -5"), Null);
    assert_eq!(t.call("ltrim k 0 2"), ok());
    assert_eq!(t.call("lpop k 0"), array(""));
    assert_eq!(t.call("rpop k 2"), array("a b"));
    assert_eq!(t.call("lpop k"), b("a"));
    assert_eq!(t.call("lrem k -9223372036854775808 a"), err(NOT_INTEGER));
    assert_eq!(
        t.call("lpop k -1"),
        err("ERR value is out of range, must be positive")
    );
}
#[test]
fn hash_increment_and_scan_preserve_order_and_rollback() {
    let mut t = Fixture::default();
    assert_eq!(t.call("hset k z a z b a 1"), Integer(2));
    assert_eq!(t.call("hsetnx k a 9"), Integer(0));
    assert_eq!(t.call("hincrby k a -4"), Integer(-3));
    assert_eq!(
        t.call("hincrby k z 1"),
        err("ERR hash value is not an integer")
    );
    assert_eq!(t.call("hmset k c 4"), ok());
    assert_eq!(t.call("hget k missing"), Null);
    assert_eq!(t.call("hmget k c d c"), Array(vec![b("4"), Null, b("4")]));
    assert_eq!(t.call("hkeys k"), array("a c z"));
    assert_eq!(t.call("hvals k"), array("-3 4 b"));
    assert_eq!(t.call("hlen k"), Integer(3));
    assert_eq!(t.call("hexists k a"), Integer(1));
    assert_eq!(t.call("hdel k c c"), Integer(1));
    assert_eq!(
        t.call("hgetall k"),
        Map(vec![b("a"), b("-3"), b("z"), b("b")])
    );
    assert_eq!(
        t.call("hscan k 0 COUNT 1 MATCH a*"),
        Array(vec![b("0"), array("a -3")])
    );
    assert_eq!(t.call("hscan k 1 count n"), err(NOT_INTEGER));
    assert_eq!(t.call("hscan k 00"), err("ERR invalid cursor"));
}
#[test]
fn set_noops_skip_writes_and_count_is_a_hint() {
    let mut t = Fixture::default();
    assert_eq!(t.call("sadd k z b a a"), Integer(3));
    let changes = t.0.total_changes();
    assert_eq!(t.call("sadd k a"), Integer(0));
    assert_eq!(t.call("srem k x"), Integer(0));
    assert_eq!(t.call("smembers k"), Set(vec![b("a"), b("b"), b("z")]));
    assert_eq!(t.call("sismember k z"), Integer(1));
    assert_eq!(t.call("scard k"), Integer(3));
    assert_eq!(
        t.call("sscan k 0 count 1"),
        Array(vec![b("0"), array("a b z")])
    );
    assert_eq!(t.0.total_changes(), changes);
}
#[test]
fn ties_rank_range_limits_and_pop_shape() {
    let mut t = Fixture::default();
    assert_eq!(t.call("zadd k 1 b 1 a 2 c 3 d"), Integer(4));
    assert_eq!(t.call("zrank k b"), Integer(1));
    assert_eq!(t.call("zrevrank k a"), Integer(3));
    assert_eq!(t.call("zcount k (1 +inf"), Integer(2));
    assert_eq!(
        t.call("zrange k 3 (1 Rev BYSCORE LIMIT 1 1 WITHSCORES"),
        Scores(vec![(b"c".to_vec(), 2.)])
    );
    assert_eq!(t.call("zrange k 0 -1 limit 1 -1"), array("a b c d"));
    assert_eq!(t.call("zrevrange k 1 -1"), array("c b a"));
    assert_eq!(t.call("zrangebyscore k 0 1"), array("a b"));
    assert_eq!(t.call("zrevrangebyscore k (2 -inf"), array("b a"));
    assert_eq!(
        t.call("zscan k 0"),
        Array(vec![b("0"), array("a 1 b 1 c 2 d 3")])
    );
    assert_eq!(t.call("zpopmax k"), Array(vec![b("d"), Float(3.)]));
    assert_eq!(t.call("zpopmin k 1"), Scores(vec![(b"a".to_vec(), 1.)]));
    assert_eq!(t.call("zrem k b b"), Integer(1));
    assert_eq!(t.call("zcard k"), Integer(1));
}
#[test]
fn sorted_updates_are_atomic_and_options_apply_per_pair() {
    let mut t = Fixture::default();
    assert_eq!(t.call("zadd k CH 2 a 2 a 3 a"), Integer(2));
    assert_eq!(t.call("zadd k 7 a nan c"), err(NOT_FLOAT));
    assert_eq!(t.call("zadd k nx incr 1 a"), Null);
    assert_eq!(t.call("zadd k XX GT 2 a"), Integer(0));
    assert_eq!(t.call("zscore k a"), Float(3.));
    assert_eq!(t.call("zincrby k -inf a"), Float(f64::NEG_INFINITY));
    assert_eq!(
        t.call("zincrby k inf a"),
        err("ERR resulting score is not a number (NaN)")
    );
}

#[test]
fn duplicate_fields_fail_before_expanding_an_oversized_reply() {
    let db = crate::store::testing::db();
    let sql = db.unchecked_transaction().unwrap();
    let watches = store::Watches::default();
    let mut tx = Tx::new(&sql, 1, 0, 0, &|| false, &watches);
    let mut a = vec![
        b"hset".to_vec(),
        b"k".to_vec(),
        b"f".to_vec(),
        vec![255; 1 << 16],
    ];
    assert_eq!(run(&mut tx, "hset", &a), Integer(1));
    a[0] = b"hmget".to_vec();
    a.truncate(2);
    a.resize(2 + 1025, b"f".to_vec());
    assert_eq!(run(&mut tx, "hmget", &a), Null);
    assert!(matches!(tx.tell(), Err(store::Error::Reply)));
    sql.rollback().unwrap();
}
