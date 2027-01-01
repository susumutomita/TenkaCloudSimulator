use super::super::{compile, records, store};
use super::*;
use rusqlite::Connection;
use std::{
    sync::atomic::{AtomicU8, Ordering::Relaxed},
    time::Duration,
};
use tenka_sim_core::{
    Task,
    policy::{ADMINISTRATOR, Identities},
};

const REGION: &str = "us-east-1";
const ARN: &str = "arn:aws:ecr:us-east-1:000000000000:repository/team/app";

#[derive(Default)]
struct Counter(AtomicU8);
impl Host for Counter {
    fn unix_millis(&self) -> i64 {
        0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(self.0.fetch_add(1, Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
}

fn form(name: &str, resources: Value) -> BTreeMap<String, String> {
    let body = json!({"Resources": resources, "Outputs": {
        "Name": {"Value": {"Ref": "App"}},
        "Arn": {"Value": {"Fn::GetAtt": ["App", "Arn"]}},
        "Uri": {"Value": {"Fn::GetAtt": ["App", "RepositoryUri"]}},
    }});
    BTreeMap::from([
        ("StackName".into(), name.into()),
        ("TemplateBody".into(), body.to_string()),
    ])
}

fn images() -> BTreeMap<String, String> {
    form(
        "images",
        json!({
            "App": {"Type": KIND, "Properties": {"RepositoryName": "team/app", "Tags": [{"Key": "team", "Value": "dev"}]}},
            "Scratch": {"Type": KIND, "Properties": {"EmptyOnDelete": true}},
        }),
    )
}

fn without(tx: &Transaction<'_>, action: &str) -> Snapshot {
    let document = json!({"Version": "2012-10-17", "Statement": [
        {"Effect": "Allow", "Action": "*", "Resource": "*"},
        {"Effect": "Deny", "Action": action, "Resource": ARN},
    ]});
    tx.execute(
        "INSERT OR REPLACE INTO identity_policies VALUES('developer',?)",
        [document.to_string()],
    )
    .unwrap();
    Identities::snapshot_in(tx, "developer").unwrap()
}

fn push(db: &Connection, repository: &str) {
    db.execute_batch(&format!(
        "INSERT OR IGNORE INTO aws_ecr_manifests VALUES('manifest',X'7B7D');
         INSERT INTO aws_ecr_images(repository,digest,media,artifact,pushed) VALUES('arn:aws:ecr:us-east-1:000000000000:repository/{repository}','manifest','application/json','',0);"
    ))
    .unwrap();
}

#[test]
fn a_stack_owns_its_repositories_and_keeps_their_images() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    db.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])?;
    let host = Counter::default();
    let tx = db.transaction()?;
    let admin = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
    for (name, value) in [
        ("LifecyclePolicy", json!({})),
        ("EmptyOnDelete", json!("sometimes")),
        ("ImageScanningConfiguration", json!({"Other": true})),
        ("RepositoryName", json!("Team")),
    ] {
        let wrong = form(
            "wrong",
            json!({"App": {"Type": KIND, "Properties": {name: value}}}),
        );
        let error = compile::create(&tx, &host, None, &admin, REGION, &wrong).unwrap_err();
        assert!(error.1.starts_with("App: "), "{}", error.1);
    }
    for action in ["ecr:CreateRepository", "ecr:TagResource"] {
        let error = compile::create(&tx, &host, None, &without(&tx, action), REGION, &images());
        assert!(error.unwrap_err().1.contains(action));
    }
    compile::create(&tx, &host, None, &admin, REGION, &images())?;
    let record = records::load(&tx, REGION, "images")?.remove(0);
    assert_eq!(record.outputs["Name"], "team/app");
    assert_eq!(record.outputs["Arn"], ARN);
    let uri = "000000000000.dkr.ecr.us-east-1.amazonaws.com/team/app";
    assert_eq!(record.outputs["Uri"], uri);
    let scratch = &record.resources[1].physical_id;
    assert!(scratch.starts_with("images-scratch-"));

    let taken = form(
        "other",
        json!({"App": {"Type": KIND, "Properties": {"RepositoryName": "team/app"}}}),
    );
    let error = compile::create(&tx, &host, None, &admin, REGION, &taken).unwrap_err();
    assert_eq!(error.1, "team/app already belongs to a stack.");

    push(&tx, "team/app");
    push(&tx, scratch);
    let denied = store::delete(
        &tx,
        &host,
        &without(&tx, "ecr:DeleteRepository"),
        REGION,
        &images(),
    );
    assert!(denied.unwrap_err().1.contains("ecr:DeleteRepository"));
    let full = check(&tx, &record).unwrap_err().1;
    assert!(full.ends_with("still contains images. Delete them, or declare EmptyOnDelete."));
    tx.execute("DELETE FROM aws_ecr_images WHERE repository=?", [ARN])?;
    check(&tx, &record)?;

    // Somebody deleted the repository and created one with the same name.
    tx.execute(
        "UPDATE aws_catalog_resources SET seq=seq+100 WHERE arn=?",
        [ARN],
    )?;
    assert!(check(&tx, &record).is_err());
    tx.execute(
        "UPDATE aws_catalog_resources SET seq=seq-100 WHERE arn=?",
        [ARN],
    )?;
    store::delete(&tx, &host, &admin, REGION, &images())?;
    let left: i64 = tx.query_row(
        "SELECT (SELECT count(*) FROM aws_catalog_resources)+(SELECT count(*) FROM aws_cfn_ownership)+(SELECT count(*) FROM aws_ecr_images)",
        [],
        |r| r.get(0),
    )?;
    assert_eq!(left, 0);
    Ok(())
}
