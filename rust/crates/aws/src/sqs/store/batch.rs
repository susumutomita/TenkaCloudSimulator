use super::*;
use std::collections::BTreeSet;
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Entry {
    pub id: String,
    pub receipt_handle: String,
}
#[derive(Debug, Default, Serialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Batch {
    pub successful: Vec<Success>,
    pub failed: Vec<Failure>,
}
#[derive(Debug, Serialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Success {
    pub id: String,
}
#[derive(Debug, Serialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Failure {
    pub id: String,
    pub code: &'static str,
    pub message: String,
    pub sender_fault: bool,
}

/// Resolve every target before deleting any. Recheck all selected IDs and
/// receipts after the last write, including effects of SQLite triggers.
pub(crate) fn delete_batch(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    name: &str,
    entries: &[Entry],
) -> Result<Batch> {
    if !(1..=80).contains(&name.len())
        || !name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_-".contains(&b))
    {
        return Err(invalid("A supported Standard queue name is required."));
    }
    super::super::validate_entries(entries)?;
    let (queue, time) = active(tx, host, region, name)?;
    let expired = || -> Result<()> {
        let n: i64 = tx.query_row(
            "SELECT count(*) FROM aws_sqs_messages WHERE region=? AND queue=? AND sent<=?",
            params![region, name, time - queue.retention_seconds as f64],
            |r| r.get(0),
        )?;
        if n != 0 {
            return Err(internal());
        }
        Ok(())
    };
    expired()?;
    let mut seen = BTreeSet::new();
    let mut targets = Vec::new();
    let mut result = Batch::default();
    for e in entries {
        let receipt = &e.receipt_handle;
        let (n, id): (i64, String) = tx.query_row(
            "SELECT count(*),COALESCE(min(id),'') FROM aws_sqs_messages
            WHERE region=? AND queue=? AND receipt=?",
            [region, name, receipt],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        if n > 1 {
            return Err(internal());
        }
        if n == 0 || !seen.insert(receipt) {
            let Error(code, message) = invalid_receipt();
            result.failed.push(Failure {
                id: e.id.clone(),
                code,
                message,
                sender_fault: true,
            });
        } else {
            targets.push((id, receipt));
            result.successful.push(Success { id: e.id.clone() });
        }
    }
    for (id, receipt) in &targets {
        one(tx.execute(
            "DELETE FROM aws_sqs_messages WHERE region=? AND queue=? AND id=? AND receipt=?",
            [region, name, id, receipt],
        )?)?;
    }
    for (id, receipt) in targets {
        let n:i64=tx.query_row("SELECT count(*) FROM aws_sqs_messages WHERE region=? AND queue=? AND (id=? OR receipt=?)",
            [region,name,&id,receipt],|r|r.get(0))?;
        if n != 0 {
            return Err(internal());
        }
    }
    if find(tx, region, name)?.as_ref() != Some(&queue) {
        return Err(internal());
    }
    expired()?;
    Ok(result)
}
