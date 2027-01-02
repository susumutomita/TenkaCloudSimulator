use super::*;
use std::{
    sync::atomic::{AtomicU64, Ordering},
    time::Duration,
};
use tenka_sim_core::Task;
#[derive(Default)]
struct Fixture(AtomicU64);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1234
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
        let seq = self.0.fetch_add(1, Ordering::Relaxed);
        bytes.fill(0);
        let n = bytes.len().min(8);
        bytes[..n].copy_from_slice(&seq.to_le_bytes()[..n]);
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
const ROLE: &str = "arn:aws:iam::000000000000:role/executor";
const REGION: &str = "us-east-1";
const BUCKET: &str = "versions-test";
fn fixture() -> (Connection, Fixture) {
    let host = Fixture::default();
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    crate::buckets::state::create(&tx, &host, BUCKET, REGION).unwrap();
    tx.execute("INSERT INTO identity_policies VALUES('executor',?)",[r#"{"Version":"2012-10-17","Statement":[
{"Effect":"Allow","Action":["ssm:GetParameter","ssm:GetParameters"],"Resource":"arn:aws:ssm:us-east-1:000000000000:parameter/own/*"},
{"Effect":"Allow","Action":["s3:GetObject","s3:PutObject","s3:DeleteObject","s3:DeleteObjectVersion"],"Resource":"arn:aws:s3:::versions-test/own/*"},
{"Effect":"Allow","Action":"s3:ListBucket","Resource":"arn:aws:s3:::versions-test"}]}"#]).unwrap();
    for (name, value) in [("/own/value", "ok"), ("/private/value", "private-dummy")] {
        tx.execute(
            "INSERT INTO aws_ssm_parameters VALUES('us-east-1',?,'String',?,'',1,1.234)",
            (name, value),
        )
        .unwrap();
    }
    tx.commit().unwrap();
    (db, host)
}
fn raw(db: &mut Connection, host: &dyn Host, op: &str, p: Value) -> String {
    let service = if op.starts_with("GetParameter") {
        "ssm"
    } else {
        "s3"
    };
    let body = json!({"service":service,"operation":op,"parameters":p});
    String::from_utf8(exchange(
        db,
        host,
        ROLE,
        REGION,
        body.to_string().as_bytes(),
        None,
    ))
    .unwrap()
}
fn call(db: &mut Connection, host: &dyn Host, op: &str, p: Value) -> Value {
    serde_json::from_str(&raw(db, host, op, p)).unwrap()
}
#[test]
fn saved_role_and_region_only() {
    let files = modules();
    assert_eq!(files.len(), 6);
    assert!(!files["boto3.py"].is_empty());
    let (mut db, h) = fixture();
    for (role, body, status) in [
        ("executor", "{}", 403),
        ("arn:aws:iam::000000000000:role/simulator-admin", "{}", 403),
        (ROLE, r#"{"parameters":{},"region":"ap-northeast-1"}"#, 400),
        (ROLE, r#"{"parameters":{},"principal":"executor"}"#, 400),
        (ROLE, r#"{"parameters":[]}"#, 400),
        (
            ROLE,
            r#"{"parameters":{},"service":"ssm","operation":"PutParameter"}"#,
            501,
        ),
    ] {
        let reply: Value =
            serde_json::from_slice(&exchange(&mut db, &h, role, REGION, body.as_bytes(), None))
                .unwrap();
        assert_eq!(reply["error"]["status"], status, "{reply}");
    }
}
#[test]
fn parameter_batch_is_all_or_nothing_and_size_bounded() {
    let (mut db, h) = fixture();
    let get = call(&mut db, &h, "GetParameter", json!({"Name":"/own/value"}));
    assert_eq!(get["result"]["Parameter"]["Value"], "ok", "{get}");
    let mixed = call(
        &mut db,
        &h,
        "GetParameters",
        json!({"Names":["/own/value","/private/value"]}),
    );
    assert_eq!(mixed["error"]["status"], 403, "{mixed}");
    assert!(mixed.get("result").is_none());
    let names = ["/own/a", "/own/b", "/own/c"];
    for name in names {
        db.execute(
            "INSERT INTO aws_ssm_parameters VALUES('us-east-1',?,'String',?,'',1,1.234)",
            (name, "\x01".repeat(4096)),
        )
        .unwrap();
    }
    assert_eq!(
        call(&mut db, &h, "GetParameters", json!({"Names":names}))["error"]["code"],
        "EntityTooLarge"
    );
}
#[test]
fn literal_object_key_and_explicit_version() {
    let (mut db, h) = fixture();
    let key = "own/nested/../literal?&雪#";
    let put = call(
        &mut db,
        &h,
        "PutObject",
        json!({"Bucket":BUCKET,"Key":key,"Body":"ZGF0YQ==","ContentType":"text/plain"}),
    );
    assert_eq!(
        put["result"]["ResponseMetadata"]["HTTPStatusCode"], 200,
        "{put}"
    );
    let data: Vec<u8> = db
        .query_row("SELECT data FROM objects WHERE key=?", [key], |r| r.get(0))
        .unwrap();
    assert_eq!(data, b"data");
    let bad = call(
        &mut db,
        &h,
        "DeleteObject",
        json!({"Bucket":BUCKET,"Key":key,"VersionId":""}),
    );
    assert!(bad.get("error").is_some(), "{bad}");
    let get = call(&mut db, &h, "GetObject", json!({"Bucket":BUCKET,"Key":key}));
    assert_eq!(get["result"]["Body"], "ZGF0YQ==");
    assert_eq!(get["result"]["ContentLength"], 4);
    assert_eq!(get["result"]["ContentType"], "text/plain");
}
#[test]
fn grouped_listing_and_mixed_deletions() {
    let (mut db, h) = fixture();
    for key in ["own/a<b>&c", "own/b", "own/sub/c"] {
        let put = call(
            &mut db,
            &h,
            "PutObject",
            json!({"Bucket":BUCKET,"Key":key,"Body":""}),
        );
        assert!(put.get("result").is_some(), "{put}");
    }
    let list = raw(
        &mut db,
        &h,
        "ListObjectsV2",
        json!({"Bucket":BUCKET,"Prefix":"own/","Delimiter":"/","MaxKeys":5}),
    );
    assert!(list.contains(r#""CommonPrefixes":[{"Prefix":"own/sub/"}],"Contents":[{"Key":"own/a<b>&c","LastModified":""#),"{list}");
    let del = raw(
        &mut db,
        &h,
        "DeleteObjects",
        json!({"Bucket":BUCKET,"Delete":{"Objects":[{"Key":"own/a<b>&c","VersionId":"null"},{"Key":"private"}]}}),
    );
    assert_eq!(
        del,
        r#"{"result":{"Deleted":[{"Key":"own/a<b>&c","VersionId":"null"}],"Errors":[{"Key":"private","Code":"AccessDenied","Message":"Access Denied"}],"ResponseMetadata":{"HTTPStatusCode":200}}}"#
    );
    let quiet = raw(
        &mut db,
        &h,
        "DeleteObjects",
        json!({"Bucket":BUCKET,"Delete":{"Objects":[{"Key":"own/b"}],"Quiet":true}}),
    );
    assert_eq!(
        quiet,
        r#"{"result":{"ResponseMetadata":{"HTTPStatusCode":200}}}"#
    );
}
#[test]
fn page_reduction_counts_xml_and_json_separately() {
    let (mut db, h) = fixture();
    for (prefix, ch, count) in [("z", "&", 6), ("y", "\\", 12)] {
        for i in 0..90 {
            db.execute("INSERT INTO objects VALUES('versions-test',?,'text/plain','etag','2020-01-01T00:00:00Z',X'')",[format!("{prefix}{i:02}{}",ch.repeat(1000))]).unwrap();
        }
        let page = call(
            &mut db,
            &h,
            "ListObjectsV2",
            json!({"Bucket":BUCKET,"Prefix":prefix}),
        );
        assert_eq!(page["result"]["KeyCount"], count, "{}", page["error"]);
        assert_eq!(page["result"]["IsTruncated"], true);
    }
}

#[test]
fn listing_limits_and_deletion_validation() {
    let (mut db, h) = fixture();
    for (op, params, code) in [
        (
            "ListObjectsV2",
            json!({"Bucket":BUCKET,"MaxKeys":1001}),
            "InvalidArgument",
        ),
        (
            "ListObjectsV2",
            json!({"Bucket":BUCKET,"MaxKeys":-1}),
            "InvalidArgument",
        ),
        (
            "ListObjectsV2",
            json!({"Bucket":BUCKET,"Prefix":null}),
            "InvalidRequest",
        ),
        (
            "ListObjectsV2",
            json!({"Bucket":BUCKET,"FetchOwner":true}),
            "InvalidRequest",
        ),
        (
            "DeleteObjects",
            json!({"Bucket":BUCKET,"Delete":{"Objects":[]}}),
            "MalformedXML",
        ),
        (
            "DeleteObjects",
            json!({"Bucket":BUCKET,"Delete":{"Objects":[{"Key":"own/b","ETag":"x"}]}}),
            "InvalidRequest",
        ),
        (
            "DeleteObjects",
            json!({"Bucket":BUCKET,"Delete":{"Objects":[{"Key":"own/b","VersionId":""}]}}),
            "InvalidArgument",
        ),
        (
            "DeleteObjects",
            json!({"Bucket":BUCKET,"Delete":{"Objects":[{"Key":"own/\x01"}]}}),
            "InvalidRequest",
        ),
    ] {
        let reply = call(&mut db, &h, op, params);
        assert_eq!(reply["error"]["code"], code, "{reply}");
    }
    let body=br#"{"service":"s3","operation":"ListObjectsV2","parameters":{"Bucket":"versions-test","MaxKeys":-0}}"#;
    let reply = exchange(&mut db, &h, ROLE, REGION, body, None);
    assert_eq!(reply,br#"{"result":{"IsTruncated":false,"KeyCount":0,"Name":"versions-test","Prefix":"","ResponseMetadata":{"HTTPStatusCode":200}}}"#);
}
