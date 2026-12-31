use super::{Connection, Failure};
use super::{Host, Identities, Operation, state, xml};
use std::time::Duration;
use tenka_sim_core::{
    Task,
    policy::{Decision, Policy},
    schema::Result,
};

struct Fixture;
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        123
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, _: &mut [u8]) -> std::result::Result<(), String> {
        panic!("unexpected random")
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
}

#[test]
fn config_and_bucket_commit_together() -> Result<()> {
    let mut db = crate::schema::test_db()?;
    db.execute_batch("CREATE TRIGGER deny_config BEFORE INSERT ON aws_s3_config BEGIN SELECT RAISE(ABORT,'refused'); END;")?;
    assert_eq!(
        create(&mut db, "example", "us-east-1").unwrap_err().code,
        "InternalError"
    );
    assert!(state::list(&db, &Fixture).unwrap().is_empty());
    db.execute_batch("DROP TRIGGER deny_config")?;
    create(&mut db, "example", "us-east-1").unwrap();
    assert_eq!(
        state::list(&db, &Fixture).unwrap()[0].created,
        "1970-01-01T00:00:00.123Z"
    );
    let initialized:bool=db.query_row("SELECT status='' AND default_storage_class='STANDARD' AND json_extract(public_access,'$.BlockPublicAcls')=1 FROM aws_s3_config WHERE bucket='example'",[],|r|r.get(0))?;
    assert!(initialized);
    for (region, reason) in [
        ("us-east-1", "BucketAlreadyOwnedByYou"),
        ("us-west-2", "BucketAlreadyExists"),
    ] {
        assert_eq!(create(&mut db, "example", region).unwrap_err().code, reason);
    }
    delete(&mut db, "example").unwrap();
    assert!(!db.prepare("SELECT 1 FROM aws_s3_config")?.exists([])?);
    assert_eq!(delete(&mut db, "example").unwrap_err().code, "NoSuchBucket");
    Ok(())
}

#[test]
fn deletion_considers_each_storage_family() -> Result<()> {
    let mut db = crate::schema::test_db()?;
    create(&mut db, "example", "us-east-1").unwrap();
    for sql in [
        "INSERT INTO objects VALUES('example','k','','','',x'')",
        "INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data) VALUES('example','k','v',1,'','','',x'')",
        "INSERT INTO aws_s3_uploads(id,bucket,key,content_type,initiated) VALUES('id','example','k','','')",
    ] {
        db.execute_batch(sql)?;
        assert_eq!(
            delete(&mut db, "example").unwrap_err().code,
            "BucketNotEmpty"
        );
        db.execute_batch(
            "DELETE FROM objects; DELETE FROM aws_s3_versions; DELETE FROM aws_s3_uploads;",
        )?;
    }
    delete(&mut db, "example").unwrap();
    Ok(())
}

#[test]
fn bucket_grant_does_not_allow_account_listing() -> Result<()> {
    let mut db = crate::schema::test_db()?;
    let mut identities = Identities::new(&mut db);
    identities.create("alice",&Policy::parse(br#"{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"s3:*","Resource":"arn:aws:s3:::example"}}"#)?)?;
    for (op, name, expected) in [
        (Operation::Create, "example", Decision::Allowed),
        (Operation::Delete, "example", Decision::Allowed),
        (Operation::Create, "another", Decision::ImplicitDeny),
        (Operation::List, "", Decision::ImplicitDeny),
    ] {
        let (action, resource) = op.permission(name);
        assert_eq!(identities.decision("alice", action, &resource)?, expected);
    }
    Ok(())
}

#[test]
fn configuration_uses_last_direct_constraint() {
    assert_eq!(xml::region(b"").unwrap(), "us-east-1");
    let start = r#"<CreateBucketConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><LocationConstraint>bad</LocationConstraint><LocationConstraint>"#;
    let end = "</LocationConstraint></CreateBucketConfiguration>";
    let mut doc = format!("{start}us-<![CDATA[west]]>-2{end}");
    assert_eq!(xml::region(doc.as_bytes()).unwrap(), "us-west-2");
    assert_eq!(
        xml::region(format!("{start} us-west-2{end}").as_bytes())
            .unwrap_err()
            .code,
        "InvalidLocationConstraint"
    );
    assert_eq!(
        xml::region(format!("{start}{end}").as_bytes())
            .unwrap_err()
            .code,
        "MalformedXML"
    );
    doc.push_str(&" ".repeat(4096 - doc.len()));
    assert_eq!(xml::region(doc.as_bytes()).unwrap(), "us-west-2");
    doc.push(' ');
    assert_eq!(
        xml::region(doc.as_bytes()).unwrap_err().code,
        "MalformedXML"
    );
}

fn create(db: &mut Connection, name: &str, region: &str) -> std::result::Result<(), Failure> {
    let tx = db.transaction().unwrap();
    state::create(&tx, &Fixture, name, region)?;
    tx.commit().unwrap();
    Ok(())
}
fn delete(db: &mut Connection, name: &str) -> std::result::Result<(), Failure> {
    let tx = db.transaction().unwrap();
    state::delete(&tx, name)?;
    tx.commit().unwrap();
    Ok(())
}

#[test]
fn list_query_and_header_precedence() -> Result<()> {
    let mut db = crate::schema::test_db()?;
    let mut check =
        |query: &str, header: &str, expected: Option<&str>, decision: Option<Decision>| {
            let request = http::Request::get(format!("/?{query}"))
                .header(header, "x")
                .body(Vec::new())
                .unwrap();
            let mut call = super::Call {
                target: super::Target::Bucket(Operation::List),
                extra: Default::default(),
                utf8: true,
                name: "",
                principal: tenka_sim_core::policy::ADMINISTRATOR,
                request: &request,
                params: super::query(request.uri().query().unwrap()),
                decision: None,
                audit: None,
            };
            let result = call.execute(&mut db, &Fixture);
            assert_eq!(call.decision, decision);
            if let Some(message) = expected {
                assert_eq!(
                    result.unwrap_err(),
                    Failure::unsupported(message.to_owned())
                );
            } else {
                assert_eq!(result.unwrap().status(), 200);
            }
        };
    let allowed = Some(Decision::Allowed);
    check(
        &format!("{}bad=1", "&".repeat(9999)),
        "accept",
        Some("Unsupported S3 query: bad"),
        None,
    );
    check(
        &format!("{}bad=1", "&".repeat(10000)),
        "accept",
        None,
        allowed,
    );
    for key in [
        "uploads",
        "uploadId",
        "partNumber",
        "max-parts",
        "part-number-marker",
        "max-uploads",
        "upload-id-marker",
    ] {
        check(
            key,
            "X-Amz-Checksum-Sha256",
            Some("Unsupported header: X-Amz-Checksum-Sha256"),
            allowed,
        );
    }
    check(
        "uploads",
        "X-Amz-Sdk-Checksum-Algorithm",
        Some("Unsupported header: X-Amz-Sdk-Checksum-Algorithm"),
        allowed,
    );
    check(
        "versioning",
        "X-Amz-Checksum-Sha256",
        Some("Unsupported ListBuckets query: versioning"),
        allowed,
    );
    check("x-id", "X-Amz-Checksum-Sha256", None, allowed);
    Ok(())
}
