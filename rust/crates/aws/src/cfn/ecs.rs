//! CloudFormation-owned ECS revisions share the native catalog sequence and quota.
mod input;
#[cfg(test)]
mod tests;

use super::{
    Error, Result, internal,
    records::{Record, Resource},
    store::authorize,
};
use crate::parameters::wire::encode;
use rusqlite::{Transaction, params};
use serde_json::Value;
use std::collections::BTreeMap;
use tenka_sim_core::{Host, clock, policy::Snapshot};

pub(super) const KIND: &str = "AWS::ECS::TaskDefinition";
const ROLE_PREFIX: &str = "arn:aws:iam::000000000000:role/";

fn prefix(region: &str, family: &str) -> String {
    format!("arn:aws:ecs:{region}:000000000000:task-definition/{family}:")
}

fn next(tx: &Transaction<'_>, region: &str, family: &str) -> Result<i64> {
    Ok(tx.query_row(
        "SELECT COALESCE(MAX(json_extract(document,'$.revision')),0)+1
        FROM aws_catalog_resources WHERE service='ecs' AND region=? AND kind='taskDefinition'
        AND name=? AND substr(arn,1,length(?3))=?3",
        params![region, family, prefix(region, family)],
        |r| r.get(0),
    )?)
}

pub(super) fn compile(
    live: Option<(&Transaction<'_>, &Snapshot)>,
    stack: &Record,
    props: &Value,
    enabled: bool,
    revisions: &mut BTreeMap<String, i64>,
) -> Result<String> {
    let family = props["Family"].as_str().unwrap_or_default();
    let revision = match (revisions.get(family), live) {
        (Some(n), _) => *n,
        (None, Some((tx, policy))) if enabled => {
            authorize(policy, "cloudformation:CreateStack", &stack.id)?;
            next(tx, &stack.region, family)?
        }
        (None, _) => 1,
    };
    input::validate(props)?;
    if enabled {
        revisions.insert(family.into(), revision.checked_add(1).ok_or_else(internal)?);
    }
    Ok(format!("{}{revision}", prefix(&stack.region, family)))
}

// Deferred stacks may have waited for another writer. Recompute the registration
// from the stored properties before authorizing or writing any native resource.
fn planned(stack: &Record, r: &Resource) -> Result<Value> {
    let revision = r
        .physical_id
        .rsplit('/')
        .next()
        .and_then(|name| name.split_once(':'))
        .and_then(|(_, text)| text.parse::<i64>().ok())
        .filter(|n| *n >= 1)
        .ok_or_else(|| Error::validation("Invalid task definition revision in stack record."))?;
    let mut document = input::validate(&r.properties)?;
    let arn = format!(
        "{}{revision}",
        prefix(
            &stack.region,
            document["family"].as_str().ok_or_else(internal)?
        )
    );
    if arn != r.physical_id {
        return Err(Error::validation(
            "Task definition differs from the planned ARN.",
        ));
    }
    document["revision"] = revision.into();
    document["taskDefinitionArn"] = arn.into();
    document["status"] = "ACTIVE".into();
    Ok(document)
}

pub(super) fn permissions(
    policy: &Snapshot,
    stack: &Record,
    r: &Resource,
    deleting: bool,
) -> Result<()> {
    if deleting {
        if !r.retain {
            authorize(policy, "ecs:DeregisterTaskDefinition", &r.physical_id)?;
        }
        return Ok(());
    }
    let document = planned(stack, r)?;
    authorize(policy, "ecs:RegisterTaskDefinition", &r.physical_id)?;
    for field in ["executionRoleArn", "taskRoleArn"] {
        if let Some(role) = document[field].as_str().filter(|s| !s.is_empty()) {
            let arn = if role.len() <= 64
                && role
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || b"+=,.@_-".contains(&b))
            {
                format!("{ROLE_PREFIX}{role}")
            } else {
                if !role.strip_prefix(ROLE_PREFIX).is_some_and(|path| {
                    !path.is_empty() && !path.ends_with('/') && !path.contains(['*', '?'])
                }) {
                    // A native catalog failure is not a CloudFormation validation error.
                    return Err(internal());
                }
                role.into()
            };
            authorize(policy, "iam:PassRole", &arn)?;
        }
    }
    if document["tags"].as_array().is_some_and(|a| !a.is_empty()) {
        authorize(policy, "ecs:TagResource", &r.physical_id)?;
    }
    Ok(())
}

fn encode_document(doc: &Value) -> Result<String> {
    let text = encode(doc);
    if text.len() > 64 * 1024 {
        return Err(Error::validation(
            "The resource description exceeds the simulator's 64 KiB metadata limit.",
        ));
    }
    Ok(text)
}

fn budget(tx: &Transaction<'_>) -> Result<()> {
    let total:i64=tx.query_row("SELECT (SELECT COALESCE(sum(length(document) + length(tags)), 0) FROM aws_catalog_resources) +
        (SELECT COALESCE(sum(length(CAST(description AS BLOB)) + 200), 0) FROM aws_ec2_prefix_list_entries)",[],|row|row.get(0))?;
    if total > 32 << 20 {
        return Err(Error::validation(
            "The simulator catalog metadata budget is exhausted.",
        ));
    }
    Ok(())
}

pub(super) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    stack: &Record,
    r: &Resource,
) -> Result<()> {
    let mut doc = planned(stack, r)?;
    let family = doc["family"].as_str().ok_or_else(internal)?.to_owned();
    if doc["revision"] != next(tx, &stack.region, &family)? {
        return Err(Error::validation(
            "task definition family advanced before stack creation; retry CreateStack",
        ));
    }
    let count:i64=tx.query_row("SELECT count(*) FROM aws_catalog_resources WHERE service='ecs' AND region=? AND kind='taskDefinition' AND parent=''",[&stack.region],|row|row.get(0))?;
    if count >= 200 {
        return Err(Error::validation(
            "The simulator allows at most 200 taskDefinition resources per scope.",
        ));
    }
    let seq: i64 = tx.query_row(
        "SELECT next FROM aws_catalog_sequence WHERE id=1",
        [],
        |row| row.get(0),
    )?;
    if tx.execute(
        "UPDATE aws_catalog_sequence SET next=? WHERE id=1 AND next=?",
        [seq.checked_add(1).ok_or_else(internal)?, seq],
    )? != 1
    {
        return Err(Error::validation(
            "catalog sequence did not advance exactly once",
        ));
    }
    let mut tags = BTreeMap::new();
    if let Some(Value::Array(items)) = doc.as_object_mut().ok_or_else(internal)?.remove("tags") {
        for tag in items {
            tags.insert(
                tag["key"].as_str().unwrap_or_default().to_owned(),
                tag["value"].as_str().unwrap_or_default().to_owned(),
            );
        }
    }
    // The catalog truncates registration to milliseconds. Deregistration uses RFC3339Nano.
    doc["registeredAt"] =
        time::OffsetDateTime::from_unix_timestamp_nanos(i128::from(host.unix_millis()) * 1_000_000)
            .map_err(|_| internal())?
            .format(&time::format_description::well_known::Rfc3339)
            .map_err(|_| internal())?
            .into();
    let written=tx.execute("INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
        VALUES('ecs',?1,'taskDefinition','',?2,?3,?2,?4,?5,?6,1)",
        params![stack.region,r.physical_id,family,encode_document(&doc)?,encode(&tags),seq])
        .map_err(|err|if err.to_string().contains("UNIQUE"){Error::validation("A resource with this identity already exists.")}else{internal()})?;
    if written != 1 {
        return Err(Error::validation(
            "catalog write did not affect exactly one resource",
        ));
    }
    budget(tx)?;
    tx.execute(
        "INSERT INTO aws_cfn_ownership VALUES(?,?,?,?)",
        params![stack.region, r.kind, r.physical_id, stack.id],
    )?;
    Ok(())
}

pub(super) fn remove(
    tx: &Transaction<'_>,
    host: &dyn Host,
    stack: &Record,
    r: &Resource,
) -> Result<()> {
    let (raw,tags,seq,generation):(String,String,i64,i64)=tx.query_row(
        "SELECT document,tags,seq,generation FROM aws_catalog_resources WHERE service='ecs' AND arn=? AND region=? AND kind='taskDefinition'",
        params![r.physical_id,stack.region],|row|Ok((row.get(0)?,row.get(1)?,row.get(2)?,row.get(3)?)))?;
    let mut doc: Value = serde_json::from_str(&raw).map_err(|_| internal())?;
    let tags: BTreeMap<String, String> = serde_json::from_str(&tags).map_err(|_| internal())?;
    if !doc.is_object() {
        return Err(internal());
    }
    if doc["status"] == "INACTIVE" {
        return Ok(());
    }
    doc["status"] = "INACTIVE".into();
    doc["deregisteredAt"] = clock::timestamp(host).map_err(|_| internal())?.into();
    if tx.execute("UPDATE aws_catalog_resources SET document=?,tags=?,generation=generation+1 WHERE service='ecs' AND arn=? AND seq=? AND generation=?",
        params![encode_document(&doc).map_err(|_|internal())?,encode(&tags),r.physical_id,seq,generation])?!=1{return Err(internal());}
    budget(tx).map_err(|_| internal())
}
