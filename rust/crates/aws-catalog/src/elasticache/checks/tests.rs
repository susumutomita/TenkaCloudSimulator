use super::*;

fn fields(json: &str) -> Fields {
    crate::raw::json_object(json.as_bytes()).unwrap()
}

fn run(op: &str, json: &str) -> Result<Fields, Failure> {
    let mut input = fields(json);
    apply(&format!("elasticache.{op}.check"), &mut input)?;
    Ok(input)
}

#[test]
fn all_registered_sites_exist_once() {
    let declared: serde_json::Value = serde_json::from_str(include_str!(
        "../../../../../generated/catalog/elasticache.json"
    ))
    .unwrap();
    let sites: BTreeSet<_> = declared["Ops"]
        .as_array()
        .unwrap()
        .iter()
        .flat_map(|op| [op["Check"].as_str(), op["Merged"].as_str()])
        .flatten()
        .collect();
    assert_eq!(sites.len(), SITES.len());
    assert_eq!(sites, SITES.iter().copied().collect());
}

#[test]
fn cluster_references_are_stored_in_description_shape() {
    let input = r#"{
        "CacheClusterId":"Store-1","Engine":"redis","NumCacheNodes":1,
        "CacheParameterGroupName":"Default.Redis7","CacheSubnetGroupName":"Subnet",
        "SecurityGroupIds":["sg-abcdef01"],"NotificationTopicArn":"arn:aws:sns:ap-northeast-1:123456789012:topic"
    }"#;
    let saved = run("CreateCacheCluster", input).unwrap();
    assert_eq!(
        saved,
        fields(
            r#"{
        "CacheClusterId":"store-1","Engine":"redis","NumCacheNodes":1,"CacheSubnetGroupName":"subnet",
        "CacheParameterGroup":{"CacheParameterGroupName":"default.redis7","ParameterApplyStatus":"in-sync","CacheNodeIdsToReboot":[]},
        "SecurityGroups":[{"SecurityGroupId":"sg-abcdef01","Status":"active"}],
        "NotificationConfiguration":{"TopicArn":"arn:aws:sns:ap-northeast-1:123456789012:topic","TopicStatus":"active"}
    }"#
        )
    );
    let change = run(
        "ModifyCacheCluster",
        r#"{"CacheClusterId":"STORE-1","NumCacheNodes":2}"#,
    )
    .unwrap();
    let mut document = saved;
    document.extend(change.clone());
    assert!(merged(CLUSTER_MERGED, &mut document, &change).is_err());
    assert!(merged(CLUSTER_MERGED, &mut document, &Fields::new()).is_ok());
}

#[test]
fn rejection_order_and_optional_engine() {
    let err = run(
        "CreateCacheCluster",
        r#"{"Port":5000,"AuthTokenUpdateStrategy":"SET","CacheClusterId":"--"}"#,
    )
    .unwrap_err();
    assert_eq!(err.code.as_deref(), Some("InvalidParameterValueException"));
    assert!(err.fault.message.contains("omit AuthTokenUpdateStrategy"));
    for (engine, n, ok) in [
        ("memcached", 40, true),
        ("memcached", 41, false),
        ("valkey", 2, false),
        ("redis", 1, true),
    ] {
        assert_eq!(
            run(
                "ModifyCacheCluster",
                &format!(r#"{{"Engine":"{engine}","NumCacheNodes":{n}}}"#)
            )
            .is_ok(),
            ok
        );
    }
    assert!(
        run(
            "CreateCacheCluster",
            r#"{"CacheClusterId":"AB","NumCacheNodes":40}"#
        )
        .is_ok()
    );
    assert!(run("ModifyCacheCluster", r#"{"CacheClusterId":"A--B"}"#).is_err());
    assert_eq!(
        run(
            "DescribeCacheClusters",
            r#"{"ShowCacheClustersNotInReplicationGroups":true,"ShowCacheNodeInfo":true}"#
        )
        .unwrap(),
        fields(r#"{"ShowCacheNodeInfo":true}"#)
    );
}

#[test]
fn user_version_tracks_only_supplied_changes() {
    let mut doc = run(
        "CreateUser",
        r#"{"UserName":"u","UserId":"u","Engine":"redis","AuthenticationMode":{"Type":"iam"}}"#,
    )
    .unwrap();
    assert_eq!(
        doc,
        fields(
            r#"{"UserName":"u","UserId":"u","Engine":"redis","Authentication":{"Type":"iam"},"MinimumEngineVersion":"6.0"}"#
        )
    );
    let change = run(
        "ModifyUser",
        r#"{"Engine":"valkey","AuthenticationMode":{"Type":"iam"}}"#,
    )
    .unwrap();
    assert_eq!(change, fields(r#"{"Engine":"valkey"}"#));
    merged(USER_MERGED, &mut doc, &change).unwrap();
    merged(USER_MERGED, &mut doc, &Fields::new()).unwrap();
    assert_eq!(doc["MinimumEngineVersion"], string("7.2"));
    assert_eq!(
        run("CreateUser", "{}").unwrap_err().code.as_deref(),
        Some(COMBINATION)
    );
    for input in [
        r#"{"NoPasswordRequired":false}"#,
        r#"{"AuthenticationMode":{"Type":"iam","Passwords":[]}}"#,
    ] {
        assert!(run("ModifyUser", input).is_err());
    }
}

#[test]
fn subnet_groups_have_distinct_name_and_duplicate_rules() {
    let v=run("CreateCacheSubnetGroup",r#"{"CacheSubnetGroupName":"9--A-","SubnetIds":["subnet-01234567","subnet-0123456789abcdef0"]}"#).unwrap();
    assert_eq!(
        v,
        fields(
            r#"{"CacheSubnetGroupName":"9--a-","Subnets":[{"SubnetIdentifier":"subnet-01234567"},{"SubnetIdentifier":"subnet-0123456789abcdef0"}]}"#
        )
    );
    let err = run(
        "ModifyCacheSubnetGroup",
        r#"{"SubnetIds":["subnet-01234567","subnet-01234567"]}"#,
    )
    .unwrap_err();
    assert_eq!(err.code, None);
    assert_eq!(err.fault.message, "Subnet subnet-01234567 is listed twice.");
    assert_eq!(
        run(
            "ModifyCacheSubnetGroup",
            r#"{"SubnetIds":["subnet-AAAAAAAA"]}"#
        )
        .unwrap_err()
        .code
        .as_deref(),
        Some("InvalidSubnet")
    );
    let mut input = Fields::from([(
        "SubnetIds".into(),
        Raw::Array(
            (0..21)
                .map(|i| Raw::String(format!("subnet-{i:08x}")))
                .collect(),
        ),
    )]);
    assert_eq!(
        subnets(&mut input, false).unwrap_err().code.as_deref(),
        Some("CacheSubnetQuotaExceededFault")
    );
}

#[test]
fn tags_check_required_keys_before_duplicates_and_count_unicode_chars() {
    let mut v = fields(r#"{"Tags":[{"Key":"k"},{"Key":"k"},{"Key":"AWS:X"}]}"#);
    assert!(
        tags(&v)
            .unwrap_err()
            .fault
            .message
            .starts_with("Tag keys are required")
    );
    let pair = Raw::Object(Fields::from([(
        "Key".into(),
        Raw::String("猫".repeat(128)),
    )]));
    v.insert("Tags".into(), Raw::Array(vec![pair.clone()]));
    tags(&v).unwrap();
    v.insert("Tags".into(), Raw::Array(vec![pair.clone(); 2]));
    assert!(
        tags(&v)
            .unwrap_err()
            .fault
            .message
            .ends_with("is listed twice.")
    );
    v.insert("Tags".into(), Raw::Array(vec![pair; 51]));
    assert_eq!(
        tags(&v).unwrap_err().code.as_deref(),
        Some("TagQuotaPerResourceExceeded")
    );
    assert_eq!(
        run("AddTagsToResource", r#"{"Tags":[{}]}"#)
            .unwrap_err()
            .code
            .as_deref(),
        Some("InvalidARNFault")
    );
    assert!(
        run(
            "ListTagsForResource",
            r#"{"ResourceName":"arn:aws:elasticache:us-east-1:123456789012:cluster:a"}"#
        )
        .is_ok()
    );
}

#[test]
fn snapshots_keep_name_case_and_translate_source_before_paging() {
    let err = run(
        "CreateSnapshot",
        r#"{"KmsKeyId":"unused","CacheClusterId":"a","ReplicationGroupId":"b"}"#,
    )
    .unwrap_err();
    assert_eq!(err.code.as_deref(), Some(COMBINATION));
    let v=run("DescribeSnapshots",r#"{"SnapshotName":"Snap","SnapshotSource":"user","CacheClusterId":"CA","ShowNodeGroupConfig":false,"MaxRecords":50}"#).unwrap();
    assert_eq!(
        v,
        fields(
            r#"{"SnapshotName":"Snap","SnapshotSource":"manual","CacheClusterId":"ca","MaxRecords":50}"#
        )
    );
    let err = run("DescribeSnapshots", r#"{"MaxRecords":51}"#).unwrap_err();
    assert_eq!(err.code, None);
    assert_eq!(err.fault.message, "MaxRecords must be from 20 to 50.");
    assert!(run("DeleteSnapshot", r#"{"SnapshotName":"Snap-"}"#).is_err());
    assert!(
        run(
            "DeleteCacheCluster",
            r#"{"FinalSnapshotIdentifier":"Snap-"}"#
        )
        .is_err()
    );
}

#[test]
fn group_and_serverless_settings_are_distinct() {
    assert_eq!(run("CreateReplicationGroup",r#"{"ReplicationGroupId":"AB","MultiAZEnabled":false,"AutomaticFailoverEnabled":true,"DataTieringEnabled":true}"#).unwrap(),
    fields(r#"{"ReplicationGroupId":"ab","MultiAZ":"disabled","AutomaticFailover":"enabled","DataTiering":"enabled"}"#));
    assert!(run("DeleteReplicationGroup", r#"{"RetainPrimaryCluster":true}"#).is_err());
    assert!(run("ModifyReplicationGroup", r#"{"Engine":"memcached"}"#).is_err());
    assert_eq!(run("CreateServerlessCache",r#"{"ServerlessCacheName":"Ab","DailySnapshotTime":"23:59","SecurityGroupIds":["sg-01234567"]}"#).unwrap(),fields(r#"{"ServerlessCacheName":"ab","DailySnapshotTime":"23:59","SecurityGroupIds":["sg-01234567"]}"#));
    assert!(run("ModifyServerlessCache", r#"{"DailySnapshotTime":"24:00"}"#).is_err());
    assert!(run("DeleteServerlessCache", r#"{"FinalSnapshotName":"A"}"#).is_err());
}

#[test]
fn families_and_describe_limits() {
    assert!(
        run(
            "CreateCacheParameterGroup",
            r#"{"CacheParameterGroupFamily":"redis6.x"}"#
        )
        .is_ok()
    );
    assert!(
        run(
            "CreateCacheParameterGroup",
            r#"{"CacheParameterGroupFamily":"redis6"}"#
        )
        .is_err()
    );
    for (n, ok) in [(19, false), (20, true), (100, true), (101, false)] {
        assert_eq!(
            run(
                "DescribeCacheParameterGroups",
                &format!(r#"{{"MaxRecords":{n}}}"#)
            )
            .is_ok(),
            ok
        );
    }
}

#[test]
fn list_identity_and_pagination_use_the_same_normalized_filters() {
    use crate::value::Canonical::{Bool, Integer, String as Text};
    let mut input = std::collections::BTreeMap::from([
        ("CacheClusterId".into(), Text("Demo".into())),
        ("SnapshotSource".into(), Text("user".into())),
        ("ShowNodeGroupConfig".into(), Bool(false)),
        ("MaxRecords".into(), Integer(20)),
    ]);
    let checked=run("DescribeSnapshots",r#"{"CacheClusterId":"Demo","SnapshotSource":"user","ShowNodeGroupConfig":false,"MaxRecords":20}"#).unwrap();
    list_input(&mut input, &checked);
    assert_eq!(input["CacheClusterId"], Text("demo".into()));
    assert_eq!(input["SnapshotSource"], Text("manual".into()));
    assert_eq!(input["MaxRecords"], Integer(20));
    assert!(!input.contains_key("ShowNodeGroupConfig"));
}
