//! Makes the changes of one statement or batch, all of them or none.
use super::{
    Backend,
    change::{Change, Written},
    read::{Answer, condition},
    record::{Cell, Record},
    statement::Verb,
    table::{MAX_ROW, Table},
    wire::Refusal,
    work::Work,
};
use crate::keyspaces::SERVICE;
use rusqlite::{OptionalExtension, Params, Transaction, params, params_from_iter};
use std::{collections::BTreeMap, sync::Arc};
use tenka_sim_aws_catalog::{
    ports,
    store::{Error, read},
};

const MAX_RANGE_DELETE: i64 = 1000;
// Limits of the simulator.
const TABLE_ROWS: i64 = 10_000;
const TABLE_BYTES: i64 = 16 << 20;
const STORED_ROWS: i64 = 40_000;
const STORED_BYTES: i64 = 64 << 20;
/// Bytes of rows that one statement or batch reads and writes.
const MAX_WORK: usize = 32 << 20;

pub fn too_large() -> Refusal {
    Refusal::invalid(format!(
        "A row has at most {MAX_ROW} bytes; nothing was changed."
    ))
}

struct Store<'t> {
    tx: &'t Transaction<'t>,
    now: i64,
    work: usize,
}

impl Store<'_> {
    fn spend(&mut self, size: usize) -> Result<(), Refusal> {
        self.work += size;
        if self.work > MAX_WORK {
            return Err(Refusal::invalid(format!(
                "One statement or batch reads and writes at most {} MB of rows in the simulator; nothing was changed.",
                MAX_WORK >> 20
            )));
        }
        Ok(())
    }

    fn load(&mut self, change: &Change) -> Result<Option<Record>, Refusal> {
        let data = self
            .tx
            .query_row(
                "SELECT data FROM aws_catalog_keyspaces_rows WHERE owner=? AND pk=? AND ck=?",
                params![change.table.seq(), change.span.partition(), change.span.low],
                |row| row.get::<_, Vec<u8>>(0),
            )
            .optional()?;
        let Some(data) = data else {
            return Ok(None);
        };
        let mut record = Record::decode(&data, change.table.keys).ok_or_else(Refusal::store)?;
        let exists = record.prune(self.now);
        self.spend(data.len())?;
        Ok(exists.then_some(record))
    }

    fn delete(&self, change: &Change) -> Result<(), Refusal> {
        let (condition, args) = condition(&change.table, &change.span, self.now);
        if !change.one_row() {
            let rows = self.tx.query_row(
                &format!("SELECT COUNT(*) FROM aws_catalog_keyspaces_rows WHERE {condition}"),
                params_from_iter(&args),
                |row| row.get::<_, i64>(0),
            )?;
            if rows > MAX_RANGE_DELETE {
                return Err(Refusal::invalid(format!(
                    "A range delete removes at most {MAX_RANGE_DELETE} rows; nothing was changed."
                )));
            }
        }
        self.tx.execute(
            &format!("DELETE FROM aws_catalog_keyspaces_rows WHERE {condition}"),
            params_from_iter(&args),
        )?;
        Ok(())
    }

    fn apply(&mut self, change: &Change) -> Result<(), Refusal> {
        if change.verb == Verb::Delete && change.writes.is_empty() {
            return self.delete(change);
        }
        let mut record = self.load(change)?.unwrap_or_else(|| Record {
            keys: change.span.values.clone(),
            ..Record::default()
        });
        if change.verb == Verb::Insert {
            record.marked = true;
            record.expires = change.expires;
        }
        for (column, written) in &change.writes {
            match written {
                Written::Kept => {}
                Written::Deleted => {
                    record.cells.remove(column);
                }
                Written::Value(value) => {
                    let cell = Cell {
                        expires: change.expires,
                        value: value.clone(),
                    };
                    record.cells.insert(*column, cell);
                }
            }
        }
        if !record.prune(self.now) {
            return self.delete(change);
        }
        let data = record.encode();
        if data.len() > MAX_ROW {
            return Err(too_large());
        }
        let (partition, clustering) = (change.span.partition(), &change.span.low);
        let size = partition.len() + clustering.len() + data.len();
        self.tx.execute(
            "INSERT INTO aws_catalog_keyspaces_rows(owner,pk,ck,data,expires,size) VALUES(?,?,?,?,?,?) ON CONFLICT(owner,pk,ck) DO UPDATE SET data=excluded.data, expires=excluded.expires, size=excluded.size",
            params![
                change.table.seq(),
                partition,
                clustering,
                data,
                record.end(),
                size as i64
            ],
        )?;
        self.spend(data.len())
    }

    /// Refuse changes after which a table, or all tables, hold too much.
    fn fits(&self, owners: &BTreeMap<i64, Arc<Table>>) -> Result<(), Refusal> {
        for (owner, table) in owners {
            let (rows, bytes) = self.used(" WHERE owner=?", [owner])?;
            if rows > TABLE_ROWS || bytes > TABLE_BYTES {
                return Err(full(
                    TABLE_ROWS,
                    TABLE_BYTES,
                    &format!("{}.{}", table.keyspace, table.name),
                ));
            }
        }
        let (rows, bytes) = self.used("", [])?;
        if rows > STORED_ROWS || bytes > STORED_BYTES {
            return Err(full(STORED_ROWS, STORED_BYTES, "all tables"));
        }
        Ok(())
    }
    fn used(&self, condition: &str, args: impl Params) -> rusqlite::Result<(i64, i64)> {
        self.tx.query_row(
            &format!(
                "SELECT COUNT(*), COALESCE(SUM(size),0) FROM aws_catalog_keyspaces_rows{condition}"
            ),
            args,
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
    }
}

fn full(rows: i64, bytes: i64, place: &str) -> Refusal {
    Refusal::invalid(format!(
        "The simulator stores at most {rows} rows and {} MB in {place}; nothing was changed.",
        bytes >> 20
    ))
}

impl<B: Backend> Work<'_, B> {
    pub fn change(&self, changes: &[Change], now: i64) -> Result<Answer, Refusal> {
        let Some(first) = changes.first() else {
            return Ok(Answer::Nothing);
        };
        let owners = changes
            .iter()
            .map(|change| (change.table.seq(), change.table.clone()))
            .collect::<BTreeMap<_, _>>();
        self.owned(&first.table, |tx| {
            for (seq, table) in &owners {
                self.late()?;
                let arn = table.owner.as_ref().map_or("", |row| &row.arn);
                match read::find_arn(tx, SERVICE, arn) {
                    Ok(current) if current.seq == *seq => {}
                    Ok(_) | Err(Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
                        return Err(ports::Error::Gone.into());
                    }
                    Err(error) => return Err(error.into()),
                }
            }
            tx.execute(
                "DELETE FROM aws_catalog_keyspaces_rows WHERE expires<=?",
                [now],
            )?;
            let mut store = Store { tx, now, work: 0 };
            let mut answer = Answer::Nothing;
            for change in changes.iter().filter(|change| change.conditional()) {
                self.late()?;
                let record = store.load(change)?;
                let held = change.met(record.as_ref());
                let mut rows = change.applied(held, record.as_ref(), changes.len() == 1);
                if !held {
                    self.written(&mut rows.body)?;
                    return Ok(Answer::Rows(rows));
                }
                answer = Answer::Rows(rows);
            }
            for change in changes {
                self.late()?;
                store.apply(change)?;
            }
            store.fits(&owners)?;
            Ok(answer)
        })
    }
}
