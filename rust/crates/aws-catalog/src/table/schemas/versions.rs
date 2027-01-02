//! A schema and its immutable content versions share the caller's transaction.
use super::{Failure, Fault, Fields, Raw, Row, string, text};
use crate::{
    admit,
    lookup::Lookup,
    references::Result,
    store::{self, read, write},
    value::Canonical,
};
use rusqlite::Transaction;
use serde_json::value::RawValue;
use std::collections::BTreeMap;

fn check_content(doc: &Fields) -> Result<()> {
    let object = serde_json::from_str::<BTreeMap<String, &RawValue>>(string(doc, "Content"))
        .map_err(|_| Failure::from(Fault::invalid("Content must be one JSON object.")))?;
    if string(doc, "Type") == "OpenApi3"
        && !object
            .get("openapi")
            .and_then(|v| serde_json::from_str::<String>(v.get()).ok())
            .is_some_and(|s| s.starts_with("3."))
    {
        return Err(Failure::from(Fault::invalid(
            "Content of the type OpenApi3 must have an openapi member that names a 3.x version.",
        ))
        .into());
    }
    Ok(())
}

fn now(q: &Lookup<'_, '_, '_, '_>) -> Result<Raw> {
    Ok(Canonical::Timestamp(q.env.now)
        .stored()
        .map_err(Failure::from)?)
}

pub(crate) fn record(
    tx: &Transaction<'_>,
    q: &Lookup<'_, '_, '_, '_>,
    row: &mut Row,
) -> Result<()> {
    if q.call.name == "UpdateSchema" {
        let old = read::find_arn(tx, &row.service, &row.arn)?;
        if ["Content", "Type"]
            .iter()
            .all(|key| old.document.get(*key) == row.document.get(*key))
        {
            return Ok(());
        }
    }
    check_content(&row.document)?;
    let invalid = store::Error::Invalid("invalid schema version counter");
    let version = match row.document.get("LastVersion") {
        None => 1,
        Some(Raw::Number(n)) => n
            .parse::<u64>()
            .ok()
            .and_then(|v| v.checked_add(1))
            .ok_or(invalid)?,
        _ => return Err(invalid.into()),
    }
    .to_string();
    let created = now(q)?;
    let doc = &mut row.document;
    doc.insert("LastVersion".into(), Raw::Number(version.clone()));
    doc.insert("SchemaVersion".into(), Raw::String(version.clone()));
    doc.insert("VersionCreatedDate".into(), created.clone());
    let kind = doc
        .get("Type")
        .cloned()
        .ok_or(store::Error::Invalid("schema type missing"))?;
    let Raw::Array(versions) = doc
        .entry("SchemaVersions".into())
        .or_insert_with(|| Raw::Array(vec![]))
    else {
        return Err(store::Error::Invalid("invalid schema versions").into());
    };
    versions.push(Raw::Object(Fields::from([
        ("SchemaVersion".into(), Raw::String(version.clone())),
        ("Type".into(), kind),
        ("CreatedDate".into(), created),
    ])));
    let mut stored = Row {
        service: row.service.clone(),
        region: row.region.clone(),
        kind: "schemaVersion".into(),
        parent: row.id.clone(),
        name: version.clone(),
        id: version,
        ..Row::default()
    };
    for key in [
        "SchemaArn",
        "SchemaName",
        "SchemaVersion",
        "Type",
        "Content",
        "VersionCreatedDate",
    ] {
        stored.document.insert(
            key.into(),
            doc.get(key)
                .cloned()
                .ok_or(store::Error::Invalid("missing schema member"))?,
        );
    }
    let res = q
        .call
        .service
        .definition()
        .resources
        .iter()
        .find(|r| r["Kind"] == "schemaVersion")
        .ok_or(store::Error::Invalid("missing schema version declaration"))?;
    stored.arn = q.env.arn(text(res, "ARN"), &stored, Some(row), q.input);
    admit::insert(tx, res, &mut stored, None)?;
    Ok(())
}

pub(crate) fn forget(tx: &Transaction<'_>, q: &Lookup<'_, '_, '_, '_>, row: &Row) -> Result<()> {
    let registry = q
        .ancestor
        .as_ref()
        .ok_or(store::Error::Invalid("missing registry"))?;
    let mut schema = read::find(
        tx,
        &row.service,
        &row.region,
        "schema",
        &registry.id,
        &row.parent,
    )?;
    let doc = &mut schema.document;
    let current = string(doc, "SchemaVersion") == row.name;
    let Some(Raw::Array(versions)) = doc.get_mut("SchemaVersions") else {
        return Err(store::Error::Invalid("missing schema versions").into());
    };
    versions.retain(|item| !matches!(item,Raw::Object(v) if string(v,"SchemaVersion")==row.name));
    let Some(Raw::Object(newest)) = versions.last() else {
        return Err(Failure::from(Fault::invalid(format!(
            "Version {} is the only version of the schema; use DeleteSchema.",
            row.name
        )))
        .into());
    };
    if current {
        let stored = read::find(
            tx,
            &row.service,
            &row.region,
            &row.kind,
            &row.parent,
            string(newest, "SchemaVersion"),
        )?;
        doc.extend(stored.document);
    }
    doc.insert("LastModified".into(), now(q)?);
    write::update_row(tx, &schema)?;
    Ok(())
}

pub(crate) fn describe(q: &Lookup<'_, '_, '_, '_>, row: &mut Row) -> Result<()> {
    let Some(Raw::String(version)) = q.input.get("SchemaVersion") else {
        return Ok(());
    };
    match read::find(
        q.db,
        &row.service,
        &row.region,
        "schemaVersion",
        &row.id,
        version,
    ) {
        Ok(stored) => row.document.extend(stored.document),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(Failure::from(Fault {
                kind: "notfound".into(),
                message: format!(
                    "Version {version} of the schema {} does not exist.",
                    row.name
                ),
            })
            .into());
        }
        Err(e) => return Err(e.into()),
    }
    Ok(())
}
