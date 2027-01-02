//! Tag columns of existing regional social messaging records.
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::json;
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    value::Failure,
};

pub(super) const HOOKS: &[Attachment] = &[
    (
        "socialmessaging.GetLinkedWhatsAppBusinessAccount",
        Hook::Handle(super::social::read),
    ),
    (
        "socialmessaging.GetLinkedWhatsAppBusinessAccountPhoneNumber",
        Hook::Handle(super::social::read),
    ),
    (
        "socialmessaging.ListLinkedWhatsAppBusinessAccounts",
        Hook::Handle(super::social::read),
    ),
    ("socialmessaging.TagResource", Hook::Handle(tags)),
    ("socialmessaging.UntagResource", Hook::Handle(tags)),
    ("socialmessaging.ListTagsForResource", Hook::Handle(tags)),
];
type Labels = BTreeMap<String, String>;

fn invalid(message: impl Into<String>) -> Failure {
    attach::fault("validation", "ValidationException", message)
}

fn additions(input: &Fields) -> Result<Labels> {
    let Some(Raw::Array(items)) = input.get("tags") else {
        return Err(internal().into());
    };
    let mut added = Labels::new();
    for item in items {
        let Raw::Object(tag) = item else {
            return Err(internal().into());
        };
        let key = text(tag, "key");
        if key.to_ascii_lowercase().starts_with("aws:") {
            return Err(invalid("Tag keys starting with aws: are reserved for AWS.").into());
        }
        if added
            .insert(key.into(), text(tag, "value").into())
            .is_some()
        {
            return Err(invalid(format!("Tag key {key} is repeated.")).into());
        }
    }
    Ok(added)
}

fn tags(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let arn = text(q.input, "resourceArn");
    q.auth.authorize(arn)?;
    let region = &q.call.region;
    let missing = || {
        attach::fault(
            "validation",
            "InvalidParametersException",
            format!(
                "The resource {arn} is not a linked WhatsApp Business Account or phone number in this Region."
            ),
        )
    };
    let base = format!("arn:aws:social-messaging:{region}:{}:", q.env.account);
    let (kind, id) = arn
        .strip_prefix(&base)
        .and_then(|v| v.split_once('/'))
        .ok_or_else(missing)?;
    if id.len() != 32 || !id.bytes().all(|v| matches!(v,b'0'..=b'9'|b'a'..=b'f')) {
        return Err(missing().into());
    }
    let (select, update) = match kind {
        "waba" => (
            "SELECT tags FROM aws_social_wabas WHERE region=? AND id=?",
            "UPDATE aws_social_wabas SET tags=? WHERE region=? AND id=?",
        ),
        "phone-number-id" => (
            "SELECT tags FROM aws_social_phones WHERE region=? AND id=?",
            "UPDATE aws_social_phones SET tags=? WHERE region=? AND id=?",
        ),
        _ => return Err(missing().into()),
    };
    let load = |db: &Connection| -> Result<Labels> {
        let encoded = db
            .query_row(select, [region, id], |r| r.get::<_, String>(0))
            .optional()?
            .ok_or_else(missing)?;
        serde_json::from_str(&encoded).map_err(|_| internal().into())
    };
    if q.call.name == "ListTagsForResource" {
        let tags = load(q.db)?
            .into_iter()
            .map(|(key, value)| json!({"key":key,"value":value}))
            .collect::<Vec<_>>();
        return attach::reply(q, &json!({"statusCode":200,"tags":tags}));
    }
    let add = if q.call.name == "TagResource" {
        Some(additions(q.input)?)
    } else {
        None
    };
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut labels = load(&tx)?;
    if let Some(added) = add {
        labels.extend(added);
    } else {
        let Some(Raw::Array(keys)) = q.input.get("tagKeys") else {
            return Err(internal().into());
        };
        for key in keys {
            let Raw::String(key) = key else {
                return Err(internal().into());
            };
            labels.remove(key);
        }
    }
    if labels.len() > 50 {
        return Err(invalid("A resource holds at most 50 tags in the simulator.").into());
    }
    let encoded = serde_json::to_string(&labels).map_err(|_| internal())?;
    if tx.execute(update, params![encoded, region, id])? != 1 {
        return Err(internal().into());
    }
    mutation::commit(q.call.request, tx)?;
    attach::reply(q, &json!({"statusCode":200}))
}
