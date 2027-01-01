use super::*;
use crate::cfn::{compile, records, store};
use std::{
    sync::atomic::{AtomicU8, Ordering::Relaxed},
    time::Duration,
};
use tenka_sim_core::{
    Task,
    policy::{ADMINISTRATOR, Identities, Policy},
};

const REGION: &str = "us-east-1";
const ARN: &str = "arn:aws:ecr:us-east-1:000000000000:repository/team/app";

#[derive(Default)]
struct Clock(AtomicU8);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        1_000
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

fn form(name: &str, resources: Value) -> BTreeMap<String, String> {
    let body = json!({"Resources":resources,"Outputs":{
        "Name":{"Value":{"Ref":"App"}},
        "ARN":{"Value":{"Fn::GetAtt":["App","Arn"]}},
        "URI":{"Value":{"Fn::GetAtt":["App","RepositoryUri"]}},
    }});
    [
        ("StackName", name.to_string()),
        ("TemplateBody", body.to_string()),
    ]
    .map(|(k, v)| (k.into(), v))
    .into()
}

fn repositories(db: &Connection) -> Result<i64> {
    let stored: i64 = db.query_row(
        "SELECT count(*) FROM aws_catalog_resources WHERE service='ecr'",
        [],
        |r| r.get(0),
    )?;
    let claimed: i64 = db.query_row("SELECT count(*) FROM aws_cfn_ownership", [], |r| r.get(0))?;
    assert_eq!(stored, claimed);
    Ok(stored)
}

#[test]
fn a_stack_owns_its_repositories_until_they_are_empty() -> Result<()> {
    let host = Clock::default();
    let mut db = crate::schema::test_db().unwrap();
    db.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])?;
    let team = json!({"Type":"AWS::ECR::Repository","Properties":{"RepositoryName":"team/app","Tags":[{"Key":"team","Value":"dev"}]}});
    let scratch =
        |p: Value| json!({"App":team,"Scratch":{"Type":"AWS::ECR::Repository","Properties":p}});
    let images = form("images", scratch(json!({"EmptyOnDelete":true})));
    for (properties, reason) in [
        (
            json!({"LifecyclePolicy":{}}),
            "unsupported repository property LifecyclePolicy",
        ),
        (
            json!({"EmptyOnDelete":"sometimes"}),
            "EmptyOnDelete must be Boolean",
        ),
        (
            json!({"ImageScanningConfiguration":{"Other":true}}),
            "supports only ScanOnPush",
        ),
    ] {
        let tx = db.transaction()?;
        let admin = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
        let refused = form("refused", scratch(properties));
        let error = compile::create(&tx, &host, None, &admin, REGION, &refused).unwrap_err();
        assert!(
            error.1.starts_with("Scratch: ") && error.1.contains(reason),
            "{}",
            error.1
        );
    }
    for (granted, missing) in [
        ("ecr:TagResource", "ecr:CreateRepository"),
        ("ecr:CreateRepository", "ecr:TagResource"),
    ] {
        let policy = json!({"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":["cloudformation:CreateStack",granted],"Resource":"*"}});
        let policy = Policy::parse(policy.to_string().as_bytes()).unwrap();
        Identities::new(&mut db).set("builder", &policy).unwrap();
        let tx = db.transaction()?;
        let builder = Identities::snapshot_in(&tx, "builder").unwrap();
        let error = compile::create(&tx, &host, None, &builder, REGION, &images).unwrap_err();
        assert!(
            error.1.contains(missing) && error.1.contains(ARN),
            "{}",
            error.1
        );
    }
    {
        let tx = db.transaction()?;
        let admin = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
        compile::create(&tx, &host, None, &admin, REGION, &images)?;
        tx.commit()?;
    }
    let stack = records::load(&db, REGION, "images")?.remove(0);
    assert_eq!(stack.outputs["Name"], "team/app");
    assert_eq!(stack.outputs["ARN"], ARN);
    assert_eq!(
        stack.outputs["URI"],
        "000000000000.dkr.ecr.us-east-1.amazonaws.com/team/app"
    );
    let scratch = &stack.resources[1].physical_id;
    assert!(scratch.starts_with("images-scratch-"), "{scratch}");
    assert_eq!(repositories(&db)?, 2);
    {
        // The second repository conflicts after the first was written.
        let tx = db.transaction()?;
        let admin = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
        let mut last = team.clone();
        last["DependsOn"] = json!("App");
        let first =
            json!({"Type":"AWS::ECR::Repository","Properties":{"RepositoryName":"temporary"}});
        let conflict = form("conflict", json!({"App":first,"Last":last}));
        let error = compile::create(&tx, &host, None, &admin, REGION, &conflict).unwrap_err();
        assert_eq!(error.1, "team/app already belongs to a stack.");
    }
    assert_eq!(repositories(&db)?, 2);
    db.execute("INSERT INTO aws_ecr_manifests VALUES('d','{}')", [])?;
    db.execute(
        "INSERT INTO aws_ecr_images(repository,digest,media,artifact,pushed) SELECT arn,'d','','',0 FROM aws_catalog_resources WHERE service='ecr'",
        [],
    )?;
    let delete = |db: &mut Connection| -> Result<()> {
        let tx = db.transaction()?;
        let admin = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
        store::delete(&tx, &host, &admin, REGION, &images)?;
        tx.commit()?;
        Ok(())
    };
    let kept = "App: The repository with name 'team/app' in registry with id '000000000000' cannot be deleted because it still contains images. Delete them, or declare EmptyOnDelete.";
    assert_eq!(delete(&mut db).unwrap_err().1, kept);
    // A stack with a virtual machine refuses it before the machine stops.
    let plain: String = db.query_row("SELECT document FROM aws_cfn_stacks", [], |r| r.get(0))?;
    let mut machine = stack.clone();
    machine.resources.push(Resource {
        logical_id: "Server".into(),
        kind: super::super::instance::KIND.into(),
        ..Default::default()
    });
    let machine = serde_json::to_string(&machine).unwrap();
    db.execute("UPDATE aws_cfn_stacks SET document=?", [machine])?;
    assert_eq!(delete(&mut db).unwrap_err().1, kept);
    db.execute("UPDATE aws_cfn_stacks SET document=?", [plain])?;
    assert_eq!(repositories(&db)?, 2);
    db.execute("DELETE FROM aws_ecr_images WHERE repository=?", [ARN])?;
    delete(&mut db)?;
    assert_eq!(repositories(&db)?, 0);
    Ok(())
}
