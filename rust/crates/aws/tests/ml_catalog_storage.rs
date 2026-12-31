//! Compile the exact service modules while catalog dependencies await registration.
#[path = "../../aws-catalog/src/bedrock_foundation.rs"]
mod bedrock_foundation;
#[path = "../../aws-catalog/src/bedrock_inventory.rs"]
mod bedrock_inventory;
#[path = "../../aws-catalog/src/forecast_baseline.rs"]
mod forecast_baseline;
#[path = "../../aws-catalog/src/forecast_values.rs"]
mod forecast_values;
use forecast_values::{Fault, generate, query};
use rusqlite::{Connection, params};
use serde_json::{Value, json};
const REGION: &str = "us-east-1";
const P: &str = "arn:aws:forecast:us-east-1:000000000000:predictor/demo";
const F: &str = "arn:aws:forecast:us-east-1:000000000000:forecast/demo";
fn owner(db: &Connection, kind: &str, arn: &str, doc: Value) {
    db.execute(
        "INSERT INTO aws_catalog_resources VALUES('forecast',?,?,'','demo','demo',?,?,'{}',1,1)",
        params![REGION, kind, arn, doc.to_string()],
    )
    .unwrap();
}
#[test]
fn inventory_uses_only_current_mappings() {
    let list = |input: &Value, ids: Vec<String>| {
        bedrock_inventory::execute(REGION, "ListFoundationModels", input, |_, _| true, || ids)
    };
    assert_eq!(
        list(&json!({}), vec![]).unwrap(),
        json!({"modelSummaries":[]})
    );
    let listed = list(
        &json!({}),
        vec!["local.fixture".into(), "global.example".into()],
    )
    .unwrap();
    let row = &listed["modelSummaries"][0];
    assert_eq!(row["modelId"], "local.fixture");
    assert_eq!(row.as_object().unwrap().len(), 2);
    let read = bedrock_inventory::execute(
        REGION,
        "GetFoundationModel",
        &json!({"modelIdentifier":row["modelArn"]}),
        |a, r| a == "bedrock:GetFoundationModel" && r == row["modelArn"],
        || vec!["local.fixture".into()],
    )
    .unwrap();
    assert_eq!(&read["modelDetails"], row);
    assert_eq!(
        list(&json!({"byProvider":"Example"}), vec![]),
        Err(bedrock_foundation::Error::InvalidInput)
    );
}
#[test]
fn deferred_owner_rollback_reopen_and_query() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    owner(
        &db,
        "predictor",
        P,
        json!({"ForecastHorizon":2,"ForecastTypes":["mean","0.5"],"DatasetGroupArn":"group"}),
    );
    let bytes = br#"{"frequency":"D","start":0,"values":{"observed":[1,2,3,4,5,6]}}"#;
    db.execute(
        "INSERT INTO aws_forecast_values VALUES(?,'item_id=demo',?)",
        params![P, bytes.as_slice()],
    )
    .unwrap();
    for commit in [false, true] {
        let tx = db.transaction().unwrap();
        let mut req = json!({"PredictorArn":P});
        generate(&tx, REGION, F, &mut req).unwrap();
        assert_eq!(req["DatasetGroupArn"], "group");
        if commit {
            owner(&tx, "forecast", F, req);
            tx.commit().unwrap()
        } else {
            assert!(tx.commit().is_err())
        }
    }
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let tx = db.transaction().unwrap();
    let data: Vec<u8> = tx
        .query_row(
            "SELECT data FROM aws_forecast_values WHERE owner=?",
            [F],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(
        data,
        br#"{"frequency":"D","start":6,"values":{"mean":[3.5,3.5],"p50":[3,3]}}"#
    );
    let mut q = json!({"ForecastArn":F,"Filters":{"item_id":"demo"},"StartDate":"1970-01-07T00:00:00","EndDate":"1970-01-07T00:00:00"});
    assert_eq!(query(&tx, REGION, &q, |_, _| false), Err(Fault::Denied));
    assert_eq!(
        query(&tx, "us-west-2", &q, |_, _| true),
        Err(Fault::NotFound)
    );
    let result = query(&tx, REGION, &q, |action, arn| {
        action == "forecast:QueryForecast" && arn == F
    })
    .unwrap();
    assert_eq!(
        result["Forecast"]["Predictions"]["mean"],
        json!([{"Timestamp":"1970-01-07T00:00:00","Value":3.5}])
    );
    q["EndDate"] = json!("1970-02-30T00:00:00");
    assert_eq!(
        query(&tx, REGION, &q, |_, _| panic!()),
        Err(Fault::InvalidInput)
    );
    q["NextToken"] = json!("extra");
    assert_eq!(
        query(&tx, REGION, &q, |_, _| panic!()),
        Err(Fault::InvalidNextToken)
    );
    tx.execute("DELETE FROM aws_catalog_resources WHERE arn=?", [F])
        .unwrap();
    assert_eq!(
        tx.query_row(
            "SELECT count(*) FROM aws_forecast_values WHERE owner=?",
            [F],
            |r| r.get::<_, i64>(0)
        )
        .unwrap(),
        0
    );
}
