use super::*;
use crate::store::{testing::db, write};

#[test]
fn persisted_stop_and_seven_day_restart_are_evaluated_without_writes() {
    let db = db();
    let tx = db.unchecked_transaction().unwrap();
    let t = OffsetDateTime::UNIX_EPOCH + Duration::nanoseconds(73);
    let mut c = Row {
        service: "rds".into(),
        kind: "dbCluster".into(),
        name: "primary".into(),
        arn: "arn:c".into(),
        id: "primary".into(),
        seq: 1,
        generation: 1,
        ..Row::default()
    };
    mark(&mut c.document, "stopping", t);
    write::insert_row(&tx, &c).unwrap();
    let mut i = Row::default();
    put(&mut i.document, "DBClusterIdentifier", "primary");
    put(&mut i.document, "DBInstanceStatus", "legacy");
    assert_eq!(instance_status(&tx, &i, t).unwrap(), "legacy");
    mark(&mut i.document, "creating", t - DELAY);
    let start = t + DELAY + Duration::days(7);
    for (now, expected) in [
        (t + DELAY - Duration::NANOSECOND, "stopping"),
        (t + DELAY, "stopped"),
        (start - Duration::NANOSECOND, "stopped"),
        (start, "starting"),
        (start + DELAY, "available"),
    ] {
        assert_eq!(instance_status(&tx, &i, now).unwrap(), expected);
        assert_eq!(
            instance_writable(&tx, &i, now, "deleted").is_ok(),
            expected == "available"
        );
    }
    assert_eq!(
        cluster(&tx, "", "primary").unwrap().unwrap().document,
        c.document
    );
    put(&mut i.document, SINCE, "broken");
    assert!(instance_status(&tx, &i, t).is_err());
}
#[test]
fn data_api_requires_supported_version_and_a_readable_clock() {
    let t = OffsetDateTime::UNIX_EPOCH;
    let mut d = Fields::new();
    put(&mut d, "MasterUsername", "Writer1");
    d.insert("HttpEndpointEnabled".into(), Raw::Bool(true));
    for (engine, below, first) in [
        (
            "aurora-mysql",
            "8.0.mysql_aurora.3.06.1",
            "8.0.mysql_aurora.3.07.0",
        ),
        ("aurora-postgresql", "17.3", "17.4"),
    ] {
        put(&mut d, "Engine", engine);
        put(&mut d, "EngineVersion", below);
        assert!(aurora_create(&mut d, t).is_err());
        put(&mut d, "EngineVersion", first);
        aurora_create(&mut d, t).unwrap();
        assert_eq!(aurora_status(&d, t).unwrap(), "creating");
        assert_eq!(aurora_status(&d, t + DELAY).unwrap(), "available");
        put(&mut d, AURORA_SINCE, "broken");
        assert!(aurora_status(&d, t).is_err());
    }
}
