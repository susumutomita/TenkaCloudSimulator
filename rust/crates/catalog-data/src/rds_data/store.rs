//! The tables and rows of one DB cluster. `cluster` is the sequence of its
//! catalog row; the snapshots of the rds service copy the same two tables.
use super::{
    engine::{self, MAX_TABLES, Parameters, Record, Selection, Table},
    parse::{Column, Statement, Value},
    sql_error,
};
use rusqlite::{OptionalExtension, Transaction, params};
use tenka_sim_aws_catalog::{
    raw::{Raw, encode},
    references::Result,
    store::Error,
    value::Failure,
};

/// The row data of one DB cluster, in bytes.
const MAX_DATA: i64 = 8 << 20;

pub struct Session<'a, 'd> {
    pub tx: &'a Transaction<'d>,
    pub cluster: i64,
    pub parameters: Parameters,
    pub nulls_first: bool,
}

pub enum Outcome {
    Changed(i64),
    Selected(String, Selection),
}

pub fn raw(value: &Value) -> Raw {
    match value {
        Value::Null => Raw::Null,
        Value::Integer(n) => Raw::Number(n.to_string()),
        Value::Text(text) => Raw::String(text.clone()),
        Value::Bool(value) => Raw::Bool(*value),
    }
}

fn encoded(values: &[Value]) -> Result<String> {
    let data = encode(&Raw::Array(values.iter().map(raw).collect())).map_err(Failure::from)?;
    String::from_utf8(data).map_err(|_| Error::Invalid("Aurora SQL row").into())
}

fn decoded(data: &str, columns: usize) -> Option<Vec<Value>> {
    let values = serde_json::from_str::<Vec<serde_json::Value>>(data).ok()?;
    (values.len() == columns).then_some(())?;
    values
        .into_iter()
        .map(|value| match value {
            serde_json::Value::Null => Some(Value::Null),
            serde_json::Value::Bool(value) => Some(Value::Bool(value)),
            serde_json::Value::String(text) => Some(Value::Text(text)),
            serde_json::Value::Number(n) => n.as_i64().map(Value::Integer),
            _ => None,
        })
        .collect()
}

fn missing(table: &str) -> Failure {
    sql_error(format!("table {table} does not exist"))
}

impl Session<'_, '_> {
    fn table<'n>(&self, name: &'n str) -> Result<Table<'n>> {
        let (columns, next): (String, i64) = self
            .tx
            .query_row(
                "SELECT columns, next_id FROM aws_aurora_sql_tables WHERE cluster_seq=? AND name=?",
                params![self.cluster, name],
                |row| Ok((row.get(0)?, row.get(1)?)),
            )
            .optional()
            .map_err(Error::from)?
            .ok_or_else(|| missing(name))?;
        let columns = serde_json::from_str::<Vec<Column>>(&columns)
            .ok()
            .filter(|columns| !columns.is_empty())
            .ok_or(Error::Invalid(
                "stored Aurora SQL table has unreadable columns",
            ))?;
        let mut statement = self
            .tx
            .prepare(
                "SELECT id, data FROM aws_aurora_sql_rows WHERE cluster_seq=? AND name=? ORDER BY id",
            )
            .map_err(Error::from)?;
        let mut found = statement
            .query(params![self.cluster, name])
            .map_err(Error::from)?;
        let mut rows = Vec::new();
        while let Some(row) = found.next().map_err(Error::from)? {
            let data: String = row.get(1).map_err(Error::from)?;
            rows.push(Record {
                id: row.get(0).map_err(Error::from)?,
                values: decoded(&data, columns.len())
                    .ok_or(Error::Invalid("stored Aurora SQL row is unreadable"))?,
            });
        }
        Ok(Table {
            name,
            columns,
            next,
            rows,
        })
    }

    fn create(&self, table: &str, columns: &[Column]) -> Result<()> {
        engine::check_columns(table, columns)?;
        let (count, exists): (i64, bool) = self
            .tx
            .query_row(
                "SELECT count(*), coalesce(max(name=?2), 0) FROM aws_aurora_sql_tables WHERE cluster_seq=?1",
                params![self.cluster, table],
                |row| Ok((row.get(0)?, row.get(1)?)),
            )
            .map_err(Error::from)?;
        if exists {
            return Err(sql_error(format!("table {table} already exists")).into());
        }
        if count >= MAX_TABLES {
            return Err(sql_error(format!(
                "a DB cluster holds at most {MAX_TABLES} tables in the simulator"
            ))
            .into());
        }
        let columns =
            serde_json::to_string(columns).map_err(|_| Error::Invalid("Aurora SQL columns"))?;
        self.tx
            .execute(
                "INSERT INTO aws_aurora_sql_tables(cluster_seq, name, columns, next_id) VALUES(?,?,?,1)",
                params![self.cluster, table, columns],
            )
            .map_err(Error::from)?;
        Ok(())
    }

    fn drop_table(&self, table: &str, if_exists: bool) -> Result<()> {
        let dropped = self
            .tx
            .execute(
                "DELETE FROM aws_aurora_sql_tables WHERE cluster_seq=? AND name=?",
                params![self.cluster, table],
            )
            .map_err(Error::from)?;
        if dropped == 0 && !if_exists {
            return Err(missing(table).into());
        }
        Ok(())
    }

    fn add(&self, table: &Table<'_>, added: &[Record]) -> Result<()> {
        for row in added {
            self.tx
                .execute(
                    "INSERT INTO aws_aurora_sql_rows(cluster_seq, name, id, data) VALUES(?,?,?,?)",
                    params![self.cluster, table.name, row.id, encoded(&row.values)?],
                )
                .map_err(Error::from)?;
        }
        self.tx
            .execute(
                "UPDATE aws_aurora_sql_tables SET next_id=? WHERE cluster_seq=? AND name=?",
                params![
                    table.next.wrapping_add(added.len() as i64),
                    self.cluster,
                    table.name
                ],
            )
            .map_err(Error::from)?;
        self.budget()
    }

    fn change(&self, table: &Table<'_>, changed: &[Record]) -> Result<()> {
        for row in changed {
            self.tx
                .execute(
                    "UPDATE aws_aurora_sql_rows SET data=? WHERE cluster_seq=? AND name=? AND id=?",
                    params![encoded(&row.values)?, self.cluster, table.name, row.id],
                )
                .map_err(Error::from)?;
        }
        self.budget()
    }

    fn remove(&self, table: &str, rows: &[i64]) -> Result<()> {
        for id in rows {
            self.tx
                .execute(
                    "DELETE FROM aws_aurora_sql_rows WHERE cluster_seq=? AND name=? AND id=?",
                    params![self.cluster, table, id],
                )
                .map_err(Error::from)?;
        }
        Ok(())
    }

    fn budget(&self) -> Result<()> {
        let total: i64 = self
            .tx
            .query_row(
                "SELECT coalesce(sum(length(CAST(data AS BLOB))), 0) FROM aws_aurora_sql_rows WHERE cluster_seq=?",
                [self.cluster],
                |row| row.get(0),
            )
            .map_err(Error::from)?;
        if total > MAX_DATA {
            return Err(sql_error(format!(
                "the simulator keeps at most {MAX_DATA} bytes of row data per DB cluster"
            ))
            .into());
        }
        Ok(())
    }

    pub fn run(&self, statement: Statement) -> Result<Outcome> {
        let changed = match statement {
            Statement::Create { table, columns } => {
                self.create(&table, &columns)?;
                0
            }
            Statement::Drop { table, if_exists } => {
                self.drop_table(&table, if_exists)?;
                0
            }
            Statement::Insert {
                table,
                columns,
                rows,
            } => {
                let table = self.table(&table)?;
                let added = table.insert(columns.as_deref(), &rows, &self.parameters)?;
                self.add(&table, &added)?;
                added.len()
            }
            Statement::Select {
                table,
                columns,
                filter,
                order,
                limit,
            } => {
                let selection = self.table(&table)?.select(
                    columns.as_deref(),
                    &filter,
                    &order,
                    limit,
                    &self.parameters,
                    self.nulls_first,
                )?;
                return Ok(Outcome::Selected(table, selection));
            }
            Statement::Update {
                table,
                sets,
                filter,
            } => {
                let table = self.table(&table)?;
                let changed = table.update(&sets, &filter, &self.parameters)?;
                self.change(&table, &changed)?;
                changed.len()
            }
            Statement::Delete { table, filter } => {
                let rows = self.table(&table)?.delete(&filter, &self.parameters)?;
                self.remove(&table, &rows)?;
                rows.len()
            }
        };
        Ok(Outcome::Changed(changed as i64))
    }
}
