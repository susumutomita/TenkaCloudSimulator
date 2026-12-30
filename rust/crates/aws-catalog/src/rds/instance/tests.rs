use super::*;
use crate::{
    authorize::{Checks, Policy},
    dispatch::Context,
    generate::Environment,
    raw::json_object,
    store::testing::db,
};
use rusqlite::Connection;
const REGION: &str = "us-east-1";
const ACCOUNT: &str = "000000000000";
fn fields(json: &str) -> Fields {
    json_object(json.as_bytes()).unwrap()
}
#[derive(Default)]
struct Decisions {
    requests: Vec<(String, String)>,
    deny: usize,
}
impl Policy for Decisions {
    fn decide(
        &mut self,
        _: &str,
        action: &str,
        resource: &str,
    ) -> std::result::Result<String, Failure> {
        self.requests.push((action.into(), resource.into()));
        Ok(if self.deny == self.requests.len() {
            "implicitDeny"
        } else {
            "allowed"
        }
        .into())
    }
}
fn with_call<T>(
    db: &Connection,
    name: &str,
    input: &Fields,
    policy: &mut Decisions,
    f: impl FnOnce(&mut Call<'_, '_, '_, '_>) -> T,
) -> T {
    let service = crate::load("rds").unwrap();
    let crate::Route::Declared { spec, .. } = service.route(name) else {
        panic!("missing operation")
    };
    let call = Context {
        service: &service,
        name,
        spec,
        request: &http::Request::new(vec![]),
        principal: "team",
        endpoint: REGION,
        region: REGION.into(),
        caller_region: REGION.into(),
        request_id: "id",
    };
    let mut auth = Checks::new(&call, input, ACCOUNT, policy);
    let mut env = Environment {
        region: REGION,
        account: ACCOUNT,
        principal: "team",
        now: OffsetDateTime::UNIX_EPOCH,
        entropy: &mut |_: &mut [u8]| panic!("unexpected entropy"),
    };
    f(&mut Lookup {
        rds: Default::default(),
        db,
        call: &call,
        input,
        env: &mut env,
        auth: &mut auth,
        owner: None,
        ancestor: None,
    })
}
fn instance() -> Row {
    Row {
        service: "rds".into(),
        region: REGION.into(),
        kind: "dbInstance".into(),
        name: "demo".into(),
        id: "demo".into(),
        arn: "arn:aws:rds:us-east-1:000000000000:db:demo".into(),
        document: fields(
            r#"{"DBInstanceStatus":"creating","Engine":"postgres","AllocatedStorage":30,"StorageEncrypted":true,"CopyTagsToSnapshot":true,"AvailabilityZone":"test","OptionGroupMemberships":[{"OptionGroupName":"default"}]}"#,
        ),
        tags: [("team".into(), "original".into())].into(),
        ..Default::default()
    }
}
fn modeled<T>(result: Result<T>) -> Failure {
    let Err(references::Error::Modeled(f)) = result else {
        panic!("expected modeled error")
    };
    f
}

#[test]
fn validates_before_mutation() {
    let mut d = fields(r#"{"DBInstanceIdentifier":"DEMO","DBSnapshotIdentifier":"SnAp-1"}"#);
    check("StopDBInstance", &mut d).unwrap();
    assert_eq!(text(&d, INSTANCE), "demo");
    assert_eq!(text(&d, SNAPSHOT), "snap-1");
    for name in ["", ".", "1a", "no--gap", "trail-", "猫", &"a".repeat(256)] {
        let mut d = Fields::from([(SNAPSHOT.into(), Raw::String(name.into()))]);
        assert!(check("CreateDBSnapshot", &mut d).is_err());
    }
    for json in [
        r#"{"SkipFinalSnapshot":false}"#,
        r#"{"SkipFinalSnapshot":true,"FinalDBSnapshotIdentifier":"snap"}"#,
    ] {
        assert!(check("DeleteDBInstance", &mut fields(json)).is_err());
    }
    check("DeleteDBInstance", &mut Fields::new()).unwrap();
    assert!(check("RebootDBInstance", &mut fields(r#"{"ForceFailover":true}"#)).is_err());
    assert!(
        check(
            "RestoreDBInstanceFromDBSnapshot",
            &mut fields(r#"{"DBSnapshotIdentifier":"a","AvailabilityZone":"test","MultiAZ":true}"#)
        )
        .is_err()
    );
    let err = check(
        "CopyDBSnapshot",
        &mut fields(r#"{"CopyOptionGroup":false,"KmsKeyId":"id"}"#),
    )
    .unwrap_err();
    assert_eq!(err.code.as_deref(), Some("InvalidParameterValue"));
    assert!(err.fault.message.starts_with("KmsKeyId: "));
    check(
        "DescribeDBSnapshots",
        &mut fields(r#"{"SnapshotType":"awsbackup"}"#),
    )
    .unwrap();
    assert!(
        check(
            "DescribeDBSnapshots",
            &mut fields(r#"{"SnapshotType":"invalid"}"#)
        )
        .is_err()
    );
}
#[test]
fn stop_requires_both_snapshot_permissions_before_state_check() {
    let db = db();
    let d = fields(r#"{"DBInstanceIdentifier":"demo","DBSnapshotIdentifier":"snap"}"#);
    let mut r = instance();
    r.document
        .insert("DBInstanceStatus".into(), Raw::String("stopped".into()));
    let mut policy = Decisions {
        deny: 2,
        ..Default::default()
    };
    let err = with_call(&db, "StopDBInstance", &d, &mut policy, |q| {
        assert_eq!(
            named(q),
            [
                r.arn.as_str(),
                "arn:aws:rds:us-east-1:000000000000:snapshot:snap"
            ]
        );
        modeled(guard(q, &r))
    });
    assert_eq!(err.fault.kind, "denied");
    assert_eq!(policy.requests[0].1, r.arn);
    assert_eq!(policy.requests[1].0, "rds:CreateDBSnapshot");
    assert_eq!(
        policy.requests[1].1,
        "arn:aws:rds:us-east-1:000000000000:snapshot:snap"
    );
    let err = with_call(&db, "StopDBInstance", &d, &mut Decisions::default(), |q| {
        modeled(guard(q, &r))
    });
    assert_eq!(err.code.as_deref(), Some("InvalidDBInstanceStateFault"));
}
#[test]
fn restore_authorization_includes_nested_groups_in_order() {
    let db = db();
    let d = fields(
        r#"{"DBInstanceIdentifier":"demo","DBSnapshotIdentifier":"arn:existing",
        "DBSubnetGroup":{"DBSubnetGroupName":"subnet"},"DBParameterGroups":[{"DBParameterGroupName":"pg"}],
        "OptionGroupMemberships":[{"OptionGroupName":"og"}]}"#,
    );
    let arns = with_call(
        &db,
        "RestoreDBInstanceFromDBSnapshot",
        &d,
        &mut Decisions::default(),
        |q| named(q),
    );
    assert_eq!(
        arns,
        [
            "arn:aws:rds:us-east-1:000000000000:db:demo",
            "arn:existing",
            "arn:aws:rds:us-east-1:000000000000:subgrp:subnet",
            "arn:aws:rds:us-east-1:000000000000:pg:pg",
            "arn:aws:rds:us-east-1:000000000000:og:og"
        ]
    );
}
#[test]
fn stop_snapshot_and_events_share_outer_transaction() {
    let db = db();
    let d = fields(r#"{"DBInstanceIdentifier":"demo","DBSnapshotIdentifier":"snap"}"#);
    for commit in [false, true] {
        let mut r = instance();
        with_call(&db, "StopDBInstance", &d, &mut Decisions::default(), |q| {
            guard(q, &r).unwrap();
            let tx = db.unchecked_transaction().unwrap();
            record(q, &tx, &mut r).unwrap();
            let s = read::find(&tx, "rds", REGION, "dbSnapshot", "", "snap").unwrap();
            assert_eq!(s.seq, 1);
            assert_eq!(s.tags, r.tags);
            assert_eq!(text(&s.document, INSTANCE), "demo");
            assert_eq!(text(&s.document, "OptionGroupName"), "default");
            assert_eq!(text(&s.document, "Status"), "creating");
            assert!(enabled(&s.document, "Encrypted"));
            assert_eq!(
                tx.query_row("SELECT count(*) FROM aws_rds_events", [], |r| r
                    .get::<_, i64>(0))
                    .unwrap(),
                2
            );
            if commit {
                tx.commit().unwrap();
            }
        });
        assert_eq!(
            read::list_kind(&db, "rds", "dbSnapshot").unwrap().len(),
            usize::from(commit)
        );
        let due = OffsetDateTime::UNIX_EPOCH + Duration::days(7);
        advance(&mut r, due - Duration::nanoseconds(1));
        assert_eq!(text(&r.document, "DBInstanceStatus"), "stopped");
        advance(&mut r, due);
        assert_eq!(text(&r.document, "DBInstanceStatus"), "starting");
        assert!(!r.document.contains_key("AutomaticRestartTime"));
    }
    let mut s = read::find(&db, "rds", REGION, "dbSnapshot", "", "snap").unwrap();
    advance(
        &mut s,
        OffsetDateTime::UNIX_EPOCH + Duration::milliseconds(2999),
    );
    assert!(snapshot::available(&s).is_err());
    advance(&mut s, OffsetDateTime::UNIX_EPOCH + Duration::seconds(3));
    snapshot::available(&s).unwrap();
    assert_eq!(s.document["PercentProgress"], Raw::Number("100".into()));
}
#[test]
fn restore_inherits_original_tags_and_configuration_without_source_placement() {
    let r = instance();
    let mut snap = Row::default();
    snap.tags.insert("team".into(), "explicit".into());
    snapshot::fill(&r, &mut snap);
    assert_eq!(snap.tags["team"], "explicit");
    let mut restored = Row {
        document: fields(r#"{"AllocatedStorage":40}"#),
        ..Default::default()
    };
    snapshot::restore_fields(&snap, &mut restored).unwrap();
    assert!(enabled(&restored.document, "StorageEncrypted"));
    assert_eq!(restored.tags, r.tags);
    assert_eq!(
        restored.document["AllocatedStorage"],
        Raw::Number("40".into())
    );
    assert!(!restored.document.contains_key("AvailabilityZone"));
    assert!(!restored.document.contains_key("OptionGroupName"));
    for json in [
        r#"{"AllocatedStorage":29}"#,
        r#"{"Engine":"mysql"}"#,
        r#"{"DBName":"other"}"#,
    ] {
        restored.document = fields(json);
        assert!(snapshot::restore_fields(&snap, &mut restored).is_err());
    }
}
#[test]
fn stack_and_deletion_ownership_precede_snapshot_work() {
    let mut r = instance();
    r.document
        .insert("DeletionProtection".into(), Raw::Bool(true));
    let err = modeled(unprotected(&r));
    assert_eq!(err.code.as_deref(), Some("InvalidParameterCombination"));
    assert_eq!(err.fault.kind, "missing");
    r.document.insert("SimulatorStack".into(), Raw::Null);
    let db = db();
    let mut policy = Decisions::default();
    let err = with_call(
        &db,
        "DeleteDBInstance",
        &fields(r#"{"FinalDBSnapshotIdentifier":"snap"}"#),
        &mut policy,
        |q| modeled(guard(q, &r)),
    );
    assert_eq!(err.code.as_deref(), Some("InvalidDBInstanceStateFault"));
    assert!(policy.requests.is_empty());
}

#[test]
fn copy_preserves_original_time_and_overlays_explicit_tags() {
    let db = db();
    let tx = db.unchecked_transaction().unwrap();
    let source = Row {
        service: "rds".into(),
        region: REGION.into(),
        kind: "dbSnapshot".into(),
        id: "source".into(),
        name: "source".into(),
        arn: "arn:aws:rds:us-east-1:000000000000:snapshot:source".into(),
        seq: store::write::next_seq(&tx).unwrap(),
        document: fields(
            r#"{"Status":"creating","DBSnapshotIdentifier":"source","SnapshotCreateTime":"1969-12-31T23:59:57Z","OriginalSnapshotCreateTime":"1969-12-31T23:59:56Z"}"#,
        ),
        tags: [
            ("team".into(), "original".into()),
            ("kind".into(), "backup".into()),
        ]
        .into(),
        ..Default::default()
    };
    store::write::insert_row(&tx, &source).unwrap();
    tx.commit().unwrap();
    let mut target = Row {
        document: fields(
            r#"{"Status":"creating","DBSnapshotIdentifier":"target","SnapshotCreateTime":"1970-01-01T00:00:00Z","OriginalSnapshotCreateTime":"1970-01-01T00:00:00Z"}"#,
        ),
        tags: [("team".into(), "new".into())].into(),
        ..Default::default()
    };
    let input = fields(r#"{"SourceDBSnapshotIdentifier":"source","CopyTags":true}"#);
    with_call(
        &db,
        "CopyDBSnapshot",
        &input,
        &mut Decisions::default(),
        |q| {
            let tx = db.unchecked_transaction().unwrap();
            record(q, &tx, &mut target).unwrap();
        },
    );
    assert_eq!(
        text(&target.document, "OriginalSnapshotCreateTime"),
        "1969-12-31T23:59:56Z"
    );
    assert_eq!(
        text(&target.document, "SnapshotCreateTime"),
        "1970-01-01T00:00:00Z"
    );
    assert_eq!(text(&target.document, "Status"), "creating");
    assert_eq!(text(&target.document, SNAPSHOT), "target");
    assert_eq!(target.tags["team"], "new");
    assert_eq!(target.tags["kind"], "backup");
    let input = fields(
        r#"{"SourceDBSnapshotIdentifier":"arn:aws:rds:other:000000000000:snapshot:source"}"#,
    );
    let err = with_call(
        &db,
        "CopyDBSnapshot",
        &input,
        &mut Decisions::default(),
        |q| {
            let tx = db.unchecked_transaction().unwrap();
            modeled(record(q, &tx, &mut target))
        },
    );
    assert_eq!(err.fault.kind, "validation");
}
