use super::config_recording::management::execute;
use super::{Connection, Context, Fault, REGION, Result, Value, count, json};

const PUT: &str = "PutConfigurationRecorder";
const CHANNEL: &str = "PutDeliveryChannel";
const STATUS: &str = "DescribeConfigurationRecorderStatus";
const SHOW: &str = "DescribeConfigurationRecorders";
const START: &str = "StartConfigurationRecorder";
const STOP: &str = "StopConfigurationRecorder";
const REMOVE: &str = "DeleteDeliveryChannel";
const ROLE: &str = "arn:aws:iam::000000000000:role/config-recorder";

fn run(db: &mut Connection, now_ms: i64, op: &str, input: Value) -> Result<Value> {
    let tx = db.transaction()?;
    let ctx = Context {
        region: REGION,
        account: "000000000000",
        now_ms,
    };
    let response = execute(
        &tx,
        &ctx,
        "aws",
        op,
        &input,
        |action, target| match action {
            "iam:PassRole" => target == ROLE,
            "config:PutDeliveryChannel"
            | "config:DescribeDeliveryChannels"
            | "config:DeleteDeliveryChannel" => target == "*",
            _ => {
                target.starts_with("arn:aws:config:us-east-1:000000000000:configuration-recorder/")
            }
        },
        || "0123456789abcdef".into(),
    )?;
    tx.commit()?;
    Ok(response)
}

#[test]
fn recorder_and_channel_lifecycle_across_restart() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("config.sqlite");
    let mut db = Connection::open(&path).unwrap();
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    db.execute_batch("INSERT INTO aws_catalog_sequence VALUES(1, 3);
    INSERT INTO aws_catalog_resources VALUES('athena','us-east-1','workGroup','','one','one','arn-one','{}','{}', 1, 1);
    INSERT INTO aws_catalog_resources VALUES('acm','us-east-1','certificate','','id','cert','arn-cert','{}','{}', 2, 1);").unwrap();
    let name = json!({"ConfigurationRecorderName":"default"});
    let channel =
        json!({"DeliveryChannel":{"s3BucketName":"config-bucket", "s3KeyPrefix":"local"}});
    let remove = json!({"DeliveryChannelName":"default"});
    assert_eq!(
        run(&mut db, 0, CHANNEL, channel.clone()),
        Err(Fault::NoRecorder)
    );
    assert_eq!(
        run(
            &mut db,
            0,
            PUT,
            json!({"ConfigurationRecorder":{"roleARN":ROLE, "recordingGroup":{}}})
        ),
        Err(Fault::InvalidRecordingGroup)
    );
    run(&mut db, 1, PUT, json!({"ConfigurationRecorder":{"roleARN":ROLE, "recordingGroup":{"resourceTypes":[super::TYPE]}}, "Tags":[{"Key":"team", "Value":"one"}]})).unwrap();
    let recorder = run(&mut db, 1, SHOW, json!({})).unwrap()["ConfigurationRecorders"][0].clone();
    assert_eq!(
        recorder["recordingGroup"]["recordingStrategy"]["useOnly"],
        "INCLUSION_BY_RESOURCE_TYPES"
    );
    assert_eq!(
        recorder["recordingMode"]["recordingFrequency"],
        "CONTINUOUS"
    );
    assert_eq!(run(&mut db, 1, START, name.clone()), Err(Fault::NoChannel));
    run(&mut db, 2, CHANNEL, channel.clone()).unwrap();
    assert_eq!(
        run(&mut db, 2, "DescribeDeliveryChannels", json!({})).unwrap(),
        json!({"DeliveryChannels":[{"name":"default", "s3BucketName":"config-bucket", "s3KeyPrefix":"local"}]})
    );
    run(&mut db, 1123, START, name.clone()).unwrap();
    run(&mut db, 1200, START, name.clone()).unwrap();
    assert_eq!(count(&db), 1);
    assert_eq!(
        run(&mut db, 1300, REMOVE, remove.clone()),
        Err(Fault::ChannelInUse)
    );
    db.execute(
        r#"UPDATE aws_catalog_resources SET document='{"Name":"changed"}' WHERE service='athena'"#,
        [],
    )
    .unwrap();
    run(&mut db, 1500, PUT, json!({"ConfigurationRecorder":{"arn":recorder["arn"], "roleARN":ROLE, "recordingGroup":{"resourceTypes":["AWS::ACM::Certificate"]}}})).unwrap();
    assert_eq!(count(&db), 3);
    db.execute("DELETE FROM aws_catalog_resources WHERE service='acm'", [])
        .unwrap();
    run(&mut db, 2000, STOP, name.clone()).unwrap();
    run(&mut db, 2100, STOP, name.clone()).unwrap();
    assert_eq!(count(&db), 4);
    drop(db);
    let mut db = Connection::open(&path).unwrap();
    let status = run(&mut db, 2200, STATUS, json!({"Arn":recorder["arn"]})).unwrap();
    assert_eq!(
        status["ConfigurationRecordersStatus"][0],
        json!({"name":"default", "arn":recorder["arn"], "recording":false, "lastStartTime":1.123, "lastStopTime":2.0, "lastStatus":"Success", "lastStatusChangeTime":1.123})
    );
    run(&mut db, 2300, "DeleteConfigurationRecorder", name).unwrap();
    run(&mut db, 2400, REMOVE, remove).unwrap();
    assert_eq!(
        run(&mut db, 2500, SHOW, json!({})).unwrap(),
        json!({"ConfigurationRecorders":[]})
    );
    assert_eq!(count(&db), 4);
}

#[test]
fn metadata_checks_follow_the_catalog() {
    use super::config_recording::management::{check_retention_name, check_stored_query};
    let mut query = json!({"StoredQuery":{"QueryName":"Inventory"}});
    assert_eq!(check_stored_query(&query), Err(Fault::Invalid));
    query["StoredQuery"]["Expression"] = json!("SELECT resourceId");
    check_stored_query(&query).unwrap();
    check_retention_name(&json!({"RetentionConfigurationName":"default"})).unwrap();
    assert_eq!(
        check_retention_name(&json!({"RetentionConfigurationName":"other"})),
        Err(Fault::NoSuchRetentionConfiguration)
    );
}
