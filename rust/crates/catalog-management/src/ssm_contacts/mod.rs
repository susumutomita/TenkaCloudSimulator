//! Contacts of Incident Manager: people with contact channels, escalation
//! plans over them, and the engagements that work through their stages. The
//! pages of an engagement come into being at their stage times of the engine
//! clock. Nothing is sent, so no page has a SentTime.
pub(crate) mod engage;
mod plan;
mod reads;
pub(crate) mod sink;
#[cfg(test)]
mod tests;

use engage::{Desk, millis, named, state};
use plan::{CODE, State, refuse};
use rusqlite::{Connection, Transaction};
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{Row, read, write},
    value::{Failure, stamp},
};

pub(crate) const MODEL: &str = "ssm-contacts";
const CONTACT: &str = "contact";
const CHANNEL: &str = "contactChannel";
const ENGAGEMENT: &str = "engagement";
const PAGE: &str = "page";

/// When the open activation code of a channel was made.
const CODE_AT: &str = "simulatorCodeAt";
const RECEIPTS: &str = "simulatorReceipts";
const REASON: &str = "simulatorStopReason";
/// What a message says, as StartEngagement gives it.
const MESSAGE: &[&str] = &[
    "Sender",
    "Subject",
    "Content",
    "PublicSubject",
    "PublicContent",
    "IncidentId",
];

pub(crate) const HOOKS: &[Attachment] = &[
    ("ssm-contacts.preflight", Hook::Preflight(associate)),
    ("ssm-contacts.CreateContact.check", Hook::Check(plan::shape)),
    (
        "ssm-contacts.Resources.contact.checkCreate",
        Hook::Stored(check_create),
    ),
    ("ssm-contacts.ListContacts.keep", Hook::Keep(prefixed)),
    ("ssm-contacts.UpdateContact.check", Hook::Check(plan::shape)),
    (
        "ssm-contacts.UpdateContact.checkUpdate",
        Hook::Update(check_update),
    ),
    ("ssm-contacts.DeleteContact.handle", Hook::Handle(delete)),
    (
        "ssm-contacts.CreateContactChannel.check",
        Hook::Check(address),
    ),
    (
        "ssm-contacts.CreateContactChannel.record",
        Hook::Stored(first_code),
    ),
    (
        "ssm-contacts.UpdateContactChannel.patch",
        Hook::Patch(readdressed),
    ),
    (
        "ssm-contacts.UpdateContactChannel.record",
        Hook::Stored(settle_first),
    ),
    (
        "ssm-contacts.DeleteContactChannel.record",
        Hook::Stored(settle_first),
    ),
    (
        "ssm-contacts.SendActivationCode.handle",
        Hook::Handle(send_code),
    ),
    (
        "ssm-contacts.ActivateContactChannel.handle",
        Hook::Handle(activate),
    ),
    (
        "ssm-contacts.DeactivateContactChannel.handle",
        Hook::Handle(deactivate),
    ),
    ("ssm-contacts.StartEngagement.handle", Hook::Handle(start)),
    ("ssm-contacts.StopEngagement.handle", Hook::Handle(stop)),
    ("ssm-contacts.AcceptPage.handle", Hook::Handle(accept)),
    (
        "ssm-contacts.DescribeEngagement.handle",
        Hook::Handle(reads::engagement),
    ),
    (
        "ssm-contacts.ListEngagements.handle",
        Hook::Handle(reads::engagements),
    ),
    (
        "ssm-contacts.DescribePage.handle",
        Hook::Handle(reads::page),
    ),
    (
        "ssm-contacts.ListPagesByContact.handle",
        Hook::Handle(reads::pages),
    ),
    (
        "ssm-contacts.ListPagesByEngagement.handle",
        Hook::Handle(reads::pages),
    ),
    (
        "ssm-contacts.ListPageReceipts.handle",
        Hook::Handle(reads::receipts),
    ),
    (
        "ssm-contacts.ListPageResolutions.handle",
        Hook::Handle(reads::resolutions),
    ),
    ("ssm-contacts.TagResource.check", Hook::Check(taggable)),
    ("ssm-contacts.UntagResource.check", Hook::Check(taggable)),
    (
        "ssm-contacts.ListTagsForResource.check",
        Hook::Check(taggable),
    ),
];

fn missing(kind: &str, arn: &str) -> Failure {
    let what = if kind == CHANNEL {
        "contact channel"
    } else {
        kind
    };
    attach::missing(format!("The {what} {arn} does not exist."))
}

/// A resource of the Region of the request by its ARN.
fn row(db: &Connection, region: &str, kind: &str, arn: &str) -> Result<Row> {
    named(db, arn)?
        .filter(|row| row.kind == kind && row.region == region)
        .ok_or_else(|| missing(kind, arn).into())
}

/// The caller needs AssociateContact on every contact that an escalation plan
/// names.
fn associate(q: &mut Lookup<'_, '_, '_, '_>) -> Result<()> {
    if !matches!(q.call.name, "CreateContact" | "UpdateContact") {
        return Ok(());
    }
    let mut asked = Vec::new();
    for stage in plan::stages(q.input) {
        for target in plan::targets(stage) {
            if target.contact && !asked.contains(&target.arn) {
                asked.push(target.arn);
                q.auth.action("ssm-contacts:AssociateContact", target.arn)?;
            }
        }
    }
    Ok(())
}

fn check_create(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    contact: &mut Row,
) -> Result<()> {
    if read::list(tx, "ssm-incidents", "aws-global", "replicationSet", "")?.is_empty() {
        return Err(refuse("Incident Manager is not set up; create its replication set with ssm-incidents CreateReplicationSet first.").into());
    }
    plan::check(contact, |arn| named(tx, arn))
}

fn check_update(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    _: &Row,
    next: &Row,
) -> Result<()> {
    plan::check(next, |arn| named(tx, arn))
}

fn prefixed(input: &Input, document: &Fields) -> bool {
    match input.get("AliasPrefix") {
        Some(tenka_sim_aws_catalog::value::Canonical::String(prefix)) => {
            text(document, "Alias").starts_with(prefix.as_str())
        }
        _ => true,
    }
}

fn taggable(input: &mut Fields) -> Checked {
    if text(input, "ResourceARN").contains(":contact/") {
        return Ok(());
    }
    Err(attach::missing(
        "Only contacts and escalation plans carry tags here.",
    ))
}

fn address(input: &mut Fields) -> Checked {
    plan::address(text(input, "Type"), input.get("DeliveryAddress"))
}

/// A changed address needs a new activation: the code proved that the contact
/// holds the previous one.
fn readdressed(previous: &Fields, document: &mut Fields) -> Checked {
    let address = |document: &Fields| match document.get("DeliveryAddress") {
        Some(Raw::Object(address)) => address.get("SimpleAddress").cloned(),
        _ => None,
    };
    if address(previous) != address(document) {
        document.insert("ActivationStatus".into(), status(false));
        document.remove(CODE);
    }
    plan::address(text(document, "Type"), document.get("DeliveryAddress"))
}

fn status(active: bool) -> Raw {
    Raw::String(if active { "ACTIVATED" } else { "NOT_ACTIVATED" }.into())
}

fn new_code(q: &mut Lookup<'_, '_, '_, '_>, document: &mut Fields) -> Result<()> {
    document.insert(CODE.into(), Raw::String(attach::issue(q, "digits:6")?));
    document.insert(CODE_AT.into(), Raw::String(stamp::format(q.env.now)));
    Ok(())
}

fn first_code(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Transaction<'_>,
    channel: &mut Row,
) -> Result<()> {
    if q.input.get("DeferActivation") != Some(&Raw::Bool(true)) {
        new_code(q, &mut channel.document)?;
    }
    Ok(())
}

fn desk<'a, 'd>(q: &'a mut Lookup<'_, '_, '_, '_>, tx: &'a Transaction<'d>) -> Desk<'a, 'd> {
    Desk {
        tx,
        account: q.env.account,
        now: q.env.now,
        entropy: &mut *q.env.entropy,
    }
}

/// The pages that were due before a channel changes or goes.
fn settle_first(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    channel: &mut Row,
) -> Result<()> {
    desk(q, tx).settle(&channel.region)
}

/// Authorize an operation on the resource that a member names by ARN and
/// change it, after the pages that are due until now.
fn change(
    q: &mut Lookup<'_, '_, '_, '_>,
    kind: &str,
    member: &str,
    run: impl FnOnce(&mut Lookup<'_, '_, '_, '_>, &Transaction<'_>, Row) -> Result<()>,
) -> Result<Fields> {
    let arn = text(q.input, member);
    q.auth.authorize(arn)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let region = &q.call.region;
    desk(q, &tx).settle(region)?;
    let row = row(&tx, region, kind, arn)?;
    run(q, &tx, row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

fn delete(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    change(q, CONTACT, "ContactId", |q, tx, contact| {
        engage::forget(tx, &contact, millis(q.env.now))
    })
}

fn send_code(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    change(q, CHANNEL, "ContactChannelId", |q, tx, mut channel| {
        if text(&channel.document, "ActivationStatus") == "ACTIVATED" {
            return Err(refuse("The contact channel is already activated.").into());
        }
        new_code(q, &mut channel.document)?;
        Ok(write::update_row(tx, &channel)?)
    })
}

fn activate(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    change(q, CHANNEL, "ContactChannelId", |q, tx, mut channel| {
        let code = text(&channel.document, CODE);
        if code.is_empty() || code != text(q.input, "ActivationCode") {
            return Err(
                refuse("The activation code is not valid for this contact channel.").into(),
            );
        }
        channel.document.remove(CODE);
        channel
            .document
            .insert("ActivationStatus".into(), status(true));
        Ok(write::update_row(tx, &channel)?)
    })
}

fn deactivate(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    change(q, CHANNEL, "ContactChannelId", |_, tx, mut channel| {
        channel
            .document
            .insert("ActivationStatus".into(), status(false));
        channel.document.remove(CODE);
        Ok(write::update_row(tx, &channel)?)
    })
}

fn start(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, "ContactId");
    q.auth.authorize(arn)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let region = &q.call.region;
    desk(q, &tx).settle(region)?;
    let held = read::list(&tx, MODEL, region, ENGAGEMENT, "")?;
    let token = crate::seal::Seal::of(input, "IdempotencyToken")?;
    let started = if let Some(replay) = token.replay(held)? {
        replay.arn
    } else {
        let contact = row(&tx, region, CONTACT, arn)?;
        let mut document: Fields = MESSAGE
            .iter()
            .filter_map(|member| Some(((*member).into(), q.input.get(*member)?.clone())))
            .collect();
        token.mark(&mut document);
        let started = desk(q, &tx).engage(&contact, document)?;
        // Once for the engagement and all its pages.
        write::within_budget(&tx)?;
        started
    };
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::from([(
        "EngagementArn".into(),
        Raw::String(started),
    )]))
}

fn stop(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    change(q, ENGAGEMENT, "EngagementId", |q, tx, mut engagement| {
        let now = millis(q.env.now);
        // An engagement that has ended stays as it is.
        if state(&engagement)?.over(&engagement.document, now) {
            return Ok(());
        }
        if let Some(reason) = q.input.get("Reason") {
            engagement.document.insert(REASON.into(), reason.clone());
        }
        let ended = State {
            end: now,
            tracks: None,
        };
        ended.save(&mut engagement.document, now)?;
        // It drops the remaining stages, so it has to work without room.
        Ok(write::update_unchecked(tx, &engagement)?)
    })
}

fn accept(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    change(q, PAGE, "PageId", |q, tx, mut page| {
        let now = stamp::format(q.env.now);
        let Some(read) = receipt(q.input, &mut page.document, &now)? else {
            return Ok(());
        };
        write::update_row(tx, &page)?;
        if !read {
            return Ok(());
        }
        let mut engagement =
            read::find_by(tx, MODEL, &page.region, ENGAGEMENT, "", &page.parent, "id")?;
        let mut state = state(&engagement)?;
        let now = millis(q.env.now);
        state.acknowledged(text(&page.document, "ContactArn"), now);
        state.save(&mut engagement.document, now)?;
        Ok(write::update_row(tx, &engagement)?)
    })
}

/// Record the receipt of a page. Some says whether the contact read it, and
/// None that the page already has this receipt.
fn receipt(
    input: &Fields,
    page: &mut Fields,
    now: &str,
) -> std::result::Result<Option<bool>, Failure> {
    let channel = input.get("ContactChannelId");
    if channel.is_some() && channel != page.get(engage::ON) {
        return Err(refuse("The page did not go to this contact channel."));
    }
    if text(input, "AcceptCodeValidation") != "IGNORE" && input.get("AcceptCode") != page.get(CODE)
    {
        return Err(refuse(
            "The accept code does not match the code of the page.",
        ));
    }
    let accept = text(input, "AcceptType");
    let member = match accept {
        "READ" => "ReadTime",
        _ => "DeliveryTime",
    };
    if !matches!(page.get(member), None | Some(Raw::Null)) {
        return Ok(None);
    }
    let now = Raw::String(now.into());
    let mut receipt = Fields::from([
        ("ReceiptType".into(), Raw::String(accept.into())),
        ("ReceiptTime".into(), now.clone()),
        (
            "ContactChannelArn".into(),
            page.get(engage::ON).cloned().unwrap_or(Raw::Null),
        ),
    ]);
    if let Some(note) = input.get("Note") {
        receipt.insert("ReceiptInfo".into(), note.clone());
    }
    page.insert(member.into(), now);
    let mut receipts = match page.remove(RECEIPTS) {
        Some(Raw::Array(receipts)) => receipts,
        _ => Vec::new(),
    };
    receipts.push(Raw::Object(receipt));
    page.insert(RECEIPTS.into(), Raw::Array(receipts));
    Ok(Some(accept == "READ"))
}
