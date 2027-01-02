//! Labels on existing Security Lake rows, independent of collection and notifications.
use regex::Regex;
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::json;
use std::{collections::BTreeMap, sync::LazyLock};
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
    ("securitylake.TagResource", Hook::Handle(tags)),
    ("securitylake.UntagResource", Hook::Handle(tags)),
    ("securitylake.ListTagsForResource", Hook::Handle(tags)),
];

type Labels = BTreeMap<String, String>;
static TAG_TEXT: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^[\p{L}\p{Z}\p{N}_.:/=+@-]*$").unwrap());

fn bad(message: impl Into<String>) -> Failure {
    attach::fault("validation", "BadRequestException", message)
}
fn missing(name: &str, message: String) -> Failure {
    let mut failure = attach::fault("notfound", "ResourceNotFoundException", message);
    failure
        .fields
        .insert("resourceName".into(), Raw::String(name.into()));
    failure
}

fn load(db: &Connection, region: &str, arn: &str, id: Option<&str>) -> Result<Labels> {
    let read = |r: &rusqlite::Row<'_>| Ok((r.get::<_, String>(0)?, r.get::<_, bool>(1)?));
    let (raw, valid) = if let Some(id) = id {
        db.query_row("SELECT tags,json_type(document)='object' FROM aws_securitylake_subscribers WHERE id=? AND region=?",[id,region],read)
          .optional()?.ok_or_else(||missing(id,format!("No subscriber {id} exists in this Region.")))?
    } else {
        db.query_row(
            "SELECT tags,json_type(document)='object' FROM aws_securitylake_lakes WHERE region=?",
            [region],
            read,
        )
        .optional()?
        .ok_or_else(|| missing(arn, format!("Security Lake is not enabled in {region}.")))?
    };
    if !valid {
        return Err(internal().into());
    }
    serde_json::from_str(&raw).map_err(|_| internal().into())
}

fn additions(input: &Fields) -> Result<Labels> {
    let mut added = Labels::new();
    if let Some(Raw::Array(items)) = input.get("tags") {
        for item in items {
            let Raw::Object(tag) = item else {
                return Err(internal().into());
            };
            let (key, value) = (text(tag, "key"), text(tag, "value"));
            for field in [key, value] {
                if field.to_ascii_lowercase().starts_with("aws:") {
                    return Err(bad("The aws: prefix is reserved for use by AWS and cannot start a tag key or value.").into());
                }
                if !TAG_TEXT.is_match(field) {
                    return Err(bad("Tag keys and values may contain only letters, numbers, spaces and _ . : / = + - @.").into());
                }
            }
            if added.insert(key.into(), value.into()).is_some() {
                return Err(bad(format!("The tag key \"{key}\" is given more than once.")).into());
            }
        }
    }
    Ok(added)
}

fn control(raw: &Raw) -> bool {
    match raw {
        Raw::String(s) => s.bytes().any(|b| b.is_ascii_control()),
        Raw::Object(fields) => fields.values().any(control),
        Raw::Array(items) => items.iter().any(control),
        _ => false,
    }
}

fn tags(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    if q.call.name == "TagResource" && q.input.values().any(control) {
        return Err(bad("Text members must not contain control characters.").into());
    }
    let arn = text(q.input, "resourceArn");
    q.auth.authorize(arn)?;
    let region = &q.call.region;
    let base = format!("arn:aws:securitylake:{region}:{}:", q.env.account);
    let id = if arn == format!("{base}data-lake/default") {
        None
    } else {
        Some(
            arn.strip_prefix(&format!("{base}subscriber/"))
                .filter(|id| !id.is_empty())
                .ok_or_else(|| missing(arn, format!("The resource {arn} does not exist.")))?,
        )
    };
    if q.call.name == "ListTagsForResource" {
        let tags = load(q.db, region, arn, id)?
            .into_iter()
            .map(|(key, value)| json!({"key":key,"value":value}))
            .collect::<Vec<_>>();
        return attach::reply(q, &json!({"tags":tags}));
    }
    let added = additions(q.input)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut labels = load(&tx, region, arn, id)?;
    labels.extend(added);
    if let Some(Raw::Array(keys)) = q.input.get("tagKeys") {
        for key in keys {
            let Raw::String(key) = key else {
                return Err(internal().into());
            };
            labels.remove(key);
        }
    }
    if labels.len() > 50 {
        return Err(bad("A resource holds at most 50 tags.").into());
    }
    let encoded = serde_json::to_string(&labels).map_err(|_| internal())?;
    let count = if let Some(id) = id {
        tx.execute(
            "UPDATE aws_securitylake_subscribers SET tags=? WHERE id=? AND region=?",
            params![encoded, id, region],
        )?
    } else {
        tx.execute(
            "UPDATE aws_securitylake_lakes SET tags=? WHERE region=?",
            params![encoded, region],
        )?
    };
    if count != 1 {
        return Err(internal().into());
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
