use super::*;
use crate::{
    authorize::{Checks, Policy},
    dispatch::Context,
    generate::Environment,
    raw::json_object,
    store::testing::db,
    value::Failure,
};
use time::{Duration, OffsetDateTime};
const REGION: &str = "us-east-1";
const ACCOUNT: &str = "000000000000";
const CREATE: &str = r#"{"ClusterName":"Demo","NodeType":"db.t4g.small","ACLName":"open-access","AutoMinorVersionUpgrade":false,"SnapshotRetentionLimit":0,"SecurityGroupIds":["sg-test"]}"#;
const NAMED: &str = r#"{"ClusterName":"DEMO"}"#;

#[derive(Default)]
struct Decisions {
    seen: Vec<String>,
    deny: usize,
}
impl Policy for Decisions {
    fn decide(
        &mut self,
        _: &str,
        action: &str,
        resource: &str,
    ) -> std::result::Result<String, Failure> {
        let prefix = "arn:aws:memorydb:us-east-1:000000000000:";
        self.seen.push(format!(
            "{action} {}",
            resource.strip_prefix(prefix).unwrap()
        ));
        Ok(if self.seen.len() == self.deny {
            "implicitDeny"
        } else {
            "allowed"
        }
        .into())
    }
}
fn input(json: &str) -> Fields {
    json_object(json.as_bytes()).unwrap()
}
fn request(
    db: &Connection,
    op: &str,
    json: &str,
    ms: i64,
    policy: &mut Decisions,
) -> Result<Fields> {
    let service = crate::load("memorydb").unwrap();
    let crate::Route::Declared { spec, .. } = service.route(op) else {
        panic!("missing operation")
    };
    let call = Context {
        service: &service,
        name: op,
        spec,
        request: &http::Request::new(vec![]),
        principal: "team",
        endpoint: REGION,
        region: REGION.into(),
        caller_region: REGION.into(),
        request_id: "local",
    };
    let fields = input(json);
    let mut auth = Checks::new(&call, &fields, ACCOUNT, policy);
    let mut env = Environment {
        region: REGION,
        account: ACCOUNT,
        principal: "team",
        now: OffsetDateTime::UNIX_EPOCH + Duration::milliseconds(ms),
        entropy: &mut |_: &mut [u8]| panic!("unexpected entropy"),
    };
    run(&mut Lookup {
        rds: Default::default(),
        db,
        call: &call,
        input: &fields,
        env: &mut env,
        auth: &mut auth,
        owner: None,
        ancestor: None,
    })
}
fn ask(db: &Connection, op: &str, json: &str, ms: i64) -> Result<Fields> {
    request(db, op, json, ms, &mut Decisions::default())
}
fn code<T>(result: Result<T>) -> String {
    let Err(Error::Modeled(f)) = result else {
        panic!("expected modeled failure")
    };
    f.code.unwrap()
}
fn field<'a>(out: &'a Fields, key: &str) -> &'a str {
    let item = match out.get("Clusters") {
        Some(Raw::Array(a)) => &a[0],
        _ => &out["Cluster"],
    };
    let Raw::Object(doc) = item else { panic!() };
    text(doc, key)
}
fn current(db: &Connection) -> Row {
    read::find_by(db, "memorydb", REGION, "cluster", "", "demo", "name").unwrap()
}

#[test]
fn lifecycle_defaults_noop_and_deletion_during_transition() {
    let db = db();
    let out = ask(&db, "CreateCluster", CREATE, 120).unwrap();
    assert_eq!(field(&out, "Status"), "creating");
    assert_eq!(field(&out, "Name"), "demo");
    assert_eq!(field(&out, "DataTiering"), "false");
    let created = current(&db);
    assert_eq!(
        created.document,
        input(
            r#"{"Phase":"creating","Since":120,"NumShards":1,"NumReplicasPerShard":1,"Engine":"valkey","EngineVersion":"7.2","NodeType":"db.t4g.small","NetworkType":"ipv4","ACLName":"open-access","TLSEnabled":true,"AutoMinorVersionUpgrade":false,"SnapshotRetentionLimit":0,"SecurityGroupIds":["sg-test"]}"#
        )
    );
    assert_eq!(
        code(ask(&db, "CreateCluster", CREATE, 121)),
        "ClusterAlreadyExistsFault"
    );
    assert_eq!(
        field(
            &ask(&db, "DescribeClusters", NAMED, 2119).unwrap(),
            "Status"
        ),
        "creating"
    );
    assert_eq!(
        code(ask(&db, "UpdateCluster", NAMED, 2119)),
        "InvalidClusterStateFault"
    );
    let out = ask(
        &db,
        "UpdateCluster",
        r#"{"ClusterName":"Demo","ReplicaConfiguration":{},"ShardConfiguration":{"ShardCount":1}}"#,
        2120,
    )
    .unwrap();
    assert_eq!(field(&out, "Status"), "available");
    assert_eq!(current(&db), created);
    let change = r#"{"ClusterName":"Demo","Description":"changed","ReplicaConfiguration":{"ReplicaCount":0},"SecurityGroupIds":[]}"#;
    let out = ask(&db, "UpdateCluster", change, 2121).unwrap();
    assert_eq!(field(&out, "Status"), "updating");
    assert_eq!(current(&db).generation, 2);
    assert!(!current(&db).document.contains_key("SecurityGroupIds"));
    assert_eq!(of(&current(&db)).unwrap().nodes(), 1);
    db.execute("INSERT INTO aws_catalog_redis(owner,db,key,kind,value,size) VALUES(?,0,x'01','string',x'02',2)",[created.seq]).unwrap();
    assert_eq!(
        code(ask(
            &db,
            "DeleteCluster",
            r#"{"ClusterName":"Demo","FinalSnapshotName":"snap"}"#,
            2122
        )),
        "InvalidParameterValueException"
    );
    let out = ask(&db, "DeleteCluster", NAMED, 2122).unwrap();
    assert_eq!(field(&out, "Status"), "deleting");
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_catalog_redis", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
    assert_eq!(
        code(ask(&db, "DescribeClusters", NAMED, 2123)),
        "ClusterNotFoundFault"
    );
}

#[test]
fn authorize_dependencies_and_tagging_before_existence_checks() {
    let db = db();
    let json = r#"{"ClusterName":"Demo","ACLName":"readers","NodeType":"db.r7g.large","ParameterGroupName":"pg","SubnetGroupName":"sn","Tags":[{"Key":"team","Value":"local"}]}"#;
    let mut policy = Decisions {
        deny: 4,
        ..Default::default()
    };
    let Err(Error::Modeled(f)) = request(&db, "CreateCluster", json, 0, &mut policy) else {
        panic!()
    };
    assert_eq!(f.fault.kind, "denied");
    assert_eq!(
        policy.seen,
        [
            "memorydb:CreateCluster acl/readers",
            "memorydb:CreateCluster parametergroup/pg",
            "memorydb:CreateCluster subnetgroup/sn",
            "memorydb:TagResource cluster/demo"
        ]
    );
    assert_eq!(code(ask(&db, "CreateCluster", json, 0)), "ACLNotFoundFault");
    let seed = |kind: &str, name: &str, doc: &str| {
        let tx = db.unchecked_transaction().unwrap();
        let r = Row {
            service: "memorydb".into(),
            region: REGION.into(),
            kind: kind.into(),
            name: name.into(),
            id: name.into(),
            arn: format!("{kind}/{name}"),
            document: input(doc),
            seq: write::next_seq(&tx).unwrap(),
            ..Default::default()
        };
        write::insert_row(&tx, &r).unwrap();
        tx.commit().unwrap();
    };
    seed(
        "acl",
        "readers",
        r#"{"Phase":"creating","Since":0,"UserNames":[]}"#,
    );
    assert_eq!(
        code(ask(&db, "CreateCluster", json, 1999)),
        "InvalidACLStateFault"
    );
    assert_eq!(
        code(ask(&db, "CreateCluster", json, 2000)),
        "ParameterGroupNotFoundFault"
    );
    seed("parameterGroup", "pg", r#"{"Family":"memorydb_valkey7"}"#);
    assert_eq!(
        code(ask(&db, "CreateCluster", json, 2000)),
        "SubnetGroupNotFoundFault"
    );
    seed("subnetGroup", "sn", "{}");
    ask(&db, "CreateCluster", json, 2000).unwrap();
    let saved = current(&db);
    assert_eq!(saved.seq, 4);
    assert_eq!(saved.tags["team"], "local");
    assert_eq!(
        code(ask(
            &db,
            "UpdateCluster",
            r#"{"ClusterName":"demo","ACLName":"absent"}"#,
            4000
        )),
        "ACLNotFoundFault"
    );
    assert_eq!(current(&db), saved);
}
#[test]
fn region_budget_and_sequence_pagination() {
    let db = db();
    for id in ["demo", "b", "a"] {
        let json = format!(
            r#"{{"ClusterName":"{id}","NodeType":"db.r6g.large","ACLName":"open-access","NumShards":15,"NumReplicasPerShard":5}}"#
        );
        ask(&db, "CreateCluster", &json, 0).unwrap();
    }
    let json = r#"{"ClusterName":"last","NodeType":"db.r7g.large","ACLName":"open-access","NumShards":31,"NumReplicasPerShard":0}"#;
    assert_eq!(
        code(ask(&db, "CreateCluster", json, 0)),
        "NodeQuotaForCustomerExceededFault"
    );
    ask(&db, "CreateCluster", &json.replace("31", "30"), 0).unwrap();
    assert_eq!(
        code(ask(
            &db,
            "UpdateCluster",
            r#"{"ClusterName":"last","ShardConfiguration":{"ShardCount":31}}"#,
            2000
        )),
        "NodeQuotaForCustomerExceededFault"
    );
    let page = ask(&db, "DescribeClusters", r#"{"MaxResults":1}"#, 2000).unwrap();
    assert_eq!(field(&page, "Name"), "demo");
    let next = text(&page, "NextToken");
    assert!(!next.is_empty());
    let json = format!(r#"{{"NextToken":"{next}"}}"#);
    let page = ask(&db, "DescribeClusters", &json, 2000).unwrap();
    assert_eq!(field(&page, "Name"), "b");
    assert!(!page.contains_key("NextToken"));
    assert_eq!(
        code(ask(
            &db,
            "DescribeClusters",
            r#"{"ShowShardDetails":true}"#,
            2000
        )),
        "InvalidParameterValueException"
    );
}

#[test]
fn defaults_upgrades_tiering_shape_and_clock_windows() {
    let mut v = input(CREATE);
    v.insert("EngineVersion".into(), Raw::String("7.0".into()));
    let c = Cluster::create(&v).unwrap();
    assert_eq!(c.engine, "redis");
    assert!(c.updated(&input(r#"{"EngineVersion":"6.2"}"#)).is_err());
    assert!(
        c.updated(&input(r#"{"Engine":"valkey","EngineVersion":"7.2"}"#))
            .is_ok()
    );
    assert!(
        c.updated(&input(r#"{"NodeType":"db.r6gd.xlarge"}"#))
            .is_err()
    );
    assert!(c.updated(&input(r#"{"IpDiscovery":"ipv6"}"#)).is_err());
    assert_eq!(
        code(c.updated(&input(r#"{"ShardConfiguration":{"ShardCount":46}}"#))),
        "NodeQuotaForClusterExceededFault"
    );
    v.insert("NodeType".into(), Raw::String("db.r6gd.xlarge".into()));
    assert!(Cluster::create(&v).is_err());
    v.insert("DataTiering".into(), Raw::Bool(true));
    assert!(Cluster::create(&v).is_ok());
    v.insert("TLSEnabled".into(), Raw::Bool(false));
    v.insert("ACLName".into(), Raw::String("private".into()));
    assert!(Cluster::create(&v).is_err());
    assert!(validate::window("sat:23:40-sun:00:40").is_ok());
    for bad in [
        "sat:23:40-sun:00:39",
        "sun:00:00-sun:00:00",
        "sun:24:00-mon:01:00",
        "mon:00:10-Tue:12:12",
    ] {
        assert!(validate::window(bad).is_err());
    }
}

#[test]
fn damaged_cluster_stops_listing_without_partial_results() {
    let db = db();
    ask(&db, "CreateCluster", CREATE, 0).unwrap();
    let mut r = current(&db);
    r.document
        .insert("TLSEnabled".into(), Raw::String("true".into()));
    let tx = db.unchecked_transaction().unwrap();
    write::update_row(&tx, &r).unwrap();
    tx.commit().unwrap();
    assert!(matches!(
        ask(&db, "DescribeClusters", "{}", 0),
        Err(Error::Store(store::Error::Invalid(_)))
    ));
}
