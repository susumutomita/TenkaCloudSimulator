//! What Incident Manager would send to people, for the operator of the
//! process: the open activation codes and the pages with their accept codes.
//! No operation returns these codes.
use super::{
    CHANNEL, CODE_AT, ENGAGEMENT, MODEL, PAGE,
    engage::{AT, Desk, ON},
    plan::CODE,
};
use serde::Serialize;
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::text,
    control,
    dispatch::Fields,
    raw::Raw,
    references::Result,
    store::{self, read},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct Message {
    kind: &'static str,
    /// The channel to activate, or the page.
    arn: String,
    contact_arn: String,
    contact_channel_arn: String,
    channel_type: String,
    address: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    subject: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    content: String,
    code: String,
    at: String,
    /// Always false.
    sent: bool,
}

fn address(document: &Fields, member: &str) -> String {
    match document.get(member) {
        Some(Raw::Object(address)) => text(address, "SimpleAddress").into(),
        _ => String::new(),
    }
}

/// The open activation codes and the pages of a Region, newest first.
pub(crate) fn messages(desk: &mut control::Desk<'_>, region: &str) -> Result<Vec<Message>> {
    let now = desk.clock();
    let tx = desk
        .db
        .unchecked_transaction()
        .map_err(store::Error::from)?;
    Desk {
        tx: &tx,
        account: desk.account,
        now,
        entropy: &mut *desk.entropy,
    }
    .settle(region)?;
    let mut messages = Vec::new();
    for channel in read::list_region(&tx, MODEL, region, CHANNEL)? {
        let document = &channel.document;
        let code = text(document, CODE);
        if code.is_empty() {
            continue;
        }
        messages.push(Message {
            kind: "ACTIVATION_CODE",
            contact_arn: text(document, "ContactArn").into(),
            contact_channel_arn: channel.arn.clone(),
            channel_type: text(document, "Type").into(),
            address: address(document, "DeliveryAddress"),
            subject: String::new(),
            content: String::new(),
            code: code.into(),
            at: text(document, CODE_AT).into(),
            sent: false,
            arn: channel.arn,
        });
    }
    let engagements: BTreeMap<String, Fields> = read::list(&tx, MODEL, region, ENGAGEMENT, "")?
        .into_iter()
        .map(|engagement| (engagement.id, engagement.document))
        .collect();
    for page in read::list_region(&tx, MODEL, region, PAGE)? {
        let document = &page.document;
        let channel = text(document, "simulatorType");
        // The documentation keeps the secure text off SMS.
        let (subject, content) = if channel == "SMS" {
            ("PublicSubject", "PublicContent")
        } else {
            ("Subject", "Content")
        };
        let said = |member: &str| {
            engagements
                .get(&page.parent)
                .map_or_else(String::new, |engagement| text(engagement, member).into())
        };
        messages.push(Message {
            kind: "PAGE",
            contact_arn: text(document, "ContactArn").into(),
            contact_channel_arn: text(document, ON).into(),
            channel_type: channel.into(),
            address: address(document, "simulatorAddress"),
            subject: said(subject),
            content: said(content),
            code: text(document, CODE).into(),
            at: text(document, AT).into(),
            sent: false,
            arn: page.arn.clone(),
        });
    }
    let time = |message: &Message| OffsetDateTime::parse(&message.at, &Rfc3339).ok();
    messages.sort_by_key(|message| std::cmp::Reverse(time(message)));
    tx.commit().map_err(store::Error::from)?;
    Ok(messages)
}
