//! Admission and identity changes use the same transaction as the document
//! write. Roll back on any error, including an aggregate budget failure.
use crate::{
    dispatch::Fields,
    generate::Environment,
    members::{member, text},
    raw::{Fault, Raw},
    references::Result,
    store::{self, Row, read, write},
    value::Failure,
};
use rusqlite::{Transaction, params};
use serde_json::Value;
#[cfg(test)]
mod tests;

pub fn live_limit(res: &Value) -> i64 {
    res["Limit"]
        .as_i64()
        .filter(|n| *n != 0)
        .unwrap_or(write::DEFAULT_KIND_LIMIT)
}

pub fn exists(res: &Value, name: &str) -> Failure {
    Fault {
        kind: "conflict".into(),
        message: format!("The {} {name} already exists.", text(res, "Kind")),
    }
    .into()
}

fn quota(res: &Value, row: &Row, limit: i64) -> Failure {
    let kind = text(res, "Kind");
    let mut fields = Fields::new();
    let mut message = format!("The simulator allows at most {limit} {kind} resources per scope.");
    let code = match row.service.as_str() {
        "cur" if row.kind == "reportDefinition" => "ReportLimitReachedException",
        "deadline" if kind != "budget" => {
            message = format!(
                "The AWS Deadline Cloud quota allows at most {limit} {kind} resources per scope."
            );
            for (key, value) in [
                ("reason", "SERVICE_QUOTA_EXCEEDED_EXCEPTION"),
                ("resourceType", kind),
                ("serviceCode", "deadline"),
            ] {
                fields.insert(key.into(), Raw::String(value.into()));
            }
            "ServiceQuotaExceededException"
        }
        "entityresolution" => {
            let name = if kind == "schemaMapping" {
                "Schema mappings"
            } else {
                "Matching workflows"
            };
            fields.insert("quotaName".into(), Raw::String(name.into()));
            fields.insert("quotaValue".into(), Raw::Number(limit.to_string()));
            "ExceedsLimitException"
        }
        _ => text(res, "LimitCode"),
    };
    Failure {
        fields,
        code: (!code.is_empty()).then(|| code.to_owned()),
        fault: Fault {
            kind: "limit".into(),
            message,
        },
    }
}

pub fn parent_alive(tx: &Transaction<'_>, parent: Option<&Row>) -> Result<()> {
    let Some(parent) = parent else { return Ok(()) };
    match read::find_arn(tx, &parent.service, &parent.arn) {
        Ok(_) => Ok(()),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(Failure::from(Fault {
                kind: "notfound".into(),
                message: format!("The parent resource {} no longer exists.", parent.arn),
            })
            .into())
        }
        Err(e) => Err(e.into()),
    }
}

fn taken(tx: &Transaction<'_>, res: &Value, r: &Row, name: &str) -> Result<bool> {
    Ok(res["Unique"] == true
        && read::name_taken(tx, &r.service, &r.region, &r.kind, &r.parent, name)?)
}

/// Allocate the sequence only after all checks pass. Batched creation may
/// call this separately when it defers the aggregate storage budget scan.
pub fn admit(tx: &Transaction<'_>, res: &Value, r: &mut Row, parent: Option<&Row>) -> Result<()> {
    let limit = live_limit(res);
    if read::count_kind(tx, &r.service, &r.region, &r.kind, &r.parent)? >= limit {
        return Err(quota(res, r, limit).into());
    }
    if taken(tx, res, r, &r.name)? {
        return Err(exists(res, &r.name).into());
    }
    parent_alive(tx, parent)?;
    // nextSeq returns zero alongside an error in the Go store.
    r.seq = 0;
    r.seq = write::next_seq(tx)?;
    Ok(())
}

pub fn insert(tx: &Transaction<'_>, res: &Value, r: &mut Row, parent: Option<&Row>) -> Result<()> {
    admit(tx, res, r, parent)?;
    write::insert_row(tx, r)?;
    Ok(())
}

/// Change only the identity columns. The caller persists the new document
/// and advances the generation once, in this same transaction.
pub fn rename(
    tx: &Transaction<'_>,
    res: &Value,
    op: &Value,
    r: &mut Row,
    env: &Environment<'_>,
    input: &Fields,
) -> Result<()> {
    let key = text(res, "NameMember");
    if key.is_empty()
        || res["Singleton"] == true
        || !op["Fields"].as_array().is_some_and(|fields| {
            fields
                .iter()
                .filter_map(Value::as_str)
                .any(|k| member(res, k) == key)
        })
    {
        return Ok(());
    }
    let name = match r.document.get(key) {
        Some(Raw::String(s)) if !s.is_empty() => s,
        _ => &r.id,
    };
    if name == &r.name {
        return Ok(());
    }
    if taken(tx, res, r, name)? {
        let previous = read::find_arn(tx, &r.service, &r.arn)?;
        // An earlier writer may already have stored this display name in
        // the document without changing the indexed column.
        if matches!(previous.document.get(key),Some(Raw::String(s)) if s==name) {
            return Ok(());
        }
        let mut e = exists(res, name);
        if r.service == "dms" {
            e.code = Some("InvalidResourceStateFault".into());
        }
        return Err(e.into());
    }
    r.name = name.clone();
    let previous = r.arn.clone();
    if r.service == "rds" {
        r.id.clone_from(&r.name);
        r.arn = env.arn(text(res, "ARN"), r, None, input);
        r.document
            .insert(text(res, "ARNMember").into(), Raw::String(r.arn.clone()));
    }
    write::exactly_one(tx.execute(
        "UPDATE aws_catalog_resources SET id=?, name=?, arn=? WHERE service=? AND arn=? AND seq=? AND generation=?",
        params![r.id,r.name,r.arn,r.service,previous,r.seq,r.generation],
    ))?;
    Ok(())
}
