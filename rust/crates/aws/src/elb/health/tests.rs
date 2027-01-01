use super::*;

const FUNCTION: &str = "arn:aws:lambda:us-east-1:000000000000:function:web";

fn fixture() -> Connection {
    let db = crate::schema::test_db().unwrap();
    db.execute(
        "INSERT INTO aws_elb_load_balancers VALUES('lb','us-east-1','lb','{}')",
        [],
    )
    .unwrap();
    db
}

fn target(db: &Connection, name: &str, port: i64, due: i64) -> String {
    let group = crate::elb::target_group_arn("us-east-1", name, "0123456789abcdef");
    let tg = TargetGroup {
        arn: group.clone(),
        region: "us-east-1".into(),
        name: name.into(),
        health: Health {
            enabled: true,
            path: "/probe?a&b".into(),
            matcher: "200-204,302".into(),
            interval: 5,
            timeout: 2,
            healthy: 2,
            unhealthy: 2,
        },
        ..Default::default()
    };
    db.execute(
        "INSERT INTO aws_elb_target_groups VALUES(?,'us-east-1',?,?,1,1)",
        params![group, name, encode(&tg)],
    )
    .unwrap();
    db.execute(
        "INSERT INTO aws_elb_listeners VALUES(?,'us-east-1','lb',?,?,'{}')",
        params![name, port, group],
    )
    .unwrap();
    db.execute("INSERT INTO aws_elb_targets VALUES(?,?,1,'initial','Elb.InitialHealthChecking','Initial health checking in progress.',0,0,?)",params![group,FUNCTION,due]).unwrap();
    group
}

#[test]
fn due_order_limit_and_lambda_event() {
    let db = fixture();
    target(&db, "b", 80, 6);
    target(&db, "a", 81, 6);
    target(&db, "c", 82, 5);
    target(&db, "d", 83, 7);
    target(&db, "disabled", 84, 0);
    target(&db, "unused", 85, 0);
    target(&db, "stale", 86, 0);
    db.execute_batch(
        "UPDATE aws_elb_target_groups SET checks=0 WHERE name='disabled';
    DELETE FROM aws_elb_listeners WHERE arn='unused';
    UPDATE aws_elb_target_groups SET epoch=2 WHERE name='stale';",
    )
    .unwrap();
    assert!(due_checks(&db, 4, 4).unwrap().is_empty());
    let checks = due_checks(&db, 6, 2).unwrap();
    assert_eq!(checks.len(), 2);
    assert!(checks[0].group.contains("/c/"));
    assert!(checks[1].group.contains("/a/"));
    assert_eq!(checks[1].region, "us-east-1");
    assert_eq!(checks[1].function, FUNCTION);
    assert_eq!(checks[1].health.timeout, 2);
    assert_eq!(checks[1].event(),br#"{"requestContext":{"elb":{"targetGroupArn":"arn:aws:elasticloadbalancing:us-east-1:000000000000:targetgroup/a/0123456789abcdef"}},"httpMethod":"GET","path":"/probe?a\u0026b","queryStringParameters":{},"headers":{"user-agent":"ELB-HealthChecker/2.0"},"body":"","isBase64Encoded":false}"#);
    assert_eq!(due_checks(&db, 6, 4).unwrap().len(), 3);
}

#[test]
fn each_check_uses_its_start_and_retains_state_below_thresholds() {
    use Outcome::{Failed, Internal, Status, Timeout};
    let mut db = fixture();
    target(&db, "a", 80, 0);
    for (i, (outcome, name, reason, successes, failures)) in [
        (Status(204), "healthy", "", 1, 0),
        (Timeout, "healthy", "", 0, 1),
        (Status(302), "healthy", "", 1, 0),
        (Failed, "healthy", "", 0, 1),
        (
            Status(500),
            "unhealthy",
            "Target.ResponseCodeMismatch",
            0,
            2,
        ),
        (
            Status(200),
            "unhealthy",
            "Target.ResponseCodeMismatch",
            1,
            0,
        ),
        (Timeout, "unhealthy", "Target.Timeout", 0, 1),
        (Internal, "unhealthy", "Elb.InternalError", 0, 2),
        (Failed, "unhealthy", "Target.FailedHealthChecks", 0, 3),
        (Status(203), "unhealthy", "Target.FailedHealthChecks", 1, 0),
        (Status(200), "healthy", "", 2, 0),
    ]
    .into_iter()
    .enumerate()
    {
        let start = 10 + i as i64 * 5;
        let check = due_checks(&db, start, 1).unwrap().pop().unwrap();
        assert!(record_check(&mut db, &check, start, outcome).unwrap());
        assert!(due_checks(&db, start + 4, 1).unwrap().is_empty());
        let row: (String, String, String, i64, i64, i64) = db
            .query_row(
                "SELECT state,reason,description,successes,failures,due FROM aws_elb_targets",
                [],
                |r| {
                    Ok((
                        r.get(0)?,
                        r.get(1)?,
                        r.get(2)?,
                        r.get(3)?,
                        r.get(4)?,
                        r.get(5)?,
                    ))
                },
            )
            .unwrap();
        assert_eq!(
            (row.0.as_str(), row.1.as_str(), row.3, row.4, row.5),
            (name, reason, successes, failures, start + 5)
        );
        if reason == "Target.ResponseCodeMismatch" {
            assert_eq!(row.2, "Health checks failed with these codes: [500]");
        }
        if name == "healthy" {
            assert!(row.2.is_empty());
        }
    }
}

#[test]
fn superseded_results_never_write() {
    for change in [
        "UPDATE aws_elb_target_groups SET epoch=2",
        "UPDATE aws_elb_targets SET epoch=2",
        "UPDATE aws_elb_targets SET function_arn='other'",
        "UPDATE aws_elb_target_groups SET checks=0",
        "UPDATE aws_elb_target_groups SET epoch=2; UPDATE aws_elb_targets SET epoch=2",
    ] {
        let mut db = fixture();
        target(&db, "test", 80, 0);
        let check = due_checks(&db, 0, 1).unwrap().pop().unwrap();
        db.execute_batch(change).unwrap();
        assert!(!record_check(&mut db, &check, 0, Outcome::Status(200)).unwrap());
        assert_eq!(db.query_row("SELECT count(*) FROM aws_elb_targets WHERE state='initial' AND successes=0 AND due=0",[],|r|r.get::<_,i64>(0)).unwrap(),1);
    }
}
