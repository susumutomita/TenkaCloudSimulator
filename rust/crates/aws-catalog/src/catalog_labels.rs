//! Local labels for existing catalog records. No purchase or change-set execution.
use crate::{
    attach::{Attachment, Hook, Input, fault, internal, reply, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
};
use rusqlite::{OptionalExtension, params};
use serde_json::json;
use std::collections::BTreeMap;

pub(crate) const PLANS: &[Attachment] = &[
    ("savingsplans.TagResource.handle", Hook::Handle(plan)),
    ("savingsplans.UntagResource.handle", Hook::Handle(plan)),
    (
        "savingsplans.ListTagsForResource.handle",
        Hook::Handle(plan),
    ),
];
fn remove_keys(
    q: &Lookup<'_, '_, '_, '_>,
    key: &str,
    labels: &mut BTreeMap<String, String>,
) -> Result<()> {
    let Some(Raw::Array(keys)) = q.input.get(key) else {
        return Err(internal().into());
    };
    for item in keys {
        let Raw::String(name) = item else {
            return Err(internal().into());
        };
        labels.remove(name);
    }
    Ok(())
}

fn plan(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let arn = text(q.input, "resourceArn");
    let mut additions = BTreeMap::new();
    if let Some(Raw::Object(tags)) = q.input.get("tags") {
        for (key, value) in tags {
            let Raw::String(value) = value else {
                return Err(internal().into());
            };
            if key.is_empty() || key.len() > 128 || value.len() > 256 {
                return Err(fault(
                    "validation",
                    "ValidationException",
                    "A tag key is 1 to 128 characters and a tag value at most 256.",
                )
                .into());
            }
            additions.insert(key.clone(), value.clone());
        }
    }
    q.auth.authorize(arn)?;
    let missing = || {
        fault(
            "notfound",
            "ResourceNotFoundException",
            "The Savings Plan does not exist.",
        )
    };
    let prefix = format!("arn:aws:savingsplans::{}:savingsplan/", q.env.account);
    static ID: std::sync::LazyLock<regex::Regex> = std::sync::LazyLock::new(|| {
        regex::Regex::new(
            "^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$",
        )
        .expect("constant UUID pattern")
    });
    let id = arn
        .strip_prefix(&prefix)
        .filter(|id| ID.is_match(id))
        .ok_or_else(missing)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let encoded: String = tx
        .query_row("SELECT tags FROM aws_sp_plans WHERE id=?", [id], |r| {
            r.get(0)
        })
        .optional()?
        .ok_or_else(missing)?;
    let mut labels: BTreeMap<String, String> =
        serde_json::from_str(&encoded).map_err(|_| internal())?;
    match q.call.name {
        "ListTagsForResource" => return reply(q, &json!({"tags":labels})),
        "TagResource" => labels.extend(additions),
        "UntagResource" => remove_keys(q, "tagKeys", &mut labels)?,
        _ => return Err(internal().into()),
    }
    if labels.len() > 50 {
        return Err(fault(
            "limit",
            "ServiceQuotaExceededException",
            "At most 50 tags are supported per Savings Plan.",
        )
        .into());
    }
    let encoded = serde_json::to_string(&labels).map_err(|_| internal())?;
    tx.execute(
        "UPDATE aws_sp_plans SET tags=? WHERE id=?",
        params![encoded, id],
    )?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
