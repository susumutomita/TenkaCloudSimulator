use super::*;
use std::{
    sync::atomic::{AtomicU8, Ordering::Relaxed},
    time::Duration,
};
use tenka_sim_core::{
    Task,
    policy::{ADMINISTRATOR, Identities},
};

#[derive(Default)]
struct Clock(AtomicU8);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
        b.fill(self.0.fetch_add(1, Relaxed));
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
use super::super::{compile, records, store};
use serde_json::json;
use std::collections::BTreeMap;
const REGION: &str = "us-west-2";

fn group(zone: &str) -> BTreeMap<String, String> {
    let body = json!({"Resources":{
 "Vpc":{"Type":"AWS::EC2::VPC","Properties":{"CidrBlock":"10.99.0.0/16"}},
 "First":{"Type":"AWS::EC2::Subnet","Properties":{"VpcId":{"Ref":"Vpc"},"AvailabilityZone":"us-west-2a","CidrBlock":"10.99.1.0/24"}},
 "Second":{"Type":"AWS::EC2::Subnet","Properties":{"VpcId":{"Ref":"Vpc"},"AvailabilityZone":zone,"CidrBlock":"10.99.2.0/24"}},
 "Group":{"Type":"AWS::RDS::DBSubnetGroup","Properties":{"DBSubnetGroupDescription":"two zones","SubnetIds":[{"Ref":"Second"},{"Ref":"First"}]}}
 },"Outputs":{"RefGroup":{"Value":{"Ref":"Group"}}}});
    BTreeMap::from([
        ("StackName".into(), "Demo".into()),
        ("TemplateBody".into(), body.to_string()),
    ])
}

#[test]
fn group_is_owned_and_removed_in_the_network_transaction() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    db.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])?;
    let host = Clock::default();
    {
        let tx = db.transaction()?;
        let admin = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
        let err =
            compile::create(&tx, &host, None, &admin, REGION, &group("us-west-2a")).unwrap_err();
        assert_eq!(
            err.1,
            "A DB subnet group needs subnets in at least two Availability Zones."
        );
        tx.rollback()?;
    }
    let tx = db.transaction()?;
    let admin = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
    assert!(records::load(&tx, REGION, "")?.is_empty());
    let form = group("us-west-2b");
    compile::create(&tx, &host, None, &admin, REGION, &form)?;
    let rec = records::load(&tx, REGION, "Demo")?.remove(0);
    let group = rec
        .resources
        .iter()
        .find(|r| r.logical_id == "Group")
        .unwrap();
    assert_eq!(rec.outputs["RefGroup"], group.physical_id);
    assert_eq!(remaining(&tx, &rec, group)?, 1);
    assert_eq!(
        stack::subnets(&tx, REGION, &group.physical_id)
            .unwrap()
            .len(),
        2
    );
    store::delete(&tx, &host, &admin, REGION, &form)?;
    assert_eq!(remaining(&tx, &rec, group)?, 0);
    assert!(records::load(&tx, REGION, "")?.is_empty());
    Ok(())
}
