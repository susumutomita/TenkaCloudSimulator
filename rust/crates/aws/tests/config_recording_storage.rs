//! Direct compilation of the service hooks pending shared registration.
#[path = "../../catalog-management/src/config/mod.rs"]
mod config_recording;
use config_recording::{Context, Fault, Result, queries::execute};
use rusqlite::{Connection, params};
use serde_json::{Value, json};
const REGION: &str = "us-east-1";
const TYPE: &str = "AWS::Athena::WorkGroup";
const LIST: &str = "ListDiscoveredResources";
const HISTORY: &str = "GetResourceConfigHistory";
const BATCH: &str = "BatchGetResourceConfig";
fn setup(db: &Connection) {
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    db.execute_batch("INSERT INTO aws_config_recorder_status VALUES('us-east-1',1,0,NULL,'Pending',NULL);
 INSERT INTO aws_catalog_resources VALUES('config','us-east-1','configurationRecorder','','default','default','recorder','{}','{}',1,1);
 INSERT INTO aws_catalog_resources VALUES('athena','us-east-1','workGroup','','one','one','arn-one','{\"Name\":\"one\"}','{}',2,1);
 INSERT INTO aws_catalog_resources VALUES('athena','us-east-1','workGroup','','two','two','arn-two','{}','{}',3,1);
 INSERT INTO aws_catalog_resources VALUES('athena','us-west-2','workGroup','','other','other','arn-other','{}','{}',4,1);").unwrap()
}
fn call(db: &mut Connection, now_ms: i64, op: &str, input: Value) -> Result<Value> {
    let tx = db.transaction()?;
    let ctx = Context {
        account: "000000000000",
        region: REGION,
        now_ms,
    };
    let result = execute(
        &tx,
        &ctx,
        op,
        &input,
        |a, r| a == format!("config:{op}") && r == "*",
        config_recording::rules::evaluate,
    )?;
    tx.commit()?;
    Ok(result)
}
fn key(name: &str) -> Value {
    json!({"resourceType":TYPE,"resourceId":name})
}
fn count(db: &Connection) -> i64 {
    db.query_row("SELECT count(*) FROM aws_config_items", [], |r| r.get(0))
        .unwrap()
}
#[test]
fn sequence_replacement_and_reopen() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    setup(&db);
    let page = call(&mut db, 1000, LIST, json!({"resourceType":TYPE,"limit":1})).unwrap();
    assert_eq!(page["resourceIdentifiers"][0]["resourceId"], "one");
    let token = &page["nextToken"];
    assert_eq!(
        call(
            &mut db,
            1000,
            LIST,
            json!({"resourceType":TYPE,"nextToken":token})
        )
        .unwrap()["resourceIdentifiers"][0]["resourceId"],
        "two"
    );
    assert_eq!(
        call(
            &mut db,
            1000,
            LIST,
            json!({"resourceType":TYPE,"nextToken":token,"resourceName":"one"})
        ),
        Err(Fault::InvalidToken)
    );
    assert_eq!(count(&db), 2);
    db.execute(
        "UPDATE aws_catalog_resources SET tags=? WHERE seq=2",
        [r#"{"owner":"blue"}"#],
    )
    .unwrap();
    call(&mut db, 2000, HISTORY, key("one")).unwrap();
    db.execute("UPDATE aws_catalog_resources SET seq=5 WHERE seq=2", [])
        .unwrap();
    let items = call(&mut db, 3000, HISTORY, key("one")).unwrap();
    let history = items["configurationItems"].as_array().unwrap();
    assert_eq!(history.len(), 4);
    assert_eq!(history[0]["configurationItemStatus"], "ResourceDiscovered");
    assert_eq!(history[1]["configurationItemStatus"], "ResourceDeleted");
    assert!(history[1].get("configuration").is_none());
    assert_eq!(history[2]["configurationItemStatus"], "OK");
    assert_eq!(history[2]["tags"]["owner"], "blue");
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let mut req = key("one");
    req["limit"] = json!(1);
    req["chronologicalOrder"] = json!("Forward");
    let page = call(&mut db, 4000, HISTORY, req.clone()).unwrap();
    assert_eq!(page["configurationItems"][0]["configurationStateId"], "1");
    req["nextToken"] = page["nextToken"].clone();
    assert_eq!(
        call(&mut db, 5000, HISTORY, req).unwrap()["configurationItems"][0]["configurationItemStatus"],
        "OK"
    );
    let result = call(
        &mut db,
        5000,
        BATCH,
        json!({"resourceKeys":[key("one"),key("one"),key("missing")]}),
    )
    .unwrap();
    assert_eq!(
        result["baseConfigurationItems"].as_array().unwrap().len(),
        1
    );
    assert!(result["baseConfigurationItems"][0].get("tags").is_none());
}
#[test]
fn denial_invalid_input_and_failed_sync_do_not_capture() {
    let mut db = Connection::open_in_memory().unwrap();
    setup(&db);
    let ctx = Context {
        account: "000000000000",
        region: REGION,
        now_ms: 10,
    };
    for allowed in [false, true] {
        let tx = db.transaction().unwrap();
        let err = execute(
            &tx,
            &ctx,
            LIST,
            &json!({"resourceType":TYPE}),
            |_, _| allowed,
            |_, _| {
                assert!(allowed);
                Err(Fault::Storage)
            },
        );
        assert_eq!(
            err,
            Err(if allowed {
                Fault::Storage
            } else {
                Fault::Denied
            })
        );
        tx.rollback().unwrap();
    }
    assert_eq!(
        call(&mut db, 20, HISTORY, key("missing")),
        Err(Fault::NotDiscovered)
    );
    assert_eq!(
        call(
            &mut db,
            20,
            LIST,
            json!({"resourceType":TYPE,"resourceIds":["one"],"resourceName":"one"})
        ),
        Err(Fault::Invalid)
    );
    assert_eq!(
        call(
            &mut db,
            20,
            HISTORY,
            json!({"resourceType":TYPE,"resourceId":"one","earlierTime":20})
        ),
        Err(Fault::InvalidTimeRange)
    );
    assert_eq!(count(&db), 0);
    db.execute_batch("CREATE TRIGGER fail_item BEFORE INSERT ON aws_config_items WHEN NEW.resource_id='two' BEGIN SELECT RAISE(ABORT,'failed'); END;").unwrap();
    assert_eq!(call(&mut db, 30, HISTORY, key("one")), Err(Fault::Storage));
    assert_eq!(count(&db), 0);
}
#[test]
fn stopped_excluded_and_private_stack_metadata() {
    let mut db = Connection::open_in_memory().unwrap();
    setup(&db);
    db.execute_batch("UPDATE aws_config_recorder_status SET recording=0;
 INSERT INTO aws_catalog_resources VALUES('rds','us-east-1','dbSubnetGroup','','group','group','group','{\"SimulatorStack\":\"private\",\"Name\":\"demo\"}','{}',5,1);").unwrap();
    let ty = "AWS::RDS::DBSubnetGroup";
    call(&mut db, 1, LIST, json!({"resourceType":ty})).unwrap();
    assert_eq!(count(&db), 0);
    db.execute("UPDATE aws_config_recorder_status SET recording=1", [])
        .unwrap();
    let group = json!({"recordingGroup":{"recordingStrategy":{"useOnly":"INCLUSION_BY_RESOURCE_TYPES"},"resourceTypes":[ty]}});
    db.execute(
        "UPDATE aws_catalog_resources SET document=? WHERE seq=1",
        [group.to_string()],
    )
    .unwrap();
    let h = call(
        &mut db,
        2,
        HISTORY,
        json!({"resourceType":ty,"resourceId":"group"}),
    )
    .unwrap();
    assert_eq!(
        h["configurationItems"][0]["configuration"],
        r#"{"Name":"demo"}"#
    );
    assert_eq!(count(&db), 1);
    db.execute("DELETE FROM aws_catalog_resources WHERE seq=5", [])
        .unwrap();
    let deleted = call(
        &mut db,
        3,
        LIST,
        json!({"resourceType":ty,"includeDeletedResources":true}),
    )
    .unwrap();
    assert_eq!(
        deleted["resourceIdentifiers"][0]["resourceDeletionTime"],
        0.003
    );
    assert_eq!(
        call(&mut db, 4, LIST, json!({"resourceType":ty})).unwrap()["resourceIdentifiers"],
        json!([])
    );
}
#[test]
fn history_cap_keeps_live_items_and_forgets_evicted_tombstones() {
    let mut db = Connection::open_in_memory().unwrap();
    setup(&db);
    call(&mut db, 1, LIST, json!({"resourceType":TYPE})).unwrap();
    db.execute("DELETE FROM aws_catalog_resources WHERE seq=3", [])
        .unwrap();
    call(&mut db, 2, LIST, json!({"resourceType":TYPE})).unwrap();
    db.execute("WITH RECURSIVE numbers(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM numbers WHERE n<1001)
 INSERT INTO aws_config_items(region,resource_type,resource_id,resource_name,arn,capture_ms,status,configuration,tags)
 SELECT ?,?,'one','one','arn-one',n,'OK','{}','{}' FROM numbers",params![REGION,TYPE]).unwrap();
    call(&mut db, 3000, LIST, json!({"resourceType":TYPE})).unwrap();
    assert_eq!(count(&db), 1001);
    assert_eq!(
        call(&mut db, 3001, HISTORY, key("two")),
        Err(Fault::NotDiscovered)
    );
}

#[test]
fn arn_identity_and_exclusion_of_previously_recorded_type() {
    let mut db = Connection::open_in_memory().unwrap();
    setup(&db);
    let cert = "arn:aws:acm:us-east-1:000000000000:certificate/demo";
    let mut keys = vec![key("one")];
    for (index, (service, kind, ty)) in [
        ("acm", "certificate", "AWS::ACM::Certificate"),
        ("cloudtrail", "trail", "AWS::CloudTrail::Trail"),
        ("codebuild", "project", "AWS::CodeBuild::Project"),
        ("events", "eventBus", "AWS::Events::EventBus"),
        ("rds", "dbSubnetGroup", "AWS::RDS::DBSubnetGroup"),
        (
            "redshift",
            "clusterParameterGroup",
            "AWS::Redshift::ClusterParameterGroup",
        ),
        (
            "redshift",
            "clusterSubnetGroup",
            "AWS::Redshift::ClusterSubnetGroup",
        ),
    ]
    .iter()
    .enumerate()
    {
        let arn = if *service == "acm" {
            cert.to_owned()
        } else {
            format!("synthetic-{index}")
        };
        db.execute(
            "INSERT INTO aws_catalog_resources VALUES(?,?,?,'','id','demo',?,'{}','{}',?,1)",
            params![service, REGION, kind, arn, index as i64 + 5],
        )
        .unwrap();
        keys.push(json!({"resourceType":ty,"resourceId":if *service=="acm"{cert}else{"demo"}}));
    }
    let batch = call(&mut db, 10, BATCH, json!({"resourceKeys":keys})).unwrap();
    assert_eq!(batch["baseConfigurationItems"].as_array().unwrap().len(), 8);
    assert_eq!(batch["baseConfigurationItems"][1]["resourceId"], cert);
    assert!(
        batch["baseConfigurationItems"][1]
            .get("resourceName")
            .is_none()
    );
    let group = json!({"recordingGroup":{"recordingStrategy":{"useOnly":"EXCLUSION_BY_RESOURCE_TYPES"},"exclusionByResourceTypes":{"resourceTypes":[TYPE]}}});
    db.execute(
        "UPDATE aws_catalog_resources SET document=? WHERE seq=1",
        [group.to_string()],
    )
    .unwrap();
    db.execute("DELETE FROM aws_catalog_resources WHERE seq=2", [])
        .unwrap();
    let items = call(&mut db, 20, HISTORY, key("one")).unwrap();
    assert_eq!(items["configurationItems"].as_array().unwrap().len(), 1);
    assert_eq!(
        items["configurationItems"][0]["configurationItemStatus"],
        "ResourceDiscovered"
    );
}

#[path = "config/compliance.rs"]
mod compliance;

#[path = "config/definitions.rs"]
mod definitions;

#[path = "config/management.rs"]
mod management;
