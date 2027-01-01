use super::*;
use serde_json::json;
use std::{
    sync::atomic::{AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_core::{Host, Task};

#[derive(Default)]
struct Fixture(AtomicU8);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1_700_000_000_000
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(self.0.fetch_add(1, Ordering::Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
}

fn setup() -> Connection {
    let db = crate::schema::test_db().unwrap();
    db.execute(r#"INSERT INTO aws_dynamodb_tables VALUES('us-east-1','orders','0123456789abcdef0123456789abcdef','{"keySchema":[{"attributeName":"id","keyType":"HASH"}],"definitions":{"id":"S"}}','PROVISIONED',1,100,0)"#,[]).unwrap();
    check(&db).unwrap();
    db
}
fn input(op: &str, body: &str) -> Input {
    http::Request::post("/")
        .header("content-type", "application/x-amz-json-1.1; charset=utf-8")
        .header("x-amz-target", format!("{TARGET}{op}"))
        .body(body.as_bytes().to_vec())
        .unwrap()
}
fn run(
    db: &mut Connection,
    host: &Fixture,
    op: &str,
    body: serde_json::Value,
    status: u16,
) -> serde_json::Value {
    let r = input(op, &body.to_string());
    assert!(matches(&r));
    let reply = handle(db, host, "", false, &r);
    assert_eq!(
        reply.status(),
        status,
        "{}",
        String::from_utf8_lossy(reply.body())
    );
    serde_json::from_slice(reply.body()).unwrap()
}
fn plan() -> serde_json::Value {
    json!({"ScalingPlanName":"Shop","ApplicationSource":{"TagFilters":[{"Key":"env","Values":["test","dev"]}]},"ScalingInstructions":[
 {"ServiceNamespace":"dynamodb","ResourceId":"table/orders","ScalableDimension":"dynamodb:table:ReadCapacityUnits","MinCapacity":5,"MaxCapacity":50,"TargetTrackingConfigurations":[{"TargetValue":60,"PredefinedScalingMetricSpecification":{"PredefinedScalingMetricType":"DynamoDBReadCapacityUtilization"}}]},
 {"ServiceNamespace":"dynamodb","ResourceId":"table/orders","ScalableDimension":plans::WRITE,"MinCapacity":1,"MaxCapacity":20,"DisableDynamicScaling":true,"TargetTrackingConfigurations":[]}]})
}
fn units(db: &Connection) -> (i64, i64) {
    db.query_row(
        "SELECT read_units,write_units FROM aws_dynamodb_tables",
        [],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )
    .unwrap()
}
#[test]
fn bounds_and_pagination_follow_both_generations() {
    let mut db = setup();
    let h = Fixture::default();
    let version = json!({"ScalingPlanName":"Shop","ScalingPlanVersion":1});
    assert_eq!(
        run(&mut db, &h, plans::CREATE, plan(), 200),
        json!({"ScalingPlanVersion":1})
    );
    assert_eq!(units(&db), (5, 20));
    let saved: String = db
        .query_row(
            "SELECT instruction FROM aws_autoscaling_plan_resources WHERE ordinal=0",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert!(saved.contains(r#""TargetValue":60}"#));
    let listed = run(
        &mut db,
        &h,
        plans::PLANS,
        json!({"ApplicationSources":[{"TagFilters":[{"Key":"env","Values":["dev","test"]}]}]}),
        200,
    );
    assert_eq!(
        listed["ScalingPlans"][0]["StatusCode"],
        "ActiveWithProblems"
    );
    let mut page = version.clone();
    page["MaxResults"] = json!(1);
    let first = run(&mut db, &h, plans::RESOURCES, page.clone(), 200);
    assert_eq!(
        first["ScalingPlanResources"][0]["ScalingStatusCode"],
        "PartiallyActive"
    );
    page["NextToken"] = first["NextToken"].clone();
    let second = run(&mut db, &h, plans::RESOURCES, page.clone(), 200);
    assert_eq!(
        second["ScalingPlanResources"][0]["ScalingStatusCode"],
        "Active"
    );
    db.execute(
        "UPDATE aws_dynamodb_tables SET table_id='1123456789abcdef0123456789abcdef'",
        [],
    )
    .unwrap();
    assert_eq!(
        run(&mut db, &h, plans::RESOURCES, page.clone(), 200)["ScalingPlanResources"][0]["ScalingStatusCode"],
        "Inactive"
    );
    let mut update = version.clone();
    update["ScalingInstructions"] = plan()["ScalingInstructions"].clone();
    run(&mut db, &h, plans::UPDATE, update, 200);
    assert_eq!(
        run(&mut db, &h, plans::RESOURCES, page.clone(), 200)["ScalingPlanResources"][0]["ScalingStatusCode"],
        "Active"
    );
    run(&mut db, &h, plans::DELETE, version, 200);
    assert_eq!(units(&db), (5, 20));
    run(&mut db, &h, plans::CREATE, plan(), 200);
    assert_eq!(
        run(&mut db, &h, plans::RESOURCES, page, 400)["__type"],
        "InvalidNextTokenException"
    );
}
#[test]
fn validation_and_late_failures_preserve_all_capacity() {
    let mut db = setup();
    let h = Fixture::default();
    let mut bad = plan();
    bad["ScalingInstructions"][1]["ResourceId"] = json!("table/missing");
    assert_eq!(
        run(&mut db, &h, plans::CREATE, bad, 400)["message"],
        "Scaling target table/missing was not found in us-east-1."
    );
    assert_eq!(units(&db), (1, 100));
    db.execute_batch("CREATE TRIGGER ignored BEFORE INSERT ON aws_autoscaling_plan_resources WHEN NEW.ordinal=1 BEGIN SELECT RAISE(IGNORE); END").unwrap();
    assert_eq!(
        run(&mut db, &h, plans::CREATE, plan(), 500)["__type"],
        "InternalServiceException"
    );
    assert_eq!(units(&db), (1, 100));
    assert_eq!(
        run(&mut db, &h, plans::PLANS, json!({}), 200),
        json!({"ScalingPlans":[]})
    );
    for body in [
        r#"{"MaxResults":1.0}"#,
        r#"{"MaxResults":1,"MaxResults":2}"#,
        "{}{}",
        "null",
    ] {
        let reply = handle(&mut db, &h, "", false, &input(plans::PLANS, body));
        assert_eq!(reply.headers()["x-amzn-errortype"], "ValidationException");
    }
    let denied = handle(&mut db, &h, "unknown", false, &input(plans::PLANS, "{}"));
    assert_eq!(denied.status(), 403);
}

#[test]
fn every_target_requires_both_dynamodb_permissions_before_lookup() {
    use tenka_sim_core::policy::Policy;
    let mut db = setup();
    let h = Fixture::default();
    let policy=Policy::parse(br#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["autoscaling-plans:CreateScalingPlan","dynamodb:DescribeTable"],"Resource":"*"}]}"#).unwrap();
    Identities::new(&mut db)
        .set("participant", &policy)
        .unwrap();
    let mut data = plan();
    data["ScalingInstructions"][0]["ResourceId"] = json!("table/absent");
    let reply = handle(
        &mut db,
        &h,
        "participant",
        false,
        &input(plans::CREATE, &data.to_string()),
    );
    assert_eq!(
        reply.status(),
        403,
        "{}",
        String::from_utf8_lossy(reply.body())
    );
    let message = serde_json::from_slice::<serde_json::Value>(reply.body()).unwrap();
    assert!(
        message["message"]
            .as_str()
            .unwrap()
            .contains("dynamodb:UpdateTable")
    );
    assert_eq!(h.0.load(Ordering::Relaxed), 0);
    assert_eq!(units(&db), (1, 100));
}

#[test]
fn stored_numbers_use_go_json_thresholds() {
    assert_eq!(
        describe::document(&[-0.0, 60.0, 1e-6, 1e-7, 1e20, 1e21]).unwrap_or_default(),
        "[-0,60,0.000001,1e-7,100000000000000000000,1e+21]"
    );
}
