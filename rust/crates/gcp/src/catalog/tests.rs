use super::*;
use std::time::Duration;
use tenka_sim_core::{Host, Task};
use tenka_sim_rules::gcp::OWNER;

struct Clock;
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        1_793_966_400_000
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, _: &mut [u8]) -> std::result::Result<(), String> {
        panic!()
    }
    fn sleep(&self, _: Duration) -> Task {
        panic!()
    }
    fn spawn(&self, _: Task) {
        panic!()
    }
    fn log(&self, _: &str) {
        panic!()
    }
}

fn setup() -> Connection {
    let db = Connection::open_in_memory().unwrap();
    for sql in include_str!("../../../../generated/schema/default.sql").split(';') {
        if sql.trim_start().starts_with("CREATE TABLE gcp_catalog_")
            || sql.trim_start().starts_with("CREATE INDEX gcp_catalog_")
        {
            db.execute_batch(sql).unwrap()
        }
    }
    db.execute("INSERT INTO gcp_catalog_sequence VALUES(1,1)", [])
        .unwrap();
    db
}
fn snapshot(db: &Connection) -> Value {
    let mut stmt=db.prepare("SELECT api,name,parent,collection,id,document,seq,generation FROM gcp_catalog_resources ORDER BY api,name").unwrap();
    let rows=stmt.query_map([],|r|{
 let doc:Value=serde_json::from_str(&r.get::<_,String>(5)?).unwrap();
 Ok(json!({"API":r.get::<_,String>(0)?,"Name":r.get::<_,String>(1)?,"Parent":r.get::<_,String>(2)?,"Collection":r.get::<_,String>(3)?,"ID":r.get::<_,String>(4)?,"Document":doc,"Seq":r.get::<_,i64>(6)?,"Generation":r.get::<_,i64>(7)?}))
 }).unwrap().collect::<rusqlite::Result<Vec<_>>>().unwrap();
    Value::Array(rows)
}
fn steps() -> Vec<Value> {
    serde_json::from_str(include_str!("../../../../generated/gcp-catalog/steps.json")).unwrap()
}
fn request(step: &Value) -> Request<Vec<u8>> {
    let r = &step["Request"];
    Request::builder()
        .method(r["Method"].as_str().unwrap())
        .uri(r["Path"].as_str().unwrap())
        .body(if r["Body"].is_null() {
            vec![]
        } else {
            serde_json::to_vec(&r["Body"]).unwrap()
        })
        .unwrap()
}

#[test]
fn replay_go_lifecycle() {
    let mut db = setup();
    let mut seen = std::collections::BTreeSet::new();
    let steps = steps();
    assert_eq!(steps.len(), 7);
    for step in steps {
        let req = request(&step);
        assert!(handles(&req));
        let res = handle(&mut db, &Clock, OWNER, false, &req).unwrap();
        let body: Value = serde_json::from_slice(res.body()).unwrap();
        assert_eq!(
            res.status().as_u16() as u64,
            step["Status"].as_u64().unwrap(),
            "{body}"
        );
        assert_eq!(body, step["Response"]);
        assert_eq!(snapshot(&db), step["Resources"]);
        let operation = step["Request"]["Operation"].as_str().unwrap();
        let verb = operation.rsplit('.').next().unwrap();
        assert_eq!(
            res.headers()["X-Simulator-GCP-Permission"],
            format!(
                "logging.exclusions.{}",
                if verb == "patch" { "update" } else { verb }
            )
        );
        seen.insert(operation.to_owned());
        let state:(i64,i64,i64,i64)=db.query_row("SELECT next,(SELECT count(*) FROM gcp_catalog_requests),(SELECT count(*) FROM gcp_catalog_operations),(SELECT count(*) FROM gcp_catalog_waiting) FROM gcp_catalog_sequence",[],|r|Ok((r.get(0)?,r.get(1)?,r.get(2)?,r.get(3)?))).unwrap();
        assert_eq!(state, (2, 0, 0, 0));
    }
    assert_eq!(seen.len(), 5);
}
#[test]
fn repeated_create_preserves_metadata() {
    let mut db = setup();
    let req = request(&steps()[0]);
    assert_eq!(
        handle(&mut db, &Clock, OWNER, false, &req)
            .unwrap()
            .status(),
        200
    );
    let before = snapshot(&db);
    let reply = handle(&mut db, &Clock, OWNER, false, &req).unwrap();
    assert_eq!(reply.status(), 409);
    let error: Value = serde_json::from_slice(reply.body()).unwrap();
    assert_eq!(error["error"]["status"], "ALREADY_EXISTS");
    assert_eq!(before, snapshot(&db));
    assert_eq!(
        db.query_row("SELECT next FROM gcp_catalog_sequence", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        2
    );
}

#[test]
fn failed_insert_rolls_back_sequence() {
    let mut db = setup();
    db.execute_batch("CREATE TEMP TRIGGER unavailable BEFORE INSERT ON gcp_catalog_resources BEGIN SELECT RAISE(ABORT,'storage unavailable'); END;").unwrap();
    let reply = handle(&mut db, &Clock, OWNER, false, &request(&steps()[0])).unwrap();
    assert_eq!(reply.status(), 500);
    assert_eq!(snapshot(&db), json!([]));
    assert_eq!(
        db.query_row("SELECT next FROM gcp_catalog_sequence", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        1
    );
}

#[test]
fn unported_bindings_have_no_state_effects() {
    let mut db = setup();
    for path in [
        "/logging/v2/projects/tenkacloud-local/locations/global/buckets",
        "/apigateway/v1/projects/tenkacloud-local/locations/us-central1/gateways",
    ] {
        let r = Request::post(path).body(b"{}".to_vec()).unwrap();
        assert!(!handles(&r));
        let res = handle(&mut db, &Clock, OWNER, false, &r).unwrap();
        assert_eq!(res.status(), 501);
        let value: Value = serde_json::from_slice(res.body()).unwrap();
        assert_eq!(value["error"]["status"], "UNIMPLEMENTED");
    }
    assert_eq!(snapshot(&db), json!([]));
    let other = Request::get("/sqladmin/v1/projects/tenkacloud-local/instances")
        .body(vec![])
        .unwrap();
    assert!(!handles(&other));
    assert!(handle(&mut db, &Clock, OWNER, false, &other).is_none());
    let compute = Request::get("/compute/v1/projects").body(vec![]).unwrap();
    assert!(!handles(&compute));
}

#[test]
fn standard_google_parameters_keep_list_response() {
    let mut db = setup();
    for version in ["1", "2"] {
        let req=Request::get(format!("/logging/v2/projects/tenkacloud-local/exclusions?prettyPrint=false&%24.xgafv={version}&alt=json")).body(vec![]).unwrap();
        let res = handle(&mut db, &Clock, OWNER, false, &req).unwrap();
        assert_eq!(res.status(), 200);
        assert_eq!(
            serde_json::from_slice::<Value>(res.body()).unwrap(),
            json!({"exclusions":[]})
        );
    }
}

#[test]
fn encoded_resource_and_system_options_reuse_the_saved_exclusion() {
    let mut db = setup();
    let steps = steps();
    let create = request(&steps[0]);
    assert_eq!(
        handle(&mut db, &Clock, OWNER, false, &create)
            .unwrap()
            .status(),
        200
    );
    let get = Request::get("/logging/v2/projects/tenkacloud%2Dlocal/exclusions/%73ample?quotaUser=sample&key=placeholder&prettyPrint=false&alt=json&$.xgafv=2")
        .body(vec![]).unwrap();
    assert!(handles(&get));
    let reply = handle(&mut db, &Clock, OWNER, false, &get).unwrap();
    assert_eq!(reply.status(), 200);
    assert_eq!(
        serde_json::from_slice::<Value>(reply.body()).unwrap(),
        steps[1]["Response"]
    );
    assert_eq!(snapshot(&db), steps[1]["Resources"]);
}
