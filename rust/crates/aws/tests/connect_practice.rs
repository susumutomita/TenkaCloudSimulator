#[path = "../src/connect_practice.rs"]
mod connect;
use connect::{Actor, Decision, Error, appointments, decision};
use http::Request;
use rusqlite::Connection;
use serde_json::{Value, json};
fn admin() -> Actor<'static> {
    Actor {
        operator: true,
        authenticated: "simulator-admin",
        selected: "simulator-admin",
        temporary: false,
        scoped: false,
    }
}
fn request(path: &str, value: Value) -> Request<Vec<u8>> {
    let req = Request::builder().uri(path);
    if value.is_null() {
        req.body(vec![]).unwrap()
    } else {
        req.method("POST")
            .header("Content-Type", "application/json; charset=utf-8")
            .body(serde_json::to_vec(&value).unwrap())
            .unwrap()
    }
}
#[test]
fn decision_routes_are_operator_only_and_unambiguous() {
    let base = "/_simulator/v1/connect-decisions/us-east-1/instances";
    let path = format!("{base}/00000000-0000-0000-0000-000000000001/insights");
    let update = format!("{path}/item-1");
    assert_eq!(
        decision(&admin(), &request(base, Value::Null)),
        Ok(("us-east-1".into(), Decision::ListInstances))
    );
    assert!(matches!(
        decision(&admin(), &request(&path, Value::Null)),
        Ok((_, Decision::ListInsights(_)))
    ));
    let mut r = request(&update, json!({"action":"Accept","revision":"a_2"}));
    assert!(matches!(
        decision(&admin(), &r),
        Ok((_, Decision::UpdateInsight(_, _, _)))
    ));
    for actor in [
        Actor {
            temporary: true,
            ..admin()
        },
        Actor {
            selected: "visitor",
            ..admin()
        },
        Actor {
            scoped: true,
            ..admin()
        },
        Actor {
            operator: false,
            ..admin()
        },
    ] {
        assert_eq!(decision(&actor, &r), Err(Error::Denied));
    }
    assert_eq!(
        decision(&admin(), &request(&format!("{path}?"), Value::Null)),
        Err(Error::Missing)
    );
    *r.body_mut() = br#"{"revision":"a","revision":"b","action":"Accept"}"#.to_vec();
    assert_eq!(decision(&admin(), &r), Err(Error::Invalid));
    r.headers_mut().insert("authorization", "".parse().unwrap());
    assert_eq!(decision(&admin(), &r), Err(Error::Denied));
}
#[test]
fn schedule_revisions_and_history_survive_restart() -> rusqlite::Result<()> {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path())?;
    let tx = db.transaction()?;
    tx.execute_batch(include_str!("../../../generated/schema/default.sql"))?;
    tx.execute_batch("INSERT INTO aws_catalog_resources VALUES('connecthealth','us-east-1','domain','','dom-12345678901234567','training','arn-local','{}','{}',1,1);")?;
    tx.commit()?;
    let base = "/_simulator/v1/connect-health-appointments/us-east-1/domains";
    let path = format!("{base}/dom-12345678901234567/practice");
    let record = format!("{path}/interactions");
    let start = request(&path, json!({"fixture":"TrainingDay"}));
    assert_eq!(
        appointments(
            &mut db,
            || false,
            &Actor {
                operator: false,
                ..admin()
            },
            &start,
            || panic!()
        ),
        Err(Error::Denied)
    );
    assert_eq!(
        appointments(&mut db, || false, &admin(), &start, || Ok("r0".into()))
            .unwrap()
            .0,
        201
    );
    assert_eq!(
        appointments(
            &mut db,
            || false,
            &admin(),
            &request(base, Value::Null),
            || panic!()
        )
        .unwrap()
        .1["domains"][0]["enabled"],
        true
    );
    let book = |rev: &str, v: &str| {
        request(
            &record,
            json!({"action":"Book","visitor":v,"slot":"09:00","revision":rev}),
        )
    };
    assert_eq!(
        appointments(
            &mut db,
            || true,
            &admin(),
            &book("r0", "Visitor1"),
            || Ok("cancelled".into())
        ),
        Err(Error::Cancelled)
    );
    appointments(
        &mut db,
        || false,
        &admin(),
        &book("r0", "Visitor1"),
        || Ok("r1".into()),
    )
    .unwrap();
    for revision in ["r0", "r1"] {
        assert_eq!(
            appointments(
                &mut db,
                || false,
                &admin(),
                &book(revision, "Visitor2"),
                || panic!()
            ),
            Err(Error::Conflict)
        );
    }
    drop(db);
    let mut db = Connection::open(file.path())?;
    let get = request(&path, Value::Null);
    assert_eq!(
        appointments(&mut db, || false, &admin(), &get, || panic!())
            .unwrap()
            .1["appointments"],
        json!([{"visitor":"Visitor1","slot":"09:00"}])
    );
    for step in 1..=22 {
        let (action, slot, expected) = match step {
            1 => ("Reschedule", "11:00", "Rescheduled"),
            2 => ("RequestInterpreter", "none", "NeedsStaff"),
            3 => ("Cancel", "none", "Cancelled"),
            _ => ("Lookup", "none", "NotBooked"),
        };
        let req = request(
            &record,
            json!({"visitor":"Visitor1","action":action,"slot":slot,"revision":format!("r{step}")}),
        );
        let result = appointments(
            &mut db,
            || false,
            &admin(),
            &req,
            || Ok(format!("r{}", step + 1)),
        )
        .unwrap()
        .1;
        assert_eq!(result["interactions"][0]["outcome"], expected);
        assert_eq!(
            result["interactions"].as_array().unwrap().len(),
            (step + 1).min(20)
        );
    }
    let end = |rev: &str| request(&format!("{path}/end"), json!({"revision":rev}));
    assert_eq!(
        appointments(&mut db, || false, &admin(), &end("r1"), || panic!()),
        Err(Error::Conflict)
    );
    assert_eq!(
        appointments(&mut db, || false, &admin(), &end("r23"), || panic!()),
        Ok((204, Value::Null))
    );
    assert_eq!(
        appointments(&mut db, || false, &admin(), &get, || panic!()),
        Err(Error::Missing)
    );
    Ok(())
}

const BASE: &str = "/_simulator/v1/connect-decisions/us-east-1/instances";
const ID: &str = "00000000-0000-0000-0000-000000000001";
const DATASET: &str = "instance-arn/namespaces/default/datasets/stock_risks";
fn definition() -> Value {
    json!({"schema":{"primaryKeys":[{"name":"sku"}],"fields":[{"name":"sku","type":"STRING","isRequired":true},{"name":"stock","type":"INT","isRequired":true},{"name":"target","type":"INT","isRequired":true}]}})
}
fn inventory(db: &Connection) -> rusqlite::Result<()> {
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))?;
    db.execute_batch("PRAGMA foreign_keys=ON;")?;
    db.execute("INSERT INTO aws_catalog_resources VALUES('supplychain','us-east-1','instance','',?,'sample','instance-arn',?,'{}',1,1)",[ID,&json!({"instanceName":"sample"}).to_string()])?;
    db.execute("INSERT INTO aws_catalog_resources VALUES('supplychain','us-east-1','dataset','instance-arn','example','stock_risks',?,?,'{}',2,1)",[DATASET,&definition().to_string()])?;
    Ok(())
}
// Stand in only for the catalog's native replacement inside the caller's transaction.
fn replace(db: &mut Connection, stock: u32, target: u32) -> Result<(), Error> {
    let tx = db.transaction()?;
    connect::stock::replace_stock(&tx, DATASET, &definition(), |tx| -> Result<(), Error> {
        tx.execute("DELETE FROM aws_scn_records WHERE dataset=?", [DATASET])?;
        let row = json!({"sku":"tea","stock":stock,"target":target}).to_string();
        tx.execute("INSERT INTO aws_scn_records(dataset,key,source,size,record) VALUES(?,'tea','sample',?,?)",rusqlite::params![DATASET,row.len() as i64,row])?;
        Ok(())
    })?;
    tx.commit()?;
    Ok(())
}
fn read_stock(db: &mut Connection) -> Result<Value, Error> {
    connect::stock::run(
        db,
        &admin(),
        &request(&format!("{BASE}/{ID}/insights"), Value::Null),
        &["us-east-1"],
        || false,
    )
}
fn act(db: &mut Connection, action: &str, revision: &str, cancelled: bool) -> Result<Value, Error> {
    let r = request(
        &format!("{BASE}/{ID}/insights/tea"),
        json!({"action":action,"revision":revision}),
    );
    connect::stock::run(db, &admin(), &r, &["us-east-1"], || cancelled)
}
#[test]
fn decisions_follow_committed_measurements_across_restart() -> Result<(), Error> {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path())?;
    inventory(&db)?;
    let list = request(BASE, Value::Null);
    assert_eq!(
        connect::stock::run(&mut db, &admin(), &list, &["us-west-2"], || false),
        Err(Error::Invalid)
    );
    assert_eq!(
        connect::stock::run(&mut db, &admin(), &list, &["us-east-1"], || false)?,
        json!({"instances":[{"instanceId":ID,"instanceName":"sample","hasDataset":true}]})
    );
    replace(&mut db, 1, 5)?;
    let first = read_stock(&mut db)?;
    assert_eq!(
        first,
        json!({"insights":[{"sku":"tea","stock":1,"target":5,"shortfall":4,"status":"NotStarted","revision":"1_NotStarted"}]})
    );
    assert_eq!(
        act(&mut db, "Accept", "1_NotStarted", true),
        Err(Error::Cancelled)
    );
    assert_eq!(read_stock(&mut db)?, first);
    assert_eq!(
        act(&mut db, "Accept", "1_NotStarted", false)?["revision"],
        "1_InProgress"
    );
    replace(&mut db, 1, 5)?;
    drop(db);
    let mut db = Connection::open(file.path())?;
    db.execute_batch("PRAGMA foreign_keys=ON")?;
    assert_eq!(
        read_stock(&mut db)?["insights"][0]["revision"],
        "2_InProgress"
    );
    assert_eq!(
        act(&mut db, "ActionTaken", "1_InProgress", false),
        Err(Error::Conflict)
    );
    db.execute_batch("CREATE TRIGGER fail_decision BEFORE INSERT ON aws_scn_insights BEGIN SELECT RAISE(ABORT,'interrupted'); END;")?;
    assert_eq!(replace(&mut db, 5, 5), Err(Error::Internal));
    db.execute_batch("DROP TRIGGER fail_decision")?;
    assert_eq!(
        act(&mut db, "ActionTaken", "2_InProgress", false)?["revision"],
        "2_PendingResolution"
    );
    assert_eq!(
        act(&mut db, "Accept", "2_PendingResolution", false),
        Err(Error::Conflict)
    );
    replace(&mut db, 5, 5)?;
    assert_eq!(
        read_stock(&mut db)?["insights"][0]["revision"],
        "3_Completed"
    );
    replace(&mut db, 1, 5)?;
    assert_eq!(
        read_stock(&mut db)?["insights"][0]["revision"],
        "4_NotStarted"
    );
    replace(&mut db, 5, 5)?;
    replace(&mut db, 6, 6)?;
    assert_eq!(read_stock(&mut db)?, json!({"insights":[]}));
    replace(&mut db, 1, 5)?;
    assert_eq!(
        act(&mut db, "ActionTaken", "7_NotStarted", false)?["status"],
        "PendingResolution"
    );
    db.execute("DELETE FROM aws_catalog_resources WHERE arn=?", [DATASET])?;
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_scn_insights", [], |r| r
            .get::<_, i64>(0))?,
        0
    );
    assert_eq!(read_stock(&mut db), Err(Error::Missing));
    Ok(())
}
#[test]
fn decisions_reject_ambiguous_or_oversized_inventory() -> Result<(), Error> {
    let mut db = Connection::open_in_memory()?;
    inventory(&db)?;
    for i in 1..=100 {
        let row = json!({"sku":format!("item{i}"),"stock":0,"target":1}).to_string();
        db.execute(
            "INSERT INTO aws_scn_records(dataset,key,source,size,record) VALUES(?,?,'test',?,?)",
            rusqlite::params![DATASET, i, row.len() as i64, row],
        )?;
    }
    let current = read_stock(&mut db)?;
    assert_eq!(current["insights"].as_array().unwrap().len(), 100);
    assert_eq!(current["insights"][35]["revision"], "10_NotStarted");
    db.execute(
        "INSERT INTO aws_scn_records(dataset,key,source,size,record) VALUES(?,'101','test',1,?)",
        [
            DATASET,
            &json!({"sku":"extra","stock":1,"target":1}).to_string(),
        ],
    )?;
    assert_eq!(read_stock(&mut db), Err(Error::Fixture));
    db.execute("DELETE FROM aws_scn_records WHERE seq=101", [])?;
    db.execute("UPDATE aws_scn_records SET record=(SELECT record FROM aws_scn_records WHERE seq=1) WHERE seq=2",[])?;
    assert_eq!(read_stock(&mut db), Err(Error::Fixture));
    replace(&mut db, 1, 2)?;
    assert_eq!(read_stock(&mut db)?["insights"][0]["shortfall"], 1);
    replace(&mut db, 1, 0)?;
    assert_eq!(read_stock(&mut db), Err(Error::Fixture));
    replace(&mut db, 1, 2)?;
    db.execute(
        "UPDATE aws_catalog_resources SET document='{}' WHERE arn=?",
        [DATASET],
    )?;
    assert_eq!(read_stock(&mut db), Err(Error::Fixture));
    Ok(())
}
