//! Statements that were checked against the schema, and that the identity may
//! run.
use super::{
    Backend, PER_OMITTED, PER_TERM,
    statement::{Operator, Relation, Statement, Term, Verb},
    system,
    table::{Role, Table},
    types::{Scalar, Type},
    value::Notes,
    wire::{Refusal, Shown},
    work::Work,
};
use crate::keyspaces::checks::SYSTEM;
use std::{collections::BTreeMap, sync::Arc};

// Quotas of the developer guide ("Quotas for Amazon Keyspaces" and its pages on
// batches and Time to Live).
const MAX_COLUMNS: usize = 225;
const MAX_COLUMNS_TTL: usize = 166;
pub const MAX_LOGGED: usize = 100;
pub const MAX_UNLOGGED: usize = 30;

pub struct Plan<'s> {
    pub statement: &'s Statement,
    pub table: Arc<Table>,
    /// The values of the first columns of the primary key.
    pub key: Vec<&'s Term>,
    /// The ends of the range of the column after them.
    pub ranged: [Option<&'s Relation>; 2],
    /// The columns of the rows that a SELECT returns.
    pub answer: Vec<Shown>,
    pub picked: Vec<Picked>,
    /// Whether a SELECT reads against the order of the table.
    pub back: bool,
    /// The other columns to write. Without a term a column is deleted.
    pub writes: Vec<(usize, Option<&'s Term>)>,
    /// The columns of the conditions.
    pub tests: Vec<(usize, &'s Relation)>,
}

#[derive(Clone, Copy, PartialEq)]
pub struct Picked {
    pub column: usize,
    /// Whether the Time to Live of the value is asked, and not the value.
    pub ttl: bool,
}

pub struct Planned<'s> {
    /// None for a batch.
    pub table: Option<Arc<Table>>,
    /// The columns that the bind markers stand for.
    pub marks: Vec<Shown>,
    pub parts: Vec<Plan<'s>>,
}

pub fn too_many() -> Refusal {
    Refusal::invalid(format!(
        "A batch has at most {MAX_LOGGED} statements, or {MAX_UNLOGGED} when it is unlogged."
    ))
}
fn filter() -> Refusal {
    Refusal::invalid(
        "Cannot execute this query as it might involve data filtering and thus may have unpredictable performance: name all columns of the partition key, then clustering columns in their order, with = and at last with a range. The simulator does not support ALLOW FILTERING.",
    )
}
fn missing(table: &Table, place: usize) -> Refusal {
    let name = table.columns.get(place).map_or("", |column| &column.name);
    Refusal::invalid(format!(
        "Some partition key or clustering columns are missing: {name}"
    ))
}
/// The names of tables and keyspaces.
fn is_name(name: &str) -> bool {
    (1..=48).contains(&name.len())
        && name
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || byte == b'_')
}

impl<B: Backend> Work<'_, B> {
    /// Authorize the action on a table and read its schema, once.
    fn table(
        &self,
        action: &'static str,
        in_use: &str,
        statement: &Statement,
    ) -> Result<Arc<Table>, Refusal> {
        let keyspace = match statement.keyspace.as_str() {
            "" => in_use,
            named => named,
        };
        let name = statement.table.as_str();
        if keyspace.is_empty() {
            return Err(Refusal::no_keyspace());
        }
        if !is_name(keyspace) || !is_name(name) {
            return Err(Refusal::invalid(
                "Keyspace and table names have 1 to 48 letters, digits and underscores.",
            ));
        }
        let known = (action, format!("{keyspace}.{name}"));
        if let Some(table) = self.tables.borrow().get(&known) {
            return Ok(table.clone());
        }
        self.allow(action, &self.place.table(keyspace, name))?;
        let table = if !SYSTEM.contains(&keyspace) {
            self.look(|tx| {
                let Some(row) = self.stored(tx, "table", keyspace, name)? else {
                    return Ok(None);
                };
                self.typed(tx, keyspace, |types, source| {
                    types.parts = 0;
                    let table = Table::of(row, types, source)?;
                    // A column has one part at least.
                    source.keep(types.parts * 2 * PER_TERM)?;
                    Ok(Some(Arc::new(table)))
                })
            })?
        } else if action == "Select" {
            system::TABLES.get(&known.1).cloned()
        } else {
            return Err(Refusal::denied(format!(
                "The keyspace {keyspace} can only be read."
            )));
        };
        let table = table
            .ok_or_else(|| Refusal::invalid(format!("unconfigured table {keyspace}.{name}")))?;
        self.tables.borrow_mut().insert(known, table.clone());
        Ok(table)
    }

    /// Check a statement, or every statement of a batch.
    pub fn plan<'s>(&self, statement: &'s Statement, in_use: &str) -> Result<Planned<'s>, Refusal> {
        let mut marks = vec![None; statement.markers];
        let mut planned = Planned {
            table: None,
            marks: Vec::new(),
            parts: Vec::new(),
        };
        if statement.verb == Verb::Batch {
            let most = if statement.unlogged {
                MAX_UNLOGGED
            } else {
                MAX_LOGGED
            };
            if statement.parts.len() > most {
                return Err(too_many());
            }
            let mut next = 0;
            for part in &statement.parts {
                let plan = self.single(part, in_use, &mut marks)?;
                while let Some(Some(mark)) = marks.get_mut(next) {
                    mark.at = Some(plan.table.clone());
                    next += 1;
                }
                planned.parts.push(plan);
            }
        } else {
            let plan = self.single(statement, in_use, &mut marks)?;
            planned.table = Some(plan.table.clone());
            planned.parts.push(plan);
        }
        // Every marker is in a term that was checked.
        planned.marks = marks.into_iter().flatten().collect();
        Ok(planned)
    }

    fn single<'s>(
        &self,
        statement: &'s Statement,
        in_use: &str,
        marks: &mut [Option<Shown>],
    ) -> Result<Plan<'s>, Refusal> {
        let action = if statement.verb == Verb::Select {
            "Select"
        } else {
            "Modify"
        };
        let mut plan = Plan {
            statement,
            table: self.table(action, in_use, statement)?,
            key: Vec::new(),
            ranged: [None; 2],
            answer: Vec::new(),
            picked: Vec::new(),
            back: false,
            writes: Vec::new(),
            tests: Vec::new(),
        };
        let mut notes = Notes { marks, omitted: 0 };
        plan.restrict(&mut notes)?;
        if statement.verb == Verb::Select {
            plan.pick()?;
            plan.order()?;
        }
        plan.write(&mut notes)?;
        plan.finish(&mut notes)?;
        self.keep(notes.omitted * PER_OMITTED)?;
        Ok(plan)
    }
}

impl<'s> Plan<'s> {
    /// Find the primary key that a WHERE clause names: equal values for its
    /// first columns, and a range of the clustering column after them.
    fn restrict(&mut self, notes: &mut Notes<'_>) -> Result<(), Refusal> {
        let restrictions = &self.statement.restrictions;
        let mut of = BTreeMap::<usize, Vec<&'s Relation>>::new();
        for relation in restrictions {
            let column = &self.table.columns[self.table.column(&relation.column)?];
            let key = column
                .key
                .filter(|_| relation.operator != Operator::Unequal)
                .ok_or_else(filter)?;
            column.of.assign(&relation.term, &column.name, notes)?;
            of.entry(key).or_default().push(relation);
        }
        for place in 0..self.table.keys {
            match of.get(&place).map(Vec::as_slice) {
                Some([one]) if one.operator == Operator::Equal => self.key.push(&one.term),
                _ => break,
            }
        }
        let mut used = self.key.len();
        if used >= self.table.partition {
            for relation in of.get(&self.key.len()).into_iter().flatten() {
                let side = &mut self.ranged[usize::from(relation.operator.below())];
                if relation.operator == Operator::Equal || side.is_some() {
                    return Err(Refusal::invalid(format!(
                        "More than one restriction was found for the same side of {}.",
                        relation.column
                    )));
                }
                *side = Some(relation);
                used += 1;
            }
        }
        if used != restrictions.len() || used > 0 && self.key.len() < self.table.partition {
            return Err(filter());
        }
        Ok(())
    }

    /// Resolve the columns of a SELECT.
    fn pick(&mut self) -> Result<(), Refusal> {
        let selected = &self.statement.selected;
        if self.statement.count {
            let alias = selected.first().and_then(|one| one.alias.clone());
            self.answer.push(Shown::new(
                alias.unwrap_or_else(|| "count".into()),
                &Type::scalar(Scalar::Bigint),
            ));
            return Ok(());
        }
        if selected.is_empty() {
            for (place, column) in self.table.columns.iter().enumerate() {
                self.answer.push(Shown::new(&column.name, &column.of));
                self.picked.push(Picked {
                    column: place,
                    ttl: false,
                });
            }
        }
        for item in selected {
            let place = self.table.column(&item.column)?;
            let column = &self.table.columns[place];
            let mut shown = Shown::new(&column.name, &column.of);
            if item.ttl {
                if column.key.is_some() || column.of.is_open() {
                    return Err(Refusal::invalid(format!(
                        "Cannot use selection function ttl on the column {}.",
                        column.name
                    )));
                }
                shown = Shown::new(format!("ttl({})", column.name), &Type::scalar(Scalar::Int));
            }
            let picked = Picked {
                column: place,
                ttl: item.ttl,
            };
            if self.picked.contains(&picked) {
                return Err(Refusal::invalid(format!(
                    "The simulator returns the column {} once only.",
                    column.name
                )));
            }
            if let Some(alias) = &item.alias {
                shown.name.clone_from(alias);
            }
            self.answer.push(shown);
            self.picked.push(picked);
        }
        Ok(())
    }

    /// Resolve the direction of a SELECT. Columns with one value do not decide
    /// it, as in Cassandra.
    fn order(&mut self) -> Result<(), Refusal> {
        if !self.statement.order.is_empty() && self.key.len() < self.table.partition {
            return Err(Refusal::invalid(
                "ORDER BY is only supported when the partition key is restricted by an EQ or an IN.",
            ));
        }
        let mut next = self.table.partition;
        for (i, direction) in self.statement.order.iter().enumerate() {
            let column = &self.table.columns[self.table.column(&direction.column)?];
            if let Some(key) = column.key {
                next = next.max(key.min(self.key.len()));
            }
            // "If you don't specify the sort order in the query statement, the
            // default ordering of the clustering column is used."
            // https://docs.aws.amazon.com/keyspaces/latest/devguide/ordering-results.html
            let back = direction
                .descending
                .is_some_and(|descending| descending != column.descending);
            if column.key != Some(next) || i > 0 && back != self.back {
                return Err(Refusal::invalid(
                    "ORDER BY follows the clustering order of the table, or its reverse for every column.",
                ));
            }
            self.back = back;
            next += 1;
        }
        Ok(())
    }

    /// Resolve the columns that a statement writes.
    fn write(&mut self, notes: &mut Notes<'_>) -> Result<(), Refusal> {
        let verb = self.statement.verb;
        let mut key = vec![None; self.table.keys];
        for set in &self.statement.sets {
            let place = self.table.column(&set.column)?;
            let column = &self.table.columns[place];
            let name = &column.name;
            let twice = match column.key {
                Some(own) => key[own].is_some(),
                None => self.writes.iter().any(|(other, _)| *other == place),
            };
            if twice {
                return Err(Refusal::invalid(format!(
                    "The column {name} is written twice."
                )));
            }
            if column.key.is_some() && verb != Verb::Insert {
                return Err(Refusal::invalid(format!(
                    "PRIMARY KEY part {name} found in SET or DELETE part"
                )));
            }
            if column.role == Role::Static || column.of.is(Scalar::Counter) {
                return Err(Refusal::invalid(format!(
                    "The simulator does not write the column {name}: it has no static columns and no counters."
                )));
            }
            if let Some(term) = &set.term {
                column.of.assign(term, name, notes)?;
            }
            match column.key {
                Some(own) => key[own] = set.term.as_ref(),
                None => self.writes.push((place, set.term.as_ref())),
            }
        }
        if verb == Verb::Insert {
            if let Some(place) = key.iter().position(Option::is_none) {
                return Err(missing(&self.table, place));
            }
            self.key = key.into_iter().flatten().collect();
        }
        let most = if self.statement.ttl.is_some() || self.table.seconds > 0 {
            MAX_COLUMNS_TTL
        } else {
            MAX_COLUMNS
        };
        if verb != Verb::Delete && self.writes.len() > most {
            return Err(Refusal::invalid(format!(
                "One statement writes at most {most} regular columns of this table."
            )));
        }
        Ok(())
    }

    /// Check what a write needs beside its columns.
    fn finish(&mut self, notes: &mut Notes<'_>) -> Result<(), Refusal> {
        let statement = self.statement;
        let table = &self.table;
        let integer = Type::scalar(Scalar::Int);
        for (name, term) in [("[limit]", &statement.limit), ("[ttl]", &statement.ttl)] {
            if let Some(term) = term {
                integer.assign(term, name, notes)?;
            }
        }
        if statement.verb == Verb::Select {
            return Ok(());
        }
        if table.stamped {
            return Err(Refusal::invalid(
                "The simulator does not write to tables with client-side timestamps.",
            ));
        }
        if statement.ttl.is_some() && !table.ttl {
            return Err(Refusal::invalid(format!(
                "Time to Live is not enabled for {}.{}: call UpdateTable with ttl ENABLED first.",
                table.keyspace, table.name
            )));
        }
        let one_row = statement.verb != Verb::Delete
            || !self.writes.is_empty()
            || statement.if_exists
            || !statement.conditions.is_empty();
        if self.key.len() < table.partition || one_row && self.key.len() < table.keys {
            return Err(missing(table, self.key.len()));
        }
        for relation in &statement.conditions {
            let place = table.column(&relation.column)?;
            let column = &table.columns[place];
            let equality = matches!(relation.operator, Operator::Equal | Operator::Unequal);
            if column.key.is_some()
                || column.role == Role::Static
                || !column.of.is_scalar() && !equality
            {
                return Err(Refusal::invalid(format!(
                    "The simulator does not support the condition on {}.",
                    column.name
                )));
            }
            column.of.assign(&relation.term, &column.name, notes)?;
            self.tests.push((place, relation));
        }
        Ok(())
    }
}
