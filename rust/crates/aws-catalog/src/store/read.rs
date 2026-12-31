//! Catalog resource reads. Keep caller transactions, lookup boundaries and
//! creation order intact. Corrupt rows remain in place for explicit repair.
use super::{COLUMNS, Error, Result, Row};
use crate::raw::{self, Fault, Raw};
use rusqlite::{Connection, Params};
use serde_json::value::RawValue;
use std::collections::BTreeMap;

#[cfg(test)]
mod tests;

const DOCUMENT: &str = "catalog resource document is corrupt; preserved for explicit repair";
const TAGS: &str = "catalog resource tags are corrupt; preserved for explicit repair";
const SCOPE: &str = "service=?1 AND region=?2 AND kind=?3 AND parent=?4";

fn document(bytes: &[u8]) -> Result<BTreeMap<String, Raw>> {
    // scanRow calls Decoder.Decode once with UseNumber, not Unmarshal.
    // A second value is ignored, but an empty field isn't an empty object.
    let data = raw::normalize(bytes);
    let mut iter = serde_json::Deserializer::from_slice(&data).into_iter::<&RawValue>();
    let Some(Ok(first)) = iter.next() else {
        return Err(Error::Invalid(DOCUMENT));
    };
    raw::json_object(first.get().as_bytes()).map_err(|_| Error::Invalid(DOCUMENT))
}

fn tags(bytes: &[u8]) -> Result<BTreeMap<String, String>> {
    // Unmarshal into map[string]string accepts null map values as "".
    // Decode every occurrence so an invalid duplicate still fails.
    let m = serde_json::from_slice::<BTreeMap<String, Option<String>>>(&raw::normalize(bytes))
        .map_err(|_| Error::Invalid(TAGS))?;
    Ok(m.into_iter()
        .map(|(k, v)| (k, v.unwrap_or_default()))
        .collect())
}

pub(super) fn scan_row(row: &rusqlite::Row<'_>) -> Result<Row> {
    let doc = row
        .get_ref(7)?
        .as_bytes()
        .map_err(|_| Error::Invalid(DOCUMENT))?;
    let tag = row
        .get_ref(8)?
        .as_bytes()
        .map_err(|_| Error::Invalid(TAGS))?;
    Ok(Row {
        service: row.get(0)?,
        region: row.get(1)?,
        kind: row.get(2)?,
        parent: row.get(3)?,
        id: row.get(4)?,
        name: row.get(5)?,
        arn: row.get(6)?,
        seq: row.get(9)?,
        generation: row.get(10)?,
        document: document(doc)?,
        tags: tags(tag)?,
    })
}

// Only fixed predicates and bound arguments reach SQLite.
fn one(db: &Connection, predicate: &str, args: impl Params) -> Result<Row> {
    let mut stmt = db.prepare(&format!(
        "SELECT {COLUMNS} FROM aws_catalog_resources WHERE {predicate} ORDER BY seq LIMIT 1"
    ))?;
    let mut rows = stmt.query(args)?;
    scan_row(rows.next()?.ok_or(rusqlite::Error::QueryReturnedNoRows)?)
}

pub(crate) fn list_where(db: &Connection, predicate: &str, args: impl Params) -> Result<Vec<Row>> {
    let mut stmt = db.prepare(&format!(
        "SELECT {COLUMNS} FROM aws_catalog_resources WHERE {predicate} ORDER BY seq"
    ))?;
    let mut rows = stmt.query(args)?;
    let mut result = Vec::new();
    while let Some(row) = rows.next()? {
        result.push(scan_row(row)?);
    }
    Ok(result)
}

/// An ambiguous name can still identify one result by ARN or ID. Read all
/// matches before resolving ambiguity so corrupt later rows are not hidden.
pub fn find(
    db: &Connection,
    service: &str,
    region: &str,
    kind: &str,
    parent: &str,
    identifier: &str,
) -> Result<Row> {
    let found = list_where(
        db,
        &format!("{SCOPE} AND (arn=?5 OR name=?5 OR id=?5)"),
        [service, region, kind, parent, identifier],
    )?;
    if found.len() > 1 {
        return found
            .into_iter()
            .find(|r| r.arn == identifier || r.id == identifier)
            .ok_or_else(|| {
                Fault::invalid("The name matches several resources; use the ARN or identifier.")
                    .into()
            });
    }
    Ok(found
        .into_iter()
        .next()
        .ok_or(rusqlite::Error::QueryReturnedNoRows)?)
}

pub fn find_identity(
    db: &Connection,
    service: &str,
    region: &str,
    kind: &str,
    parent: &str,
    identifier: &str,
) -> Result<Row> {
    one(
        db,
        &format!("{SCOPE} AND (arn=?5 OR id=?5)"),
        [service, region, kind, parent, identifier],
    )
}

pub fn find_by(
    db: &Connection,
    service: &str,
    region: &str,
    kind: &str,
    parent: &str,
    identifier: &str,
    column: &str,
) -> Result<Row> {
    let predicate = match column {
        "name" => format!("{SCOPE} AND name=?5"),
        "id" => format!("{SCOPE} AND id=?5"),
        _ => return Err(Error::UnknownColumn(column.into())),
    };
    one(db, &predicate, [service, region, kind, parent, identifier])
}

pub fn find_arn(db: &Connection, service: &str, arn: &str) -> Result<Row> {
    one(db, "service=?1 AND arn=?2", [service, arn])
}

pub fn list(
    db: &Connection,
    service: &str,
    region: &str,
    kind: &str,
    parent: &str,
) -> Result<Vec<Row>> {
    list_where(db, SCOPE, [service, region, kind, parent])
}
pub fn list_region(db: &Connection, service: &str, region: &str, kind: &str) -> Result<Vec<Row>> {
    list_where(
        db,
        "service=?1 AND region=?2 AND kind=?3",
        [service, region, kind],
    )
}
pub fn list_kind(db: &Connection, service: &str, kind: &str) -> Result<Vec<Row>> {
    list_where(db, "service=?1 AND kind=?2", [service, kind])
}

pub fn count_kind(
    db: &Connection,
    service: &str,
    region: &str,
    kind: &str,
    parent: &str,
) -> Result<i64> {
    Ok(db.query_row(
        &format!("SELECT count(*) FROM aws_catalog_resources WHERE {SCOPE}"),
        [service, region, kind, parent],
        |r| r.get(0),
    )?)
}
pub fn name_taken(
    db: &Connection,
    service: &str,
    region: &str,
    kind: &str,
    parent: &str,
    name: &str,
) -> Result<bool> {
    let count: i64 = db.query_row(
        &format!("SELECT count(*) FROM aws_catalog_resources WHERE {SCOPE} AND name=?5"),
        [service, region, kind, parent, name],
        |r| r.get(0),
    )?;
    Ok(count > 0)
}
