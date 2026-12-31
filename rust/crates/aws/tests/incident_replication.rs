#[path = "../src/incident_replication.rs"]
mod replication;
use replication::{Catalog, Error, Request};
use rusqlite::{Connection, Transaction};
use serde_json::{Value, json};

const ID: &str = "11111111-1111-4111-8111-111111111111";
const ARN: &str =
    "arn:aws:ssm-incidents::000000000000:replication-set/11111111-1111-4111-8111-111111111111";
const DAY: i64 = 86_400_000;
struct Local {
    full: bool,
}
impl Catalog for Local {
    fn next_sequence(&self, tx: &Transaction<'_>) -> Result<i64, Error> {
        Ok(tx.query_row(
            "UPDATE aws_catalog_sequence SET next=next+1 WHERE id=1 RETURNING next-1",
            [],
            |r| r.get(0),
        )?)
    }
    fn within_budget(&self, tx: &Transaction<'_>) -> Result<(), Error> {
        assert!(!tx.is_autocommit());
        if self.full {
            Err(Error::ServiceQuotaExceededException)
        } else {
            Ok(())
        }
    }
}
fn setup(db: &Connection) -> rusqlite::Result<()> {
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))?;
    db.execute("INSERT INTO aws_catalog_sequence(id,next) VALUES(1,1)", [])?;
    Ok(())
}
fn request() -> Request<'static> {
    Request {
        account: "000000000000",
        principal: "practice",
        regions: &["us-east-1", "us-west-2", "ap-northeast-1", "eu-west-1"],
        now_ms: 1,
        catalog: &Local { full: false },
        allowed: &|a, r| match a {
            "ssm-incidents:CreateReplicationSet" | "ssm-incidents:ListReplicationSets" => r == "*",
            "ssm-incidents:GetReplicationSet"
            | "ssm-incidents:UpdateReplicationSet"
            | "ssm-incidents:UpdateDeletionProtection"
            | "ssm-incidents:TagResource" => r == ARN,
            _ => false,
        },
    }
}
fn create() -> Value {
    json!({"regions":{"us-east-1":{}},"clientToken":"local-demo","tags":{"team":"fixture"}})
}
fn run(db: &mut Connection, q: &Request<'_>, op: &str, input: Value) -> Result<Value, Error> {
    q.run(db, op, &input, || Ok(ID.into()), || false)
}
fn update(
    db: &mut Connection,
    q: &Request<'_>,
    action: &str,
    region: &str,
) -> Result<Value, Error> {
    run(
        db,
        q,
        "UpdateReplicationSet",
        json!({"arn":ARN,"actions":[{action:{"regionName":region}}]}),
    )
}

#[test]
fn replay_preserves_the_modified_set_across_restart() -> Result<(), Error> {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path())?;
    setup(&db)?;
    let mut q = request();
    assert_eq!(
        run(&mut db, &q, "ListReplicationSets", json!({}))?,
        json!({"replicationSetArns":[]})
    );
    assert_eq!(
        run(&mut db, &q, "CreateReplicationSet", create())?,
        json!({"arn":ARN})
    );
    q.now_ms = 21;
    update(&mut db, &q, "addRegionAction", "ap-northeast-1")?;
    run(
        &mut db,
        &q,
        "UpdateDeletionProtection",
        json!({"arn":ARN,"deletionProtected":true}),
    )?;
    drop(db);
    let mut db = Connection::open(file.path())?;
    q.now_ms = 130;
    let replay = q.run(
        &mut db,
        "CreateReplicationSet",
        &create(),
        || Ok("22222222-2222-4222-8222-222222222222".into()),
        || false,
    )?;
    assert_eq!(replay, json!({"arn":ARN}));
    let result = run(&mut db, &q, "GetReplicationSet", replay)?;
    let set = &result["replicationSet"];
    assert_eq!(
        set["regionMap"]["ap-northeast-1"]["statusUpdateDateTime"],
        0.021
    );
    assert_eq!(set["deletionProtected"], true);
    assert_eq!(set["createdTime"], 0.001);
    assert_eq!(set["lastModifiedTime"], 0.021);
    assert!(set.get("simulatorToken").is_none() && set.get("simulatorFingerprint").is_none());
    assert_eq!(
        run(&mut db, &q, "ListReplicationSets", json!({"maxResults":1}))?,
        json!({"replicationSetArns":[ARN]})
    );
    let stored: (i64, String) = db.query_row(
        "SELECT generation,tags FROM aws_catalog_resources WHERE region='aws-global' AND arn=?",
        [ARN],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    assert_eq!(stored, (3, r#"{"team":"fixture"}"#.into()));
    let mut changed = create();
    changed["tags"]["team"] = json!("second");
    assert_eq!(
        run(&mut db, &q, "CreateReplicationSet", changed),
        Err(Error::ConflictException)
    );
    assert_eq!(
        run(
            &mut db,
            &q,
            "CreateReplicationSet",
            json!({"regions":{"us-east-1":{}}})
        ),
        Err(Error::ServiceQuotaExceededException)
    );
    Ok(())
}

#[test]
fn region_limits_and_cooling_period_use_the_added_time() -> Result<(), Error> {
    let mut db = Connection::open_in_memory()?;
    setup(&db)?;
    let mut q = request();
    run(&mut db, &q, "CreateReplicationSet", create())?;
    q.now_ms = 1001;
    let add = "addRegionAction";
    let remove = "deleteRegionAction";
    update(&mut db, &q, add, "ap-northeast-1")?;
    for name in ["ap-northeast-1", "unknown"] {
        assert_eq!(
            update(&mut db, &q, add, name),
            Err(Error::ValidationException)
        );
    }
    update(&mut db, &q, add, "us-west-2")?;
    assert_eq!(
        update(&mut db, &q, add, "eu-west-1"),
        Err(Error::ValidationException)
    );
    q.now_ms += DAY - 1;
    assert_eq!(
        update(&mut db, &q, remove, "ap-northeast-1"),
        Err(Error::ConflictException)
    );
    q.now_ms += 1;
    update(&mut db, &q, remove, "ap-northeast-1")?;
    update(&mut db, &q, remove, "us-east-1")?;
    assert_eq!(
        update(&mut db, &q, remove, "us-west-2"),
        Err(Error::ValidationException)
    );
    assert_eq!(
        run(
            &mut db,
            &q,
            "ListReplicationSets",
            json!({"nextToken":"unrecognized"})
        ),
        Err(Error::ValidationException)
    );
    Ok(())
}

#[test]
fn rejected_writes_leave_no_changes_to_settings_or_sequence() -> Result<(), Error> {
    let mut db = Connection::open_in_memory()?;
    setup(&db)?;
    let mut q = request();
    q.allowed = &|a, _| a != "ssm-incidents:TagResource";
    assert_eq!(
        run(&mut db, &q, "CreateReplicationSet", create()),
        Err(Error::AccessDeniedException)
    );
    let mut q = request();
    let full = &Local { full: true };
    q.catalog = full;
    assert_eq!(
        run(&mut db, &q, "CreateReplicationSet", create()),
        Err(Error::ServiceQuotaExceededException)
    );
    let mut q = request();
    assert_eq!(
        q.run(
            &mut db,
            "CreateReplicationSet",
            &create(),
            || Ok(ID.into()),
            || true
        ),
        Err(Error::Cancelled)
    );
    assert_eq!(
        db.query_row("SELECT next FROM aws_catalog_sequence", [], |r| r
            .get::<_, i64>(0))?,
        1
    );
    run(&mut db, &q, "CreateReplicationSet", create())?;
    q.catalog = full;
    assert_eq!(
        update(&mut db, &q, "addRegionAction", "us-west-2"),
        Err(Error::ServiceQuotaExceededException)
    );
    assert_eq!(
        run(&mut db, &q, "DeleteReplicationSet", json!({"arn":ARN})),
        Err(Error::UnknownOperationException)
    );
    assert_eq!(
        db.query_row(
            "SELECT generation FROM aws_catalog_resources WHERE arn=?",
            [ARN],
            |r| r.get::<_, i64>(0)
        )?,
        1
    );
    Ok(())
}
