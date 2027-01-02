//! Actual service sources pending shared catalog registration.
use budgets::{Context, Fault, execute};
use cost_explorer::{Unrecorded, record, report};
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_catalog_management::budgets;
use tenka_sim_catalog_management::ce as cost_explorer;
const ACCOUNT: &str = "000000000000";
const NOW: i64 = 1767225600;
const CTX: Context = Context {
    account: ACCOUNT,
    now: "2026-01-01T00:00:00Z",
    selected: Some(1),
};
fn setup(db: &Connection) {
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    db.execute_batch(include_str!("../../../generated/schema/cost-explorer.sql"))
        .unwrap();
    db.execute_batch(
        "PRAGMA foreign_keys=ON; INSERT INTO aws_catalog_sequence VALUES(1,1);
 INSERT INTO buckets VALUES('sample','us-east-1','today');
 INSERT INTO objects VALUES('sample','a','','','',X'010203');
 INSERT INTO aws_s3_tags VALUES('sample','[{\"Key\":\"team\",\"Value\":\"blue\"}]');",
    )
    .unwrap();
}
fn grant(_: &str, _: &str) -> bool {
    true
}
fn create() -> Value {
    json!({"AccountId":ACCOUNT,"Budget":{"BudgetName":"native","TimeUnit":"MONTHLY","BudgetType":"USAGE","BudgetLimit":{"Amount":"10","Unit":"Bytes"}},"ResourceTags":[{"Key":"team","Value":"blue"}]})
}
fn request() -> Value {
    json!({"Granularity":"DAILY","Metrics":["UsageQuantity","UnblendedCost"],"TimePeriod":{"Start":"2026-01-01","End":"2026-01-02"}})
}
#[test]
fn budget_reopen_denial_and_owner_replacement() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    setup(&db);
    let tx = db.transaction().unwrap();
    for denied in [
        "budgets:TagResource",
        "budgets:ModifyBudget",
        "s3:ListAllMyBuckets",
        "s3:ListBucket",
    ] {
        assert_eq!(
            execute(&tx, &CTX, "CreateBudget", &create(), &|a, _| a != denied),
            Err(Fault::Denied)
        );
    }
    let mut bad = create();
    bad["Budget"]["CalculatedSpend"] = json!({});
    assert_eq!(
        execute(&tx, &CTX, "CreateBudget", &bad, &grant),
        Err(Fault::Invalid)
    );
    execute(&tx, &CTX, "CreateBudget", &create(), &grant).unwrap();
    assert_eq!(
        execute(&tx, &CTX, "CreateBudget", &create(), &grant),
        Err(Fault::Duplicate)
    );
    tx.commit().unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    db.execute_batch("PRAGMA foreign_keys=ON").unwrap();
    let tx = db.transaction().unwrap();
    let read = json!({"AccountId":ACCOUNT,"BudgetName":"native"});
    let update = json!({"AccountId":ACCOUNT,"NewBudget":create()["Budget"]});
    tx.execute("UPDATE objects SET data=X'01'", []).unwrap();
    assert_eq!(
        execute(&tx, &CTX, "UpdateBudget", &update, &|a, _| a
            != "s3:ListBucket"),
        Err(Fault::Denied)
    );
    assert_eq!(
        execute(&tx, &CTX, "DescribeBudget", &read, &grant).unwrap()["Budget"]["CalculatedSpend"]["ActualSpend"]
            ["Amount"],
        "3"
    );
    execute(&tx, &CTX, "UpdateBudget", &update, &grant).unwrap();
    assert_eq!(
        execute(
            &tx,
            &CTX,
            "DescribeBudgets",
            &json!({"AccountId":ACCOUNT}),
            &grant
        )
        .unwrap()["Budgets"][0]["CalculatedSpend"]["ActualSpend"]["Amount"],
        "1"
    );
    execute(&tx, &CTX, "DeleteBudget", &read, &grant).unwrap();
    assert_eq!(db_count(&tx), 0);
    execute(&tx, &CTX, "CreateBudget", &create(), &grant).unwrap();
    assert_eq!(
        execute(&tx, &CTX, "UpdateBudget", &update, &grant),
        Err(Fault::Missing)
    );
}
fn db_count(db: &Connection) -> i64 {
    db.query_row("SELECT count(*) FROM aws_budget_runtime", [], |r| r.get(0))
        .unwrap()
}
#[test]
fn runtime_failure_rolls_back_owner_and_sequence() {
    let mut db = Connection::open_in_memory().unwrap();
    setup(&db);
    db.execute_batch("CREATE TRIGGER fail_runtime BEFORE INSERT ON aws_budget_runtime BEGIN SELECT RAISE(ABORT,'failed'); END;").unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(
        execute(&tx, &CTX, "CreateBudget", &create(), &grant),
        Err(Fault::Storage)
    );
    tx.rollback().unwrap();
    assert_eq!(
        db.query_row("SELECT next FROM aws_catalog_sequence", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        1
    );
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_catalog_resources", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}
#[test]
fn latest_daily_and_two_sample_mean_reopen() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    setup(&db);
    let tx = db.transaction().unwrap();
    assert_eq!(
        record(&tx, NOW, 1000, &|a, _| a != "s3:GetBucketTagging"),
        Err(Unrecorded::Fault(Fault::Denied))
    );
    record(&tx, NOW, 1000, &grant).unwrap();
    record(&tx, NOW + 1, 1000, &grant).unwrap();
    tx.execute("UPDATE objects SET data=X'01020304050607'", [])
        .unwrap();
    record(&tx, NOW + 2, 1000, &grant).unwrap();
    assert_eq!(
        record(&tx, NOW, 1000, &grant),
        Err(Unrecorded::Refused(
            "The Cost Explorer observation clock regressed."
        ))
    );
    tx.commit().unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_ce_observations", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        2
    );
    let mut input = request();
    let query = |v: &Value| report(&tx, ACCOUNT, NOW + 2, true, "GetCostAndUsage", v, &grant);
    let total = &query(&input).unwrap()["ResultsByTime"][0]["Total"];
    assert_eq!(total["UsageQuantity"]["Amount"], "7");
    assert_eq!(total["UnblendedCost"]["Amount"], "0.007");
    input["GroupBy"] = json!([{"Type":"TAG","Key":"team"}]);
    assert_eq!(
        query(&input).unwrap()["ResultsByTime"][0]["Groups"][0]["Keys"][0],
        "team$blue"
    );
    input["Filter"] = json!({"Dimensions":{"Key":"REGION","Values":["elsewhere"]}});
    for action in [
        "ce:GetCostAndUsage",
        "s3:ListAllMyBuckets",
        "s3:ListBucket",
        "s3:GetBucketTagging",
    ] {
        assert_eq!(
            report(
                &tx,
                ACCOUNT,
                NOW + 2,
                true,
                "GetCostAndUsage",
                &input,
                &|a, _| a != action
            ),
            Err(Fault::Denied)
        );
    }
    input["Metrics"] = json!(["UsageQuantity", "UsageQuantity"]);
    assert_eq!(query(&input), Err(Fault::Invalid));
    let forecast =
        json!({"TimePeriod":input["TimePeriod"],"Granularity":"DAILY","Metric":"UNBLENDED_COST"});
    assert_eq!(
        report(
            &tx,
            ACCOUNT,
            NOW + 2,
            true,
            "GetCostForecast",
            &forecast,
            &grant
        )
        .unwrap()["Total"]["Amount"],
        "0.005"
    );
    let mut missing = request();
    missing["TimePeriod"]["Start"] = json!("2025-12-31");
    assert_eq!(query(&missing), Err(Fault::Unavailable));
}

#[test]
fn current_version_exclusion_and_observation_rollback() {
    let mut db = Connection::open_in_memory().unwrap();
    setup(&db);
    db.execute_batch(include_str!(
        "../../../generated/schema/source-aws_cur_artifacts.sql"
    ))
    .unwrap();
    db.execute_batch(
        "INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data)
 VALUES('sample','a','first',0,'','','',X'010203');
 INSERT INTO aws_cur_artifacts VALUES('sample','a',1,1)",
    )
    .unwrap();
    let tx = db.transaction().unwrap();
    assert!(budgets::measure(&tx).unwrap().is_empty());
    tx.execute_batch(
        "INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data)
 VALUES('sample','a','second',0,'','','',X'010203')",
    )
    .unwrap();
    assert_eq!(budgets::measure(&tx).unwrap()[0].2, 3);
    record(&tx, NOW, 1, &grant).unwrap();
    tx.rollback().unwrap();
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_ce_observations", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}
