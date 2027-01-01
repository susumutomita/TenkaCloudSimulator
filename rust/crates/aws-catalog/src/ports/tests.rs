use super::*;
use crate::{
    authorize::internal,
    raw::Raw,
    store::{testing::db, write},
};

#[test]
fn preferences_survive_reuse_but_only_unwanted_open_targets_are_forgotten() {
    let db = db();
    assert_eq!(saved(&db, "one").unwrap(), 0);
    remember(&db, "one", 0, 30001).unwrap();
    remember(&db, "other", 0, 30002).unwrap();
    db.execute_batch(
        "CREATE TRIGGER redundant BEFORE UPDATE ON aws_catalog_ports
        WHEN old.port=new.port BEGIN SELECT RAISE(ABORT,'redundant port write'); END;",
    )
    .unwrap();
    let previous = saved(&db, "one").unwrap();
    assert_eq!(previous, 30001);
    remember(&db, "one", previous, 30001).unwrap();
    remember(&db, "one", previous, 30003).unwrap();
    assert_eq!(saved(&db, "one").unwrap(), 30003);
    forget(&db, "one").unwrap();
    forget(&db, "one").unwrap();
    assert_eq!(saved(&db, "one").unwrap(), 0);
    assert_eq!(saved(&db, "other").unwrap(), 30002);
}

#[test]
fn failed_scan_or_write_is_not_a_missing_preference() {
    let db = db();
    db.execute_batch("INSERT INTO aws_catalog_ports VALUES('bad','not a number'),('high',65537);
        CREATE TRIGGER reject BEFORE UPDATE ON aws_catalog_ports BEGIN SELECT RAISE(ABORT,'failed'); END;").unwrap();
    assert!(saved(&db, "bad").is_err());
    let previous = saved(&db, "high").unwrap();
    assert_eq!(previous, 65537);
    assert!(remember(&db, "high", previous, 30000).is_err());
    assert_eq!(saved(&db, "high").unwrap(), previous);
}

fn owner(db: &Connection, seq: i64) -> Row {
    let row = Row {
        service: "example".into(),
        region: "east".into(),
        kind: "resource".into(),
        arn: "arn:example:one".into(),
        id: "one".into(),
        seq,
        generation: 1,
        ..Row::default()
    };
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(&tx, &row).unwrap();
    tx.commit().unwrap();
    row
}

#[test]
fn owned_rereads_in_place_changes_and_rejects_recreated_owner() {
    let db = db();
    let first = owner(&db, 1);
    owned(&db, &first, |tx, mut row| {
        row.document
            .insert("mode".into(), Raw::String("changed".into()));
        write::update_unchecked(tx, &row)?;
        Ok(())
    })
    .unwrap();
    let generation = owned(&db, &first, |_, current| {
        assert_eq!(current.document["mode"], Raw::String("changed".into()));
        Ok(current.generation)
    })
    .unwrap();
    assert_eq!(generation, 2);
    let gone = || {
        let err = owned::<()>(&db, &first, |_, _| panic!("stale callback")).unwrap_err();
        assert!(matches!(err, Error::Gone));
        assert_eq!(
            err.to_string(),
            "the resource of this endpoint no longer exists"
        );
    };
    db.execute("DELETE FROM aws_catalog_resources", []).unwrap();
    gone();
    let second = owner(&db, 2);
    gone();
    owned(&db, &second, |_, _| Ok(())).unwrap();
}

#[test]
fn failed_change_rolls_back_and_a_corrupt_owner_is_not_gone() {
    let db = db();
    let first = owner(&db, 1);
    let err = owned::<()>(&db, &first, |tx, _| {
        remember(tx, "one", 0, 30000)?;
        Err(store::Error::Invalid("aborted").into())
    })
    .unwrap_err();
    assert!(matches!(
        err,
        Error::Store(store::Error::Invalid("aborted"))
    ));
    assert_eq!(saved(&db, "one").unwrap(), 0);
    db.execute("UPDATE aws_catalog_resources SET document='broken'", [])
        .unwrap();
    let err = owned::<()>(&db, &first, |_, _| panic!("corrupt callback")).unwrap_err();
    assert!(matches!(err, Error::Store(store::Error::Invalid(_))));
    assert!(db.is_autocommit());
}

struct Decisions(Vec<String>);
impl Policy for Decisions {
    fn decide(&mut self, principal: &str, action: &str, resource: &str) -> Result<String, Failure> {
        assert_eq!(principal, "reader");
        assert_eq!(action, "example:Describe");
        self.0.push(resource.into());
        match resource {
            "error" => Err(internal()),
            "one" => Ok("allowed".into()),
            "two" => Ok("implicitDeny".into()),
            _ => Ok("explicitDeny".into()),
        }
    }
}
fn entry(resource: &str, number: u16) -> Open {
    Open {
        id: resource.into(),
        service: "Example Service".into(),
        region: "east".into(),
        resource: resource.into(),
        protocol: "example".into(),
        action: "example:Describe".into(),
        number,
        secure: true,
    }
}

#[test]
fn only_allowed_ports_render_and_errors_discard_earlier_views() {
    let mut policy = Decisions(vec![]);
    assert_eq!(
        serde_json::to_string(&open_ports(&[], "reader", &mut policy).unwrap()).unwrap(),
        "[]"
    );
    let ports = [
        entry("two", 30002),
        entry("one", 30001),
        entry("three", 30003),
    ];
    let views = open_ports(&ports, "reader", &mut policy).unwrap();
    assert_eq!(policy.0, ["two", "one", "three"]);
    assert_eq!(
        serde_json::to_string(&views).unwrap(),
        r#"[{"service":"Example Service","region":"east","resource":"one","protocol":"example","address":"127.0.0.1","port":30001,"tls":true}]"#
    );
    policy.0.clear();
    let ports = [
        entry("one", 30001),
        entry("error", 30002),
        entry("three", 30003),
    ];
    assert!(open_ports(&ports, "reader", &mut policy).is_err());
    assert_eq!(policy.0, ["one", "error"]);
}
