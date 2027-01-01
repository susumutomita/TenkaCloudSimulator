//! Regional CloudWatch samples and alarm state. The caller owns the
//! transaction, including threshold transitions and their incident actions.
use super::{Error, Result, internal, invalid, start_incident};
use rusqlite::{OptionalExtension, Transaction, params};
use std::collections::BTreeMap;
use tenka_sim_core::Host;
use tenka_sim_rules::monitoring::{
    Aggregate, AlarmConfig, AlarmDescribe, AlarmObservation, Datapoint, MetricAlarm, Query, Sample,
    alarm_form, form,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};
mod alarms;
mod document;
mod page;
#[cfg(test)]
mod tests;
pub use alarms::observe_alarm;
pub(crate) use alarms::{delete_alarm, evaluate_all, save_alarm};
pub(crate) use document::float;
pub(crate) use page::describe_alarms;

const SECOND: i64 = 1_000_000_000;
const MINUTE: i64 = 60 * SECOND;
const RETENTION: i64 = 15 * 24 * 60 * MINUTE;
const SAMPLES: i64 = 10_000;

fn timestamp(ns: i128) -> Result<String> {
    OffsetDateTime::from_unix_timestamp_nanos(ns)
        .map_err(|_| internal())?
        .format(&Rfc3339)
        .map_err(|_| internal())
}

pub(crate) fn put(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    namespace: &str,
    samples: &[Sample],
    now: i64,
) -> Result<()> {
    let cutoff = now.saturating_sub(RETENTION);
    tx.execute(
        "DELETE FROM aws_cloudwatch_samples WHERE region=? AND namespace=? AND at_ns<?",
        params![region, namespace, cutoff],
    )?;
    let (scoped, expired): (i64, i64) = tx.query_row(
        "SELECT count(*),count(*) FILTER (WHERE at_ns<?) FROM aws_cloudwatch_samples
         WHERE region=? AND namespace=?",
        params![cutoff, region, namespace],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if expired != 0 {
        return Err(internal());
    }
    let team: i64 = tx.query_row("SELECT count(*) FROM aws_cloudwatch_samples", [], |r| {
        r.get(0)
    })?;
    if samples.len() as i64 > SAMPLES - scoped || samples.len() as i64 > 100_000 - team {
        return Err(invalid("Local retained metric sample quota exceeded."));
    }
    let mut insert = tx.prepare(
        "INSERT INTO aws_cloudwatch_samples(region,namespace,metric,dimensions,unit,at_ns,value)
        VALUES(?,?,?,?,?,?,?)",
    )?;
    for sample in samples {
        if insert.execute(params![
            region,
            namespace,
            sample.name,
            sample.dimensions,
            sample.unit,
            sample.at,
            sample.value
        ])? != 1
        {
            return Err(internal());
        }
    }
    alarms::evaluate_namespace(tx, host, region, namespace, now)
}

pub(crate) fn get(
    tx: &Transaction<'_>,
    region: &str,
    namespace: &str,
    q: &Query,
    now: i64,
) -> Result<Vec<Datapoint>> {
    let start = q.start.max(i128::from(now.saturating_sub(RETENTION)));
    let end = q.end.min(i128::from(i64::MAX));
    if start >= end {
        return Ok(Vec::new());
    }
    if q.period <= 0 {
        return Err(internal());
    }
    let mut query = tx.prepare(
        "SELECT at_ns,unit,value FROM aws_cloudwatch_samples
        WHERE region=? AND namespace=? AND metric=? AND dimensions=? AND at_ns>=? AND at_ns<?
        AND (?='' OR unit=?) ORDER BY at_ns,id",
    )?;
    let mut rows = query.query(params![
        region,
        namespace,
        q.name,
        q.dimensions,
        start as i64,
        end as i64,
        q.unit,
        q.unit
    ])?;
    let mut buckets = BTreeMap::<(i128, String), Aggregate>::new();
    // Retention restricts the rows, not the query's original alignment.
    let origin = q.start.div_euclid(i128::from(SECOND));
    let period = i128::from(q.period);
    while let Some(row) = rows.next()? {
        let ns: i64 = row.get(0)?;
        let elapsed = i128::from(ns.div_euclid(SECOND)) - origin;
        let seconds = origin + elapsed / period * period;
        buckets
            .entry((seconds, row.get(1)?))
            .or_default()
            .add(row.get(2)?);
        if buckets.len() > 1440 {
            return Err(invalid("More than 1440 unit/time datapoints match."));
        }
    }
    buckets
        .into_iter()
        .map(|((secs, unit), a)| Ok(a.point(timestamp(secs * i128::from(SECOND))?, unit, &q.stats)))
        .collect()
}
