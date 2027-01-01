use replication::{Catalog, Error, Request};
use rusqlite::{Connection, Transaction};
use serde_json::{Value, json};
use tenka_sim_catalog_management::ssm_incidents as replication;

const ID: &str = "11111111-1111-4111-8111-111111111111";
const ARN: &str =
    "arn:aws:ssm-incidents::000000000000:replication-set/11111111-1111-4111-8111-111111111111";
const DAY: i64 = 86_400_000;
struct Local {
    full: bool,
}
impl Catalog for Local {
    fn event_time_ms(&self) -> i64 {
        2
    }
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
    run_with(db, q, op, input, || Ok(ID.into()))
}
fn run_with(
    db: &mut Connection,
    q: &Request<'_>,
    op: &str,
    input: Value,
    uuid: impl FnOnce() -> Result<String, Error>,
) -> Result<Value, Error> {
    let tx = db.transaction()?;
    let out = q.run(&tx, op, &input, uuid)?;
    tx.commit()?;
    Ok(out)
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
    let replay = run_with(&mut db, &q, "CreateReplicationSet", create(), || {
        Ok("22222222-2222-4222-8222-222222222222".into())
    })?;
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
    let abandoned = db.transaction()?;
    q.run(&abandoned, "CreateReplicationSet", &create(), || {
        Ok(ID.into())
    })?;
    drop(abandoned);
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

const RECORD: &str =
    "arn:aws:ssm-incidents::000000000000:incident-record/demo/11111111-1111-4111-8111-111111111111";
const GET: &str = "GetIncidentRecord";
const UPDATE: &str = "UpdateIncidentRecord";
const DELETE: &str = "DeleteIncidentRecord";

fn fixture(db: &Connection) -> Result<Request<'static>, Error> {
    setup(db)?;
    let doc = json!({"arn":RECORD,"status":"OPEN","title":"demo","impact":3,
      "creationTime":"1970-01-01T00:00:00Z","lastModifiedTime":"1970-01-01T00:00:00Z",
      "incidentRecordSource":{"createdBy":"practice","source":"fixture"},"lastModifiedBy":"practice",
      "dedupeString":"demo","simulatorToken":"fixture","simulatorResponsePlan":"demo"});
    db.execute(
        "INSERT INTO aws_catalog_resources VALUES
      ('ssm-incidents','aws-global','incidentRecord','',?,?,?,?,'{}',1,1)",
        rusqlite::params![ID, ID, RECORD, doc.to_string()],
    )?;
    db.execute("UPDATE aws_catalog_sequence SET next=2", [])?;
    Ok(Request {
        allowed: &|action, arn| {
            arn == RECORD
                && matches!(
                    action,
                    "ssm-incidents:GetTimelineEvent"
                        | "ssm-incidents:GetIncidentRecord"
                        | "ssm-incidents:UpdateIncidentRecord"
                        | "ssm-incidents:DeleteIncidentRecord"
                )
        },
        ..request()
    })
}

#[test]
fn resolution_survives_restart_and_deletion_is_scoped() -> Result<(), Error> {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path())?;
    let q = fixture(&db)?;
    let key = json!({"arn":RECORD});
    let change = json!({"arn":RECORD,"title":"local","status":"RESOLVED","impact":2});
    assert_eq!(run(&mut db, &q, UPDATE, change)?, Value::Null);
    drop(db);
    let mut db = Connection::open(file.path())?;
    let resolved = run(&mut db, &q, GET, key.clone())?;
    let doc = &resolved["incidentRecord"];
    assert_eq!(doc["status"], "RESOLVED");
    assert_eq!(doc["resolvedTime"], 0.001);
    assert_eq!(doc["title"], "local");
    assert!(doc.get("simulatorToken").is_none() && doc.get("simulatorResponsePlan").is_none());
    let raw: String = db.query_row(
        "SELECT document FROM aws_catalog_resources WHERE kind='timelineEvent' AND parent=?",
        [ID],
        |r| r.get(0),
    )?;
    let event: Value = serde_json::from_str(&raw)?;
    assert_eq!(event["eventTime"], "1970-01-01T00:00:00.002Z");
    assert_eq!(
        event["eventData"],
        r#"{"impact":2,"status":"RESOLVED","title":"local"}"#
    );
    assert_eq!(
        run(
            &mut db,
            &q,
            UPDATE,
            json!({"arn":RECORD,"status":"OPEN","title":"ignored"})
        ),
        Err(Error::ValidationException)
    );
    assert_eq!(run(&mut db, &q, GET, key.clone())?, resolved);
    db.execute(
        "INSERT INTO aws_catalog_resources VALUES
      ('ssm-incidents','aws-global','relatedItem','other','other','other','other','{}','{}',3,1)",
        [],
    )?;
    for _ in 0..2 {
        assert_eq!(run(&mut db, &q, DELETE, key.clone())?, Value::Null);
    }
    assert_eq!(
        run(&mut db, &q, GET, key),
        Err(Error::ResourceNotFoundException)
    );
    assert_eq!(
        db.query_row(
            "SELECT group_concat(parent) FROM aws_catalog_resources",
            [],
            |r| r.get::<_, String>(0)
        )?,
        "other"
    );
    Ok(())
}

#[test]
fn unsupported_delivery_and_failed_writes_preserve_record_and_timeline() -> Result<(), Error> {
    let mut db = Connection::open_in_memory()?;
    let q = fixture(&db)?;
    let initial = run(&mut db, &q, GET, json!({"arn":RECORD}))?;
    let change = json!({"arn":RECORD,"impact":1});
    for op in [GET, UPDATE, DELETE] {
        assert_eq!(
            run(&mut db, &request(), op, change.clone()),
            Err(Error::AccessDeniedException)
        );
    }
    assert_eq!(
        run(
            &mut db,
            &q,
            UPDATE,
            json!({"arn":RECORD,"notificationTargets":[{"snsTopicArn":"arn:aws:sns:us-east-1:000000000000:fixture"}]})
        ),
        Err(Error::UnknownOperationException)
    );
    let full = Request {
        catalog: &Local { full: true },
        ..q
    };
    assert_eq!(
        run(&mut db, &full, UPDATE, change.clone()),
        Err(Error::ServiceQuotaExceededException)
    );
    let abandoned = db.transaction()?;
    q.run(&abandoned, UPDATE, &change, || Ok(ID.into()))?;
    drop(abandoned);
    assert_eq!(run(&mut db, &q, GET, json!({"arn":RECORD}))?, initial);
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_catalog_resources", [], |r| r
            .get::<_, i64>(0))?,
        1
    );
    assert_eq!(
        db.query_row("SELECT next FROM aws_catalog_sequence", [], |r| r
            .get::<_, i64>(0))?,
        2
    );
    Ok(())
}

#[test]
fn full_timeline_allows_resolution_without_allocating_another_event() -> Result<(), Error> {
    let mut db = Connection::open_in_memory()?;
    let q = fixture(&db)?;
    db.execute(
        "WITH RECURSIVE events(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM events WHERE n<1000)
         INSERT INTO aws_catalog_resources SELECT 'ssm-incidents','aws-global','timelineEvent',
         ?,n,n,'fixture/'||n,'{}','{}',n+1,1 FROM events",
        [ID],
    )?;
    db.execute("UPDATE aws_catalog_sequence SET next=1002", [])?;
    run_with(
        &mut db,
        &q,
        UPDATE,
        json!({"arn":RECORD,"status":"RESOLVED"}),
        || panic!("full timeline"),
    )?;
    let response = run(&mut db, &q, GET, json!({"arn":RECORD}))?;
    assert_eq!(response["incidentRecord"]["status"], "RESOLVED");
    assert_eq!(
        db.query_row("SELECT next FROM aws_catalog_sequence", [], |r| r
            .get::<_, i64>(0))?,
        1002
    );
    Ok(())
}

#[test]
fn timeline_read_is_bound_to_the_authorized_parent_after_restart() -> Result<(), Error> {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path())?;
    let q = fixture(&db)?;
    let op = "GetTimelineEvent";
    let key = json!({"incidentRecordArn":RECORD,"eventId":ID});
    let missing = Err(Error::ResourceNotFoundException);
    assert_eq!(run(&mut db, &q, op, key.clone()), missing);
    run(&mut db, &q, UPDATE, json!({"arn":RECORD,"impact":1}))?;
    drop(db);
    let mut db = Connection::open(file.path())?;
    assert_eq!(
        run(&mut db, &request(), op, key.clone()),
        Err(Error::AccessDeniedException)
    );
    assert_eq!(
        run(&mut db, &q, op, key.clone())?,
        json!({"event":{
            "eventId":ID,"incidentRecordArn":RECORD,"eventType":"SSM Incident Record Update",
            "eventTime":0.002,"eventUpdatedTime":0.002,"eventReferences":[],"eventData":r#"{"impact":1}"#
        }})
    );
    db.execute(
        "UPDATE aws_catalog_resources SET parent='other' WHERE kind='timelineEvent'",
        [],
    )?;
    assert_eq!(run(&mut db, &q, op, key.clone()), missing);
    run(&mut db, &q, DELETE, json!({"arn":RECORD}))?;
    assert_eq!(run(&mut db, &q, op, key), missing);
    Ok(())
}
