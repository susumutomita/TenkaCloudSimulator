//! Compare the complete typed row stream, including sqlite_sequence, NULLs,
//! duplicates, and tables with no rows. Never use SQL from the recording.
use std::fs::File;
use std::io::{BufRead, BufReader};
use std::path::Path;

use anyhow::{Context, Result, ensure};
use base64::prelude::*;
use serde::Deserialize;
use serde_json::Value;

use super::Check;

#[derive(Deserialize, PartialEq)]
struct Table {
    table: String,
    columns: Vec<String>,
    schema_sha256: Option<String>,
}

struct Contents {
    schema: Table,
    rows: Vec<Vec<Value>>,
}

fn read(path: &Path) -> Result<Vec<Contents>> {
    let mut tables: Vec<Contents> = Vec::new();
    for line in BufReader::new(File::open(path)?).lines() {
        let line = line?;
        if line.starts_with('{') {
            tables.push(Contents {
                schema: serde_json::from_str(&line)?,
                rows: vec![],
            });
        } else {
            let table = tables.last_mut().context("row before table")?;
            let row: Vec<Value> = serde_json::from_str(&line)?;
            ensure!(row.len() == table.schema.columns.len(), "invalid row width");
            table.rows.push(row);
        }
    }
    ensure!(!tables.is_empty(), "no tables");
    Ok(tables)
}

pub(super) fn compare(left: &Path, right: &Path, op: &str, check: &mut Check) -> Result<()> {
    let left = read(left)?;
    let right = read(right)?;
    if left.len() != right.len() {
        check.diff(&format!("{op}/sqlite/table-count"))
    }
    for (mut a, mut b) in left.into_iter().zip(right) {
        let t = &a.schema;
        let path = format!("{op}/sqlite/{}", t.table);
        if t.table != b.schema.table
            || t.columns != b.schema.columns
            || (t.schema_sha256.is_some() && t.schema_sha256 != b.schema.schema_sha256)
        {
            check.diff(&format!("{path}/schema"));
            continue;
        }
        // Older row-only recordings can be replayed but cannot certify DDL.
        if t.schema_sha256.is_some() {
            check.report.observed_optional.insert(t.table.clone());
        }
        if a.rows.len() != b.rows.len() {
            check.diff(&format!("{path}/row-count"))
        }
        // The Route 53 store inserts a Go map. Only this unordered set is
        // sorted, by the actual (zone, name, type) primary key.
        if t.table == "aws_route53_records" {
            ensure!(
                t.columns == ["zone", "name", "type", "document"],
                "Route 53 schema changed"
            );
            a.rows.sort_by_cached_key(|r| {
                (
                    check.replace(&r[0].to_string()),
                    r[1].to_string(),
                    r[2].to_string(),
                )
            });
            b.rows
                .sort_by_cached_key(|r| (r[0].to_string(), r[1].to_string(), r[2].to_string()));
            if !a.rows.is_empty() {
                check.note("unordered", &path);
            }
        }
        for (row, (a, b)) in a.rows.into_iter().zip(b.rows).enumerate() {
            check.report.state_rows += 1;
            let linked = check.sqs.row(&t.table, &t.columns, &a, &b)?;
            for ((name, x), y) in t.columns.iter().zip(a).zip(b) {
                if linked.contains(&name.as_str()) {
                    check.note("SQS linked value", &format!("{path}/{row}/{name}"));
                    continue;
                }
                if x != y {
                    cell(check, &t.table, name, &format!("{path}/{row}/{name}"), x, y)?
                }
            }
        }
    }
    Ok(())
}

fn cell(check: &mut Check, table: &str, col: &str, path: &str, x: Value, y: Value) -> Result<()> {
    if let (Some(a), Some(b)) = (x["integer"].as_i64(), y["integer"].as_i64()) {
        let scale = match (table, col) {
            ("aws_catalog_origin" | "aws_account_profile", "created_ms")
            | ("aws_pca_certificates", "issued_ms") => 1000.,
            ("aws_cloudtrail_events", "event_s") => 1.,
            _ => {
                check.diff(path);
                return Ok(());
            }
        };
        check.number(path, a as f64 / scale, b as f64 / scale);
    } else if let (Some(a), Some(b)) = (x["real"].as_u64(), y["real"].as_u64())
        && matches!(
            (table, col),
            ("aws_dynamodb_tables", "created") | ("aws_ssm_parameters", "modified")
        )
    {
        check.number(path, f64::from_bits(a), f64::from_bits(b));
    } else if let (Some(a), Some(b)) = (x["text"].as_str(), y["text"].as_str()) {
        if super::super::redact::column(table, col) {
            check.masked(path, a, b)
        } else if matches!(
            (table, col),
            ("aws_catalog_resources" | "aws_route53_changes", "document")
                | ("aws_cloudtrail_events", "record")
        ) {
            check.json(
                path,
                col,
                serde_json::from_str(a)?,
                serde_json::from_str(b)?,
            )?;
        } else {
            check.string(path, col, a, b)?;
        }
    } else if let (Some(a), Some(b)) = (x["blob"].as_str(), y["blob"].as_str())
        && super::super::redact::column(table, col)
    {
        check.masked(path, a, b);
    } else if let (Some(a), Some(b)) = (x["blob"]["base64"].as_str(), y["blob"]["base64"].as_str())
        && matches!(col, "certificate" | "csr")
    {
        check.crypto(
            path,
            col == "csr",
            &BASE64_STANDARD.decode(a)?,
            &BASE64_STANDARD.decode(b)?,
        )?;
    } else {
        check.diff(path)
    }
    Ok(())
}
