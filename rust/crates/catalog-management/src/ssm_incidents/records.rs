//! Incident records that exist.
use super::{
    EVENT, GLOBAL, MODEL, NOTICE, RECORD, RELATED, commit, document,
    filter::{self, Keys},
    invalid, object,
    open::desk,
    row, string,
};
use crate::paged::{paged, shown};
use tenka_sim_aws_catalog::{
    attach::{self, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{read, write},
    value::{Failure, stamp},
};

/// The type that the AWS CLI reference shows for a changed record.
const UPDATED: &str = "SSM Incident Record Update";

pub(super) fn get(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, "arn");
    q.auth.authorize(arn)?;
    let record = row(q.db, RECORD, arn)?;
    Ok(document([(
        "incidentRecord",
        shown(q, "IncidentRecord", record.document),
    )]))
}

/// Apply an update to a record and return the members that it names.
fn apply(input: &Fields, record: &mut Fields, now: &str) -> std::result::Result<Fields, Failure> {
    let mut changes = Fields::new();
    for member in [
        "title",
        "summary",
        "impact",
        "notificationTargets",
        "chatChannel",
        "status",
    ] {
        let Some(value) = input.get(member) else {
            continue;
        };
        changes.insert(member.into(), value.clone());
        match member {
            "chatChannel" if object(input, member).is_some_and(|to| to.contains_key("empty")) => {
                record.remove(member);
            }
            "status" if record.get(member) == Some(value) => {}
            "status" if text(input, member) == "RESOLVED" => {
                record.insert(member.into(), value.clone());
                record.insert("resolvedTime".into(), string(now));
            }
            "status" => {
                return Err(invalid(
                    "A resolved incident cannot be reopened in the simulator; start a new incident.",
                ));
            }
            _ => {
                record.insert(member.into(), value.clone());
            }
        }
    }
    Ok(changes)
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, "arn");
    q.auth.authorize(arn)?;
    commit(q, |q, tx| {
        let mut record = row(tx, RECORD, arn)?;
        let now = stamp::format(q.env.now);
        let changes = apply(q.input, &mut record.document, &now)?;
        record.document.extend(document([
            ("lastModifiedBy", string(q.call.principal)),
            ("lastModifiedTime", string(now)),
        ]));
        write::update_unchecked(tx, &record)?;
        if changes.is_empty() {
            return Ok(write::within_budget(tx)?);
        }
        let mut desk = desk(q, tx);
        desk.event(&record, UPDATED, &Raw::Object(changes))?;
        write::within_budget(tx)?;
        desk.notify(&record, "Incident updated")
    })?;
    Ok(Fields::new())
}

/// AWS documents no not-found error here, so a second delete succeeds.
pub(super) fn delete(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, "arn");
    q.auth.authorize(arn)?;
    commit(q, |_, tx| {
        let record = match row(tx, RECORD, arn).map_err(attach::refusal) {
            Ok(record) => record,
            Err(refusal) if refusal.fault.kind == "notfound" => return Ok(()),
            Err(error) => return Err(error.into()),
        };
        write::delete_children(tx, MODEL, GLOBAL, &record.id, &[EVENT, RELATED, NOTICE])?;
        Ok(write::delete_row(tx, &record)?)
    })?;
    Ok(Fields::new())
}

pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let conditions = filter::conditions(
        input,
        &Keys {
            times: &["creationTime"],
            texts: &["status", "createdBy"],
            numbers: &["impact"],
        },
    )?;
    q.auth.authorize("*")?;
    // An alarm that is due may start an incident.
    if let Some(platform) = q.rds.platform {
        commit(q, |_, tx| Ok(platform.evaluate_alarms(tx)?))?;
    }
    let mut items = Vec::new();
    for record in read::list(q.db, MODEL, GLOBAL, RECORD, "")? {
        let document = record.document;
        let source = object(&document, "incidentRecordSource");
        if conditions.iter().all(|condition| match condition.key {
            "creationTime" => condition.time(filter::stored_time(&document, "creationTime")),
            "createdBy" => condition.text(source.and_then(|source| source.get("createdBy"))),
            "impact" => condition.number(document.get("impact")),
            member => condition.text(document.get(member)),
        }) {
            items.push(shown(q, "IncidentRecordSummary", document));
        }
    }
    paged(q, input, items, "incidentRecordSummaries")
}
