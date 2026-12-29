//! Native DynamoDB snapshots. Validate table generation in the same
//! transaction that checks conditions and mutates the table or item.
mod items;
#[cfg(test)]
mod tests;
pub(crate) use items::*;

use super::{Error, Result, internal, invalid};
use crate::parameters::wire::encode;
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use tenka_sim_core::{Host, id::random_hex};

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Table {
    pub region: String,
    pub name: String,
    #[serde(rename = "TableID")]
    pub table_id: String,
    pub key_schema: Vec<KeyElement>,
    pub definitions: BTreeMap<String, String>,
    pub billing_mode: String,
    pub read_units: i64,
    pub write_units: i64,
    pub created: f64,
}
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct KeyElement {
    #[serde(alias = "attributeName")]
    pub attribute_name: String,
    #[serde(alias = "keyType")]
    pub key_type: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Schema {
    #[serde(alias = "Definitions")]
    definitions: BTreeMap<String, String>,
    #[serde(alias = "KeySchema")]
    key_schema: Vec<KeyElement>,
}

impl Table {
    fn key_name(&self, kind: &str) -> &str {
        self.key_schema
            .iter()
            .find(|k| k.key_type == kind)
            .map_or("", |k| &k.attribute_name)
    }
    pub(crate) fn partition_key(&self) -> &str {
        self.key_name("HASH")
    }
    pub(crate) fn sort_key(&self) -> &str {
        self.key_name("RANGE")
    }
    fn validate(&self) -> Result<()> {
        if self.table_id.len() != 32
            || !self.table_id.bytes().all(|b| b.is_ascii_hexdigit())
            || !(1..=2).contains(&self.key_schema.len())
            || self.definitions.len() != self.key_schema.len()
            || self.partition_key().is_empty()
            || self.partition_key() == self.sort_key()
            || (self.key_schema.len() == 2 && self.sort_key().is_empty())
        {
            return Err(internal());
        }
        for k in &self.key_schema {
            if !matches!(
                self.definitions.get(&k.attribute_name).map(String::as_str),
                Some("S" | "N" | "B")
            ) {
                return Err(internal());
            }
        }
        Ok(())
    }
}

pub(crate) fn check(db: &Connection) -> Result<()> {
    if db
        .query_row(
            "SELECT 1 FROM aws_dynamodb_items i LEFT JOIN aws_dynamodb_tables t
        ON t.region=i.region AND t.name=i.table_name WHERE t.name IS NULL LIMIT 1",
            [],
            |_| Ok(()),
        )
        .optional()?
        .is_some()
    {
        return Err(Error("InternalServerError","DynamoDB state contains orphaned items; refusing startup without modifying existing data".into()));
    }
    Ok(())
}

fn exact(expected: i64, written: usize) -> Result<()> {
    if written as i64 != expected {
        return Err(internal());
    }
    Ok(())
}

pub(crate) fn create(tx: &Transaction<'_>, host: &dyn Host, mut table: Table) -> Result<Table> {
    if tx
        .query_row(
            "SELECT name FROM aws_dynamodb_tables WHERE region=? AND name=?",
            [&table.region, &table.name],
            |r| r.get::<_, String>(0),
        )
        .optional()?
        .is_some()
    {
        return Err(Error(
            "ResourceInUseException",
            format!("Table already exists: {}", table.name),
        ));
    }
    if tx.query_row("SELECT count(*) FROM aws_dynamodb_tables", [], |r| {
        r.get::<_, i64>(0)
    })? >= 100
    {
        return Err(Error(
            "LimitExceededException",
            "Simulator DynamoDB table limit reached.".into(),
        ));
    }
    table.table_id = random_hex::<16>(host).map_err(|_| internal())?;
    table.created = host.unix_millis() as f64 / 1000.;
    table.validate()?;
    let schema =
        encode(&serde_json::json!({"definitions":table.definitions,"keySchema":table.key_schema}));
    exact(
        1,
        tx.execute(
            "INSERT INTO aws_dynamodb_tables VALUES(?,?,?,?,?,?,?,?)",
            params![
                table.region,
                table.name,
                table.table_id,
                schema,
                table.billing_mode,
                table.read_units,
                table.write_units,
                table.created
            ],
        )?,
    )?;
    Ok(table)
}
pub(crate) fn get(db: &Connection, region: &str, name: &str) -> Result<Table> {
    let (mut table, raw) = db
        .query_row(
            "SELECT name,table_id,schema,billing,read_units,write_units,created
        FROM aws_dynamodb_tables WHERE region=? AND name=?",
            [region, name],
            |row| {
                Ok((
                    Table {
                        region: region.into(),
                        name: row.get(0)?,
                        table_id: row.get(1)?,
                        billing_mode: row.get(3)?,
                        read_units: row.get(4)?,
                        write_units: row.get(5)?,
                        created: row.get(6)?,
                        ..Default::default()
                    },
                    row.get::<_, String>(2)?,
                ))
            },
        )
        .optional()?
        .ok_or_else(|| {
            Error(
                "ResourceNotFoundException",
                "Cannot do operations on a non-existent table".into(),
            )
        })?;
    let schema: Schema = serde_json::from_str(&raw).map_err(|_| internal())?;
    table.key_schema = schema.key_schema;
    table.definitions = schema.definitions;
    table.validate()?;
    Ok(table)
}
fn generation(tx: &Transaction<'_>, table: &Table) -> Result<()> {
    let current = get(tx, &table.region, &table.name)?;
    if current.table_id != table.table_id {
        return Err(Error(
            "ResourceNotFoundException",
            "The table generation no longer exists".into(),
        ));
    }
    if current.key_schema != table.key_schema || current.definitions != table.definitions {
        return Err(internal());
    }
    Ok(())
}
pub(crate) fn list(
    db: &Connection,
    region: &str,
    start_after: &str,
    limit: i64,
) -> Result<(Vec<String>, String)> {
    let mut query =
        db.prepare("SELECT name FROM aws_dynamodb_tables WHERE region=? ORDER BY name")?;
    let mut names = Vec::new();
    for row in query.query_map([region], |r| r.get::<_, String>(0))? {
        let name = row?;
        if name.as_str() > start_after {
            names.push(name);
        }
    }
    let mut last = String::new();
    if limit > 0 && (names.len() as i64) > limit {
        names.truncate(limit as usize);
        last = names.last().cloned().unwrap_or_default();
    }
    Ok((names, last))
}
pub(crate) fn delete(tx: &Transaction<'_>, table: &Table) -> Result<()> {
    generation(tx, table)?;
    let scope = [&table.region, &table.name];
    let count = tx.query_row(
        "SELECT count(*) FROM aws_dynamodb_items WHERE region=? AND table_name=?",
        scope,
        |r| r.get(0),
    )?;
    exact(
        count,
        tx.execute(
            "DELETE FROM aws_dynamodb_items WHERE region=? AND table_name=?",
            scope,
        )?,
    )?;
    exact(
        1,
        tx.execute(
            "DELETE FROM aws_dynamodb_tables WHERE region=? AND name=? AND table_id=?",
            [&table.region, &table.name, &table.table_id],
        )?,
    )
}
