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
        // WITHOUT ROWID scans follow the primary key, which contains the
        // random subnet ID. Preserve every row and compare in mapped key order.
        if t.table == "aws_elb_placement_refs" && !a.rows.is_empty() {
            ensure!(
                t.columns == ["alb", "region", "resource_id"],
                "ELB placement schema changed"
            );
            a.rows.sort_by_cached_key(|r| {
                (
                    check.replace(&r[0].to_string()),
                    check.replace(&r[2].to_string()),
                )
            });
            check.note("mapped-primary-key", &path);
        }
        if t.table == "aws_ec2_native_acl_associations" && !a.rows.is_empty() {
            ensure!(
                t.columns
                    .starts_with(&["region".to_owned(), "subnet_id".to_owned()]),
                "EC2 association schema changed"
            );
            a.rows
                .sort_by_cached_key(|r| (r[0].to_string(), check.replace(&r[1].to_string())));
            check.note("mapped-primary-key", &path);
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
            if check.waf.active() && t.table.starts_with("aws_wafv2_") {
                check.waf_row(&t.table, &t.columns, &format!("{path}/{row}"), &a, &b)?;
                continue;
            }
            if t.table.starts_with("aws_apigateway_") {
                check.rest_row(&t.table, &t.columns, &format!("{path}/{row}"), &a, &b)?;
                continue;
            }
            if (t.table.starts_with("aws_cfn_") || t.table == "aws_ssm_parameters")
                && check.stack_row(&format!("{path}/{row}"), &t.table, &t.columns, &a, &b)?
            {
                continue;
            }
            if super::lambda::active()
                && matches!(
                    t.table.as_str(),
                    "aws_lambda_functions" | "aws_lambda_urls" | "aws_lambda_resource_policies"
                )
            {
                check.lambda_row(&format!("{path}/{row}"), &t.table, &t.columns, &a, &b)?;
                continue;
            }
            if matches!(
                t.table.as_str(),
                "aws_ec2_network_acl_replay" | "aws_ec2_native_route_table_replay"
            ) {
                check.ec2_receipt(&format!("{path}/{row}"), &a, &b)?;
                continue;
            }
            if t.table == "aws_ebs_resources" {
                ensure!(
                    t.columns
                        == [
                            "seq", "id", "kind", "region", "token", "request", "document"
                        ],
                    "EBS resource schema changed"
                );
                check.ebs_document(&format!("{path}/{row}/document"), &a, &b)?;
            }
            if t.table == "aws_cloudwatch_alarms" {
                ensure!(
                    t.columns == ["region", "name", "generation", "document"],
                    "unexpected alarm schema"
                );
                check.alarm_row(&format!("{path}/{row}"), &a, &b)?;
            }
            if t.table == "aws_route53_changes" {
                ensure!(
                    t.columns == ["id", "document"],
                    "Route 53 change schema changed"
                );
                if !check.changes.saved(&a, &b)? {
                    check.diff(&format!("{path}/{row}/document/SubmittedAt"));
                }
            }
            if let Some(ssm) = &check.ssm
                && matches!(
                    t.table.as_str(),
                    "aws_ssm_parameters" | "aws_ssm_document_versions"
                )
            {
                if ssm.saved(&t.table, &t.columns, &a, &b)? {
                    check.note("bound-ssm", &format!("{path}/{row}"));
                } else {
                    check.diff(&format!("{path}/{row}"));
                }
                continue;
            }
            let linked = check.sqs.row(&t.table, &t.columns, &a, &b)?;
            for ((name, x), y) in t.columns.iter().zip(a).zip(b) {
                if linked.contains(&name.as_str()) {
                    check.note("SQS linked value", &format!("{path}/{row}/{name}"));
                    continue;
                }
                if t.table == "aws_ebs_resources" && name == "document" {
                    // Checked with the row's ID and token above.
                    continue;
                }
                if check.monitoring_cell(&t.table, name, &format!("{path}/{row}/{name}"), &x, &y)? {
                    continue;
                }
                if matches!(
                    t.table.as_str(),
                    "aws_elb_target_groups" | "aws_elb_load_balancers"
                ) && name == "document"
                {
                    check.routing_document(
                        &format!("{path}/{row}/{name}"),
                        x["text"].as_str().context("ELB document")?,
                        y["text"].as_str().context("ELB document")?,
                    )?;
                } else if t.table == "aws_elb_targets" && name == "due" {
                    check.registration_due(
                        &format!("{path}/{row}/{name}"),
                        x["integer"].as_i64().context("ELB due")?,
                        y["integer"].as_i64().context("ELB due")?,
                    )?;
                } else if (t.table.starts_with("aws_elb_")
                    || matches!(
                        t.table.as_str(),
                        "aws_ec2_network_resources"
                            | "aws_ec2_native_security_groups"
                            | "aws_ec2_native_acl_defaults"
                            | "aws_ec2_native_acl_associations"
                    ))
                    && let Some(raw) = x["text"].as_str()
                {
                    // These columns can only reference IDs already witnessed in
                    // Create replies. Never admit a new binding from the DB.
                    let field = format!("{path}/{row}/{name}");
                    if y["text"].as_str() != Some(check.replace(raw).as_str()) {
                        check.diff(&field);
                    } else if x != y {
                        check.note("bound-routing", &field);
                    }
                } else if x != y {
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
