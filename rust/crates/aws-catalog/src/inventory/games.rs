//! GameLift catalog settings only. No fleet, placement, or session actions.
use super::*;
use attach::{Checked, fault};

pub(crate) const SERVERS: &[Attachment] = &[
    ("gamelift.CreateAlias.check", Hook::Check(alias)),
    ("gamelift.UpdateAlias.check", Hook::Check(alias)),
    ("gamelift.CreateGameSessionQueue.check", Hook::Check(queue)),
    ("gamelift.UpdateGameSessionQueue.check", Hook::Check(queue)),
    (
        "gamelift.CreateMatchmakingRuleSet.check",
        Hook::Check(rules),
    ),
];

fn invalid(message: &str) -> Failure {
    fault("validation", "InvalidRequestException", message)
}

fn alias(input: &mut Fields) -> Checked {
    if let Some(Raw::Object(strategy)) = input.get("RoutingStrategy")
        && (text(strategy, "Type") != "TERMINAL" || strategy.contains_key("FleetId"))
    {
        return Err(invalid(
            "Only TERMINAL aliases without a fleet are supported.",
        ));
    }
    Ok(())
}

fn queue(input: &mut Fields) -> Checked {
    if matches!(input.get("Destinations"),Some(Raw::Array(items)) if !items.is_empty()) {
        return Err(invalid(
            "Game session queue destinations are not supported.",
        ));
    }
    if input.contains_key("NotificationTarget") || input.contains_key("CustomEventData") {
        return Err(fault(
            "unimplemented",
            "",
            "Only local queue settings are supported.",
        ));
    }
    Ok(())
}

// Keep the original body in the document. No evaluation or matchmaking.
fn rules(input: &mut Fields) -> Checked {
    let Ok(Value::Object(doc)) = serde_json::from_str::<Value>(text(input, "RuleSetBody")) else {
        return Err(invalid("RuleSetBody must be a JSON object."));
    };
    if !doc.contains_key("ruleLanguageVersion") || !doc.contains_key("teams") {
        return Err(invalid(
            "RuleSetBody must contain ruleLanguageVersion and teams.",
        ));
    }
    Ok(())
}

pub(crate) const STREAMS: &[Attachment] = &[
    (
        "gameliftstreams.TagResource.check",
        Hook::Check(application_tags),
    ),
    (
        "gameliftstreams.UntagResource.check",
        Hook::Check(application_tags),
    ),
    (
        "gameliftstreams.ListTagsForResource.check",
        Hook::Check(application_tags),
    ),
    (
        "gameliftstreams.UpdateApplication.check",
        Hook::Check(|input| {
            if input
                .keys()
                .any(|key| !matches!(key.as_str(), "Description" | "Identifier"))
            {
                return Err(fault(
                    "unimplemented",
                    "",
                    "Only the application description can be changed.",
                ));
            }
            if !input.contains_key("Description") {
                return Err(fault(
                    "unimplemented",
                    "",
                    "A description is required for a local edit.",
                ));
            }
            Ok(())
        }),
    ),
    (
        "gameliftstreams.UpdateApplication.merged",
        Hook::Merged(|doc, _| {
            if doc.contains_key("ApplicationLogOutputUri")
                || doc.contains_key("ApplicationLogPaths")
            {
                return Err(fault(
                    "unimplemented",
                    "",
                    "Applications with log settings cannot be changed locally.",
                ));
            }
            Ok(())
        }),
    ),
];

fn application_tags(input: &mut Fields) -> Checked {
    if !text(input, "ResourceArn")
        .split_once(":application/")
        .is_some_and(|(_, id)| id.starts_with("a-") && !id.contains('/'))
    {
        return Err(fault(
            "unimplemented",
            "",
            "Only stored application tags are supported.",
        ));
    }
    Ok(())
}
