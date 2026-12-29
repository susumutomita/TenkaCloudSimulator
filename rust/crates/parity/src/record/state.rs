//! Read every table only after shutdown, including empty tables, duplicate
//! rows and sqlite_sequence. Preserve SQLite storage classes and REAL bits.
use std::collections::BTreeMap;
use std::fs::File;
use std::io::{BufWriter, Write};
use std::path::Path;
use std::sync::LazyLock;

use anyhow::Result;
use regex::{Captures, Regex};
use rusqlite::{Connection, OpenFlags, types::ValueRef};
use serde::Serialize;
use serde_json::json;
use sha2::{Digest, Sha256};

use super::redact::{self, Bytes};

#[derive(Serialize)]
#[serde(rename_all = "lowercase")]
enum Cell {
    Null,
    Integer(i64),
    Real(u64),
    Text(Bytes),
    Blob(Bytes),
}

// AccessKeyId is also stored as ResourceName in the CloudTrail resource
// array. Keep the exact order, whitespace and all unrelated values intact.
static IAM_RESOURCE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r#"("ResourceType":"AWS::IAM::AccessKey","ResourceName":")(SIMK[A-F0-9]{16})""#)
        .unwrap()
});

fn cell(value: ValueRef, sensitive: bool, resources: bool) -> Result<Cell> {
    let data = |b: &[u8]| {
        if sensitive {
            Ok(Bytes::Text(redact::marker(b)))
        } else {
            redact::Payload::Ordinary.clean(b)
        }
    };
    Ok(match value {
        ValueRef::Null => Cell::Null,
        ValueRef::Integer(i) => Cell::Integer(i),
        ValueRef::Real(f) => Cell::Real(f.to_bits()),
        ValueRef::Text(t) if resources => Cell::Text(match data(t)? {
            Bytes::Text(text) => Bytes::Text(
                IAM_RESOURCE
                    .replace_all(&text, |c: &Captures| {
                        format!(r#"{}{}""#, &c[1], redact::marker(c[2].as_bytes()))
                    })
                    .into_owned(),
            ),
            binary => binary,
        }),
        ValueRef::Text(t) => Cell::Text(data(t)?),
        ValueRef::Blob(b) => Cell::Blob(data(b)?),
    })
}

// Hash the exact schema objects in a stable order. SQL literals never leave
// the database. A NULL definition (auto-index) differs from an empty string.
fn definitions(db: &Connection) -> Result<BTreeMap<String, Sha256>> {
    let mut result = BTreeMap::new();
    let mut statement = db.prepare(
        "SELECT tbl_name, type, name, sql FROM sqlite_master ORDER BY tbl_name, type, name",
    )?;
    let mut rows = statement.query([])?;
    while let Some(row) = rows.next()? {
        let table: String = row.get(0)?;
        let kind: String = row.get(1)?;
        let name: String = row.get(2)?;
        let sql: Option<String> = row.get(3)?;
        result
            .entry(table)
            .or_insert_with(Sha256::new)
            .update(serde_json::to_vec(&(kind, name, sql))?);
    }
    Ok(result)
}

pub(super) fn snapshot(path: &Path, out: &Path) -> Result<()> {
    let db = Connection::open_with_flags(path, OpenFlags::SQLITE_OPEN_READ_ONLY)?;
    let mut ddl = definitions(&db)?;
    let mut writer = BufWriter::new(File::create_new(out)?);
    let mut tables =
        db.prepare("SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")?;
    for table in tables.query_map([], |r| r.get::<_, String>(0))? {
        let table = table?;
        let escaped = table.replace('"', "\"\"");
        let mut query = db.prepare(&format!("SELECT * FROM \"{escaped}\""))?;
        let columns: Vec<_> = query.column_names().collect();
        let sensitive: Vec<_> = columns.iter().map(|c| redact::column(&table, c)).collect();
        let resources = columns
            .iter()
            .position(|c| table == "aws_cloudtrail_events" && *c == "resources");
        let digest = ddl
            .remove(&table)
            .ok_or_else(|| anyhow::anyhow!("missing table definition"))?;
        writeln!(
            writer,
            "{}",
            json!({"table":table, "columns":columns,
            "schema_sha256":format!("{:x}", digest.finalize())})
        )?;
        let mut rows = query.query([])?;
        while let Some(row) = rows.next()? {
            let values = sensitive
                .iter()
                .enumerate()
                .map(|(i, s)| cell(row.get_ref(i)?, *s, resources == Some(i)))
                .collect::<Result<Vec<_>>>()?;
            serde_json::to_writer(&mut writer, &values)?;
            writeln!(writer)?;
        }
    }
    writer.flush()?;
    Ok(())
}

#[test]
fn sqlite_keeps_binary_and_duplicate_rows_but_masks_key_material() -> Result<()> {
    let dir = tempfile::tempdir()?;
    let path = dir.path().join("db");
    let out = dir.path().join("snapshot");
    let db = Connection::open(&path)?;
    db.execute_batch(
        r#"CREATE TABLE "empty""table"(id);
        CREATE TABLE data(id, n, ratio, label, body, pkcs8);
        INSERT INTO data VALUES(NULL, 1, 1.0, '1', X'FF00', 'synthetic-private');
        INSERT INTO data SELECT * FROM data;"#,
    )?;
    drop(db);
    snapshot(&path, &out)?;
    let rows = std::fs::read_to_string(&out)?;
    assert!(!rows.contains("synthetic-private"));
    let lines = rows
        .lines()
        .map(serde_json::from_str)
        .collect::<serde_json::Result<Vec<serde_json::Value>>>()?;
    assert_eq!(lines.len(), 4);
    assert_eq!(lines[3]["table"], "empty\"table");
    assert_eq!(lines[1], lines[2]);
    assert_eq!(
        lines[1],
        json!(["null",{"integer":1},{"real":1.0f64.to_bits()},{"text":"1"},
        {"blob":{"base64":"/wA="}},{"text":redact::marker(b"synthetic-private")}])
    );
    Ok(())
}

#[test]
fn cloudtrail_binds_only_the_iam_access_key_resource_name() -> Result<()> {
    let input = r#"[{"ResourceType":"AWS::IAM::User","ResourceName":"SIMK0123456789ABCDEF"},{"ResourceType":"AWS::IAM::AccessKey","ResourceName":"SIMK0123456789ABCDEF"}]"#;
    let Cell::Text(Bytes::Text(actual)) = cell(ValueRef::Text(input.as_bytes()), false, true)?
    else {
        panic!("expected resource text")
    };
    let expected = input.replace(
        r#""AWS::IAM::AccessKey","ResourceName":"SIMK0123456789ABCDEF""#,
        &format!(
            r#""AWS::IAM::AccessKey","ResourceName":"{}""#,
            redact::marker(b"SIMK0123456789ABCDEF")
        ),
    );
    assert_eq!(actual, expected);
    Ok(())
}

#[test]
fn matching_column_names_do_not_certify_constraints_indexes_or_triggers() -> Result<()> {
    let db = Connection::open_in_memory()?;
    let mut digests = std::collections::BTreeSet::new();
    for sql in [
        "CREATE TABLE sample(n INTEGER)",
        "DROP TABLE sample; CREATE TABLE sample(n INTEGER CHECK(n > 0))",
        "CREATE UNIQUE INDEX by_n ON sample(n)",
        "CREATE TRIGGER observe AFTER INSERT ON sample BEGIN SELECT 1; END",
    ] {
        db.execute_batch(sql)?;
        let digest = definitions(&db)?.remove("sample").unwrap().finalize();
        assert!(digests.insert(digest));
    }
    Ok(())
}
