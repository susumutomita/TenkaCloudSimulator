//! Reads of engagements and pages, which first create the pages that are due.
use super::{
    CONTACT, ENGAGEMENT, MESSAGE, MODEL, PAGE, RECEIPTS, desk,
    engage::{self, millis},
    plan::{self, stopped},
    row,
};
use crate::paged::{Cursor, answer, paged, shown};
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::{Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{Row, read},
    value::Canonical,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

type Q<'a, 'b, 'c, 'd> = Lookup<'a, 'b, 'c, 'd>;

fn settled(q: &mut Q<'_, '_, '_, '_>, resource: &str) -> Result<()> {
    q.auth.authorize(resource)?;
    let region = &q.call.region;
    if engage::due(q.db, region, millis(q.env.now))?.is_empty() {
        return Ok(());
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    desk(q, &tx).settle(region)?;
    Ok(mutation::commit(q.call.request, tx)?)
}

/// An engagement as it is now: its last stage may have ended since the last
/// change.
fn ended(engagement: Row, now: i64) -> Result<Fields> {
    let mut document = engagement.document;
    if !stopped(&document) {
        let state = plan::State::load(&document).ok_or_else(internal)?;
        if state.ends() <= now {
            document.insert("StopTime".into(), Raw::String(plan::time(state.ends())));
        }
    }
    Ok(document)
}

pub(super) fn engagement(
    q: &mut Q<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, "EngagementId");
    settled(q, arn)?;
    let found = row(q.db, &q.call.region, ENGAGEMENT, arn)?;
    let document = ended(found, millis(q.env.now))?;
    Ok(answer(q, document))
}

pub(super) fn engagements(
    q: &mut Q<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    settled(q, "*")?;
    let mut rows = read::list(q.db, MODEL, &q.call.region, ENGAGEMENT, "")?;
    let window = |edge: &str| match input.get("TimeRangeValue") {
        Some(Canonical::Object(window)) => match window.get(edge) {
            Some(Canonical::Timestamp(time)) => Some(*time),
            _ => None,
        },
        _ => None,
    };
    let (from, to) = (window("StartTime"), window("EndTime"));
    let incident = q.input.get("IncidentId");
    for row in &rows {
        started(row)?;
    }
    rows.retain(|row| {
        incident.is_none_or(|incident| row.document.get("IncidentId") == Some(incident))
            && started(row).is_ok_and(|started| {
                from.is_none_or(|from| started >= from) && to.is_none_or(|to| started <= to)
            })
    });
    let now = millis(q.env.now);
    newest(q, input, rows, "Engagements", |q, row| {
        Ok(shown(q, "Engagement", ended(row, now)?))
    })
}

fn started(engagement: &Row) -> Result<OffsetDateTime> {
    OffsetDateTime::parse(text(&engagement.document, "StartTime"), &Rfc3339)
        .map_err(|_| internal().into())
}

/// One page of rows that are in the order of their creation, newest first. The
/// token names the last row shown, so what begins between two requests moves
/// nothing.
fn newest(
    q: &Q<'_, '_, '_, '_>,
    input: &Input,
    rows: Vec<Row>,
    member: &str,
    mut view: impl FnMut(&Q<'_, '_, '_, '_>, Row) -> Result<Raw>,
) -> Result<Fields> {
    let cursor = Cursor::of(q, input)?;
    let before = cursor.after.unwrap_or(i64::MAX);
    let mut out = Fields::new();
    let mut items = Vec::new();
    let mut last = 0;
    for row in rows.into_iter().rev().filter(|row| row.seq < before) {
        if items.len() == cursor.limit {
            cursor.next(q, &mut out, last);
            break;
        }
        last = row.seq;
        items.push(view(q, row)?);
    }
    out.insert(member.into(), Raw::Array(items));
    Ok(out)
}

fn page_row(q: &mut Q<'_, '_, '_, '_>) -> Result<Row> {
    let arn = text(q.input, "PageId");
    settled(q, arn)?;
    row(q.db, &q.call.region, PAGE, arn)
}

fn engagement_of(q: &Q<'_, '_, '_, '_>, page: &Row) -> Result<Row> {
    let region = &q.call.region;
    Ok(read::find_by(
        q.db,
        MODEL,
        region,
        ENGAGEMENT,
        "",
        &page.parent,
        "id",
    )?)
}

/// Add what a page shares with its engagement.
fn with_message(mut page: Fields, engagement: &Fields) -> Fields {
    for member in MESSAGE {
        if let Some(value) = engagement.get(*member) {
            page.insert((*member).into(), value.clone());
        }
    }
    page
}

pub(super) fn page(
    q: &mut Q<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let page = page_row(q)?;
    let engagement = engagement_of(q, &page)?;
    Ok(answer(q, with_message(page.document, &engagement.document)))
}

pub(super) fn pages(
    q: &mut Q<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (kind, member) = match q.call.name {
        "ListPagesByEngagement" => (ENGAGEMENT, "EngagementId"),
        _ => (CONTACT, "ContactId"),
    };
    let arn = text(q.input, member);
    settled(q, arn)?;
    row(q.db, &q.call.region, kind, arn)?;
    let mut rows = read::list_region(q.db, MODEL, &q.call.region, PAGE)?;
    rows.retain(|page| {
        text(&page.document, "ContactArn") == arn || text(&page.document, "EngagementArn") == arn
    });
    let mut engagements = BTreeMap::new();
    newest(q, input, rows, "Pages", |q, page| {
        if !engagements.contains_key(&page.parent) {
            engagements.insert(page.parent.clone(), engagement_of(q, &page)?);
        }
        let engagement = &engagements[&page.parent];
        let document = with_message(page.document, &engagement.document);
        Ok(shown(q, "Page", document))
    })
}

pub(super) fn receipts(
    q: &mut Q<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let mut page = page_row(q)?;
    let items = match page.document.remove(RECEIPTS) {
        Some(Raw::Array(receipts)) => receipts,
        _ => Vec::new(),
    };
    let items = items
        .into_iter()
        .map(|receipt| match receipt {
            Raw::Object(receipt) => shown(q, "Receipt", receipt),
            _ => Raw::Null,
        })
        .collect();
    paged(q, input, items, "Receipts")
}

/// The escalation plan and the contact that one of its stages led to, or the
/// contact alone when it was engaged itself.
pub(super) fn resolutions(
    q: &mut Q<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let page = page_row(q)?;
    let step = |contact: Option<&Raw>, kind: &str| {
        Fields::from([
            ("ContactArn".into(), contact.cloned().unwrap_or(Raw::Null)),
            ("Type".into(), Raw::String(kind.into())),
        ])
    };
    let mut person = step(page.document.get("ContactArn"), "PERSONAL");
    let mut items = Vec::new();
    if let Some(Raw::Number(stage)) = page.document.get(engage::STAGE)
        && !stage.starts_with('-')
    {
        person.insert("StageIndex".into(), Raw::Number(stage.clone()));
        let engagement = engagement_of(q, &page)?;
        let plan = engagement.document.get("ContactArn");
        items.push(Raw::Object(step(plan, "ESCALATION")));
    }
    items.push(Raw::Object(person));
    paged(q, input, items, "PageResolutions")
}
