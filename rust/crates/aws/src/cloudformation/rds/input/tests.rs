use super::*;
use serde_json::json;

fn record() -> Record {
    Record {
        region: "us-east-1".into(),
        id: "stack-id".into(),
        name: "Test--Stack".into(),
        ..Record::default()
    }
}

fn properties() -> Value {
    json!({
        "Engine":"postgres","DBInstanceClass":"db.t3.micro",
        "AllocatedStorage":"20","StorageType":"gp2","MultiAZ":false,
        "DBName":"app","MasterUsername":"operator","MasterUserPassword":"not-a-secret",
        "DBSubnetGroupName":"dbsubnets","VPCSecurityGroups":["sg-00000001"],
        "PubliclyAccessible":"false","BackupRetentionPeriod":0,
        "DeletionProtection":false,"StorageEncrypted":true,
        "Tags":[{"Key":"team","Value":"blue"}]
    })
}

#[test]
fn private_engine_settings_and_native_members() -> Result<()> {
    let mut p = properties();
    p["Port"] = json!("+1150");
    let (input, engine) = instance(&p)?;
    assert_eq!(engine.port, 1150);
    assert_eq!(engine.username, "operator");
    assert_eq!(engine.database, "app");
    assert!(engine.password == p["MasterUserPassword"].as_str().unwrap());
    for private in ["MasterUserPassword", "Port", "VPCSecurityGroups"] {
        assert!(input.get(private).is_none());
    }
    assert_eq!(input["VpcSecurityGroupIds"], p["VPCSecurityGroups"]);
    assert_eq!(input["PubliclyAccessible"], false);
    assert_eq!(input["AllocatedStorage"], 20);
    assert_eq!(input["BackupRetentionPeriod"], 0);
    assert_eq!(input["Tags"], p["Tags"]);
    Ok(())
}

#[test]
fn names_and_attributes_are_stable() -> Result<()> {
    let r = record();
    let mut attrs = BTreeMap::new();
    let group = json!({"DBSubnetGroupDescription":"two zones","SubnetIds":["subnet-00000001","subnet-00000002"]});
    let name = compile(&r, "DbSubnets", SUBNET_GROUP, &group, &mut attrs)?;
    assert!(name.starts_with("test-stack-dbsubnets-"));
    assert!(attrs.is_empty());
    let mut p = properties();
    p["DBSubnetGroupName"] = json!(name);
    let id = compile(&r, "Database", INSTANCE, &p, &mut attrs)?;
    assert_eq!(id, "test-stack-database-f4e4610be005");
    assert_eq!(attrs.len(), 3);
    assert_eq!(
        attrs["Database.Endpoint.Address"],
        format!("{id}.e5dfda7c8b94.us-east-1.rds.simulator.invalid")
    );
    assert_eq!(attrs["Database.Endpoint.Port"], "5432");
    assert_eq!(
        attrs["Database.DBInstanceArn"],
        format!("arn:aws:rds:us-east-1:000000000000:db:{id}")
    );
    p["Port"] = json!(65535);
    p["DBInstanceIdentifier"] = json!("explicit");
    assert_eq!(
        compile(&r, "Database", INSTANCE, &p, &mut attrs)?,
        "explicit"
    );
    assert_eq!(attrs["Database.Endpoint.Port"], "65535");
    Ok(())
}

#[test]
fn invalid_properties_are_refused_without_disclosing_values() {
    for (key, value, message) in [
        ("Engine", json!("mysql"), "only the engine postgres"),
        ("EngineVersion", json!("15.0000"), "runs PostgreSQL 15"),
        ("Port", json!(1149), "Port must be"),
        ("Port", json!("65536"), "Port must be"),
        (
            "MasterUsername",
            json!("RDSADMIN"),
            "MasterUsername must be",
        ),
        (
            "MasterUsername",
            json!("pg_owner"),
            "MasterUsername must be",
        ),
        ("DBName", json!("Template0"), "DBName must be"),
        (
            "MasterUserPassword",
            json!("with/slash"),
            "MasterUserPassword must be",
        ),
        (
            "MasterUserPassword",
            json!(123456789),
            "MasterUserPassword must be",
        ),
        (
            "MasterUserPassword",
            json!("{{resolve:ssm-secure:password:1}}"),
            "dynamic references",
        ),
        ("PubliclyAccessible", json!("False"), "must be Boolean"),
        (
            "PubliclyAccessible",
            json!(true),
            "PubliclyAccessible: false",
        ),
        ("MultiAZ", json!("true"), "no standby"),
        (
            "DeletionProtection",
            json!(true),
            "leave DeletionProtection out",
        ),
        (
            "ManageMasterUserPassword",
            json!(true),
            "unsupported DB instance property",
        ),
        (
            "BackupRetentionPeriod",
            json!(36),
            "BackupRetentionPeriod must be",
        ),
        (
            "VPCSecurityGroups",
            Value::Null,
            "requires DBSubnetGroupName",
        ),
    ] {
        let mut p = properties();
        p[key] = value;
        let e = read(&record(), "Database", INSTANCE, &p)
            .err()
            .expect("must fail");
        assert_eq!(e.0, "ValidationError");
        assert!(e.1.contains(message), "{key}");
        assert!(!e.1.contains(p["MasterUserPassword"].as_str().unwrap_or("123456789")));
    }
}

#[test]
fn database_requires_exactly_one_host_vpc_and_distinct_groups() -> Result<()> {
    let mut r = record();
    check(&r)?;
    let resource = |kind: &str, id: &str, properties| Resource {
        kind: kind.into(),
        logical_id: id.into(),
        physical_id: id.into(),
        properties,
        ..Resource::default()
    };
    r.resources
        .push(resource(INSTANCE, "Database", properties()));
    assert!(
        check(&r)
            .unwrap_err()
            .1
            .contains("needs an AWS::EC2::Instance")
    );
    r.resources.push(resource(
        "AWS::EC2::Instance",
        "Node",
        json!({"SubnetId":"subnet"}),
    ));
    r.resources.push(resource(
        "AWS::EC2::Subnet",
        "subnet",
        json!({"VpcId":"main"}),
    ));
    r.resources.push(resource(
        "AWS::EC2::SecurityGroup",
        "sg-00000001",
        json!({"VpcId":"other"}),
    ));
    assert!(check(&r).is_err());
    r.resources[3].properties["VpcId"] = json!("main");
    check(&r)?;
    r.resources[0].properties["VPCSecurityGroups"] = json!(["sg-00000001", "sg-00000001"]);
    assert!(check(&r).is_err());
    r.resources.push(resource(INSTANCE, "Second", properties()));
    assert!(check(&r).unwrap_err().1.starts_with("only one"));
    Ok(())
}

#[test]
fn unsupported_property_quotes_the_key_and_identifies_the_resource() {
    let p = json!({"unsupported\u{7}":123});
    let err = compile(
        &record(),
        "DbSubnets",
        SUBNET_GROUP,
        &p,
        &mut BTreeMap::new(),
    )
    .unwrap_err();
    assert_eq!(
        err.1,
        r#"DbSubnets: unsupported DB subnet group property "unsupported\a""#
    );
}
