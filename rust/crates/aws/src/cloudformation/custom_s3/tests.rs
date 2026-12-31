use super::*;
use crate::{
    buckets::state,
    cfn::{
        records::{Record, Resource},
        s3,
    },
};
use std::{
    sync::atomic::{AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_core::Task;
#[derive(Default)]
struct Fixture(AtomicU8);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, b: &mut [u8]) -> Result<(), String> {
        b.fill(self.0.fetch_add(1, Ordering::Relaxed));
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

fn setup(tx: &Transaction<'_>) -> Fixture {
    let host = Fixture::default();
    state::create(tx, &host, "example", "us-east-1").unwrap();
    tx.execute_batch("INSERT INTO aws_cfn_stacks VALUES('us-east-1','Example','stack','{}');
        INSERT INTO aws_cfn_ownership VALUES('','AWS::S3::Bucket','example','stack');
        INSERT INTO aws_s3_bucket_generations VALUES('example','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa');
        INSERT INTO aws_cfn_custom_buckets VALUES('stack','example','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa');").unwrap();
    host
}

fn issue(tx: &Transaction<'_>, logical: &str, id: &str, kind: &str) -> Request {
    tx.execute("INSERT INTO aws_cfn_custom_callbacks VALUES('stack',?,'invoke',?,?,'',1000001,x'00','PENDING',NULL)",(id,kind,logical)).unwrap();
    Request {
        stack_id: "stack".into(),
        request_id: id.into(),
        invocation_id: "invoke".into(),
        logical_id: logical.into(),
        request_type: kind.into(),
    }
}

fn put(tx: &Transaction<'_>, h: &Fixture, r: &Request) -> Version {
    let owner = writer(tx, h, Some(r), "example", "key", "", false).unwrap();
    let v = versions::put(
        tx,
        h,
        "example",
        "key",
        versions::Write {
            data: b"object",
            attributes: "{}",
            ..Default::default()
        },
    )
    .unwrap();
    claim(tx, owner, "example", "key", &v).unwrap();
    v
}

#[test]
fn active_invocation_and_generation_are_both_required() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let host = setup(&tx);
    let req = issue(&tx, "Resource", "first", "Create");
    let check = |r| writer(&tx, &host, r, "example", "key", "", false).map(|w| w.is_some());
    assert!(!check(None).unwrap());
    assert!(check(Some(&req)).unwrap());
    assert!(
        writer(&tx, &host, Some(&req), "other", "key", "", false)
            .unwrap()
            .is_none()
    );
    let other = Request {
        invocation_id: "other".into(),
        ..req.clone()
    };
    assert_eq!(check(Some(&other)).unwrap_err().code, "AccessDenied");
    tx.execute(
        "UPDATE aws_s3_bucket_generations SET generation='bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb'",
        [],
    )
    .unwrap();
    assert_eq!(
        check(Some(&req)).unwrap_err().message,
        "The stack no longer owns this bucket generation."
    );
    tx.execute("UPDATE aws_cfn_custom_callbacks SET deadline=1000000", [])
        .unwrap();
    assert_eq!(
        check(Some(&req)).unwrap_err().message,
        "The custom resource request is no longer pending."
    );
    tx.execute(
        "UPDATE aws_cfn_custom_callbacks SET deadline=1000001,state='SUCCESS'",
        [],
    )
    .unwrap();
    assert_eq!(check(Some(&req)).unwrap_err().code, "AccessDenied");
}

#[test]
fn unversioned_handoff_replaces_only_a_stack_claim() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let h = setup(&tx);
    let a = issue(&tx, "A", "first", "Create");
    let b = issue(&tx, "B", "next", "Create");
    assert_eq!(put(&tx, &h, &a).id, "");
    put(&tx, &h, &b);
    let row: (i64, String) = tx
        .query_row(
            "SELECT count(*),logical_id FROM aws_cfn_custom_versions",
            [],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .unwrap();
    assert_eq!(row, (1, "B".into()));
    assert!(writer(&tx, &h, Some(&a), "example", "key", "null", true).is_err());
    assert!(writer(&tx, &h, Some(&a), "example", "key", "", true).is_ok());
    tx.execute_batch("INSERT INTO objects VALUES('example','legacy','text/plain','old','2018-03-01T12:00:00Z',X'61');").unwrap();
    assert_eq!(
        writer(&tx, &h, Some(&a), "example", "legacy", "", false)
            .unwrap_err()
            .message,
        "The custom resource does not own this object version."
    );
    assert!(claim(&tx, Some(&a), "example", "missing", &Version::default()).is_err());
}

#[test]
fn suspended_deletion_checks_both_latest_and_null() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let h = setup(&tx);
    let a = issue(&tx, "A", "first", "Create");
    let b = issue(&tx, "B", "next", "Create");
    put(&tx, &h, &a);
    tx.execute("UPDATE aws_s3_config SET status='Enabled'", [])
        .unwrap();
    let latest = put(&tx, &h, &b);
    tx.execute("UPDATE aws_s3_config SET status='Suspended'", [])
        .unwrap();
    for r in [&a, &b] {
        assert_eq!(
            writer(&tx, &h, Some(r), "example", "key", "", true)
                .unwrap_err()
                .code,
            "AccessDenied"
        );
    }
    assert!(writer(&tx, &h, Some(&b), "example", "key", &latest.id, true).is_ok());
    assert!(writer(&tx, &h, Some(&b), "example", "key", "", false).is_err());
    assert!(writer(&tx, &h, Some(&a), "example", "key", "", false).is_ok());
}

#[test]
fn cleanup_requires_confirmation_of_the_exact_delete() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let h = setup(&tx);
    tx.execute("UPDATE aws_s3_config SET status='Enabled'", [])
        .unwrap();
    let start = issue(&tx, "A", "first", "Create");
    put(&tx, &h, &start);
    let end = issue(&tx, "A", "end", "Delete");
    let owner = writer(&tx, &h, Some(&end), "example", "key", "", true).unwrap();
    let marker = versions::delete(&tx, &h, "example", "key", "").unwrap();
    claim(&tx, owner, "example", "key", &marker).unwrap();
    let stack = Record {
        id: "stack".into(),
        ..Default::default()
    };
    let bucket = Resource {
        physical_id: "example".into(),
        ..Default::default()
    };
    let previous = issue(&tx, "A", "previous", "Delete");
    confirm_delete(&tx, &previous).unwrap();
    assert_eq!(
        s3::remove(&tx, &stack, &bucket).unwrap_err().0,
        "ValidationError"
    );
    confirm_delete(&tx, &end).unwrap();
    s3::remove(&tx, &stack, &bucket).unwrap();
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_cfn_custom_versions", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}
