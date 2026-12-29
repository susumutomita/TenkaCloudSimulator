use super::*;
use tenka_sim_core::policy::{ADMINISTRATOR, Identities};
const REGION: &str = "us-east-1";
const ID: &str = "vpc-01234567";
fn query(action: &str, suffix: &str) -> Result<Query> {
    let body = format!("Action={action}&ResourceId.1={ID}&{suffix}");
    let mut fields = BTreeMap::<_, Vec<_>>::new();
    for (k, v) in form_urlencoded::parse(body.as_bytes()) {
        fields
            .entry(k.into_owned())
            .or_default()
            .push(v.into_owned());
    }
    parse(action, &fields, body.as_bytes())
}

#[test]
fn valid_xml_utf8_and_required_fields() {
    assert!(
        query("DeleteTags", "Tag.1.Key=%FF&Tag.2.Key=%FE")
            .unwrap_err()
            .message
            .starts_with("At most 50")
    );
    assert_eq!(
        query("DeleteTags", "Tag.1.Key=%FF&Tag.2.Key=%ff")
            .unwrap_err()
            .message,
        "Every tag key may be sent once."
    );
    for suffix in [
        "Tag.1.Key=k&Tag.1.Value=%ff",
        "Tag.1.Key=k&Tag.1.Value=%00",
        "Tag.1.Key=k&Tag.1.Value=%EF%BF%BF",
        "Tag.1.Key=AWS%3Ak&Tag.1.Value=v",
        "Tag.1.Key=k&Tag.1.Value=x&Tag.1.Value=y",
        "Tag.2.Key=k&Tag.2.Value=v",
        "Tag.1.Key=k",
    ] {
        assert!(query("CreateTags", suffix).is_err());
    }
    assert!(query("CreateTags", "Tag.1.Key=k&Tag.1.Value=%EF%BF%BD").is_ok());
    assert!(query("CreateTags", "Tag.1.Key=k&Tag.1.Value=").is_ok());
}

#[test]
fn metadata_only_atomic_changes() {
    let mut db = crate::schema::test_db().unwrap();
    let original: Network=serde_json::from_value(serde_json::json!({
        "Region":REGION,"ID":ID,"Kind":VPC,"StackID":NATIVE,"CIDR":"10.0.0.0/16","Revision":2,"NativeDNSUpdates":1
    })).unwrap();
    db.execute("INSERT INTO aws_ec2_network_resources(region,id,stack_id,kind,document,revision) VALUES(?,?,?,?,?,2)",
        params![REGION,ID,NATIVE,VPC,encode(&original)]).unwrap();
    let run = |db: &mut rusqlite::Connection,
               principal: &str,
               action: &str,
               suffix: &str|
     -> Result<()> {
        let tx = db.transaction()?;
        let policy = Identities::snapshot_in(&tx, principal).unwrap();
        query(action, suffix)?.change(&tx, REGION, &policy, 1_700_000_000_000)?;
        tx.commit()?;
        Ok(())
    };
    let read = |db: &mut rusqlite::Connection| {
        load(&db.transaction().unwrap(), REGION, &target(ID).unwrap())
            .unwrap()
            .0
    };
    let set = "Tag.1.Key=k&Tag.1.Value=v";
    assert_eq!(
        run(&mut db, "other", "CreateTags", set).unwrap_err().status,
        403
    );
    for (extra, code) in [
        ("DryRun=true", "DryRunOperation"),
        ("ResourceId.2=vpc-ffffffff", "InvalidVpcID.NotFound"),
    ] {
        assert_eq!(
            run(
                &mut db,
                ADMINISTRATOR,
                "CreateTags",
                &format!("{set}&{extra}")
            )
            .unwrap_err()
            .code,
            code
        );
        assert_eq!(read(&mut db), original);
    }
    db.execute_batch("CREATE TRIGGER cancel BEFORE UPDATE ON aws_ec2_network_resources BEGIN SELECT RAISE(IGNORE); END").unwrap();
    assert_eq!(
        run(&mut db, ADMINISTRATOR, "CreateTags", set)
            .unwrap_err()
            .status,
        500
    );
    assert_eq!(read(&mut db), original);
    db.execute_batch("DROP TRIGGER cancel").unwrap();
    run(&mut db, ADMINISTRATOR, "CreateTags", set).unwrap();
    run(
        &mut db,
        ADMINISTRATOR,
        "DeleteTags",
        "Tag.1.Key=k&Tag.1.Value=",
    )
    .unwrap();
    let mut expected = original;
    expected.tags = Some(BTreeMap::from([("k".into(), "v".into())]));
    assert_eq!(read(&mut db), expected);
    run(&mut db, ADMINISTRATOR, "DeleteTags", "Tag.1.Key=k").unwrap();
    expected.tags = Some(BTreeMap::new());
    assert_eq!(read(&mut db), expected);
    run(&mut db, ADMINISTRATOR, "CreateTags", set).unwrap();
    run(&mut db, ADMINISTRATOR, "DeleteTags", "").unwrap();
    assert_eq!(read(&mut db), expected);
}

#[test]
fn subnet_tags_are_atomic_with_the_parent() {
    let sub = "subnet-00000001";
    assert_eq!(
        target("subnet-000000001").unwrap_err().code,
        "InvalidSubnetID.Malformed"
    );
    let mut db = crate::schema::test_db().unwrap();
    for (id, kind, parent, cidr, zone) in [
        (ID, VPC, "", "10.0.0.0/16", ""),
        (sub, "AWS::EC2::Subnet", ID, "10.0.1.0/24", "us-east-1a"),
    ] {
        let row:Network=serde_json::from_value(serde_json::json!({
            "ID":id,"Kind":kind,"StackID":NATIVE,"VPCID":parent,"Region":REGION,"CIDR":cidr,"AvailabilityZone":zone,"Revision":1
        })).unwrap();
        db.execute("INSERT INTO aws_ec2_network_resources(region,id,stack_id,kind,document,revision) VALUES(?,?,?,?,?,1)",params![REGION,id,NATIVE,kind,encode(&row)]).unwrap();
    }
    let change = query(
        "CreateTags",
        "ResourceId.2=subnet-00000001&Tag.1.Key=Team&Tag.1.Value=Blue",
    )
    .unwrap();
    assert_eq!(
        change.targets[1].arn(REGION),
        "arn:aws:ec2:us-east-1:000000000000:subnet/subnet-00000001"
    );
    let run = |db: &mut rusqlite::Connection, query: &Query| -> Result<()> {
        let tx = db.transaction()?;
        let policy = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
        query.change(&tx, REGION, &policy, 1_700_000_000_000)?;
        tx.commit()?;
        Ok(())
    };
    db.execute_batch(
        "CREATE TRIGGER sibling AFTER UPDATE ON aws_ec2_network_resources
        WHEN NEW.kind='AWS::EC2::Subnet' BEGIN
            UPDATE aws_ec2_network_resources SET document=json_set(document,'$.Tags.Team','changed')
            WHERE region=NEW.region AND id=json_extract(NEW.document,'$.VPCID');
        END",
    )
    .unwrap();
    assert_eq!(run(&mut db, &change).unwrap_err().status, 500);
    let check = |db: &mut rusqlite::Connection, expected: Option<&str>| {
        let tx = db.transaction().unwrap();
        for t in &change.targets {
            let row = load(&tx, REGION, t).unwrap().0;
            assert_eq!(row.revision, 1);
            assert_eq!(
                row.tags
                    .as_ref()
                    .and_then(|m| m.get("Team"))
                    .map(String::as_str),
                expected
            );
        }
    };
    check(&mut db, None);
    db.execute_batch("DROP TRIGGER sibling").unwrap();
    run(&mut db, &change).unwrap();
    check(&mut db, Some("Blue"));
    run(
        &mut db,
        &query("DeleteTags", "ResourceId.2=subnet-00000001").unwrap(),
    )
    .unwrap();
    check(&mut db, None);
}

#[test]
fn gateway_and_custom_table_targets() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    for (id, code) in [
        ("igw-012345678", "InvalidInternetGatewayID.Malformed"),
        ("rtb-ABCDEF12", "InvalidRouteTableID.Malformed"),
        ("rtbassoc-01234567", "InvalidID"),
        ("rtbroute-01234567", "InvalidID"),
    ] {
        assert_eq!(target(id).unwrap_err().code, code);
    }
    let main = store::main_id("rtb-", REGION, ID);
    let igw = "igw-01234567";
    let custom = "rtb-ab123456";
    for (id, kind, parent, main_id, cidr) in [
        (ID, VPC, "", main.as_str(), "10.0.0.0/16"),
        (main.as_str(), store::TABLE, ID, "", "10.0.0.0/16"),
        (custom, store::TABLE, ID, "", "10.0.0.0/16"),
        (igw, "AWS::EC2::InternetGateway", "", "", ""),
    ] {
        let row:Network=serde_json::from_value(serde_json::json!({
            "ID":id,"Kind":kind,"StackID":NATIVE,"VPCID":parent,"Region":REGION,"CIDR":cidr,"MainRouteTableID":main_id,"Revision":1
        })).unwrap();
        db.execute(
            "INSERT INTO aws_ec2_network_resources(region,id,stack_id,kind,document,revision)
               VALUES(?,?,?,?,?,1)",
            params![REGION, id, NATIVE, kind, encode(&row)],
        )?;
    }
    let targets = format!("ResourceId.2={igw}&ResourceId.3={custom}");
    let change = query(
        "CreateTags",
        &format!("{targets}&Tag.1.Key=Team&Tag.1.Value=Blue"),
    )?;
    assert_eq!(
        change.targets[1].arn(REGION),
        "arn:aws:ec2:us-east-1:000000000000:internet-gateway/igw-01234567"
    );
    assert_eq!(
        change.targets[2].arn(REGION),
        "arn:aws:ec2:us-east-1:000000000000:route-table/rtb-ab123456"
    );
    let run = |db: &mut rusqlite::Connection, query: &Query| -> Result<()> {
        let tx = db.transaction()?;
        let policy = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
        query.change(&tx, REGION, &policy, 1_700_000_000_000)?;
        tx.commit()?;
        Ok(())
    };
    let check = |db: &mut rusqlite::Connection, expected: Option<&str>| -> Result<()> {
        let tx = db.transaction()?;
        for t in &change.targets {
            let row = load(&tx, REGION, t)?.0;
            assert_eq!(row.revision, 1);
            assert_eq!(
                row.tags
                    .as_ref()
                    .and_then(|m| m.get("Team"))
                    .map(String::as_str),
                expected
            );
        }
        Ok(())
    };
    let refused = query(
        "CreateTags",
        &format!("{targets}&ResourceId.4={main}&Tag.1.Key=Team&Tag.1.Value=Blue"),
    )?;
    assert_eq!(
        run(&mut db, &refused).unwrap_err().code,
        "UnsupportedOperation"
    );
    check(&mut db, None)?;
    for id in [igw, custom] {
        db.execute_batch(&format!("CREATE TRIGGER collateral AFTER UPDATE ON aws_ec2_network_resources
            WHEN NEW.id='{id}' BEGIN UPDATE aws_ec2_network_resources SET revision=revision WHERE id='{ID}'; END"))?;
        assert_eq!(run(&mut db, &change).unwrap_err().status, 500);
        db.execute_batch("DROP TRIGGER collateral")?;
        check(&mut db, None)?;
    }
    run(&mut db, &change)?;
    check(&mut db, Some("Blue"))?;
    run(&mut db, &query("DeleteTags", &targets)?)?;
    check(&mut db, None)
}

#[test]
fn snapshot_permissions_have_no_account_component() {
    let mut db = crate::schema::test_db().unwrap();
    let mut identities = Identities::new(&mut db);
    let grant=tenka_sim_core::policy::Policy::parse(br#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:CreateTags","Resource":"arn:aws:ec2:us-east-1::snapshot/*"}]}"#).unwrap();
    identities.set("snapshots", &grant).unwrap();
    let policy = identities.snapshot("snapshots").unwrap();
    let may_tag = |id: &str| {
        policy.decision("ec2:CreateTags", &target(id).unwrap().arn(REGION)) == Decision::Allowed
    };
    assert!(may_tag("snap-01234567"));
    assert!(!may_tag("vol-01234567"));
}
