use super::*;
use std::time::Duration;
use tenka_sim_core::Task;

struct Fixture;
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        123
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, buf: &mut [u8]) -> std::result::Result<(), String> {
        buf.fill(7);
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
const REGION: &str = "us-east-1";
const API: &str = "apigateway.amazonaws.com";
const SOURCE: &str = "arn:aws:execute-api:us-east-1:000000000000:0123456789/prod/POST/path";
const BASE: &[&str] = &["job", "policy"];

fn db() -> Connection {
    let db = crate::schema::test_db().unwrap();
    db.execute(
        "INSERT INTO aws_lambda_functions VALUES(?,'job','{}',0)",
        [REGION],
    )
    .unwrap();
    db
}

fn request(
    db: &mut Connection,
    method: &str,
    parts: &[&str],
    query: &str,
    body: Value,
) -> Result<(u16, Option<Value>)> {
    let req = http::Request::builder()
        .method(method)
        .uri(format!("/policy{query}"))
        .body(body.to_string().into_bytes())
        .unwrap();
    handle(
        db,
        &Fixture,
        REGION,
        "job",
        parts,
        &req,
        &mut |action, resource| {
            assert_eq!(resource, arn(REGION, "job"));
            assert_eq!(
                action,
                match method {
                    "GET" => "lambda:GetPolicy",
                    "POST" => "lambda:AddPermission",
                    "DELETE" => "lambda:RemovePermission",
                    _ => panic!("unexpected authorization"),
                }
            );
            Ok(())
        },
    )
}

#[test]
fn grant_revision_and_wire_document() {
    let mut db = db();
    assert_eq!(
        request(&mut db, "GET", BASE, "", Value::Null)
            .unwrap_err()
            .1,
        "Function resource policy not found."
    );
    let body = json!({"Action":INVOKE,"StatementId":"gw","Principal":API,"SourceArn":SOURCE});
    let (status, result) = request(&mut db, "POST", BASE, "", body.clone()).unwrap();
    assert_eq!(status, 201);
    let statement = r#"{"Sid":"gw","Effect":"Allow","Principal":{"Service":"apigateway.amazonaws.com"},"Action":"lambda:InvokeFunction","Resource":"arn:aws:lambda:us-east-1:000000000000:function:job","Condition":{"ArnLike":{"AWS:SourceArn":"arn:aws:execute-api:us-east-1:000000000000:0123456789/prod/POST/path"}}}"#;
    assert_eq!(result.unwrap(), json!({"Statement":statement}));
    assert_eq!(
        request(&mut db, "POST", BASE, "", body).unwrap_err().0,
        "ResourceConflictException"
    );
    let (status, result) = request(&mut db, "GET", BASE, "", Value::Null).unwrap();
    assert_eq!(status, 200);
    let document =
        format!(r#"{{"Version":"2012-10-17","Id":"default","Statement":[{statement}]}}"#);
    let revision = "07".repeat(16);
    assert_eq!(
        result.unwrap(),
        json!({"Policy":document,"RevisionId":revision})
    );
    assert_eq!(
        db.query_row(
            "SELECT document FROM aws_lambda_resource_policies",
            [],
            |r| r.get::<_, String>(0)
        )
        .unwrap(),
        document
    );
    let path = &["job", "policy", "gw"];
    assert_eq!(
        request(&mut db, "DELETE", path, "?RevisionId=stale", Value::Null)
            .unwrap_err()
            .0,
        "PreconditionFailedException"
    );
    assert!(allows_api(&db, REGION, "job", SOURCE).unwrap());
    assert_eq!(
        request(
            &mut db,
            "DELETE",
            path,
            &format!("?RevisionId={revision}"),
            Value::Null
        )
        .unwrap(),
        (204, None)
    );
    let (empty, current) = read(&db, REGION, "job").unwrap();
    assert!(empty.statement.is_empty());
    assert!(!current.is_empty());
    assert_eq!(
        request(&mut db, "GET", BASE, "", Value::Null)
            .unwrap_err()
            .0,
        "ResourceNotFoundException"
    );
}

#[test]
fn url_needs_both_actions_and_only_exact_function() {
    let mut db = db();
    for (sid, action, via) in [("url", URL, false), ("invoke", INVOKE, true)] {
        let body = json!({"Action":action,"StatementId":sid,"Principal":"*","FunctionUrlAuthType":"NONE","InvokedViaFunctionUrl":via});
        let result = request(&mut db, "POST", BASE, "", body).unwrap().1.unwrap();
        let s: Value = serde_json::from_str(result["Statement"].as_str().unwrap()).unwrap();
        assert_eq!(s["Principal"], "*");
        assert_eq!(
            s["Condition"]["StringEquals"]["lambda:FunctionUrlAuthType"],
            "NONE"
        );
        if via {
            assert_eq!(
                s["Condition"]["Bool"]["lambda:InvokedViaFunctionUrl"],
                "true"
            );
        }
        let (policy, _) = read(&db, REGION, "job").unwrap();
        assert_eq!(allows_url(&policy, REGION, "job"), via);
        assert!(!allows_url(&policy, REGION, "other"));
        assert!(!allows_api(&db, REGION, "job", SOURCE).unwrap());
    }
    db.execute("DELETE FROM aws_lambda_functions", []).unwrap();
    assert_eq!(
        read(&db, REGION, "job").unwrap_err().1,
        "Function not found."
    );
    db.execute(
        "INSERT INTO aws_lambda_functions VALUES(?,'job','{}',0)",
        [REGION],
    )
    .unwrap();
    assert!(!allows_url(
        &read(&db, REGION, "job").unwrap().0,
        REGION,
        "job"
    ));
}

#[test]
fn concrete_local_sources_and_condition_validation() {
    for (principal, source) in [
        (API, SOURCE),
        (
            "elasticloadbalancing.amazonaws.com",
            "arn:aws:elasticloadbalancing:us-east-1:000000000000:targetgroup/tg/0123456789abcdef",
        ),
        (
            "vpc-lattice.amazonaws.com",
            "arn:aws:vpc-lattice:us-east-1:000000000000:targetgroup/tg-id",
        ),
        (
            "iot.amazonaws.com",
            "arn:aws:iot:us-east-1:000000000000:rule/rule_name",
        ),
    ] {
        let mut db = db();
        let pattern = format!("{}*", &source[..source.len() - 2]);
        let body = json!({"StatementId":"service","Principal":principal,"Action":INVOKE,"SourceArn":pattern});
        request(&mut db, "POST", BASE, "", body).unwrap();
        let (mut policy, _) = read(&db, REGION, "job").unwrap();
        assert!(allows(&policy, REGION, "job", principal, source));
        assert!(!allows(&policy, REGION, "job", principal, &pattern));
        assert!(!allows(&policy, REGION, "job", "s3.amazonaws.com", source));
        assert!(!allows(&policy, "us-west-1", "job", principal, source));
        assert_eq!(
            allows_elb(&policy, REGION, "job", source),
            principal == "elasticloadbalancing.amazonaws.com"
        );
        policy.statement[0]
            .condition
            .insert("ArnLike".into(), pair("AWS:SourceArn", "*"));
        assert!(!allows(&policy, REGION, "job", principal, source));
    }
    for bad in [
        SOURCE.replace("POST", "post"),
        SOURCE.replace("0123456789", "*"),
        SOURCE.replace("000000000000", "111111111111"),
        format!("{SOURCE}\n"),
    ] {
        assert!(!sources::local(API, REGION, &bad));
    }
}

#[test]
fn fields_and_authorization_order() {
    for raw in [
        r#"null"#,
        r#"{} {}"#,
        r#"{"action":"x"}"#,
        r#"{"Action":3,"Action":"ok"}"#,
        r#"{"InvokedViaFunctionUrl":"true"}"#,
        r#"{"Wrong":null}"#,
    ] {
        assert!(decode(raw.as_bytes()).is_err());
    }
    assert!(decode(&vec![b' '; (32 << 10) + 1]).is_err());
    assert_eq!(
        decode(br#"{"StatementId":"a","StatementId":"b","StatementId":null}"#)
            .unwrap()
            .0,
        "b"
    );
    let mut db = db();
    let req = http::Request::post("/policy").body(vec![b'!']).unwrap();
    assert_eq!(
        handle(&mut db, &Fixture, REGION, "job", BASE, &req, &mut |_, _| {
            Err(Error("AccessDeniedException", "denied".into()))
        })
        .unwrap_err()
        .0,
        "AccessDeniedException"
    );
    for body in [
        json!({"StatementId":"x","Principal":"*","Action":INVOKE}),
        json!({"StatementId":"x","Principal":"*","Action":URL,"FunctionUrlAuthType":"AWS_IAM"}),
        json!({"StatementId":"x","Principal":API,"Action":INVOKE,"SourceArn":SOURCE,"InvokedViaFunctionUrl":true}),
        json!({"StatementId":"?","Principal":API,"Action":INVOKE,"SourceArn":SOURCE}),
    ] {
        assert_eq!(
            request(&mut db, "POST", BASE, "", body).unwrap_err().0,
            "InvalidParameterValueException"
        );
    }
}

#[test]
fn policy_limits_and_failed_mutations_keep_existing_grants() {
    for (path, expected) in [
        (
            "path",
            "Local resource policy supports at most20statements.",
        ),
        ("&".repeat(800).as_str(), "Resource policy exceeds20KiB."),
    ] {
        let mut db = db();
        let source = SOURCE.replace("path", path);
        let mut count = 0;
        for i in 0..=20 {
            let body = json!({"StatementId":format!("gw{i}"),"Principal":API,"Action":INVOKE,"SourceArn":source});
            if let Err(e) = request(&mut db, "POST", BASE, "", body) {
                assert_eq!(e.0, "PolicyLengthExceededException");
                assert_eq!(e.1, expected);
                break;
            }
            count += 1;
        }
        assert!((1..=20).contains(&count));
        if path == "path" {
            assert_eq!(count, 20);
        }
        db.execute_batch("CREATE TRIGGER reject_update BEFORE UPDATE ON aws_lambda_resource_policies BEGIN SELECT RAISE(ABORT,'test'); END;").unwrap();
        assert!(
            request(
                &mut db,
                "DELETE",
                &["job", "policy", "gw0"],
                "",
                Value::Null
            )
            .is_err()
        );
        assert_eq!(read(&db, REGION, "job").unwrap().0.statement.len(), count);
    }
}
