//! The methods of the Bigtable Data API on the rows of a table. The primary key
//! of gcp_bigtable_cells is the order in which Bigtable reads cells: bytes of
//! the row key, then the column, newest first.
use super::store::{Stored, find, full};
use super::wire::{self, Filter, Message};
use super::{Call, pattern::Pattern};
use crate::PROJECT;
use crate::front::{Result, empty, wrong};
use base64::{Engine, engine::general_purpose::STANDARD};
use rusqlite::{ToSql, Transaction, params, params_from_iter};
use serde_json::{Map, Value, json};
use std::cmp::Ordering;
use std::collections::BTreeMap;
use tenka_sim_rules::gcp::bigtable::{
    admin::AppProfile,
    choose, exhausted,
    filter::{Evaluation, Passed},
    grpc, precondition,
    row::{CELL_OVERHEAD, Cell, Span, accept_key, check_mutations, check_rules},
    same,
    table::Table,
};

// Local bounds.
const MAX_ENTRIES: usize = 1_000;
/// Bytes of the rows that one request changes.
const MAX_LOADED: i64 = 16 << 20;
/// Bytes of the cells of all tables.
const MAX_STORAGE: i64 = 32 << 20;
/// Bytes of the reply of readRows.
const MAX_REPLY: i64 = 8 << 20;
/// Bytes between the keys of sampleRowKeys.
const SAMPLE_EVERY: i64 = 1 << 20;

/// Cell::cost in SQL.
fn cell_cost() -> String {
    format!("(length(key)+length(family)+length(qualifier)+length(value)+{CELL_OVERHEAD})")
}

/// Deletes the cells of a table that meet a condition on ?2 and so on.
pub fn drop_cells(
    tx: &Transaction<'_>,
    table: i64,
    condition: &str,
    values: &[&dyn ToSql],
) -> Result<()> {
    let bound = std::iter::once(&table as &dyn ToSql).chain(values.iter().copied());
    tx.execute(
        &format!("DELETE FROM gcp_bigtable_cells WHERE tbl=?1 AND {condition}"),
        params_from_iter(bound),
    )?;
    tx.execute(
        &format!(
            "UPDATE gcp_bigtable_resources SET bytes=(SELECT coalesce(sum({}),0) FROM gcp_bigtable_cells WHERE tbl=seq) WHERE seq=?",
            cell_cost()
        ),
        [table],
    )?;
    Ok(())
}

/// The table in the path for a request through an app profile.
fn open(
    call: &Call<'_>,
    table_name: &str,
    profile: &str,
    transactional: bool,
) -> Result<Stored<Table>> {
    same("tableName", table_name, &full(&call.name))?;
    let (owner, _) = call.name.split_once("/tables/").unwrap_or_default();
    let profile = if profile.is_empty() {
        "default"
    } else {
        profile
    };
    let profile = find::<AppProfile>(call.tx, &format!("{owner}/appProfiles/{profile}"))?;
    if transactional && !profile.spec.is_transactional() {
        return Err(precondition(
            "The app profile does not allow single-row transactions. They need singleClusterRouting with allowTransactionalWrites.",
        )
        .into());
    }
    find(call.tx, &call.name)
}

fn opened(call: &Call<'_>, message: &Message, transactional: bool) -> Result<Stored<Table>> {
    let member = |name| wire::string(message, name);
    open(
        call,
        member("tableName"),
        member("appProfileId"),
        transactional,
    )
}

/// The server time in microseconds. Tables keep milliseconds.
fn now(call: &Call<'_>) -> i64 {
    call.host.unix_millis() * 1000
}

/// The cells of a span of rows in their order. Both ends are bounds of the
/// primary key, so no other row is read.
pub(super) fn span_query(span: &Span) -> String {
    let end = span.high.as_ref().map_or("", |_| " AND key<?3");
    format!(
        "SELECT key, family, qualifier, stamp, value FROM gcp_bigtable_cells WHERE tbl=?1 AND key>=?2{end} ORDER BY key, family, qualifier, stamp DESC"
    )
}

/// Gives take the cells of a span of rows in their order until it returns
/// false.
fn scan(
    tx: &Transaction<'_>,
    table: i64,
    span: &Span,
    mut take: impl FnMut(&[u8], Cell) -> Result<bool>,
) -> Result<()> {
    let mut query = tx.prepare_cached(&span_query(span))?;
    let mut rows = match &span.high {
        Some(high) => query.query(params![table, span.low, high])?,
        None => query.query(params![table, span.low])?,
    };
    while let Some(row) = rows.next()? {
        let bytes = |at| Ok::<_, rusqlite::Error>(row.get_ref(at)?.as_bytes()?);
        let cell = Cell {
            family: row
                .get_ref(1)?
                .as_str()
                .map_err(rusqlite::Error::from)?
                .into(),
            qualifier: bytes(2)?.into(),
            stamp: row.get(3)?,
            value: bytes(4)?.into(),
        };
        if !take(bytes(0)?, cell)? {
            break;
        }
    }
    Ok(())
}

/// A row that a request changes.
struct Row {
    /// As in the database.
    stored: Vec<Cell>,
    /// Without garbage, and then as changed.
    cells: Vec<Cell>,
}

/// Reads the rows of the keys, lets work change their cells and stores the
/// changes.
fn change_rows<T>(
    call: &Call<'_>,
    table: &Stored<Table>,
    keys: &[Vec<u8>],
    work: impl FnOnce(&Table, &mut BTreeMap<&[u8], Row>, i64) -> Result<T>,
) -> Result<T> {
    let now = now(call);
    let mut rows = BTreeMap::new();
    let mut loaded = 0;
    for key in keys {
        accept_key(key)?;
        if rows.contains_key(key.as_slice()) {
            continue;
        }
        let mut stored = Vec::new();
        scan(call.tx, table.seq, &Span::of(key), |_, cell| {
            loaded += cell.cost(key);
            stored.push(cell);
            Ok(loaded <= MAX_LOADED)
        })?;
        if loaded > MAX_LOADED {
            let why = "The rows of this request hold more than 16 MiB. Send fewer entries at once.";
            return Err(exhausted(why).into());
        }
        let cells = table.spec.live(stored.clone(), now);
        rows.insert(key.as_slice(), Row { stored, cells });
    }
    let answer = work(&table.spec, &mut rows, now)?;
    store(call.tx, table.seq, &rows)?;
    Ok(answer)
}

/// Writes the cells of rows that differ from the stored ones.
fn store(tx: &Transaction<'_>, table: i64, rows: &BTreeMap<&[u8], Row>) -> Result<()> {
    let mut drop = tx.prepare(
        "DELETE FROM gcp_bigtable_cells WHERE tbl=? AND key=? AND family=? AND qualifier=? AND stamp=?",
    )?;
    let mut set = tx.prepare(
        "INSERT OR REPLACE INTO gcp_bigtable_cells(tbl, key, family, qualifier, stamp, value) VALUES(?,?,?,?,?,?)",
    )?;
    let mut grown = 0;
    for (key, row) in rows {
        let (mut old, mut new) = (row.stored.iter().peekable(), row.cells.iter().peekable());
        loop {
            let order = match (old.peek(), new.peek()) {
                (Some(before), Some(cell)) => before.order(cell),
                (Some(_), None) => Ordering::Less,
                (None, Some(_)) => Ordering::Greater,
                (None, None) => break,
            };
            let before = old.next_if(|_| order.is_le());
            let cell = new.next_if(|_| order.is_ge());
            if before == cell {
                continue;
            }
            grown += cell.map_or(0, |c| c.cost(key)) - before.map_or(0, |c| c.cost(key));
            if let Some(Cell {
                family,
                qualifier,
                stamp,
                value,
            }) = cell
            {
                set.execute(params![table, key, family, qualifier, stamp, value])?;
            } else if let Some(gone) = before {
                drop.execute(params![table, key, gone.family, gone.qualifier, gone.stamp])?;
            }
        }
    }
    tx.execute(
        "UPDATE gcp_bigtable_resources SET bytes=bytes+? WHERE seq=?",
        [grown, table],
    )?;
    let total: i64 = tx.query_row(
        "SELECT sum(bytes) FROM gcp_bigtable_resources WHERE project=?",
        [PROJECT.get()],
        |r| r.get(0),
    )?;
    if grown > 0 && total > MAX_STORAGE {
        return Err(exhausted(
            "The simulator stores at most 32 MiB in all Bigtable tables, with 128 bytes for each cell. Delete rows or a table first.",
        )
        .into());
    }
    Ok(())
}

pub fn mutate_row(call: &Call<'_>) -> Result<Value> {
    let message = wire::request(call.body, wire::MUTATE_ROW)?;
    let mutations = wire::mutations(wire::list(&message, "mutations"));
    check_mutations(mutations.len())?;
    let keys = [wire::blob_of(&message, "rowKey")];
    let table = opened(call, &message, false)?;
    change_rows(call, &table, &keys, |table, rows, now| {
        for (key, row) in rows {
            let cells = table.mutate(&row.cells, &mutations, now)?;
            row.cells = table.keep(key, cells, now)?;
        }
        Ok(empty())
    })
}

pub fn mutate_rows(call: &Call<'_>) -> Result<Value> {
    let message = wire::request(call.body, wire::MUTATE_ROWS)?;
    let given = wire::list(&message, "entries");
    if !(1..=MAX_ENTRIES).contains(&given.len()) {
        return Err(wrong(format!(
            "entries must hold 1 to {MAX_ENTRIES} entries."
        )));
    }
    let (mut keys, mut entries) = (Vec::new(), Vec::new());
    for entry in given.iter().filter_map(Value::as_object) {
        let mutations = wire::mutations(wire::list(entry, "mutations"));
        if mutations.is_empty() {
            return Err(wrong("Every entry must have a mutation."));
        }
        keys.push(wire::blob_of(entry, "rowKey"));
        entries.push(mutations);
    }
    check_mutations(entries.iter().map(Vec::len).sum())?;
    let table = opened(call, &message, false)?;
    let results = change_rows(call, &table, &keys, |table, rows, now| {
        let mut results = Vec::with_capacity(entries.len());
        for (index, (key, mutations)) in keys.iter().zip(&entries).enumerate() {
            let row = rows.get_mut(key.as_slice()).ok_or("the row was not read")?;
            let changed = table.mutate(&row.cells, mutations, now);
            let status = match changed.and_then(|cells| table.keep(key, cells, now)) {
                Ok(cells) => {
                    row.cells = cells;
                    json!({"code": 0})
                }
                Err(refusal) => json!({"code": grpc(&refusal), "message": refusal.message}),
            };
            results.push(json!({"index": index.to_string(), "status": status}));
        }
        Ok(results)
    })?;
    // The method streams its replies; the REST mapping is an array of them.
    Ok(json!([{"entries": results}]))
}

pub fn check_and_mutate_row(call: &Call<'_>) -> Result<Value> {
    let message = wire::request(call.body, wire::CHECK_AND_MUTATE)?;
    let when_true = wire::mutations(wire::list(&message, "trueMutations"));
    let when_false = wire::mutations(wire::list(&message, "falseMutations"));
    check_mutations(when_true.len() + when_false.len())?;
    let filter = wire::filter_of(message.get("predicateFilter"))?;
    let keys = [wire::blob_of(&message, "rowKey")];
    let table = opened(call, &message, true)?;
    let matched = change_rows(call, &table, &keys, |table, rows, now| {
        let mut matched = false;
        for (key, row) in rows {
            let found = Evaluation::default().row(filter.as_ref(), key, &row.cells)?;
            matched = !found.is_empty();
            // Both lists are checked, so a wrong one does not wait for its turn.
            let yes = table.mutate(&row.cells, &when_true, now)?;
            let no = table.mutate(&row.cells, &when_false, now)?;
            row.cells = table.keep(key, if matched { yes } else { no }, now)?;
        }
        Ok(matched)
    })?;
    Ok(json!({"predicateMatched": matched}))
}

pub fn read_modify_write_row(call: &Call<'_>) -> Result<Value> {
    let message = wire::request(call.body, wire::READ_MODIFY_WRITE)?;
    let rules = wire::modify_rules(wire::list(&message, "rules"));
    check_rules(rules.len())?;
    let keys = [wire::blob_of(&message, "rowKey")];
    let table = opened(call, &message, true)?;
    let changed = change_rows(call, &table, &keys, |table, rows, now| {
        let Some((key, row)) = rows.iter_mut().next() else {
            return Err("the row was not read".into());
        };
        let (cells, changed) = table.read_modify_write(&row.cells, rules, now)?;
        row.cells = table.keep(key, cells, now)?;
        Ok(changed)
    })?;
    Ok(json!({"row": tree(&keys[0], &changed)}))
}

fn encoded(bytes: &[u8]) -> Value {
    STANDARD.encode(bytes).into()
}

/// A Row with sorted cells.
fn tree(key: &[u8], cells: &[Cell]) -> Value {
    let families = cells.chunk_by(|a, b| a.family == b.family);
    let families = families.map(|family| {
        let columns = family.chunk_by(Cell::same_column).map(|column| {
            let cells = column.iter().map(|cell| {
                json!({"timestampMicros": cell.stamp.to_string(), "value": encoded(&cell.value)})
            });
            json!({"qualifier": encoded(&column[0].qualifier), "cells": cells.collect::<Vec<_>>()})
        });
        json!({"name": *family[0].family, "columns": columns.collect::<Vec<_>>()})
    });
    json!({"key": encoded(key), "families": families.collect::<Vec<_>>()})
}

/// The replies of readRows, one for each row.
struct Reply<'a> {
    table: &'a Table,
    filter: Option<Filter>,
    limit: usize,
    now: i64,
    work: Evaluation,
    size: i64,
    rows: Vec<Value>,
}

impl Reply<'_> {
    /// Adds a row, if the filter leaves something of it. It returns false when
    /// the reply has all rows that the request asks for.
    fn add(&mut self, key: &[u8], cells: Vec<Cell>) -> Result<bool> {
        let cells = self.table.live(cells, self.now);
        let passed = self
            .work
            .row::<Pattern>(self.filter.as_ref(), key, &cells)?;
        if passed.is_empty() {
            return Ok(true);
        }
        self.size += key.len() as i64 * 4 / 3 + 64;
        let mut chunks = Vec::with_capacity(passed.len());
        for (at, passed) in passed.iter().enumerate() {
            let Passed { cell, value, .. } = passed;
            let content = cell.cost(&[]) - cell.value.len() as i64 + value.len() as i64;
            // The size is known before a copy of the content is made.
            self.size += content * 4 / 3 + 4;
            if self.size > MAX_REPLY {
                return Err(exhausted(
                    "The rows to return are larger than 8 MiB. Read them in parts with rowsLimit, row ranges or a filter.",
                )
                .into());
            }
            let mut chunk = Map::new();
            if at == 0 {
                chunk.insert("rowKey".into(), encoded(key));
            }
            chunk.insert("familyName".into(), (*cell.family).into());
            chunk.insert("qualifier".into(), encoded(&cell.qualifier));
            chunk.insert("timestampMicros".into(), cell.stamp.to_string().into());
            if !value.is_empty() {
                chunk.insert("value".into(), encoded(value));
            }
            chunks.push(chunk);
        }
        if let Some(last) = chunks.last_mut() {
            last.insert("commitRow".into(), true.into());
        }
        self.rows.push(json!({"chunks": chunks}));
        Ok(self.rows.len() != self.limit)
    }
}

pub fn read_rows(call: &Call<'_>) -> Result<Value> {
    let message = wire::request(call.body, wire::READ_ROWS)?;
    let limit = message.get("rowsLimit").and_then(Value::as_i64);
    let limit = usize::try_from(limit.unwrap_or(0))
        .map_err(|_| wrong("rowsLimit must not be negative."))?;
    let view = wire::string(&message, "requestStatsView");
    choose("requestStatsView", view, &["REQUEST_STATS_NONE"])?;
    let (keys, ranges) = wire::rows(&message);
    let spans = Span::of_rows(keys, ranges)?;
    let filter = wire::filter_of(message.get("filter"))?;
    let table = opened(call, &message, false)?;
    let mut reply = Reply {
        table: &table.spec,
        filter,
        limit,
        now: now(call),
        work: Evaluation::default(),
        size: 0,
        rows: Vec::new(),
    };
    for span in &spans {
        let mut row: Option<(Vec<u8>, Vec<Cell>)> = None;
        let mut more = true;
        scan(call.tx, table.seq, span, |key, cell| {
            if let Some((current, cells)) = &mut row
                && current == key
            {
                cells.push(cell);
                return Ok(true);
            }
            if let Some((key, cells)) = row.replace((key.into(), vec![cell])) {
                more = reply.add(&key, cells)?;
            }
            Ok(more)
        })?;
        if more && let Some((key, cells)) = row {
            more = reply.add(&key, cells)?;
        }
        if !more {
            break;
        }
    }
    Ok(reply.rows.into())
}

pub fn sample_row_keys(call: &Call<'_>) -> Result<Value> {
    let table = open(call, "", call.parameter("appProfileId"), false)?;
    let mut query = call.tx.prepare(&format!(
        "SELECT key, sum({}) FROM gcp_bigtable_cells WHERE tbl=? GROUP BY key ORDER BY key",
        cell_cost()
    ))?;
    let mut rows = query.query([table.seq])?;
    // The bytes before this row and before the last sample.
    let (mut before, mut last, mut samples) = (0i64, 0i64, Vec::new());
    let sample = |key: &[u8], before: i64| json!({"rowKey": encoded(key), "offsetBytes": before.to_string()});
    while let Some(row) = rows.next()? {
        if before - last >= SAMPLE_EVERY {
            samples.push(sample(
                row.get_ref(0)?.as_bytes().map_err(rusqlite::Error::from)?,
                before,
            ));
            last = before;
        }
        before += row.get::<_, i64>(1)?;
    }
    samples.push(sample(&[], before)); // the end of the table
    Ok(samples.into())
}
