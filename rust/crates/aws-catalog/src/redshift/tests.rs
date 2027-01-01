use super::*;

fn run(op: &str, json: &str) -> Result<Fields, Failure> {
    let mut fields = crate::raw::json_object(json.as_bytes()).unwrap();
    let site = format!("redshift.{op}.check");
    let (_, run) = CHECKS.iter().find(|(id, _)| *id == site).unwrap();
    run(&mut fields)?;
    Ok(fields)
}

#[test]
fn groups_and_tag_constraints() {
    assert_eq!(
        run(
            "CreateClusterParameterGroup",
            r#"{"ParameterGroupName":"MiX-1"}"#
        )
        .unwrap()[PARAM],
        string("mix-1")
    );
    assert!(
        run(
            "CreateClusterParameterGroup",
            r#"{"ParameterGroupName":"a--b"}"#
        )
        .is_err()
    );
    assert!(run("DescribeClusterSubnetGroups", r#"{"MaxRecords":19}"#).is_err());
    assert!(
        run(
            "ModifyClusterSubnetGroup",
            r#"{"SubnetIds":["subnet-12345678","subnet-12345678"]}"#
        )
        .is_err()
    );
    assert_eq!(
        run("CreateTags", r#"{"Tags":[{"Key":"AWS:s"}]}"#)
            .unwrap_err()
            .code
            .as_deref(),
        Some("InvalidTagFault")
    );
    assert!(
        run(
            "DescribeTags",
            r#"{"ResourceName":"arn:test","Marker":"p"}"#
        )
        .is_err()
    );
}

#[test]
fn configuration_and_refusals() {
    let create=run("CreateCluster",r#"{"ClusterIdentifier":"wh","MasterUsername":"dbadmin","MultiAZ":true,"ClusterType":"single-node","ClusterParameterGroupName":"Mix"}"#).unwrap();
    assert_eq!(create["MultiAZ"], string("Enabled"));
    assert_eq!(create["NumberOfNodes"], Raw::Number("1".into()));
    assert!(!create.contains_key("ClusterType"));
    assert_eq!(
        create["ClusterParameterGroups"],
        Raw::Array(vec![Raw::Object(Fields::from([
            (PARAM.into(), string("mix")),
            ("ParameterApplyStatus".into(), string("in-sync"))
        ]))])
    );
    for key in [
        "MasterUserPassword",
        "ManageMasterPassword",
        "MasterPasswordSecretKmsKeyId",
        "Port",
        "ElasticIp",
        "NewClusterIdentifier",
    ] {
        let mut v = Fields::from([(key.into(), string("synthetic"))]);
        assert!(cluster::configure(&mut v, false).is_err(), "{key}");
    }
    for input in [
        r#"{"NumberOfNodes":2}"#,
        r#"{"NodeType":"ra3.large","NumberOfNodes":101}"#,
        r#"{"ManualSnapshotRetentionPeriod":0}"#,
        r#"{"AutomatedSnapshotRetentionPeriod":36}"#,
        r#"{"IpAddressType":"ipv6"}"#,
    ] {
        assert!(run("ModifyCluster", input).is_err(), "{input}");
    }
    assert!(
        run(
            "DeleteCluster",
            r#"{"SkipFinalClusterSnapshot":true,"FinalClusterSnapshotIdentifier":"s"}"#
        )
        .is_err()
    );
}

#[test]
fn status_is_derived_at_one_second_and_never_overrides_deletion() {
    let mut v = Fields::from([
        ("ClusterCreateTime".into(), string("1970-01-01T00:00:00Z")),
        ("ClusterStatus".into(), string("creating")),
    ]);
    let ready = OffsetDateTime::UNIX_EPOCH + Duration::SECOND;
    ClusterView(ready - Duration::NANOSECOND).status(&mut v);
    assert_eq!(v["ClusterStatus"], string("creating"));
    ClusterView(ready).status(&mut v);
    assert_eq!(v["ClusterStatus"], string("available"));
    v.insert("ClusterStatus".into(), string("deleting"));
    ClusterView(ready).status(&mut v);
    assert_eq!(v["ClusterStatus"], string("deleting"));
}
