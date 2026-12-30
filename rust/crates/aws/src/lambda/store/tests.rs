use super::*;
use std::time::Duration;
use tenka_sim_core::Task;

struct Fixture;
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        123
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, buf: &mut [u8]) -> std::result::Result<(), String> {
        buf.fill(7);
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
}

fn function() -> Function {
    Function {
        name: "Job".into(),
        region: "us-east-1".into(),
        role: format!("{PREFIX}Runner"),
        handler: "run.job".into(),
        description: "a&b".into(),
        modified: "time".into(),
        revision: "1".into(),
        timeout: 3,
        code: b"abc".to_vec(),
        tags: Some(BTreeMap::new()),
        ..Default::default()
    }
}

#[test]
fn persisted_document_and_public_configuration() {
    let mut f = function();
    let raw = encode(&f);
    assert_eq!(
        raw,
        r#"{"Name":"Job","Region":"us-east-1","Role":"arn:aws:iam::000000000000:role/Runner","Handler":"run.job","Description":"a\u0026b","Modified":"time","Revision":"1","LogGroup":"","Timeout":3,"Code":"YWJj","Environment":null,"Tags":{}}"#
    );
    let restored = read(Some(raw.replace(r#""LogGroup":"","#, ""))).unwrap();
    assert_eq!(encode(&restored), raw);
    assert_eq!(
        configuration(&restored),
        json!({
            "FunctionName":"Job","FunctionArn":"arn:aws:lambda:us-east-1:000000000000:function:Job","Runtime":"python3.12",
            "Role":f.role,"Handler":"run.job","CodeSize":3,"Description":"a&b","Timeout":3,
            "MemorySize":128,"LastModified":"time","CodeSha256":"ungWv48Bz+pBQUDeXa4iI7ADYaOWF3qctBD/YfIAFa0=",
            "Version":"$LATEST","RevisionId":"1","State":"Active","LastUpdateStatus":"Successful",
            "PackageType":"Zip","LoggingConfig":{"LogFormat":"Text","LogGroup":"/aws/lambda/Job"},
            "Environment":{"Variables":null}
        })
    );
    f.log_group = "custom".into();
    f.environment = Some(BTreeMap::new());
    assert_eq!(configuration(&f)["LoggingConfig"]["LogGroup"], "custom");
    assert_eq!(configuration(&f)["Environment"]["Variables"], json!({}));
}

#[test]
fn create_and_revision_checked_update_preserve_configuration() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let mut f = function();
    assert_eq!(
        save(&tx, &Fixture, &mut f, false, "").unwrap_err().0,
        "ResourceNotFoundException"
    );
    assert_eq!(
        save(&tx, &Fixture, &mut f, true, "").unwrap_err().1,
        "Execution role must be an existing local identity."
    );
    tx.execute("INSERT INTO identity_policies VALUES('Runner','{}')", [])
        .unwrap();
    save(&tx, &Fixture, &mut f, true, "").unwrap();
    assert_eq!(
        save(&tx, &Fixture, &mut f, true, "").unwrap_err().0,
        "ResourceConflictException"
    );
    let mut patch = Function {
        name: f.name.clone(),
        region: f.region.clone(),
        code: vec![255],
        revision: "2".into(),
        modified: "next".into(),
        ..Default::default()
    };
    assert_eq!(
        save(&tx, &Fixture, &mut patch, false, "stale")
            .unwrap_err()
            .0,
        "PreconditionFailedException"
    );
    assert_eq!(encode(&get(&tx, &f.region, &f.name).unwrap()), encode(&f));
    save(&tx, &Fixture, &mut patch, false, "1").unwrap();
    tx.commit().unwrap();
    f.code = vec![255];
    f.modified = "next".into();
    f.revision = "2".into();
    assert_eq!(encode(&patch), encode(&f));
    assert_eq!(encode(&get(&db, &f.region, &f.name).unwrap()), encode(&f));
    assert_eq!(
        get(&db, "us-west-2", &f.name).unwrap_err().0,
        "ResourceNotFoundException"
    );
    assert_eq!(
        db.query_row("SELECT code_bytes FROM aws_lambda_functions", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        1
    );
}

#[test]
fn native_role_requires_exact_arn_and_live_lambda_trust() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let mut f = function();
    let allow = json!({"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"lambda.amazonaws.com"}});
    let mut deny = allow.clone();
    deny["Effect"] = json!("Deny");
    let trust = json!({"Version":"2012-10-17","Statement":allow});
    tx.execute(
        "INSERT INTO aws_iam_roles VALUES('Runner','id',?,'2026-01-01T00:00:00Z','',3600,0)",
        [trust.to_string()],
    )
    .unwrap();
    save(&tx, &Fixture, &mut f, true, "").unwrap();
    assert_eq!(
        execution_role(&tx, &format!("{PREFIX}runner"))
            .unwrap_err()
            .1,
        "Native role trust does not allow the Lambda service."
    );
    let denied = json!({"Version":"2012-10-17","Statement":[allow,deny]});
    tx.execute("UPDATE aws_iam_roles SET trust=?", [denied.to_string()])
        .unwrap();
    assert_eq!(
        save(&tx, &Fixture, &mut f, false, "").unwrap_err().1,
        "Native role trust does not allow the Lambda service."
    );
    tx.execute("UPDATE aws_iam_roles SET trust='{}'", [])
        .unwrap();
    assert_eq!(
        execution_role(&tx, &f.role).unwrap_err().0,
        "MalformedPolicyDocument"
    );
    tx.execute("UPDATE aws_iam_roles SET deleted=1", [])
        .unwrap();
    tx.execute("INSERT INTO identity_policies VALUES('Runner','{}')", [])
        .unwrap();
    assert_eq!(
        save(&tx, &Fixture, &mut f, false, "").unwrap_err().1,
        "Native execution role was deleted."
    );
}

#[test]
fn quota_is_global_and_subtracts_previous_code_size() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let mut f = function();
    tx.execute("INSERT INTO identity_policies VALUES('Runner','{}')", [])
        .unwrap();
    tx.execute(
        "INSERT INTO aws_lambda_functions VALUES('us-west-2','Job','{}',?)",
        [(8 << 20) - 3],
    )
    .unwrap();
    save(&tx, &Fixture, &mut f, true, "").unwrap();
    save(&tx, &Fixture, &mut f, false, "").unwrap();
    f.code.push(0);
    assert_eq!(
        save(&tx, &Fixture, &mut f, false, "").unwrap_err().0,
        "TooManyRequestsException"
    );
    tx.execute(
        "UPDATE aws_lambda_functions SET code_bytes=0 WHERE region='us-west-2'",
        [],
    )
    .unwrap();
    for i in 2..100 {
        tx.execute(
            "INSERT INTO aws_lambda_functions VALUES('us-west-2',?,'{}',0)",
            [i.to_string()],
        )
        .unwrap();
    }
    save(&tx, &Fixture, &mut f, false, "").unwrap();
    f.name = "Next".into();
    assert_eq!(
        save(&tx, &Fixture, &mut f, true, "").unwrap_err().0,
        "TooManyRequestsException"
    );
}
