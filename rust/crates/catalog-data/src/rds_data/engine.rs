//! What a statement does to the rows of one table, without the database.
use super::{
    MAX_TEXT,
    parse::{Column, Expr, Predicate, Test, Value},
    sql_error,
};
use std::{
    cmp::Ordering,
    collections::{BTreeMap, HashSet},
};
use tenka_sim_aws_catalog::value::Failure;

type Result<T> = std::result::Result<T, Failure>;

// Limits of the simulator. None of them is an AWS quota.
pub const MAX_TABLES: i64 = 32;
const MAX_COLUMNS: usize = 32;
const MAX_ROWS: usize = 1000;

#[derive(Debug, Clone, PartialEq)]
pub struct Record {
    pub id: i64,
    pub values: Vec<Value>,
}

pub struct Table<'a> {
    pub name: &'a str,
    pub columns: Vec<Column>,
    pub next: i64,
    pub rows: Vec<Record>,
}

/// The parameters of the request by their names in lower case.
pub type Parameters = BTreeMap<String, Value>;

/// Go changes the case of each character by itself.
pub fn lower(name: &str) -> String {
    name.chars()
        .map(|c| c.to_lowercase().next().unwrap_or(c))
        .collect()
}

fn resolve(parameters: &Parameters, expr: &Expr) -> Result<Value> {
    match expr {
        Expr::Value(value) => Ok(value.clone()),
        Expr::Parameter(name) => parameters
            .get(&lower(name))
            .cloned()
            .ok_or_else(|| sql_error(format!("No value specified for parameter {name}"))),
    }
}

fn type_name(value: &Value) -> &'static str {
    match value {
        Value::Null => "NULL",
        Value::Integer(_) => "BIGINT",
        Value::Text(_) => "TEXT",
        Value::Bool(_) => "BOOLEAN",
    }
}

/// Whether a column can hold a value.
fn fit(column: &Column, value: &Value) -> Result<()> {
    let name = &column.name;
    let error = match (value, column.kind.as_str()) {
        (Value::Null, _) if column.not_null => {
            format!("null value in column {name} violates not-null constraint")
        }
        (Value::Null, _) | (Value::Integer(_), "BIGINT") | (Value::Bool(_), "BOOLEAN") => {
            return Ok(());
        }
        (Value::Text(text), "TEXT" | "VARCHAR") => {
            if text.len() > MAX_TEXT {
                format!("value for column {name} is longer than {MAX_TEXT} bytes")
            } else if column.size > 0 && text.chars().count() > column.size {
                format!("value too long for type varchar({})", column.size)
            } else {
                return Ok(());
            }
        }
        (_, kind) => format!(
            "column {name} is of type {kind} but the value is of type {}",
            type_name(value)
        ),
    };
    Err(sql_error(error))
}

/// The order of two values of one type that are not NULL.
fn compare(a: &Value, b: &Value) -> Ordering {
    match (a, b) {
        (Value::Integer(a), Value::Integer(b)) => a.cmp(b),
        (Value::Text(a), Value::Text(b)) => a.cmp(b),
        (Value::Bool(a), Value::Bool(b)) => a.cmp(b),
        _ => Ordering::Equal,
    }
}

/// Refuse a table with too many columns, one name twice or two keys.
pub fn check_columns(table: &str, columns: &[Column]) -> Result<()> {
    if columns.len() > MAX_COLUMNS {
        return Err(sql_error(format!(
            "tables can have at most {MAX_COLUMNS} columns"
        )));
    }
    let mut names = HashSet::new();
    if let Some(twice) = columns.iter().find(|column| !names.insert(&column.name)) {
        return Err(sql_error(format!(
            "column {} specified more than once",
            twice.name
        )));
    }
    if columns.iter().filter(|column| column.primary).count() > 1 {
        return Err(sql_error(format!(
            "multiple primary keys for table {table} are not allowed"
        )));
    }
    Ok(())
}

/// A predicate with its column found and its parameter filled in.
struct Filter<'a>(Vec<(usize, &'a Test, Value)>);

impl Filter<'_> {
    fn keeps(&self, values: &[Value]) -> bool {
        self.0.iter().all(|(index, test, wanted)| {
            let value = &values[*index];
            match test {
                Test::IsNull => *value == Value::Null,
                Test::IsNotNull => *value != Value::Null,
                Test::Compare(comparison, _) => {
                    *value != Value::Null
                        && *wanted != Value::Null
                        && comparison.holds(compare(value, wanted))
                }
            }
        })
    }
}

impl Table<'_> {
    fn index(&self, name: &str) -> Option<usize> {
        self.columns.iter().position(|column| column.name == name)
    }
    fn known(&self, name: &str) -> Result<usize> {
        self.index(name)
            .ok_or_else(|| sql_error(format!("column {name} does not exist")))
    }
    /// The column that a statement writes.
    fn target(&self, name: &str) -> Result<usize> {
        self.index(name).ok_or_else(|| {
            sql_error(format!(
                "column {name} of table {} does not exist",
                self.name
            ))
        })
    }

    fn filter<'p>(
        &self,
        predicates: &'p [Predicate],
        parameters: &Parameters,
    ) -> Result<Filter<'p>> {
        let mut checks = Vec::new();
        for Predicate { column, test } in predicates {
            let index = self.known(column)?;
            let mut wanted = Value::Null;
            if let Test::Compare(comparison, expr) = test {
                wanted = resolve(parameters, expr)?;
                let kind = self.columns[index].kind.as_str();
                let symbol = comparison.symbol();
                let given = type_name(&wanted);
                if wanted != Value::Null {
                    if given != if kind == "VARCHAR" { "TEXT" } else { kind } {
                        return Err(sql_error(format!(
                            "operator does not exist: {kind} {symbol} {given}"
                        )));
                    }
                    if kind == "BOOLEAN" && !matches!(symbol, "=" | "<>") {
                        return Err(sql_error(format!(
                            "operator does not exist: BOOLEAN {symbol} BOOLEAN"
                        )));
                    }
                }
            }
            checks.push((index, test, wanted));
        }
        Ok(Filter(checks))
    }

    /// Refuse two rows with one primary key.
    fn unique<'r>(&self, rows: impl Iterator<Item = &'r Record>) -> Result<()> {
        let Some(key) = self.columns.iter().position(|column| column.primary) else {
            return Ok(());
        };
        let mut seen = HashSet::new();
        for row in rows {
            let value = &row.values[key];
            if !seen.insert((type_name(value), printed(value))) {
                return Err(sql_error(format!(
                    "duplicate key value violates unique constraint on column {}",
                    self.columns[key].name
                )));
            }
        }
        Ok(())
    }

    /// The rows that an INSERT adds.
    pub fn insert(
        &self,
        names: Option<&[String]>,
        tuples: &[Vec<Expr>],
        parameters: &Parameters,
    ) -> Result<Vec<Record>> {
        let mut targets = Vec::new();
        match names {
            None => targets.extend(0..self.columns.len()),
            Some(names) => {
                for name in names {
                    let index = self.target(name)?;
                    if targets.contains(&index) {
                        return Err(sql_error(format!("column {name} specified more than once")));
                    }
                    targets.push(index);
                }
            }
        }
        if self.rows.len() + tuples.len() > MAX_ROWS {
            return Err(sql_error(format!(
                "a table holds at most {MAX_ROWS} rows in the simulator"
            )));
        }
        let mut added = Vec::new();
        for (offset, tuple) in (0i64..).zip(tuples) {
            if tuple.len() != targets.len() {
                return Err(sql_error(format!(
                    "INSERT has {} target columns but {} expressions",
                    targets.len(),
                    tuple.len()
                )));
            }
            let mut values = vec![Value::Null; self.columns.len()];
            for (index, expr) in targets.iter().zip(tuple) {
                values[*index] = resolve(parameters, expr)?;
            }
            for (column, value) in self.columns.iter().zip(&values) {
                fit(column, value)?;
            }
            added.push(Record {
                id: self.next.wrapping_add(offset),
                values,
            });
        }
        self.unique(self.rows.iter().chain(&added))?;
        Ok(added)
    }

    /// The rows that an UPDATE changes, as they are afterwards.
    pub fn update(
        &self,
        sets: &[(String, Expr)],
        predicates: &[Predicate],
        parameters: &Parameters,
    ) -> Result<Vec<Record>> {
        let filter = self.filter(predicates, parameters)?;
        let mut assigned: Vec<(usize, Value)> = Vec::new();
        for (name, expr) in sets {
            let index = self.target(name)?;
            if assigned.iter().any(|(other, _)| *other == index) {
                return Err(sql_error(format!(
                    "multiple assignments to same column {name}"
                )));
            }
            let value = resolve(parameters, expr)?;
            fit(&self.columns[index], &value)?;
            assigned.push((index, value));
        }
        let mut rows = self.rows.clone();
        let mut changed = Vec::new();
        for row in &mut rows {
            if filter.keeps(&row.values) {
                for (index, value) in &assigned {
                    row.values[*index] = value.clone();
                }
                changed.push(row.clone());
            }
        }
        self.unique(rows.iter())?;
        Ok(changed)
    }

    /// The identifiers of the rows that a DELETE removes.
    pub fn delete(&self, predicates: &[Predicate], parameters: &Parameters) -> Result<Vec<i64>> {
        let filter = self.filter(predicates, parameters)?;
        Ok(self
            .rows
            .iter()
            .filter(|row| filter.keeps(&row.values))
            .map(|row| row.id)
            .collect())
    }

    /// The columns and the rows of a SELECT. MySQL sorts NULL before every
    /// value and PostgreSQL after them.
    pub fn select(
        &self,
        names: Option<&[String]>,
        predicates: &[Predicate],
        order: &[(String, bool)],
        limit: Option<i64>,
        parameters: &Parameters,
        nulls_first: bool,
    ) -> Result<Selection> {
        let indexes = match names {
            None => (0..self.columns.len()).collect(),
            Some(names) => names
                .iter()
                .map(|name| self.known(name))
                .collect::<Result<Vec<_>>>()?,
        };
        let filter = self.filter(predicates, parameters)?;
        let order = order
            .iter()
            .map(|(name, descending)| Ok((self.known(name)?, *descending)))
            .collect::<Result<Vec<_>>>()?;
        let mut rows = self
            .rows
            .iter()
            .filter(|row| filter.keeps(&row.values))
            .collect::<Vec<_>>();
        let sorted = |a: &Value, b: &Value| match (*a == Value::Null, *b == Value::Null) {
            (true, true) => Ordering::Equal,
            (true, false) if nulls_first => Ordering::Less,
            (true, false) => Ordering::Greater,
            (false, true) if nulls_first => Ordering::Greater,
            (false, true) => Ordering::Less,
            (false, false) => compare(a, b),
        };
        rows.sort_by(|a, b| {
            order
                .iter()
                .map(|&(index, descending)| {
                    let order = sorted(&a.values[index], &b.values[index]);
                    if descending { order.reverse() } else { order }
                })
                .find(|order| order.is_ne())
                .unwrap_or(Ordering::Equal)
        });
        if let Some(limit) = limit.and_then(|limit| usize::try_from(limit).ok()) {
            rows.truncate(limit);
        }
        Ok(Selection {
            columns: indexes.iter().map(|&i| self.columns[i].clone()).collect(),
            rows: rows
                .iter()
                .map(|row| indexes.iter().map(|&i| row.values[i].clone()).collect())
                .collect(),
        })
    }
}

fn printed(value: &Value) -> String {
    match value {
        Value::Null => String::new(),
        Value::Integer(n) => n.to_string(),
        Value::Text(text) => text.clone(),
        Value::Bool(value) => value.to_string(),
    }
}

pub struct Selection {
    pub columns: Vec<Column>,
    pub rows: Vec<Vec<Value>>,
}
