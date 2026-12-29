//! Read every table only after shutdown, including empty tables, duplicate
//! rows and sqlite_sequence. Preserve SQLite storage classes and REAL bits.
use std::fs::File;
use std::io::{BufWriter, Write};
use std::path::Path;

use anyhow::Result;
use rusqlite::{Connection, OpenFlags, types::ValueRef};
use serde::Serialize;
use serde_json::json;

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

fn cell(value: ValueRef, sensitive: bool) -> Result<Cell> {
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
        ValueRef::Text(t) => Cell::Text(data(t)?),
        ValueRef::Blob(b) => Cell::Blob(data(b)?),
    })
}

pub(super) fn snapshot(path: &Path, out: &Path) -> Result<()> {
    let db = Connection::open_with_flags(path, OpenFlags::SQLITE_OPEN_READ_ONLY)?;
    let mut writer = BufWriter::new(File::create_new(out)?);
    let mut tables =
        db.prepare("SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")?;
    for table in tables.query_map([], |r| r.get::<_, String>(0))? {
        let table = table?;
        let escaped = table.replace('"', "\"\"");
        let mut query = db.prepare(&format!("SELECT * FROM \"{escaped}\""))?;
        let columns: Vec<_> = query.column_names().collect();
        let sensitive: Vec<_> = columns.iter().map(|c| redact::column(&table, c)).collect();
        writeln!(writer, "{}", json!({"table":table, "columns":columns}))?;
        let mut rows = query.query([])?;
        while let Some(row) = rows.next()? {
            let values = sensitive
                .iter()
                .enumerate()
                .map(|(i, s)| cell(row.get_ref(i)?, *s))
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
