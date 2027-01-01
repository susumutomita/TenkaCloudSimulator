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
pub(super) fn stack() -> Connection {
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
        routed: None,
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

#[cfg(any(target_os = "linux", target_os = "macos"))]
#[test]
fn lent_credentials_are_the_same_person_until_their_lender_ends() {
    use std::sync::{
        Arc,
        atomic::{AtomicBool, Ordering::SeqCst},
    };
    let db = stack();
    let authority = Authority::new("fixture");
    let person = Session::fixture(&db, "TeamViewer", "team-east", 9000);
    let open = Arc::new(AtomicBool::new(true));
    let alive = open.clone();
    let alive = Arc::new(move || alive.load(SeqCst));
    let given = authority.shell(&person, alive, &Fixture).unwrap();
    let given: serde_json::Value = serde_json::from_str(&given).unwrap();
    let find = || {
        let (key, token) = (given["AccessKeyId"].as_str(), given["Token"].as_str());
        authority.lookup(key.unwrap(), token.unwrap(), 1000)
    };
    let lent = find().unwrap().1.unwrap();
    assert_eq!(lent.arn(), person.arn());
    assert_eq!(given["Expiration"], "1970-01-01T00:00:09Z");
    assert!(lent.snapshot(&db).is_some());
    open.store(false, SeqCst);
    assert!(lent.snapshot(&db).is_none());
    assert!(find().is_none());
    assert!(person.snapshot(&db).is_some());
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

#[test]
fn kms_describe_requires_native_role_and_distinguishes_store_outage() {
    let mut db = stack();
    let authority = Authority::new("fixture");
    let caller = Verified {
        service: sdk::Service::Sts,
        session: None,
        s3_signed_millis: None,
        routed: None,
    };
    let fields = sdk::Fields::from([
        (
            "RoleArn".into(),
            "arn:aws:iam::000000000000:role/TeamViewer".into(),
        ),
        ("RoleSessionName".into(), "team-east".into()),
        ("ExternalId".into(), "job-id".into()),
    ]);
    authority
        .assume(&caller, &fields, &mut db, &Fixture)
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
    let policy = json!({"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"kms:DescribeKey","Resource":"*"}]});
    db.execute(
        "UPDATE identity_policies SET document=? WHERE name='TeamViewer'",
        [policy.to_string()],
    )
    .unwrap();
    let mut request = http::Request::post("/")
        .header("content-type", "application/x-amz-json-1.1")
        .header("x-amz-target", "TrentService.DescribeKey")
        .body(br#"{"KeyId":"11111111-1111-4111-8111-111111111111"}"#.to_vec())
        .unwrap();
    request.extensions_mut().insert(role.clone());
    request.extensions_mut().insert(Verified {
        service: sdk::Service::Kms,
        session: Some(role.clone()),
        s3_signed_millis: None,
        routed: None,
    });
    let describe = |db: &mut Connection| crate::kms::handle(db, &Fixture, role.name(), &request);
    let denied = describe(&mut db);
    assert_eq!(denied.status(), 403);
    assert_eq!(
        denied.headers()["x-amzn-errortype"],
        "AccessDeniedException"
    );
    db.execute(
        "INSERT INTO aws_iam_roles VALUES('TeamViewer',?,'{}','2025-01-01T00:00:00Z','',3600,0)",
        [&role.generation],
    )
    .unwrap();
    assert_eq!(
        describe(&mut db).headers()["x-amzn-errortype"],
        "NotFoundException"
    );
    db.execute("ALTER TABLE aws_iam_roles RENAME TO unavailable_roles", [])
        .unwrap();
    let outage = describe(&mut db);
    assert_eq!(outage.status(), 500);
    assert_eq!(outage.headers()["x-amzn-errortype"], "KMSInternalException");
}

#[test]
fn stack_role_session_ends_with_its_owner() {
    let mut db = stack();
    let authority = Authority::new("fixture");
    let caller = Verified {
        service: sdk::Service::Sts,
        session: None,
        s3_signed_millis: None,
        routed: None,
    };
    let mut input = sdk::Fields::from([
        (
            "RoleArn".into(),
            "arn:aws:iam::000000000000:role/TeamViewer".into(),
        ),
        ("RoleSessionName".into(), "team-east".into()),
    ]);
    input.insert("ExternalId".into(), "job-id".into());
    input.insert("DurationSeconds".into(), "3600".into());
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
    db.execute("DELETE FROM aws_cfn_ownership WHERE stack_id='stack1'", [])
        .unwrap();
    assert!(role.snapshot(&db).is_none());
    db.execute("DELETE FROM aws_cfn_stacks WHERE id='stack1'", [])
        .unwrap();
    assert!(role.snapshot(&db).is_none());
}
