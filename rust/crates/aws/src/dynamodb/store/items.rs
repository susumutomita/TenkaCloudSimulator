use super::super::{canonical_number, item_size};
use super::*;
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, GeneralPurposeConfig},
};
use rusqlite::types::ValueRef::Text;
use serde_json::Value;

const DECODE: GeneralPurpose = GeneralPurpose::new(
    &alphabet::STANDARD,
    GeneralPurposeConfig::new().with_decode_allow_trailing_bits(true),
);

fn component(value: &Value, kind: &str) -> Option<Vec<u8>> {
    let av = value.as_object()?;
    if av.len() != 1 {
        return None;
    }
    let raw = av.get(kind)?.as_str()?;
    if raw.is_empty() {
        return None;
    }
    let mut key = vec![*kind.as_bytes().first()?, 0];
    match kind {
        "S" => key.extend_from_slice(raw.as_bytes()),
        "N" => key.extend_from_slice(canonical_number(raw)?.as_bytes()),
        "B" => key.extend(DECODE.decode(raw.replace(['\r', '\n'], "")).ok()?),
        _ => return None,
    }
    (key.len() > 2).then_some(key)
}

impl Table {
    /// Go stores typed keys as SQLite TEXT, including arbitrary binary
    /// octets after the type and NUL. Bind as Text rather than BLOB below.
    pub(crate) fn key_for(&self, item: &Value) -> Result<(Vec<u8>, Vec<u8>)> {
        let key = |name: &str, limit: usize, label: &str| -> Result<Vec<u8>> {
            let kind = self.definitions.get(name).ok_or_else(internal)?;
            let bytes = component(&item[name], kind).ok_or_else(|| {
                invalid(&format!(
                    "Type mismatch or missing value for key attribute {name}."
                ))
            })?;
            if kind != "N" && bytes.len() - 2 > limit {
                return Err(invalid(&format!(
                    "{label} key values are limited to {limit} bytes."
                )));
            }
            Ok(bytes)
        };
        let pk = key(self.partition_key(), 2048, "Partition")?;
        let sk = match self.sort_key() {
            "" => vec![],
            name => key(name, 1024, "Sort")?,
        };
        Ok((pk, sk))
    }
}

fn parse(raw: &str) -> Result<Value> {
    serde_json::from_str(raw).map_err(|_| internal())
}

pub(crate) fn stats(tx: &Transaction<'_>, table: &Table) -> Result<(i64, i64)> {
    generation(tx, table)?;
    let mut query =
        tx.prepare("SELECT item FROM aws_dynamodb_items WHERE region=? AND table_name=?")?;
    let mut count = 0;
    let mut size = 0;
    for raw in query.query_map([&table.region, &table.name], |r| r.get::<_, String>(0))? {
        size += item_size(&parse(&raw?)?).map_err(|_| internal())?;
        count += 1;
    }
    Ok((count, size))
}
fn mode(condition: &str) -> Result<()> {
    if !matches!(condition, "" | "exists" | "not_exists") {
        return Err(invalid("Unsupported conditional mode"));
    }
    Ok(())
}
fn check_condition(
    tx: &Transaction<'_>,
    table: &Table,
    pk: &[u8],
    sk: &[u8],
    condition: &str,
) -> Result<i64> {
    let n: i64 = tx.query_row(
        "SELECT count(*) FROM aws_dynamodb_items
        WHERE region=? AND table_name=? AND pk=? AND sk=?",
        params![table.region, table.name, Text(pk), Text(sk)],
        |r| r.get(0),
    )?;
    if (condition == "exists" && n == 0) || (condition == "not_exists" && n > 0) {
        return Err(Error(
            "ConditionalCheckFailedException",
            "The conditional request failed".into(),
        ));
    }
    Ok(n)
}

pub(crate) fn put(
    tx: &Transaction<'_>,
    table: &Table,
    pk: &[u8],
    sk: &[u8],
    item_json: &str,
    condition: &str,
) -> Result<()> {
    mode(condition)?;
    generation(tx, table)?;
    let item = parse(item_json)?;
    if item_size(&item)? > 400 << 10 {
        return Err(invalid("Item exceeds the supported 400 KiB limit"));
    }
    let (actual_pk, actual_sk) = table.key_for(&item)?;
    if actual_pk != pk || actual_sk != sk {
        return Err(invalid("Stored key does not match item attributes"));
    }
    if check_condition(tx, table, pk, sk, condition)? == 0 {
        let total: i64 = tx.query_row(
            "SELECT count(*) FROM aws_dynamodb_items WHERE region=? AND table_name=?",
            [&table.region, &table.name],
            |row| row.get(0),
        )?;
        if total >= 10000 {
            return Err(Error(
                "LimitExceededException",
                "Simulator DynamoDB per-table item limit reached.".into(),
            ));
        }
    }
    exact(
        1,
        tx.execute(
            "INSERT INTO aws_dynamodb_items VALUES(?,?,?,?,?)
        ON CONFLICT(region,table_name,pk,sk) DO UPDATE SET item=excluded.item",
            params![table.region, table.name, Text(pk), Text(sk), item_json],
        )?,
    )
}

pub(crate) fn get_item(
    tx: &Transaction<'_>,
    table: &Table,
    pk: &[u8],
    sk: &[u8],
) -> Result<Option<Value>> {
    generation(tx, table)?;
    let raw: Option<String> = tx
        .query_row(
            "SELECT item FROM aws_dynamodb_items
        WHERE region=? AND table_name=? AND pk=? AND sk=?",
            params![table.region, table.name, Text(pk), Text(sk)],
            |r| r.get(0),
        )
        .optional()?;
    let Some(raw) = raw else {
        return Ok(None);
    };
    let item = parse(&raw)?;
    item_size(&item).map_err(|_| internal())?;
    let (actual_pk, actual_sk) = table.key_for(&item).map_err(|_| internal())?;
    if actual_pk != pk || actual_sk != sk {
        return Err(internal());
    }
    Ok(Some(item))
}

pub(crate) fn delete_item(
    tx: &Transaction<'_>,
    table: &Table,
    pk: &[u8],
    sk: &[u8],
    condition: &str,
) -> Result<()> {
    mode(condition)?;
    generation(tx, table)?;
    let n = check_condition(tx, table, pk, sk, condition)?;
    exact(
        n,
        tx.execute(
            "DELETE FROM aws_dynamodb_items WHERE region=? AND table_name=? AND pk=? AND sk=?",
            params![table.region, table.name, Text(pk), Text(sk)],
        )?,
    )
}
