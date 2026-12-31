use super::*;
use std::{
    sync::atomic::{AtomicU8, Ordering::Relaxed},
    time::Duration,
};
use tenka_sim_core::Task;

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
use http::Request;
use std::sync::atomic::AtomicU64;
fn request(db: &mut Connection, clock: &Clock, fields: &str, status: u16, bound: bool) -> String {
    let input = Request::post("/")
        .header("content-type", "application/x-www-form-urlencoded")
        .header("x-simulator-service", "elasticloadbalancing")
        .body(format!("Version=2015-12-01&Action={fields}").into_bytes())
        .unwrap();
    assert!(matches(&input));
    // Exercise the original control-plane handlers, including legacy rows
    // that the registered metadata service cannot create.
    let mut ops = OPERATIONS.to_vec();
    ops.extend([
        "CreateLoadBalancer",
        "DeleteLoadBalancer",
        "DescribeListeners",
        "CreateListener",
        "DeleteListener",
        "RegisterTargets",
        "DeregisterTargets",
        "DescribeTargetHealth",
    ]);
    let response = query::handle(db, clock, "", bound, &input, &AtomicU64::new(0), &ops);
    assert_eq!(
        response.status().as_u16(),
        status,
        "{}",
        String::from_utf8_lossy(response.body())
    );
    assert_eq!(
        response.headers()["content-type"],
        if status == 200 {
            "text/xml"
        } else {
            "application/xml"
        }
    );
    let body = String::from_utf8(response.into_body()).unwrap();
    assert!(body.contains("elb-local-0000000000000001"));
    body
}
#[test]
fn query_admission_health_and_marker() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let clock = Clock::default();
    let mut call = |fields: &str, status| request(&mut db, &clock, fields, status, false);
    for (raw, expected) in [
        (
            "DescribeLoadBalancers&Names.member.2=x",
            "numbered contiguously",
        ),
        (
            "CreateTargetGroup&Name=web&TargetType=lambda&Port=443",
            "Lambda target groups do not accept Port.",
        ),
        (
            "DescribeTags&ResourceArns.member.1=%ff",
            "contains an empty or invalid member",
        ),
        (
            "CreateTargetGroup&Name=web&TargetType=lambda&HealthCheckIntervalSeconds=20",
            "InvalidConfigurationRequest",
        ),
        (
            "DescribeListeners&ListenerArns.member.1=x&ListenerArns.member.1=y",
            "Duplicate Query fields",
        ),
        (
            "CreateTargetGroup&Name=web&TargetType=lambda&Matcher.HttpCode=500",
            "Matcher HttpCode",
        ),
        (
            "CreateTargetGroup&Name=web&TargetType=lambda&Surplus=1",
            "Unsupported request field",
        ),
    ] {
        assert!(call(raw, 400).contains(expected));
    }
    let first = call("CreateTargetGroup&Name=web&TargetType=lambda", 200);
    assert!(first.contains("<HealthCheckEnabled>false</HealthCheckEnabled>"));
    assert_eq!(
        first,
        call("CreateTargetGroup&Name=web&TargetType=lambda", 200)
    );
    call("CreateTargetGroup&Name=web2&TargetType=lambda", 200);
    let page = call("DescribeTargetGroups&PageSize=1", 200);
    let marker = page
        .split_once("<NextMarker>")
        .unwrap()
        .1
        .split_once("</")
        .unwrap()
        .0;
    assert!(
        call(&format!("DescribeTargetGroups&Marker={marker}"), 200)
            .contains("<TargetGroupName>web2</TargetGroupName>")
    );
    assert!(
        call(&format!("DescribeLoadBalancers&Marker={marker}"), 400).contains("Invalid Marker")
    );
    let key = target_group_arn(REGION, "web", "0000000000000000");
    call(
        &format!("ModifyTargetGroup&TargetGroupArn={key}&HealthCheckPath=/ready"),
        200,
    );
    call(
        &format!("ModifyTargetGroup&TargetGroupArn={key}&HealthCheckPath=/ready"),
        200,
    );
    assert_eq!(
        db.query_row(
            "SELECT epoch FROM aws_elb_target_groups WHERE arn=?",
            [&key],
            |r| r.get::<_, i64>(0)
        )?,
        1
    );
    let denied = request(&mut db, &clock, "DescribeTargetGroups", 403, true);
    assert!(denied.contains("IAM evaluation: implicitDeny"));
    Ok(())
}
#[test]
fn atomic_tags_and_listener_generation() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let clock = Clock::default();
    let lb = load_balancer_arn(REGION, "legacy", "1010101010101010", "");
    let old = LoadBalancer {
        region: REGION.into(),
        name: "legacy".into(),
        arn: lb.clone(),
        scheme: "internal".into(),
        subnets: vec!["subnet-00000001".into(), "subnet-00000002".into()],
        ..Default::default()
    };
    db.execute(
        "INSERT INTO aws_elb_load_balancers VALUES(?,?,?,?)",
        params![
            lb,
            REGION,
            old.name,
            encode(&old).replace(r#""SecurityGroups":[]"#, r#""SecurityGroups":null"#)
        ],
    )?;
    let mut call = |fields: &str, status| request(&mut db, &clock, fields, status, false);
    call(
        "CreateLoadBalancer&Name=legacy&Scheme=internal&Subnets.member.1=subnet-00000002&Subnets.member.2=subnet-00000001",
        200,
    );
    call("CreateTargetGroup&Name=web&TargetType=lambda", 200);
    let tg = target_group_arn(REGION, "web", "0000000000000000");
    let listener = listener_arn(&lb, "0101010101010101");
    let create = format!(
        "CreateListener&LoadBalancerArn={lb}&Port=80&Protocol=HTTP&DefaultActions.member.1.Type=forward&DefaultActions.member.1.TargetGroupArn={tg}"
    );
    assert!(call(&create, 200).contains(&listener));
    call(&create, 200);
    assert!(call(&format!("DeleteTargetGroup&TargetGroupArn={tg}"), 400).contains("ResourceInUse"));
    call(
        &format!(
            "AddTags&Tags.member.1.Key=k&ResourceArns.member.1={tg}&ResourceArns.member.2=invalid"
        ),
        400,
    );
    assert!(
        !call(&format!("DescribeTags&ResourceArns.member.1={tg}"), 200).contains("<Key>k</Key>")
    );
    call(
        &format!(
            "AddTags&Tags.member.1.Key=k&ResourceArns.member.1={tg}&ResourceArns.member.2={listener}"
        ),
        200,
    );
    assert!(
        call(&format!("DescribeTags&ResourceArns.member.1={tg}"), 200).contains("<Key>k</Key>")
    );
    call(
        &format!("RemoveTags&TagKeys.member.1=k&ResourceArns.member.1={tg}"),
        200,
    );
    call(&format!("DeleteListener&ListenerArn={listener}"), 200);
    assert_eq!(
        db.query_row(
            "SELECT epoch FROM aws_elb_target_groups WHERE arn=?",
            [&tg],
            |r| r.get::<_, i64>(0)
        )?,
        2
    );
    let raw: String = db.query_row(
        "SELECT document FROM aws_elb_target_groups WHERE arn=?",
        [&tg],
        |r| r.get(0),
    )?;
    assert!(raw.contains(r#""Health":{"Enabled":false,"Path":"/","Matcher":"200","Interval":35,"Timeout":30,"Healthy":5,"Unhealthy":5}"#));
    assert!(raw.contains(r#""Tags":{}"#));
    Ok(())
}
#[test]
fn alb_registration_needs_the_listener_and_vpc() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let clock = Clock::default();
    let lb = load_balancer_arn(REGION, "test", "1010101010101010", "");
    let tg = target_group_arn(REGION, "backend", "1111111111111111");
    let balancer = LoadBalancer {
        region: REGION.into(),
        arn: lb.clone(),
        vpc_id: "vpc-00000001".into(),
        ..Default::default()
    };
    let group = TargetGroup {
        kind: "alb".into(),
        region: REGION.into(),
        arn: tg.clone(),
        vpc_id: balancer.vpc_id.clone(),
        port: 8080,
        ..Default::default()
    };
    db.execute(
        "INSERT INTO aws_elb_load_balancers VALUES(?,?,'test',?)",
        params![lb, REGION, encode(&balancer)],
    )?;
    db.execute(
        "INSERT INTO aws_elb_target_groups VALUES(?,?,'backend',?,0,1)",
        params![tg, REGION, encode(&group)],
    )?;
    let mut call = |fields: &str, status| request(&mut db, &clock, fields, status, false);
    let args = format!("TargetGroupArn={tg}&Targets.member.1.Id={lb}");
    assert!(
        call(&format!("RegisterTargets&{args}"), 400).contains("needs a listener on port 8080")
    );
    call(
        &format!(
            "CreateListener&LoadBalancerArn={lb}&Port=8080&Protocol=HTTP&DefaultActions.member.1.Type=fixed-response&DefaultActions.member.1.FixedResponseConfig.StatusCode=200"
        ),
        200,
    );
    call(&format!("RegisterTargets&{args}"), 200);
    assert!(call(&format!("DescribeTargetHealth&{args}"), 200).contains("Target.NotInUse"));
    assert!(
        call(&format!("DeleteLoadBalancer&LoadBalancerArn={lb}"), 400).contains("ResourceInUse")
    );
    call(&format!("DeregisterTargets&{args}"), 200);
    assert!(call(&format!("DescribeTargetHealth&{args}"), 200).contains("Target.NotRegistered"));
    call(&format!("DeleteLoadBalancer&LoadBalancerArn={lb}"), 200);
    call(&format!("DeleteTargetGroup&TargetGroupArn={tg}"), 200);
    Ok(())
}

#[test]
fn registered_metadata_does_not_create_listeners() {
    let mut db = crate::schema::test_db().unwrap();
    let input = Request::post("/")
        .header("content-type", "application/x-www-form-urlencoded")
        .header("x-simulator-service", "elasticloadbalancing")
        .body(b"Version=2015-12-01&Action=CreateListener".to_vec())
        .unwrap();
    let response = metadata(
        &mut db,
        &Clock::default(),
        "",
        false,
        &input,
        &AtomicU64::new(0),
    );
    assert_eq!(response.status(), 400);
    assert!(
        std::str::from_utf8(response.body())
            .unwrap()
            .contains("<Code>InvalidAction</Code>")
    );
}
