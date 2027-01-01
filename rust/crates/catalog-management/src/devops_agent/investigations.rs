//! Investigations of local CloudWatch alarms. Each compares the last complete
//! minute of samples with the threshold, and keeps what it found.
use super::{MODEL, SPACE, TASK, invalid, json};
use rusqlite::{OptionalExtension, Transaction, params};
use tenka_sim_aws_catalog::{
    agent_records::{self, find, missing},
    attach::{self, AlarmObservation, Input, text},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::{self, Raw},
    references::Result,
    store::{Row, write::exactly_one},
    value::{Canonical, Failure, stamp},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(super) const COMPLETED: &str = "COMPLETED";
const DESCRIBE_ALARM: &str = "cloudwatch:DescribeAlarms";

/// The ARN that a task asks to investigate.
fn source(input: &Fields) -> Option<&str> {
    let source = text(input, "description").strip_prefix("Investigate ")?;
    source.starts_with("arn:").then_some(source)
}

/// The name of a local alarm of the Region.
fn alarm<'a>(q: &Lookup<'_, '_, '_, '_>, source: &'a str) -> Option<&'a str> {
    source.strip_prefix(&format!(
        "arn:aws:cloudwatch:{}:{}:alarm:",
        q.call.region, q.env.account
    ))
}

/// Check the permission on the alarm before every create, also if its client
/// token was used. The creation itself checks the permission on the space.
pub(super) fn preflight(q: &mut Lookup<'_, '_, '_, '_>) -> Result<()> {
    if q.call.name != "CreateBacklogTask" {
        return Ok(());
    }
    let input = q.input;
    let Some(source) = source(input) else {
        return Ok(());
    };
    let named = alarm(q, source).is_some_and(|name| {
        name.len() <= 255
            && !name.trim().is_empty()
            && name.bytes().all(|b| (b' '..=b'~').contains(&b))
    });
    if !named || text(input, "taskType") != "INVESTIGATION" {
        return Err(invalid(
            "Use INVESTIGATION with one local CloudWatch alarm ARN in this account and Region.",
        )
        .into());
    }
    Ok(q.auth.action(DESCRIBE_ALARM, source)?)
}

fn string(text: &str) -> Raw {
    Raw::String(text.into())
}

/// What was seen and what it means, as the text of two documents.
pub(super) fn findings(
    source: &str,
    seen: &AlarmObservation,
) -> std::result::Result<(String, String), Failure> {
    let time = |nanos: i64| {
        OffsetDateTime::from_unix_timestamp_nanos(nanos.into())
            .map(|time| Raw::String(stamp::format(time)))
            .map_err(|_| internal())
    };
    let float = |value: f64| Canonical::Float(value).stored().map_err(|_| internal());
    let evidence = Fields::from([
        ("alarmArn".into(), string(source)),
        ("namespace".into(), string(&seen.namespace)),
        ("metricName".into(), string(&seen.metric_name)),
        ("statistic".into(), string(&seen.statistic)),
        ("unit".into(), string(&seen.unit)),
        ("start".into(), time(seen.start)?),
        ("end".into(), time(seen.end)?),
        (
            "sampleCount".into(),
            Raw::Number(seen.sample_count.to_string()),
        ),
        ("value".into(), seen.value.map_or(Ok(Raw::Null), float)?),
    ]);
    let finding = Fields::from([
        ("state".into(), string(&seen.state)),
        (
            "comparisonOperator".into(),
            string(&seen.comparison_operator),
        ),
        ("threshold".into(), float(seen.threshold)?),
    ]);
    Ok((json(&Raw::Object(evidence))?, json(&Raw::Object(finding))?))
}

/// Investigate the alarm that a new task names. The result refers to the task,
/// which is inserted next in the same transaction.
pub(super) fn record(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    let Some(source) = source(q.input) else {
        return Ok(());
    };
    let created = OffsetDateTime::parse(text(&row.document, "createdAt"), &Rfc3339)
        .map_err(|_| internal())?;
    let name = alarm(q, source).unwrap_or(source);
    let seen = attach::platform(q)
        .alarm(tx, &row.region, name, created)?
        .ok_or_else(|| missing("alarm", source))?;
    let (evidence, finding) = findings(source, &seen)?;
    let id = attach::issue(q, "uuid")?;
    exactly_one(tx.execute(
        "INSERT INTO aws_devops_investigations(task,execution,source,evidence,finding) VALUES(?,?,?,?,?)",
        params![row.arn, id, source, evidence, finding],
    ))?;
    row.document.insert("status".into(), string(COMPLETED));
    row.document.insert("executionId".into(), Raw::String(id));
    Ok(())
}

pub(super) fn executions(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    super::reads(q, |q, space| {
        let task = find(q, q.db, TASK, &space.id, text(q.input, "taskId"))?;
        let held = |member: &str| task.document.get(member).cloned().unwrap_or(Raw::Null);
        let execution = match text(&task.document, "executionId") {
            "" => None,
            id => Some(Fields::from([
                ("agentSpaceId".into(), string(&space.id)),
                ("executionId".into(), string(id)),
                ("agentSubTask".into(), string("CloudWatchAlarm")),
                ("createdAt".into(), held("createdAt")),
                ("updatedAt".into(), held("updatedAt")),
                ("executionStatus".into(), string("STOPPED")),
            ])),
        };
        let items = execution.into_iter().collect();
        agent_records::page(q, input, "executions", items, |_| 1, false, Fields::clone)
    })
}

/// A record of the journal: its place, its type and its content.
type Entry = (i64, &'static str, String);

/// Nothing of an execution is read before the caller has also passed the
/// current policy of its alarm.
pub(super) fn journal(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    agent_records::authorize(q, SPACE, "agentSpaceId")?;
    let space = text(q.input, "agentSpaceId");
    let id = text(q.input, "executionId");
    let (task, source, created): (String, String, String) =
        q.db.query_row(
            "SELECT i.task,i.source,json_extract(t.document,'$.createdAt')
             FROM aws_devops_investigations i JOIN aws_catalog_resources t ON t.arn=i.task
             WHERE i.execution=? AND t.service=? AND t.kind=? AND t.parent=? AND t.region=?",
            params![id, MODEL, TASK, space, q.call.region],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )
        .optional()?
        .ok_or_else(|| missing("execution", id))?;
    q.auth.action(DESCRIBE_ALARM, &source)?;
    let (evidence, finding) = q
        .db
        .query_row(
            "SELECT evidence,finding FROM aws_devops_investigations WHERE task=? AND execution=? AND source=?",
            params![task, id, source],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .optional()?
        .ok_or_else(|| missing("execution", id))?;
    let mut records: Vec<Entry> = vec![(1, "EVIDENCE", evidence), (2, "FINDING", finding)];
    if let Some(wanted) = q.input.get("recordType") {
        records.retain(|(_, kind, _)| *wanted == string(kind));
    }
    let mut shown = Vec::new();
    for (place, kind, content) in records {
        let content = raw::json_object(content.as_bytes()).map_err(|_| internal())?;
        let view = Fields::from([
            ("agentSpaceId".into(), string(space)),
            ("executionId".into(), string(id)),
            ("createdAt".into(), string(&created)),
            ("recordType".into(), string(kind)),
            ("recordId".into(), Raw::String(format!("{id}-{kind}"))),
            ("content".into(), Raw::Object(content)),
        ]);
        shown.push((place, view));
    }
    let descending = text(q.input, "order") != "ASC";
    let view = |(_, view): &(i64, Fields)| view.clone();
    let out = agent_records::page(q, input, "records", shown, |(at, _)| *at, descending, view)?;
    attach::output(q, out)
}
