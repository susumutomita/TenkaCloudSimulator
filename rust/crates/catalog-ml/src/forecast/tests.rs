//! The stored bytes are those of the reference implementation in Go.
use super::{Fault, generate, jobs, query, training};
use rusqlite::{Connection, Transaction, params};
use serde_json::{Value, json};
mod seasons;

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
/// The error code of a refusal.
fn code<T>(result: super::Result<T>) -> &'static str {
    match result {
        Err(Fault::Refused(code, _)) => code,
        Err(Fault::Denied) => "denied",
        Err(Fault::Storage) => "storage",
        Ok(_) => "accepted",
    }
}
const INVALID: &str = "InvalidInputException";
const MISSING: &str = "ResourceNotFoundException";

/// Keep an object in its dataset, as an import job does.
fn import(
    tx: &Transaction<'_>,
    region: &str,
    dataset: &str,
    job: &str,
    incremental: bool,
    data: &[u8],
) -> super::Result<f64> {
    let format = "yyyy-MM-dd";
    let doc = super::document(tx, region, "dataset", dataset)?;
    let (count, _) = jobs::statistics(&doc, format, data).map_err(super::invalid)?;
    let size = training::save_import(tx, &doc, job, format, incremental, data, (dataset, count))?;
    size.ok_or(Fault::Storage)
}

#[test]
fn deferred_owner_rollback_reopen_and_query() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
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
    assert_eq!(code(query(&tx, REGION, &q, |_, _| false)), "denied");
    assert_eq!(code(query(&tx, "us-west-2", &q, |_, _| true)), MISSING);
    let result = query(&tx, REGION, &q, |action, arn| {
        action == "forecast:QueryForecast" && arn == F
    })
    .unwrap();
    assert_eq!(
        result["Forecast"]["Predictions"]["mean"],
        json!([{"Timestamp":"1970-01-07T00:00:00","Value":3.5}])
    );
    q["EndDate"] = json!("1970-02-30T00:00:00");
    assert_eq!(code(query(&tx, REGION, &q, |_, _| panic!())), INVALID);
    q["NextToken"] = json!("extra");
    assert_eq!(
        code(query(&tx, REGION, &q, |_, _| panic!())),
        "InvalidNextTokenException"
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

#[test]
fn import_replace_and_train_after_restart() {
    use training::train;
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    owner(&db, "datasetGroup", "g", json!({"DatasetArns":["d"]}));
    owner(
        &db,
        "dataset",
        "d",
        json!({"Domain":"RETAIL","DatasetType":"TARGET_TIME_SERIES","Schema":{"Attributes":[
 {"AttributeName":"timestamp","AttributeType":"timestamp"},{"AttributeName":"item_id","AttributeType":"string"},
 {"AttributeName":"demand","AttributeType":"float"},{"AttributeName":"store","AttributeType":"string"}]}}),
    );
    let tx = db.transaction().unwrap();
    let data = b"1969-12-31,\"a,b\",1,x\r\n1970-01-02,\"a,b\",5,x\n";
    assert_eq!(
        import(&tx, REGION, "d", "one", false, data).unwrap(),
        data.len() as f64 / 1e9
    );
    import(
        &tx,
        REGION,
        "d",
        "two",
        true,
        b"1969-12-31,\"a,b\",3,x\n1969-12-31,\"a,b\",4,y",
    )
    .unwrap();
    assert_eq!(
        code(import(
            &tx,
            REGION,
            "d",
            "bad",
            false,
            b"1970-01-01,a,inf,x"
        )),
        INVALID
    );
    assert_eq!(
        code(import(&tx, "us-west-1", "d", "bad", false, data)),
        MISSING
    );
    tx.commit().unwrap();
    db.execute_batch("CREATE TRIGGER reject_replace BEFORE INSERT ON aws_forecast_data BEGIN SELECT RAISE(ABORT,'write failed'); END;").unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(
        code(import(&tx, REGION, "d", "replace", false, data)),
        "storage"
    );
    tx.rollback().unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let tx = db.transaction().unwrap();
    let mut req = json!({"AlgorithmArn":"arn:aws:forecast:::algorithm/TenkaCloudSimulator-Seasonal-Empirical-Baseline","ForecastHorizon":2,"InputDataConfig":{"DatasetGroupArn":"g"},"FeaturizationConfig":{"ForecastFrequency":"D"}});
    assert_eq!(code(train(&tx, REGION, P, &mut req)), INVALID);
    req["ForecastHorizon"] = json!(1);
    assert_eq!(code(super::input::predictor(&req)), "accepted");
    for (path, value) in [
        ("ForecastTypes", json!(["0.5", "0.50"])),
        ("TrainingParameters", json!({"x":"1"})),
        (
            "FeaturizationConfig",
            json!({"ForecastFrequency":"D","ForecastDimensions":["store"]}),
        ),
        (
            "InputDataConfig",
            json!({"DatasetGroupArn":"g","SupplementaryFeatures":[]}),
        ),
    ] {
        let mut bad = req.clone();
        bad[path] = value;
        assert_eq!(code(super::input::predictor(&bad)), INVALID);
    }
    train(&tx, REGION, P, &mut req).unwrap();
    assert_eq!(req["DatasetImportJobArns"], json!(["one", "two"]));
    owner(&tx, "predictor", P, req);
    tx.commit().unwrap();
    drop(db);
    let db = Connection::open(file.path()).unwrap();
    let saved: Vec<u8> = db
        .query_row(
            "SELECT data FROM aws_forecast_values WHERE owner=? AND item='item_id=a,b'",
            [P],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(
        saved,
        br#"{"frequency":"D","start":-1,"values":{"observed":[7,0,5]}}"#
    );
    assert_eq!(
        db.query_row(
            "SELECT rows FROM aws_forecast_data WHERE dataset='d'",
            [],
            |r| r.get::<_, i64>(0)
        )
        .unwrap(),
        4
    );
}

#[test]
fn failure_jobs_survive_restart_without_replacing_data() {
    use jobs::{Scope, Source, create};
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    db.execute("INSERT INTO aws_catalog_sequence VALUES(1,2)", [])
        .unwrap();
    let scope = Scope {
        region: REGION,
        account: "000000000000",
        now: "2026-01-01T00:00:00Z",
    };
    let dataset = "arn:aws:forecast:us-east-1:000000000000:dataset/demo";
    owner(
        &db,
        "dataset",
        dataset,
        json!({"DatasetType":"TARGET_TIME_SERIES","Schema":{"Attributes":[{"AttributeName":"value","AttributeType":"float"},{"AttributeName":"quantity","AttributeType":"integer"}]}}),
    );
    let input = |name: &str| json!({"DatasetArn":dataset,"DatasetImportJobName":name,"DataSource":{"S3Config":{"RoleArn":"arn:aws:iam::000000000000:role/demo","Path":"s3://demo/input.csv"}},"Tags":[{"Key":"team","Value":"blue"}]});
    let tx = db.transaction().unwrap();
    for deny in [
        "iam:PassRole",
        "forecast:TagResource",
        "forecast:CreateDatasetImportJob",
    ] {
        assert_eq!(
            code(create(
                &tx,
                &scope,
                &input("blocked"),
                |a, _| a != deny,
                |_, _| panic!("unauthorized read")
            )),
            "denied"
        );
    }
    let mut reserved = input("reserved");
    reserved["Tags"][0]["Key"] = json!("aWs:team");
    assert_eq!(
        code(create(&tx, &scope, &reserved, |_, _| true, |_, _| panic!())),
        INVALID
    );
    let original = b"1,9007199254740992\n3,9007199254740993\nNaN,\n";
    for (name, src) in [
        ("valid", Source::Bytes(original.to_vec())),
        ("missing", Source::Missing),
        ("role", Source::Untrusted),
        ("policy", Source::Denied),
        ("invalid", Source::Bytes(b"2,1.5".to_vec())),
        ("empty", Source::Bytes(b"".to_vec())),
    ] {
        create(&tx, &scope, &input(name), |_, _| true, |_, _| Ok(src)).unwrap();
    }
    assert_eq!(
        code(create(
            &tx,
            &scope,
            &input("valid"),
            |_, _| true,
            |_, _| panic!()
        )),
        "ResourceAlreadyExistsException"
    );
    tx.commit().unwrap();
    db.execute_batch("CREATE TRIGGER refuse_job BEFORE INSERT ON aws_catalog_resources BEGIN SELECT RAISE(ABORT,'failed'); END;").unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(
        code(create(
            &tx,
            &scope,
            &input("rollback"),
            |_, _| true,
            |_, _| Ok(Source::Bytes(b"9,1".to_vec()))
        )),
        "storage"
    );
    tx.rollback().unwrap();
    drop(db);
    let db = Connection::open(file.path()).unwrap();
    let docs = db
        .prepare(
            "SELECT document FROM aws_catalog_resources WHERE kind='datasetImportJob' ORDER BY seq",
        )
        .unwrap()
        .query_map([], |r| r.get::<_, String>(0))
        .unwrap()
        .map(|s| serde_json::from_str::<Value>(&s.unwrap()).unwrap())
        .collect::<Vec<_>>();
    assert_eq!(docs.len(), 6);
    assert_eq!(docs[0]["Status"], "ACTIVE");
    assert_eq!(
        docs[0]["FieldStatistics"]["value"],
        json!({"Count":3,"CountNan":1,"CountNull":0,"CountDistinct":3,"Min":"1","Max":"3","Avg":2,"Stddev":1})
    );
    assert_eq!(docs[0]["FieldStatistics"]["quantity"]["Stddev"], 0.5);
    for (job, message) in docs[1..].iter().zip([
        "does not exist",
        "cannot assume",
        "not allowed",
        "not an integer",
        "no rows",
    ]) {
        assert_eq!(job["Status"], "CREATE_FAILED");
        assert!(job["Message"].as_str().unwrap().contains(message));
        assert!(job.get("FieldStatistics").is_none() && job.get("DataSize").is_none());
    }
    assert_eq!(
        db.query_row("SELECT data FROM aws_forecast_objects", [], |r| r
            .get::<_, Vec<u8>>(0))
            .unwrap(),
        original
    );
    assert_eq!(
        db.query_row("SELECT next FROM aws_catalog_sequence", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        8
    );
}
