//! Deadline Cloud render farm metadata. No worker execution or rendering.
pub(crate) mod jobs;
use crate::{
    dispatch::Fields,
    members::text,
    raw::{Fault, Raw},
    value::Failure,
};
use serde_json::Value;
use std::sync::LazyLock;

pub(crate) type Check = fn(&Fields) -> Result<(), Failure>;
pub(crate) fn check(spec: &Value) -> Option<Check> {
    let name = text(spec, "Name");
    if text(spec, "Check") != format!("deadline.{name}.check") || !spec["Record"].is_null() {
        return None;
    }
    match (name, text(spec, "Kind"), text(spec, "Resource")) {
        ("CreateFarm", "create", "farm") | ("CreateQueue", "create", "queue") => Some(tags),
        ("CreateFleet", "create", "fleet") => Some(fleet),
        ("UpdateFleet", "update", "fleet") if merged("deadline", spec) => Some(configuration),
        ("CreateLimit", "create", "limit") | ("UpdateLimit", "update", "limit") => Some(limit),
        ("TagResource", "tag", "") if spec["Lookup"] == "resourceArn" => Some(tag),
        ("UntagResource", "untag", "") | ("ListTagsForResource", "list-tags", "")
            if spec["Lookup"] == "resourceArn" =>
        {
            Some(target)
        }
        _ => None,
    }
}

pub(crate) fn merged(model: &str, spec: &Value) -> bool {
    model == "deadline"
        && spec["Name"] == "UpdateFleet"
        && spec["Kind"] == "update"
        && spec["Resource"] == "fleet"
        && spec["Check"] == "deadline.UpdateFleet.check"
        && spec["Merged"] == "deadline.UpdateFleet.merged"
}

pub(crate) fn defaults(name: &str, input: &mut Fields) {
    match name {
        "CreateQueue" => {
            input
                .entry("defaultBudgetAction".into())
                .or_insert_with(|| Raw::String("NONE".into()));
        }
        "CreateFleet" => {
            input
                .entry("minWorkerCount".into())
                .or_insert_with(|| Raw::Number("0".into()));
        }
        _ => {}
    }
}
fn tags(input: &Fields) -> Result<(), Failure> {
    if let Some(Raw::Object(map)) = input.get("tags")
        && map.keys().any(|key| {
            key.as_bytes()
                .get(..4)
                .is_some_and(|p| p.eq_ignore_ascii_case(b"aws:"))
        })
    {
        return Err(
            Fault::invalid("Tag keys must not start with the reserved prefix aws:.").into(),
        );
    }
    Ok(())
}
fn target(input: &Fields) -> Result<(), Failure> {
    static ARN: LazyLock<regex::Regex> = LazyLock::new(|| {
        regex::Regex::new(r"^arn:[a-z-]+:deadline:[a-z0-9-]+:[0-9]{12}:farm/farm-[0-9a-f]{32}(/queue/queue-[0-9a-f]{32}|/fleet/fleet-[0-9a-f]{32})?$").unwrap()
    });
    if !matches!(input.get("resourceArn"),Some(Raw::String(s)) if ARN.is_match(s)) {
        return Err(
            Fault::invalid("resourceArn must be the ARN of a farm, queue or fleet.").into(),
        );
    }
    Ok(())
}
fn tag(input: &Fields) -> Result<(), Failure> {
    target(input)?;
    tags(input)
}
fn number(input: &Fields, key: &str) -> Option<i64> {
    match input.get(key)? {
        Raw::Number(n) => n.parse().ok(),
        _ => None,
    }
}
fn limit(input: &Fields) -> Result<(), Failure> {
    if number(input, "maxCount") == Some(0) {
        return Err(Fault::invalid("maxCount must not be 0; use -1 for no restriction.").into());
    }
    Ok(())
}
fn configuration(input: &Fields) -> Result<(), Failure> {
    if let Some(Raw::Object(map)) = input.get("configuration")
        && map.len() != 1
    {
        return Err(Fault::invalid(
            "A fleet configuration holds exactly one of customerManaged or serviceManagedEc2.",
        )
        .into());
    }
    Ok(())
}
pub(crate) fn workers(input: &Fields) -> Result<(), Failure> {
    if let (Some(min), Some(max)) = (
        number(input, "minWorkerCount"),
        number(input, "maxWorkerCount"),
    ) && max >= 0
        && min > max
    {
        return Err(Fault::invalid("minWorkerCount must not exceed maxWorkerCount.").into());
    }
    Ok(())
}
fn fleet(input: &Fields) -> Result<(), Failure> {
    tags(input)?;
    configuration(input)?;
    workers(input)
}
