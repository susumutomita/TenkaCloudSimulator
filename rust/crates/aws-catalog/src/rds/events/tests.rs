use super::*;
use crate::{raw::json_object, store::testing::db};
use time::Duration;

fn row() -> Row {
    Row {
        service: "rds".into(),
        region: "east".into(),
        name: "demo".into(),
        arn: "arn:demo".into(),
        kind: "dbInstance".into(),
        ..Row::default()
    }
}
fn items(fields: &Fields) -> &[Raw] {
    let Raw::Array(v) = &fields["Events"] else {
        panic!()
    };
    v
}

#[test]
fn delayed_creation_and_start_cancel_future_notifications() {
    let db = db();
    let tx = db.unchecked_transaction().unwrap();
    let now = OffsetDateTime::UNIX_EPOCH;
    let mut r = row();
    record(&tx, &r, "CreateDBInstance", now).unwrap();
    let list = |t| describe(&tx, "east", &Fields::new(), t).unwrap();
    assert!(items(&list(now + Duration::seconds(3))).is_empty());
    r.document
        .insert("SimulatorAuroraSince".into(), Raw::Number("0".into()));
    record(&tx, &r, "CreateDBInstance", now).unwrap();
    assert!(items(&list(now + Duration::milliseconds(2999))).is_empty());
    let t = now + Duration::seconds(3);
    let v = list(t);
    let [Raw::Object(event)] = items(&v) else {
        panic!()
    };
    assert_eq!(
        event["Date"],
        Raw::String("1970-01-01T00:00:03.000Z".into())
    );
    record(&tx, &r, "StopDBInstance", t).unwrap();
    let future = t + Duration::days(7);
    assert_eq!(items(&list(future)).len(), 1);
    record(&tx, &r, "StartDBInstance", t).unwrap();
    assert!(items(&list(future)).is_empty());
    assert_eq!(items(&list(t)).len(), 2);
}

#[test]
fn pagination_follows_matching_rows_and_requires_a_retained_event() {
    let db = db();
    let tx = db.unchecked_transaction().unwrap();
    let now = OffsetDateTime::UNIX_EPOCH;
    for i in 0..21 {
        restored(&tx, &row(), 0, &i.to_string(), now).unwrap();
    }
    let mut input=json_object(br#"{"SourceType":"db-instance","SourceIdentifier":"DEMO","EventCategories":["restoration"],"MaxRecords":20}"#).unwrap();
    check(OP, &mut input).unwrap();
    let out = describe(&tx, "east", &input, now).unwrap();
    assert_eq!(items(&out).len(), 20);
    input.insert("Marker".into(), out["Marker"].clone());
    let last = describe(&tx, "east", &input, now).unwrap();
    assert_eq!(items(&last).len(), 1);
    assert!(!last.contains_key("Marker"));
    tx.execute("DELETE FROM aws_rds_events WHERE seq=20", [])
        .unwrap();
    let Err(crate::references::Error::Modeled(f)) = describe(&tx, "east", &input, now) else {
        panic!()
    };
    assert_eq!(f.fault.kind, "token");
    assert!(f.fault.message.contains("no longer stored"));
}

#[test]
fn time_validation_uses_nanoseconds_and_checks_filter_precedence() {
    for input in [
        r#"{"Duration":20161}"#,
        r#"{"SourceIdentifier":"a"}"#,
        r#"{"StartTime":"2025-01-01T00:00:00.000000001Z","EndTime":"2025-01-01T00:00:00Z"}"#,
        r#"{"StartTime":"2025-01-01T00:00:00Z","Duration":1}"#,
    ] {
        assert!(check(OP, &mut json_object(input.as_bytes()).unwrap()).is_err());
    }
    let mut input = json_object(br#"{"Duration":20160,"Filters":[]}"#).unwrap();
    check(OP, &mut input).unwrap();
    assert!(!input.contains_key("Filters"));
}

#[test]
fn pruning_keeps_the_newest_thousand_in_each_region_and_includes_the_window_edge() {
    let db = db();
    let tx = db.unchecked_transaction().unwrap();
    tx.execute(
        "WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<1000)
        INSERT INTO aws_rds_events(region,at_ms,arn,source_type,source,category,message)
        SELECT 'east',0,'arn:demo','db-instance','demo','creation','created' FROM n",
        [],
    )
    .unwrap();
    let mut resource = row();
    restored(&tx, &resource, 0, "snap", OffsetDateTime::UNIX_EPOCH).unwrap();
    let oldest = |region: &str| {
        tx.query_row(
            "SELECT min(seq) FROM aws_rds_events WHERE region=?",
            [region],
            |r| r.get::<_, i64>(0),
        )
        .unwrap()
    };
    assert_eq!(oldest("east"), 2);
    resource.region = "west".into();
    for offset in [-WINDOW - 1, -WINDOW, 0] {
        restored(
            &tx,
            &resource,
            0,
            "snap",
            OffsetDateTime::UNIX_EPOCH + Duration::milliseconds(offset),
        )
        .unwrap();
    }
    assert_eq!(oldest("west"), 1003);
    assert_eq!(oldest("east"), 2);
}
