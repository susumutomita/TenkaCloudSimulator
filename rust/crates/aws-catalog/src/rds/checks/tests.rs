use super::*;

fn doc(input: &str) -> Fields {
    crate::raw::json_object(input.as_bytes()).unwrap()
}

#[test]
fn instance_memberships_hide_unapplied_status_only_for_standalone() {
    let mut input = doc(
        r#"{"Engine":"postgres","DBInstanceIdentifier":"Test-db","DBParameterGroupName":"Default.PG","OptionGroupName":"Default:PG-12","DBSubnetGroupName":"My-Net","VpcSecurityGroupIds":["sg-01234567"]}"#,
    );
    apply("CreateDBInstance", &mut input).unwrap();
    assert_eq!(
        input,
        doc(
            r#"{"DBInstanceIdentifier":"test-db","Engine":"postgres","DBParameterGroups":[{"DBParameterGroupName":"default.pg"}],"OptionGroupMemberships":[{"OptionGroupName":"default:pg-12"}],"DBSubnetGroup":{"DBSubnetGroupName":"my-net"},"VpcSecurityGroups":[{"VpcSecurityGroupId":"sg-01234567","Status":"active"}]}"#
        )
    );
    let mut change = doc(r#"{"DBInstanceIdentifier":"Test","OptionGroupName":"Extra"}"#);
    apply("ModifyDBInstance", &mut change).unwrap();
    for engine in [
        "aurora-mysql",
        "aurora-postgresql",
        "docdb",
        "neptune",
        "postgres",
    ] {
        let mut record = change.clone();
        record.insert("Engine".into(), Raw::String(engine.into()));
        let before = record.clone();
        merged(&mut record).unwrap();
        assert_eq!(record == before, engine != "postgres");
    }
}

#[test]
fn cluster_aliases_and_reference_constraints() {
    let mut cluster = doc(
        r#"{"DBClusterIdentifier":"ABC","DBClusterParameterGroupName":"Family.1","DBSubnetGroupName":"Test","OptionGroupName":"Opt","VpcSecurityGroupIds":[]}"#,
    );
    apply("CreateDBCluster", &mut cluster).unwrap();
    assert_eq!(
        cluster,
        doc(
            r#"{"DBClusterIdentifier":"abc","DBClusterParameterGroupName":"family.1","DBSubnetGroupName":"test","DBClusterOptionGroupMemberships":[{"DBClusterOptionGroupName":"opt","Status":"in-sync"}],"VpcSecurityGroups":[]}"#
        )
    );
    for bad in [
        r#"{"DBParameterGroupName":"not_valid"}"#,
        r#"{"VpcSecurityGroupIds":["sg-1234567A"]}"#,
    ] {
        assert!(instance_references(&mut doc(bad)).is_err());
    }
}
#[test]
fn filters_are_exact_including_region_and_account() {
    let mut input = doc(
        r#"{"Filters":[{"Name":"db-cluster-id","Values":["other","arn:aws:rds:r:a:cluster:c"]},{"Name":"engine","Values":["postgres"]}],"DBInstanceIdentifier":"ABC","MaxRecords":20}"#,
    );
    apply("DescribeDBInstances", &mut input).unwrap();
    assert_eq!(input["DBInstanceIdentifier"], Raw::String("abc".into()));
    let mut item = doc(
        r#"{"DBInstanceArn":"arn:aws:rds:r:a:db:x","DBClusterIdentifier":"c","Engine":"postgres"}"#,
    );
    assert!(selects(&input, &item));
    item.insert(
        "DBInstanceArn".into(),
        Raw::String("arn:aws:rds:r:b:db:x".into()),
    );
    assert!(!selects(&input, &item));
    assert!(!selects_in(&input, &item, |_, _| {
        "arn:aws:rds:r:a:cluster:C".into()
    }));
    item.remove("Engine");
    assert!(!selects_in(&input, &item, |_, _| {
        "arn:aws:rds:r:a:cluster:c".into()
    }));
}
#[test]
fn filter_precedence_and_empty_filters() {
    let mut input = doc(r#"{"MaxRecords":19,"Filters":[{"Name":"engine","Values":[]}]}"#);
    assert_eq!(
        apply("DescribeDBClusters", &mut input)
            .unwrap_err()
            .fault
            .message,
        "The filter engine needs at least one value."
    );
    assert_eq!(
        filters("DescribeDBParameters", &mut input)
            .unwrap_err()
            .fault
            .message,
        r#"The filter "engine" is not supported: the simulator serves parameter-name for this operation."#
    );
    let mut empty = doc(r#"{"MaxRecords":100,"Filters":[]}"#);
    apply("DescribeDBSubnetGroups", &mut empty).unwrap();
    assert!(!empty.contains_key("Filters"));
    assert!(
        apply(
            "DescribeOptionGroups",
            &mut doc(r#"{"MajorEngineVersion":"15"}"#)
        )
        .is_err()
    );
}
#[test]
fn subnets_are_distinct_and_stored_in_order() {
    let mut input = doc(
        r#"{"DBSubnetGroupName":"Db Net","SubnetIds":["subnet-12345678","subnet-0123456789abcdef0"]}"#,
    );
    apply("CreateDBSubnetGroup", &mut input).unwrap();
    assert_eq!(
        input,
        doc(
            r#"{"DBSubnetGroupName":"db net","Subnets":[{"SubnetIdentifier":"subnet-12345678"},{"SubnetIdentifier":"subnet-0123456789abcdef0"}]}"#
        )
    );
    for (raw, code) in [
        (r#"{"SubnetIds":[]}"#, "DBSubnetGroupDoesNotCoverEnoughAZs"),
        (r#"{"SubnetIds":["bad"]}"#, "InvalidSubnet"),
    ] {
        assert_eq!(
            apply("ModifyDBSubnetGroup", &mut doc(raw))
                .unwrap_err()
                .code
                .as_deref(),
            Some(code)
        );
    }
    assert!(
        apply(
            "ModifyDBSubnetGroup",
            &mut doc(r#"{"SubnetIds":["subnet-01234567","subnet-01234567"]}"#)
        )
        .is_err()
    );
}
#[test]
fn tags_and_settings_limits() {
    assert!(
        tags(&doc(
            r#"{"Tags":[{"Key":"名 前","Value":"@+-"},{"Key":"ok","Value":""}]}"#
        ))
        .is_ok()
    );
    assert!(tags(&doc(r#"{"Tags":[{"Key":"key","Value":"RdS:value"}]}"#)).is_err());
    assert!(
        settings(&mut doc(
            r#"{"BackupRetentionPeriod":35,"PromotionTier":15,"MonitoringInterval":60}"#
        ))
        .is_ok()
    );
    for input in [
        r#"{"MonitoringInterval":2}"#,
        r#"{"EngineMode":"wrong"}"#,
        r#"{"PromotionTier":16}"#,
    ] {
        assert!(settings(&mut doc(input)).is_err());
    }
    let err = apply(
        "CreateDBInstance",
        &mut doc(
            r#"{"DBInstanceIdentifier":"invalid--name","Port":1,"ManageMasterUserPassword":false}"#,
        ),
    )
    .unwrap_err();
    assert!(err.fault.message.contains("omit ManageMasterUserPassword"));
    assert!(
        apply(
            "ModifyDBInstance",
            &mut doc(r#"{"NewDBInstanceIdentifier":"Renamed"}"#)
        )
        .is_err()
    );
    assert!(apply("CreateDBInstance",&mut doc(r#"{"DBInstanceIdentifier":"Aurora","Engine":"aurora-mysql","DeletionProtection":true}"#)).is_err());
}
