use super::{document, xml};
use crate::buckets::{handle, state};
use base64::{Engine, engine::general_purpose::STANDARD};
use http::{Request, Response};
use rusqlite::Connection;
use std::{
    sync::atomic::{AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_core::{
    Host, Task,
    policy::{ADMINISTRATOR, Identities, Policy},
};

#[derive(Default)]
struct Fixture(AtomicU8);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        123
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, buf: &mut [u8]) -> Result<(), String> {
        buf.fill(self.0.fetch_add(1, Ordering::Relaxed));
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
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    state::create(&tx, &Fixture::default(), "example", "us-east-1").unwrap();
    tx.commit().unwrap();
    db
}

fn request(db: &mut Connection, user: &str, body: &str) -> Response<Vec<u8>> {
    let checksum = STANDARD.encode(crc32fast::hash(body.as_bytes()).to_be_bytes());
    let request = Request::post("/example?delete")
        .header("x-amz-checksum-crc32", checksum)
        .body(body.as_bytes().to_vec())
        .unwrap();
    handle(db, &Fixture::default(), user, "us-east-1", &request).unwrap()
}

#[test]
fn parse_complete_shape_before_validating_any_record() {
    let doc = format!(
        "<?xml version='1.0'?><Delete xmlns='{}'><Object><Key>a&amp;<!--x--><![CDATA[b]]></Key></Object><Quiet>true</Quiet></Delete>",
        document::NS
    );
    let (objects, quiet) = document::parse(doc.as_bytes()).unwrap();
    assert!(quiet);
    assert_eq!(objects[0].key, "a&b");
    for body in [
        "<!DOCTYPE Delete><Delete/>",
        "<Delete xmlns='x'/>",
        "<Delete><Object><Key>a</Key><Key>b</Key></Object></Delete>",
        "<Delete><Object xmlns=''><Key>b</Key></Object></Delete>",
        "<Delete><Object><ETag/></Object><Object><Other/></Object></Delete>",
        "<Delete><Quiet/><Quiet/></Delete>",
        "<Delete><Object><Key>a</Key></Object></Delete><Delete/>",
        "<Delete><Object><Key><Child/></Key></Object></Delete>",
        "<Delete><Object><Key>a</Key></Object><?xml?></Delete>",
    ] {
        assert_eq!(
            document::parse(body.as_bytes()).unwrap_err(),
            super::rules::malformed(),
            "{body}"
        );
    }
    for (record, code) in [
        ("<Key/>", "InvalidArgument"),
        ("<Key>a&#10;</Key>", "InvalidArgument"),
        ("<Key>a</Key><VersionId/>", "InvalidArgument"),
        ("<Size/><ETag/>", "NotImplemented"),
    ] {
        let doc = format!("<Delete><Object>{record}</Object></Delete>");
        assert_eq!(document::parse(doc.as_bytes()).unwrap_err().code, code);
    }
    let object = "<Object><Key>a</Key></Object>";
    let many = |count| format!("<Delete>{}</Delete>", object.repeat(count));
    assert_eq!(
        document::parse(many(1000).as_bytes()).unwrap().0.len(),
        1000
    );
    assert_eq!(
        document::parse(many(1001).as_bytes()).unwrap_err(),
        super::rules::malformed()
    );
}

#[test]
fn decisions_are_per_key_and_version_before_bucket_lookup() {
    let mut db = crate::schema::test_db().unwrap();
    let doc = "<Delete><Object><Key>a</Key></Object></Delete>";
    let refused = request(&mut db, "nobody", doc);
    assert_eq!(refused.status(), 200);
    assert_eq!(
        refused.headers()["x-simulator-iam-decision"],
        "implicitDeny"
    );
    assert_eq!(request(&mut db, ADMINISTRATOR, doc).status(), 404);
    let mut db = setup();
    let policy=Policy::parse(br#"{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"s3:DeleteObject","Resource":"arn:aws:s3:::example/b"}}"#).unwrap();
    Identities::new(&mut db).create("writer", &policy).unwrap();
    let doc = "<Delete><Object><Key>b</Key><VersionId>x</VersionId></Object><Object><Key>b</Key></Object></Delete>";
    let reply = request(&mut db, "writer", doc);
    assert_eq!(reply.headers()["x-simulator-iam-decision"], "implicitDeny");
    let expected = format!(
        "{}<DeleteResult xmlns=\"{}\"><Deleted><Key>b</Key></Deleted><Error><Key>b</Key><VersionId>x</VersionId><Code>AccessDenied</Code><Message>Access Denied</Message></Error></DeleteResult>",
        xml::HEADER,
        document::NS
    );
    assert_eq!(reply.body(), expected.as_bytes());
}

#[test]
fn quiet_deletes_marker_and_internal_failure_rolls_back_whole_batch() {
    let mut db = setup();
    db.execute_batch("UPDATE aws_s3_config SET status='Enabled'")
        .unwrap();
    let doc = "<Delete><Object><Key>b</Key></Object></Delete>";
    let added = request(&mut db, ADMINISTRATOR, doc);
    let id: String = db
        .query_row(
            "SELECT version FROM aws_s3_versions WHERE marker=1",
            [],
            |r| r.get(0),
        )
        .unwrap();
    let expected = format!(
        "<DeleteMarker>true</DeleteMarker><DeleteMarkerVersionId>{id}</DeleteMarkerVersionId>"
    );
    assert!(
        std::str::from_utf8(added.body())
            .unwrap()
            .contains(&expected)
    );
    let remove = format!("<Object><Key>b</Key><VersionId>{id}</VersionId></Object>");
    db.execute_batch("CREATE TRIGGER refuse BEFORE INSERT ON aws_s3_versions WHEN NEW.key='stop' BEGIN SELECT RAISE(ABORT,'refused'); END;").unwrap();
    let failed = request(
        &mut db,
        ADMINISTRATOR,
        &format!("<Delete>{remove}<Object><Key>stop</Key></Object></Delete>"),
    );
    assert_eq!(failed.status(), 500);
    let count = |db: &Connection| {
        db.query_row("SELECT count(*) FROM aws_s3_versions", [], |r| {
            r.get::<_, i64>(0)
        })
        .unwrap()
    };
    assert_eq!(count(&db), 1);
    let quiet = request(
        &mut db,
        ADMINISTRATOR,
        &format!("<Delete><Quiet>true</Quiet>{remove}</Delete>"),
    );
    assert_eq!(
        quiet.body(),
        format!(
            "{}<DeleteResult xmlns=\"{}\"></DeleteResult>",
            xml::HEADER,
            document::NS
        )
        .as_bytes()
    );
    assert_eq!(count(&db), 0);
}

#[test]
fn quota_refusal_rolls_back_only_that_keys_import() {
    let mut db = setup();
    db.execute_batch(
        "UPDATE aws_s3_config SET status='Enabled';
    WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<10000)
    INSERT INTO objects SELECT 'example',i,'','','2018-03-01T12:00:00Z',X'' FROM n;",
    )
    .unwrap();
    let doc = "<Delete><Object><Key>1</Key></Object><Object><Key>2</Key><VersionId>null</VersionId></Object><Object><Key>3</Key></Object></Delete>";
    let reply = request(&mut db, ADMINISTRATOR, doc);
    let result = std::str::from_utf8(reply.body()).unwrap();
    assert!(result.contains("<Error><Key>1</Key><Code>ServiceUnavailable</Code>"));
    assert!(result.contains("<Deleted><Key>2</Key><VersionId>null</VersionId></Deleted>"));
    assert!(result.contains("<Deleted><Key>3</Key><DeleteMarker>true</DeleteMarker>"));
    let saved: String = db
        .query_row("SELECT group_concat(key||':'||marker) FROM (SELECT key,marker FROM aws_s3_versions ORDER BY seq)", [], |r| {
            r.get(0)
        })
        .unwrap();
    assert_eq!(saved, "3:0,3:1");
}

fn stack_request(db: &Connection) -> crate::cfn::custom_s3::Request {
    db.execute_batch("INSERT INTO aws_cfn_stacks VALUES('us-east-1','Example','stack','{}');
        INSERT INTO aws_cfn_ownership VALUES('','AWS::S3::Bucket','example','stack');
        INSERT INTO aws_s3_bucket_generations VALUES('example','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa');
        INSERT INTO aws_cfn_custom_buckets VALUES('stack','example','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa');
        INSERT INTO aws_cfn_custom_callbacks VALUES('stack','first','invoke','Create','Example','',123000001,x'00','PENDING',NULL);
        UPDATE aws_s3_config SET status='Enabled';").unwrap();
    crate::cfn::custom_s3::Request {
        stack_id: "stack".into(),
        logical_id: "Example".into(),
        invocation_id: "invoke".into(),
        request_id: "first".into(),
        request_type: "Create".into(),
    }
}

#[test]
fn custom_delete_refusals_are_per_key_and_markers_belong_to_the_invocation() {
    let mut db = setup();
    let host = Fixture::default();
    let scope = stack_request(&db);
    let mut send = |r| handle(&mut db, &host, ADMINISTRATOR, "us-east-1", &r).unwrap();
    let plain = Request::put("/example/foreign")
        .body(b"external".to_vec())
        .unwrap();
    assert_eq!(send(plain).status(), 200);
    let local = Request::put("/example/owned")
        .extension(scope.clone())
        .body(b"local".to_vec())
        .unwrap();
    assert_eq!(send(local).status(), 200);
    let body=b"<Delete><Object><Key>first</Key></Object><Object><Key>foreign</Key></Object><Object><Key>owned</Key></Object></Delete>";
    let batch = Request::post("/example?delete")
        .extension(scope.clone())
        .header(
            "x-amz-checksum-crc32",
            STANDARD.encode(crc32fast::hash(body).to_be_bytes()),
        )
        .body(body.to_vec())
        .unwrap();
    let result = send(batch);
    assert_eq!(result.status(), 200);
    let text = std::str::from_utf8(result.body()).unwrap();
    assert!(text.contains("<Error><Key>foreign</Key><Code>AccessDenied</Code>"));
    assert_eq!(text.matches("<DeleteMarker>true</DeleteMarker>").count(), 2);
    let marker: String = db
        .query_row(
            "SELECT version FROM aws_s3_versions WHERE key='owned' AND marker=1",
            [],
            |r| r.get(0),
        )
        .unwrap();
    let count = |db: &Connection| {
        db.query_row("SELECT count(*) FROM aws_cfn_custom_versions WHERE logical_id='Example' AND request_id='first' AND confirmed=0",[],|r|r.get::<_,i64>(0)).unwrap()
    };
    assert_eq!(count(&db), 3);
    let named = Request::delete(format!("/example/owned?versionId={marker}"))
        .extension(scope.clone())
        .body(vec![])
        .unwrap();
    let reply = handle(&mut db, &host, ADMINISTRATOR, "us-east-1", &named).unwrap();
    assert_eq!(reply.status(), 204);
    assert_eq!(reply.headers()["x-amz-delete-marker"], "true");
    assert_eq!(count(&db), 2);
    let delete = Request::delete("/example/owned")
        .extension(scope)
        .body(vec![])
        .unwrap();
    assert_eq!(
        handle(&mut db, &host, ADMINISTRATOR, "us-east-1", &delete)
            .unwrap()
            .status(),
        204
    );
    assert_eq!(count(&db), 3);
    assert_eq!(
        db.query_row("SELECT key FROM objects", [], |r| r.get::<_, String>(0))
            .unwrap(),
        "foreign"
    );
}

#[test]
fn unacknowledged_custom_write_rolls_back_the_object_and_version() {
    let mut db = setup();
    let scope = stack_request(&db);
    db.execute_batch("CREATE TRIGGER skip_claim BEFORE INSERT ON aws_cfn_custom_versions BEGIN SELECT RAISE(IGNORE); END;").unwrap();
    let upload = Request::put("/example/owned")
        .extension(scope)
        .body(b"local".to_vec())
        .unwrap();
    assert_eq!(
        handle(
            &mut db,
            &Fixture::default(),
            ADMINISTRATOR,
            "us-east-1",
            &upload
        )
        .unwrap()
        .status(),
        500
    );
    for table in ["objects", "aws_s3_versions", "aws_cfn_custom_versions"] {
        assert_eq!(
            db.query_row(&format!("SELECT count(*) FROM {table}"), [], |r| r
                .get::<_, i64>(0))
                .unwrap(),
            0
        );
    }
}
