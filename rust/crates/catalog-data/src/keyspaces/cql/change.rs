//! Writes with their values, ready for the transaction, and the rules between
//! the statements of a batch.
use super::{
    plan::Plan,
    read::{Rows, integer},
    record::Record,
    span::Span,
    statement::{Operator, Verb},
    table::Table,
    types::{Scalar, Type},
    value::Env,
    wire::{Cause, Refusal, Shown, Writer},
};
use std::{
    collections::{BTreeMap, BTreeSet},
    sync::Arc,
};
use tenka_sim_aws_catalog::handover::quote;

const MAX_TTL: i64 = 630_720_000;

pub enum Written {
    Value(Vec<u8>),
    Deleted,
    /// The value is not set, so the stored one stays.
    Kept,
}
struct Test {
    column: usize,
    operator: Operator,
    /// The value as `order` gives it. None for null.
    wanted: Option<Vec<u8>>,
}

pub struct Change {
    pub table: Arc<Table>,
    pub verb: Verb,
    pub span: Span,
    /// The stored positions of the columns to write, with their values.
    pub writes: Vec<(u64, Written)>,
    tests: Vec<Test>,
    if_exists: bool,
    if_absent: bool,
    /// When what is written ends, or 0 for never.
    pub expires: i64,
}

impl Plan<'_> {
    pub fn change(&self, env: &Env<'_>) -> Result<Change, Refusal> {
        let statement = self.statement;
        let span = self.span(env)?;
        let mut seconds = self.table.seconds;
        if let Some(term) = &statement.ttl {
            match integer(term, env) {
                Ok(given) => seconds = given.unwrap_or(0), // null is no end, as in Cassandra
                Err(refusal) if refusal.cause == Cause::Unset => {}
                Err(refusal) => return Err(refusal),
            }
        }
        if !(0..=MAX_TTL).contains(&seconds) {
            return Err(Refusal::invalid(format!(
                "A TTL is between 0 and {MAX_TTL} seconds."
            )));
        }
        let mut writes = Vec::with_capacity(self.writes.len());
        for (place, term) in &self.writes {
            let column = &self.table.columns[*place];
            let value = match term.map(|term| column.of.value(term, env)).transpose() {
                Ok(value) => value.flatten(),
                Err(refusal) if refusal.cause == Cause::Unset => {
                    writes.push((column.index as u64, Written::Kept));
                    continue;
                }
                Err(refusal) => return Err(refusal),
            };
            // An empty collection is no collection.
            let empty = |value: &Vec<u8>| {
                column.of.stride() > 0 && !column.of.frozen && value.as_slice() == [0; 4]
            };
            let written = value
                .filter(|value| !empty(value))
                .map_or(Written::Deleted, Written::Value);
            writes.push((column.index as u64, written));
        }
        let mut tests = Vec::with_capacity(self.tests.len());
        for (place, relation) in &self.tests {
            let of = &self.table.columns[*place].of;
            let operator = relation.operator;
            let value = of.value(&relation.term, env)?;
            if value.is_none() && !matches!(operator, Operator::Equal | Operator::Unequal) {
                return Err(Refusal::invalid(format!(
                    "Invalid comparison with null for operator {}",
                    quote(operator.text())
                )));
            }
            tests.push(Test {
                column: *place,
                operator,
                wanted: value.map(|value| ordered(of, &value)),
            });
        }
        Ok(Change {
            table: self.table.clone(),
            verb: statement.verb,
            span,
            writes,
            tests,
            if_exists: statement.if_exists,
            if_absent: statement.if_absent,
            expires: if seconds > 0 {
                env.seconds() + seconds
            } else {
                0
            },
        })
    }
}

fn ordered(of: &Type, value: &[u8]) -> Vec<u8> {
    let mut out = Vec::new();
    of.order(&mut out, value);
    out
}

impl Change {
    pub fn conditional(&self) -> bool {
        self.if_absent || self.if_exists || !self.tests.is_empty()
    }
    /// Whether the change names one row, and not a range.
    pub fn one_row(&self) -> bool {
        self.span.values.len() == self.table.keys
    }

    /// Whether the conditions are true for the stored row.
    pub fn met(&self, record: Option<&Record>) -> bool {
        if self.if_absent {
            return record.is_none();
        }
        if record.is_none() && self.if_exists {
            return false;
        }
        let mut stored = BTreeMap::new(); // once, for any number of conditions
        self.tests.iter().all(|test| {
            // To a condition, every column of a missing row is null.
            let current = stored.entry(test.column).or_insert_with(|| {
                let column = &self.table.columns[test.column];
                record
                    .and_then(|record| record.value(column))
                    .map(|value| ordered(&column.of, value))
            });
            match (current, &test.wanted) {
                (Some(current), Some(wanted)) => {
                    test.operator.holds(current.as_slice().cmp(wanted))
                }
                (None, None) => test.operator.holds(std::cmp::Ordering::Equal),
                _ => test.operator == Operator::Unequal,
            }
        })
    }

    /// The answer to a conditional statement. One that was not applied shows
    /// the row that decided.
    pub fn applied(&self, held: bool, record: Option<&Record>, single: bool) -> Rows {
        let mut out = Rows {
            table: self.table.clone(),
            columns: vec![Shown::new("[applied]", &Type::scalar(Scalar::Boolean))],
            count: 1,
            body: Writer::new(0),
            next: None,
            read: false,
        };
        out.body.bytes(Some(&[u8::from(held)]));
        let Some(record) = record.filter(|_| !held && single) else {
            return out;
        };
        let columns = &self.table.columns;
        let all = if self.if_absent { columns.len() } else { 0 };
        let tested = self.tests.iter().map(|test| test.column);
        let mut seen = BTreeSet::new();
        for place in (0..all).chain(tested) {
            if seen.insert(place) {
                let column = &columns[place];
                out.columns.push(Shown::new(&column.name, &column.of));
                out.body.bytes(record.value(column));
            }
        }
        out
    }
}

/// Check the rules between the statements of a batch.
pub fn together(changes: &[Change], unlogged: bool) -> Result<(), Refusal> {
    let conditional = changes.iter().any(Change::conditional);
    let mut seen = BTreeSet::new();
    for change in changes {
        let row = |change: &Change| (change.table.seq(), change.span.partition().to_vec());
        if unlogged {
            // The developer guide shows conditions on several partitions in a
            // logged batch. For an unlogged one it says nothing, so the rule of
            // Cassandra holds.
            if conditional && row(change) != row(&changes[0]) {
                return Err(Refusal::invalid(
                    "An unlogged batch with conditions cannot span several partitions or tables.",
                ));
            }
            continue;
        }
        if !change.one_row() {
            return Err(Refusal::invalid("A logged batch has no range delete."));
        }
        if !seen.insert((row(change), change.span.low.clone())) {
            return Err(Refusal::invalid(
                "A logged batch changes each row in one statement only.",
            ));
        }
    }
    Ok(())
}
