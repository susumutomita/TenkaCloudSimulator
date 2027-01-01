//! Local storage hooks pending registration in the shared catalog.
#[path = "../../aws-catalog/src/wellarchitected.rs"]
mod wa;
use rusqlite::{Connection, params};
use serde_json::{Value, json};
use wa::{Context, Fault, Result};
const ID: &str = "00112233445566778899aabbccddeeff";
const ARN: &str =
    "arn:aws:wellarchitected:us-east-1:000000000000:workload/00112233445566778899aabbccddeeff";
const CREATE: &str = "CreateMilestone";
const LIST: &str = "ListMilestones";
const UPDATE: &str = "UpdateWorkload";
fn seed(db: &Connection) {
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    db.execute_batch(r#"PRAGMA foreign_keys=ON; INSERT INTO aws_wa_lenses VALUES('lens','us-east-1','{ "name":"local","description":"one & two","schemaVersion":"2021-11-01","pillars":[] }','1','{}','created','updated');"#).unwrap();
    db.execute("INSERT INTO aws_catalog_resources VALUES('wellarchitected','us-east-1','workload','',?,'shop',?,?,'{\"team\":\"one\"}',1,1)",params![ID,ARN,json!({"WorkloadId":ID,"WorkloadArn":ARN,"WorkloadName":"shop","Lenses":["lens"]}).to_string()]).unwrap();
    db.execute(r#"INSERT INTO aws_wa_reviews VALUES(?,'lens','{"question":{"Notes":"first","Applicable":true,"Reason":""}}','updated')"#,[ARN]).unwrap();
}
fn run(db: &mut Connection, op: &str, mut v: Value, principal: &str, now: i64) -> Result<Value> {
    let tx = db.transaction()?;
    v["WorkloadId"] = json!(ID);
    let ctx = Context {
        partition: "aws",
        account: "000000000000",
        region: "us-east-1",
        principal,
        now_rfc3339: "2026-01-01T00:00:00Z",
        now_seconds: now,
        page_key: &[5; 32],
    };
    let out = wa::execute(&tx, &ctx, op, &v, |action, resource| {
        principal != "denied" && action == format!("wellarchitected:{op}") && resource == ARN
    })?;
    tx.commit()?;
    Ok(out)
}
fn call(db: &mut Connection, op: &str, v: Value) -> Result<Value> {
    run(db, op, v, "one", 100)
}
fn milestone(name: &str) -> Value {
    json!({"MilestoneName":name,"ClientRequestToken":name})
}
fn counts(db: &Connection) -> (i64, i64, i64) {
    db.query_row("SELECT generation,(SELECT count(*) FROM aws_wa_milestones),(SELECT count(*) FROM aws_wa_tokens) FROM aws_catalog_resources",[],|r|Ok((r.get(0)?,r.get(1)?,r.get(2)?))).unwrap()
}
#[test]
fn immutable_history_replay_and_reopen() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    seed(&db);
    let first = call(&mut db, CREATE, milestone("baseline")).unwrap();
    assert_eq!(first["MilestoneNumber"], 1);
    call(
        &mut db,
        UPDATE,
        json!({"WorkloadName":"updated","Notes":"after"}),
    )
    .unwrap();
    db.execute("UPDATE aws_wa_reviews SET answers='{}'", [])
        .unwrap();
    call(&mut db, CREATE, milestone("later")).unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    assert_eq!(call(&mut db, CREATE, milestone("baseline")).unwrap(), first);
    assert_eq!(
        run(&mut db, CREATE, milestone("baseline"), "denied", 100),
        Err(Fault::Denied)
    );
    assert_eq!(
        call(
            &mut db,
            CREATE,
            json!({"MilestoneName":"other","ClientRequestToken":"baseline"})
        ),
        Err(Fault::Conflict)
    );
    assert_eq!(
        call(&mut db, "GetMilestone", json!({"MilestoneNumber":3})),
        Err(Fault::Missing)
    );
    let old = call(&mut db, "GetMilestone", json!({"MilestoneNumber":1})).unwrap();
    assert_eq!(old["Milestone"]["Workload"]["WorkloadName"], "shop");
    assert_eq!(old["Milestone"]["Workload"]["Tags"]["team"], "one");
    let note:String=db.query_row("SELECT json_extract(snapshot,'$.Reviews[0].Answers.question.Notes') FROM aws_wa_milestones WHERE number=1",[],|r|r.get(0)).unwrap();
    assert_eq!(note, "first");
    assert_eq!(
        call(&mut db, "GetWorkload", json!({})).unwrap()["Workload"]["Notes"],
        "after"
    );
    assert_eq!(counts(&db), (2, 2, 2));
    let fresh = run(
        &mut db,
        CREATE,
        json!({"MilestoneName":"next","ClientRequestToken":"baseline"}),
        "one",
        86500,
    )
    .unwrap();
    assert_eq!(fresh["MilestoneNumber"], 3);
    assert_eq!(counts(&db), (2, 3, 1));
}
#[test]
fn pages_follow_the_principal_and_snapshot_set() {
    let mut db = Connection::open_in_memory().unwrap();
    seed(&db);
    for n in ["first", "second"] {
        call(&mut db, CREATE, milestone(n)).unwrap();
    }
    let page = call(&mut db, LIST, json!({"MaxResults":1})).unwrap();
    let v = json!({"NextToken":page["NextToken"]});
    assert_eq!(
        run(&mut db, LIST, v.clone(), "two", 100),
        Err(Fault::Invalid)
    );
    let next = call(&mut db, LIST, v.clone()).unwrap();
    assert_eq!(next["MilestoneSummaries"][0]["MilestoneNumber"], 2);
    assert!(
        next["MilestoneSummaries"][0]["WorkloadSummary"]
            .get("Tags")
            .is_none()
    );
    call(&mut db, CREATE, milestone("third")).unwrap();
    assert_eq!(call(&mut db, LIST, v), Err(Fault::Invalid));
}
#[test]
fn denied_invalid_and_partial_writes_leave_no_changes() {
    let mut db = Connection::open_in_memory().unwrap();
    seed(&db);
    for (op, v) in [
        (CREATE, milestone("first")),
        (UPDATE, json!({"Notes":"new"})),
        (LIST, json!({})),
    ] {
        assert_eq!(run(&mut db, op, v, "denied", 100), Err(Fault::Denied));
    }
    assert_eq!(
        call(&mut db, UPDATE, json!({"Lenses":[]})),
        Err(Fault::Invalid)
    );
    assert_eq!(call(&mut db, CREATE, milestone("no")), Err(Fault::Invalid));
    for trigger in [
        "BEFORE INSERT ON aws_wa_tokens BEGIN SELECT RAISE(IGNORE); END",
        "AFTER INSERT ON aws_wa_tokens BEGIN DELETE FROM aws_wa_milestones; END",
        "AFTER INSERT ON aws_wa_milestones BEGIN UPDATE aws_wa_milestones SET snapshot='{}'; END",
    ] {
        db.execute_batch(&format!("CREATE TEMP TRIGGER incomplete {trigger};"))
            .unwrap();
        assert_eq!(
            call(&mut db, CREATE, milestone("first")),
            Err(Fault::Storage)
        );
        assert_eq!(counts(&db), (1, 0, 0));
        db.execute_batch("DROP TRIGGER incomplete").unwrap();
    }
    db.execute_batch("CREATE TEMP TRIGGER restore AFTER UPDATE ON aws_catalog_resources BEGIN UPDATE aws_catalog_resources SET document=OLD.document; END;").unwrap();
    assert_eq!(
        call(&mut db, UPDATE, json!({"Notes":"after"})),
        Err(Fault::Storage)
    );
    db.execute("DELETE FROM aws_wa_reviews", []).unwrap();
    assert_eq!(
        call(&mut db, CREATE, milestone("empty")),
        Err(Fault::Conflict)
    );
    assert_eq!(counts(&db), (1, 0, 0));
}

#[test]
fn milestone_size_and_count_limits_do_not_consume_tokens() {
    let mut db = Connection::open_in_memory().unwrap();
    seed(&db);
    let large = json!({"question":{"Notes":"a".repeat(512*1024),"Applicable":true,"Reason":""}});
    db.execute("UPDATE aws_wa_reviews SET answers=?", [large.to_string()])
        .unwrap();
    assert_eq!(call(&mut db, CREATE, milestone("large")), Err(Fault::Limit));
    assert_eq!(counts(&db), (1, 0, 0));
    db.execute("UPDATE aws_wa_reviews SET answers='{}'", [])
        .unwrap();
    for i in 1..=100 {
        let created = call(&mut db, CREATE, milestone(&format!("review-{i}"))).unwrap();
        assert_eq!(created["MilestoneNumber"], i);
    }
    assert_eq!(call(&mut db, CREATE, milestone("extra")), Err(Fault::Limit));
    assert_eq!(counts(&db), (1, 100, 100));
}

#[test]
fn legacy_document_name_does_not_block_unrelated_settings() {
    let mut db = Connection::open_in_memory().unwrap();
    seed(&db);
    db.execute_batch("UPDATE aws_catalog_resources SET name='legacy';
      INSERT INTO aws_catalog_resources VALUES('wellarchitected','us-east-1','workload','','two','shop','second','{}','{}',2,1);
      INSERT INTO aws_catalog_resources VALUES('wellarchitected','us-east-1','workload','','three','other','third','{}','{}',3,1);").unwrap();
    let result = call(&mut db, UPDATE, json!({"Notes":"new"})).unwrap();
    assert_eq!(result["Workload"]["WorkloadName"], "shop");
    assert_eq!(
        call(&mut db, UPDATE, json!({"WorkloadName":"other"})),
        Err(Fault::Conflict)
    );
    let stored:(String,i64,String)=db.query_row("SELECT name,generation,json_extract(document,'$.Notes') FROM aws_catalog_resources WHERE arn=?",[ARN],|r|Ok((r.get(0)?,r.get(1)?,r.get(2)?))).unwrap();
    assert_eq!(stored, ("legacy".into(), 2, "new".into()));
}

#[path = "wellarchitected/lenses.rs"]
mod lenses;
