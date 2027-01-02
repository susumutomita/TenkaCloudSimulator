//! Local labels for existing catalog records. No purchase or change-set execution.
use crate::{
    attach::{Attachment, Hook, Input, fault, internal, reply, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{self, Fault, Raw},
    references::Result,
    value::Failure,
};
use rusqlite::{OptionalExtension, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(crate) const PLANS: &[Attachment] = &[
    ("savingsplans.TagResource.handle", Hook::Handle(plan)),
    ("savingsplans.UntagResource.handle", Hook::Handle(plan)),
    (
        "savingsplans.ListTagsForResource.handle",
        Hook::Handle(plan),
    ),
];
pub(crate) const MARKET: &[Attachment] = &[
    (
        "marketplace-catalog.DescribeChangeSet",
        Hook::Handle(market),
    ),
    ("marketplace-catalog.CancelChangeSet", Hook::Handle(market)),
    ("marketplace-catalog.DescribeEntity", Hook::Handle(market)),
    ("marketplace-catalog.TagResource", Hook::Handle(market)),
    ("marketplace-catalog.UntagResource", Hook::Handle(market)),
    (
        "marketplace-catalog.ListTagsForResource",
        Hook::Handle(market),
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

fn invalid(message: impl Into<String>) -> Failure {
    Fault::invalid(message.into()).into()
}

fn market(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    if q.input.contains_key("Catalog") && text(q.input, "Catalog") != "AWSMarketplace" {
        return Err(invalid("Catalog must be AWSMarketplace.").into());
    }
    let region = &q.call.region;
    let base = format!(
        "arn:aws:aws-marketplace:{region}:{}:AWSMarketplace/",
        q.env.account
    );
    let product = format!("{base}SaaSProduct/");
    let describe = q.call.name == "DescribeEntity";
    let changes = matches!(q.call.name, "DescribeChangeSet" | "CancelChangeSet");
    let arn = if changes {
        format!("{base}ChangeSet/{}", text(q.input, "ChangeSetId"))
    } else if describe {
        format!("{product}{}", text(q.input, "EntityId"))
    } else {
        text(q.input, "ResourceArn").to_owned()
    };
    q.auth.authorize(&arn)?;
    let mut additions = BTreeMap::new();
    if let Some(Raw::Array(tags)) = q.input.get("Tags") {
        if tags.len() > 50 {
            return Err(invalid("Tags holds at most 50 tags.").into());
        }
        for item in tags {
            let Raw::Object(tag) = item else {
                return Err(internal().into());
            };
            let key = text(tag, "Key");
            if additions
                .insert(key.to_owned(), text(tag, "Value").to_owned())
                .is_some()
            {
                return Err(invalid(format!("Tags repeats the tag key {key}.")).into());
            }
        }
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    // Go settles pending changes and expires history before accessing labels.
    // Refuse the entire request if that would require a separate state transition.
    let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
    let due: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_mpc_change_sets
        WHERE region=?1 AND ((status='PREPARING' AND due_ms<=?2) OR end_ms<?3))",
        params![region, now, now - 90 * 86_400_000_i64],
        |r| r.get(0),
    )?;
    if due {
        return Err(Failure::from(Fault {
            kind: "unimplemented".into(),
            message: "Marketplace change-set settlement is not implemented.".into(),
        })
        .into());
    }
    if changes {
        return change_set(q, tx, &arn, now);
    }
    if describe {
        let id = text(q.input, "EntityId");
        let (revision, modified, details): (i64, i64, String) = tx
            .query_row(
                "SELECT revision,modified_ms,details FROM aws_mpc_entities WHERE region=? AND id=?",
                params![region, id],
                |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
            )
            .optional()?
            .ok_or_else(|| {
                fault(
                    "notfound",
                    "ResourceNotFoundException",
                    format!("The entity {id} does not exist."),
                )
            })?;
        let when = timestamp(modified)?;
        let doc: Value = serde_json::from_str(&details).map_err(|_| internal())?;
        if !doc["Description"].is_object() {
            return Err(internal().into());
        }
        return reply(
            q,
            &json!({"EntityType":"SaaSProduct@1.0","EntityIdentifier":format!("{id}@{revision}"),"EntityArn":arn,"LastModifiedDate":when,"Details":raw::escape(&doc.to_string()),"DetailsDocument":doc}),
        );
    }
    let missing = || {
        fault(
            "notfound",
            "ResourceNotFoundException",
            format!("The resource {arn} does not exist."),
        )
    };
    let (query, id) = if let Some(id) = arn.strip_prefix(&product) {
        ("SELECT 1 FROM aws_mpc_entities WHERE region=? AND id=?", id)
    } else if let Some(id) = arn.strip_prefix(&format!("{base}ChangeSet/")) {
        (
            "SELECT 1 FROM aws_mpc_change_sets WHERE region=? AND id=?",
            id,
        )
    } else {
        return Err(missing().into());
    };
    tx.query_row(query, params![region, id], |_| Ok(()))
        .optional()?
        .ok_or_else(missing)?;
    let mut labels: BTreeMap<String, String> = tx
        .prepare("SELECT key,value FROM aws_mpc_tags WHERE arn=?")?
        .query_map([&arn], |r| Ok((r.get(0)?, r.get(1)?)))?
        .collect::<rusqlite::Result<_>>()?;
    match q.call.name {
        "ListTagsForResource" => {
            let tags = labels
                .into_iter()
                .map(|(key, value)| json!({"Key":key,"Value":value}))
                .collect::<Vec<_>>();
            return reply(q, &json!({"ResourceArn":arn,"Tags":tags}));
        }
        "TagResource" => labels.extend(additions),
        "UntagResource" => remove_keys(q, "TagKeys", &mut labels)?,
        _ => return Err(internal().into()),
    }
    if labels.len() > 50 {
        return Err(invalid("A resource holds at most 50 tags in the simulator.").into());
    }
    tx.execute("DELETE FROM aws_mpc_tags WHERE arn=?", [&arn])?;
    for (key, value) in labels {
        tx.execute(
            "INSERT INTO aws_mpc_tags(arn,key,value) VALUES(?,?,?)",
            params![arn, key, value],
        )?;
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

fn timestamp(ms: i64) -> Result<String> {
    Ok(OffsetDateTime::from_unix_timestamp(ms.div_euclid(1000))
        .map_err(|_| internal())?
        .format(&Rfc3339)
        .map_err(|_| internal())?)
}

// A cancellation records only the final state of an existing draft. It never
// applies changes to a product, starts a request or touches an agreement.
fn change_set(
    q: &Lookup<'_, '_, '_, '_>,
    tx: rusqlite::Transaction<'_>,
    arn: &str,
    now: i64,
) -> Result<Fields> {
    let id = text(q.input, "ChangeSetId");
    let (name,status,encoded,start,end):(String,String,String,i64,Option<i64>)=
        tx.query_row("SELECT name,status,changes,start_ms,end_ms FROM aws_mpc_change_sets WHERE region=? AND id=?",
            params![q.call.region,id],|r|Ok((r.get(0)?,r.get(1)?,r.get(2)?,r.get(3)?,r.get(4)?)))
        .optional()?.ok_or_else(||fault("notfound","ResourceNotFoundException",format!("The change set {id} does not exist.")))?;
    let changes: Vec<Value> = serde_json::from_str(&encoded).map_err(|_| internal())?;
    if changes.is_empty() {
        return Err(internal().into());
    }
    let mut summaries = vec![];
    for change in changes {
        let product = change["EntityId"].as_str().ok_or_else(internal)?;
        if !matches!(
            change["ChangeType"].as_str(),
            Some("CreateProduct" | "UpdateInformation")
        ) || product.len() != 18
            || !product.strip_prefix("prod-").is_some_and(|v| {
                v.bytes()
                    .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit())
            })
        {
            return Err(internal().into());
        }
        let mut entity = json!({"Type":"SaaSProduct@1.0"});
        if let Some(identifier) = change["Identifier"].as_str().filter(|s| !s.is_empty()) {
            entity["Identifier"] = identifier.into();
        } else if status == "SUCCEEDED" {
            entity["Identifier"] = format!("{product}@1").into();
        }
        let mut summary = json!({"ChangeType":change["ChangeType"],"Entity":entity,"Details":change["Details"],
            "DetailsDocument":change["Document"],"ErrorDetailList":change["Errors"].as_array().map(Vec::as_slice).unwrap_or_default()});
        if let Some(name) = change["ChangeName"].as_str().filter(|s| !s.is_empty()) {
            summary["ChangeName"] = name.into();
        }
        summaries.push(summary);
    }
    let mut out = json!({"ChangeSetId":id,"ChangeSetArn":arn});
    if q.call.name == "CancelChangeSet" {
        if status != "PREPARING" {
            return Err(fault(
                "conflict",
                "ResourceInUseException",
                format!(
                    "The change set {id} is {status}; only a PREPARING change set can be cancelled."
                ),
            )
            .into());
        }
        crate::store::write::exactly_one(tx.execute("UPDATE aws_mpc_change_sets SET status='CANCELLED',end_ms=? WHERE region=? AND id=? AND status='PREPARING'",params![now,q.call.region,id]))?;
        let result = reply(q, &out)?;
        mutation::commit(q.call.request, tx)?;
        return Ok(result);
    }
    out["ChangeSetName"] = name.into();
    out["Intent"] = "APPLY".into();
    out["StartTime"] = timestamp(start)?.into();
    out["Status"] = json!(status);
    out["ChangeSet"] = summaries.into();
    if let Some(end) = end {
        out["EndTime"] = timestamp(end)?.into();
    }
    if status == "FAILED" {
        out["FailureCode"] = "CLIENT_ERROR".into();
        out["FailureDescription"] =
            "Change set preparation has failed. For details see 'ErrorDetailList'.".into();
    }
    reply(q, &out)
}
