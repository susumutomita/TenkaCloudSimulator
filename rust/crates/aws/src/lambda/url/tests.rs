use super::*;
use std::time::Duration;
use tenka_sim_core::Task;

struct Fixture;
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        123
    }
    fn unix_nanos(&self) -> i128 {
        123_456_789
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
        b.fill(10);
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

fn call(db: &mut Connection, region: &str, method: &str) -> Result<(u16, Option<Value>)> {
    let request = Request::builder()
        .method(method)
        .body(br#"{"AuthType":"NONE"}"#.to_vec())
        .unwrap();
    config(
        db,
        &Fixture,
        region,
        "urlfn",
        &request,
        &mut |action, resource| {
            assert_eq!(
                resource,
                format!("arn:aws:lambda:{region}:000000000000:function:urlfn")
            );
            assert_eq!(
                action,
                match method {
                    "GET" => "lambda:GetFunctionUrlConfig",
                    "POST" => "lambda:CreateFunctionUrlConfig",
                    "DELETE" => "lambda:DeleteFunctionUrlConfig",
                    _ => panic!("unsupported operations do not dispatch"),
                }
            );
            Ok(())
        },
    )
}

#[test]
fn configuration_lifecycle() {
    let mut db = crate::schema::test_db().unwrap();
    let region = "us-east-1";
    assert_eq!(
        call(&mut db, region, "POST").unwrap_err().1,
        "Function not found."
    );
    db.execute(
        "INSERT INTO aws_lambda_functions VALUES(?,'urlfn','{}',0)",
        [region],
    )
    .unwrap();
    let (status, config) = call(&mut db, region, "POST").unwrap();
    let mut expected = json!({"AuthType":"NONE","InvokeMode":"BUFFERED","CreationTime":"1970-01-01T00:00:00.123456Z",
      "FunctionArn":"arn:aws:lambda:us-east-1:000000000000:function:urlfn",
      "FunctionUrl":"https://0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a.lambda-url.us-east-1.on.aws/"});
    assert_eq!(status, 201);
    assert_eq!(config.unwrap(), expected);
    assert_eq!(
        call(&mut db, region, "POST").unwrap_err().0,
        "ResourceConflictException"
    );
    assert_eq!(
        call(&mut db, "us-west-2", "GET").unwrap_err().0,
        "ResourceNotFoundException"
    );
    assert_eq!(
        call(&mut db, region, "PUT").unwrap_err().0,
        "NotImplementedException"
    );
    expected["LastModifiedTime"] = expected["CreationTime"].clone();
    assert_eq!(call(&mut db, region, "GET").unwrap(), (200, Some(expected)));
    assert_eq!(call(&mut db, region, "DELETE").unwrap(), (204, None));
    for method in ["GET", "DELETE"] {
        assert_eq!(
            call(&mut db, region, method).unwrap_err().1,
            "The resource you requested does not exist."
        );
    }
}

#[test]
fn authorized_before_options() {
    let mut db = crate::schema::test_db().unwrap();
    let request = Request::builder()
        .method("POST")
        .body(vec![0; 32769])
        .unwrap();
    let error = config(
        &mut db,
        &Fixture,
        "us-east-1",
        "urlfn",
        &request,
        &mut |_, _| Err(Error("AccessDeniedException", "denied".into())),
    )
    .unwrap_err();
    assert_eq!(error.0, "AccessDeniedException");
    assert!(options(request.body()).is_err());
    for bad in [
        r#"{"authType":"NONE"}"#,
        r#"{"AuthType":"NONE","Cors":null}"#,
        r#"{"AuthType":1}"#,
        r#"{"AuthType":"NONE"}{}"#,
    ] {
        assert_eq!(
            options(bad.as_bytes()).unwrap_err().1,
            "Use AuthType and InvokeMode. Cors is not supported."
        );
    }
    assert!(options(br#"{"AuthType":"NONE","AuthType":null}"#).is_ok());
    assert!(
        options(br#"{"AuthType":"AWS_IAM","InvokeMode":"RESPONSE_STREAM"}"#)
            .unwrap_err()
            .1
            .contains("AuthType NONE")
    );
    assert!(
        options(br#"{"AuthType":"NONE","InvokeMode":"RESPONSE_STREAM"}"#)
            .unwrap_err()
            .1
            .contains("cannot stream")
    );
    assert_eq!(
        options(b"{}").unwrap_err().1,
        "Use AuthType NONE and InvokeMode BUFFERED."
    );
}
