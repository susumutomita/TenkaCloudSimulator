//! Execute one CloudWatch Logs mutation in the caller's authorized transaction.
use super::{Error, Input, Result};
use rusqlite::{Connection, OptionalExtension, Transaction};
use serde_json::{Value, json};
use tenka_sim_core::{Host, id};
use tenka_sim_rules::{aws::REGIONS, logs::store as rules};
#[cfg(test)]
mod tests;

fn refusal((code, message): rules::Refusal) -> Error {
    Error(code, message.into())
}
fn missing() -> Error {
    refusal(rules::MISSING)
}
pub(super) fn exactly_one(count: usize) -> Result<()> {
    if count != 1 {
        return Err(Error::internal());
    }
    Ok(())
}

pub(super) fn write(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    op: &str,
    input: &Input,
) -> Result<Option<Value>> {
    if !REGIONS.contains(&region) {
        return Err(Error::invalid("Unsupported simulator region."));
    }
    let group = input.log_group_name.as_str();
    let stream = input.log_stream_name.as_str();
    match op {
        "CreateLogGroup" => create_group(tx, host, region, group)?,
        "DeleteLogGroup" => {
            rules::names(group, None, false).map_err(Error::invalid)?;
            if tx.execute(
                "DELETE FROM aws_logs_groups WHERE region=? AND name=?",
                (region, group),
            )? == 0
            {
                return Err(missing());
            }
        }
        "PutRetentionPolicy" | "DeleteRetentionPolicy" => {
            rules::names(group, None, false).map_err(Error::invalid)?;
            set_retention(tx, region, group, input.retention_in_days)?;
        }
        "CreateLogStream" => create(tx, host, region, group, Some(stream))?,
        "DeleteLogStream" => {
            rules::names(group, Some(stream), false).map_err(Error::invalid)?;
            delete_stream(tx, region, group, stream)?;
        }
        "PutLogEvents" => {
            rules::names(group, Some(stream), false).map_err(Error::invalid)?;
            return ingest(tx, host.unix_millis(), region, input).map(Some);
        }
        _ => return Err(Error::internal()),
    }
    Ok(None)
}

pub(crate) fn create_group(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    group: &str,
) -> Result<()> {
    if !REGIONS.contains(&region) {
        return Err(Error::invalid("Unsupported simulator region."));
    }
    create(tx, host, region, group, None)
}

pub(super) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    group: &str,
    stream: Option<&str>,
) -> Result<()> {
    rules::names(group, stream, true).map_err(Error::invalid)?;
    let sql = "SELECT EXISTS(SELECT 1 FROM aws_logs_groups WHERE region=?1 AND name=?2),
        EXISTS(SELECT 1 FROM aws_logs_streams WHERE region=?1 AND group_name=?2 AND name=?3),
        (SELECT count(*) FROM aws_logs_groups),(SELECT count(*) FROM aws_logs_streams)";
    let snapshot = tx.query_row(sql, (region, group, stream.unwrap_or_default()), |r| {
        Ok(rules::Catalog {
            group_exists: r.get(0)?,
            stream_exists: r.get(1)?,
            group_count: r.get(2)?,
            stream_count: r.get(3)?,
        })
    })?;
    snapshot.admit(stream.is_some()).map_err(refusal)?;
    let generation = id::random_text(host).map_err(|_| Error::internal())?;
    let now = host.unix_millis();
    let n = if let Some(name) = stream {
        tx.execute(
            "INSERT INTO aws_logs_streams VALUES(?,?,?,?,?)",
            (region, group, name, generation, now),
        )?
    } else {
        tx.execute(
            "INSERT INTO aws_logs_groups VALUES(?,?,?,?)",
            (region, group, generation, now),
        )?
    };
    exactly_one(n)
}

/// The stream for the events of a service, made when it is absent.
pub(crate) fn ensure_stream(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    group: &str,
    stream: &str,
) -> Result<()> {
    match create(tx, host, region, group, Some(stream)) {
        Err(Error("ResourceAlreadyExistsException", _)) => Ok(()),
        made => made,
    }
}

/// Write one event of a service at the time of this process.
pub(crate) fn put_event(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    group: &str,
    stream: &str,
    message: &str,
) -> Result<()> {
    let now = host.unix_millis();
    let events = [super::input::InputEvent {
        timestamp: now,
        message: message.into(),
    }];
    let plan = rules::plan(&events, |e| e.timestamp, |e| e.message.as_str(), now, None)
        .map_err(Error::invalid)?;
    append(tx, now, region, group, stream, &events, &plan)
}

fn delete_stream(tx: &Transaction<'_>, region: &str, group: &str, stream: &str) -> Result<()> {
    let args = (region, group, stream);
    let present: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_logs_streams WHERE region=? AND group_name=? AND name=?)",
        args,
        |r| r.get(0),
    )?;
    if !present {
        return Err(missing());
    }
    exactly_one(tx.execute(
        "DELETE FROM aws_logs_streams WHERE region=? AND group_name=? AND name=?",
        args,
    )?)?;
    // An affected stream row alone does not prove the cascade ran.
    let sql = "SELECT EXISTS(SELECT 1 FROM aws_logs_streams WHERE region=?1 AND group_name=?2 AND name=?3)
        OR EXISTS(SELECT 1 FROM aws_logs_events WHERE region=?1 AND group_name=?2 AND stream_name=?3)";
    if tx.query_row(sql, args, |r| r.get(0))? {
        return Err(Error::internal());
    }
    Ok(())
}

pub(crate) fn set_retention(
    tx: &Transaction<'_>,
    region: &str,
    group: &str,
    days: Option<i64>,
) -> Result<()> {
    if let Some(days) = days {
        rules::retention(days).map_err(Error::invalid)?;
    }
    let exists: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_logs_groups WHERE region=? AND name=?)",
        (region, group),
        |r| r.get(0),
    )?;
    if !exists {
        return Err(missing());
    }
    if let Some(days) = days {
        let sql = "INSERT INTO aws_logs_retention(region,name,days) VALUES(?,?,?)
            ON CONFLICT(region,name) DO UPDATE SET days=excluded.days";
        exactly_one(tx.execute(sql, (region, group, days))?)?;
    } else {
        tx.execute(
            "DELETE FROM aws_logs_retention WHERE region=? AND name=?",
            (region, group),
        )?;
    }
    Ok(())
}

pub(crate) fn expire(db: &Connection, now: i64) -> Result<()> {
    let sql = "DELETE FROM aws_logs_events WHERE id IN (SELECT e.id FROM aws_logs_retention r
        JOIN aws_logs_events e ON e.region=r.region AND e.group_name=r.name WHERE e.timestamp<?-r.days*?)";
    db.execute(sql, (now, rules::DAY))?;
    Ok(())
}

fn ingest(tx: &Transaction<'_>, now: i64, region: &str, input: &Input) -> Result<Value> {
    let group = &input.log_group_name;
    let stream = &input.log_stream_name;
    let events = &input.log_events;
    let days = tx
        .query_row(
            "SELECT days FROM aws_logs_retention WHERE region=? AND name=?",
            (region, group),
            |r| r.get(0),
        )
        .optional()?;
    let plan = rules::plan(events, |e| e.timestamp, |e| e.message.as_str(), now, days)
        .map_err(Error::invalid)?;
    append(tx, now, region, group, stream, events, &plan)?;
    let mut rejected = json!({});
    if plan.old > 0 {
        rejected["tooOldLogEventEndIndex"] = plan.old.into();
    }
    if plan.accepted.start > plan.old {
        rejected["expiredLogEventEndIndex"] = plan.accepted.start.into();
    }
    if plan.accepted.end < events.len() {
        rejected["tooNewLogEventStartIndex"] = plan.accepted.end.into();
    }
    if plan.accepted.len() == events.len() {
        Ok(json!({}))
    } else {
        Ok(json!({"rejectedLogEventsInfo":rejected}))
    }
}

// Used by both the service API and automatic function logging. Admission
// happens first because only the service API applies a retention cutoff.
pub(super) fn append(
    tx: &Transaction<'_>,
    now: i64,
    region: &str,
    group: &str,
    stream: &str,
    events: &[super::input::InputEvent],
    plan: &rules::Plan,
) -> Result<()> {
    tx.query_row(
        "SELECT generation FROM aws_logs_streams WHERE region=? AND group_name=? AND name=?",
        (region, group, stream),
        |r| r.get::<_, String>(0),
    )
    .optional()?
    .ok_or_else(missing)?;
    let sql = "SELECT count(*),coalesce(sum(length(CAST(message AS BLOB))),0) FROM aws_logs_events";
    let (count, stored) = tx.query_row(sql, [], |r| Ok((r.get(0)?, r.get(1)?)))?;
    plan.capacity(count, stored).map_err(refusal)?;
    let sql =
        "INSERT INTO aws_logs_events(region,group_name,stream_name,timestamp,ingested,message)
        VALUES(?,?,?,?,?,?)";
    let mut insert = tx.prepare(sql)?;
    for event in &events[plan.accepted.clone()] {
        exactly_one(insert.execute((
            region,
            group,
            stream,
            event.timestamp,
            now,
            &event.message,
        ))?)?;
    }
    Ok(())
}
