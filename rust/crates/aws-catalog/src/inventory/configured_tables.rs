//! Standalone configured-table metadata. Athena names are opaque local labels.
use super::*;
use rusqlite::Transaction;
use std::collections::BTreeSet;
use store::{Row, read};

pub(crate) const HOOKS: &[Attachment] = &[
    ("cleanrooms.CreateConfiguredTable", Hook::Handle(table)),
    ("cleanrooms.GetConfiguredTable", Hook::Handle(table)),
    ("cleanrooms.ListConfiguredTables", Hook::Handle(table)),
    ("cleanrooms.UpdateConfiguredTable", Hook::Handle(table)),
    ("cleanrooms.DeleteConfiguredTable", Hook::Handle(table)),
    (
        "cleanrooms.Resources.configuredTable.checkCreate",
        Hook::Stored(|q, _, row| local(q, row)),
    ),
    (
        "cleanrooms.UpdateConfiguredTable.checkUpdate",
        Hook::Update(|q, tx, old, new| {
            standalone(q, tx, old)?;
            local(q, new)
        }),
    ),
    (
        "cleanrooms.DeleteConfiguredTable.checkInUse",
        Hook::Stored(|q, tx, row| standalone(q, tx, row)),
    ),
];

fn held() -> crate::references::Error {
    attach::fault(
        "unimplemented",
        "",
        "Only standalone configured tables with local Athena names are supported.",
    )
    .into()
}

fn reference(fields: &Fields) -> Result<()> {
    let Some(Raw::Object(reference)) = fields.get("tableReference") else {
        return Err(held());
    };
    let Some(Raw::Object(names)) = reference.get("athena") else {
        return Err(held());
    };
    if reference.len() != 1
        || names
            .keys()
            .any(|k| !matches!(k.as_str(), "workGroup" | "databaseName" | "tableName"))
        || ["workGroup", "databaseName", "tableName"]
            .iter()
            .any(|k| text(names, k).is_empty())
    {
        return Err(held());
    }
    Ok(())
}

pub(crate) fn local(q: &Lookup, row: &Row) -> Result<()> {
    if row.arn != attach::arn(q, "configuredTable", &row.id)?
        || !row.parent.is_empty()
        || row.region != q.call.region
        || row.kind != "configuredTable"
        || row.service != "cleanrooms"
        || text(&row.document, "id") != row.id
        || text(&row.document, "arn") != row.arn
        || !matches!(row.document.get("analysisRuleTypes"),Some(Raw::Array(a)) if a.is_empty())
    {
        return Err(held());
    }
    reference(&row.document)
}

fn standalone(q: &Lookup, tx: &Transaction, row: &Row) -> Result<()> {
    local(q, row)?;
    for a in read::list_region(tx, "cleanrooms", &row.region, "configuredTableAssociation")? {
        if text(&a.document, "configuredTableId") == row.id {
            if q.call.name == "DeleteConfiguredTable" {
                let membership = text(&a.document, "membershipId");
                let message = format!(
                    "The configured table {} is associated with membership {membership}; delete the association first.",
                    row.id
                );
                return Err(attach::fault("conflict", "ConflictException", message).into());
            }
            return Err(held());
        }
    }
    if tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_cleanrooms_rules WHERE configured_table=?)",
        [&row.arn],
        |r| r.get::<_, bool>(0),
    )? {
        return Err(held());
    }
    Ok(())
}

fn validate(fields: &Fields) -> Result<()> {
    for key in ["name", "description"] {
        if let Some(Raw::String(s)) = fields.get(key) {
            if key == "name" && s.trim().is_empty() {
                return Err(attach::refuse(
                    "ValidationException",
                    "name must not be empty or only white space.",
                )
                .into());
            }
            if s.chars().any(|c| {
                !(c == '\t'
                    || (key == "description" && matches!(c, '\r' | '\n'))
                    || (c >= ' ' && !matches!(c, '\u{fffe}' | '\u{ffff}')))
            }) {
                return Err(attach::refuse(
                    "ValidationException",
                    format!("{key} contains a character the official pattern does not allow."),
                )
                .into());
            }
        }
    }
    if let Some(Raw::Array(cols)) = fields.get("allowedColumns")
        && cols.len() > 100
    {
        return Err(attach::fault(
            "limit",
            "ServiceQuotaExceededException",
            "A configured table allows at most 100 columns.",
        )
        .into());
    }
    if let Some(Raw::Array(methods)) = fields.get("selectedAnalysisMethods") {
        let mut seen = BTreeSet::new();
        for method in methods {
            let Raw::String(method) = method else {
                return Err(held());
            };
            if !seen.insert(method) {
                return Err(attach::refuse(
                    "ValidationException",
                    "selectedAnalysisMethods must not repeat an analysis method.",
                )
                .into());
            }
        }
        if seen.len() < 2 {
            return Err(attach::refuse("ValidationException","When selectedAnalysisMethods is configured, specify at least two distinct analysis methods.").into());
        }
    }
    Ok(())
}

fn table(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    match q.call.name {
        "CreateConfiguredTable" => {
            if q.input.contains_key("tags") {
                return Err(held());
            }
            reference(q.input)?;
            validate(q.input)?;
        }
        "UpdateConfiguredTable" => {
            if q.input.keys().any(|k| {
                !matches!(
                    k.as_str(),
                    "name" | "description" | "configuredTableIdentifier"
                )
            }) || !(q.input.contains_key("name") || q.input.contains_key("description"))
            {
                return Err(held());
            }
            validate(q.input)?;
        }
        "GetConfiguredTable" => {
            crate::members::reject_unconsumed(
                q.call.service,
                q.call.spec,
                q.input,
                &Default::default(),
            )
            .map_err(Failure::from)?;
            let (row, _) = q.lookup(attach::resource(q, "configuredTable")?)?;
            local(q, &row)?;
            return Ok(out.output(&row)?);
        }
        _ => (),
    }
    attach::generic(q, input, out)
}
