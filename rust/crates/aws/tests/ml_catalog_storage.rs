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

#[test]
fn import_replace_and_train_after_restart() {
    use forecast_values::training::{import, train};
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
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
    let format = "yyyy-MM-dd";
    let tx = db.transaction().unwrap();
    let data = b"1969-12-31,\"a,b\",1,x\r\n1970-01-02,\"a,b\",5,x\n";
    assert_eq!(
        import(&tx, REGION, "d", "one", format, false, data).unwrap(),
        data.len() as f64 / 1e9
    );
    import(
        &tx,
        REGION,
        "d",
        "two",
        format,
        true,
        b"1969-12-31,\"a,b\",3,x\n1969-12-31,\"a,b\",4,y",
    )
    .unwrap();
    assert_eq!(
        import(
            &tx,
            REGION,
            "d",
            "bad",
            format,
            false,
            b"1970-01-01,a,inf,x"
        ),
        Err(Fault::InvalidInput)
    );
    assert_eq!(
        import(&tx, "us-west-1", "d", "bad", format, false, data),
        Err(Fault::NotFound)
    );
    tx.commit().unwrap();
    db.execute_batch("CREATE TRIGGER reject_replace BEFORE INSERT ON aws_forecast_data BEGIN SELECT RAISE(ABORT,'write failed'); END;").unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(
        import(&tx, REGION, "d", "replace", format, false, data),
        Err(Fault::Storage)
    );
    tx.rollback().unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let tx = db.transaction().unwrap();
    let mut req = json!({"AlgorithmArn":"arn:aws:forecast:::algorithm/TenkaCloudSimulator-Seasonal-Empirical-Baseline","ForecastHorizon":2,"InputDataConfig":{"DatasetGroupArn":"g"},"FeaturizationConfig":{"ForecastFrequency":"D"}});
    assert_eq!(train(&tx, REGION, P, &mut req), Err(Fault::InvalidInput));
    req["ForecastHorizon"] = json!(1);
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
        assert_eq!(train(&tx, REGION, P, &mut bad), Err(Fault::InvalidInput));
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
fn draft_replaces_old_policies_and_preserves_generated_metadata() {
    use bedrock_foundation::Error;
    use bedrock_inventory::guardrail::{draft, replace};
    let seed = json!({"guardrailId":"demo","createdAt":"first","version":"DRAFT"});
    let mut req = json!({"name":"fixture","description":"old","blockedInputMessaging":"in","blockedOutputsMessaging":"out","topicPolicyConfig":{"topicsConfig":[{"name":"example"}]}});
    let initial = replace(&seed, &req, "first").unwrap();
    assert_eq!(initial["topicPolicy"]["topics"][0]["name"], "example");
    req = json!({"name":"renamed","blockedInputMessaging":"in","blockedOutputsMessaging":"out","contentPolicyConfig":{"filtersConfig":[{"type":"HATE"}]}});
    let changed = replace(&initial, &req, "second").unwrap();
    assert!(changed.get("topicPolicy").is_none() && changed.get("description").is_none());
    assert_eq!(changed["contentPolicy"]["filters"][0]["type"], "HATE");
    assert_eq!(changed["createdAt"], "first");
    assert_eq!(changed["updatedAt"], "second");
    assert_eq!(changed["guardrailId"], "demo");
    req["kmsKeyId"] = json!("alias/example");
    assert_eq!(replace(&initial, &req, "second"), Err(Error::InvalidInput));
    assert_eq!(
        draft(&json!({"guardrailVersion":"1"})),
        Err(Error::NotFound)
    );
    assert!(draft(&json!({"guardrailVersion":"DRAFT"})).is_ok());
}

#[test]
fn failure_jobs_survive_restart_without_replacing_data() {
    use forecast_values::training::jobs::{Scope, Source, create};
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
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
            create(
                &tx,
                &scope,
                &input("blocked"),
                |a, _| a != deny,
                |_, _| panic!("unauthorized read")
            ),
            Err(Fault::Denied)
        );
    }
    let mut reserved = input("reserved");
    reserved["Tags"][0]["Key"] = json!("aWs:team");
    assert_eq!(
        create(&tx, &scope, &reserved, |_, _| true, |_, _| panic!()),
        Err(Fault::InvalidInput)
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
        create(&tx, &scope, &input("valid"), |_, _| true, |_, _| panic!()),
        Err(Fault::AlreadyExists)
    );
    tx.commit().unwrap();
    db.execute_batch("CREATE TRIGGER refuse_job BEFORE INSERT ON aws_catalog_resources BEGIN SELECT RAISE(ABORT,'failed'); END;").unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(
        create(
            &tx,
            &scope,
            &input("rollback"),
            |_, _| true,
            |_, _| Ok(Source::Bytes(b"9,1".to_vec()))
        ),
        Err(Fault::Storage)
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
