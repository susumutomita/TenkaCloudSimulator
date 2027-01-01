//! The rows of the catalog. Keys are resource IDs in lower case.
use super::{Result, fail, internal, refuse};
use rusqlite::{Connection, OptionalExtension, Params, Row as Found, params};
use serde_json::Value;

const DOCUMENT: usize = 64 << 10;
const STORED: i64 = 32 << 20;
pub(super) const RESOURCES: i64 = 10_000;
pub(super) const PAGE: usize = 100;
pub(super) const LARGEST_PAGE: usize = 1000;

#[derive(Debug)]
pub(super) struct Row {
    pub key: String,
    pub id: String,
    pub parent: String,
    pub kind: String,
    pub document: Value,
    /// The bytes of the stored document.
    pub size: usize,
    pub seq: i64,
    pub generation: i64,
}

const COLUMNS: &str = "key, id, parent, type, document, seq, generation";

fn row(found: &Found<'_>) -> rusqlite::Result<(Row, String)> {
    Ok((
        Row {
            key: found.get(0)?,
            id: found.get(1)?,
            parent: found.get(2)?,
            kind: found.get(3)?,
            document: Value::Null,
            size: 0,
            seq: found.get(5)?,
            generation: found.get(6)?,
        },
        found.get(4)?,
    ))
}

fn read((mut row, text): (Row, String)) -> Result<Row> {
    row.document = serde_json::from_str(&text).map_err(|_| internal())?;
    if !row.document.is_object() {
        return Err(internal());
    }
    row.size = text.len();
    Ok(row)
}

pub(super) fn find(db: &Connection, key: &str) -> Result<Option<Row>> {
    db.prepare_cached(&format!(
        "SELECT {COLUMNS} FROM azure_arm_resources WHERE key=?"
    ))?
    .query_row([key], row)
    .optional()?
    .map(read)
    .transpose()
}

/// The rows that a condition on `azure_arm_resources` selects.
pub(super) fn rows(db: &Connection, condition: &str, values: impl Params) -> Result<Vec<Row>> {
    db.prepare_cached(&format!(
        "SELECT {COLUMNS} FROM azure_arm_resources WHERE {condition}"
    ))?
    .query_map(values, row)?
    .map(|found| read(found?))
    .collect()
}

pub(super) fn documents(rows: Vec<Row>) -> Vec<Value> {
    rows.into_iter().map(|row| row.document).collect()
}

/// A prefix for LIKE with the escape character `\`.
pub(super) fn escaped(text: &str) -> String {
    text.replace('\\', "\\\\")
        .replace('%', "\\%")
        .replace('_', "\\_")
}

/// The text that Go writes for a document, with the longer escapes that are
/// safe inside of HTML if asked for.
pub(super) fn written(document: &Value, html: bool) -> String {
    let mut text = String::new();
    for c in document.to_string().chars() {
        match c {
            '<' if html => text.push_str("\\u003c"),
            '>' if html => text.push_str("\\u003e"),
            '&' if html => text.push_str("\\u0026"),
            '\u{2028}' => text.push_str("\\u2028"),
            '\u{2029}' => text.push_str("\\u2029"),
            c => text.push(c),
        }
    }
    text
}

/// The text that Go stores for a resource.
pub(super) fn encoded(document: &Value) -> Result<String> {
    let text = written(document, true);
    if text.len() > DOCUMENT {
        return Err(refuse(
            "The resource exceeds the simulator's 64 KiB metadata limit.",
        ));
    }
    Ok(text)
}

pub(super) fn next_seq(tx: &Connection) -> Result<i64> {
    let next: i64 = tx.query_row(
        "SELECT next FROM azure_arm_sequence WHERE id=1",
        [],
        |row| row.get(0),
    )?;
    exactly_one(tx.execute(
        "UPDATE azure_arm_sequence SET next=? WHERE id=1 AND next=?",
        [next + 1, next],
    )?)?;
    Ok(next)
}

pub(super) fn exactly_one(changed: usize) -> Result<()> {
    if changed != 1 {
        return Err(fail(
            409,
            "Conflict",
            "The resource changed concurrently; read it again before retrying.",
        ));
    }
    Ok(())
}

/// Refuse a write that takes the catalog beyond its bytes.
pub(super) fn within_budget(tx: &Connection) -> Result<()> {
    let total: Option<i64> = tx.query_row(
        "SELECT sum(bytes) FROM (SELECT sum(length(document)) AS bytes FROM azure_arm_resources
         UNION ALL SELECT sum(length(document)) FROM azure_arm_records WHERE history='')",
        [],
        |row| row.get(0),
    )?;
    if total.unwrap_or_default() > STORED {
        return Err(fail(
            429,
            "QuotaExceeded",
            "The simulator's Azure Resource Manager metadata budget is exhausted.",
        ));
    }
    Ok(())
}

/// The list of types for `type IN (SELECT value FROM json_each(?))`.
pub(super) fn types<'a>(keys: impl IntoIterator<Item = &'a str>) -> String {
    Value::from_iter(keys).to_string()
}

/// The number of children of some types below a parent.
pub(super) fn children(db: &Connection, parent: &str, types: &str) -> Result<i64> {
    Ok(db.query_row(
        "SELECT count(*) FROM azure_arm_resources
         WHERE parent=? AND type IN (SELECT value FROM json_each(?))",
        [parent, types],
        |row| row.get(0),
    )?)
}

/// The children of one type.
pub(super) fn below(db: &Connection, parent: &str, kind: &str) -> Result<Vec<Value>> {
    rows(
        db,
        "parent=? AND type=? ORDER BY seq",
        params![parent, kind],
    )
    .map(documents)
}

/// The resources of a type, except one, that refer to a key.
pub(super) fn referrers(
    db: &Connection,
    target: &str,
    kind: &str,
    except: &str,
) -> Result<Vec<Value>> {
    rows(
        db,
        "type=? AND key<>? AND key IN (SELECT source FROM azure_arm_references WHERE target=?)
         ORDER BY seq",
        params![kind, except, target],
    )
    .map(documents)
}
