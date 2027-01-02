//! Local tabledata operations on the table resolved by the metadata transaction.
use super::{
    Error, Field, Record, Result,
    datasets::internal,
    members, page_after, tag, text,
    value::{Cell, Kind, day, instant},
};
use crate::{
    front::{Values, first},
    rest,
    text::{clip, same_name},
};
use base64::prelude::*;
use rusqlite::{Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeSet;

const ROWS: i64 = 10_000;
const PAGE_BYTES: usize = 1 << 20;

fn cell(kind: Kind, value: &Value) -> Option<Cell> {
    if value.is_null() {
        return Some(Cell::Null);
    }
    match kind {
        Kind::Null => None,
        Kind::Text => Some(Cell::Text(value.as_str()?.into())),
        Kind::Date => day(value.as_str()?).map(Cell::Date),
        Kind::Timestamp => instant(value.as_str()?).map(Cell::Timestamp),
        Kind::Bool => match value {
            Value::Bool(b) => Some(Cell::Bool(*b)),
            Value::String(s) if s.eq_ignore_ascii_case("true") => Some(Cell::Bool(true)),
            Value::String(s) if s.eq_ignore_ascii_case("false") => Some(Cell::Bool(false)),
            _ => None,
        },
        Kind::Int => value
            .as_i64()
            .or_else(|| value.as_str()?.parse().ok())
            .map(Cell::Int),
        Kind::Float => {
            let f = match value.as_str() {
                Some("Infinity") => f64::INFINITY,
                Some("-Infinity") => f64::NEG_INFINITY,
                Some("NaN") => f64::NAN,
                Some(s) => s.parse::<f64>().ok().filter(|f| f.is_finite())?,
                None => value.as_f64()?,
            };
            Some(Cell::Float(f + 0.0))
        }
    }
}

fn problem(location: &str, message: &str) -> Value {
    json!({"reason":"invalid","location":location,"debugInfo":"","message":message})
}

fn convert(
    fields: &[Field],
    input: &Value,
    ignore: bool,
) -> std::result::Result<(Vec<Option<String>>, i64), Vec<Value>> {
    let Some(object) = input.as_object() else {
        return Err(vec![problem(
            "",
            "The json member of a row must be one JSON object without repeated members.",
        )]);
    };
    let mut cells = vec![None; fields.len()];
    let mut errors = Vec::new();
    let mut size = 0;
    let mut names: Vec<_> = object.keys().collect();
    names.sort_unstable();
    for name in names {
        let Some(index) = fields.iter().position(|f| same_name(&f.name, name)) else {
            if !ignore && errors.len() < 100 {
                let short = clip(name);
                errors.push(problem(&short, &format!("no such field: {short}.")));
            }
            continue;
        };
        let field = &fields[index];
        let Some(kind) = Kind::named(&field.kind) else {
            return Err(vec![problem(&field.name, "Unknown stored type.")]);
        };
        match cell(kind, &object[name]) {
            Some(Cell::Null) => {}
            Some(v) => {
                size += v.size();
                cells[index] = Some(v.text());
            }
            None => errors.push(problem(
                &field.name,
                &format!("Cannot convert value to {} (bad value).", kind.sql()),
            )),
        }
    }
    if errors.is_empty() {
        for (field, value) in fields.iter().zip(&cells) {
            if field.mode == "REQUIRED" && value.is_none() {
                errors.push(problem(
                    &field.name,
                    &format!("Missing required field: {}.", field.name),
                ));
            }
        }
    }
    if errors.is_empty() {
        Ok((cells, size))
    } else {
        Err(errors)
    }
}

struct Row<'a> {
    id: &'a str,
    cells: String,
    size: i64,
}

pub(super) fn insert(
    tx: &Transaction<'_>,
    collection: &super::Collection<'_>,
    table_id: &str,
    input: &Value,
    now: i64,
) -> Result<Value> {
    let given = members(
        input,
        "request",
        "kind rows skipInvalidRows ignoreUnknownValues traceId",
        "",
    )?;
    let flag = |key: &str| match given.get(key) {
        Some(Value::Bool(b)) => Ok(*b),
        None | Some(Value::Null) => Ok(false),
        _ => Err(Error::invalid(format!("Invalid value for {key}."))),
    };
    let skip = flag("skipInvalidRows")?;
    let ignore = flag("ignoreUnknownValues")?;
    let entries = match given.get("rows") {
        Some(Value::Array(rows)) => rows.as_slice(),
        None | Some(Value::Null) => &[],
        _ => return Err(Error::invalid("Invalid value for rows.")),
    };
    if entries.is_empty() || entries.len() > 10_000 {
        return Err(Error::invalid(
            "A request holds 1 to 10,000 rows in the simulator.",
        ));
    }
    let table = collection.get(table_id)?;
    let mut accepted = Vec::new();
    let mut refused = Vec::new();
    for (index, entry) in entries.iter().enumerate() {
        let item = members(entry, &format!("rows[{index}]"), "insertId json", "")?;
        let id = text(item, "insertId", "")?;
        if id.len() > 128 {
            return Err(Error::invalid("An insertId has at most 128 bytes."));
        }
        match convert(
            &table.body.fields,
            item.get("json").unwrap_or(&Value::Null),
            ignore,
        ) {
            Ok((cells, size)) => accepted.push((
                index,
                Row {
                    id,
                    cells: rest::go_json(&cells).map_err(internal)?,
                    size,
                },
            )),
            Err(errors) => refused.push((index, errors)),
        }
    }
    let mut reply = json!({"kind":"bigquery#tableDataInsertAllResponse"});
    if !refused.is_empty() {
        if !skip {
            for (index, _) in accepted.drain(..) {
                refused.push((
                    index,
                    vec![json!({"reason":"stopped","location":"","debugInfo":"","message":""})],
                ));
            }
            refused.sort_unstable_by_key(|(index, _)| *index);
        }
        reply["insertErrors"] = Value::Array(
            refused
                .into_iter()
                .map(|(index, errors)| json!({"index":index,"errors":errors}))
                .collect(),
        );
    }
    if !accepted.is_empty() {
        store(tx, collection.project, table, now, accepted)?;
    }
    Ok(reply)
}

// The table metadata, insert IDs and counters share one SQLite transaction.
fn store(
    tx: &Transaction<'_>,
    project: &str,
    table: &Record,
    now: i64,
    rows: Vec<(usize, Row<'_>)>,
) -> Result<()> {
    let mut recent = tx
        .prepare(
            "SELECT insert_id FROM gcp_bigquery_rows
        WHERE table_seq=? AND insert_id<>'' AND added>?",
        )
        .map_err(internal)?;
    let mut known = recent
        .query_map(params![table.seq, now - 60_000], |r| r.get::<_, String>(0))
        .map_err(internal)?
        .collect::<rusqlite::Result<BTreeSet<_>>>()
        .map_err(internal)?;
    let other: i64 = tx
        .query_row(
            "SELECT coalesce(sum(t.stored_bytes),0) FROM gcp_bigquery_tables t
        JOIN gcp_bigquery_datasets d ON d.seq=t.dataset WHERE d.project=? AND t.seq<>?",
            params![project, table.seq],
            |r| r.get(0),
        )
        .map_err(internal)?;
    let mut statement = tx
        .prepare("INSERT INTO gcp_bigquery_rows(table_seq,insert_id,added,cells) VALUES(?,?,?,?)")
        .map_err(internal)?;
    let (mut count, mut stored, mut logical) = (table.rows, table.stored, table.logical);
    for (_, row) in rows {
        if !row.id.is_empty() && !known.insert(row.id.to_owned()) {
            continue;
        }
        count += 1;
        stored += i64::try_from(row.cells.len()).map_err(internal)?;
        logical += row.size;
        if count > ROWS || stored > 4 << 20 || other + stored > 32 << 20 {
            return Err(Error::new(
                403,
                "quotaExceeded",
                "Quota exceeded: the simulator stores at most 10,000 rows and 4 MiB of a table and 32 MiB of a project.",
            ));
        }
        statement
            .execute(params![table.seq, row.id, now, row.cells])
            .map_err(internal)?;
    }
    tx.execute(
        "UPDATE gcp_bigquery_tables SET row_count=?,stored_bytes=?,logical_bytes=?,
        modified=max(modified,?) WHERE seq=?",
        params![count, stored, logical, now, table.seq],
    )
    .map_err(internal)?;
    Ok(())
}

fn number(raw: &str) -> Option<i64> {
    raw.parse::<i64>().ok().filter(|n| *n >= 0)
}

pub(super) fn list(tx: &Transaction<'_>, table: &Record, query: &Values) -> Result<Value> {
    let prefix = format!("rows/{}\n", table.seq);
    let after = page_after(first(query, "pageToken"), &prefix)?;
    let start = if after.is_empty() {
        match first(query, "startIndex") {
            "" => 0,
            s => number(s).ok_or_else(|| Error::invalid("Invalid value for startIndex."))?,
        }
    } else {
        if query.contains_key("startIndex") {
            return Err(Error::invalid("Give either startIndex or pageToken."));
        }
        number(&after).ok_or_else(|| Error::invalid("Invalid page token for this list."))?
    };
    let limit = match first(query, "maxResults") {
        "" => ROWS,
        s => number(s)
            .ok_or_else(|| Error::invalid("Invalid value for maxResults."))?
            .min(ROWS),
    };
    let micros = match first(query, "formatOptions.useInt64Timestamp")
        .to_ascii_lowercase()
        .as_str()
    {
        "" | "false" => false,
        "true" => true,
        _ => {
            return Err(Error::invalid(
                "Invalid value for formatOptions.useInt64Timestamp: it must be true or false.",
            ));
        }
    };
    let mut reply = json!({"kind":"bigquery#tableDataList","etag":tag(table.seq,table.revision),"totalRows":table.rows.to_string()});
    let mut stmt = tx
        .prepare(
            "SELECT cells FROM gcp_bigquery_rows WHERE table_seq=? ORDER BY seq LIMIT ? OFFSET ?",
        )
        .map_err(internal)?;
    let mut rows = stmt
        .query(params![table.seq, limit, start])
        .map_err(internal)?;
    let mut entries = Vec::new();
    let mut bytes = 0;
    while bytes < PAGE_BYTES
        && let Some(row) = rows.next().map_err(internal)?
    {
        let raw: String = row.get(0).map_err(internal)?;
        let cells: Vec<Option<String>> = serde_json::from_str(&raw).map_err(internal)?;
        let mut fields = Vec::new();
        for (index, field) in table.body.fields.iter().enumerate() {
            bytes += 8;
            let value = if let Some(Some(text)) = cells.get(index) {
                bytes += text.len();
                let kind = Kind::named(&field.kind).ok_or_else(|| internal(()))?;
                Cell::stored(kind, text).map_err(internal)?.wire(micros)
            } else {
                None
            };
            fields.push(json!({"v":value}));
        }
        entries.push(json!({"f":fields}));
    }
    if !entries.is_empty() {
        let next = start + i64::try_from(entries.len()).map_err(internal)?;
        if next < table.rows {
            reply["pageToken"] = json!(BASE64_URL_SAFE_NO_PAD.encode(format!("{prefix}{next}")))
        }
        reply["rows"] = Value::Array(entries);
    }
    Ok(reply)
}
