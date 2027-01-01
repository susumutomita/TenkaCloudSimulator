use super::*;
use crate::{
    authorize::{Checks, Policy},
    dispatch::Context,
    generate::Environment,
    project::{Hooks, View},
    raw::json_object,
    store::testing::db,
};
use rusqlite::Connection;
use time::{Duration, OffsetDateTime};

const CLUSTER: &str = "arn:aws:elasticache:us-east-1:000000000000:cluster:demo";
const GROUP: &str = "arn:aws:elasticache:us-east-1:000000000000:replicationgroup:demo";
const SNAP: &str = "arn:aws:elasticache:us-east-1:000000000000:snapshot:copy";
const REGION: &str = "us-east-1";
const ACCOUNT: &str = "000000000000";
const CREATE: &[u8] =
    br#"{"CacheClusterId":"demo","SnapshotName":"copy","Tags":[{"Key":"class","Value":"lab"}]}"#;
const FINAL: &[u8] = br#"{"CacheClusterId":"demo","FinalSnapshotIdentifier":"copy"}"#;

fn now() -> OffsetDateTime {
    OffsetDateTime::UNIX_EPOCH + Duration::milliseconds(3210)
}

#[derive(Default)]
struct Decisions {
    seen: Vec<(String, String)>,
    deny: usize,
}
impl Policy for Decisions {
    fn decide(
        &mut self,
        _: &str,
        action: &str,
        resource: &str,
    ) -> std::result::Result<String, Failure> {
        self.seen.push((action.into(), resource.into()));
        Ok(if self.seen.len() == self.deny {
            "implicitDeny"
        } else {
            "allowed"
        }
        .into())
    }
}
struct Views;
impl Hooks for Views {
    fn decorate(
        &mut self,
        view: View,
        call: &Context<'_>,
        _: &Value,
        row: &Row,
        _: &str,
        doc: &mut Fields,
    ) -> std::result::Result<(), Failure> {
        assert_eq!(view, View::ElastiCache);
        lifecycle::view(
            &row.kind,
            row,
            doc,
            now(),
            call.spec["Kind"] == "delete",
            false,
            &|_| None,
        )
    }
}
fn run(db: &Connection, name: &str, input: &[u8], policy: &mut Decisions) -> Result<Fields> {
    let service = crate::load("elasticache").unwrap();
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
        request_id: "local",
    };
    let input = json_object(input).unwrap();
    let mut checks = Checks::new(&call, &input, ACCOUNT, policy);
    let mut env = Environment {
        region: REGION,
        account: ACCOUNT,
        principal: "team",
        now: now(),
        entropy: &mut |_: &mut [u8]| panic!("unexpected entropy"),
    };
    let mut q = Lookup {
        rds: Default::default(),
        db,
        call: &call,
        input: &input,
        env: &mut env,
        auth: &mut checks,
        owner: None,
        ancestor: None,
    };
    let mut projection = Projection {
        call: &call,
        hooks: &mut Views,
    };
    if name == "CreateSnapshot" {
        create(&mut q, &mut projection)
    } else {
        delete(&mut q, &mut projection)
    }
}

fn setup(group: bool) -> Connection {
    let db = db();
    let tx = db.unchecked_transaction().unwrap();
    let (kind, arn, document) = if group {
        (
            "replicationGroup",
            GROUP,
            json_object(
                br#"{
            "ReplicationGroupId":"demo","ReplicationGroupCreateTime":"1970-01-01T00:00:00Z",
            "Description":"group","EngineVersion":"7.1","AutomaticFailover":"enabled",
            "DataTiering":"disabled","NumCacheNodes":2
        }"#,
            )
            .unwrap(),
        )
    } else {
        (
            "cacheCluster",
            CLUSTER,
            json_object(
                br#"{
            "CacheClusterId":"demo","CacheClusterCreateTime":"1970-01-01T00:00:00Z",
            "Engine":"valkey","EngineVersion":"7.1","NumCacheNodes":1,"Port":6379,
            "CacheParameterGroup":{"CacheParameterGroupName":"sample"},
            "NotificationConfiguration":{"TopicArn":"local-topic"}
        }"#,
            )
            .unwrap(),
        )
    };
    let row = Row {
        seq: write::next_seq(&tx).unwrap(),
        service: "elasticache".into(),
        region: REGION.into(),
        kind: kind.into(),
        id: "demo".into(),
        name: "demo".into(),
        arn: arn.into(),
        document,
        tags: BTreeMap::from([("original".into(), "value".into())]),
        ..Row::default()
    };
    write::insert_row(&tx, &row).unwrap();
    tx.execute("INSERT INTO aws_catalog_redis(owner,db,key,kind,value,size) VALUES(?,0,x'01','string',x'02',2)",[row.seq]).unwrap();
    tx.commit().unwrap();
    db
}

fn keys(db: &Connection) -> i64 {
    db.query_row("SELECT count(*) FROM aws_catalog_redis", [], |r| r.get(0))
        .unwrap()
}
fn find(db: &Connection, arn: &str) -> Row {
    read::find_arn(db, "elasticache", arn).unwrap()
}

#[test]
fn manual_snapshot_stores_configuration_and_marks_source() {
    let db = setup(false);
    let mut policy = Decisions::default();
    let out = run(&db, "CreateSnapshot", CREATE, &mut policy).unwrap();
    assert_eq!(
        policy.seen,
        [
            ("elasticache:CreateSnapshot".to_owned(), CLUSTER.to_owned()),
            ("elasticache:CreateSnapshot".to_owned(), SNAP.to_owned()),
            ("elasticache:AddTagsToResource".to_owned(), SNAP.to_owned()),
        ]
    );
    let Raw::Object(doc) = &out["Snapshot"] else {
        panic!()
    };
    assert_eq!(doc["SnapshotStatus"], string("creating"));
    assert!(!doc.contains_key(SINCE));
    let copy = find(&db, SNAP);
    assert_eq!(copy.tags, BTreeMap::from([("class".into(), "lab".into())]));
    assert_eq!(copy.document["CacheParameterGroupName"], string("sample"));
    assert_eq!(copy.document["TopicArn"], string("local-topic"));
    assert_eq!(copy.document["EngineVersion"], string("7.1"));
    assert_eq!(copy.document["SnapshotSource"], string("manual"));
    assert!(!copy.document.contains_key("Port"));
    assert_eq!(copy.document[SINCE], string("1970-01-01T00:00:03.21Z"));
    let original = find(&db, CLUSTER);
    assert_eq!(original.document[TRANSITION], string("snapshotting"));
    assert_eq!(original.generation, 2);
    assert_eq!(keys(&db), 1);
    let Err(Error::Modeled(f)) = run(&db, "CreateSnapshot", CREATE, &mut policy) else {
        panic!()
    };
    assert_eq!(f.code.as_deref(), Some("InvalidCacheClusterStateFault"));
}

#[test]
fn final_snapshot_outlives_group_without_copying_keys_or_tags() {
    let db = setup(true);
    let mut policy = Decisions::default();
    let out = run(
        &db,
        "DeleteReplicationGroup",
        br#"{"ReplicationGroupId":"demo","FinalSnapshotIdentifier":"copy"}"#,
        &mut policy,
    )
    .unwrap();
    assert_eq!(
        policy.seen,
        [
            (
                "elasticache:DeleteReplicationGroup".to_owned(),
                GROUP.to_owned()
            ),
            (
                "elasticache:DeleteReplicationGroup".to_owned(),
                SNAP.to_owned()
            ),
            ("elasticache:CreateSnapshot".to_owned(), GROUP.to_owned()),
            ("elasticache:CreateSnapshot".to_owned(), SNAP.to_owned()),
        ]
    );
    let Raw::Object(doc) = &out["ReplicationGroup"] else {
        panic!()
    };
    assert_eq!(doc["Status"], string("deleting"));
    let copy = find(&db, SNAP);
    assert!(copy.tags.is_empty());
    assert_eq!(
        copy.document["ReplicationGroupDescription"],
        string("group")
    );
    assert_eq!(copy.document["AutomaticFailover"], string("enabled"));
    assert_eq!(copy.document["DataTiering"], string("disabled"));
    assert!(!copy.document.contains_key("EngineVersion"));
    assert!(!copy.document.contains_key("NumCacheNodes"));
    assert!(
        read::list_kind(&db, "elasticache", "replicationGroup")
            .unwrap()
            .is_empty()
    );
    assert_eq!(keys(&db), 0);
}

#[test]
fn authorize_every_resource_before_reading_any_rows() {
    let db = db();
    for (action, input, n) in [
        ("CreateSnapshot", CREATE, 3),
        ("DeleteCacheCluster", FINAL, 4),
    ] {
        for deny in 1..=n {
            let mut policy = Decisions {
                deny,
                ..Decisions::default()
            };
            let Err(Error::Modeled(f)) = run(&db, action, input, &mut policy) else {
                panic!()
            };
            assert_eq!(f.fault.kind, "denied");
            assert_eq!(policy.seen.len(), deny);
        }
        let Err(Error::Modeled(f)) = run(&db, action, input, &mut Decisions::default()) else {
            panic!()
        };
        assert_eq!(f.code.as_deref(), Some("CacheClusterNotFoundFault"));
    }
}

#[test]
fn failed_source_mutation_rolls_back_snapshot_and_sequence() {
    let db = setup(false);
    let initial = find(&db, CLUSTER);
    db.execute_batch("CREATE TRIGGER stop_update BEFORE UPDATE ON aws_catalog_resources BEGIN SELECT RAISE(IGNORE); END;
                      CREATE TRIGGER stop_delete BEFORE DELETE ON aws_catalog_resources BEGIN SELECT RAISE(IGNORE); END;").unwrap();
    for (name, input) in [("CreateSnapshot", CREATE), ("DeleteCacheCluster", FINAL)] {
        assert!(matches!(
            run(&db, name, input, &mut Decisions::default()),
            Err(Error::Store(store::Error::Stale))
        ));
        assert_eq!(find(&db, CLUSTER), initial);
        assert!(
            read::list_kind(&db, "elasticache", "snapshot")
                .unwrap()
                .is_empty()
        );
        assert_eq!(keys(&db), 1);
        assert_eq!(
            db.query_row("SELECT next FROM aws_catalog_sequence", [], |r| r
                .get::<_, i64>(0))
                .unwrap(),
            2
        );
    }
}

#[test]
fn unsupported_engines_refuse_final_snapshot_but_permit_plain_delete() {
    for (name, kind, code) in [
        ("Engine", "memcached", "SnapshotFeatureNotSupportedFault"),
        ("Engine", "", "InvalidParameterValueException"),
        (
            "CacheNodeType",
            "cache.t1.micro",
            "SnapshotFeatureNotSupportedFault",
        ),
    ] {
        let db = setup(false);
        let mut original = find(&db, CLUSTER);
        original.document.insert(name.into(), string(kind));
        let tx = db.unchecked_transaction().unwrap();
        write::update_row(&tx, &original).unwrap();
        tx.commit().unwrap();
        let Err(Error::Modeled(f)) =
            run(&db, "DeleteCacheCluster", FINAL, &mut Decisions::default())
        else {
            panic!()
        };
        assert_eq!(f.code.as_deref(), Some(code));
        assert_eq!(keys(&db), 1);
        run(
            &db,
            "DeleteCacheCluster",
            br#"{"CacheClusterId":"demo"}"#,
            &mut Decisions::default(),
        )
        .unwrap();
        assert_eq!(keys(&db), 0);
    }
}
