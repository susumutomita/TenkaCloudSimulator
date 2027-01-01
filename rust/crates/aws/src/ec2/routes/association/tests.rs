use super::*;
use std::{
    sync::atomic::{AtomicU8, Ordering::Relaxed},
    time::Duration,
};
use tenka_sim_core::{
    Task,
    policy::{ADMINISTRATOR, Identities},
};
const REGION: &str = "us-east-1";
const SUBNET: &str = "subnet-12345678";
const DEST: &str = "rtb-11223344";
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
fn query(action: &str, fields: &[(&str, &str)]) -> Mutation {
    parse(
        action,
        &fields
            .iter()
            .map(|(k, v)| (k.to_string(), vec![v.to_string()]))
            .collect(),
    )
    .unwrap()
}
fn setup(tx: &Transaction<'_>, host: &Clock) -> Result<String> {
    let v = store::create(tx, host, REGION, "10.9.0.0/16", BTreeMap::new(), false)?;
    let mut table = store::load(tx, REGION, &v.main_route_table_id)?;
    table.id = DEST.into();
    store::write(tx, &table, true)?;
    let subnet = Network::subnet(
        SUBNET.into(),
        REGION.into(),
        v.id.clone(),
        "10.9.1.0/24".into(),
        "us-east-1a".into(),
    );
    store::write(tx, &subnet, true)?;
    persistence::associate(tx, host, REGION, &v.main_route_table_id, SUBNET)
}
#[test]
fn retry_dry_run_replace_and_remove() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    let host = Clock::default();
    let admin = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
    let old = setup(&tx, &host)?;
    let table = store::load(&tx, REGION, &old)?.route_table_id;
    let add = |target: &str| {
        query(ADD, &[("RouteTableId", target), ("SubnetId", SUBNET)])
            .apply(&tx, &host, REGION, &admin, true)
    };
    assert_eq!(add(&table)?, associated("associationId", &old));
    assert_eq!(add(DEST).unwrap_err().code, "Resource.AlreadyAssociated");
    let replace = |target: &str, dry: &str| {
        query(
            REPLACE,
            &[
                ("AssociationId", &old),
                ("RouteTableId", target),
                ("DryRun", dry),
            ],
        )
        .apply(&tx, &host, REGION, &admin, true)
    };
    let err = replace("rtb-00000000", "true").unwrap_err();
    assert_eq!((err.status, err.code.as_str()), (400, "DryRunOperation"));
    assert_eq!(inventory(&tx, REGION)?[0].id, old);
    let reply = replace(DEST, "false")?;
    let new = inventory(&tx, REGION)?.remove(0);
    assert_eq!(new.route_table_id, DEST);
    assert_eq!(reply, associated("newAssociationId", &new.id));
    let read = super::super::Query {
        subnets: vec![SUBNET.into()],
        ..Default::default()
    }
    .read(&tx, REGION, || panic!(), ["", "", ""])?;
    assert!(
        read.contains(&new.id) && read.contains("<main>false</main>") && !read.contains(&table)
    );
    let drop_id = |key: &str, reveal: bool| {
        query(DROP, &[("AssociationId", key)]).apply(&tx, &host, REGION, &admin, reveal)
    };
    assert_eq!(drop_id(&old, false).unwrap_err().status, 403);
    assert_eq!(
        drop_id(&old, true).unwrap_err().code,
        "InvalidAssociationID.NotFound"
    );
    assert_eq!(drop_id(&new.id, true)?, SUCCESS);
    assert!(inventory(&tx, REGION)?.is_empty());
    Ok(())
}
#[test]
fn replacement_rejects_side_effects_outside_pair() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let host = Clock::default();
    let tx = db.transaction()?;
    let old = setup(&tx, &host)?;
    tx.commit()?;
    let tx = db.transaction()?;
    tx.execute_batch(
        "CREATE TRIGGER extra_change AFTER DELETE ON aws_ec2_network_resources BEGIN
        UPDATE aws_ec2_network_resources SET document=document||' ' WHERE id='rtb-11223344'; END",
    )?;
    let row = store::load(&tx, REGION, &old)?;
    assert_eq!(
        persistence::replace(&tx, &host, &row, DEST)
            .unwrap_err()
            .status,
        500
    );
    tx.rollback()?;
    let tx = db.transaction()?;
    assert_eq!(inventory(&tx, REGION)?[0].id, old);
    Ok(())
}

#[test]
fn gateway_requires_attachment_and_an_eligible_table() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    let host = Clock::default();
    let policy = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
    let vpc = store::create(&tx, &host, REGION, "10.4.0.0/16", BTreeMap::new(), false)?;
    let mut table = store::load(&tx, REGION, &vpc.main_route_table_id)?;
    table.id = DEST.into();
    store::write(&tx, &table, true)?;
    let gateway = "igw-12345678";
    let add = |table: &str| {
        query(ADD, &[("RouteTableId", table), ("GatewayId", gateway)])
            .apply(&tx, &host, REGION, &policy, true)
    };
    assert_eq!(
        add(DEST).unwrap_err().code,
        "InvalidInternetGatewayID.NotFound"
    );
    let igw = Network::gateway(gateway.into(), REGION.into(), BTreeMap::new());
    store::write(&tx, &igw, true)?;
    assert_eq!(add(DEST).unwrap_err().code, "Gateway.NotAttached");
    let link: Network = serde_json::from_value(serde_json::json!({
        "Kind":"AWS::EC2::VPCGatewayAttachment","StackID":NATIVE,"Region":REGION,
        "ID":"igwattach-12345678","GatewayID":gateway,"VPCID":vpc.id,"Revision":1
    }))
    .unwrap();
    store::write(&tx, &link, true)?;
    tx.execute(
        "INSERT INTO aws_ec2_route_propagation VALUES(?,?,'vgw-12345678')",
        [REGION, DEST],
    )?;
    assert_eq!(add(DEST).unwrap_err().code, "InvalidParameterValue");
    tx.execute(
        "DELETE FROM aws_ec2_route_propagation WHERE region=? AND route_table=?",
        [REGION, DEST],
    )?;
    tx.execute(
        "INSERT INTO aws_ec2_gateway_routes VALUES(?,?,'10.5.7.0/24',?,'vpce-12345678')",
        [REGION, DEST, &vpc.id],
    )?;
    assert_eq!(add(DEST).unwrap_err().code, "InvalidParameterValue");
    tx.execute("UPDATE aws_ec2_gateway_routes SET destination='10.4.7.0/24' WHERE region=? AND route_table=?",[REGION,DEST])?;
    let xml = add(DEST)?;
    assert_eq!(add(DEST)?, xml);
    assert_eq!(
        add(&vpc.main_route_table_id).unwrap_err().code,
        "Resource.AlreadyAssociated"
    );
    tx.execute(
        "DELETE FROM aws_ec2_gateway_routes WHERE region=? AND route_table=?",
        [REGION, DEST],
    )?;
    let rows = super::super::Query::default().read(&tx, REGION, || panic!(), ["", "", ""])?;
    assert!(rows.contains("<gatewayId>igw-12345678</gatewayId><main>false</main>"));
    let id: String = tx.query_row(
        "SELECT id FROM aws_ec2_edge_associations WHERE region=? AND gateway=?",
        [REGION, gateway],
        |r| r.get(0),
    )?;
    assert_eq!(xml, associated("associationId", &id));
    let replace = query(
        REPLACE,
        &[
            ("AssociationId", &id),
            ("RouteTableId", &vpc.main_route_table_id),
        ],
    );
    assert_eq!(
        replace
            .apply(&tx, &host, REGION, &policy, true)
            .unwrap_err()
            .code,
        "UnsupportedOperation"
    );
    let drop = query(DROP, &[("AssociationId", &id)]);
    assert_eq!(drop.apply(&tx, &host, REGION, &policy, true)?, SUCCESS);
    Ok(())
}
