use super::*;
use std::{
    sync::atomic::{AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_core::Task;

const REGION: &str = "us-east-1";
const ROLE: &str = "arn:aws:iam::000000000000:role/reader";
#[derive(Default)]
struct Local(AtomicU8);
impl Host for Local {
    fn unix_millis(&self) -> i64 {
        1_730_000_000_123
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
        b.fill(self.0.fetch_add(1, Ordering::Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {
        panic!()
    }
    fn sleep(&self, _: Duration) -> Task {
        panic!()
    }
    fn spawn(&self, _: Task) {
        panic!()
    }
}
fn fixture() -> (rusqlite::Connection, Local, Input) {
    let mut db = crate::schema::test_db().unwrap();
    let host = Local::default();
    db.execute(
        "INSERT OR IGNORE INTO aws_kms_grant_signer VALUES(1,zeroblob(32))",
        [],
    )
    .unwrap();
    let key = store::run(&mut db, &host, REGION, "CreateKey", &Input::default()).unwrap();
    db.execute(
        "INSERT INTO aws_iam_roles VALUES('reader','id1','{}','2025-01-01T00:00:00Z','',3600,0)",
        [],
    )
    .unwrap();
    (
        db,
        host,
        Input {
            key_id: key["KeyMetadata"]["KeyId"].as_str().unwrap().into(),
            name: "one".into(),
            grantee_principal: ROLE.into(),
            operations: vec!["DescribeKey".into()],
            limit: 1,
            ..Default::default()
        },
    )
}

#[test]
fn named_retry_refreshes_token_and_revocation_invalidates_both() {
    let (mut db, host, mut input) = fixture();
    let tx = db.transaction().unwrap();
    let key = input.key_id.clone();
    let first = run(&tx, &host, REGION, &key, "CreateGrant", &input).unwrap();
    let second = run(&tx, &host, REGION, &key, "CreateGrant", &input).unwrap();
    assert_eq!(first["GrantId"], second["GrantId"]);
    assert_ne!(first["GrantToken"], second["GrantToken"]);
    input.grant_id = first["GrantId"].as_str().unwrap().into();
    let tokens = [first, second].map(|v| v["GrantToken"].as_str().unwrap().to_owned());
    assert!(allows(&tx, REGION, &key, "id1", &tokens, true).unwrap());
    assert!(!allows(&tx, REGION, &key, "id2", &tokens, false).unwrap());
    assert!(allows(&tx, REGION, &key, "id1", &[], true).unwrap());
    assert_eq!(
        run(&tx, &host, REGION, &key, "RevokeGrant", &input).unwrap(),
        Value::Null
    );
    assert!(!allows(&tx, REGION, &key, "id1", &tokens, false).unwrap());
    assert!(!allows(&tx, REGION, &key, "id1", &[], true).unwrap());
    assert!(allows(&tx, REGION, &key, "id1", &[], false).unwrap());
    assert!(matches!(
        run(&tx, &host, REGION, &key, "RevokeGrant", &input),
        Err(Error("NotFoundException", _))
    ));
}

#[test]
fn marker_scope_and_role_incarnation() {
    let (mut db, host, mut input) = fixture();
    let tx = db.transaction().unwrap();
    let id = input.key_id.clone();
    let a = run(&tx, &host, REGION, &id, "CreateGrant", &input).unwrap();
    tx.execute("UPDATE aws_iam_roles SET role_id='id2'", [])
        .unwrap();
    let b = run(&tx, &host, REGION, &id, "CreateGrant", &input).unwrap();
    assert_ne!(a["GrantId"], b["GrantId"]);
    let list = run(&tx, &host, REGION, &id, "ListGrants", &input).unwrap();
    assert_eq!(list["Truncated"], true);
    assert_eq!(list["Grants"][0]["GrantId"], a["GrantId"]);
    input.marker = list["NextMarker"].as_str().unwrap().into();
    assert!(matches!(
        allows(
            &tx,
            REGION,
            &id,
            "id1",
            std::slice::from_ref(&input.marker),
            false
        ),
        Err(Error("InvalidGrantTokenException", _))
    ));
    let second = run(&tx, &host, REGION, &id, "ListGrants", &input).unwrap();
    assert_eq!(second["Grants"][0]["GrantId"], b["GrantId"]);
    assert_eq!(second["Truncated"], false);
    input.limit = 2;
    assert!(matches!(
        run(&tx, &host, REGION, &id, "ListGrants", &input),
        Err(Error("InvalidMarkerException", _))
    ));
}

#[test]
fn trigger_side_effects_must_rollback() {
    let (mut db, host, input) = fixture();
    db.execute_batch("CREATE TRIGGER extra AFTER INSERT ON aws_kms_grants BEGIN UPDATE aws_kms_grants SET name='other'; END;").unwrap();
    let tx = db.transaction().unwrap();
    assert!(matches!(
        run(&tx, &host, REGION, &input.key_id, "CreateGrant", &input),
        Err(Error("KMSInternalException", _))
    ));
    tx.rollback().unwrap();
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_kms_grants", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}
