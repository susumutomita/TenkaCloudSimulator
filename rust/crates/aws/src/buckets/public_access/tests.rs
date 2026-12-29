use super::*;
use rusqlite::Connection;
use serde_json::Value;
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
    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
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

fn request(method: &str, name: &str, body: &str) -> Input {
    http::Request::builder()
        .method(method)
        .uri(format!("/{name}?publicAccessBlock"))
        .header("x-simulator-region", "eu-west-1")
        .body(body.as_bytes().to_vec())
        .unwrap()
}

fn run(
    db: &mut Connection,
    host: &Fixture,
    name: &str,
    req: Input,
    id: &str,
) -> Result<Reply, Failure> {
    let params = super::super::query(req.uri().query().unwrap());
    let mut audit = Audit::begin(db, name, &req, &params);
    let result = {
        let tx = db.transaction().unwrap();
        let result = handle(&tx, name, &req, &params, audit.as_mut());
        if result.is_ok() {
            tx.commit().unwrap()
        }
        result
    };
    if let Some(event) = audit {
        event.finish(db, host, &req, "operator", id, result.as_ref().err());
    }
    result
}

fn latest(db: &Connection) -> Value {
    let raw: String = db
        .query_row(
            "SELECT record FROM aws_cloudtrail_events ORDER BY seq DESC LIMIT 1",
            [],
            |r| r.get(0),
        )
        .unwrap();
    serde_json::from_str(&raw).unwrap()
}

#[test]
fn public_access_replacement_and_audit_preserve_other_configuration() {
    let host = Fixture::default();
    let mut db = crate::schema::test_db().unwrap();
    db.execute_batch("INSERT INTO buckets VALUES('example','us-west-2','');
        INSERT INTO aws_s3_config(bucket,status,default_storage_class) VALUES('example','Enabled','INTELLIGENT_TIERING')").unwrap();
    let doc = format!(
        "<!--before--><?xml version='1.0'?><{ROOT} xmlns='{NS}'><BlockPublicPolicy> tr<!--split-->ue </BlockPublicPolicy></{ROOT}>"
    );
    let put = run(
        &mut db,
        &host,
        "example",
        request("PUT", "example", &doc),
        "put",
    )
    .unwrap();
    assert!(put.body().is_empty());
    assert_eq!(put.status(), 200);
    let stored: String = db
        .query_row(
            "SELECT public_access FROM aws_s3_config WHERE bucket='example'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(
        stored,
        r#"{"BlockPublicAcls":false,"IgnorePublicAcls":false,"BlockPublicPolicy":true,"RestrictPublicBuckets":false}"#
    );
    let get = run(
        &mut db,
        &host,
        "example",
        request("GET", "example", ""),
        "get",
    )
    .unwrap();
    assert_eq!(get.body(),format!("{}<{ROOT} xmlns=\"{NS}\"><BlockPublicAcls>false</BlockPublicAcls><IgnorePublicAcls>false</IgnorePublicAcls><BlockPublicPolicy>true</BlockPublicPolicy><RestrictPublicBuckets>false</RestrictPublicBuckets></{ROOT}>",xml::HEADER).as_bytes());
    let event = latest(&db);
    assert_eq!(event["eventName"], "PutBucketPublicAccessBlock");
    assert_eq!(event["awsRegion"], "us-west-2");
    assert_eq!(event["requestID"], "put");
    assert_eq!(
        event["requestParameters"][ROOT],
        serde_json::from_str::<Value>(&stored).unwrap()
    );
    assert_eq!(event["requestParameters"]["bucketName"], "example");
    let resources: String = db
        .query_row("SELECT resources FROM aws_cloudtrail_events", [], |r| {
            r.get(0)
        })
        .unwrap();
    assert_eq!(
        resources,
        r#"[{"ResourceType":"AWS::S3::Bucket","ResourceName":"example"}]"#
    );
    for id in ["delete", "again"] {
        assert_eq!(
            run(
                &mut db,
                &host,
                "example",
                request("DELETE", "example", ""),
                id
            )
            .unwrap()
            .status(),
            204
        );
        let deleted = latest(&db);
        assert_eq!(deleted["eventName"], "DeleteBucketPublicAccessBlock");
        assert_eq!(deleted["requestID"], id);
        assert!(deleted["requestParameters"].get(ROOT).is_none());
    }
    assert_eq!(
        run(
            &mut db,
            &host,
            "example",
            request("GET", "example", ""),
            "gone"
        )
        .unwrap_err()
        .code,
        "NoSuchPublicAccessBlockConfiguration"
    );
    assert!(db.prepare("SELECT 1 FROM aws_s3_config WHERE status='Enabled' AND default_storage_class='INTELLIGENT_TIERING' AND public_access IS NULL").unwrap().exists([]).unwrap());
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_cloudtrail_events", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        3
    );
}

#[test]
fn audit_filters_client_input_and_uses_request_region_for_unknown_bucket() {
    let mut db = crate::schema::test_db().unwrap();
    let host = Fixture::default();
    let doc = format!("<{ROOT}/>");
    for bad in [
        "<Bad/>",
        "<BlockPublicAcls/><BlockPublicAcls/>",
        "<IgnorePublicAcls>1</IgnorePublicAcls>",
        "<BlockPublicPolicy hidden='true'/>",
        "<BlockPublicPolicy><Bad/></BlockPublicPolicy>",
    ] {
        let req = request("PUT", "missing", &format!("<{ROOT}>{bad}</{ROOT}>"));
        assert_eq!(
            run(&mut db, &host, "missing", req, "bad").unwrap_err().code,
            "MalformedXML"
        );
        let event = latest(&db);
        assert_eq!(event["errorCode"], "MalformedXML");
        assert!(event["requestParameters"].is_null());
        assert_eq!(event["awsRegion"], "eu-west-1");
    }
    let mut valid = request("PUT", "missing", &doc);
    valid.headers_mut().insert(
        "authorization",
        "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/day/ap-northeast-1/s3/aws4_request"
            .parse()
            .unwrap(),
    );
    assert_eq!(
        run(&mut db, &host, "missing", valid, "missing")
            .unwrap_err()
            .code,
        "NoSuchBucket"
    );
    let event = latest(&db);
    assert_eq!(event["awsRegion"], "ap-northeast-1");
    assert_eq!(event["requestParameters"][ROOT]["BlockPublicAcls"], false);
    assert!(event["requestParameters"].get("bucketName").is_none());
    let req = request("PUT", "missing", &doc);
    let params = super::super::query("publicAccessBlock");
    for code in [
        "AccessDenied",
        "NotImplemented",
        "InternalError",
        "ServiceUnavailable",
    ] {
        Audit::begin(&db, "missing", &req, &params).unwrap().finish(
            &mut db,
            &host,
            &req,
            "viewer",
            "denied",
            Some(&Failure::new(code, "not logged")),
        );
    }
    let denied = latest(&db);
    assert_eq!(denied["errorCode"], "AccessDenied");
    assert!(denied["requestParameters"].is_null());
    assert!(denied.get("errorMessage").is_none());
    assert!(Audit::begin(&db, "missing", &req, &[]).is_none());
    assert!(
        Audit::begin(
            &db,
            "missing",
            &request("PUT", "missing/object", &doc),
            &params
        )
        .is_none()
    );
    assert!(Audit::begin(&db, "INVALID", &request("PUT", "INVALID", &doc), &params).is_none());
}

#[test]
fn persisted_boolean_fields_follow_go_struct_decoding() {
    assert_eq!(
        Settings::read(r#"{"BlockPublicAcls":true,"blockpublicacls":null,"Other":[]}"#)
            .unwrap()
            .0,
        [true, false, false, false]
    );
    assert_eq!(
        Settings::read(r#"{"IgnorePublicAcls":true,"IgnorePublicAcls":false}"#)
            .unwrap()
            .0,
        [false; 4]
    );
    assert!(Settings::read(r#"{"BlockPublicPolicy":0,"BlockPublicPolicy":true}"#).is_err());
    assert_eq!(Settings::read("null").unwrap().0, [false; 4]);
}
