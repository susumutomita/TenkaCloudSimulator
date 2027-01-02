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
        "gameliftstreams.GetStreamGroup.handle",
        Hook::Handle(groups),
    ),
    (
        "gameliftstreams.ListStreamGroups.handle",
        Hook::Handle(groups),
    ),
    (
        "gameliftstreams.TagResource.check",
        Hook::Check(stream_tags),
    ),
    (
        "gameliftstreams.UntagResource.check",
        Hook::Check(stream_tags),
    ),
    (
        "gameliftstreams.ListTagsForResource.check",
        Hook::Check(stream_tags),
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

fn stream_tags(input: &mut Fields) -> Checked {
    let target = text(input, "ResourceArn")
        .splitn(6, ':')
        .nth(5)
        .and_then(|path| path.split_once('/'));
    if !matches!(target, Some(("application",id)) if id.starts_with("a-") && !id.contains('/'))
        && !matches!(target, Some(("streamgroup",id)) if id.starts_with("sg-") && !id.contains('/'))
    {
        return Err(fault(
            "unimplemented",
            "",
            "Only application and stream group tags are supported.",
        ));
    }
    Ok(())
}

// Read-time projection only. Never persist expiry or change associated resources.
fn project_expiry(row: &mut store::Row, now: OffsetDateTime) -> Result<()> {
    let expires = OffsetDateTime::parse(
        text(&row.document, "ExpiresAt"),
        &time::format_description::well_known::Rfc3339,
    )
    .map_err(|_| store::Error::Invalid("stream group expiry"))?;
    if now >= expires {
        row.document
            .insert("Status".into(), Raw::String("EXPIRED".into()));
    }
    Ok(())
}

fn groups(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    let res = attach::resource(q, "streamGroup")?;
    if q.call.name == "GetStreamGroup" {
        attach::only(q, &[])?;
        let (mut row, _) = q.lookup(res)?;
        project_expiry(&mut row, q.env.now)?;
        return Ok(out.output(&row)?);
    }
    attach::only(q, &["NextToken", "MaxResults"])?;
    // ListStreamGroups uses the service-wide list action, not a group ARN.
    q.auth.authorize("*")?;
    let model = q.call.service.model();
    let op = &model.operations[q.call.name];
    let keys = page::Keys::bind(model, op);
    let limit = keys.limit(model, op, input, 25).map_err(Failure::from)?;
    let rows = store::read::list(q.db, "gameliftstreams", &q.call.region, "streamGroup", "")?;
    let mut selected = keys
        .select(q.call.name, &q.call.region, input, rows, limit, false)
        .map_err(Failure::from)?;
    for row in &mut selected.rows {
        project_expiry(row, q.env.now)?;
    }
    Ok(out.list_output(res, &selected.rows, &keys.output_token, &selected.next)?)
}
