use super::config_recording::rules::execute;
use super::{Connection, Context, Fault, REGION, Result, Value, call, count, json, params, setup};
const START: &str = "StartConfigRulesEvaluation";
const SHOW: &str = "DescribeComplianceByConfigRule";
const STATUS: &str = "DescribeConfigRuleEvaluationStatus";
const DETAILS: &str = "GetComplianceDetailsByConfigRule";
const RESOURCE: &str = "GetComplianceDetailsByResource";
const TY: &str = "AWS::ACM::Certificate";

fn rule() -> Value {
    json!({"Source":{"Owner":"AWS","SourceIdentifier":"REQUIRED_TAGS"},"ConfigRuleState":"ACTIVE",
    "EvaluationModes":[{"Mode":"DETECTIVE"}],"InputParameters":r#"{"tag1Key":"team","tag1Value":"red,blue","tag6Key":"name"}"#})
}
fn seed(db: &Connection) {
    setup(db);
    db.execute("INSERT INTO aws_catalog_resources VALUES('config','us-east-1','configRule','','id','tags','rule',?,'{}',5,1)",[rule().to_string()]).unwrap();
    db.execute_batch("INSERT INTO aws_config_rule_status VALUES('rule',10,NULL,0);
    INSERT INTO aws_catalog_resources VALUES('acm','us-east-1','certificate','','id','first','cert','{}','{\"team\":\"red\",\"name\":\"\"}',6,1);").unwrap();
}
fn query(db: &mut Connection, now_ms: i64, op: &str, input: Value) -> Result<Value> {
    let tx = db.transaction()?;
    let ctx = Context {
        account: "000000000000",
        region: REGION,
        now_ms,
    };
    let result = execute(&tx, &ctx, "aws", op, &input, |action, resource| {
        action == format!("config:{op}")
            && resource
                == if matches!(op, DETAILS | START) {
                    "rule"
                } else {
                    "*"
                }
    })?;
    tx.commit()?;
    Ok(result)
}
fn verdict(db: &mut Connection, now: i64) -> Value {
    query(db, now, SHOW, json!({})).unwrap()["ComplianceByConfigRules"][0]["Compliance"].clone()
}
#[test]
fn snapshots_manual_refresh_and_reopen() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    seed(&db);
    assert_eq!(verdict(&mut db, 1000)["ComplianceType"], "COMPLIANT");
    let key = json!({"ResourceType":TY,"ResourceId":"cert"});
    let result = query(&mut db, 2000, RESOURCE, key.clone()).unwrap();
    assert_eq!(result["EvaluationResults"][0]["ResultRecordedTime"], 1.0);
    db.execute("UPDATE aws_catalog_resources SET tags='{}' WHERE seq=6", [])
        .unwrap();
    let names = json!({"ConfigRuleNames":["tags","tags"]});
    query(&mut db, 3000, START, names.clone()).unwrap();
    let saved: (String, i64, i64) = db
        .query_row(
            "SELECT compliance,ordering_ms,recorded_ms FROM aws_config_evaluations",
            [],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )
        .unwrap();
    assert_eq!(saved, ("COMPLIANT".to_owned(), 1000, 3000));
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    assert_eq!(
        query(&mut db, 62999, START, names.clone()),
        Err(Fault::LimitExceeded)
    );
    assert_eq!(count(&db), 3);
    query(&mut db, 63000, START, names).unwrap();
    call(
        &mut db,
        64000,
        super::HISTORY,
        json!({"resourceType":TY,"resourceId":"cert"}),
    )
    .unwrap();
    let result = query(&mut db, 65000, RESOURCE, key).unwrap();
    assert_eq!(result["EvaluationResults"][0]["ResultRecordedTime"], 64.0);
    assert_eq!(
        result["EvaluationResults"][0]["ComplianceType"],
        "NON_COMPLIANT"
    );
    db.execute("DELETE FROM aws_catalog_resources WHERE seq=6", [])
        .unwrap();
    assert_eq!(
        verdict(&mut db, 66000)["ComplianceType"],
        "INSUFFICIENT_DATA"
    );
    let status = query(&mut db, 67000, STATUS, json!({})).unwrap();
    assert_eq!(
        status["ConfigRulesEvaluationStatus"][0]["LastSuccessfulEvaluationTime"],
        64.0
    );
}
#[test]
fn changes_to_scope_and_required_values() {
    let mut db = Connection::open_in_memory().unwrap();
    seed(&db);
    assert_eq!(verdict(&mut db, 10)["ComplianceType"], "COMPLIANT");
    let mut doc = rule();
    for (scope, expected) in [
        (
            json!({"TagKey":"team","TagValue":"Red"}),
            "INSUFFICIENT_DATA",
        ),
        (json!({"TagKey":"team","TagValue":"red"}), "COMPLIANT"),
        (
            json!({"ComplianceResourceTypes":[TY],"ComplianceResourceId":"other"}),
            "INSUFFICIENT_DATA",
        ),
        (
            json!({"ComplianceResourceTypes":[TY],"ComplianceResourceId":"cert"}),
            "COMPLIANT",
        ),
    ] {
        doc["Scope"] = scope;
        db.execute(
            "UPDATE aws_catalog_resources SET document=? WHERE seq=5",
            [doc.to_string()],
        )
        .unwrap();
        assert_eq!(verdict(&mut db, 20)["ComplianceType"], expected);
    }
    doc["InputParameters"] = json!(r#"{"tag1Key":"team","tag1Value":"Red"}"#);
    db.execute(
        "UPDATE aws_catalog_resources SET document=? WHERE seq=5",
        [doc.to_string()],
    )
    .unwrap();
    assert_eq!(verdict(&mut db, 30)["ComplianceType"], "NON_COMPLIANT");
    assert_eq!(count(&db), 3);
}
#[test]
fn unsupported_invalid_and_denied_leave_state_intact() {
    let mut db = Connection::open_in_memory().unwrap();
    seed(&db);
    for names in [json!([]), json!(["tags", "missing"])] {
        assert_eq!(
            query(&mut db, 10, START, json!({"ConfigRuleNames":names})),
            Err(Fault::Denied)
        );
    }
    assert_eq!(
        query(&mut db, 10, RESOURCE, json!({"ResourceEvaluationId":"id"})),
        Err(Fault::Unsupported)
    );
    for (key, value, error) in [
        (
            "Source",
            json!({"Owner":"CUSTOM_POLICY"}),
            Fault::Unsupported,
        ),
        (
            "EvaluationModes",
            json!([{"Mode":"PROACTIVE"}]),
            Fault::Unsupported,
        ),
        (
            "InputParameters",
            json!(r#"{"tag1Key":"team","tag2Value":"x"}"#),
            Fault::Storage,
        ),
        (
            "InputParameters",
            json!(r#"{"tag1Key":"team","tag7Key":"x"}"#),
            Fault::Storage,
        ),
        ("InputParameters", json!("{}"), Fault::Storage),
        ("Scope", json!({"TagValue":"red"}), Fault::Storage),
        (
            "Scope",
            json!({"ComplianceResourceTypes":TY}),
            Fault::Storage,
        ),
    ] {
        let mut doc = rule();
        doc[key] = value;
        db.execute(
            "UPDATE aws_catalog_resources SET document=? WHERE seq=5",
            [doc.to_string()],
        )
        .unwrap();
        assert_eq!(query(&mut db, 20, SHOW, json!({})), Err(error));
        assert_eq!(
            query(&mut db, 30, START, json!({"ConfigRuleNames":["tags"]})),
            Err(if matches!(key, "InputParameters" | "Scope") {
                Fault::Storage
            } else {
                Fault::Unsupported
            })
        );
        assert_eq!(count(&db), 0);
        let rows: i64 = db
            .query_row("SELECT count(*) FROM aws_config_reevaluations", [], |r| {
                r.get(0)
            })
            .unwrap();
        assert_eq!(rows, 0);
    }
}
#[test]
fn capped_failures_and_scoped_page() {
    let mut db = Connection::open_in_memory().unwrap();
    seed(&db);
    for i in 7..33 {
        db.execute("INSERT INTO aws_catalog_resources VALUES('acm','us-east-1','certificate','',?1,?1,?1,'{}','{}',?2,1)",params![format!("cert-{i}"),i]).unwrap();
    }
    assert_eq!(
        verdict(&mut db, 40)["ComplianceContributorCount"],
        json!({"CappedCount":25,"CapExceeded":true})
    );
    let mut input = json!({"ConfigRuleName":"tags","ComplianceTypes":["NON_COMPLIANT"],"Limit":1});
    let page = query(&mut db, 50, DETAILS, input.clone()).unwrap();
    input["NextToken"] = page["NextToken"].clone();
    let next = query(&mut db, 60, DETAILS, input.clone()).unwrap();
    assert_ne!(page["EvaluationResults"], next["EvaluationResults"]);
    input["ComplianceTypes"] = json!(["COMPLIANT"]);
    assert_eq!(query(&mut db, 70, DETAILS, input), Err(Fault::InvalidToken));
}

#[test]
fn ignored_evaluation_writes_abort_the_whole_pass() {
    let mut db = Connection::open_in_memory().unwrap();
    seed(&db);
    assert_eq!(verdict(&mut db, 10)["ComplianceType"], "COMPLIANT");
    db.execute("UPDATE aws_catalog_resources SET tags='{}' WHERE seq=6", [])
        .unwrap();
    for (event, op) in [
        ("UPDATE ON aws_config_evaluations", SHOW),
        ("INSERT ON aws_config_reevaluations", START),
        ("UPDATE OF revision ON aws_config_evaluations", START),
        ("DELETE ON aws_config_evaluations", SHOW),
    ] {
        if event.starts_with("DELETE") {
            let mut doc = rule();
            doc["Scope"] = json!({"TagKey":"team"});
            db.execute(
                "UPDATE aws_catalog_resources SET document=? WHERE seq=5",
                [doc.to_string()],
            )
            .unwrap();
        }
        db.execute_batch(&format!(
            "CREATE TEMP TRIGGER skip_write BEFORE {event} BEGIN SELECT RAISE(IGNORE); END;"
        ))
        .unwrap();
        assert_eq!(
            query(&mut db, 20, op, json!({"ConfigRuleNames":["tags"]})),
            Err(Fault::Storage)
        );
        db.execute_batch("DROP TRIGGER skip_write").unwrap();
        assert_eq!(count(&db), 3);
        let saved:(i64,i64,String)=db.query_row("SELECT invoked_ms,(SELECT count(*) FROM aws_config_reevaluations),compliance FROM aws_config_rule_status JOIN aws_config_evaluations USING(rule_arn)",[],|r|Ok((r.get(0)?,r.get(1)?,r.get(2)?))).unwrap();
        assert_eq!(saved, (10, 0, "COMPLIANT".to_owned()));
    }
    assert_eq!(verdict(&mut db, 30)["ComplianceType"], "INSUFFICIENT_DATA");
}
