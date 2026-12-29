use super::*;
use serde_json::json;
use std::time::Duration;
use tenka_sim_core::Task;

struct Fixture;
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1000
    }
    fn random(&self, buf: &mut [u8]) -> Result<(), String> {
        buf.fill(3);
        Ok(())
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn sleep(&self, _: Duration) -> Task {
        panic!()
    }
    fn spawn(&self, _: Task) {
        panic!()
    }
    fn log(&self, _: &str) {}
}

const PARAM: &str = "arn:aws:ssm:ap-northeast-1:000000000000:parameter/team/hello";
fn stack() -> Connection {
    let db = crate::schema::test_db().unwrap();
    let record = json!({"ID":"stack1","Resources":[{"LogicalID":"Viewer","PhysicalID":"TeamViewer","Type":"AWS::IAM::Role","Properties":{
    "MaxSessionDuration":3600,
    "AssumeRolePolicyDocument":{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::999999999999:root"},"Action":"sts:AssumeRole","Condition":{"StringEquals":{"sts:ExternalId":"job-id"}}}]}
    }}]});
    let policy = json!({"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ssm:GetParameter","Resource":PARAM}]});
    db.execute(
        "INSERT INTO aws_cfn_stacks VALUES ('ap-northeast-1','Demo','stack1',?)",
        [record.to_string()],
    )
    .unwrap();
    db.execute(
        "INSERT INTO aws_cfn_ownership VALUES ('','AWS::IAM::Role','TeamViewer','stack1')",
        [],
    )
    .unwrap();
    db.execute(
        "INSERT INTO identity_policies VALUES ('TeamViewer',?)",
        [policy.to_string()],
    )
    .unwrap();
    db
}

#[test]
fn stack_role_uses_declared_trust_generation_and_current_policy() {
    let mut db = stack();
    let authority = Authority::new("fixture");
    let caller = Verified {
        service: sdk::Service::Sts,
        session: None,
        s3_signed_millis: None,
    };
    let mut input = sdk::Fields::from([
        (
            "RoleArn".into(),
            "arn:aws:iam::000000000000:role/TeamViewer".into(),
        ),
        ("RoleSessionName".into(), "team-east".into()),
    ]);
    assert_eq!(
        authority.assume(&caller, &input, &mut db, &Fixture),
        Err(DENIED)
    );
    input.insert("ExternalId".into(), "job-id".into());
    input.insert("DurationSeconds".into(), "3601".into());
    assert_eq!(
        authority
            .assume(&caller, &input, &mut db, &Fixture)
            .unwrap_err()
            .1,
        "ValidationError"
    );
    input.remove("DurationSeconds");
    authority
        .assume(&caller, &input, &mut db, &Fixture)
        .unwrap();
    let role = authority
        .1
        .lock()
        .unwrap()
        .values()
        .next()
        .unwrap()
        .identity
        .clone();
    assert_eq!(role.user_id(), "AROADD1C39C045F0849C:team-east");
    let policy = role.snapshot(&db).unwrap();
    assert_eq!(
        policy.decision("ssm:GetParameter", PARAM),
        Decision::Allowed
    );
    assert_ne!(
        policy.decision("ssm:PutParameter", PARAM),
        Decision::Allowed
    );
    assert_ne!(
        policy.decision(
            "ssm:GetParameter",
            "arn:aws:ssm:ap-northeast-1:000000000000:parameter/other/hello"
        ),
        Decision::Allowed
    );
    db.execute(
        "UPDATE identity_policies SET document=replace(document,'Allow','Deny')",
        [],
    )
    .unwrap();
    assert_eq!(
        role.snapshot(&db)
            .unwrap()
            .decision("ssm:GetParameter", PARAM),
        Decision::ExplicitDeny
    );
    db.execute(
        "UPDATE aws_cfn_stacks SET document=replace(document,'\"Viewer\"','\"NewViewer\"')",
        [],
    )
    .unwrap();
    assert!(role.snapshot(&db).is_none());
}

#[test]
fn requires_current_stack_ownership_and_no_native_tombstone() {
    for sql in [
        "DELETE FROM identity_policies",
        "DELETE FROM aws_cfn_ownership",
        "UPDATE aws_cfn_stacks SET document=replace(document,'stack1','stack2')",
        "UPDATE aws_cfn_stacks SET document=replace(document,'TeamViewer','Other')",
        "UPDATE aws_cfn_stacks SET document=replace(document,'3600','\"03600\"')",
        "INSERT INTO aws_iam_roles VALUES('teamviewer','deleted','{}','','',3600,1)",
    ] {
        let db = stack();
        assert!(role::resolve(&db, "TeamViewer").is_ok());
        db.execute(sql, []).unwrap();
        assert!(role::resolve(&db, "TeamViewer").is_err(), "{sql}");
    }
}

#[test]
fn duration_is_checked_at_issue_but_generation_is_checked_on_every_request() {
    let db = stack();
    let id = role::generation(&db, "TeamViewer").unwrap();
    db.execute(
        "UPDATE aws_cfn_stacks SET document=replace(document,'3600','0')",
        [],
    )
    .unwrap();
    assert!(role::resolve(&db, "TeamViewer").is_err());
    assert_eq!(role::generation(&db, "TeamViewer").unwrap(), id);
    db.execute(
        "UPDATE aws_cfn_stacks SET document=replace(document,'stack1','stack2')",
        [],
    )
    .unwrap();
    assert!(matches!(
        role::generation(&db, "TeamViewer"),
        Err(sdk::s3::Error::Key)
    ));
}
