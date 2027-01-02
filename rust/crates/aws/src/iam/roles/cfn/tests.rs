use super::*;
use serde_json::json;
use std::time::Duration;
use tenka_sim_core::Task;

struct Fixture(u8);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1234
    }
    fn random(&self, buf: &mut [u8]) -> std::result::Result<(), String> {
        buf.fill(self.0);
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

const MANAGED: &str = "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole";
fn stack() -> Record {
    let trust = json!({"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::999999999999:root"},"Action":"sts:AssumeRole"}]});
    let policy = json!({"Version":"2012-10-17","Statement":{"Resource":"*","Action":"ssm:GetParameter","Effect":"Allow"}});
    let resource = |kind: &str, name: &str, props: Value| Resource {
        kind: kind.into(),
        physical_id: name.into(),
        properties: props,
        native_iam: Some(json!({"Generation":""})),
        ..Default::default()
    };
    let role = resource(
        ROLE,
        "Viewer",
        json!({"AssumeRolePolicyDocument":trust,"Policies":[{"PolicyName":"P","PolicyDocument":policy}],"ManagedPolicyArns":[MANAGED]}),
    );
    let mut profile = resource(PROFILE, "Compute", json!({"Roles":["Viewer"]}));
    profile.native_iam = Some(json!({"Generation":"","RoleName":"Viewer"}));
    let managed = resource(
        POLICY,
        &format!("{PREFIX}Read"),
        json!({"PolicyDocument":policy}),
    );
    Record {
        id: "stack".into(),
        resources: vec![role, profile, managed],
        ..Default::default()
    }
}
fn setup(tx: &Transaction<'_>) -> Result<Record> {
    crate::iam::bind(tx, &Fixture(1)).unwrap();
    let mut record = stack();
    admit(tx, &mut record)?;
    tx.execute(
        "INSERT INTO aws_cfn_stacks VALUES('west','demo','stack','{}')",
        [],
    )?;
    for r in &mut record.resources {
        tx.execute(
            "INSERT INTO aws_cfn_ownership VALUES('',?,?,?)",
            (&r.kind, &r.physical_id, &record.id),
        )?;
        create(tx, &Fixture(2), &record.id, r)?;
    }
    check(tx, &record, "created")?;
    Ok(record)
}

#[test]
fn retired_generations_keep_their_metadata_and_builtin_pins() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let record = setup(&tx).unwrap();
    assert_eq!(
        marker(&record.resources[1]).unwrap()["RoleID"],
        marker(&record.resources[0]).unwrap()["Generation"]
    );
    let mut role = get(&tx, "Viewer").unwrap();
    store::set_boundary(&tx, &mut role, &record.resources[2].physical_id).unwrap();
    check(&tx, &record, "existing").unwrap();
    assert_eq!(
        delete(&tx, &record.resources[2]).unwrap_err().0,
        "DeleteConflict"
    );
    for i in [1, 0, 2] {
        delete(&tx, &record.resources[i]).unwrap()
    }
    check(&tx, &record, "deleted").unwrap();
    for r in &record.resources {
        delete(&tx, r).unwrap()
    }
    tx.execute(
        "UPDATE aws_iam_managed_policies SET description='modified' WHERE name LIKE '/aws/%'",
        [],
    )
    .unwrap();
    assert!(check(&tx, &record, "deleted").is_err());
}

#[test]
fn altered_documents_refuse_cleanup_and_wrong_profile_name_refuses_admission() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let mut record = stack();
    record.resources[1].native_iam = Some(json!({"RoleName":"viewer"}));
    assert_eq!(admit(&tx, &mut record).unwrap_err().0, "ValidationError");
    let record = setup(&tx).unwrap();
    for sql in [
        "UPDATE aws_iam_roles SET description='drift'",
        "UPDATE aws_iam_role_policies SET document=document||' '",
        "UPDATE aws_iam_managed_policy_versions SET document=document||' ' WHERE policy_name='Read'",
        "DELETE FROM aws_iam_instance_profile_roles",
        "UPDATE identity_policies SET document=document||' ' WHERE name='Viewer'",
    ] {
        tx.execute_batch("SAVEPOINT before_change").unwrap();
        assert_eq!(tx.execute(sql, []).unwrap(), 1);
        assert_eq!(
            check(&tx, &record, "existing").unwrap_err().0,
            "ValidationError",
            "{sql}"
        );
        tx.execute_batch("ROLLBACK TO before_change; RELEASE before_change")
            .unwrap();
    }
    check(&tx, &record, "created").unwrap();
}

#[test]
fn profile_admission_captures_an_external_role_incarnation() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let mut record = stack();
    let role = record.resources.remove(0);
    let trust = encode(&role.properties["AssumeRolePolicyDocument"]);
    let first = store::create(&tx, &Fixture(4), "Viewer", &trust, "", 3600).unwrap();
    admit(&tx, &mut record).unwrap();
    store::delete(&tx, &first).unwrap();
    store::create(&tx, &Fixture(5), "Viewer", &trust, "", 3600).unwrap();
    assert!(create(&tx, &Fixture(6), "stack", &mut record.resources[0]).is_err());
    drop(tx);
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_iam_instance_profiles", [], |r| {
            r.get::<_, i64>(0)
        })
        .unwrap(),
        0
    );
}
