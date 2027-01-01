//! Cost Explorer keeps two full samples of a day for its forecast. Before it
//! drops the older ones, keep the last amount of each membership interval for
//! Billing Conductor: two samples between the same events of the organization
//! have the same members, also for groups that are created later.
use super::{DAY, Fault, Result, Sample, validate};
use rusqlite::{OptionalExtension, Transaction, params};

fn exists(tx: &Transaction<'_>, table: &str) -> Result<bool> {
    Ok(tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?)",
        [table],
        |row| row.get(0),
    )?)
}

/// What a sample costs in millionths of a US dollar. Both bounds are checked,
/// so the sum stays far below the largest integer.
fn cost(sample: &Sample) -> i64 {
    sample
        .buckets
        .iter()
        .map(|bucket| bucket.bytes * sample.rate)
        .sum()
}

pub(super) fn keep(tx: &Transaction<'_>, day: i64) -> Result<()> {
    if !exists(tx, "aws_conductor_observations")? {
        return Ok(());
    }
    tx.execute(
        "DELETE FROM aws_conductor_observations WHERE day<?",
        [day - 30 * DAY],
    )?;
    // The newest two stay with Cost Explorer.
    let Some(before) = tx
        .query_row(
            "SELECT observed FROM aws_ce_observations WHERE observed>=? ORDER BY observed DESC LIMIT 1 OFFSET 1",
            [day],
            |row| row.get::<_, i64>(0),
        )
        .optional()?
    else {
        return Ok(());
    };
    let mut query = tx.prepare(
        "SELECT observed,rate,buckets FROM aws_ce_observations WHERE observed>=? AND observed<? ORDER BY observed",
    )?;
    let mut rows = query.query([day, before])?;
    let mut samples = Vec::new();
    while let Some(row) = rows.next()? {
        let sample = Sample {
            at: row.get(0)?,
            rate: row.get(1)?,
            buckets: serde_json::from_str(&row.get::<_, String>(2)?)?,
        };
        validate(&sample.buckets)?;
        if !(1..=1_000_000).contains(&sample.rate) {
            return Err(Fault::Storage);
        }
        samples.push(sample);
    }
    if samples.is_empty() || !exists(tx, "aws_org_events")? {
        return Ok(());
    }
    for sample in samples {
        tx.execute(
            "INSERT INTO aws_conductor_observations(day,start_event,end_event,observed,micros) VALUES(?1,
               coalesce((SELECT max(at) FROM aws_org_events WHERE at<=?2*1000),-1),
               coalesce((SELECT max(at) FROM aws_org_events WHERE at<=?2*1000+999),-1),?2,?3)
             ON CONFLICT(day,start_event,end_event) DO UPDATE SET observed=excluded.observed,micros=excluded.micros",
            params![day, sample.at, cost(&sample)],
        )?;
    }
    Ok(())
}
