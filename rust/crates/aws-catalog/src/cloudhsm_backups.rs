//! Regional CloudHSM backup hooks. Run preflight as its own transaction before
//! dispatch. The caller supplies the trusted account, region, clock and IAM.
use super::cloudhsm::{Backup, Change, Filters, Resource, age};
use rusqlite::{Transaction, params};
use serde_json::{Value, json};
use std::{collections::BTreeMap, time::Duration};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};
#[derive(Debug, PartialEq)]
pub enum Fault {
    Invalid,
    Denied,
    Missing,
    Dependents,
    Storage,
    Limit,
}
impl From<rusqlite::Error> for Fault {
    fn from(_: rusqlite::Error) -> Self {
        Self::Storage
    }
}
impl From<serde_json::Error> for Fault {
    fn from(_: serde_json::Error) -> Self {
        Self::Storage
    }
}
type Result<T> = std::result::Result<T, Fault>;
struct Row {
    id: String,
    arn: String,
    seq: i64,
    generation: i64,
    doc: Value,
}
fn rows(tx: &Transaction<'_>, region: &str, kind: &str) -> Result<Vec<Row>> {
    let mut stmt=tx.prepare("SELECT id,arn,seq,generation,document FROM aws_catalog_resources WHERE service='cloudhsmv2' AND region=? AND kind=? AND parent='' ORDER BY seq")?;
    let mut rows = stmt.query([region, kind])?;
    let mut out = Vec::new();
    while let Some(r) = rows.next()? {
        let doc: String = r.get(4)?;
        let row = Row {
            id: r.get(0)?,
            arn: r.get(1)?,
            seq: r.get(2)?,
            generation: r.get(3)?,
            doc: serde_json::from_str(&doc)?,
        };
        if kind == "backup" && (row.doc["BackupId"] != row.id || row.doc["BackupArn"] != row.arn) {
            return Err(Fault::Storage);
        }
        out.push(row)
    }
    Ok(out)
}
fn stamp(at: Duration) -> Result<String> {
    OffsetDateTime::from_unix_timestamp_nanos(at.as_nanos() as i128)
        .map_err(|_| Fault::Storage)?
        .format(&Rfc3339)
        .map_err(|_| Fault::Storage)
}
fn date(v: &Value) -> Option<Duration> {
    let time = OffsetDateTime::parse(v.as_str()?, &Rfc3339).ok()?;
    Some(Duration::new(
        time.unix_timestamp().try_into().ok()?,
        time.nanosecond(),
    ))
}
fn retire(doc: &mut Value, at: Duration) -> Result<()> {
    doc["BackupState"] = json!("PENDING_DELETION");
    doc["DeleteTimestamp"] = json!(stamp(at)?);
    Ok(())
}
fn save(tx: &Transaction<'_>, row: &Row) -> Result<()> {
    let text = serde_json::to_string(&row.doc)?;
    if text.len() > 65536 {
        return Err(Fault::Limit);
    }
    if tx.execute("UPDATE aws_catalog_resources SET document=?,generation=generation+1 WHERE service='cloudhsmv2' AND arn=? AND seq=? AND generation=?",params![text,row.arn,row.seq,row.generation])?!=1{return Err(Fault::Storage)}
    budget(tx)
}
fn budget(tx: &Transaction<'_>) -> Result<()> {
    let total:i64=tx.query_row("SELECT (SELECT coalesce(sum(length(document)+length(tags)),0) FROM aws_catalog_resources)+(SELECT coalesce(sum(length(CAST(description AS BLOB))+200),0) FROM aws_ec2_prefix_list_entries)",[],|r|r.get(0))?;
    if total > 32 << 20 {
        return Err(Fault::Limit);
    }
    Ok(())
}
pub fn preflight(tx: &Transaction<'_>, region: &str, now: Duration) -> Result<()> {
    let mut backups = rows(tx, region, "backup")?;
    if backups.is_empty() {
        return Ok(());
    }
    let clusters = rows(tx, region, "cluster")?;
    let policies = clusters
        .iter()
        .filter_map(|r| {
            Some((
                r.id.as_str(),
                r.doc["BackupRetentionPolicy"]["Value"]
                    .as_str()?
                    .parse::<u16>()
                    .ok()?,
            ))
        })
        .collect();
    let list = backups
        .iter()
        .map(|r| Backup {
            id: &r.id,
            cluster: r.doc["ClusterId"].as_str().unwrap_or_default(),
            ready: r.doc["BackupState"] == "READY",
            copy: !r.doc["SourceBackup"].is_null(),
            never_expires: r.doc["NeverExpires"] == true,
            created: date(&r.doc["CreateTimestamp"]),
            delete_at: date(&r.doc["DeleteTimestamp"]),
        })
        .collect::<Vec<_>>();
    let changes = age(now, &policies, &list)
        .into_iter()
        .map(|c| match c {
            Change::Purge(id) => (id.to_owned(), None),
            Change::Retire { id, delete_at } => (id.to_owned(), Some(delete_at)),
        })
        .collect::<Vec<_>>();
    for (id, due) in changes {
        let row = backups
            .iter_mut()
            .find(|b| b.id == id)
            .ok_or(Fault::Storage)?;
        if let Some(at)=due{
            retire(&mut row.doc,at)?;
            save(tx,row)?;
        }else if tx.execute("DELETE FROM aws_catalog_resources WHERE service='cloudhsmv2' AND arn=? AND seq=? AND generation=?",params![row.arn,row.seq,row.generation])?!=1{return Err(Fault::Storage)}
    }
    Ok(())
}
// The official projector must not expose the internal cluster certificate.
fn public(mut doc: Value) -> Result<Value> {
    doc.as_object_mut()
        .ok_or(Fault::Storage)?
        .remove("simulatorClusterCertificate");
    Ok(doc)
}
/// Returns rows to catalog pagination and timestamp projection.
pub fn describe(
    tx: &Transaction<'_>,
    region: &str,
    filters: &BTreeMap<String, Vec<String>>,
    shared: bool,
    allow: impl FnOnce(&str, &str) -> bool,
) -> Result<Vec<Value>> {
    let filters = Filters::parse(Resource::Backup, filters).map_err(|_| Fault::Invalid)?;
    if !allow("cloudhsm:DescribeBackups", "*") {
        return Err(Fault::Denied);
    }
    if shared {
        return Ok(Vec::new());
    }
    rows(tx, region, "backup")?
        .into_iter()
        .filter(|row| {
            filters.matches(|k| match &row.doc[k] {
                Value::String(s) => Some(s),
                Value::Bool(true) => Some("true"),
                Value::Bool(false) => Some("false"),
                _ => None,
            })
        })
        .map(|r| backup_view(tx, r))
        .collect()
}
pub enum Operation {
    Delete,
    Restore,
    Modify(bool),
}
pub fn change(
    tx: &Transaction<'_>,
    region: &str,
    arn: &str,
    now: Duration,
    op: Operation,
    allow: impl FnOnce(&str, &str) -> bool,
) -> Result<Value> {
    let action = match op {
        Operation::Delete => "cloudhsm:DeleteBackup",
        Operation::Restore => "cloudhsm:RestoreBackup",
        Operation::Modify(_) => "cloudhsm:ModifyBackupAttributes",
    };
    if !allow(action, arn) {
        return Err(Fault::Denied);
    }
    let mut r = rows(tx, region, "backup")?
        .into_iter()
        .find(|r| r.arn == arn)
        .ok_or(Fault::Missing)?;
    if date(&r.doc["DeleteTimestamp"]).is_some_and(|at| at <= now) {
        return Err(Fault::Missing);
    }
    match op {
        Operation::Restore if r.doc["BackupState"] == "PENDING_DELETION" => {
            r.doc
                .as_object_mut()
                .ok_or(Fault::Storage)?
                .remove("DeleteTimestamp");
            r.doc["BackupState"] = json!("READY")
        }
        Operation::Delete if r.doc["BackupState"] == "READY" => retire(
            &mut r.doc,
            now.checked_add(Duration::from_secs(7 * 86400))
                .ok_or(Fault::Storage)?,
        )?,
        Operation::Modify(value) if r.doc["BackupState"] == "READY" => {
            r.doc["NeverExpires"] = json!(value)
        }
        _ => return Err(Fault::Invalid),
    }
    save(tx, &r)?;
    Ok(json!({"Backup":backup_view(tx,r)?}))
}

#[path = "cloudhsm_clusters.rs"]
pub mod clusters;

fn tags(tx: &Transaction<'_>, arn: &str) -> Result<BTreeMap<String, String>> {
    let text:String=tx.query_row("SELECT tags FROM aws_catalog_resources WHERE arn=? AND service='cloudhsmv2' AND kind IN ('cluster','backup')",[arn],|r|r.get(0))?;
    Ok(serde_json::from_str(&text)?)
}
fn backup_view(tx: &Transaction<'_>, row: Row) -> Result<Value> {
    let mut doc = public(row.doc)?;
    doc["TagList"] = render(tags(tx, &row.arn)?);
    Ok(doc)
}
#[path = "cloudhsm_copy.rs"]
pub mod copy;

fn render(tags: BTreeMap<String, String>) -> Value {
    Value::Array(
        tags.into_iter()
            .map(|(k, v)| json!({"Key":k,"Value":v}))
            .collect(),
    )
}

// The Go catalog keeps the last value of a repeated tag key.
fn supplied(list: &Value) -> Result<BTreeMap<String, String>> {
    let items = list
        .as_array()
        .filter(|v| !v.is_empty())
        .ok_or(Fault::Invalid)?;
    if items.len() > 50 {
        return Err(Fault::Limit);
    }
    items
        .iter()
        .map(|item| {
            let key = item["Key"].as_str().ok_or(Fault::Invalid)?;
            let value = item["Value"].as_str().ok_or(Fault::Invalid)?;
            Ok((key.to_owned(), value.to_owned()))
        })
        .collect()
}
