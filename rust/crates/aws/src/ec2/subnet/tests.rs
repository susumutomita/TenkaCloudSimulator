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
const REGION: &str = "us-east-1";

#[test]
fn query_admission() {
    let mut fields = BTreeMap::from([
        ("VpcId".into(), vec!["vpc-123456789".into()]),
        ("CidrBlock".into(), vec!["10.20.3.7/24".into()]),
    ]);
    assert_eq!(parse(CREATE, &fields).unwrap().cidr, "10.20.3.0/24");
    fields.insert("DryRun".into(), vec!["true".into()]);
    assert!(parse(CREATE, &fields).unwrap().dry_run);
    fields.insert("AvailabilityZone".into(), vec![String::new()]);
    assert_eq!(
        parse(CREATE, &fields).unwrap_err().code,
        "UnsupportedOperation"
    );
    let mut fields = BTreeMap::from([
        ("SubnetId".into(), vec!["subnet-12345678".into()]),
        ("MapPublicIpOnLaunch.Value".into(), vec!["false".into()]),
        ("DryRun".into(), vec!["false".into()]),
    ]);
    assert_eq!(parse(MODIFY, &fields).unwrap().public, Some(false));
    fields.insert("DryRun".into(), vec!["true".into()]);
    assert_eq!(
        parse(MODIFY, &fields).unwrap_err().code,
        "UnsupportedOperation"
    );
    fields.remove("DryRun");
    fields.insert("SubnetId".into(), vec!["subnet-123456789".into()]);
    assert_eq!(
        parse(MODIFY, &fields).unwrap_err().code,
        "InvalidSubnetID.Malformed"
    );
}

#[test]
fn default_acl_ipv6_and_idempotent_setting() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    let host = Clock::default();
    let policy = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
    let v = store::create(&tx, &host, REGION, "10.1.0.0/16", BTreeMap::new(), true)?;
    let create = || Mutation {
        action: CREATE.into(),
        vpc: v.id.clone(),
        cidr: "10.1.2.0/24".into(),
        ipv6: "2001:db8:101:1ab::1/64".into(),
        ..Mutation::default()
    };
    create().authorize(REGION, &policy)?;
    let xml = create().apply(&tx, &host, REGION, &policy)?;
    let id = "subnet-03030303030303030";
    assert!(xml.contains(&format!("<subnetId>{id}</subnetId>")));
    assert!(xml.contains("<availabilityZoneId>use1-az1</availabilityZoneId>"));
    assert!(xml.contains("<ipv6CidrBlock>2001:db8:101:1ab::/64</ipv6CidrBlock>"));
    let binding: String = tx.query_row(
        "SELECT association_id
             FROM aws_ec2_native_acl_associations
             WHERE subnet_id=? AND generation=1",
        [id],
        |row| row.get(0),
    )?;
    assert_eq!(binding, "aclassoc-12e33a4a688c2eea6");
    assert_eq!(
        create()
            .apply(&tx, &host, REGION, &policy)
            .unwrap_err()
            .code,
        "InvalidSubnet.Conflict"
    );
    for _ in 0..2 {
        modify(&tx, store::load(&tx, REGION, id)?, true)?;
        assert_eq!(store::load(&tx, REGION, id)?.revision, 2);
    }
    let rows = describe(&tx, REGION)?;
    assert_eq!(rows.len(), 1);
    assert!(list(&rows, "").contains("<mapPublicIpOnLaunch>true</mapPublicIpOnLaunch>"));
    let row = store::load(&tx, REGION, id)?;
    remove(&tx, &row)?;
    acl::absent(&tx, &row)?;
    assert!(describe(&tx, REGION)?.is_empty());
    store::delete(&tx, REGION, &v.id)?;
    Ok(())
}

#[test]
fn ipv6_failure_rolls_back_subnet_and_acl() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let host = Clock::default();
    let tx = db.transaction()?;
    let v = store::create(&tx, &host, REGION, "10.2.0.0/16", BTreeMap::new(), false)?;
    tx.commit()?;
    let tx = db.transaction()?;
    let policy = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
    let q = Mutation {
        action: CREATE.into(),
        vpc: v.id.clone(),
        cidr: "10.2.1.0/24".into(),
        ipv6: "2001:db8::/64".into(),
        ..Mutation::default()
    };
    assert_eq!(
        q.apply(&tx, &host, REGION, &policy).unwrap_err().code,
        "InvalidSubnet.Range"
    );
    assert_eq!(describe(&tx, REGION)?.len(), 1);
    tx.rollback()?;
    let tx = db.transaction()?;
    assert!(describe(&tx, REGION)?.is_empty());
    assert_eq!(
        tx.query_row(
            "SELECT count(*) FROM aws_ec2_native_acl_associations",
            [],
            |r| r.get::<_, i64>(0)
        )?,
        0
    );
    Ok(())
}
