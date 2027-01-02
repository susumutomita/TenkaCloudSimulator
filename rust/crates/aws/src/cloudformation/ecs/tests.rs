use super::*;
use std::{
    sync::atomic::{AtomicU8, Ordering::Relaxed},
    time::Duration,
};
use tenka_sim_core::{
    Task,
    policy::{ADMINISTRATOR, Identities},
};

#[derive(Default)]
struct Clock(AtomicU8);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
        b.fill(self.0.fetch_add(1, Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!()
    }
    fn spawn(&self, _: Task) {
        panic!()
    }
}
use super::super::{compile, records, store};
use serde_json::json;
use tenka_sim_core::policy::Policy;

const REGION: &str = "us-east-1";

fn task() -> Value {
    json!({"Family":"demo","Cpu":"0.25 vCPU","Memory":"1 GB","RequiresCompatibilities":["FARGATE"],"NetworkMode":"awsvpc",
        "TaskRoleArn":"app","Tags":[{"Key":"tenant","Value":"trial"}],
        "ContainerDefinitions":[{"Name":"app","Essential":true,"PortMappings":[{"ContainerPort":"8080"}],
            "LogConfiguration":{"LogDriver":"awslogs","Options":{"RegionKey":"east"}}}]})
}

#[test]
fn ecs_shape_and_fargate_are_checked_before_registration() {
    let input = input::validate(&task()).unwrap();
    let mut quantities = task();
    quantities["Cpu"] = "0x1p-1 vCPU".into();
    quantities["Memory"] = "1.0_0 GB".into();
    input::validate(&quantities).unwrap();
    let app = &input["containerDefinitions"][0];
    assert_eq!(app["portMappings"][0]["containerPort"], 8080);
    assert_eq!(app["logConfiguration"]["options"]["RegionKey"], "east");
    for (key, value, reason) in [
        ("Memory", json!("8 GB"), "supported task-level cpu"),
        ("NetworkMode", json!("bridge"), "awsvpc network mode"),
        ("Tags", json!([{"Key":"!"}]), "official pattern"),
        ("Family", json!("a b"), "families contain"),
        (
            "ContainerDefinitions",
            json!([{"Essential":"true"}]),
            "Expected a boolean",
        ),
        (
            "ContainerDefinitions",
            json!([{"LogConfiguration":{}}]),
            "Missing required member",
        ),
        ("Image", json!("unknown"), "Unknown member"),
        ("Volumes", json!([]), "unsupported task definition property"),
    ] {
        let mut bad = task();
        bad[key] = value;
        let error = input::validate(&bad).unwrap_err();
        assert_eq!(error.0, "ValidationError");
        assert!(error.1.contains(reason), "{error:?}");
    }
}

fn stack() -> BTreeMap<String, String> {
    let body = json!({
        "Conditions":{"Off":{"Fn::Equals":["yes","no"]}},
        "Resources":{
            "Absent":{"Type":KIND,"Properties":task(),"Condition":"Off"},
            "App":{"Type":KIND,"Properties":task(),"DeletionPolicy":"Retain"},
            "Other":{"Type":KIND,"Properties":task(),"DependsOn":"App"}
        },
        "Outputs":{"Keep":{"Value":{"Ref":"App"}},"Drop":{"Value":{"Fn::GetAtt":["Other","TaskDefinitionArn"]}}}
    });
    BTreeMap::from([
        ("StackName".into(), "Tasks".into()),
        ("TemplateBody".into(), body.to_string()),
    ])
}

#[test]
fn revisions_retention_ownership_and_drift() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    tx.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])?;
    let admin = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
    let host = Clock::default();
    let form = stack();
    compile::create(&tx, &host, None, &admin, REGION, &form)?;
    let record = records::load(&tx, REGION, "Tasks")?.remove(0);
    assert_eq!(record.resources.len(), 2);
    let prefix = prefix(REGION, "demo");
    assert_eq!(record.outputs["Keep"], format!("{prefix}1"));
    assert_eq!(record.outputs["Drop"], format!("{prefix}2"));
    assert_eq!(next(&tx, REGION, "demo")?, 3);
    assert!(
        create(&tx, &host, &record, &record.resources[0])
            .unwrap_err()
            .1
            .contains("family advanced")
    );
    let mut drift = record.resources[0].clone();
    drift.properties["Family"] = "changed".into();
    assert_eq!(
        planned(&record, &drift).unwrap_err().1,
        "Task definition differs from the planned ARN."
    );
    tx.execute_batch("SAVEPOINT drift; DELETE FROM aws_cfn_ownership;")?;
    assert_eq!(
        store::delete(&tx, &host, &admin, REGION, &form)
            .unwrap_err()
            .1,
        "Stack resource ownership changed; deletion refused."
    );
    tx.execute_batch("ROLLBACK TO drift; RELEASE drift")?;
    store::delete(&tx, &host, &admin, REGION, &form)?;
    let rows:i64=tx.query_row("SELECT count(*) FROM aws_catalog_resources WHERE service='ecs' AND id=arn AND tags='{\"tenant\":\"trial\"}' AND
        ((seq=1 AND generation=1 AND json_extract(document,'$.status')='ACTIVE') OR
        (seq=2 AND generation=2 AND json_extract(document,'$.status')='INACTIVE' AND json_extract(document,'$.deregisteredAt') IS NOT NULL))",[],|row|row.get(0))?;
    assert_eq!(rows, 2);
    assert_eq!(next(&tx, REGION, "demo")?, 3);
    let skipped: i64 = tx.query_row(
        "SELECT count(*) FROM aws_cfn_events WHERE status='DELETE_SKIPPED' AND logical_id='App'",
        [],
        |r| r.get(0),
    )?;
    assert_eq!(skipped, 1);
    Ok(())
}

#[test]
fn pass_role_denial_and_late_failure_do_not_consume_a_revision() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let host = Clock::default();
    let form = stack();
    let policy=Policy::parse(br#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["cloudformation:*","ecs:*"],"Resource":"*"}]}"#).unwrap();
    Identities::new(&mut db)
        .create("operator", &policy)
        .unwrap();
    db.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])?;
    {
        let tx = db.transaction()?;
        let restricted = Identities::snapshot_in(&tx, "operator").unwrap();
        let err = compile::create(&tx, &host, None, &restricted, REGION, &form).unwrap_err();
        assert_eq!(err.0, "AccessDenied");
        assert_eq!(
            err.1,
            "Identity policy does not allow iam:PassRole on arn:aws:iam::000000000000:role/app."
        );
        assert_eq!(next(&tx, REGION, "demo")?, 1);
        let admin = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
        tx.execute_batch("CREATE TRIGGER fail_second BEFORE INSERT ON aws_cfn_ownership WHEN NEW.physical_id LIKE '%:2' BEGIN SELECT RAISE(ABORT,'later write failed'); END;")?;
        assert!(compile::create(&tx, &host, None, &admin, REGION, &form).is_err());
        assert_eq!(next(&tx, REGION, "demo")?, 3);
        tx.rollback()?;
    }
    let tx = db.transaction()?;
    assert_eq!(next(&tx, REGION, "demo")?, 1);
    assert!(records::load(&tx, REGION, "")?.is_empty());
    assert_eq!(
        tx.query_row("SELECT next FROM aws_catalog_sequence", [], |r| r
            .get::<_, i64>(0))?,
        1
    );
    Ok(())
}

#[test]
fn offline_revisions_advance_only_for_enabled_definitions() -> Result<()> {
    let stack = Record {
        region: REGION.into(),
        ..Default::default()
    };
    let mut revisions = BTreeMap::new();
    for (enabled, revision) in [(false, 1), (true, 1), (false, 2), (true, 2)] {
        assert_eq!(
            super::compile(None, &stack, &task(), enabled, &mut revisions)?,
            format!("arn:aws:ecs:{REGION}:000000000000:task-definition/demo:{revision}")
        );
    }
    Ok(())
}
