use super::*;

const MODEL: &str = "application-autoscaling";
fn fixture() -> Connection {
    let db = store::testing::db();
    db.execute_batch(
        r#"
 INSERT INTO aws_app_scaling_targets VALUES
 ('us-east-1','table/plums','dynamodb:table:WriteCapacityUnits','aa-bb','one',2,20,1500),
 ('us-east-1','table/apples','dynamodb:table:ReadCapacityUnits','cc-dd','two',1,10,1000),
 ('us-west-2','table/pears','dynamodb:table:ReadCapacityUnits','ee-ff','three',1,12,2000);
 INSERT INTO aws_app_scaling_policies(target_uid,name,uid,config,created_ms,updated_ms) VALUES
 ('aa-bb','fruit','p1','{"TargetValue":55,"DisableScaleIn":true,
        "CustomizedMetricSpecification":{"MetricName":"Fill","Namespace":"Orchard",
        "Statistic":"Average","Unit":"Percent","Dimensions":[{"Name":"TableName","Value":"plums"}]}}',2500,2600);
 INSERT INTO aws_app_scaling_schedules(target_uid,name,uid,at_ms,min_cap,max_cap,created_ms) VALUES
 ('cc-dd','morning','s1',3600000,NULL,8,1250),
 ('ee-ff','morning','s2',3600000,2,NULL,1250);
 "#,
    )
    .unwrap();
    db
}

#[test]
fn regional_definition_reads() {
    let mut send = with_metadata(MODEL, fixture());
    let mut call = |op: &str, body| send("POST", op, body, 200);
    let all = call(
        "DescribeScalableTargets",
        json!({"ServiceNamespace":"dynamodb"}),
    );
    let targets = all["ScalableTargets"].as_array().unwrap();
    assert_eq!(targets.len(), 2);
    assert_eq!(targets[0]["ResourceId"], "table/apples");
    assert_eq!(
        targets[1]["ScalableTargetARN"],
        "arn:aws:application-autoscaling:us-east-1:000000000000:scalable-target/aabb"
    );
    assert_eq!(targets[1]["MinCapacity"], 2);
    assert_eq!(targets[1]["MaxCapacity"], 20);
    assert_eq!(targets[1]["CreationTime"], 1.5);
    let subset = call(
        "DescribeScalableTargets",
        json!({"ServiceNamespace":"dynamodb","ResourceIds":["table/plums","table/plums"],"MaxResults":1}),
    );
    assert_eq!(subset["ScalableTargets"], json!([targets[1]]));
    let policies = call(
        "DescribeScalingPolicies",
        json!({"ServiceNamespace":"dynamodb","PolicyNames":["fruit"],"ResourceId":"table/plums"}),
    );
    let p = &policies["ScalingPolicies"][0];
    assert_eq!(p["PolicyName"], "fruit");
    assert_eq!(
        p["PolicyARN"],
        "arn:aws:autoscaling:us-east-1:000000000000:scalingPolicy:p1:resource/dynamodb/table/plums:policyName/fruit"
    );
    assert_eq!(
        p["TargetTrackingScalingPolicyConfiguration"],
        json!({"TargetValue":55,"DisableScaleIn":true,
        "CustomizedMetricSpecification":{"MetricName":"Fill","Namespace":"Orchard",
        "Statistic":"Average","Unit":"Percent","Dimensions":[{"Name":"TableName","Value":"plums"}]}})
    );
    let empty = call(
        "DescribeScalingPolicies",
        json!({"ServiceNamespace":"dynamodb","ScalableDimension":"dynamodb:table:ReadCapacityUnits"}),
    );
    assert_eq!(empty["ScalingPolicies"], json!([]));
    let schedules = call(
        "DescribeScheduledActions",
        json!({"ServiceNamespace":"dynamodb","ScheduledActionNames":["morning"]}),
    );
    let items = schedules["ScheduledActions"].as_array().unwrap();
    assert_eq!(items.len(), 1);
    assert_eq!(items[0]["ResourceId"], "table/apples");
    assert_eq!(items[0]["Schedule"], "at(1970-01-01T01:00:00)");
    assert_eq!(items[0]["ScalableTargetAction"], json!({"MaxCapacity":8}));
    assert_eq!(items[0]["CreationTime"], 1.25);
}

#[test]
fn complete_page_only_and_no_workflows() {
    let model = crate::load(MODEL).unwrap().with_service_checks();
    for op in [
        "RegisterScalableTarget",
        "DeregisterScalableTarget",
        "PutScalingPolicy",
        "DeleteScalingPolicy",
        "PutScheduledAction",
        "DeleteScheduledAction",
        "DescribeScalingActivities",
    ] {
        assert!(!supported(&model, op), "{op}");
    }
    let mut send = with_metadata(MODEL, fixture());
    for extra in [
        json!({"MaxResults":51}),
        json!({"ResourceIds":["table/ab"]}),
        json!({"ResourceIds":vec!["table/fruit";51]}),
    ] {
        let mut body = extra;
        body["ServiceNamespace"] = "dynamodb".into();
        send("POST", "DescribeScalableTargets", body, 400);
    }
    send(
        "POST",
        "DescribeScheduledActions",
        json!({"ServiceNamespace":"dynamodb","ScheduledActionNames":[" "]}),
        400,
    );
    send(
        "POST",
        "DescribeScalableTargets",
        json!({"ServiceNamespace":"dynamodb","MaxResults":1}),
        501,
    );
    send(
        "POST",
        "DescribeScalingPolicies",
        json!({"ServiceNamespace":"dynamodb","NextToken":"sample"}),
        501,
    );
}

#[test]
fn invalid_saved_config_cannot_be_reported_as_an_empty_policy() {
    let db = fixture();
    db.execute("UPDATE aws_app_scaling_policies SET config='null'", [])
        .unwrap();
    let mut send = with_metadata(MODEL, db);
    send(
        "POST",
        "DescribeScalingPolicies",
        json!({"ServiceNamespace":"dynamodb"}),
        500,
    );
}
