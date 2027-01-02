//! Local schema mappings and collection summaries.
use rusqlite::{Connection, Transaction};
use std::collections::BTreeSet;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, Viewed},
    dispatch::Fields,
    lookup::Lookup,
    mutation, prepare,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{Row, read, write},
    value::Canonical,
};

pub(super) const SCHEMAS: &[Attachment] = &[
    (
        "entityresolution.CreateSchemaMapping.check",
        Hook::Check(|fields| unique_names(fields)),
    ),
    ("entityresolution.UpdateSchemaMapping", Hook::Handle(update)),
    (
        "entityresolution.DeleteSchemaMapping.checkDelete",
        Hook::Stored(unused),
    ),
    (
        "entityresolution.Resources.schemaMapping",
        Hook::View(schema),
    ),
    (
        "entityresolution.Resources.matchingWorkflow.projectResponse",
        Hook::Document(workflow),
    ),
];

fn unique_names(fields: &Fields) -> Checked {
    let mut names = BTreeSet::new();
    if let Some(Raw::Array(items)) = fields.get("mappedInputFields") {
        for item in items {
            let Raw::Object(field) = item else {
                return Err(attach::internal());
            };
            let name = attach::text(field, "fieldName");
            if !names.insert(name) {
                return Err(attach::refuse(
                    "ValidationException",
                    format!("The field name {name:?} appears more than once in mappedInputFields."),
                ));
            }
        }
    }
    Ok(())
}

fn used(db: &Connection, row: &Row) -> Result<bool> {
    let workflows = read::list(db, "entityresolution", &row.region, "matchingWorkflow", "")?;
    Ok(workflows.iter().any(|workflow| {
        let Some(Raw::Array(sources)) = workflow.document.get("inputSourceConfig") else {
            return false;
        };
        sources.iter().any(|source| {
            matches!(source, Raw::Object(fields) if attach::text(fields,"schemaName")==row.name)
        })
    }))
}

fn schema(view: &Viewed<'_>, out: &mut Fields) -> Checked {
    let in_use = used(view.db, view.row).map_err(attach::refusal)?;
    out.insert("hasWorkflows".into(), Raw::Bool(in_use));
    Ok(())
}

fn unused(q: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, row: &mut Row) -> Result<()> {
    if used(tx, row)? {
        let message = if q.call.name == "DeleteSchemaMapping" {
            "The schema mapping is used by a matching workflow and cannot be deleted."
        } else {
            "A schema mapping that a matching workflow uses cannot be updated."
        };
        return Err(attach::fault("conflict", "ConflictException", message).into());
    }
    Ok(())
}

// Go checks workflow references inside the update transaction. The generated
// declaration has no CheckUpdate site, so use the catalog's lookup and row
// generation check with the same transactional guard as deletion.
fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    unique_names(q.input)?;
    let resource = attach::resource(q, "schemaMapping")?;
    let (previous, parent) = q.lookup(resource)?;
    let mut row = prepare::update(q, resource, previous, parent.as_ref())?;
    let tx = mutation::begin(q.call.request, q.db)?;
    unused(q, &tx, &mut row)?;
    write::update_row(&tx, &row)?;
    let answer = out.output(&row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(answer)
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
