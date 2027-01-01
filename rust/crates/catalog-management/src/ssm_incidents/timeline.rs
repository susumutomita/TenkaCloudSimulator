//! The timeline of an incident. Callers write custom events and notes, and
//! Incident Manager records the other types itself.
use super::{
    EVENT, GLOBAL, MODEL, RECORD, RELATED, array, commit, document,
    filter::{self, Keys},
    insert, invalid, missing, row, string,
};
use crate::{
    paged::{paged, shown},
    seal::Seal,
    ssm_contacts::engage::found,
};
use rusqlite::Connection;
use std::cmp::Ordering;
use tenka_sim_aws_catalog::{
    attach::{self, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{Row, read, write},
    value::{Failure, stamp},
};

/// The documented quota of events per incident.
pub(super) const EVENTS: usize = 1000;
const OF: &str = "incidentRecordArn";

fn writable(kind: Option<&Raw>) -> std::result::Result<(), Failure> {
    match kind {
        Some(Raw::String(kind)) if kind == "Custom Event" || kind == "Note" => Ok(()),
        _ => Err(invalid(
            "Only Custom Event and Note timeline events can be written or deleted; Incident Manager records the other types itself.",
        )),
    }
}

/// The references of a request, whose related items must exist.
fn references(db: &Connection, incident: &Row, input: &Fields) -> Result<Raw> {
    let given = array(input, "eventReferences");
    for reference in given {
        if let Raw::Object(reference) = reference
            && let Some(Raw::String(id)) = reference.get("relatedItemId")
        {
            let stored = id.replace('/', "-");
            found(read::find(
                db,
                MODEL,
                GLOBAL,
                RELATED,
                &incident.id,
                &stored,
            ))?
            .ok_or_else(|| missing("related item", id))?;
        }
    }
    Ok(Raw::Array(given.to_vec()))
}

pub(super) fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, OF);
    q.auth.authorize(arn)?;
    writable(q.input.get("eventType"))?;
    let token = Seal::of(input, "clientToken")?;
    let id = commit(q, |q, tx| {
        let incident = row(tx, RECORD, arn)?;
        let events = read::list(tx, MODEL, GLOBAL, EVENT, &incident.id)?;
        let held = events.len();
        if let Some(same) = token.replay(events)? {
            return Ok(same.id);
        }
        if held >= EVENTS {
            return Err(invalid("An incident holds at most 1000 timeline events.").into());
        }
        let references = references(tx, &incident, q.input)?;
        let id = attach::issue(q, "uuid")?;
        let given = |member: &str| q.input.get(member).cloned().unwrap_or(Raw::Null);
        let mut event = document([
            ("eventId", string(&id)),
            (OF, string(arn)),
            ("eventData", given("eventData")),
            ("eventType", given("eventType")),
            ("eventTime", given("eventTime")),
            ("eventUpdatedTime", string(stamp::format(q.env.now))),
            ("eventReferences", references),
        ]);
        token.mark(&mut event);
        insert(
            tx,
            Row {
                kind: EVENT.into(),
                parent: incident.id,
                arn: format!("{arn}/timeline-event/{id}"),
                id: id.clone(),
                document: event,
                ..Row::default()
            },
        )?;
        write::within_budget(tx)?;
        Ok(id)
    })?;
    Ok(document([("eventId", string(id)), (OF, string(arn))]))
}

/// The incident and the event that a request names.
fn named(db: &Connection, input: &Fields) -> Result<(Row, Row)> {
    let incident = row(db, RECORD, text(input, OF))?;
    let id = text(input, "eventId");
    let event = found(read::find(db, MODEL, GLOBAL, EVENT, &incident.id, id))?
        .ok_or_else(|| missing("timeline event", id))?;
    Ok((incident, event))
}

pub(super) fn get(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize(text(q.input, OF))?;
    let (_, event) = named(q.db, q.input)?;
    Ok(document([(
        "event",
        shown(q, "TimelineEvent", event.document),
    )]))
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize(text(q.input, OF))?;
    if let Some(kind) = q.input.get("eventType") {
        writable(Some(kind))?;
    }
    commit(q, |q, tx| {
        let (incident, mut event) = named(tx, q.input)?;
        writable(event.document.get("eventType"))?;
        for member in ["eventData", "eventType", "eventTime"] {
            if let Some(value) = q.input.get(member) {
                event.document.insert(member.into(), value.clone());
            }
        }
        if q.input.contains_key("eventReferences") {
            let references = references(tx, &incident, q.input)?;
            event.document.insert("eventReferences".into(), references);
        }
        let now = string(stamp::format(q.env.now));
        event.document.insert("eventUpdatedTime".into(), now);
        Ok(write::update_row(tx, &event)?)
    })?;
    Ok(Fields::new())
}

/// AWS documents no not-found error here, so a second delete succeeds.
pub(super) fn delete(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize(text(q.input, OF))?;
    commit(q, |q, tx| {
        let event = match named(tx, q.input).map_err(attach::refusal) {
            Ok((_, event)) => event,
            Err(refusal) if refusal.fault.kind == "internal" => return Err(refusal.into()),
            Err(_) => return Ok(()),
        };
        writable(event.document.get("eventType"))?;
        Ok(write::delete_row(tx, &event)?)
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
            times: &["eventTime"],
            texts: &["eventType", "eventReference"],
            numbers: &[],
        },
    )?;
    let arn = text(q.input, OF);
    q.auth.authorize(arn)?;
    let incident = row(q.db, RECORD, arn)?;
    let events = read::list(q.db, MODEL, GLOBAL, EVENT, &incident.id)?;
    let mut shown_events: Vec<_> = events
        .into_iter()
        .map(|event| event.document)
        .filter(|event| {
            conditions.iter().all(|condition| match condition.key {
                "eventTime" => condition.time(filter::stored_time(event, "eventTime")),
                "eventReference" => array(event, "eventReferences").iter().any(|reference| {
                    matches!(reference, Raw::Object(reference)
                        if reference.values().any(|value| condition.text(Some(value))))
                }),
                member => condition.text(event.get(member)),
            })
        })
        .map(|event| (filter::stored_time(&event, "eventTime"), event))
        .collect();
    order(&mut shown_events, text(q.input, "sortOrder") == "ASCENDING");
    let items = shown_events
        .into_iter()
        .map(|(_, event)| shown(q, "EventSummary", event))
        .collect();
    paged(q, input, items, "eventSummaries")
}

/// The newest event first, unless the request asks for the oldest. Events of
/// one time keep the order in which they were written.
fn order<T: Ord, U>(events: &mut [(T, U)], ascending: bool) {
    let by = |a: &(T, U), b: &(T, U)| a.0.cmp(&b.0);
    if ascending {
        events.sort_by(by);
    } else {
        events.reverse();
        events.sort_by(|a, b| Ordering::reverse(by(a, b)));
    }
}
