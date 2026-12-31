use super::super::SelectBudget;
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

use rules::parse_select;

#[test]
fn conditional_writes_statistics_and_ignored_mutations() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let s = Store::new(&tx, "a", "r", &[0; 32]);
    s.create("demo").unwrap();
    let values = Attributes::from([("tag".into(), vec!["z".into(), "a".into(), "a".into()])]);
    let cond = Condition {
        name: "tag".into(),
        absent: true,
        ..Default::default()
    };
    s.put("demo", "界", &values, &Replace::new(), Some(&cond))
        .unwrap();
    assert_eq!(
        s.put("demo", "界", &values, &Replace::new(), Some(&cond)),
        Err("MultiValuedAttribute")
    );
    assert_eq!(s.get("demo", "界", &[]).unwrap()["tag"], ["a", "z"]);
    assert!(s.get("demo", "界", &["other".into()]).unwrap().is_empty());
    let stats = s.metadata(&Clock::default(), "demo").unwrap();
    assert_eq!(
        (
            stats.item_count,
            stats.item_names_size_bytes,
            stats.attribute_name_count,
            stats.attribute_names_size_bytes,
            stats.attribute_value_count,
            stats.attribute_values_size_bytes,
            stats.timestamp
        ),
        (1, 3, 1, 3, 2, 2, 0)
    );
    let mut partial = Removals::default();
    partial.add("tag", Some("a"));
    s.remove("demo", "界", &partial, None).unwrap();
    assert_eq!(s.get("demo", "界", &[]).unwrap()["tag"], ["z"]);
    tx.execute_batch("CREATE TRIGGER ignored BEFORE DELETE ON aws_simpledb_items BEGIN SELECT RAISE(IGNORE); END;").unwrap();
    assert_eq!(
        s.remove("demo", "界", &Removals::default(), None),
        Err(INTERNAL)
    );
    tx.execute_batch("DROP TRIGGER ignored").unwrap();
    s.delete("demo").unwrap();
    assert_eq!(s.get("demo", "界", &[]), Err("NoSuchDomain"));
}

#[test]
fn cursors_are_bound_to_scope_and_order() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let clock = Clock::default();
    let s = Store::new(&tx, "a", "r", &[0; 32]);
    for domain in ["bar", "foo"] {
        s.create(domain).unwrap();
    }
    let (names, token) = s.list(1, "").unwrap();
    assert_eq!(names, ["bar"]);
    assert_eq!(s.list(1, &token).unwrap().0, ["foo"]);
    for other in [
        Store::new(&tx, "b", "r", &[0; 32]),
        Store::new(&tx, "a", "r", &[1; 32]),
    ] {
        assert_eq!(other.list(1, &token).unwrap_err(), "InvalidNextToken");
    }
    let attrs = Attributes::from([("k".into(), vec!["v".into()])]);
    for id in ["2", "10", "3"] {
        s.put("foo", id, &attrs, &Replace::new(), None).unwrap();
    }
    let expr = "select itemName() from foo where itemName()>='10' order by itemName() desc limit 1";
    let plan = parse_select(expr).unwrap();
    assert_eq!(
        s.select(&SelectBudget::start(&clock), &plan, expr, false, &token)
            .unwrap_err(),
        "InvalidNextToken"
    );
    let mut next = String::new();
    for expected in ["3", "2", "10"] {
        let (items, after) = s
            .select(&SelectBudget::start(&clock), &plan, expr, false, &next)
            .unwrap();
        assert_eq!(items, [format!("<Item><Name>{expected}</Name></Item>")]);
        if !after.is_empty() {
            assert_eq!(
                s.select(&SelectBudget::start(&clock), &plan, expr, true, &after)
                    .unwrap_err(),
                "InvalidNextToken"
            );
        }
        next = after;
    }
    assert!(next.is_empty());
}

#[test]
fn nonmatches_consume_scan_budget() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let s = Store::new(&tx, "a", "r", &[0; 32]);
    s.create("foo").unwrap();
    for n in 0..129 {
        let attrs = Attributes::from([("v".into(), vec![n.to_string()])]);
        s.put("foo", &format!("i{n:03}"), &attrs, &Replace::new(), None)
            .unwrap();
    }
    let expr = "select * from foo where v='128'";
    let plan = parse_select(expr).unwrap();
    let clock = Clock::default();
    let (rows, next) = s
        .select(&SelectBudget::start(&clock), &plan, expr, false, "")
        .unwrap();
    assert!(rows.is_empty() && !next.is_empty());
    let (rows, next) = s
        .select(&SelectBudget::start(&clock), &plan, expr, false, &next)
        .unwrap();
    assert_eq!(rows.len(), 1);
    assert!(rows[0].contains("i128") && next.is_empty());
}
