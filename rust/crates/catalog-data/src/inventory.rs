//! Summary fields derived from existing local catalog rows.
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, Viewed},
    dispatch::Fields,
    raw::Raw,
    store::read,
    value::Canonical,
};

pub(super) const SCHEMAS: &[Attachment] = &[
    (
        "entityresolution.Resources.schemaMapping",
        Hook::View(schema),
    ),
    (
        "entityresolution.Resources.matchingWorkflow.projectResponse",
        Hook::Document(workflow),
    ),
];

fn schema(view: &Viewed<'_>, out: &mut Fields) -> Checked {
    let row = view.row;
    let workflows = read::list(
        view.db,
        "entityresolution",
        &row.region,
        "matchingWorkflow",
        "",
    )
    .map_err(|_| attach::internal())?;
    let used=workflows.iter().any(|workflow|{
        let Some(Raw::Array(sources))=workflow.document.get("inputSourceConfig") else{return false;};
        sources.iter().any(|source|matches!(source,Raw::Object(fields) if attach::text(fields,"schemaName")==row.name))
    });
    out.insert("hasWorkflows".into(), Raw::Bool(used));
    Ok(())
}

fn workflow(doc: &mut Fields) {
    if let Some(Raw::Object(fields)) = doc.get("resolutionTechniques")
        && let Some(value) = fields.get("resolutionType")
    {
        doc.insert("resolutionType".into(), value.clone());
    }
}

pub(super) const COLLECTIONS: &[Attachment] = &[
    (
        "opensearchserverless.ListCollections.keep",
        Hook::Keep(filtered),
    ),
    (
        "opensearchserverless.Resources.collection.projectResponse",
        Hook::Document(collection),
    ),
];

fn filtered(input: &Input, doc: &Fields) -> bool {
    match input.get("collectionFilters"){
        None=>true,
        Some(Canonical::Object(filters))=>filters.iter().all(|(key,value)|{
            matches!((value,doc.get(key)),(Canonical::String(want),Some(Raw::String(found))) if want==found)
        }),
        _=>false
    }
}

fn collection(doc: &mut Fields) {
    for member in ["createdDate", "lastModifiedDate"] {
        if let Some(Raw::String(s)) = doc.get(member)
            && let Some(ms) = attach::millis(&serde_json::Value::String(s.clone()))
        {
            doc.insert(member.into(), Raw::Number(ms.to_string()));
        }
    }
}
