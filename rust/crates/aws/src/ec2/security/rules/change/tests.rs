use super::*;
use std::{cell::Cell, time::Duration};
use tenka_sim_core::Task;

#[derive(Default)]
struct Clock(Cell<u8>);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
        let n = self.0.get();
        self.0.set(n + 1);
        b.fill(n);
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
}
const REGION: &str = "us-east-1";
const GROUP: &str = "sg-01234567";
const PEER: &str = "sg-12345678";
const PREFIX: &str = "pl-01234567";

fn fixture() -> rusqlite::Connection {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    tx.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])
        .unwrap();
    let vpc = store::create(
        &tx,
        &Clock::default(),
        REGION,
        "10.0.0.0/16",
        BTreeMap::new(),
        false,
    )
    .unwrap();
    for (id, name) in [(GROUP, "first"), (PEER, "second")] {
        let group = store::Network::security(
            id.into(),
            REGION.into(),
            vpc.id.clone(),
            "example".into(),
            BTreeMap::new(),
        );
        storage::create(&tx, &group, name).unwrap();
    }
    tx.commit().unwrap();
    db
}
fn allow(sources: &[&str]) -> Query {
    Query {
        action: "AuthorizeSecurityGroupIngress".into(),
        group: GROUP.into(),
        tags: BTreeMap::from([("Name".into(), "dev & test".into())]),
        rules: sources
            .iter()
            .map(|&peer| Permission {
                protocol: "tcp".into(),
                from: 443,
                to: 443,
                source: peer.into(),
                description: "web & test".into(),
                ..Default::default()
            })
            .collect(),
        ..Default::default()
    }
}
#[test]
fn saved_rules_keep_tags_separate_and_unpin_only_after_revoke() {
    let mut db = fixture();
    let tx = db.transaction().unwrap();
    let host = Clock::default();
    let mut q = allow(&[PEER, GROUP]);
    let made = change(&tx, &host, REGION, &q).unwrap();
    assert_eq!(
        made[0]["Tags"],
        json!([{"Key":"Name","Value":"dev & test"}])
    );
    let (raw, tags): (String, String) = tx
        .query_row(
            "SELECT document,tags FROM aws_catalog_resources WHERE seq=1",
            [],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .unwrap();
    assert!(!raw.contains("\"Tags\""));
    assert!(raw.contains(r#""Description":"web \u0026 test""#));
    assert_eq!(tags, r#"{"Name":"dev \u0026 test"}"#);
    let references = || {
        tx.query_row("SELECT count(*) FROM aws_ec2_endpoint_refs", [], |r| {
            r.get::<_, i64>(0)
        })
        .unwrap()
    };
    assert_eq!(references(), 1);
    assert!(storage::delete(&tx, REGION, PEER).is_err());
    q.rules[0].description.clear();
    assert!(change(&tx, &host, REGION, &q).is_err());
    q.action = "RevokeSecurityGroupIngress".into();
    q.rules.truncate(1);
    let revoked = change(&tx, &host, REGION, &q).unwrap();
    assert_eq!(revoked[0]["ReferencedGroupId"], PEER);
    assert_eq!(revoked[0]["Description"], "web & test");
    assert_eq!(references(), 0);
    storage::delete(&tx, REGION, PEER).unwrap();
    q.ids
        .push(made[1]["SecurityGroupRuleId"].as_str().unwrap().into());
    q.rules.clear();
    q.action = "RevokeSecurityGroupEgress".into();
    assert!(change(&tx, &host, REGION, &q).is_err());
    q.action = "RevokeSecurityGroupIngress".into();
    change(&tx, &host, REGION, &q).unwrap();
    assert!(catalog::list(&tx, REGION, GROUP).unwrap().is_empty());
}
#[test]
fn counts_both_families_and_rolls_back_sequence_and_references() {
    let mut db = fixture();
    let host = Clock::default();
    let tx = db.transaction().unwrap();
    tx.execute(
        "INSERT INTO aws_catalog_resources VALUES('ec2',?,'prefixList','',?,'prefix','list',
         '{\"AddressFamily\":\"IPv6\",\"MaxEntries\":60}','{}',0,1)",
        [REGION, PREFIX],
    )
    .unwrap();
    change(&tx, &host, REGION, &allow(&[PREFIX, "192.0.2.0/24"])).unwrap();
    tx.commit().unwrap();
    {
        let tx = db.transaction().unwrap();
        assert!(change(&tx, &host, REGION, &allow(&[PEER])).is_err());
        tx.rollback().unwrap();
    }
    let tx = db.transaction().unwrap();
    let (seq, refs): (i64, i64) = tx
        .query_row(
            "SELECT next,(SELECT count(*) FROM aws_ec2_endpoint_refs) FROM aws_catalog_sequence",
            [],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .unwrap();
    assert_eq!((seq, refs), (3, 0));
    assert_eq!(catalog::list(&tx, REGION, GROUP).unwrap().len(), 2);
    let mut q = allow(&[PEER]);
    q.action = "AuthorizeSecurityGroupEgress".into();
    q.rules[0].egress = true;
    change(&tx, &host, REGION, &q).unwrap();
}
#[test]
fn stack_removes_duplicate_ingress_without_catalog_ids() {
    let mut db = fixture();
    let tx = db.transaction().unwrap();
    let group = "sg-22334455";
    let entry = json!({"Protocol":"tcp","FromPort":443,"ToPort":443,"CIDR":"192.0.2.0/24","Description":"first"});
    let mut saved = store::Network::security(
        group.into(),
        REGION.into(),
        "vpc-12345678".into(),
        "example".into(),
        BTreeMap::new(),
    );
    saved.stack_id = "example".into();
    saved.ingress = Some(vec![entry.clone(), entry]);
    store::write(&tx, &saved, true).unwrap();
    let mut q = allow(&["192.0.2.0/24"]);
    q.group = group.into();
    q.action = "RevokeSecurityGroupIngress".into();
    let host = Clock::default();
    q.dry = true;
    assert!(change(&tx, &host, REGION, &q).unwrap().is_empty());
    assert_eq!(store::load(&tx, REGION, group).unwrap(), saved);
    assert_eq!(host.0.get(), 0);
    q.dry = false;
    let result = change(&tx, &host, REGION, &q).unwrap();
    assert!(result[0].get("SecurityGroupRuleId").is_none());
    assert_eq!(result[0]["Description"], "first");
    let group = store::load(&tx, REGION, group).unwrap();
    assert_eq!(group.revision, 2);
    assert_eq!(group.ingress, Some(Vec::new()));
}
