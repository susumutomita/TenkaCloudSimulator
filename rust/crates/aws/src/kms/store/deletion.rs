//! Expiration has its own commit boundary. A NotFound on the triggering
//! operation must not roll back a completed deadline.
use super::*;

pub fn invalid_state() -> Error {
    Error(
        "KMSInvalidStateException",
        "The operation is incompatible with the KMS key state.",
    )
}

fn changes(tx: &Transaction<'_>) -> Result<i64> {
    Ok(tx.query_row("SELECT total_changes()", [], |r| r.get(0))?)
}

/// The stronger write invariant used by grants and pending deletions:
/// no ignored row and no additional rows changed by triggers.
pub fn write(tx: &Transaction<'_>, sql: &str, p: impl rusqlite::Params) -> Result<()> {
    let before = changes(tx)?;
    require_one(tx.execute(sql, p)?)?;
    if changes(tx)? - before != 1 {
        return Err(Error::internal());
    }
    Ok(())
}

fn children(tx: &Transaction<'_>, table: &str, region: &str, id: &str) -> Result<bool> {
    let target = format!("{table} WHERE region=? AND key_id=?");
    let (count, before): (i64, i64) = tx.query_row(
        &format!("SELECT count(*),total_changes() FROM {target}"),
        [region, id],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if count == 0 {
        return Ok(false);
    }
    let n = tx.execute(&format!("DELETE FROM {target}"), [region, id])?;
    if n as i64 != count || changes(tx)? - before != count {
        return Err(Error::internal());
    }
    Ok(true)
}

pub fn reap(tx: &Transaction<'_>, now: i64) -> Result<bool> {
    let due = {
        let mut stmt=tx.prepare("SELECT region,key_id FROM aws_kms_pending_deletions WHERE due_ms<=? ORDER BY due_ms,region,key_id")?;
        stmt.query_map([now], |r| {
            Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?
    };
    if due.is_empty() {
        return Ok(false);
    }
    // The aliases table is created lazily and must stay absent until first use.
    let aliases: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='aws_kms_aliases')",
        [],
        |r| r.get(0),
    )?;
    for (region, id) in due {
        if read(tx, &region, &id)?.state != "PendingDeletion" {
            return Err(Error::internal());
        }
        if aliases && children(tx, "aws_kms_aliases", &region, &id)? {
            let (revision,size):(i64,i64)=tx.query_row(
                "SELECT revision,length(CAST(secret AS BLOB)) FROM aws_kms_alias_state WHERE region=?",
                [&region],|r|Ok((r.get(0)?,r.get(1)?)))?;
            if !(0..i64::MAX).contains(&revision) || size != 32 {
                return Err(Error::internal());
            }
            write(
                tx,
                "UPDATE aws_kms_alias_state SET revision=revision+1 WHERE region=?",
                [&region],
            )?;
        }
        children(tx, "aws_kms_grants", &region, &id)?;
        write(
            tx,
            "DELETE FROM aws_kms_pending_deletions WHERE region=? AND key_id=? AND due_ms<=?",
            params![region, id, now],
        )?;
        write(
            tx,
            "DELETE FROM aws_kms_keys WHERE region=? AND key_id=?",
            [&region, &id],
        )?;
    }
    Ok(true)
}

pub(super) fn begin_at<'a>(
    db: &'a mut Connection,
    host: &dyn Host,
) -> Result<(Transaction<'a>, i64)> {
    // A shared reborrow lets the transaction outlive this loop iteration on
    // return. A mutable connection at the boundary excludes nested use.
    let db: &Connection = db;
    loop {
        let tx = db.unchecked_transaction()?;
        let now = host.unix_millis();
        if !reap(&tx, now)? {
            return Ok((tx, now));
        }
        tx.commit()?;
    }
}

pub fn begin<'a>(db: &'a mut Connection, host: &dyn Host) -> Result<Transaction<'a>> {
    Ok(begin_at(db, host)?.0)
}

pub(super) fn schedule(
    tx: &Transaction<'_>,
    region: &str,
    key: &Key,
    now: i64,
    days: i64,
) -> Result<Value> {
    if key.state == "PendingDeletion" {
        return Err(invalid_state());
    }
    let due = now
        .checked_add(days * 86_400_000)
        .ok_or_else(Error::internal)?;
    write(
        tx,
        "INSERT INTO aws_kms_pending_deletions(region,key_id,scheduled_ms,window_days,due_ms) VALUES(?,?,?,?,?)",
        params![region, key.id, now, days, due],
    )?;
    write(
        tx,
        "UPDATE aws_kms_keys SET state='Disabled' WHERE region=? AND key_id=?",
        [region, &key.id],
    )?;
    let saved = read(tx, region, &key.id)?;
    if saved.state != "PendingDeletion" || saved.due != Some(due) {
        return Err(Error::internal());
    }
    Ok(
        json!({"KeyId":arn(region,&key.id),"DeletionDate":seconds(due),"KeyState":"PendingDeletion","PendingWindowInDays":days}),
    )
}

pub(super) fn cancel(tx: &Transaction<'_>, region: &str, key: &Key) -> Result<Value> {
    if key.state != "PendingDeletion" {
        return Err(invalid_state());
    }
    write(
        tx,
        "DELETE FROM aws_kms_pending_deletions WHERE region=? AND key_id=?",
        [region, &key.id],
    )?;
    let saved = read(tx, region, &key.id)?;
    if saved.state != "Disabled" || saved.due.is_some() {
        return Err(Error::internal());
    }
    Ok(json!({"KeyId":arn(region,&key.id)}))
}
