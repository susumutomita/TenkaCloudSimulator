//! Connect Decisions reads a native Supply Chain inventory. Only a measured
//! stock change can complete a decision. Manual actions never edit inventory.
use super::{Actor, Decision, Error, Http, Result, decision};
use rusqlite::{Connection, OptionalExtension, Transaction, TransactionBehavior, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::collections::{BTreeMap, BTreeSet};

const PATH: &str = "/namespaces/default/datasets/stock_risks";

fn schema(doc: &Value) -> bool {
    let fields = &doc["schema"]["fields"];
    let keys = &doc["schema"]["primaryKeys"];
    let parts = &doc["partitionSpec"]["fields"];
    keys.as_array()
        .is_some_and(|k| k.len() == 1 && k[0]["name"] == "sku")
        && (parts.is_null() || parts.as_array().is_some_and(Vec::is_empty))
        && fields.as_array().is_some_and(|fs| {
            fs.len() == 3
                && [("sku", "STRING"), ("stock", "INT"), ("target", "INT")]
                    .iter()
                    .all(|&(name, ty)| {
                        fs.iter().any(|f| {
                            f["name"] == name && f["type"] == ty && f["isRequired"] == true
                        })
                    })
        })
}

#[derive(Deserialize, Serialize)]
struct Item {
    sku: String,
    stock: u32,
    target: u32,
}
#[derive(Serialize)]
struct Insight {
    #[serde(skip)]
    seq: i64,
    #[serde(flatten)]
    item: Item,
    shortfall: u32,
    status: String,
    revision: String,
}
fn revision(seq: i64, status: &str) -> String {
    let mut n = seq;
    let mut digits = Vec::new();
    while n > 0 {
        digits.push(b"0123456789abcdefghijklmnopqrstuvwxyz"[(n % 36) as usize] as char);
        n /= 36;
    }
    let prefix: String = digits.iter().rev().collect();
    format!("{prefix}_{status}")
}
impl Insight {
    fn change(&self, action: &str, expected: &str) -> Result<&'static str> {
        if self.revision != expected {
            return Err(Error::Conflict);
        }
        match (action, self.status.as_str()) {
            ("Accept", "NotStarted") => Ok("InProgress"),
            ("ActionTaken", "NotStarted" | "InProgress") => Ok("PendingResolution"),
            _ => Err(Error::Conflict),
        }
    }
    fn carry<'a>(&self, old: &'a Insight) -> Option<&'a str> {
        if old.status.is_empty() || old.seq == self.seq || old.item.target != self.item.target {
            return None;
        }
        if self.shortfall == 0 {
            return Some("Completed");
        }
        match old.status.as_str() {
            "InProgress" | "PendingResolution" => Some(&old.status),
            _ => None,
        }
    }
    fn save(&mut self, tx: &Transaction<'_>, status: &str) -> Result<()> {
        let args = params![self.seq, status];
        if tx.execute(
            "INSERT INTO aws_scn_insights(record_seq,status) VALUES(?,?)
 ON CONFLICT(record_seq) DO UPDATE SET status=excluded.status",
            args,
        )? != 1
            || !tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM aws_scn_insights WHERE record_seq=? AND status=?)",
                args,
                |r| r.get::<_, bool>(0),
            )?
        {
            return Err(Error::Internal);
        }
        self.status = status.to_owned();
        self.revision = revision(self.seq, status);
        Ok(())
    }
}

fn rows(tx: &Transaction<'_>, dataset: &str) -> Result<Vec<Insight>> {
    let mut stmt = tx.prepare(
        "SELECT r.seq,r.record,coalesce(i.status,'')
 FROM aws_scn_records r LEFT JOIN aws_scn_insights i ON i.record_seq=r.seq
 WHERE r.dataset=? ORDER BY r.seq LIMIT 101",
    )?;
    let mut cursor = stmt.query([dataset])?;
    let mut seen = BTreeSet::new();
    let mut result = Vec::new();
    while let Some(row) = cursor.next()? {
        let seq: i64 = row.get(0)?;
        let raw: String = row.get(1)?;
        if result.len() == 100 || raw.len() > 1024 || seq <= 0 {
            return Err(Error::Fixture);
        }
        let item: Item = serde_json::from_str(&raw).map_err(|_| Error::Fixture)?;
        if item.sku.len() > 64
            || !super::version(&item.sku)
            || !seen.insert(item.sku.clone())
            || item.stock > 1_000_000
            || !(1..=1_000_000).contains(&item.target)
        {
            return Err(Error::Fixture);
        }
        let shortfall = item.target.saturating_sub(item.stock);
        let mut status: String = row.get(2)?;
        if status.is_empty() && shortfall > 0 {
            status = "NotStarted".into()
        }
        result.push(Insight {
            seq,
            item,
            shortfall,
            revision: revision(seq, &status),
            status,
        });
    }
    Ok(result)
}

/// The catalog adapter passes its validated dataset and the native UPSERT.
/// The caller owns this transaction and must roll it back on any error.
pub fn replace_stock<E: From<Error>>(
    tx: &Transaction<'_>,
    dataset: &str,
    document: &Value,
    upsert: impl FnOnce(&Transaction<'_>) -> std::result::Result<(), E>,
) -> std::result::Result<(), E> {
    if !dataset.ends_with(PATH) || !schema(document) {
        return upsert(tx);
    }
    // An invalid exercise fixture must not prevent a valid native write.
    let before = match rows(tx, dataset) {
        Ok(v) => v,
        Err(Error::Fixture) => Vec::new(),
        Err(e) => return Err(e.into()),
    };
    upsert(tx)?;
    if before.is_empty() {
        return Ok(());
    }
    let old: BTreeMap<_, _> = before.iter().map(|s| (s.item.sku.as_str(), s)).collect();
    let after = match rows(tx, dataset) {
        Ok(v) => v,
        Err(Error::Fixture) => return Ok(()),
        Err(e) => return Err(e.into()),
    };
    for mut current in after {
        if let Some(previous) = old.get(current.item.sku.as_str())
            && let Some(status) = current.carry(previous)
        {
            current.save(tx, status)?;
        }
    }
    Ok(())
}

fn instances(tx: &Transaction<'_>, region: &str) -> Result<Value> {
    let mut stmt=tx.prepare("SELECT i.id,i.document,EXISTS(SELECT 1 FROM aws_catalog_resources d
 WHERE d.service='supplychain' AND d.arn=i.arn||?)
 FROM aws_catalog_resources i WHERE i.service='supplychain' AND i.region=? AND i.kind='instance' AND i.parent='' ORDER BY i.seq")?;
    let mut cursor = stmt.query([PATH, region])?;
    let mut result = Vec::new();
    while let Some(r) = cursor.next()? {
        let doc: Value =
            serde_json::from_str(&r.get::<_, String>(1)?).map_err(|_| Error::Internal)?;
        result.push(json!({"instanceId":r.get::<_,String>(0)?,"instanceName":doc["instanceName"].as_str().unwrap_or_default(),"hasDataset":r.get::<_,bool>(2)?}));
    }
    Ok(json!({"instances":result}))
}

fn apply(tx: &Transaction<'_>, region: &str, op: Decision) -> Result<Value> {
    let id = match &op {
        Decision::ListInstances => return instances(tx, region),
        Decision::ListInsights(id) | Decision::UpdateInsight(id, ..) => id,
    };
    let (arn, kind, raw): (String, String, String) = tx
        .query_row(
            "SELECT d.arn,d.kind,d.document FROM aws_catalog_resources i
 JOIN aws_catalog_resources d ON d.service='supplychain' AND d.arn=i.arn||?
 WHERE i.service='supplychain' AND i.region=? AND i.kind='instance' AND i.parent='' AND i.id=?",
            [PATH, region, id],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )
        .optional()?
        .ok_or(Error::Missing)?;
    if kind != "dataset" || !schema(&serde_json::from_str(&raw).map_err(|_| Error::Internal)?) {
        return Err(Error::Fixture);
    }
    let mut insights = rows(tx, &arn)?;
    insights.retain(|s| !s.status.is_empty());
    if let Decision::UpdateInsight(_, sku, change) = op {
        let item = insights
            .iter_mut()
            .find(|s| s.item.sku == sku)
            .ok_or(Error::Missing)?;
        item.save(tx, item.change(&change.action, &change.revision)?)?;
        return Ok(json!(item));
    }
    Ok(json!({"insights":insights}))
}

/// Regions and cancellation are supplied by the local engine, never the body.
pub fn run(
    db: &mut Connection,
    actor: &Actor<'_>,
    request: &Http,
    regions: &[&str],
    cancelled: impl FnOnce() -> bool,
) -> Result<Value> {
    let (region, op) = decision(actor, request)?;
    if !regions.contains(&region.as_str()) {
        return Err(Error::Invalid);
    }
    let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
    let output = apply(&tx, &region, op)?;
    if cancelled() {
        return Err(Error::Cancelled);
    }
    tx.commit()?;
    Ok(output)
}
