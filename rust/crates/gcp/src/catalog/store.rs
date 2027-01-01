//! Resources, operations and retry receipts of every API in one database.
use super::{Failure, Map, Result, failure, internal};
use rusqlite::{OptionalExtension, Row as Columns, Transaction, params};
use serde_json::Value;
use tenka_sim_rules::gcp::catalog as rules;

const COLUMNS: &str = "api, name, parent, collection, id, document, seq, generation";

#[derive(Debug)]
pub(super) struct Row {
    pub api: String,
    pub name: String,
    pub collection: String,
    pub id: String,
    pub document: Map,
    pub seq: i64,
    pub generation: i64,
}

fn read(row: &Columns<'_>) -> rusqlite::Result<(Row, String)> {
    Ok((
        Row {
            api: row.get(0)?,
            name: row.get(1)?,
            collection: row.get(3)?,
            id: row.get(4)?,
            document: Map::new(),
            seq: row.get(6)?,
            generation: row.get(7)?,
        },
        row.get(5)?,
    ))
}

/// A damaged document is an error. It stays as it is for a repair by hand.
fn whole((mut row, text): (Row, String)) -> Result<Row> {
    row.document = serde_json::from_str(&text).map_err(|_| internal())?;
    Ok(row)
}

fn rows(tx: &Transaction<'_>, filter: &str, values: &[&str]) -> Result<Vec<Row>> {
    tx.prepare_cached(&format!(
        "SELECT {COLUMNS} FROM gcp_catalog_resources WHERE api=? AND {filter} ORDER BY seq"
    ))?
    .query_map(rusqlite::params_from_iter(values), read)?
    .map(|row| whole(row?))
    .collect()
}

/// Names are unique per API, as the full names of Google's services differ.
pub(super) fn find(tx: &Transaction<'_>, api: &str, name: &str) -> Result<Option<Row>> {
    tx.prepare_cached(&format!(
        "SELECT {COLUMNS} FROM gcp_catalog_resources WHERE api=? AND name=?"
    ))?
    .query_row([api, name], read)
    .optional()?
    .map(whole)
    .transpose()
}

pub(super) fn children(
    tx: &Transaction<'_>,
    api: &str,
    parent: &str,
    collection: &str,
) -> Result<Vec<Row>> {
    rows(tx, "parent=? AND collection=?", &[api, parent, collection])
}

pub(super) fn collection(tx: &Transaction<'_>, api: &str, collection: &str) -> Result<Vec<Row>> {
    rows(tx, "collection=?", &[api, collection])
}

/// The pattern of LIKE for everything below a name.
fn below(name: &str) -> String {
    let mut pattern = String::with_capacity(name.len() + 2);
    for c in name.chars() {
        if matches!(c, '\\' | '%' | '_') {
            pattern.push('\\');
        }
        pattern.push(c);
    }
    pattern.push_str("/%");
    pattern
}

pub(super) fn descendants(tx: &Transaction<'_>, api: &str, name: &str) -> Result<Vec<Row>> {
    rows(tx, "name LIKE ? ESCAPE '\\'", &[api, &below(name)])
}

pub(super) fn count(
    tx: &Transaction<'_>,
    api: &str,
    collection: &str,
    parent: Option<&str>,
) -> Result<i64> {
    let (within, value) = match parent {
        Some(parent) => ("parent=?", parent.to_owned()),
        None => (
            "name LIKE ? ESCAPE '\\'",
            below(&format!("projects/{}", tenka_sim_rules::gcp::PROJECT)),
        ),
    };
    Ok(tx.query_row(
        &format!(
            "SELECT count(*) FROM gcp_catalog_resources WHERE api=? AND collection=? AND {within}"
        ),
        [api, collection, &value],
        |r| r.get(0),
    )?)
}

fn encode(document: &Map) -> Result<String> {
    let text = serde_json::to_string(document).map_err(|_| internal())?;
    if text.len() > rules::DOCUMENT_LIMIT {
        return Err(super::invalid(
            "The resource exceeds the simulator's 64 KiB metadata limit.",
        ));
    }
    Ok(text)
}

fn once(changed: usize) -> Result<()> {
    if changed != 1 {
        return Err(failure(
            "ABORTED",
            "The resource changed concurrently; read it again before retrying.",
        ));
    }
    Ok(())
}

pub(super) fn sequence(tx: &Transaction<'_>) -> Result<i64> {
    Ok(tx.query_row(
        "UPDATE gcp_catalog_sequence SET next=next+1 WHERE id=1 RETURNING next-1",
        [],
        |r| r.get(0),
    )?)
}

/// The budget counts the stored documents after the write, so an insertion
/// and a replacement roll back alike.
pub(super) fn budget(tx: &Transaction<'_>) -> Result<()> {
    let total: i64 = tx.query_row(
        "SELECT coalesce(sum(length(document)),0) FROM gcp_catalog_resources",
        [],
        |r| r.get(0),
    )?;
    if total > rules::STORAGE_LIMIT {
        return Err(failure(
            "RESOURCE_EXHAUSTED",
            "The simulator catalog metadata budget is exhausted.",
        ));
    }
    Ok(())
}

pub(super) fn insert(tx: &Transaction<'_>, row: &Row, parent: &str) -> Result<()> {
    let document = encode(&row.document)?;
    let seq = sequence(tx)?;
    once(tx.execute(
        "INSERT INTO gcp_catalog_resources VALUES(?,?,?,?,?,?,?,1)",
        params![
            row.api,
            row.name,
            parent,
            row.collection,
            row.id,
            document,
            seq
        ],
    )?)
}

/// Write a changed document. It must still be the one that was read.
pub(super) fn update(tx: &Transaction<'_>, row: &Row) -> Result<()> {
    once(tx.execute(
        "UPDATE gcp_catalog_resources SET document=?, generation=generation+1 WHERE api=? AND name=? AND generation=?",
        params![encode(&row.document)?, row.api, row.name, row.generation],
    )?)
}

/// Check the size of a document that is not written.
pub(super) fn fits(document: &Map) -> Result<()> {
    encode(document).map(|_| ())
}

pub(super) fn delete(tx: &Transaction<'_>, row: &Row) -> Result<()> {
    tx.execute(
        "DELETE FROM gcp_catalog_resources WHERE api=? AND name LIKE ? ESCAPE '\\'",
        [&row.api, &below(&row.name)],
    )?;
    once(tx.execute(
        "DELETE FROM gcp_catalog_resources WHERE api=? AND name=? AND generation=?",
        params![row.api, row.name, row.generation],
    )?)
}

/// Keep an operation readable. Beyond the limit the oldest one goes that
/// waits for nothing.
pub(super) fn record(
    tx: &Transaction<'_>,
    api: &str,
    name: &str,
    scope: &str,
    operation: &Value,
) -> Result<()> {
    let seq = sequence(tx)?;
    let count: i64 = tx.query_row("SELECT count(*) FROM gcp_catalog_operations", [], |r| {
        r.get(0)
    })?;
    if count >= rules::OPERATIONS {
        tx.execute(
            "DELETE FROM gcp_catalog_operations WHERE seq=(SELECT min(seq) FROM gcp_catalog_operations WHERE name NOT IN (SELECT operation FROM gcp_catalog_waiting))",
            [],
        )?;
    }
    once(tx.execute(
        "INSERT INTO gcp_catalog_operations VALUES(?,?,?,?,?)",
        params![api, name, scope, operation.to_string(), seq],
    )?)
}

pub(super) fn wait(tx: &Transaction<'_>, api: &str, operation: &str, resource: &str) -> Result<()> {
    once(tx.execute(
        "INSERT INTO gcp_catalog_waiting VALUES(?,?,?)",
        [operation, api, resource],
    )?)
}

/// End the operations that wait for a deleted resource or for one below it.
/// Each takes a new place in the sequence, as its end is news: in the old
/// place a full log would drop it before anyone reads the end.
pub(super) fn withdraw(
    tx: &Transaction<'_>,
    api: &str,
    name: &str,
    error: &Value,
    now: &str,
) -> Result<()> {
    let waiting: Vec<String> = tx
        .prepare(
            "SELECT operation FROM gcp_catalog_waiting WHERE api=? AND (resource=? OR resource LIKE ? ESCAPE '\\')",
        )?
        .query_map([api, name, &below(name)], |r| r.get(0))?
        .collect::<rusqlite::Result<_>>()?;
    for operation in waiting {
        let seq = sequence(tx)?;
        tx.execute(
            "UPDATE gcp_catalog_operations SET seq=?, document=json_set(document, '$.done', json('true'), '$.error', json(?), '$.metadata.endTime', ?, '$.metadata.statusMessage', ?) WHERE name=?",
            params![seq, error.to_string(), now, error["message"].as_str(), operation],
        )?;
        once(tx.execute(
            "DELETE FROM gcp_catalog_waiting WHERE operation=?",
            [&operation],
        )?)?;
    }
    Ok(())
}

pub(super) fn operation(
    tx: &Transaction<'_>,
    api: Option<&str>,
    name: &str,
) -> Result<Option<Value>> {
    tx.query_row(
        "SELECT document FROM gcp_catalog_operations WHERE name=?1 AND api=coalesce(?2, api)",
        params![name, api],
        |r| r.get::<_, String>(0),
    )
    .optional()?
    .map(|text| serde_json::from_str(&text).map_err(|_| internal()))
    .transpose()
}

/// Operations of a scope after a place in the sequence, one more than asked.
pub(super) fn operations(
    tx: &Transaction<'_>,
    api: &str,
    scope: &str,
    after: i64,
    size: Option<i64>,
) -> Result<Vec<(i64, Value)>> {
    tx.prepare(
        "SELECT seq, document FROM gcp_catalog_operations WHERE api=? AND scope=? AND seq>? ORDER BY seq LIMIT ?",
    )?
    .query_map(
        params![api, scope, after, size.map_or(-1, |n| n + 1)],
        |r| Ok((r.get(0)?, r.get::<_, String>(1)?)),
    )?
    .map(|row| {
        let (seq, text) = row?;
        Ok((seq, serde_json::from_str(&text).map_err(|_| internal())?))
    })
    .collect()
}

/// The answer that a request ID already got within its lifetime, with the
/// fingerprint of that request.
pub(super) fn receipt(
    tx: &Transaction<'_>,
    api: &str,
    method: &str,
    id: &str,
    since: i64,
) -> Result<Option<(String, Value)>> {
    tx.query_row(
        "SELECT fingerprint, response FROM gcp_catalog_requests WHERE api=? AND method=? AND request_id=? AND created>?",
        params![api, method, id, since],
        |r| Ok((r.get(0)?, r.get::<_, String>(1)?)),
    )
    .optional()?
    .map(|(print, text)| Ok((print, serde_json::from_str(&text).map_err(|_| internal())?)))
    .transpose()
}

pub(super) fn keep_receipt(
    tx: &Transaction<'_>,
    api: &str,
    method: &str,
    id: &str,
    print: &str,
    answer: &Value,
    now: i64,
) -> Result<()> {
    tx.execute(
        "INSERT OR REPLACE INTO gcp_catalog_requests VALUES(?,?,?,?,?,?)",
        params![api, id, method, print, answer.to_string(), now],
    )?;
    Ok(())
}

impl From<rusqlite::Error> for Failure {
    fn from(error: rusqlite::Error) -> Self {
        // Only names and request IDs are unique.
        if let rusqlite::Error::SqliteFailure(code, _) = &error
            && code.code == rusqlite::ErrorCode::ConstraintViolation
            && matches!(
                code.extended_code.get(),
                rusqlite::ffi::SQLITE_CONSTRAINT_PRIMARYKEY
                    | rusqlite::ffi::SQLITE_CONSTRAINT_UNIQUE
            )
        {
            return failure("ALREADY_EXISTS", "The resource already exists.");
        }
        internal()
    }
}
