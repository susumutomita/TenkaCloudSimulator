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

const REGION: &str = "us-east-1";
fn make(tx: &Transaction<'_>) -> Resource {
    create(
        tx,
        &Clock::default(),
        REGION,
        "10.0.0.0/16",
        BTreeMap::from([("team".into(), "<A>".into())]),
        true,
    )
    .unwrap()
}
#[test]
fn lifecycle_and_dns_counters() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let v = make(&tx);
    let id = &v.id;
    assert_eq!(id, "vpc-00000000000000000");
    assert_eq!(v.ipv6[0].1, "2001:db8:101:100::/56");
    let main = load(&tx, REGION, &v.main_route_table_id).unwrap();
    assert!(encode(&main).contains(r#""Ingress":null,"Tags":null,"Revision":1"#));
    assert!(encode(&v.row).contains(r#""Tags":{"team":"\u003cA\u003e"}"#));
    let items = describe(&tx, REGION).unwrap();
    assert_eq!(items.len(), 1);
    assert_eq!(items[0].tags["team"], "<A>");
    assert_eq!(items[0].ipv6, v.ipv6);
    assert_eq!(items[0].ipv4, v.ipv4);
    attribute(&tx, REGION, id, "enableDnsSupport", Some(false)).unwrap();
    attribute(&tx, REGION, id, "enableDnsSupport", Some(false)).unwrap();
    assert!(attribute(&tx, REGION, id, "enableDnsHostnames", Some(true)).is_err());
    assert!(!attribute(&tx, REGION, id, "enableDnsSupport", None).unwrap());
    let updated = load(&tx, REGION, id).unwrap();
    assert_eq!((updated.revision, updated.native_dns_updates), (2, 1));
    delete(&tx, REGION, id).unwrap();
    assert!(describe(&tx, REGION).unwrap().is_empty());
    for table in [
        "aws_ec2_network_resources",
        "aws_ec2_native_acl_defaults",
        "aws_ec2_cidr_blocks",
    ] {
        assert_eq!(
            tx.query_row(&format!("SELECT count(*) FROM {table}"), [], |r| r
                .get::<_, i64>(0))
                .unwrap(),
            0
        );
    }
}
#[test]
fn stack_claim_and_declaration_are_independent() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let v = make(&tx);
    let doc = serde_json::json!({"ID":"owner","Region":REGION,"Resources":[{"type":VPC,"physicalid":v.id}]});
    tx.execute(
        "INSERT INTO aws_cfn_stacks VALUES(?,'test','owner',?)",
        params![REGION, doc.to_string()],
    )
    .unwrap();
    assert!(describe(&tx, REGION).is_err());
    assert!(attribute(&tx, REGION, &v.id, "enableDnsSupport", Some(false)).is_err());
    tx.execute(
        "UPDATE aws_cfn_stacks SET document=json_remove(document,'$.Resources')",
        [],
    )
    .unwrap();
    tx.execute(
        "INSERT INTO aws_cfn_ownership VALUES(?,?,?,'owner')",
        params![format!("ec2-network:{REGION}"), VPC, v.id],
    )
    .unwrap();
    assert!(delete(&tx, REGION, &v.id).is_err());
    assert!(load(&tx, REGION, &v.id).unwrap().dns_support);
}
#[test]
fn suppressing_a_system_write_rolls_back_parent() {
    let mut db = crate::schema::test_db().unwrap();
    db.execute_batch("CREATE TRIGGER cancel BEFORE INSERT ON aws_ec2_native_acl_defaults BEGIN SELECT RAISE(IGNORE); END").unwrap();
    let tx = db.transaction().unwrap();
    assert!(
        create(
            &tx,
            &Clock::default(),
            REGION,
            "10.0.0.0/16",
            BTreeMap::new(),
            false
        )
        .is_err()
    );
    tx.rollback().unwrap();
    assert!(
        describe(&db.transaction().unwrap(), REGION)
            .unwrap()
            .is_empty()
    );
}
#[test]
fn stack_owned_vpc_can_be_observed_but_not_adopted() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let v = Network {
        id: "vpc-01234567".into(),
        kind: VPC.into(),
        region: REGION.into(),
        stack_id: "owner".into(),
        cidr: "10.0.0.0/16".into(),
        dns_support: true,
        revision: 1,
        ..Default::default()
    };
    write(&tx, &v, true).unwrap();
    let doc = serde_json::json!({"ID":"owner","Region":REGION,"Resources":[{"Type":VPC,"PhysicalID":v.id}]});
    tx.execute(
        "INSERT INTO aws_cfn_stacks VALUES(?,'test','owner',?)",
        params![REGION, doc.to_string()],
    )
    .unwrap();
    tx.execute(
        "INSERT INTO aws_cfn_ownership VALUES(?,?,?,'owner')",
        params![format!("ec2-network:{REGION}"), VPC, v.id],
    )
    .unwrap();
    assert_eq!(describe(&tx, REGION).unwrap()[0].stack_id, "owner");
    assert!(attribute(&tx, REGION, &v.id, "enableDnsSupport", None).unwrap());
    assert!(attribute(&tx, REGION, &v.id, "enableDnsSupport", Some(false)).is_err());
    assert!(delete(&tx, REGION, &v.id).is_err());
    assert_eq!(load(&tx, REGION, &v.id).unwrap(), v);
}
