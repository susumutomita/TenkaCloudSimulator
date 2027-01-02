//! Labels on existing local EVS environments.
use regex::Regex;
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::json;
use std::{collections::BTreeMap, sync::LazyLock};
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input, internal},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    value::Failure,
};

pub(super) const HOOKS: &[Attachment] = &[
    ("evs.TagResource", Hook::Handle(tags)),
    ("evs.UntagResource", Hook::Handle(tags)),
    ("evs.ListTagsForResource", Hook::Handle(tags)),
];

static ARN: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"^arn:aws:evs:([a-z]{2}-[a-z]+-[0-9]):([0-9]{12}):environment/(env-[a-zA-Z0-9]{10})$",
    )
    .unwrap()
});
fn missing(id: &str, message: String) -> Failure {
    let mut failure = attach::fault("notfound", "ResourceNotFoundException", message);
    failure
        .fields
        .insert("resourceId".into(), Raw::String(id.into()));
    failure
        .fields
        .insert("resourceType".into(), Raw::String("environment".into()));
    failure
}

// Check the stored shapes expected by evsLoad without returning the environment document.
fn load(db: &Connection, region: &str, id: &str) -> Result<BTreeMap<String, String>> {
    let row = db
        .query_row(
            "SELECT tags, json_type(document)='object' AND
          CASE WHEN json_extract(document,'$.vcfVersion')='SELF_DEPLOYED'
            THEN json_type(hosts) IN ('array','null') AND json_type(vlans) IN ('array','null')
            ELSE 1 END
         FROM aws_evs_environments WHERE id=? AND region=?",
            [id, region],
            |r| Ok((r.get::<_, String>(0)?, r.get::<_, bool>(1)?)),
        )
        .optional()?
        .ok_or_else(|| missing(id, format!("Environment {id} was not found.")))?;
    if !row.1 {
        return Err(internal().into());
    }
    serde_json::from_str(&row.0).map_err(|_| internal().into())
}

fn tags(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let mut added = BTreeMap::new();
    if q.call.name == "TagResource" {
        let Some(Raw::Object(tags)) = q.input.get("tags") else {
            return Err(internal().into());
        };
        for (key, value) in tags {
            if key.to_ascii_lowercase().starts_with("aws:") {
                let mut failure = attach::fault(
                    "validation",
                    "ValidationException",
                    format!("Tag key {key} uses the reserved aws: prefix."),
                );
                failure
                    .fields
                    .insert("reason".into(), Raw::String("fieldValidationFailed".into()));
                return Err(failure.into());
            }
            let Raw::String(text) = value else {
                return Err(internal().into());
            };
            added.insert(key.clone(), text.clone());
        }
    }
    let arn = attach::text(q.input, "resourceArn");
    q.auth.authorize(arn)?;
    let region = &q.call.region;
    let parts = ARN
        .captures(arn)
        .filter(|p| &p[1] == region && &p[2] == q.env.account)
        .ok_or_else(|| missing(arn, format!("Resource {arn} was not found.")))?;
    let id = &parts[3];
    if q.call.name == "ListTagsForResource" {
        return attach::reply(q, &json!({"tags":load(q.db,region,id)?}));
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut labels = load(&tx, region, id)?;
    if q.call.name == "TagResource" {
        labels.extend(added);
        if labels.len() > 200 {
            return Err(attach::fault(
                "limit",
                "ServiceQuotaExceededException",
                "An Amazon EVS resource holds at most 200 tags.",
            )
            .into());
        }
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
    let encoded = serde_json::to_string(&labels).map_err(|_| internal())?;
    if tx.execute(
        "UPDATE aws_evs_environments SET tags=? WHERE id=? AND region=?",
        params![encoded, id, region],
    )? != 1
    {
        return Err(internal().into());
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
