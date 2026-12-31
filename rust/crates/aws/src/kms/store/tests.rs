use super::*;
use std::{
    sync::atomic::{AtomicU8, Ordering::Relaxed},
    time::Duration,
};
use tenka_sim_core::Task;

const REGION: &str = "us-east-1";
const NOW: i64 = 1_700_000_000_123;
const WEEK: i64 = 7 * 86_400_000;

struct Clock(i64, AtomicU8);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        self.0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, buf: &mut [u8]) -> std::result::Result<(), String> {
        buf.fill(self.1.fetch_add(1, Relaxed));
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

fn fixture() -> (Connection, Clock, Input) {
    let mut db = crate::schema::test_db().unwrap();
    let clock = Clock(NOW, AtomicU8::new(0));
    let mut input = Input {
        description: "東".repeat(8192),
        pending_window_in_days: 7,
        ..Input::default()
    };
    let meta = &run(&mut db, &clock, REGION, "CreateKey", &input).unwrap()["KeyMetadata"];
    input.key_id = meta["KeyId"].as_str().unwrap().to_string();
    assert_eq!(input.key_id, "01010101-0101-4101-8101-010101010101");
    assert_eq!(meta["Arn"], arn(REGION, &input.key_id));
    assert_eq!(meta["CreationDate"], 1_700_000_000.123);
    assert_eq!(meta["Enabled"], true);
    assert_eq!(meta["MultiRegion"], false);
    assert_eq!(meta["Description"], input.description);
    assert_eq!(meta.as_object().unwrap().len(), 13);
    assert_eq!(
        meta,
        &run(&mut db, &clock, REGION, "DescribeKey", &input).unwrap()["KeyMetadata"]
    );
    (db, clock, input)
}

#[test]
fn validate_identifiers_policy_and_row_integrity() {
    let (mut db, clock, mut input) = fixture();
    let key = &input.key_id;
    assert_eq!(id(REGION, &arn(REGION, key)).unwrap(), key);
    assert!(id("us-west-2", &arn(REGION, key)).is_err());
    assert!(id("us-west-1", key).is_err());
    assert!(!uuid(&key.replace("-4", "-3")));
    assert!(!uuid(&key.replace("-8", "-c")));
    assert_eq!(
        run(&mut db, &clock, REGION, "GetKeyPolicy", &input).unwrap(),
        json!({"Policy":DEFAULT_POLICY,"PolicyName":"default"})
    );
    input.description.push('東');
    assert_eq!(
        run(&mut db, &clock, REGION, "CreateKey", &input)
            .unwrap_err()
            .0,
        "ValidationException"
    );
    db.execute("UPDATE aws_kms_keys SET policy='{}'", [])
        .unwrap();
    assert_eq!(
        run(&mut db, &clock, REGION, "DescribeKey", &input)
            .unwrap_err()
            .0,
        "KMSInternalException"
    );
}

#[test]
fn list_marker_bound_to_region_and_lookahead_validated() {
    let (mut db, clock, mut input) = fixture();
    let second = run(&mut db, &clock, REGION, "CreateKey", &input).unwrap();
    input.limit = 1;
    let page = run(&mut db, &clock, REGION, "ListKeys", &input).unwrap();
    assert_eq!(page["Keys"][0]["KeyId"], input.key_id);
    assert_eq!(page["Truncated"], true);
    input.marker = page["NextMarker"].as_str().unwrap().to_owned();
    assert!(input.marker.starts_with("kms1."));
    assert!(run(&mut db, &clock, "us-west-2", "ListKeys", &input).is_err());
    let page = run(&mut db, &clock, REGION, "ListKeys", &input).unwrap();
    assert_eq!(page["Keys"][0]["KeyId"], second["KeyMetadata"]["KeyId"]);
    assert_eq!(page["Truncated"], false);
    assert!(page.get("NextMarker").is_none());
    input.marker.clear();
    db.execute(
        "UPDATE aws_kms_keys SET key_id='bad' WHERE key_id<>?",
        [input.key_id.as_str()],
    )
    .unwrap();
    assert_eq!(
        run(&mut db, &clock, REGION, "ListKeys", &input)
            .unwrap_err()
            .0,
        "KMSInternalException"
    );
}

#[test]
fn pending_deletion_retains_metadata_and_cancels_to_disabled() {
    let (mut db, mut clock, mut input) = fixture();
    input.key_id = arn(REGION, &input.key_id);
    for n in [6, 31] {
        input.pending_window_in_days = n;
        assert_eq!(
            run(&mut db, &clock, REGION, "ScheduleKeyDeletion", &input)
                .unwrap_err()
                .0,
            "ValidationException"
        );
    }
    input.pending_window_in_days = 7;
    let scheduled = run(&mut db, &clock, REGION, "ScheduleKeyDeletion", &input).unwrap();
    assert_eq!(
        scheduled,
        json!({"KeyId":input.key_id,"PendingWindowInDays":7,"KeyState":"PendingDeletion","DeletionDate":seconds(NOW+WEEK)})
    );
    clock.0 += WEEK - 1;
    for op in ["EnableKey", "DisableKey", "ScheduleKeyDeletion"] {
        assert_eq!(
            run(&mut db, &clock, REGION, op, &input).unwrap_err().0,
            "KMSInvalidStateException"
        );
    }
    let metadata = &run(&mut db, &clock, REGION, "DescribeKey", &input).unwrap()["KeyMetadata"];
    assert_eq!(metadata["DeletionDate"], scheduled["DeletionDate"]);
    assert_eq!(metadata["KeyState"], "PendingDeletion");
    assert_eq!(metadata["Enabled"], false);
    assert_eq!(
        run(&mut db, &clock, REGION, "CancelKeyDeletion", &input).unwrap(),
        json!({"KeyId":input.key_id})
    );
    clock.0 += 1;
    let metadata = &run(&mut db, &clock, REGION, "DescribeKey", &input).unwrap()["KeyMetadata"];
    assert_eq!(metadata["KeyState"], "Disabled");
    assert!(metadata.get("DeletionDate").is_none());
    assert!(
        run(&mut db, &clock, REGION, "EnableKey", &input)
            .unwrap()
            .is_null()
    );
}

#[test]
fn reaping_is_atomic_and_survives_a_rejected_cancel() {
    let (mut db, mut clock, input) = fixture();
    db.execute_batch(include_str!(
        "../../../../../generated/schema/source-aws_kms_aliases.sql"
    ))
    .unwrap();
    db.execute_batch("INSERT INTO aws_kms_alias_state VALUES('us-east-1',1,zeroblob(32));
        INSERT INTO aws_kms_aliases SELECT region,'alias/local',key_id,created,created,created FROM aws_kms_keys;
        INSERT INTO aws_kms_grants SELECT region,key_id,'grant','role','role-id','',created FROM aws_kms_keys;
        CREATE TRIGGER refused BEFORE DELETE ON aws_kms_grants BEGIN SELECT RAISE(IGNORE); END;").unwrap();
    run(&mut db, &clock, REGION, "ScheduleKeyDeletion", &input).unwrap();
    clock.0 += WEEK;
    let counts = |db: &Connection| {
        db.query_row(
            "SELECT revision,(SELECT count(*) FROM aws_kms_aliases),
        (SELECT count(*) FROM aws_kms_grants),(SELECT count(*) FROM aws_kms_keys),
        (SELECT count(*) FROM aws_kms_pending_deletions) FROM aws_kms_alias_state",
            [],
            |r| {
                Ok([
                    r.get::<_, i64>(0)?,
                    r.get(1)?,
                    r.get(2)?,
                    r.get(3)?,
                    r.get(4)?,
                ])
            },
        )
        .unwrap()
    };
    assert_eq!(
        run(&mut db, &clock, REGION, "CancelKeyDeletion", &input)
            .unwrap_err()
            .0,
        "KMSInternalException"
    );
    assert_eq!(counts(&db), [1, 1, 1, 1, 1]);
    db.execute_batch("DROP TRIGGER refused").unwrap();
    assert_eq!(
        run(&mut db, &clock, REGION, "CancelKeyDeletion", &input)
            .unwrap_err()
            .0,
        "NotFoundException"
    );
    assert_eq!(counts(&db), [2, 0, 0, 0, 0]);
}

#[test]
fn reject_ignored_enable_and_extra_trigger_writes() {
    let (mut db, clock, input) = fixture();
    db.execute_batch(
        "CREATE TRIGGER refused BEFORE UPDATE ON aws_kms_keys BEGIN SELECT RAISE(IGNORE); END;",
    )
    .unwrap();
    assert!(run(&mut db, &clock, REGION, "DisableKey", &input).is_err());
    db.execute_batch("DROP TRIGGER refused;
        CREATE TRIGGER extra AFTER INSERT ON aws_kms_pending_deletions BEGIN UPDATE aws_kms_keys SET description=''; END;").unwrap();
    assert!(run(&mut db, &clock, REGION, "ScheduleKeyDeletion", &input).is_err());
    let key = read(&db, REGION, &input.key_id).unwrap();
    assert_eq!(key.state, "Enabled");
    assert_eq!(key.description, input.description);
}

#[test]
fn quota_is_global_and_deadlines_free_capacity_before_create() {
    let (mut db, mut clock, input) = fixture();
    run(&mut db, &clock, REGION, "ScheduleKeyDeletion", &input).unwrap();
    db.execute_batch("WITH RECURSIVE nums(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM nums WHERE n<999)
        INSERT INTO aws_kms_keys SELECT 'us-west-2',printf('a0000000-0000-4000-8000-%012d',n),'',
        created,'Enabled',zeroblob(32),0,policy FROM aws_kms_keys CROSS JOIN nums WHERE region='us-east-1'").unwrap();
    assert_eq!(
        run(&mut db, &clock, REGION, "CreateKey", &input)
            .unwrap_err()
            .0,
        "LimitExceededException"
    );
    clock.0 += WEEK;
    run(&mut db, &clock, REGION, "CreateKey", &input).unwrap();
    let aliases: bool = db
        .query_row(
            "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='aws_kms_aliases')",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert!(!aliases);
    assert!(matches!(
        read(&db, REGION, &input.key_id),
        Err(Error("NotFoundException", _))
    ));
}

#[test]
fn concrete_decrypt_mismatch_does_not_reap_expired_keys() {
    use crate::kms::crypto;
    use base64::{Engine, engine::general_purpose::STANDARD};

    let (mut db, mut clock, mut input) = fixture();
    input.plaintext = b"fixture".to_vec();
    let blob = crypto::run(&mut db, &clock, REGION, "Encrypt", &input, &mut |_, _| true).unwrap();
    input.ciphertext_blob = STANDARD
        .decode(blob["CiphertextBlob"].as_str().unwrap())
        .unwrap();
    run(&mut db, &clock, REGION, "ScheduleKeyDeletion", &input).unwrap();
    let original = std::mem::replace(
        &mut input.key_id,
        "11111111-1111-4111-8111-111111111111".into(),
    );
    clock.0 += WEEK;

    assert_eq!(
        crypto::run(&mut db, &clock, REGION, "Decrypt", &input, &mut |_, _| true)
            .unwrap_err()
            .0,
        "IncorrectKeyException"
    );
    assert_eq!(
        read(&db, REGION, &original).unwrap().state,
        "PendingDeletion"
    );
    input.key_id = original;
    assert_eq!(
        crypto::run(&mut db, &clock, REGION, "Decrypt", &input, &mut |_, _| true)
            .unwrap_err()
            .0,
        "NotFoundException"
    );
}
