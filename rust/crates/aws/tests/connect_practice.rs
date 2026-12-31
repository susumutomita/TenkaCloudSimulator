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
        appointments(&mut db, &admin(), &start, || Ok("r0".into()))
            .unwrap()
            .0,
        201
    );
    assert_eq!(
        appointments(&mut db, &admin(), &request(base, Value::Null), || panic!())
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
    appointments(&mut db, &admin(), &book("r0", "Visitor1"), || {
        Ok("r1".into())
    })
    .unwrap();
    for revision in ["r0", "r1"] {
        assert_eq!(
            appointments(&mut db, &admin(), &book(revision, "Visitor2"), || panic!()),
            Err(Error::Conflict)
        );
    }
    drop(db);
    let mut db = Connection::open(file.path())?;
    let get = request(&path, Value::Null);
    assert_eq!(
        appointments(&mut db, &admin(), &get, || panic!())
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
        let result = appointments(&mut db, &admin(), &req, || Ok(format!("r{}", step + 1)))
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
        appointments(&mut db, &admin(), &end("r1"), || panic!()),
        Err(Error::Conflict)
    );
    assert_eq!(
        appointments(&mut db, &admin(), &end("r23"), || panic!()),
        Ok((204, Value::Null))
    );
    assert_eq!(
        appointments(&mut db, &admin(), &get, || panic!()),
        Err(Error::Missing)
    );
    Ok(())
}
