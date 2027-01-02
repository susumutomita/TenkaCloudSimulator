use super::config_recording::rules::definitions::execute;
use super::{Connection, Context, Fault, REGION, Result, Value, json, setup};

const PUT: &str = "PutConfigRule";
const DELETE: &str = "DeleteConfigRule";
const SHOW: &str = "DescribeConfigRules";
const PREFIX: &str = "arn:aws:config:us-east-1:000000000000:config-rule/";
fn init(db: &Connection) {
    setup(db);
    db.execute_batch("PRAGMA foreign_keys=ON;
    INSERT INTO aws_catalog_sequence VALUES(1,6);
    INSERT INTO aws_catalog_resources VALUES('acm','us-east-1','certificate','','id','one','cert','{}','{\"team\":\"a\"}',5,1);").unwrap();
}
fn spec() -> Value {
    json!({"ConfigRule":{"ConfigRuleName":"required","InputParameters":r#"{"tag1Key":"team","tag1Value":"a"}"#,
    "Source":{"Owner":"AWS","SourceIdentifier":"REQUIRED_TAGS"}},"Tags":[{"Key":"project","Value":"one"}]})
}
fn run(
    db: &mut Connection,
    op: &str,
    input: Value,
    allow: impl Fn(&str, &str) -> bool,
) -> Result<Value> {
    let tx = db.transaction()?;
    let ctx = Context {
        region: REGION,
        account: "000000000000",
        now_ms: 1000,
    };
    let v = execute(&tx, &ctx, "aws", op, &input, allow)?;
    tx.commit()?;
    Ok(v)
}
fn normal(db: &mut Connection, op: &str, input: Value) -> Result<Value> {
    run(db, op, input, |a, r| {
        (a == format!("config:{op}") || a == "config:TagResource")
            && if op == SHOW {
                r == "*"
            } else {
                r.starts_with(PREFIX)
            }
    })
}
fn counts(db: &Connection) -> (i64, i64, i64, i64) {
    db.query_row("SELECT next,(SELECT count(*) FROM aws_catalog_resources WHERE kind='configRule'),(SELECT count(*) FROM aws_config_rule_status),(SELECT count(*) FROM aws_config_evaluations) FROM aws_catalog_sequence",[],|r|Ok((r.get(0)?,r.get(1)?,r.get(2)?,r.get(3)?))).unwrap()
}
#[test]
fn creation_update_reopen_cascade_and_recreation() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    init(&db);
    normal(&mut db, PUT, spec()).unwrap();
    assert_eq!(counts(&db), (7, 1, 1, 1));
    let first = normal(&mut db, SHOW, json!({})).unwrap()["ConfigRules"][0].clone();
    let arn = first["ConfigRuleArn"].as_str().unwrap();
    assert_eq!(
        arn,
        format!("{PREFIX}{}", first["ConfigRuleId"].as_str().unwrap())
    );
    let mut update = spec();
    let rule = update["ConfigRule"].as_object_mut().unwrap();
    rule.remove("ConfigRuleName");
    rule.insert("ConfigRuleId".into(), first["ConfigRuleId"].clone());
    rule.insert("InputParameters".into(), json!(r#"{"tag1Key":"other"}"#));
    update["Tags"][0]["Value"] = json!("ignored");
    run(&mut db, PUT, update, |a, r| {
        a == "config:PutConfigRule" && r == arn
    })
    .unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    db.execute_batch("PRAGMA foreign_keys=ON").unwrap();
    assert_eq!(counts(&db), (7, 1, 1, 1));
    let state:(String,i64,String)=db.query_row("SELECT tags,generation,compliance FROM aws_catalog_resources r JOIN aws_config_evaluations e ON r.arn=e.rule_arn",[],|r|Ok((r.get(0)?,r.get(1)?,r.get(2)?))).unwrap();
    assert_eq!(
        state,
        (r#"{"project":"one"}"#.into(), 2, "NON_COMPLIANT".into())
    );
    assert_eq!(
        normal(
            &mut db,
            SHOW,
            json!({"Filters":{"EvaluationMode":"PROACTIVE"}})
        )
        .unwrap(),
        json!({"ConfigRules":[]})
    );
    let name = json!({"ConfigRuleName":"required"});
    assert_eq!(
        run(&mut db, DELETE, name.clone(), |_, _| false),
        Err(Fault::Denied)
    );
    assert_eq!(counts(&db), (7, 1, 1, 1));
    run(&mut db, DELETE, name.clone(), |a, r| {
        a == "config:DeleteConfigRule" && r == arn
    })
    .unwrap();
    assert_eq!(counts(&db), (7, 0, 0, 0));
    assert_eq!(normal(&mut db, DELETE, name), Err(Fault::NoSuchRule));
    normal(&mut db, PUT, spec()).unwrap();
    assert_eq!(counts(&db), (8, 1, 1, 1));
    assert_ne!(
        normal(&mut db, SHOW, json!({})).unwrap()["ConfigRules"][0]["ConfigRuleArn"],
        arn
    );
}
#[test]
fn refusals_and_incomplete_writes_do_not_allocate_a_rule() {
    let mut db = Connection::open_in_memory().unwrap();
    init(&db);
    assert_eq!(
        run(&mut db, PUT, spec(), |a, _| a == "config:PutConfigRule"),
        Err(Fault::Denied)
    );
    for (field, value, error) in [
        ("ConfigRuleId", json!("missing"), Fault::Invalid),
        (
            "Source",
            json!({"Owner":"CUSTOM_POLICY"}),
            Fault::Unsupported,
        ),
        (
            "Scope",
            json!({"ComplianceResourceTypes":["AWS::Athena::WorkGroup"]}),
            Fault::Invalid,
        ),
        (
            "Scope",
            json!({"TagKey":"project","ComplianceResourceTypes":["AWS::ACM::Certificate"]}),
            Fault::Unsupported,
        ),
        ("InputParameters", json!("{}"), Fault::Invalid),
        (
            "EvaluationModes",
            json!([{"Mode":"PROACTIVE"}]),
            Fault::Unsupported,
        ),
    ] {
        let mut bad = spec();
        bad["ConfigRule"][field] = value;
        assert_eq!(normal(&mut db, PUT, bad), Err(error));
    }
    for table in [
        "aws_catalog_resources",
        "aws_config_rule_status",
        "aws_config_evaluations",
    ] {
        db.execute_batch(&format!(
            "CREATE TEMP TRIGGER ignored BEFORE INSERT ON {table} BEGIN SELECT RAISE(IGNORE); END;"
        ))
        .unwrap();
        assert_eq!(normal(&mut db, PUT, spec()), Err(Fault::Storage));
        assert_eq!(counts(&db), (6, 0, 0, 0));
        assert_eq!(super::count(&db), 0);
        db.execute_batch("DROP TRIGGER ignored").unwrap();
    }
    db.execute(
        "DELETE FROM aws_catalog_resources WHERE kind='configurationRecorder'",
        [],
    )
    .unwrap();
    assert_eq!(normal(&mut db, PUT, spec()), Err(Fault::NoRecorder));
    assert_eq!(counts(&db), (6, 0, 0, 0));
}
