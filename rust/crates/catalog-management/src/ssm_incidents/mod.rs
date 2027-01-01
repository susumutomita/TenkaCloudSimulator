//! Incident Manager of one account. The replication set, the incident records,
//! their timeline events and related items, and the record of what was
//! published on SNS topics are rows beside the response plans, so the tag
//! operations address them by ARN.
mod filter;
mod open;
mod records;
mod related;
mod sets;
pub(crate) mod sink;
mod timeline;

use crate::ssm_contacts::engage::found;
use rusqlite::{Connection, Transaction};
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    raw::{Fault, Raw},
    references::Result,
    store::{Row, read, write},
    value::Failure,
};

const MODEL: &str = "ssm-incidents";
const GLOBAL: &str = "aws-global";
const PLAN: &str = "responsePlan";
const SET: &str = "replicationSet";
const RECORD: &str = "incidentRecord";
const EVENT: &str = "timelineEvent";
const RELATED: &str = "relatedItem";
const NOTICE: &str = "notification";

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "ssm-incidents.CreateResponsePlan.check",
        Hook::Check(no_integrations),
    ),
    (
        "ssm-incidents.UpdateResponsePlan.check",
        Hook::Check(no_integrations),
    ),
    (
        "ssm-incidents.UpdateResponsePlan.record",
        Hook::Stored(template),
    ),
    ("ssm-incidents.TagResource.check", Hook::Check(taggable)),
    ("ssm-incidents.UntagResource.check", Hook::Check(taggable)),
    (
        "ssm-incidents.ListTagsForResource.check",
        Hook::Check(taggable),
    ),
    (
        "ssm-incidents.CreateReplicationSet.handle",
        Hook::Handle(sets::create),
    ),
    (
        "ssm-incidents.GetReplicationSet.handle",
        Hook::Handle(sets::get),
    ),
    (
        "ssm-incidents.ListReplicationSets.handle",
        Hook::Handle(sets::list),
    ),
    (
        "ssm-incidents.UpdateReplicationSet.handle",
        Hook::Handle(sets::update),
    ),
    (
        "ssm-incidents.UpdateDeletionProtection.handle",
        Hook::Handle(sets::protect),
    ),
    (
        "ssm-incidents.DeleteReplicationSet.handle",
        Hook::Handle(sets::delete),
    ),
    ("ssm-incidents.StartIncident.check", Hook::Check(trigger)),
    (
        "ssm-incidents.StartIncident.handle",
        Hook::Handle(open::start),
    ),
    (
        "ssm-incidents.GetIncidentRecord.handle",
        Hook::Handle(records::get),
    ),
    (
        "ssm-incidents.ListIncidentRecords.handle",
        Hook::Handle(records::list),
    ),
    (
        "ssm-incidents.UpdateIncidentRecord.handle",
        Hook::Handle(records::update),
    ),
    (
        "ssm-incidents.DeleteIncidentRecord.handle",
        Hook::Handle(records::delete),
    ),
    (
        "ssm-incidents.CreateTimelineEvent.handle",
        Hook::Handle(timeline::create),
    ),
    (
        "ssm-incidents.GetTimelineEvent.handle",
        Hook::Handle(timeline::get),
    ),
    (
        "ssm-incidents.ListTimelineEvents.handle",
        Hook::Handle(timeline::list),
    ),
    (
        "ssm-incidents.UpdateTimelineEvent.handle",
        Hook::Handle(timeline::update),
    ),
    (
        "ssm-incidents.DeleteTimelineEvent.handle",
        Hook::Handle(timeline::delete),
    ),
    (
        "ssm-incidents.UpdateRelatedItems.handle",
        Hook::Handle(related::update),
    ),
    (
        "ssm-incidents.ListRelatedItems.handle",
        Hook::Handle(related::list),
    ),
];

fn missing(what: &str, id: &str) -> Failure {
    attach::missing(format!("The {what} {id} does not exist."))
}

fn row(db: &Connection, kind: &str, arn: &str) -> Result<Row> {
    let what = match kind {
        SET => "replication set",
        PLAN => "response plan",
        _ => "incident record",
    };
    found(read::find_arn(db, MODEL, arn))?
        .filter(|row| row.kind == kind && row.region == GLOBAL)
        .ok_or_else(|| missing(what, arn).into())
}

/// Insert a row of this service. The budget is left to the caller: an
/// incident has some 50 rows, and the check reads every stored one.
fn insert(tx: &Transaction<'_>, row: Row) -> Result<()> {
    let row = Row {
        service: MODEL.into(),
        region: GLOBAL.into(),
        name: row.id.clone(),
        seq: write::next_seq(tx)?,
        ..row
    };
    Ok(write::insert_unchecked(tx, &row)?)
}

fn commit<T>(
    q: &mut Lookup<'_, '_, '_, '_>,
    run: impl FnOnce(&mut Lookup<'_, '_, '_, '_>, &Transaction<'_>) -> Result<T>,
) -> Result<T> {
    let tx = mutation::begin(q.call.request, q.db)?;
    let done = run(q, &tx)?;
    mutation::commit(q.call.request, tx)?;
    Ok(done)
}

fn object<'a>(fields: &'a Fields, member: &str) -> Option<&'a Fields> {
    match fields.get(member) {
        Some(Raw::Object(fields)) => Some(fields),
        _ => None,
    }
}

fn array<'a>(fields: &'a Fields, member: &str) -> &'a [Raw] {
    match fields.get(member) {
        Some(Raw::Array(items)) => items,
        _ => &[],
    }
}

fn string(text: impl Into<String>) -> Raw {
    Raw::String(text.into())
}

fn document<const N: usize>(members: [(&str, Raw); N]) -> Fields {
    members
        .into_iter()
        .map(|(member, value)| (member.to_owned(), value))
        .collect()
}

/// A stored value as the text by which the reference compares and reports it.
fn printed(value: Option<&Raw>) -> String {
    match value {
        Some(Raw::String(text) | Raw::Number(text) | Raw::Deferred(text)) => text.clone(),
        Some(Raw::Bool(flag)) => flag.to_string(),
        Some(Raw::Array(items)) => {
            let items: Vec<_> = items.iter().map(|item| printed(Some(item))).collect();
            format!("[{}]", items.join(" "))
        }
        Some(Raw::Object(fields)) => {
            let members: Vec<_> = fields
                .iter()
                .map(|(member, value)| format!("{member}:{}", printed(Some(value))))
                .collect();
            format!("map[{}]", members.join(" "))
        }
        None | Some(Raw::Null | Raw::InvalidUtf8) => "<nil>".into(),
    }
}

/// A third-party integration would page people through an external system.
fn no_integrations(input: &mut Fields) -> Checked {
    if input.contains_key("integrations") {
        return Err(fault(
            "validation",
            "ValidationException",
            "PagerDuty integrations contact an external system and are not supported by the simulator.",
        ));
    }
    Ok(())
}

/// The sources of AWS services begin with aws and belong to them.
fn trigger(input: &mut Fields) -> Checked {
    if object(input, "triggerDetails")
        .is_some_and(|details| text(details, "source").starts_with("aws."))
    {
        return Err(fault(
            "validation",
            "ValidationException",
            "A source that begins with aws. belongs to an AWS service; name your own source in triggerDetails.",
        ));
    }
    Ok(())
}

/// The ARNs of timeline events, related items and kept attempts are internal.
fn taggable(input: &mut Fields) -> Checked {
    let arn = text(input, "resourceArn");
    let internal = [
        "/timeline-event/",
        "/related-item/",
        "/notification/",
        ":alarm-action/",
    ];
    if internal.iter().any(|part| arn.contains(part)) {
        return Err(fault(
            "validation",
            "ValidationException",
            "Only response plans, replication sets and incident records carry tags.",
        ));
    }
    Ok(())
}

/// UpdateResponsePlan names the members of the stored template one by one.
fn template(q: &mut Lookup<'_, '_, '_, '_>, _: &Transaction<'_>, plan: &mut Row) -> Result<()> {
    let Some(Raw::Object(template)) = plan.document.get_mut("incidentTemplate") else {
        return Ok(());
    };
    for (member, of) in [
        ("incidentTemplateDedupeString", "dedupeString"),
        ("incidentTemplateImpact", "impact"),
        ("incidentTemplateNotificationTargets", "notificationTargets"),
        ("incidentTemplateSummary", "summary"),
        ("incidentTemplateTags", "incidentTags"),
        ("incidentTemplateTitle", "title"),
    ] {
        if let Some(value) = q.input.get(member) {
            template.insert(of.into(), value.clone());
        }
    }
    Ok(())
}

fn invalid(message: impl Into<String>) -> Failure {
    Fault::invalid(message).into()
}
