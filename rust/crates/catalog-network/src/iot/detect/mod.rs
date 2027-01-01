//! Alarms of Device Defender Detect. No device sends metrics here, so the
//! operator reports them for one registered thing. A violation is active
//! while the behavior that raised it is unchanged in its security profile.
mod criteria;
mod report;
#[cfg(test)]
mod tests;

use super::{
    BY_TOKEN, Item, audit, given, millis, named, object, paged, scope, shown, target, targets,
    words,
};
use rusqlite::{params_from_iter, types::Value};
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, Input},
    control::Control,
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::{self, Raw},
    references::Result,
    store::Error::Database,
    value::Failure,
};
use time::{Duration, OffsetDateTime};

pub(super) const HOOKS: &[Attachment] = &[
    ("iot.ListActiveViolations.handle", Hook::Handle(list)),
    ("iot.ListViolationEvents.handle", Hook::Handle(list)),
];

pub(crate) const CONTROL: Control = Control {
    path: "/_simulator/v1/iot/device-metrics",
    limit: 16 << 10,
    example: r#"{"region", "thingName", "metrics": {"aws:num-messages-sent": {"count": 1}}}"#,
    serve: report::report,
};

const RETENTION: Duration = Duration::days(30);

/// The start of the time for which events are kept, in milliseconds.
fn cutoff(now: OffsetDateTime) -> i64 {
    millis(now - RETENTION)
}

const ACTIVE: &str = "SELECT v.seq,v.violation,'',v.thing,v.profile,v.definition,v.value,v.last,v.started FROM aws_iot_behavior_states v
    JOIN aws_catalog_resources p ON p.arn=v.profile WHERE v.region=? AND v.violation<>''
    AND v.definition IN (SELECT value FROM json_each(p.document,'$.behaviors'))";
const EVENTS: &str = "SELECT v.seq,v.id,v.kind,v.thing,v.profile,v.definition,v.value,v.at,v.at FROM aws_iot_violation_events v WHERE v.region=?";

/// Both lists, newest first. The output shape of the operation picks the
/// members that it has.
fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let active = q.call.name == "ListActiveViolations";
    let mut args = vec![Value::from(q.call.region.to_string())];
    let (mut filter, mut asked) = (String::new(), false);
    for (member, kind, column) in [
        ("securityProfileName", "securityprofile", "v.profile"),
        ("thingName", "thing", "v.thing"),
    ] {
        let Some(name) = given(q.input, member) else {
            continue;
        };
        let arn = named(q, kind, name);
        q.auth.authorize(&arn)?;
        // ListViolationEvents models no missing resource.
        if active {
            targets::exists(q.db, &arn)?;
        }
        filter.push_str(&format!(" AND {column}=?"));
        args.push(Value::from(arn));
        asked = true;
    }
    if !asked {
        q.auth.authorize("*")?;
    }
    let (query, member) = if active {
        (ACTIVE, "activeViolations")
    } else {
        let (start, end) = audit::period(input)?;
        let kept = cutoff(tenka_sim_aws_catalog::rds::clock(q.env.now));
        filter.push_str(" AND v.at BETWEEN ? AND ?");
        args.extend([Value::from(start.max(kept)), Value::from(end)]);
        (EVENTS, "violationEvents")
    };
    if let Some(Raw::Bool(suppressed)) = q.input.get("listSuppressedAlerts") {
        filter.push_str(" AND coalesce(json_extract(v.definition,'$.suppressAlerts'),0)=?");
        args.push(Value::from(*suppressed));
    }
    // Nothing else is evaluated, and no state can be set.
    if !audit::only(q.input, "behaviorCriteriaType", "STATIC")
        || !audit::only(q.input, "verificationState", "UNKNOWN")
    {
        filter.push_str(" AND 0");
    }
    let items = violations(q, &format!("{query}{filter} ORDER BY v.seq DESC"), args)?;
    paged(q, items, &scope(input)?, false, &BY_TOKEN, member)
}

fn violations(q: &Lookup<'_, '_, '_, '_>, query: &str, args: Vec<Value>) -> Result<Vec<Item>> {
    let mut statement = q.db.prepare(query).map_err(Database)?;
    let mut rows = statement.query(params_from_iter(args)).map_err(Database)?;
    let mut items = Vec::new();
    while let Some(row) = rows.next().map_err(Database)? {
        let of = |column| row.get::<_, String>(column).map_err(Database);
        let at = |column| shown(row.get(column).map_err(Database)?);
        let (thing, profile) = (of(3)?, of(4)?);
        let behavior = raw::json_object(of(5)?.as_bytes()).map_err(Failure::from)?;
        let metric = Raw::Object(raw::json_object(of(6)?.as_bytes()).map_err(Failure::from)?);
        let thing = target(&thing).map_or("", |[.., name]| name);
        let profile = profile.rsplit('/').next().unwrap_or_default();
        let violation = object([
            ("violationId", words(of(1)?)),
            ("thingName", words(thing)),
            ("securityProfileName", words(profile)),
            ("behavior", Raw::Object(behavior)),
            ("verificationState", words("UNKNOWN")),
            ("lastViolationValue", metric.clone()),
            ("lastViolationTime", at(7)?),
            ("violationStartTime", at(8)?),
            ("metricValue", metric),
            ("violationEventType", words(of(2)?)),
            ("violationEventTime", at(7)?),
        ]);
        items.push((row.get(0).map_err(Database)?, violation));
    }
    Ok(items)
}
