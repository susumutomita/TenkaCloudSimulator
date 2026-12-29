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
fn bounded_query_and_xml_tags() -> Result<()> {
    let mut fields = BTreeMap::from([
        ("VpcId".into(), vec!["vpc-123456789".into()]),
        ("GroupDescription".into(), vec!["Web & App".into()]),
        ("GroupName".into(), vec!["Web + App   ".into()]),
        (
            "TagSpecification.1.ResourceType".into(),
            vec!["security-group".into()],
        ),
        ("TagSpecification.1.Tag.1.Key".into(), vec!["学習".into()]),
    ]);
    let create = |f: &BTreeMap<String, Vec<String>>| parse("CreateSecurityGroup", f, b"");
    let Query::Create { name, tags, .. } = create(&fields)? else {
        panic!()
    };
    assert_eq!(name, "Web + App");
    assert_eq!(tags["学習"], "");
    assert_eq!(
        parse(
            "CreateSecurityGroup",
            &fields,
            b"TagSpecification.1.Tag.1.Key=%FF"
        )
        .unwrap_err()
        .message,
        "Tags must be valid XML text."
    );
    for (k, v, code) in [
        ("GroupName", "Default ", "InvalidGroup.Reserved"),
        ("GroupName", "SG-Test", "InvalidParameterValue"),
        ("DryRun", "true", "UnsupportedOperation"),
        (
            "TagSpecification.1.Tag.2.Key",
            "aws:Reserved",
            "InvalidParameterValue",
        ),
        (
            "TagSpecification.1.Tag.3.Key",
            "gap",
            "InvalidParameterValue",
        ),
    ] {
        let mut bad = fields.clone();
        bad.insert(k.into(), vec![v.into()]);
        assert_eq!(create(&bad).unwrap_err().code, code);
    }
    fields.clear();
    fields.insert("GroupId.2".into(), vec!["sg-12345678".into()]);
    assert_eq!(
        parse("DescribeSecurityGroups", &fields, b"")
            .unwrap_err()
            .code,
        "InvalidParameterValue"
    );
    fields.insert("GroupId.1".into(), vec!["sg-12345678".into()]);
    assert_eq!(
        parse("DescribeSecurityGroups", &fields, b"")
            .unwrap_err()
            .code,
        "InvalidParameterValue"
    );
    Ok(())
}

#[test]
fn groups_names_filters_and_rule_cleanup() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    let host = Clock::default();
    let policy = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
    let v = store::create(&tx, &host, REGION, "10.0.0.0/16", Tags::new(), false)?;
    let run = |q: Query| q.execute(&tx, &host, REGION, &policy);
    let create = |name: &str| {
        run(Query::Create {
            name: name.into(),
            description: "Web & App".into(),
            vpc: v.id.clone(),
            tags: Tags::from([("Name".into(), "a<b".into())]),
        })
    };
    assert_eq!(
        discovery::describe(&tx, REGION, &[], &[])?,
        "<securityGroupInfo></securityGroupInfo>"
    );
    let xml = create("Web")?;
    let id: String = tx.query_row("SELECT id FROM aws_ec2_native_security_groups", [], |r| {
        r.get(0)
    })?;
    assert!(xml.contains(&format!(
        "<securityGroupArn>arn:aws:ec2:{REGION}:{OWNER}:security-group/{id}</securityGroupArn>"
    )));
    assert_eq!(create("weB").unwrap_err().code, "InvalidGroup.Duplicate");
    let one = std::slice::from_ref(&id);
    let other = ["vpc-11111111".to_string()];
    assert_eq!(
        discovery::describe(&tx, REGION, one, &other)?,
        "<securityGroupInfo></securityGroupInfo>"
    );
    assert_eq!(
        discovery::describe(&tx, REGION, &["sg-12345678".into()], &other)
            .unwrap_err()
            .code,
        "InvalidGroup.NotFound"
    );
    let xml = discovery::describe(&tx, REGION, one, &[])?;
    assert!(xml.contains("<groupDescription>Web &amp; App</groupDescription>"));
    assert!(xml.contains(
        "<ipPermissions></ipPermissions><tagSet><item><key>Name</key><value>a&lt;b</value>"
    ));
    assert!(
        xml.contains(
            "<simulatorSecurityGroupMode>detached-config-only</simulatorSecurityGroupMode>"
        )
    );
    assert!(!xml.contains("ipPermissionsEgress"));
    for (seq, doc) in [
        r#"{"IpProtocol":"tcp","FromPort":443,"ToPort":443,"CidrIpv4":"10.0.0.0/16"}"#,
        r#"{"IpProtocol":"tcp","FromPort":443,"ToPort":443,"CidrIpv6":"::/0"}"#,
        r#"{"IpProtocol":"-1","CidrIpv4":"0.0.0.0/0","IsEgress":true}"#,
    ]
    .into_iter()
    .enumerate()
    {
        tx.execute("INSERT INTO aws_catalog_resources VALUES('ec2',?,'securityGroupRule',?,?,'',?,?,'{}',?,1)",params![REGION,id,format!("rule-{seq}"),format!("arn-{seq}"),doc,seq as i64])?;
    }
    let xml = discovery::describe(&tx, REGION, one, &[])?;
    assert_eq!(xml.matches("<fromPort>443</fromPort>").count(), 1);
    assert!(xml.contains("</ipRanges><ipv6Ranges><item><cidrIpv6>::/0</cidrIpv6>"));
    assert!(xml.contains("<ipPermissionsEgress><item><ipProtocol>-1</ipProtocol><ipRanges>"));
    tx.execute(
        "INSERT INTO aws_ec2_endpoint_refs(owner,region,resource_id) VALUES('owner/vpce-1',?,?)",
        params![REGION, id],
    )?;
    let delete = || run(Query::Delete(id.clone()));
    assert_eq!(
        delete().unwrap_err().message,
        format!("vpce-1 still uses {id}.")
    );
    tx.execute(
        "DELETE FROM aws_ec2_endpoint_refs WHERE owner='owner/vpce-1'",
        [],
    )?;
    tx.execute(
        "INSERT INTO aws_ec2_endpoint_refs(owner,region,resource_id) VALUES('arn-1',?,?)",
        params![REGION, v.id],
    )?;
    assert_eq!(
        delete()?,
        format!("<groupId>{id}</groupId><return>true</return><tagSet></tagSet>")
    );
    assert_eq!(
        tx.query_row(
            "SELECT count(*) FROM aws_catalog_resources WHERE parent=?",
            [&id],
            |r| r.get::<_, i64>(0)
        )?,
        0
    );
    assert_eq!(
        tx.query_row(
            "SELECT count(*) FROM aws_ec2_endpoint_refs WHERE owner='arn-1'",
            [],
            |r| r.get::<_, i64>(0)
        )?,
        0
    );
    create("Web")?;
    tx.execute("DELETE FROM aws_ec2_native_security_groups", [])?;
    assert_eq!(
        discovery::describe(&tx, REGION, &[], &[])
            .unwrap_err()
            .status,
        500
    );
    Ok(())
}

#[test]
fn ignored_name_insert_rolls_back_network_row() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let host = Clock::default();
    let tx = db.transaction()?;
    let v = store::create(&tx, &host, REGION, "10.0.0.0/16", Tags::new(), false)?;
    tx.execute_batch("CREATE TRIGGER fail_name BEFORE INSERT ON aws_ec2_native_security_groups BEGIN SELECT RAISE(IGNORE); END;")?;
    tx.commit()?;
    {
        let tx = db.transaction()?;
        let g = Network::security(
            "sg-12345678".into(),
            REGION.into(),
            v.id.clone(),
            "App".into(),
            Tags::new(),
        );
        assert_eq!(storage::create(&tx, &g, "App").unwrap_err().status, 500);
    }
    let tx = db.transaction()?;
    assert!(store::read(&tx, REGION, "sg-12345678")?.is_none());
    Ok(())
}
