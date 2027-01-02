use super::*;
use crate::{raw::json_object, store::testing::db};

fn value(name: &str) -> Raw {
    Raw::Object(Fields::from([
        ("ParameterName".into(), Raw::String(name.into())),
        ("ApplyMethod".into(), Raw::String("pending-reboot".into())),
        ("ParameterValue".into(), Raw::String("123".into())),
    ]))
}
fn request(list: Vec<Raw>) -> Fields {
    Fields::from([
        (NAME.into(), Raw::String("Group".into())),
        ("Parameters".into(), Raw::Array(list)),
    ])
}
fn seed(db: &Connection) -> Row {
    let tx = db.unchecked_transaction().unwrap();
    let row = Row {
        service: "rds".into(),
        kind: "dbParameterGroup".into(),
        region: "east".into(),
        name: "group".into(),
        id: "group".into(),
        arn: "arn:group".into(),
        seq: 13,
        generation: 1,
        ..Row::default()
    };
    write::insert_row(&tx, &row).unwrap();
    tx.commit().unwrap();
    row
}

#[test]
fn modify_and_reset_have_distinct_rules() {
    let mut v = request(vec![value("SQL setting")]);
    check(MODIFY, &mut v).unwrap();
    assert_eq!(v[NAME], Raw::String("group".into()));
    assert!(check(RESET, &mut v).is_err());
    assert!(check(RESET, &mut Fields::new()).is_ok());
    assert!(check(MODIFY, &mut Fields::new()).is_err());
    let mut reset = json_object(br#"{"ResetAllParameters":false}"#).unwrap();
    assert!(check(RESET, &mut reset).is_err());
    for list in [
        vec![value("duplicate"); 2],
        vec![value("name"); 21],
        vec![value("a\nb")],
        vec![value(&"猫".repeat(256))],
    ] {
        assert!(check(MODIFY, &mut request(list)).is_err());
    }
    assert!(check(MODIFY, &mut request(vec![value(&"猫".repeat(255))])).is_ok());
    assert!(
        check(
            DESCRIBE,
            &mut json_object(br#"{"Source":"system"}"#).unwrap()
        )
        .is_err()
    );
}

#[test]
fn reset_invalidates_pagination_without_adding_events() {
    let db = db();
    let row = seed(&db);
    let tx = db.unchecked_transaction().unwrap();
    let now = OffsetDateTime::UNIX_EPOCH;
    for i in (0..21).rev() {
        let row = group(&tx, &row.region, &row.name).unwrap();
        change(
            &tx,
            row,
            &request(vec![value(&format!("key{i:02}"))]),
            false,
            now,
        )
        .unwrap();
    }
    let mut input = json_object(br#"{"MaxRecords":20}"#).unwrap();
    let read = || group(&tx, "east", "group").unwrap();
    let page = describe(read(), &input).unwrap();
    let Raw::Array(list) = &page["Parameters"] else {
        panic!()
    };
    assert_eq!(list.len(), 20);
    let Raw::Object(first) = &list[0] else {
        panic!()
    };
    assert_eq!(string(first, "ParameterName"), Some("key00"));
    input.insert("Marker".into(), page["Marker"].clone());
    assert!(describe(read(), &input).is_ok());
    change(&tx, read(), &Fields::new(), true, now).unwrap();
    assert!(describe(read(), &input).is_err());
    assert_eq!(read().document[VALUES], Raw::Object(Fields::new()));
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_rds_events", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        21
    );
}

#[test]
fn failed_parameter_write_rolls_back_its_event() {
    let db = db();
    let row = seed(&db);
    db.execute_batch("CREATE TRIGGER reject BEFORE UPDATE ON aws_catalog_resources BEGIN SELECT RAISE(ABORT,'reject'); END;").unwrap();
    let tx = db.unchecked_transaction().unwrap();
    assert!(
        change(
            &tx,
            row,
            &request(vec![value("a")]),
            false,
            OffsetDateTime::UNIX_EPOCH
        )
        .is_err()
    );
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_rds_events", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        1
    );
    drop(tx);
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_rds_events", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}
