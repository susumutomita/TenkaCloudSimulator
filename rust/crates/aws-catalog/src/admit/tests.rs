use super::*;
use crate::{
    generate::Entropy,
    references::Error,
    store::{self, testing::db},
};
use serde_json::json;

fn row(service: &str, kind: &str, id: &str) -> Row {
    Row {
        service: service.into(),
        region: "east".into(),
        kind: kind.into(),
        id: id.into(),
        name: id.into(),
        arn: format!("arn:{service}:{kind}:{id}"),
        ..Row::default()
    }
}

fn failure(result: Result<()>) -> Failure {
    let Err(Error::Modeled(f)) = result else {
        panic!("expected a modeled failure")
    };
    f
}

#[test]
fn limit_before_duplicate_before_parent_and_sequence() {
    let mut db = db();
    let tx = db.transaction().unwrap();
    let mut spec = json!({"Kind":"thing","Unique":true,"Limit":1,"LimitCode":"LimitReached"});
    let mut parent = row("lab", "group", "parent");
    let mut child = row("lab", "thing", "x");
    child.parent = parent.id.clone();
    assert_eq!(
        failure(insert(&tx, &spec, &mut child, Some(&parent)))
            .fault
            .kind,
        "notfound"
    );
    insert(&tx, &json!({"Kind":"group"}), &mut parent, None).unwrap();
    insert(&tx, &spec, &mut child, Some(&parent)).unwrap();
    assert_eq!((parent.seq, child.seq), (1, 2));
    let mut missing = parent.clone();
    missing.arn.push('2');
    let e = failure(insert(&tx, &spec, &mut child, Some(&missing)));
    assert_eq!(e.code.as_deref(), Some("LimitReached"));
    assert_eq!(
        e.fault.message,
        "The simulator allows at most 1 thing resources per scope."
    );
    spec["Limit"] = json!(0);
    assert_eq!(live_limit(&spec), 100);
    assert_eq!(
        failure(insert(&tx, &spec, &mut child, Some(&missing)))
            .fault
            .message,
        "The thing x already exists."
    );
    child.region = "west".into();
    child.arn.push('2');
    insert(&tx, &spec, &mut child, Some(&parent)).unwrap();
    assert_eq!(child.seq, 3);
    tx.rollback().unwrap();
    assert!(read::list_kind(&db, "lab", "thing").unwrap().is_empty());
}

#[test]
fn quota_members_are_service_specific() {
    let mut db = db();
    let tx = db.transaction().unwrap();
    for (service, kind, code) in [
        ("cur", "reportDefinition", "ReportLimitReachedException"),
        ("deadline", "farm", "ServiceQuotaExceededException"),
        ("deadline", "budget", "Custom"),
        ("entityresolution", "schemaMapping", "ExceedsLimitException"),
        (
            "entityresolution",
            "matchingWorkflow",
            "ExceedsLimitException",
        ),
    ] {
        let mut r = row(service, kind, "a");
        let spec = json!({"Kind":kind,"Limit":1,"LimitCode":"Custom"});
        insert(&tx, &spec, &mut r, None).unwrap();
        let e = failure(admit(&tx, &spec, &mut r, None));
        assert_eq!(e.code.as_deref(), Some(code));
        match code {
            "ServiceQuotaExceededException" => {
                assert_eq!(
                    e.fault.message,
                    "The AWS Deadline Cloud quota allows at most 1 farm resources per scope."
                );
                assert_eq!(e.fields["resourceType"], Raw::String("farm".into()));
                assert_eq!(
                    e.fields["reason"],
                    Raw::String("SERVICE_QUOTA_EXCEEDED_EXCEPTION".into())
                );
                assert_eq!(e.fields["serviceCode"], Raw::String("deadline".into()));
            }
            "ExceedsLimitException" => {
                let name = if kind == "schemaMapping" {
                    "Schema mappings"
                } else {
                    "Matching workflows"
                };
                assert_eq!(e.fields["quotaName"], Raw::String(name.into()));
                assert_eq!(e.fields["quotaValue"], Raw::Number("1".into()));
            }
            _ => assert!(e.fields.is_empty()),
        }
    }
}

struct NoEntropy;
impl Entropy for NoEntropy {
    fn fill(&mut self, _: &mut [u8]) -> anyhow::Result<()> {
        panic!("rename cannot consume entropy")
    }
}
fn modify(tx: &Transaction<'_>, spec: &Value, r: &mut Row) -> Result<()> {
    let env = Environment {
        region: "east",
        account: "account",
        principal: "caller",
        now: time::OffsetDateTime::UNIX_EPOCH,
        entropy: &mut NoEntropy,
    };
    rename(
        tx,
        spec,
        &json!({"Fields":["NewName"]}),
        r,
        &env,
        &Fields::new(),
    )
}

#[test]
fn rename_updates_rds_identity_then_document_once() {
    let mut db = db();
    let tx = db.transaction().unwrap();
    let spec = json!({"Kind":"dbInstance","NameMember":"Identifier","Aliases":[{"Input":"NewName","Stored":"Identifier"}],"ARN":"arn:{partition}:rds:{region}:{account}:db:{id}","ARNMember":"ResourceArn","Unique":true});
    let mut r = row("rds", "dbInstance", "old");
    insert(&tx, &spec, &mut r, None).unwrap();
    let mut r = read::find_arn(&tx, "rds", &r.arn).unwrap();
    r.document
        .insert("Identifier".into(), Raw::String("new".into()));
    let mut stale = r.clone();
    stale.generation += 1;
    assert!(matches!(
        modify(&tx, &spec, &mut stale),
        Err(Error::Store(store::Error::Stale))
    ));
    modify(&tx, &spec, &mut r).unwrap();
    assert_eq!(r.arn, "arn:aws:rds:east:account:db:new");
    assert_eq!(r.document["ResourceArn"], Raw::String(r.arn.clone()));
    write::update_row(&tx, &r).unwrap();
    let current = read::find_arn(&tx, "rds", &r.arn).unwrap();
    assert_eq!((&current.id, &current.name), (&r.id, &r.name));
    assert_eq!(current.id, "new");
    assert_eq!((current.seq, current.generation), (1, 2));
}

#[test]
fn legacy_name_and_dms_collision() {
    let mut db = db();
    let tx = db.transaction().unwrap();
    let mut spec = json!({"Kind":"task","Unique":true,"NameMember":"NewName"});
    let mut first = row("dms", "task", "one");
    let mut second = row("dms", "task", "two");
    first
        .document
        .insert("NewName".into(), Raw::String("two".into()));
    insert(&tx, &spec, &mut first, None).unwrap();
    insert(&tx, &spec, &mut second, None).unwrap();
    modify(&tx, &spec, &mut first).unwrap();
    assert_eq!(first.name, "one");
    second
        .document
        .insert("NewName".into(), Raw::String("one".into()));
    assert_eq!(
        failure(modify(&tx, &spec, &mut second)).code.as_deref(),
        Some("InvalidResourceStateFault")
    );
    spec["Singleton"] = json!(true);
    modify(&tx, &spec, &mut second).unwrap();
    assert_eq!(second.name, "two");
}
