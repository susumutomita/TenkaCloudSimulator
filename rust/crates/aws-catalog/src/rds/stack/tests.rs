use super::*;
use serde_json::json;
use time::Duration;
const REGION: &str = "us-east-1";
const ACCOUNT: &str = "000000000000";
const NOW: OffsetDateTime = OffsetDateTime::UNIX_EPOCH;

fn database() -> Result<Prepared> {
    prepare(
        REGION,
        ACCOUNT,
        "CreateDBInstance",
        &json!({
            "DBInstanceIdentifier":"Stack-DB",
            "Engine":"postgres","DBInstanceClass":"db.t3.micro",
            "DBSubnetGroupName":"Stack-Net","VpcSecurityGroupIds":["sg-12345678"],
            "PubliclyAccessible":false,
            "Tags":[{"Key":"Owner","Value":"team"}]
        }),
        NOW,
    )
}
fn placement() -> Placement {
    Placement {
        stack_id: "stack".into(),
        subnet_id: "subnet-12345678".into(),
        address: "10.0.0.2".into(),
        endpoint: "db.rds.simulator.invalid".into(),
        port: 5432,
    }
}

#[test]
fn validates_native_input_and_authorizes_only_the_prepared_arn() -> Result<()> {
    let db = database()?;
    assert_eq!(db.name(), "stack-db");
    assert_eq!(db.arn(), "arn:aws:rds:us-east-1:000000000000:db:stack-db");
    let mut calls = vec![];
    let result = db.authorize(|action, arn| {
        assert_eq!(arn, db.arn());
        calls.push(action.to_owned());
        if action == "rds:AddTagsToResource" {
            Err("tags denied")
        } else {
            Ok(())
        }
    });
    assert_eq!(result, Err("tags denied"));
    assert_eq!(calls, ["rds:CreateDBInstance", "rds:AddTagsToResource"]);
    let mut calls = 0;
    assert_eq!(
        db.authorize(|_, _| {
            calls += 1;
            Err::<(), _>("denied")
        }),
        Err("denied")
    );
    assert_eq!(calls, 1);
    let input = json!({"DBInstanceIdentifier":"Stack-DB","Engine":"postgres","DBInstanceClass":"db.t3.micro","Port":5432});
    let err = prepare(REGION, ACCOUNT, "CreateDBInstance", &input, NOW)
        .err()
        .expect("Port must be refused");
    assert_eq!(
        err.to_string(),
        "Port configures a network listener. The RDS API exposes no configurable listener, so no port is stored."
    );
    assert!(
        prepare(
            REGION,
            ACCOUNT,
            "CreateDBInstance",
            &json!({"Bogus":1}),
            NOW
        )
        .is_err()
    );
    Ok(())
}

#[test]
fn owner_report_updates_metadata_and_events_in_the_caller_transaction() -> Result<()> {
    let mut db = store::testing::db();
    let prepared = database()?;
    let p = placement();
    let name = prepared.name();
    let tx = db.transaction()?;
    prepared.create(&tx, "us-east-1a", &p)?;
    assert_eq!(count(&tx, REGION, INSTANCE, name, "stack")?, 1);
    assert_eq!(count(&tx, REGION, INSTANCE, name, "other")?, 0);
    assert!(delete(&tx, REGION, INSTANCE, name, "other", NOW).is_err());
    assert_eq!(
        instance_placement(&tx, REGION, name, "stack")?,
        (p.clone(), false)
    );
    let raw: String = tx.query_row(
        "SELECT document FROM aws_catalog_resources WHERE arn=?",
        [prepared.arn()],
        |row| row.get(0),
    )?;
    assert!(raw.contains(r#""SimulatorStack":{"StackID":"stack","SubnetID":"subnet-12345678","Address":"10.0.0.2","Endpoint":"db.rds.simulator.invalid","Port":5432}"#));
    assert!(!without_stack_member(&raw)?.contains(MEMBER));
    let row = read::find(&tx, "rds", REGION, INSTANCE, "", name)?;
    assert!(super::super::instance::stack_owned(&row).is_err());
    assert_eq!(
        row.document["AvailabilityZone"],
        Raw::String("us-east-1a".into())
    );
    assert_eq!(row.tags["Owner"], "team");
    assert!(!row.document.contains_key("Endpoint"));
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_rds_events", [], |r| r
            .get::<_, i64>(0))?,
        0
    );
    tx.commit()?;

    let tx = db.transaction()?;
    available(&tx, REGION, name, "stack", "15.8", NOW)?;
    tx.rollback()?;
    let tx = db.transaction()?;
    for version in ["15", "15.", "15.1234", "14.5", "15.+2"] {
        let err = available(&tx, REGION, name, "stack", version, NOW).unwrap_err();
        assert_eq!(
            err.to_string(),
            "the report of the engine of DB instance stack-db does not fit: it is creating"
        );
    }
    assert!(available(&tx, REGION, name, "other", "15.9", NOW).is_err());
    available(
        &tx,
        REGION,
        name,
        "stack",
        "15.012",
        NOW + Duration::milliseconds(1200),
    )?;
    assert!(available(&tx, REGION, name, "stack", "15.8", NOW).is_err());
    assert_eq!(instance_placement(&tx, REGION, name, "stack")?, (p, true));
    let row = read::find(&tx, "rds", REGION, INSTANCE, "", name)?;
    assert_eq!(row.generation, 2);
    assert_eq!(row.document["EngineVersion"], Raw::String("15.012".into()));
    assert_eq!(
        row.document["Endpoint"],
        Raw::Object(Fields::from([
            (
                "Address".into(),
                Raw::String("db.rds.simulator.invalid".into())
            ),
            ("Port".into(), Raw::Number("5432".into())),
        ]))
    );
    delete(
        &tx,
        REGION,
        INSTANCE,
        name,
        "stack",
        NOW + Duration::seconds(2),
    )?;
    assert_eq!(count(&tx, REGION, INSTANCE, name, "stack")?, 0);
    assert!(delete(&tx, REGION, INSTANCE, name, "stack", NOW).is_err());
    let mut query = tx.prepare("SELECT at_ms,message FROM aws_rds_events ORDER BY seq")?;
    let events = query
        .query_map([], |r| Ok((r.get::<_, i64>(0)?, r.get::<_, String>(1)?)))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    assert_eq!(
        events,
        [
            (1200, "DB instance created.".into()),
            (2000, "DB instance deleted.".into())
        ]
    );
    Ok(())
}

#[test]
fn subnet_group_may_be_deleted_and_replaced_by_another_owner() -> Result<()> {
    let group = prepare(
        REGION,
        ACCOUNT,
        "CreateDBSubnetGroup",
        &json!({
            "DBSubnetGroupDescription":"Stack network",
            "DBSubnetGroupName":"Stack-Net","SubnetIds":["subnet-12345678","subnet-12345679"]
        }),
        NOW,
    )?;
    assert_eq!(group.name(), "stack-net");
    let mut db = store::testing::db();
    let tx = db.transaction()?;
    let missing = subnets(&tx, REGION, group.name()).unwrap_err();
    assert!(matches!(
        missing.downcast_ref::<rusqlite::Error>(),
        Some(rusqlite::Error::QueryReturnedNoRows)
    ));
    let mut p = placement();
    group.create(&tx, "", &p)?;
    assert_eq!(
        subnets(&tx, REGION, group.name())?,
        ["subnet-12345678", "subnet-12345679"]
    );
    assert!(group.create(&tx, "", &p).is_err());
    delete(&tx, REGION, SUBNET_GROUP, group.name(), "stack", NOW)?;
    delete(&tx, REGION, SUBNET_GROUP, group.name(), "stack", NOW)?;
    p.stack_id = "replacement".into();
    group.create(&tx, "", &p)?;
    delete(&tx, REGION, SUBNET_GROUP, group.name(), "stack", NOW)?;
    assert_eq!(
        count(&tx, REGION, SUBNET_GROUP, group.name(), "replacement")?,
        1
    );
    tx.execute(
        "UPDATE aws_catalog_resources SET document='{}' WHERE arn=?",
        [group.arn()],
    )?;
    assert_eq!(
        subnets(&tx, REGION, group.name()).unwrap_err().to_string(),
        "the stored DB subnet group stack-net cannot be read"
    );
    assert_eq!(
        count(&tx, REGION, SUBNET_GROUP, group.name(), "replacement")?,
        0
    );
    Ok(())
}

#[test]
fn private_placement_and_config_projection_preserve_ordinary_members() -> Result<()> {
    let plain = r#"{"x":1.00, "y":"a b"}"#;
    assert_eq!(without_stack_member(plain)?, plain);
    let document = r#"{"z":[ "<&>", 2.00 ],"SimulatorStack":{"StackID":"a"},"a":{"z":1, "x":2}}"#;
    assert_eq!(
        without_stack_member(document)?,
        r#"{"a":{"z":1,"x":2},"z":["\u003c\u0026\u003e",2.00]}"#
    );
    let v = Raw::Object(Fields::from([("Port".into(), Raw::Bool(true))]));
    assert!(Placement::read(Some(&v)).is_err());
    Ok(())
}
