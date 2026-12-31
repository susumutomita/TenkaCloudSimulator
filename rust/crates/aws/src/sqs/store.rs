//! Regional Standard queues shared by native SQS and SNS fanout. All
//! mutations, expiry and redrive participate in the caller's transaction.
mod batch;
mod messages;
#[cfg(test)]
mod tests;
pub(crate) use batch::*;
pub(crate) use messages::*;

use super::{Error, Result, internal};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use tenka_sim_core::Host;

#[derive(Debug, Default, Clone, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Queue {
    pub region: String,
    pub name: String,
    pub created: f64,
    pub visibility_timeout: i64,
    pub delay_seconds: i64,
    pub retention_seconds: i64,
    pub redrive: Redrive,
}
#[derive(Debug, Default, Clone, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Redrive {
    pub dead_letter_queue: String,
    pub max_receive_count: i64,
}

pub(crate) fn check(db: &Connection) -> Result<()> {
    if db.query_row(
        "SELECT count(*) FROM aws_sqs_messages m WHERE NOT EXISTS(
        SELECT 1 FROM aws_sqs_queues q WHERE q.region=m.region AND q.name=m.queue)",
        [],
        |r| r.get::<_, i64>(0),
    )? != 0
    {
        return Err(Error(
            "InternalError",
            "SQS state contains orphan messages; preserved for explicit repair".into(),
        ));
    }
    Ok(())
}

fn now(host: &dyn Host) -> f64 {
    host.unix_millis() as f64 / 1000.0
}
fn missing() -> Error {
    Error(
        "AWS.SimpleQueueService.NonExistentQueue",
        "The specified queue does not exist.".into(),
    )
}
fn invalid(message: &str) -> Error {
    Error("InvalidParameterValue", message.into())
}
fn one(changed: usize) -> Result<()> {
    if changed == 1 {
        Ok(())
    } else {
        Err(internal())
    }
}
const SELECT:&str="SELECT q.region,q.name,q.created,q.visibility_timeout,q.delay_seconds,q.retention_seconds,
    COALESCE(r.dead_letter_queue,''),COALESCE(r.max_receive_count,0)
    FROM aws_sqs_queues q LEFT JOIN aws_sqs_redrive r ON r.region=q.region AND r.name=q.name WHERE q.region=?";
fn scan(r: &rusqlite::Row<'_>) -> rusqlite::Result<Queue> {
    Ok(Queue {
        region: r.get(0)?,
        name: r.get(1)?,
        created: r.get(2)?,
        visibility_timeout: r.get(3)?,
        delay_seconds: r.get(4)?,
        retention_seconds: r.get(5)?,
        redrive: Redrive {
            dead_letter_queue: r.get(6)?,
            max_receive_count: r.get(7)?,
        },
    })
}
fn find(db: &Connection, region: &str, name: &str) -> Result<Option<Queue>> {
    Ok(db
        .query_row(&format!("{SELECT} AND q.name=?"), [region, name], scan)
        .optional()?)
}
pub(crate) fn get(db: &Connection, region: &str, name: &str) -> Result<Queue> {
    find(db, region, name)?.ok_or_else(missing)
}
pub(crate) fn list(db: &Connection, region: &str, prefix: &str) -> Result<Vec<Queue>> {
    let mut query = db.prepare(&format!("{SELECT} ORDER BY q.name"))?;
    let mut out = vec![];
    for row in query.query_map([region], scan)? {
        let q = row?;
        if q.name.starts_with(prefix) {
            out.push(q);
        }
    }
    Ok(out)
}
pub(crate) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    mut q: Queue,
) -> Result<Queue> {
    if let Some(old) = find(tx, region, &q.name)? {
        if old.visibility_timeout != q.visibility_timeout
            || old.delay_seconds != q.delay_seconds
            || old.retention_seconds != q.retention_seconds
            || old.redrive != q.redrive
        {
            return Err(Error(
                "QueueNameExists",
                "A queue with this name already exists with different attributes.".into(),
            ));
        }
        return Ok(old);
    }
    if tx.query_row("SELECT count(*) FROM aws_sqs_queues", [], |r| {
        r.get::<_, i64>(0)
    })? >= 1000
    {
        return Err(Error(
            "QueueLimitExceeded",
            "Simulator queue limit reached.".into(),
        ));
    }
    q.region = region.into();
    q.created = now(host);
    one(tx.execute(
        "INSERT INTO aws_sqs_queues VALUES(?,?,?,?,?,?)",
        params![
            region,
            q.name,
            q.created,
            q.visibility_timeout,
            q.delay_seconds,
            q.retention_seconds
        ],
    )?)?;
    if q.redrive != Redrive::default() {
        let dead = &q.redrive.dead_letter_queue;
        if dead == &q.name || find(tx, region, dead)?.is_none() {
            return Err(Error(
                "InvalidAttributeValue",
                "RedrivePolicy: the dead-letter queue does not exist in this Region.".into(),
            ));
        }
        tx.execute("INSERT INTO aws_sqs_redrive(region,name,dead_letter_queue,max_receive_count) VALUES(?,?,?,?)",
            params![region,q.name,dead,q.redrive.max_receive_count])?;
    }
    Ok(q)
}
pub(crate) fn delete(tx: &Transaction<'_>, region: &str, name: &str) -> Result<()> {
    let n = tx.execute(
        "DELETE FROM aws_sqs_queues WHERE region=? AND name=?",
        [region, name],
    )?;
    if n == 0 {
        return Err(missing());
    }
    one(n)?;
    tx.execute(
        "DELETE FROM aws_sqs_messages WHERE region=? AND queue=?",
        [region, name],
    )?;
    Ok(())
}
fn active(tx: &Transaction<'_>, host: &dyn Host, region: &str, name: &str) -> Result<(Queue, f64)> {
    let q = get(tx, region, name)?;
    let time = now(host);
    tx.execute(
        "DELETE FROM aws_sqs_messages WHERE region=? AND queue=? AND sent<=?",
        params![region, name, time - q.retention_seconds as f64],
    )?;
    Ok((q, time))
}
pub(crate) fn counts(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    name: &str,
) -> Result<(i64, i64)> {
    let (_, time) = active(tx, host, region, name)?;
    Ok(tx.query_row(
        "SELECT COALESCE(SUM(CASE WHEN visible<=? THEN 1 ELSE 0 END),0),
        COALESCE(SUM(CASE WHEN visible>? AND receive_count>0 THEN 1 ELSE 0 END),0)
        FROM aws_sqs_messages WHERE region=? AND queue=?",
        params![time, time, region, name],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?)
}
