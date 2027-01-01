use super::*;
use sha2::{Digest, Sha256};
use std::time::Duration;
use tenka_sim_core::{
    Task,
    policy::{ADMINISTRATOR, Identities},
};

struct Fixed;
impl Host for Fixed {
    fn unix_millis(&self) -> i64 {
        0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(1);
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
fn parse_body(action: &str, body: &str) -> Result<Mutation> {
    let mut fields: BTreeMap<String, Vec<String>> = BTreeMap::new();
    for (k, v) in form_urlencoded::parse(body.as_bytes()) {
        fields
            .entry(k.into_owned())
            .or_default()
            .push(v.into_owned());
    }
    parse(action, &fields, body.as_bytes())
}
#[test]
fn strict_request_shape() {
    for (body, code) in [
        ("VpcId=vpc-12345678&DryRun=true", "UnsupportedOperation"),
        (
            "VpcId=vpc-12345678&ClientToken=%0D",
            "InvalidParameterValue",
        ),
        (
            "VpcId=vpc-12345678&TagSpecification.1.Tag.1.Key=Name",
            "InvalidParameterValue",
        ),
        (
            "VpcId=vpc-12345678&TagSpecification.1.ResourceType=route-table&TagSpecification.1.Tag.1.Key=%FF",
            "InvalidParameterValue",
        ),
        (
            "VpcId=vpc-12345678&TagSpecification.1.ResourceType=route-table&TagSpecification.1.Tag.2.Key=Name",
            "InvalidParameterValue",
        ),
        (
            "VpcId=vpc-12345678&TagSpecification.1.ResourceType=route-table&TagSpecification.1.Tag.1.Key=aws%3AName",
            "InvalidParameterValue",
        ),
    ] {
        assert_eq!(parse_body("CreateRouteTable", body).unwrap_err().code, code);
    }
    assert_eq!(
        parse_body("DeleteRouteTable", "RouteTableId=rtb-123456789")
            .unwrap_err()
            .code,
        "InvalidRouteTableID.Malformed"
    );
}

#[test]
fn confirmed_receipt_survives_deletion() {
    let region = "us-east-1";
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let vpc = store::create(&tx, &Fixed, region, "10.0.0.0/16", BTreeMap::new(), false).unwrap();
    tx.commit().unwrap();
    let run = |db: &mut rusqlite::Connection,
               principal: &str,
               action: &str,
               body: &str|
     -> Result<String> {
        let tx = db.transaction()?;
        let policy = Identities::snapshot_in(&tx, principal).unwrap();
        let out = parse_body(action, body)?.apply(&tx, &Fixed, region, &policy)?;
        tx.commit()?;
        Ok(out)
    };
    let body = format!(
        "VpcId={}&ClientToken=a%26b&TagSpecification.1.ResourceType=route-table&TagSpecification.1.Tag.1.Key=Name&TagSpecification.1.Tag.1.Value=%3Cx%3E",
        vpc.id
    );
    let create = |db: &mut rusqlite::Connection| run(db, ADMINISTRATOR, "CreateRouteTable", &body);
    assert_eq!(
        run(&mut db, "other", "CreateRouteTable", &body)
            .unwrap_err()
            .status,
        403
    );
    db.execute_batch("CREATE TRIGGER drop_receipt BEFORE INSERT ON aws_ec2_native_route_table_replay BEGIN SELECT RAISE(IGNORE); END").unwrap();
    assert_eq!(create(&mut db).unwrap_err().status, 500);
    db.execute_batch("DROP TRIGGER drop_receipt").unwrap();
    let first = create(&mut db).unwrap();
    assert!(first.ends_with("</routeTable><clientToken>a&amp;b</clientToken>"));
    assert!(first.contains("<value>&lt;x&gt;</value>"));
    assert_eq!(create(&mut db).unwrap(), first);
    assert_eq!(
        run(
            &mut db,
            ADMINISTRATOR,
            "CreateRouteTable",
            &body.replace("%3Cx%3E", "other")
        )
        .unwrap_err()
        .code,
        "IdempotentParameterMismatch"
    );
    let (token, hash, id): (Vec<u8>, Vec<u8>, String) = db
        .query_row(
            "SELECT token_hash,request_hash,route_table_id FROM aws_ec2_native_route_table_replay",
            [],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )
        .unwrap();
    assert_eq!(token, Sha256::digest(b"a&b").to_vec());
    let canonical = format!(
        r#"{{"VPC":"{}","Tags":{{"Name":"\u003cx\u003e"}}}}"#,
        vpc.id
    );
    assert_eq!(hash, Sha256::digest(canonical.as_bytes()).to_vec());
    let delete = |db: &mut rusqlite::Connection, id: &str| {
        run(
            db,
            ADMINISTRATOR,
            "DeleteRouteTable",
            &format!("RouteTableId={id}"),
        )
    };
    assert_eq!(
        delete(&mut db, &vpc.main_route_table_id).unwrap_err().code,
        "DependencyViolation"
    );
    assert_eq!(delete(&mut db, &id).unwrap(), "<return>true</return>");
    assert_eq!(
        create(&mut db).unwrap_err().code,
        "InvalidRouteTableID.NotFound"
    );
}

#[test]
fn route_replacement_restores_the_old_slot_on_error() {
    let region = "us-east-1";
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let vpc = store::create(&tx, &Fixed, region, "10.0.0.0/16", BTreeMap::new(), false).unwrap();
    let gw = "igw-12345678";
    store::write(
        &tx,
        &Network::gateway(gw.into(), region.into(), BTreeMap::new()),
        true,
    )
    .unwrap();
    store::write(
        &tx,
        &Network::gateway_link(
            "igwattach-12345678".into(),
            region.into(),
            gw.into(),
            vpc.id.clone(),
        ),
        true,
    )
    .unwrap();
    let policy = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
    let table = Mutation::Create(Create {
        vpc: vpc.id.clone(),
        ..Create::default()
    })
    .apply(&tx, &Fixed, region, &policy)
    .unwrap();
    let id = table
        .split_once("<routeTableId>")
        .unwrap()
        .1
        .split_once('<')
        .unwrap()
        .0;
    tx.commit().unwrap();
    db.execute_batch("CREATE TRIGGER lose_parent AFTER INSERT ON aws_ec2_network_resources
        WHEN NEW.kind='AWS::EC2::Route' BEGIN
        DELETE FROM aws_ec2_network_resources WHERE region=NEW.region AND id=json_extract(NEW.document,'$.RouteTableID');
        END").unwrap();
    {
        let tx = db.transaction().unwrap();
        let body =
            format!("RouteTableId={id}&DestinationCidrBlock=192.0.2.0/24&GatewayId=igw-12345678");
        let err = parse_body("CreateRoute", &body)
            .unwrap()
            .apply(&tx, &Fixed, region, &policy)
            .unwrap_err();
        assert_eq!(err.status, 500);
    }
    db.execute_batch("DROP TRIGGER lose_parent").unwrap();
    // The next create requires both the restored table and an unused destination.
    let mut run = |action: &str, suffix: &str| -> Result<String> {
        let tx = db.transaction()?;
        let body = format!("RouteTableId={id}&{suffix}");
        let out = parse_body(action, &body)?.apply(&tx, &Fixed, region, &policy)?;
        tx.commit()?;
        Ok(out)
    };
    let create = "DestinationCidrBlock=192.0.2.15/24&GatewayId=igw-12345678";
    let exact = "DestinationCidrBlock=192.0.2.0/24";
    assert_eq!(
        run("CreateRoute", &format!("{create}&DryRun=true"))
            .unwrap_err()
            .status,
        400
    );
    assert_eq!(run("CreateRoute", create).unwrap(), "<return>true</return>");
    assert_eq!(
        run("DeleteRouteTable", "").unwrap_err().code,
        "DependencyViolation"
    );
    assert_eq!(
        run("CreateRoute", create).unwrap_err().code,
        "RouteAlreadyExists"
    );
    assert_eq!(
        run("ReplaceRoute", create).unwrap_err().code,
        "InvalidRoute.NotFound"
    );
    assert_eq!(
        run("ReplaceRoute", &format!("{exact}&GatewayId=igw-ffffffff"))
            .unwrap_err()
            .code,
        "InvalidInternetGatewayID.NotFound"
    );
    assert_eq!(
        run("ReplaceRoute", &format!("{exact}&GatewayId=igw-12345678")).unwrap(),
        "<return>true</return>"
    );
    run("DeleteRoute", exact).unwrap();
    assert_eq!(
        run("DeleteRoute", exact).unwrap_err().code,
        "InvalidRoute.NotFound"
    );
    run("DeleteRouteTable", "").unwrap();
}
