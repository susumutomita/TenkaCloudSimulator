//! Local Supply Chain data lake metadata. Integration and import writes stay unavailable.
mod schema;
use rusqlite::Transaction;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, refuse, text},
    authorize::Checks,
    dispatch::Fields,
    lookup::Lookup,
    raw::Raw,
    references::Result,
    store::{Row, write},
    value::Canonical,
};

pub(crate) const HOOKS: &[Attachment] = &[
    ("supplychain.preflight", Hook::Preflight(metadata)),
    ("supplychain.Resources.instance.at", Hook::At(ready)),
    (
        "supplychain.Resources.dataset.initDocument",
        Hook::Document(schema::initialize),
    ),
    ("supplychain.CreateInstance.record", Hook::Stored(seed)),
    ("supplychain.ListInstances.keep", Hook::Keep(listed)),
    ("supplychain.DeleteInstance.record", Hook::Stored(cleanup)),
    (
        "supplychain.CreateDataLakeNamespace.authorizeResource",
        Hook::Target(instance),
    ),
    (
        "supplychain.CreateDataLakeNamespace.check",
        Hook::Check(custom),
    ),
    (
        "supplychain.GetDataLakeNamespace.authorizeResource",
        Hook::Target(namespace),
    ),
    (
        "supplychain.ListDataLakeNamespaces.authorizeResource",
        Hook::Target(instance),
    ),
    (
        "supplychain.ListDataLakeNamespaces.keep",
        Hook::Keep(custom_only),
    ),
    (
        "supplychain.UpdateDataLakeNamespace.authorizeResource",
        Hook::Target(namespace),
    ),
    (
        "supplychain.UpdateDataLakeNamespace.check",
        Hook::Check(custom),
    ),
    (
        "supplychain.DeleteDataLakeNamespace.authorizeResource",
        Hook::Target(namespace),
    ),
    (
        "supplychain.DeleteDataLakeNamespace.check",
        Hook::Check(custom),
    ),
    (
        "supplychain.CreateDataLakeDataset.authorizeResource",
        Hook::Target(instance),
    ),
    (
        "supplychain.CreateDataLakeDataset.check",
        Hook::Check(schema::check),
    ),
    (
        "supplychain.CreateDataLakeDataset.record",
        Hook::Stored(associate),
    ),
    (
        "supplychain.GetDataLakeDataset.authorizeResource",
        Hook::Target(dataset),
    ),
    (
        "supplychain.ListDataLakeDatasets.authorizeResource",
        Hook::Target(instance),
    ),
    (
        "supplychain.UpdateDataLakeDataset.authorizeResource",
        Hook::Target(dataset),
    ),
    (
        "supplychain.DeleteDataLakeDataset.authorizeResource",
        Hook::Target(dataset),
    ),
    (
        "supplychain.GetDataIntegrationEvent.authorizeResource",
        Hook::Target(instance),
    ),
    (
        "supplychain.ListDataIntegrationEvents.authorizeResource",
        Hook::Target(instance),
    ),
    (
        "supplychain.GetDataIntegrationFlow.authorizeResource",
        Hook::Target(flow),
    ),
    (
        "supplychain.ListDataIntegrationFlows.authorizeResource",
        Hook::Target(instance),
    ),
    (
        "supplychain.GetDataIntegrationFlowExecution.authorizeResource",
        Hook::Target(execution),
    ),
    (
        "supplychain.ListDataIntegrationFlowExecutions.authorizeResource",
        Hook::Target(execution),
    ),
    (
        "supplychain.GetBillOfMaterialsImportJob.authorizeResource",
        Hook::Target(job),
    ),
    ("supplychain.TagResource.check", Hook::Check(taggable)),
    ("supplychain.UntagResource.check", Hook::Check(taggable)),
    (
        "supplychain.ListTagsForResource.check",
        Hook::Check(taggable),
    ),
];

fn metadata(q: &mut Lookup<'_, '_, '_, '_>) -> Result<()> {
    // These operations would require additional S3 checks and a flow engine.
    match q.call.name {
        "CreateBillOfMaterialsImportJob"
        | "CreateDataIntegrationFlow"
        | "UpdateDataIntegrationFlow"
        | "SendDataIntegrationEvent" => {
            Err(attach::fault("unsupported", "", "Data transfer is not supported.").into())
        }
        _ => Ok(()),
    }
}
fn instance(c: &Checks<'_>, _: &str) -> String {
    format!(
        "arn:aws:scn:{}:{}:instance/{}",
        c.region(),
        c.account(),
        text(c.input(), "instanceId")
    )
}
fn namespace(c: &Checks<'_>, r: &str) -> String {
    format!("{}/namespaces/{}", instance(c, r), text(c.input(), "name"))
}
fn dataset(c: &Checks<'_>, r: &str) -> String {
    format!(
        "{}/namespaces/{}/datasets/{}",
        instance(c, r),
        text(c.input(), "namespace"),
        text(c.input(), "name")
    )
}
fn flow(c: &Checks<'_>, r: &str) -> String {
    format!(
        "{}/data-integration-flows/{}",
        instance(c, r),
        text(c.input(), "name")
    )
}
fn execution(c: &Checks<'_>, r: &str) -> String {
    format!(
        "{}/data-integration-flows/{}",
        instance(c, r),
        text(c.input(), "flowName")
    )
}
fn job(c: &Checks<'_>, r: &str) -> String {
    format!(
        "{}/bill-of-materials-import-job/{}",
        instance(c, r),
        text(c.input(), "jobId")
    )
}

fn ready(doc: &mut Fields, _: time::OffsetDateTime) {
    if text(doc, "state") == "Initializing" {
        doc.insert("state".into(), Raw::String("Active".into()));
    }
}
fn listed(input: &Input, doc: &Fields) -> bool {
    [
        ("instanceNameFilter", "instanceName"),
        ("instanceStateFilter", "state"),
    ]
    .iter()
    .all(|(key, field)| match input.get(*key) {
        Some(Canonical::Array(values)) => {
            values.is_empty()
                || values
                    .iter()
                    .any(|v| matches!(v,Canonical::String(s) if s==text(doc,field)))
        }
        _ => true,
    })
}
const BUILTINS: [&str; 2] = ["asc", "default"];
fn custom_only(_: &Input, doc: &Fields) -> bool {
    !BUILTINS.contains(&text(doc, "name"))
}
fn custom(input: &mut Fields) -> Checked {
    let reserved = ["asc", "default", "scn", "aws", "amazon", "amzn"];
    if reserved
        .iter()
        .any(|prefix| text(input, "name").starts_with(prefix))
    {
        return Err(refuse(
            "ValidationException",
            format!(
                "The name of a custom namespace cannot start with {}.",
                reserved.join(", ")
            ),
        ));
    }
    Ok(())
}
fn taggable(input: &mut Fields) -> Checked {
    let valid=regex::Regex::new(r"^arn:aws:scn:[a-z0-9-]+:[0-9]{12}:instance/[^/]+(/namespaces/[^/]+(/datasets/[^/]+)?|/data-integration-flows/[^/]+)?$").map_err(|_|attach::internal())?;
    if !valid.is_match(text(input, "resourceArn")) {
        return Err(refuse(
            "ValidationException",
            "Only the ARN of an instance, a namespace, a dataset or a data integration flow can be tagged.",
        ));
    }
    Ok(())
}
fn seed(q: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, parent: &mut Row) -> Result<()> {
    for name in BUILTINS {
        let arn = format!("{}/namespaces/{name}", parent.arn);
        let mut document = Fields::from([
            ("name".into(), Raw::String(name.into())),
            ("arn".into(), Raw::String(arn.clone())),
            ("instanceId".into(), Raw::String(parent.id.clone())),
        ]);
        for key in ["createdTime", "lastModifiedTime"] {
            document.insert(
                key.into(),
                parent
                    .document
                    .get(key)
                    .ok_or_else(attach::internal)?
                    .clone(),
            );
        }
        write::insert_row(
            tx,
            &Row {
                service: parent.service.clone(),
                region: parent.region.clone(),
                kind: "namespace".into(),
                parent: parent.id.clone(),
                id: attach::issue(q, "uuid")?,
                name: name.into(),
                arn,
                document,
                tags: Default::default(),
                seq: write::next_seq(tx)?,
                generation: 0,
            },
        )?;
    }
    Ok(())
}
fn cleanup(_: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, parent: &mut Row) -> Result<()> {
    tx.execute("DELETE FROM aws_catalog_resources WHERE service=?1 AND region=?2 AND kind IN ('dataset','execution') AND substr(arn,1,length(?3))=?3",rusqlite::params![parent.service,parent.region,format!("{}/",parent.arn)])?;
    Ok(())
}
fn associate(q: &mut Lookup<'_, '_, '_, '_>, _: &Transaction<'_>, row: &mut Row) -> Result<()> {
    row.document.insert(
        "instanceId".into(),
        Raw::String(text(q.input, "instanceId").into()),
    );
    Ok(())
}
