//! CopyBackupToRegion after shape validation and source-region preflight.
//! Resolve and authorize the source before inspecting the destination.
//! The host supplies configured regions, clock and the newly generated ID.
use super::{Fault, Result, budget, clusters::Scope, date, rows, stamp, tags};
use rusqlite::{Transaction, params};
use serde_json::{Value, json};
use std::{collections::BTreeMap, time::Duration};

fn make_room(tx: &Transaction<'_>, region: &str) -> Result<()> {
    let existing = rows(tx, region, "backup")?;
    if existing.len() < 200 {
        return Ok(());
    }
    let (_, row) = existing
        .iter()
        .filter(|r| r.doc["BackupState"] == "PENDING_DELETION")
        .filter_map(|r| date(&r.doc["DeleteTimestamp"]).map(|at| (at, r)))
        .min_by_key(|(at, _)| *at)
        .ok_or(Fault::Limit)?;
    if tx.execute(
        "DELETE FROM aws_catalog_resources WHERE service='cloudhsmv2' AND kind='backup'
  AND region=? AND arn=? AND seq=? AND generation=?",
        params![region, row.arn, row.seq, row.generation],
    )? != 1
    {
        return Err(Fault::Storage);
    }
    Ok(())
}
/// Commit only on success. The quota eviction, sequence change and copy
/// belong to one transaction even when regions differ.
pub fn run(
    tx: &Transaction<'_>,
    scope: &Scope<'_>,
    regions: &[&str],
    input: &Value,
    id: &str,
    now: Duration,
    allow: impl Fn(&str, &str) -> bool,
) -> Result<Value> {
    let source = input["BackupId"].as_str().ok_or(Fault::Invalid)?;
    let arn = |region: &str, key: &str| {
        format!("arn:aws:cloudhsm:{region}:{}:backup/{key}", scope.account)
    };
    let source_arn = if source.starts_with("arn:") {
        source.to_owned()
    } else {
        arn(scope.region, source)
    };
    if !allow("cloudhsm:CopyBackupToRegion", &source_arn) {
        return Err(Fault::Denied);
    }
    let original = rows(tx, scope.region, "backup")?
        .into_iter()
        .find(|r| r.arn == source_arn && r.arn == arn(scope.region, &r.id))
        .ok_or(Fault::Missing)?;
    let doc = original.doc;
    if date(&doc["DeleteTimestamp"]).is_some_and(|t| t <= now) {
        return Err(Fault::Missing);
    }
    let dest = input["DestinationRegion"].as_str().ok_or(Fault::Invalid)?;
    if dest == scope.region || !regions.contains(&dest) || doc["BackupState"] != "READY" {
        return Err(Fault::Invalid);
    }
    let copied_tags = if let Some(list) = input.get("TagList") {
        let mut given = BTreeMap::new();
        for t in list
            .as_array()
            .filter(|v| !v.is_empty())
            .ok_or(Fault::Invalid)?
        {
            let key = t["Key"].as_str().ok_or(Fault::Invalid)?;
            let value = t["Value"].as_str().ok_or(Fault::Invalid)?;
            if given.insert(key.to_owned(), value.to_owned()).is_some() {
                return Err(Fault::Invalid);
            }
        }
        given
    } else {
        tags(tx, &source_arn)?
    };
    if copied_tags.len() > 50 {
        return Err(Fault::Limit);
    }
    let target = arn(dest, id);
    if !copied_tags.is_empty() && !allow("cloudhsm:TagResource", &target) {
        return Err(Fault::Denied);
    }
    let cluster = doc["ClusterId"].as_str().ok_or(Fault::Storage)?;
    let mut result = json!({"SourceRegion":scope.region,"SourceBackup":original.id,
 "SourceCluster":cluster,"CreateTimestamp":doc["CreateTimestamp"]});
    let response = json!({"DestinationBackup":result});
    for k in ["HsmType", "Mode", "simulatorClusterCertificate"] {
        result[k] = json!(doc[k].as_str().ok_or(Fault::Storage)?);
    }
    result["ClusterId"] = json!(cluster);
    result["BackupId"] = json!(id);
    result["BackupArn"] = json!(target);
    result["BackupState"] = json!("READY");
    result["NeverExpires"] = json!(false);
    result["CopyTimestamp"] = json!(stamp(now)?);
    let text = serde_json::to_string(&result)?;
    if text.len() > 65536 {
        return Err(Fault::Limit);
    }
    make_room(tx, dest)?;
    let seq: i64 = tx.query_row(
        "SELECT next FROM aws_catalog_sequence WHERE id=1",
        [],
        |r| r.get(0),
    )?;
    let before = tx.total_changes();
    if tx.execute(
        "UPDATE aws_catalog_sequence SET next=? WHERE id=1 AND next=?",
        params![seq.checked_add(1).ok_or(Fault::Storage)?, seq],
    )? != 1
        || tx.execute(
            "INSERT INTO aws_catalog_resources VALUES('cloudhsmv2',?,'backup','',?,?,?,?,?,?,1)",
            params![
                dest,
                id,
                id,
                target,
                text,
                serde_json::to_string(&copied_tags)?,
                seq
            ],
        )? != 1
        || tx.total_changes() - before != 2
    {
        return Err(Fault::Storage);
    }
    budget(tx)?;
    Ok(response)
}
