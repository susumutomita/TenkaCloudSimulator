use super::*;
use crate::{
    authorize::{Checks, Policy},
    dispatch::Context,
    generate::{Entropy, Environment},
    store::testing::db,
};
use rusqlite::Connection;

#[derive(Default)]
struct Trace {
    calls: Vec<String>,
    deny: usize,
}
impl Policy for Trace {
    fn decide(
        &mut self,
        _: &str,
        action: &str,
        resource: &str,
    ) -> std::result::Result<String, Failure> {
        self.calls.push(format!("{action} {resource}"));
        Ok(if self.calls.len() == self.deny {
            "implicitDeny"
        } else {
            "allowed"
        }
        .into())
    }
}
struct Unused;
impl Entropy for Unused {
    fn fill(&mut self, _: &mut [u8]) -> anyhow::Result<()> {
        panic!("unexpected entropy")
    }
}

fn delete(
    db: &Connection,
    trace: &mut Trace,
    service: &str,
    name: &str,
    input: &str,
) -> Result<Fields> {
    let svc = crate::load(service).unwrap();
    let crate::Route::Declared { spec, .. } = svc.route(name) else {
        panic!("missing operation")
    };
    let res = svc
        .definition()
        .resources
        .iter()
        .find(|r| r["Kind"] == spec["Resource"])
        .unwrap();
    let call = Context {
        service: &svc,
        spec,
        name,
        request: &http::Request::new(vec![]),
        principal: "caller",
        endpoint: "east",
        region: "east".into(),
        caller_region: "east".into(),
        request_id: "id",
    };
    let input = crate::raw::json_object(input.as_bytes()).unwrap();
    let mut auth = Checks::new(&call, &input, "account", trace);
    let mut env = Environment {
        region: "east",
        account: "account",
        principal: "caller",
        now: time::OffsetDateTime::UNIX_EPOCH,
        entropy: &mut Unused,
    };
    let mut q = Lookup {
        rds: Default::default(),
        db,
        call: &call,
        input: &input,
        env: &mut env,
        auth: &mut auth,
        owner: None,
        ancestor: None,
    };
    run(
        &mut q,
        res,
        &mut Projection {
            call: &call,
            hooks: &mut (),
        },
    )
}

fn seed(db: &Connection, service: &str, kind: &str, id: &str, parent: &str) {
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(
        &tx,
        &Row {
            service: service.into(),
            kind: kind.into(),
            id: id.into(),
            parent: parent.into(),
            name: id.into(),
            arn: format!("arn:{id}"),
            region: "east".into(),
            seq: write::next_seq(&tx).unwrap(),
            document: Fields::from([
                ("name".into(), Raw::String(id.into())),
                ("id".into(), Raw::String(id.into())),
            ]),
            tags: [("team".into(), "A".into())].into(),
            ..Row::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
}

fn fault(result: Result<Fields>) -> Failure {
    let Err(Error::Modeled(f)) = result else {
        panic!("expected modeled failure")
    };
    f
}

#[test]
fn delete_projects_original_document_and_removes_tagged_row() {
    for (service, kind, operation, key) in [
        ("textract", "adapter", "DeleteAdapter", "AdapterId"),
        (
            "proton",
            "environmentTemplate",
            "DeleteEnvironmentTemplate",
            "name",
        ),
        (
            "chime-sdk-voice",
            "voiceConnector",
            "DeleteVoiceConnector",
            "VoiceConnectorId",
        ),
        (
            "cleanroomsml",
            "trainingDataset",
            "DeleteTrainingDataset",
            "trainingDatasetArn",
        ),
        (
            "emr-containers",
            "virtualCluster",
            "DeleteVirtualCluster",
            "id",
        ),
    ] {
        let db = db();
        seed(&db, service, kind, "item", "");
        let mut trace = Trace::default();
        let input = format!(r#"{{"{key}":"item"}}"#);
        let fields = delete(&db, &mut trace, service, operation, &input).unwrap();
        match service {
            "proton" => {
                let Raw::Object(doc) = &fields["environmentTemplate"] else {
                    panic!()
                };
                assert_eq!(doc["name"], Raw::String("item".into()));
            }
            "emr-containers" => assert_eq!(fields["id"], Raw::String("item".into())),
            _ => assert!(fields.is_empty()),
        }
        assert_eq!(trace.calls.len(), 1);
        assert!(read::list_kind(&db, service, kind).unwrap().is_empty());
        assert_eq!(
            fault(delete(&db, &mut trace, service, operation, &input))
                .fault
                .kind,
            "notfound"
        );
    }
}

#[test]
fn idempotence_does_not_hide_denial_or_extra_members() {
    let db = db();
    let mut trace = Trace {
        deny: 1,
        ..Trace::default()
    };
    let op = |t: &mut Trace, body: &str| {
        delete(&db, t, "entityresolution", "DeleteMatchingWorkflow", body)
    };
    assert_eq!(
        fault(op(&mut trace, r#"{"workflowName":"item","extra":true}"#))
            .fault
            .kind,
        "unsupported"
    );
    assert!(trace.calls.is_empty());
    let body = r#"{"workflowName":"item"}"#;
    assert_eq!(fault(op(&mut trace, body)).fault.kind, "denied");
    seed(&db, "entityresolution", "matchingWorkflow", "item", "");
    for _ in 0..2 {
        assert_eq!(
            op(&mut trace, body).unwrap()["message"],
            Raw::String("Deleted.".into())
        );
    }
    assert_eq!(trace.calls.len(), 3);
}

#[test]
fn child_approval_and_cascade_are_scoped_and_rollback_on_stale_parent() {
    let db = db();
    seed(&db, "scheduler", "scheduleGroup", "group", "");
    seed(&db, "scheduler", "schedule", "a", "group");
    seed(&db, "scheduler", "schedule", "b", "group");
    seed(&db, "scheduler", "schedule", "other", "elsewhere");
    let op = |trace: &mut Trace| {
        delete(
            &db,
            trace,
            "scheduler",
            "DeleteScheduleGroup",
            r#"{"Name":"group"}"#,
        )
    };
    let mut trace = Trace {
        deny: 3,
        ..Trace::default()
    };
    assert_eq!(fault(op(&mut trace)).fault.kind, "denied");
    assert_eq!(
        trace.calls,
        [
            "scheduler:DeleteScheduleGroup arn:group",
            "scheduler:DeleteSchedule arn:a",
            "scheduler:DeleteSchedule arn:b"
        ]
    );
    db.execute_batch("CREATE TRIGGER interrupt BEFORE DELETE ON aws_catalog_resources WHEN OLD.kind='scheduleGroup' BEGIN SELECT RAISE(IGNORE); END;").unwrap();
    assert!(matches!(
        op(&mut trace),
        Err(Error::Store(store::Error::Stale))
    ));
    assert_eq!(
        read::list_kind(&db, "scheduler", "schedule").unwrap().len(),
        3
    );
    db.execute_batch("DROP TRIGGER interrupt").unwrap();
    op(&mut trace).unwrap();
    let rows = read::list_kind(&db, "scheduler", "schedule").unwrap();
    assert_eq!(rows.len(), 1);
    assert_eq!(rows[0].id, "other");
}

#[test]
fn dependent_child_blocks_non_cascade_and_deleting_view_clears_default() {
    let db = db();
    seed(&db, "schemas", "registry", "registry", "");
    seed(&db, "schemas", "schema", "schema", "registry");
    let mut trace = Trace::default();
    let e = fault(delete(
        &db,
        &mut trace,
        "schemas",
        "DeleteRegistry",
        r#"{"RegistryName":"registry"}"#,
    ));
    assert_eq!(e.fault.kind, "dependents");
    assert_eq!(
        read::list_kind(&db, "schemas", "registry").unwrap().len(),
        1
    );
    seed(&db, "resource-explorer-2", "view", "view", "");
    db.execute("INSERT INTO aws_resource_explorer_defaults VALUES ('east','arn:view'),('west','arn:other')",[]).unwrap();
    delete(
        &db,
        &mut trace,
        "resource-explorer-2",
        "DeleteView",
        r#"{"ViewArn":"arn:view"}"#,
    )
    .unwrap();
    assert_eq!(
        db.query_row(
            "SELECT group_concat(view_arn) FROM aws_resource_explorer_defaults",
            [],
            |r| r.get::<_, String>(0)
        )
        .unwrap(),
        "arn:other"
    );
}
