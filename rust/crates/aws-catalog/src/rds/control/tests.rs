use super::*;
use crate::{
    authorize::{Checks, Policy},
    dispatch::Context,
    generate::Environment,
    rds::view::DatabaseView,
    references::Error,
    store::{read, testing::db},
};
use rusqlite::Connection;
use time::Duration;

const REGION: &str = "us-east-1";
const ACCOUNT: &str = "000000000000";
const T: OffsetDateTime = OffsetDateTime::UNIX_EPOCH;
const CLUSTER: &str = "arn:aws:rds:us-east-1:000000000000:cluster:sample";
const SNAPSHOT: &str = "arn:aws:rds:us-east-1:000000000000:cluster-snapshot:final";

#[derive(Default)]
struct Access {
    seen: Vec<(String, String)>,
    deny: usize,
}
impl Policy for Access {
    fn decide(
        &mut self,
        _: &str,
        action: &str,
        resource: &str,
    ) -> std::result::Result<String, Failure> {
        self.seen.push((action.into(), resource.into()));
        Ok(if self.deny == self.seen.len() {
            "implicitDeny"
        } else {
            "allowed"
        }
        .into())
    }
}

fn call(
    db: &Connection,
    op: &str,
    access: &mut dyn Policy,
    at: i64,
    final_snapshot: bool,
) -> Result<Fields> {
    let svc = crate::load("rds").unwrap();
    let crate::Route::Declared { spec, .. } = svc.route(op) else {
        panic!()
    };
    let call = Context {
        service: &svc,
        name: op,
        spec,
        request: &http::Request::new(vec![]),
        principal: "participant",
        endpoint: REGION,
        region: REGION.into(),
        caller_region: REGION.into(),
        request_id: "fixture",
    };
    let mut input = Fields::from([("DBClusterIdentifier".into(), Raw::String("sample".into()))]);
    if op == "DeleteDBCluster" {
        if final_snapshot {
            input.insert(FINAL.into(), Raw::String("final".into()));
        } else {
            input.insert("SkipFinalSnapshot".into(), Raw::Bool(true));
        }
    }
    let now = T + Duration::seconds(at);
    let mut env = Environment {
        region: REGION,
        account: ACCOUNT,
        principal: call.principal,
        now,
        entropy: &mut |bytes: &mut [u8]| {
            bytes.fill(0);
            Ok(())
        },
    };
    let mut auth = Checks::new(&call, &input, ACCOUNT, access);
    let mut q = Lookup {
        db,
        call: &call,
        input: &input,
        env: &mut env,
        auth: &mut auth,
        rds: Default::default(),
        owner: None,
        ancestor: None,
    };
    let mut out = Projection {
        call: &call,
        hooks: &mut DatabaseView { db, now },
    };
    if op == "DeleteDBCluster" {
        let res = svc
            .definition()
            .resources
            .iter()
            .find(|v| v["Kind"] == "dbCluster")
            .unwrap();
        delete_cluster(&mut q, res, &mut out)
    } else {
        start_stop(&mut q, &mut out)
    }
}

fn row(engine: &str) -> Row {
    let mut row = Row {
        service: "rds".into(),
        region: REGION.into(),
        kind: "dbCluster".into(),
        arn: CLUSTER.into(),
        name: "sample".into(),
        id: "sample".into(),
        seq: 10,
        generation: 1,
        document: Fields::from([
            ("Engine".into(), Raw::String(engine.into())),
            ("DBClusterIdentifier".into(), Raw::String("sample".into())),
            ("Status".into(), Raw::String("available".into())),
        ]),
        ..Default::default()
    };
    if engine == "aurora-mysql" {
        clusters::aurora_mark(&mut row.document, "creating", T)
    } else {
        clusters::mark(&mut row.document, "creating", T)
    }
    row
}
fn put(db: &Connection, row: &Row) {
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(&tx, row).unwrap();
    tx.commit().unwrap();
}
fn member(db: &Connection, engine: &str) {
    let mut r = row(engine);
    r.kind = "dbInstance".into();
    r.arn = "arn:aws:rds:us-east-1:000000000000:db:writer".into();
    r.name = "writer".into();
    r.id = "writer".into();
    r.seq = 11;
    put(db, &r);
}
fn status(reply: Fields) -> Raw {
    let Raw::Object(c) = &reply["DBCluster"] else {
        panic!()
    };
    assert!(!c.contains_key("DBClusterMembers"));
    c["Status"].clone()
}
fn code<T>(result: Result<T>) -> String {
    let Err(Error::Modeled(e)) = result else {
        panic!("expected a modeled failure")
    };
    e.code.unwrap()
}
#[test]
fn stop_requires_an_available_instance_and_start_replaces_future_events() {
    let db = db();
    put(&db, &row("neptune"));
    let mut policy = Access::default();
    assert_eq!(
        code(call(&db, "StopDBCluster", &mut policy, 2, false)),
        "InvalidDBClusterStateFault"
    );
    assert_eq!(
        code(call(&db, "StopDBCluster", &mut policy, 3, false)),
        "InvalidDBInstanceStateFault"
    );
    member(&db, "neptune");
    assert_eq!(
        status(call(&db, "StopDBCluster", &mut policy, 3, false).unwrap()),
        Raw::String("stopping".into())
    );
    assert_eq!(
        code(call(&db, "StartDBCluster", &mut policy, 5, false)),
        "InvalidDBClusterStateFault"
    );
    assert_eq!(
        status(call(&db, "StartDBCluster", &mut policy, 6, false).unwrap()),
        Raw::String("starting".into())
    );
    let r = clusters::cluster(&db, REGION, "sample").unwrap().unwrap();
    assert_eq!(r.generation, 3);
    assert_eq!(
        clusters::status(&r.document, T + Duration::seconds(9)).unwrap(),
        "available"
    );
    let mut stmt = db
        .prepare("SELECT at_ms FROM aws_rds_events ORDER BY at_ms")
        .unwrap();
    let times = stmt
        .query_map([], |r| r.get::<_, i64>(0))
        .unwrap()
        .collect::<rusqlite::Result<Vec<_>>>()
        .unwrap();
    assert_eq!(times, [6000, 9000]);
}

#[test]
fn final_snapshot_authority_precedes_mutation() {
    let db = db();
    put(&db, &row("docdb"));
    let mut policy = Access {
        deny: 4,
        ..Default::default()
    };
    assert!(call(&db, "DeleteDBCluster", &mut policy, 4, true).is_err());
    assert_eq!(
        policy.seen,
        [
            ("rds:DeleteDBCluster".into(), CLUSTER.into()),
            ("rds:DeleteDBCluster".into(), SNAPSHOT.into()),
            ("rds:CreateDBClusterSnapshot".into(), CLUSTER.into()),
            ("rds:CreateDBClusterSnapshot".into(), SNAPSHOT.into()),
        ]
    );
    assert_eq!(
        clusters::cluster(&db, REGION, "sample")
            .unwrap()
            .unwrap()
            .generation,
        1
    );
    assert!(
        read::list(&db, "rds", REGION, "dbClusterSnapshot", "")
            .unwrap()
            .is_empty()
    );
    assert_eq!(
        status(call(&db, "DeleteDBCluster", &mut policy, 4, true).unwrap()),
        Raw::String("deleting".into())
    );
    assert!(clusters::cluster(&db, REGION, "sample").unwrap().is_none());
    let snap = read::find(&db, "rds", REGION, "dbClusterSnapshot", "", "final").unwrap();
    assert_eq!(
        code(snapshot_guard(&snap, T + Duration::seconds(6))),
        "InvalidDBClusterSnapshotStateFault"
    );
    snapshot_guard(&snap, T + Duration::seconds(7)).unwrap();
}

#[test]
fn same_engine_members_block_cluster_deletion() {
    for engine in ["docdb", "neptune", "aurora-mysql"] {
        let db = db();
        put(&db, &row(engine));
        member(&db, engine);
        assert_eq!(
            code(call(
                &db,
                "DeleteDBCluster",
                &mut Access::default(),
                5,
                false
            )),
            "InvalidDBClusterStateFault"
        );
        assert!(clusters::cluster(&db, REGION, "sample").unwrap().is_some());
    }
}

#[test]
fn aurora_snapshot_and_data_are_atomic_with_the_delete() {
    let db = db();
    put(&db, &row("aurora-mysql"));
    db.execute_batch(
        "INSERT INTO aws_aurora_sql_tables VALUES(10,'t','[]',2);
        INSERT INTO aws_aurora_sql_rows VALUES(10,'t',1,'original');
        CREATE TEMP TRIGGER refuse_delete BEFORE DELETE ON aws_catalog_resources
        BEGIN SELECT RAISE(ABORT,'rollback'); END;",
    )
    .unwrap();
    let mut policy = Access::default();
    assert!(call(&db, "DeleteDBCluster", &mut policy, 5, true).is_err());
    let data = |seq: i64| {
        db.query_row(
            "SELECT data FROM aws_aurora_sql_rows WHERE cluster_seq=?",
            [seq],
            |r| r.get::<_, String>(0),
        )
    };
    assert_eq!(data(10).unwrap(), "original");
    assert!(clusters::cluster(&db, REGION, "sample").unwrap().is_some());
    assert!(
        read::list(&db, "rds", REGION, "dbClusterSnapshot", "")
            .unwrap()
            .is_empty()
    );
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_rds_events", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
    db.execute_batch("DROP TRIGGER refuse_delete").unwrap();
    call(&db, "DeleteDBCluster", &mut policy, 5, true).unwrap();
    let snap = read::find(&db, "rds", REGION, "dbClusterSnapshot", "", "final").unwrap();
    assert_eq!(data(snap.seq).unwrap(), "original");
    assert!(matches!(
        data(10),
        Err(rusqlite::Error::QueryReturnedNoRows)
    ));
    assert_eq!(
        code(snapshot_guard(&snap, T + Duration::seconds(7))),
        "InvalidDBClusterSnapshotStateFault"
    );
    snapshot_guard(&snap, T + Duration::seconds(8)).unwrap();
}

#[test]
fn aurora_skip_allows_deletion_while_creating() {
    let db = db();
    put(&db, &row("aurora-mysql"));
    let mut policy = Access::default();
    assert_eq!(
        code(call(&db, "DeleteDBCluster", &mut policy, 1, true)),
        "InvalidDBClusterStateFault"
    );
    call(&db, "DeleteDBCluster", &mut policy, 1, false).unwrap();
    assert!(clusters::cluster(&db, REGION, "sample").unwrap().is_none());
}

#[test]
fn recreated_cluster_cannot_inherit_an_earlier_delete() {
    struct Replace<'a>(&'a Connection);
    impl Policy for Replace<'_> {
        fn decide(
            &mut self,
            _: &str,
            action: &str,
            resource: &str,
        ) -> std::result::Result<String, Failure> {
            if action == "rds:DeleteDBCluster" && resource == SNAPSHOT {
                self.0
                    .execute("DELETE FROM aws_catalog_resources WHERE arn=?", [CLUSTER])
                    .unwrap();
                let mut next = row("docdb");
                next.seq = 20;
                put(self.0, &next);
            }
            Ok("allowed".into())
        }
    }
    let db = db();
    put(&db, &row("docdb"));
    assert_eq!(
        code(call(&db, "DeleteDBCluster", &mut Replace(&db), 5, true)),
        "DBClusterNotFoundFault"
    );
    assert_eq!(
        clusters::cluster(&db, REGION, "sample")
            .unwrap()
            .unwrap()
            .seq,
        20
    );
    assert!(
        read::list(&db, "rds", REGION, "dbClusterSnapshot", "")
            .unwrap()
            .is_empty()
    );
}
#[test]
fn protected_cluster_reports_protection_before_members() {
    for engine in ["aurora-mysql", "docdb"] {
        let db = db();
        let mut cluster = row(engine);
        cluster
            .document
            .insert("DeletionProtection".into(), Raw::Bool(true));
        put(&db, &cluster);
        member(&db, engine);
        assert!(matches!(
            call(&db, "DeleteDBCluster", &mut Access::default(), 4, false),
            Err(Error::Store(crate::store::Error::Modeled(
                _,
                "InvalidParameterCombination"
            )))
        ));
    }
}
