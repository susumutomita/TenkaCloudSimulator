//! Custom bus metadata and existing rules. No dispatch, targets or connections.
use super::{Fields, Validator, Value, text};
use crate::{
    raw::{Fault, Raw},
    value::Failure,
};

fn invalid(message: impl Into<String>) -> Failure {
    Failure {
        fault: Fault::invalid(message),
        code: Some("ValidationException".into()),
        fields: Fields::new(),
    }
}

fn new_bus(input: &Fields) -> Result<(), Failure> {
    if let Some(Raw::String(name)) = input.get("Name") {
        if name == "default" {
            return Err(invalid(
                "The default event bus is reserved and not modeled by the simulator.",
            ));
        }
        if name.contains('/') {
            return Err(invalid(
                "Partner event buses need partner event sources, which the simulator does not implement.",
            ));
        }
    }
    Ok(())
}

fn custom(input: &Fields, member: &str) -> Result<(), Failure> {
    if matches!(input.get(member),Some(Raw::String(name)) if name!="default" && !name.ends_with(":event-bus/default"))
    {
        return Ok(());
    }
    Err(invalid(format!(
        "{member} must name a custom event bus; the simulator does not model the default event bus."
    )))
}

fn taggable(input: &Fields) -> Result<(), Failure> {
    if matches!(input.get("ResourceARN"),Some(Raw::String(arn)) if arn.contains(":rule/") || arn.contains(":event-bus/"))
    {
        return Ok(());
    }
    Err(invalid("Only rules and event buses can be tagged."))
}

pub(crate) fn delete_rule(spec: &Value) -> bool {
    spec["Name"] == "DeleteRule"
        && spec["Resource"] == "rule"
        && spec["Parent"] == "EventBusName"
        && spec["Kind"] == "delete"
        && spec["Lookup"] == "Name"
        && spec["Check"] == "events.DeleteRule.check"
        && spec["CheckDelete"] == "events.DeleteRule.checkDelete"
}

// The target table belongs to the Go implementation. Never assume that a
// missing or unreadable table means that a rule has no targets.
pub(crate) fn check_delete(
    tx: &rusqlite::Transaction<'_>,
    arn: &str,
) -> crate::references::Result<()> {
    let linked: bool = tx
        .query_row(
            "SELECT EXISTS(SELECT 1 FROM main.aws_events_targets WHERE rule=?1)",
            [arn],
            |row| row.get(0),
        )
        .map_err(crate::store::Error::from)?;
    if linked {
        return Err(invalid("Rule can't be deleted since it has targets.").into());
    }
    Ok(())
}

pub(crate) fn validator(spec: &Value) -> Option<Validator> {
    let name = text(spec, "Name");
    if text(spec, "Check") != format!("events.{name}.check") {
        return None;
    }
    match (
        name,
        text(spec, "Kind"),
        text(spec, "Resource"),
        text(spec, "Lookup"),
    ) {
        ("CreateArchive", "create", "archive", "")
        | ("UpdateArchive", "update", "archive", "ArchiveName") => {
            Some(super::events_pattern::archive)
        }
        _ if delete_rule(spec) => Some(|input| custom(input, "EventBusName")),
        ("CreateEventBus", "create", "eventBus", "") => Some(new_bus),
        ("DescribeEventBus", "read", "eventBus", "Name")
        | ("UpdateEventBus", "update", "eventBus", "Name")
        | ("DeleteEventBus", "delete", "eventBus", "Name") => Some(|input| custom(input, "Name")),
        ("DescribeRule", "read", "rule", "Name")
        | ("ListRules", "list", "rule", "")
        | ("EnableRule" | "DisableRule", "update", "rule", "Name")
            if spec["Parent"] == "EventBusName" =>
        {
            Some(|input| custom(input, "EventBusName"))
        }
        ("TagResource", "tag", "", "ResourceARN")
        | ("UntagResource", "untag", "", "ResourceARN")
        | ("ListTagsForResource", "list-tags", "", "ResourceARN") => Some(taggable),
        _ => None,
    }
}

#[test]
fn events_custom_bus_metadata() {
    let input = crate::raw::json_object(br#"{"Name":"orders"}"#).unwrap();
    assert!(new_bus(&input).is_ok());
    assert!(custom(&input, "Name").is_ok());
    let bus = "arn:aws:events:us-east-1:000000000000:event-bus/orders";
    let rule = "arn:aws:events:us-east-1:000000000000:rule/orders/paid";
    let parent = Fields::from([("EventBusName".into(), Raw::String(bus.into()))]);
    assert!(custom(&parent, "EventBusName").is_ok());
    for arn in [bus, rule] {
        let tags = Fields::from([("ResourceARN".into(), Raw::String(arn.into()))]);
        assert!(taggable(&tags).is_ok());
    }
}
