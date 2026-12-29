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
        query(action, suffix)?.change(&tx, REGION, &policy)?;
        tx.commit()?;
        Ok(())
    };
    let read =
        |db: &mut rusqlite::Connection| load(&db.transaction().unwrap(), REGION, ID).unwrap().0;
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
