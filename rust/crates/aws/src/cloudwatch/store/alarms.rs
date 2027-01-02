use super::*;
use document::{encode, read, reason};
use tenka_sim_core::id::random_hex;

fn write(tx: &Transaction<'_>, statement: &str, args: impl rusqlite::Params) -> Result<()> {
    let before = tx.total_changes();
    if tx.execute(statement, args)? != 1 || tx.total_changes() != before + 1 {
        return Err(internal());
    }
    Ok(())
}
fn save(tx: &Transaction<'_>, region: &str, a: &MetricAlarm, create: bool) -> Result<()> {
    let data = encode(a)?;
    if create {
        write(
            tx,
            "INSERT INTO aws_cloudwatch_alarms(region,name,generation,document) VALUES(?,?,?,?)",
            params![region, a.alarm_name, a.generation, data],
        )?;
    } else {
        write(
            tx,
            "UPDATE aws_cloudwatch_alarms SET document=? WHERE region=? AND name=? AND generation=?",
            params![data, region, a.alarm_name, a.generation],
        )?;
    }
    let saved: String = tx.query_row(
        "SELECT document FROM aws_cloudwatch_alarms
        WHERE region=? AND name=? AND generation=?",
        [region, &a.alarm_name, &a.generation],
        |r| r.get(0),
    )?;
    if saved != data {
        return Err(internal());
    }
    Ok(())
}

pub(crate) fn save_alarm(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    config: AlarmConfig,
    now: i64,
) -> Result<()> {
    let old = read(tx, region, &config.alarm_name)?;
    let create = old.is_none();
    let at = timestamp(now.into())?;
    let mut a = if let Some(a) = old {
        a
    } else {
        let (scoped, total): (i64, i64) = tx.query_row(
            "SELECT count(*) FILTER (WHERE region=?), count(*) FROM aws_cloudwatch_alarms",
            [region],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        if scoped >= 100 || total >= 1000 {
            return Err(Error(
                "LimitExceeded",
                "Local alarm limits are 100 per Region and 1000 per team.".into(),
            ));
        }
        MetricAlarm {
            alarm_arn: alarm_form::alarm_arn(region, &config.alarm_name),
            generation: random_hex::<16>(host).map_err(|_| internal())?,
            state_value: "INSUFFICIENT_DATA".into(),
            state_reason: "No completed local minute has been evaluated.".into(),
            state_reason_data: r#"{"version":"1.0","reason":"created"}"#.into(),
            state_updated_timestamp: at.clone(),
            state_transitioned_timestamp: at.clone(),
            ..Default::default()
        }
    };
    a.config = config;
    a.alarm_configuration_updated_timestamp = at;
    save(tx, region, &a, create)
}

pub(crate) fn delete_alarm(tx: &Transaction<'_>, region: &str, name: &str) -> Result<()> {
    let a = read(tx, region, name)?
        .ok_or_else(|| Error("ResourceNotFound", "The named alarm does not exist.".into()))?;
    write(
        tx,
        "DELETE FROM aws_cloudwatch_alarms WHERE region=? AND name=? AND generation=?",
        [region, name, &a.generation],
    )?;
    let remaining: i64 = tx.query_row(
        "SELECT count(*) FROM aws_cloudwatch_alarms WHERE region=? AND name=?",
        [region, name],
        |r| r.get(0),
    )?;
    if remaining != 0 {
        return Err(internal());
    }
    Ok(())
}

/// Observe without altering timestamps, state or incident history.
pub fn observe_alarm(
    tx: &Transaction<'_>,
    region: &str,
    name: &str,
    now: i64,
) -> Result<AlarmObservation> {
    let a = read(tx, region, name)?
        .ok_or_else(|| Error("ResourceNotFound", "The named alarm does not exist.".into()))?;
    measure(tx, region, &a, now)
}
fn measure(
    tx: &Transaction<'_>,
    region: &str,
    a: &MetricAlarm,
    now: i64,
) -> Result<AlarmObservation> {
    let end = now
        .checked_sub(now.rem_euclid(MINUTE))
        .ok_or_else(internal)?;
    let start = end.checked_sub(MINUTE).ok_or_else(internal)?;
    let mut query = tx.prepare(
        "SELECT value FROM aws_cloudwatch_samples WHERE region=? AND namespace=?
        AND metric=? AND dimensions=? AND unit=? AND at_ns>=? AND at_ns<? ORDER BY at_ns,id",
    )?;
    let mut rows = query.query(params![
        region,
        a.namespace,
        a.metric_name,
        a.dimensions_json,
        a.unit,
        start,
        end
    ])?;
    let mut data = Aggregate::default();
    while let Some(row) = rows.next()? {
        data.add(row.get(0)?);
    }
    data.observation(&a.config, start, end).ok_or_else(internal)
}

pub(super) fn evaluate(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    mut a: MetricAlarm,
    now: i64,
    performed: &mut usize,
) -> Result<MetricAlarm> {
    let observation = measure(tx, region, &a, now)?;
    let (text, data) = reason(&observation)?;
    let changed = a.state_value != observation.state;
    if changed || text != a.state_reason || data != a.state_reason_data {
        let at = timestamp(now.into())?;
        if changed {
            a.state_transitioned_timestamp = at.clone();
        }
        a.state_value = observation.state;
        a.state_reason = text;
        a.state_reason_data = data;
        a.state_updated_timestamp = at;
        save(tx, region, &a, false)?;
        if changed && a.state_value == "ALARM" && a.actions_enabled {
            for plan in &a.alarm_actions {
                start_incident(tx, host, &a.alarm_arn, plan, *performed)?;
                *performed += 1;
            }
        }
    }
    Ok(a)
}
pub(super) fn names(tx: &Transaction<'_>, region: &str) -> Result<Vec<String>> {
    let mut query =
        tx.prepare("SELECT name FROM aws_cloudwatch_alarms WHERE region=? ORDER BY name")?;
    Ok(query
        .query_map([region], |r| r.get(0))?
        .collect::<rusqlite::Result<_>>()?)
}
pub(super) fn evaluate_namespace(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    namespace: &str,
    now: i64,
) -> Result<()> {
    let mut performed = 0;
    for name in names(tx, region)? {
        let a = read(tx, region, &name)?.ok_or_else(internal)?;
        if a.namespace == namespace {
            evaluate(tx, host, region, a, now, &mut performed)?;
        }
    }
    Ok(())
}

pub(crate) fn evaluate_all(
    tx: &Transaction<'_>,
    host: &dyn Host,
    now: i64,
    with_actions: bool,
) -> Result<()> {
    let mut query =
        tx.prepare("SELECT region,name FROM aws_cloudwatch_alarms ORDER BY region,name")?;
    let keys = query
        .query_map([], |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    if keys.len() > 1000 {
        return Err(internal());
    }
    let mut performed = 0;
    for (region, name) in keys {
        let a = read(tx, &region, &name)?.ok_or_else(internal)?;
        if with_actions != a.alarm_actions.is_empty() {
            evaluate(tx, host, &region, a, now, &mut performed)?;
        }
    }
    Ok(())
}
