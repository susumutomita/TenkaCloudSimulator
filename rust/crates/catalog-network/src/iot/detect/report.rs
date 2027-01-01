//! What the operator reports for a device. Every value is one datapoint,
//! already aggregated over the durationSeconds of the behaviors that use its
//! metric, and is judged at once.
use super::criteria::{Range, Verdict, items, judge};
use super::cutoff;
use crate::iot::{millis, registered};
use http::StatusCode;
use rusqlite::{Transaction, params};
use serde::Serialize;
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_aws_catalog::{
    attach::text,
    control::{self, Body, Desk, Stop, refused},
    dispatch::Fields,
    operator::quote,
    raw::{self, Raw},
    store::Row,
    value,
};

/// Violation events per Region, a simulator choice. The oldest go first.
const EVENTS: i64 = 10_000;

struct Report {
    region: String,
    thing: String,
    metrics: Fields,
}

fn parse(value: &Raw) -> Option<Report> {
    let members = control::members(value, &["region", "thingName", "metrics"])?;
    Some(Report {
        region: control::text(members.get("region"))?,
        thing: control::text(members.get("thingName"))?,
        metrics: match members.get("metrics") {
            None => Fields::new(),
            Some(Raw::Object(metrics)) => metrics.clone(),
            Some(_) => return None,
        },
    })
}

/// What one report did to one behavior that covers the thing.
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Outcome {
    security_profile_name: String,
    behavior_name: String,
    result: &'static str,
    #[serde(skip_serializing_if = "String::is_empty")]
    reason: String,
    /// The violation that is active after the report.
    #[serde(skip_serializing_if = "String::is_empty")]
    violation_id: String,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Answer<'a> {
    behaviors: Vec<Outcome>,
    unused_metrics: BTreeSet<&'a String>,
}

/// A reported value in the official MetricValue shape.
fn metric(desk: &Desk<'_>, name: &str, sent: &Raw) -> Result<Fields, Stop> {
    let bad = |message: String| refused(StatusCode::BAD_REQUEST, message);
    let at = format!("metrics.{name}");
    if !matches!(sent, Raw::Object(_)) {
        return Err(bad(format!("{at} must be an object")));
    }
    let service = desk
        .services
        .services()
        .iter()
        .find(|service| service.definition().model == "iot")
        .ok_or_else(|| bad("the simulator does not serve AWS IoT".into()))?;
    let value = value::decode(service.model(), "MetricValue", sent, &at, &BTreeMap::new())
        .and_then(|value| Ok(value.stored()?))
        .map_err(|failure| bad(failure.fault.message))?;
    let value = match value {
        Raw::Object(value) if value.len() == 1 => value,
        _ => {
            return Err(bad(format!(
                "{at} must have exactly one of count, number, numbers, strings, cidrs and ports"
            )));
        }
    };
    for item in items(&value, "cidrs") {
        Range::read(item).map_err(|reason| bad(format!("{at}: {reason}")))?;
    }
    Ok(value)
}

/// One behavior that covers a thing through one target, with the alarm state
/// that it left. A state of an earlier definition does not count, so a
/// changed behavior starts anew.
struct Coverage {
    profile: String,
    name: String,
    target: String,
    group: Option<String>,
    definition: String,
    state: Alarm,
}

#[derive(Clone, Debug, PartialEq)]
pub(super) struct Alarm {
    pub breaches: i64,
    pub clears: i64,
    pub violation: String,
    pub started: i64,
}

const COVERAGE: &str = "SELECT t.profile,p.name,t.target,m.group_id,b.value,
    coalesce(s.breaches,0),coalesce(s.clears,0),coalesce(s.violation,''),coalesce(s.started,0)
    FROM aws_iot_profile_targets t
    JOIN aws_catalog_resources p ON p.arn=t.profile
    JOIN json_each(p.document,'$.behaviors') b
    LEFT JOIN aws_catalog_resources g ON g.arn=t.thing_group
    LEFT JOIN aws_iot_group_members m ON m.region=t.region AND m.group_id=g.id AND m.thing_id=?
    LEFT JOIN aws_iot_behavior_states s ON s.profile=t.profile AND s.thing=? AND s.definition=b.value
    WHERE t.region=? AND (t.thing_group IS NULL OR m.thing_id IS NOT NULL) ORDER BY t.seq,b.key";

/// The behaviors that apply to a thing. A profile that covers it through
/// several targets counts once, by its first attachment.
fn covering(tx: &Transaction<'_>, region: &str, thing: &Row) -> Result<Vec<Coverage>, Stop> {
    let mut statement = tx.prepare(COVERAGE)?;
    let rows = statement.query_map(params![thing.id, thing.arn, region], |row| {
        Ok(Coverage {
            profile: row.get(0)?,
            name: row.get(1)?,
            target: row.get(2)?,
            group: row.get(3)?,
            definition: row.get(4)?,
            state: Alarm {
                breaches: row.get(5)?,
                clears: row.get(6)?,
                violation: row.get(7)?,
                started: row.get(8)?,
            },
        })
    })?;
    let mut first = BTreeMap::<String, String>::new();
    let mut found = Vec::new();
    for row in rows {
        let row = row?;
        let target = first
            .entry(row.profile.clone())
            .or_insert_with(|| row.target.clone());
        if *target == row.target {
            found.push(row);
        }
    }
    Ok(found)
}

/// How many consecutive datapoints a change of the alarm needs.
#[derive(Clone, Copy)]
pub(super) struct Needed {
    pub alarm: i64,
    pub clear: i64,
}

fn needed(behavior: &Fields) -> Needed {
    let of = |member| match behavior.get("criteria") {
        Some(Raw::Object(criteria)) => crate::iot::number(criteria, member).unwrap_or(1),
        _ => 1,
    };
    Needed {
        alarm: of("consecutiveDatapointsToAlarm"),
        clear: of("consecutiveDatapointsToClear"),
    }
}

/// Count one datapoint. The event and its violation are what it changed.
/// `fresh` is the identifier that a new violation gets.
pub(super) fn count(
    before: &Alarm,
    normal: bool,
    needed: Needed,
    fresh: &str,
    now: i64,
) -> (Alarm, Option<(&'static str, String)>) {
    let mut after = before.clone();
    if normal {
        (after.breaches, after.clears) = (0, before.clears + 1);
        if !before.violation.is_empty() && after.clears >= needed.clear {
            let ended = std::mem::take(&mut after.violation);
            return (after, Some(("alarm-cleared", ended)));
        }
        return (after, None);
    }
    (after.breaches, after.clears) = (before.breaches + 1, 0);
    if before.violation.is_empty() && after.breaches >= needed.alarm {
        (after.violation, after.started) = (fresh.into(), now);
        return (after, Some(("in-alarm", fresh.into())));
    }
    (after, None)
}

/// Judge a report against the behaviors of every security profile that covers
/// the thing, and move their alarms.
pub(super) fn report(desk: &mut Desk<'_>, body: &Body<'_>) -> Result<Vec<u8>, Stop> {
    let report = body.read(parse)?;
    let region = report.region.as_str();
    desk.serves(region)?;
    if report.metrics.is_empty() {
        let message = "metrics must report at least one metric.";
        return Err(refused(StatusCode::BAD_REQUEST, message));
    }
    let mut values = BTreeMap::new();
    for (name, sent) in &report.metrics {
        values.insert(name, metric(desk, name, sent)?);
    }
    let time = desk.clock();
    let now = millis(time);
    let tx = desk.db.unchecked_transaction()?;
    let arn = format!(
        "arn:aws:iot:{region}:{}:thing/{}",
        desk.account, report.thing
    );
    let thing = registered(&tx, region, desk.account, &arn, "thing")?;
    let mut answer = Answer {
        behaviors: Vec::new(),
        unused_metrics: values.keys().copied().collect(),
    };
    for covered in covering(&tx, region, &thing)? {
        let behavior =
            raw::json_object(covered.definition.as_bytes()).map_err(|_| Stop::Internal)?;
        let metric = text(&behavior, "metric");
        let mut outcome = Outcome {
            security_profile_name: covered.name.clone(),
            behavior_name: text(&behavior, "name").into(),
            result: "NOT_EVALUATED",
            reason: String::new(),
            violation_id: covered.state.violation.clone(),
        };
        let value = values.get_key_value(&metric.to_owned());
        let verdict = match value {
            Some((name, value)) => {
                answer.unused_metrics.remove(name);
                judge(&behavior, value)
            }
            None => Verdict::Unknown(format!("the report has no metric {}", quote(metric))),
        };
        outcome.result = match verdict {
            Verdict::Normal => "NORMAL",
            Verdict::Breaching => "BREACHING",
            Verdict::Unknown(reason) => {
                outcome.reason = reason;
                answer.behaviors.push(outcome);
                continue;
            }
        };
        let Some((_, value)) = value else { continue };
        let value = raw::encode(&Raw::Object(value.clone())).map_err(|_| Stop::Internal)?;
        let value = String::from_utf8(value).map_err(|_| Stop::Internal)?;
        let fresh = desk.issue("hex:32")?;
        let normal = outcome.result == "NORMAL";
        let (after, event) = count(&covered.state, normal, needed(&behavior), &fresh, now);
        if let Some((kind, violation)) = event {
            tx.execute(
                "INSERT INTO aws_iot_violation_events(region,id,kind,thing,profile,definition,value,at) VALUES(?,?,?,?,?,?,?,?)",
                params![region, violation, kind, thing.arn, covered.profile, covered.definition, value, now],
            )?;
        }
        // last and value describe the last abnormal datapoint.
        tx.execute(
            "INSERT INTO aws_iot_behavior_states(region,profile,target,thing,group_id,thing_id,behavior,definition,breaches,clears,violation,started,last,value)
            VALUES(?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13,?14) ON CONFLICT(profile,behavior,thing) DO UPDATE SET
            target=?3,group_id=?5,definition=?8,breaches=?9,clears=?10,violation=?11,started=?12,
            last=CASE WHEN ?9>0 THEN ?13 ELSE last END,value=CASE WHEN ?9>0 THEN ?14 ELSE value END",
            params![
                region, covered.profile, covered.target, thing.arn, covered.group, thing.id,
                outcome.behavior_name, covered.definition, after.breaches, after.clears,
                after.violation, after.started, now, value
            ],
        )?;
        outcome.violation_id = after.violation;
        answer.behaviors.push(outcome);
    }
    tx.execute(
        "DELETE FROM aws_iot_violation_events WHERE region=? AND (at<? OR seq<=
            (SELECT seq FROM aws_iot_violation_events WHERE region=? ORDER BY seq DESC LIMIT 1 OFFSET ?))",
        params![region, cutoff(time), region, EVENTS],
    )?;
    tx.commit()?;
    control::answer(&answer)
}
