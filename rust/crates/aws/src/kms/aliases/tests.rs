// SPDX-License-Identifier: MIT
use super::*;
use std::time::Duration;
use tenka_sim_core::Task;

const REGION: &str = "us-east-1";
const A: &str = "11111111-1111-4111-8111-111111111111";
const B: &str = "22222222-2222-4222-8222-222222222222";

struct Clock(i64);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        self.0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(9);
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
    fn log(&self, _: &str) {}
}
fn database() -> Connection {
    seed(Connection::open_in_memory().unwrap())
}

fn seed(db: Connection) -> Connection {
    db.execute_batch(include_str!("../../../../../generated/schema/default.sql"))
        .unwrap();
    for id in [A, B] {
        db.execute(
            "INSERT INTO aws_kms_keys VALUES(?,?,'',1.0,'Enabled',zeroblob(32),0,?)",
            params![REGION, id, store::DEFAULT_POLICY],
        )
        .unwrap();
    }
    db
}
fn request(name: &str, id: &str) -> Input {
    Input {
        alias_name: name.into(),
        target_key_id: id.into(),
        limit: 50,
        ..Default::default()
    }
}
fn execute(db: &mut Connection, op: &str, i: &Input) -> Result<Value> {
    run(db, &Clock(12345), REGION, op, i, &mut |_, _| true)
}
fn add(db: &mut Connection, name: &str) {
    assert_eq!(
        execute(db, "CreateAlias", &request(name, A)).unwrap(),
        Value::Null
    )
}
fn revision(db: &Connection) -> i64 {
    db.query_row(
        "SELECT revision FROM aws_kms_alias_state WHERE region=?",
        [REGION],
        |r| r.get(0),
    )
    .unwrap()
}

#[test]
fn cold_failures_undo_schema_and_cursor_state() {
    let mut db = database();
    for name in [
        "alias/",
        "alias/aws/owned",
        "alias/日本語",
        "alias/with space",
        &format!("alias/{}", "x".repeat(251)),
    ] {
        assert_eq!(
            execute(&mut db, "CreateAlias", &request(name, A))
                .unwrap_err()
                .0,
            "InvalidAliasNameException"
        );
    }
    assert!(customer(&format!("alias/{}", "x".repeat(250))));
    assert_eq!(
        execute(&mut db, "CreateAlias", &request("alias/a", "alias/b"))
            .unwrap_err()
            .0,
        "ValidationException"
    );
    let mut count = 0;
    let e = run(
        &mut db,
        &Clock(1),
        REGION,
        "CreateAlias",
        &request("alias/x", A),
        &mut |_, _| {
            count += 1;
            count < 2
        },
    )
    .unwrap_err();
    assert_eq!(e.0, "AccessDeniedException");
    assert_eq!(count, 2);
    assert_eq!(db.query_row("SELECT count(*) FROM sqlite_master WHERE name IN ('aws_kms_aliases','aws_kms_alias_state')",[],|r|r.get::<_,i64>(0)).unwrap(),0);
}

#[test]
fn retarget_checks_both_keys_and_preserves_time_on_clock_regression() {
    let mut db = database();
    add(&mut db, "alias/Team-1/docs");
    let input = request("alias/Team-1/docs", &store::arn(REGION, B));
    let mut seen = Vec::new();
    assert_eq!(
        run(
            &mut db,
            &Clock(1000),
            REGION,
            "UpdateAlias",
            &input,
            &mut |action, resource| {
                assert_eq!(action, "kms:UpdateAlias");
                seen.push(resource.to_owned());
                seen.len() != 3
            }
        )
        .unwrap_err()
        .0,
        "AccessDeniedException"
    );
    assert_eq!(
        seen,
        [
            arn(REGION, &input.alias_name),
            store::arn(REGION, A),
            store::arn(REGION, B)
        ]
    );
    assert_eq!(revision(&db), 1);
    let page = execute(&mut db, "ListAliases", &request("", "")).unwrap();
    assert_eq!(page["Aliases"][0]["TargetKeyId"], A);
    run(
        &mut db,
        &Clock(1000),
        REGION,
        "UpdateAlias",
        &input,
        &mut |_, _| true,
    )
    .unwrap();
    let page = execute(
        &mut db,
        "ListAliases",
        &Input {
            key_id: store::arn(REGION, B),
            limit: 1,
            ..Default::default()
        },
    )
    .unwrap();
    assert_eq!(
        page,
        json!({"Aliases":[{"AliasArn":seen[0],"AliasName":input.alias_name,"CreationDate":12.345,"LastUpdatedDate":12.345,"TargetKeyId":B}],"Truncated":false})
    );
    let tx = db.transaction().unwrap();
    assert_eq!(crypto_key(&tx, REGION, &input.alias_name).unwrap(), B);
    assert_eq!(crypto_key(&tx, REGION, &seen[0]).unwrap(), B);
    assert_eq!(crypto_key(&tx, REGION, &store::arn(REGION, A)).unwrap(), A);
    assert!(crypto_key(&tx, REGION, &arn("us-west-2", &input.alias_name)).is_err());
    tx.rollback().unwrap();
    execute(&mut db, "DeleteAlias", &input).unwrap();
    assert_eq!(revision(&db), 3);
    assert_eq!(
        execute(&mut db, "DeleteAlias", &input).unwrap_err().0,
        "NotFoundException"
    );
}

#[test]
fn marker_pins_order_region_filter_limit_and_revision() {
    let mut db = database();
    for name in ["alias/c", "alias/a", "alias/b"] {
        add(&mut db, name)
    }
    let mut input = Input {
        limit: 1,
        ..Default::default()
    };
    let first = execute(&mut db, "ListAliases", &input).unwrap();
    assert_eq!(first["Aliases"][0]["AliasName"], "alias/a");
    assert_eq!(first["Truncated"], true);
    input.marker = first["NextMarker"].as_str().unwrap().into();
    assert_eq!(
        input.marker,
        "kmsa1.eyJSZWdpb24iOiJ1cy1lYXN0LTEiLCJGaWx0ZXIiOiIiLCJMaW1pdCI6MSwiUmV2aXNpb24iOjMsIkFmdGVyIjoiYWxpYXMvYSJ9.XgFDYFIE9sZ4YcKd8aDvMF4f9eEZxW9Y1gjjhSku0k8"
    );
    assert_eq!(
        execute(&mut db, "ListAliases", &input).unwrap()["Aliases"][0]["AliasName"],
        "alias/b"
    );
    assert_eq!(
        run(
            &mut db,
            &Clock(12345),
            "us-west-2",
            "ListAliases",
            &input,
            &mut |_, _| true
        )
        .unwrap_err()
        .0,
        "InvalidMarkerException"
    );
    input.limit = 2;
    assert_eq!(
        execute(&mut db, "ListAliases", &input).unwrap_err().0,
        "InvalidMarkerException"
    );
    input.limit = 1;
    input.key_id = A.into();
    assert_eq!(
        execute(&mut db, "ListAliases", &input).unwrap_err().0,
        "InvalidMarkerException"
    );
    input.key_id.clear();
    execute(&mut db, "UpdateAlias", &request("alias/a", A)).unwrap();
    assert_eq!(
        execute(&mut db, "ListAliases", &input).unwrap_err().0,
        "InvalidMarkerException"
    );
    input.marker = "wrong".into();
    assert_eq!(
        execute(&mut db, "ListAliases", &input).unwrap_err().1,
        "Invalid local KMS alias marker."
    );
}

#[test]
fn ignored_writes_and_corrupt_late_targets_never_publish_success() {
    let mut db = database();
    add(&mut db, "alias/a");
    add(&mut db, "alias/b");
    db.execute_batch("CREATE TRIGGER refuse_revision BEFORE UPDATE ON aws_kms_alias_state BEGIN SELECT RAISE(IGNORE); END;").unwrap();
    for (op, name) in [
        ("CreateAlias", "alias/c"),
        ("UpdateAlias", "alias/a"),
        ("DeleteAlias", "alias/b"),
    ] {
        assert!(execute(&mut db, op, &request(name, B)).is_err());
        assert_eq!(revision(&db), 2);
    }
    let query = request("", "");
    let page = execute(&mut db, "ListAliases", &query).unwrap();
    assert_eq!(page["Aliases"].as_array().unwrap().len(), 2);
    assert_eq!(page["Aliases"][0]["TargetKeyId"], A);
    db.execute(
        "UPDATE aws_kms_aliases SET target_created=2 WHERE name='alias/b'",
        [],
    )
    .unwrap();
    assert_eq!(
        execute(&mut db, "ListAliases", &query).unwrap_err().0,
        "KMSInternalException"
    );
    db.execute(
        "UPDATE aws_kms_aliases SET target_created=1 WHERE name='alias/b'",
        [],
    )
    .unwrap();
    assert_eq!(execute(&mut db, "ListAliases", &query).unwrap(), page);
}

#[test]
fn pending_deletion_and_disabled_keys_are_distinct() {
    let mut db = database();
    db.execute("UPDATE aws_kms_keys SET state='Disabled'", [])
        .unwrap();
    add(&mut db, "alias/a");
    db.execute(
        "INSERT INTO aws_kms_pending_deletions VALUES(?,?,1,7,604800001)",
        [REGION, B],
    )
    .unwrap();
    for op in ["CreateAlias", "UpdateAlias"] {
        assert_eq!(
            execute(&mut db, op, &request("alias/a", B)).unwrap_err().0,
            "KMSInvalidStateException"
        );
    }
    assert_eq!(revision(&db), 1);
}

#[test]
fn per_key_limit_allows_a_same_target_update() {
    let mut db = database();
    for n in 0..50 {
        add(&mut db, &format!("alias/{n}"))
    }
    assert_eq!(
        execute(&mut db, "CreateAlias", &request("alias/overflow", A))
            .unwrap_err()
            .0,
        "LimitExceededException"
    );
    execute(&mut db, "UpdateAlias", &request("alias/0", A)).unwrap();
    execute(&mut db, "CreateAlias", &request("alias/other", B)).unwrap();
    assert_eq!(
        execute(&mut db, "UpdateAlias", &request("alias/other", A))
            .unwrap_err()
            .0,
        "LimitExceededException"
    );
    assert_eq!(revision(&db), 52);
}

#[test]
fn reopening_preserves_alias_pages_until_scheduled_deletion() {
    let dir = tempfile::tempdir().unwrap();
    let file = dir.path().join("kms.sqlite");
    let mut db = seed(Connection::open(&file).unwrap());
    add(&mut db, "alias/a");
    add(&mut db, "alias/b");
    execute(&mut db, "UpdateAlias", &request("alias/b", B)).unwrap();
    let key = Input {
        key_id: B.into(),
        pending_window_in_days: 7,
        ..Default::default()
    };
    const START: i64 = 12345;
    const DUE: i64 = START + 7 * 86_400_000;
    store::run(&mut db, &Clock(START), REGION, "ScheduleKeyDeletion", &key).unwrap();
    let mut page = Input {
        limit: 1,
        ..Default::default()
    };
    let first = execute(&mut db, "ListAliases", &page).unwrap();
    assert_eq!(first["Aliases"][0]["TargetKeyId"], A);
    page.marker = first["NextMarker"].as_str().unwrap().into();
    drop(db);

    let mut db = Connection::open(&file).unwrap();
    let list = |db: &mut Connection, now, input: &Input| {
        run(
            db,
            &Clock(now),
            REGION,
            "ListAliases",
            input,
            &mut |_, _| true,
        )
    };
    let before = Clock(DUE - 1);
    let metadata = store::run(&mut db, &before, REGION, "DescribeKey", &key).unwrap();
    assert_eq!(metadata["KeyMetadata"]["KeyState"], "PendingDeletion");
    assert_eq!(
        store::run(&mut db, &before, REGION, "EnableKey", &key)
            .unwrap_err()
            .0,
        "KMSInvalidStateException"
    );
    let second = list(&mut db, DUE - 1, &page).unwrap();
    assert_eq!(second["Aliases"][0]["TargetKeyId"], B);
    assert_eq!(second["Truncated"], false);
    // The deadline commits even though the triggering page request is stale.
    assert_eq!(
        list(&mut db, DUE, &page).unwrap_err().0,
        "InvalidMarkerException"
    );
    drop(db);

    let mut db = Connection::open(&file).unwrap();
    // Read directly so that another operation cannot mask a rolled-back deletion.
    assert_eq!(
        store::read(&db, REGION, B).err().unwrap().0,
        "NotFoundException"
    );
    let remaining = list(&mut db, DUE, &request("", "")).unwrap();
    assert_eq!(remaining["Aliases"], first["Aliases"]);
    assert_eq!(remaining["Truncated"], false);
}
