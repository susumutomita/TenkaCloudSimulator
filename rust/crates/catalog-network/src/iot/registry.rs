//! Things, thing groups, policies and security profiles as stored metadata:
//! what the registry refuses before the common lifecycle stores a row.
use super::{flag, refuse};
use rusqlite::Transaction;
use std::collections::BTreeSet;
use tenka_sim_aws_catalog::{
    attach::{Attachment, Checked, Hook, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    raw::{self, Raw},
    references::Result,
    store::{Error::Database, Row},
};

pub(super) const HOOKS: &[Attachment] = &[
    ("iot.CreateThing.check", Hook::Check(thing)),
    ("iot.UpdateThing.check", Hook::Check(thing)),
    ("iot.DeleteThing.check", Hook::Check(version)),
    (
        "iot.DeleteThing.checkDelete",
        Hook::Stored(thing_unattached),
    ),
    ("iot.CreatePolicy.check", Hook::Check(policy)),
    (
        "iot.DeletePolicy.checkDelete",
        Hook::Stored(policy_unattached),
    ),
    ("iot.CreateThingGroup.check", Hook::Check(group)),
    ("iot.UpdateThingGroup.check", Hook::Check(group)),
    ("iot.DeleteThingGroup.check", Hook::Check(version)),
    ("iot.CreateSecurityProfile.check", Hook::Check(profile)),
    ("iot.UpdateSecurityProfile.check", Hook::Check(profile)),
    ("iot.DeleteSecurityProfile.check", Hook::Check(version)),
    ("iot.TagResource.check", Hook::Check(taggable)),
    ("iot.UntagResource.check", Hook::Check(taggable)),
    ("iot.ListTagsForResource.check", Hook::Check(taggable)),
];

/// Every registry resource keeps its first version.
fn version(input: &mut Fields) -> Checked {
    if super::number(input, "expectedVersion").is_some_and(|version| version != 1) {
        return Err(fault(
            "validation",
            "VersionConflictException",
            "The simulator stores version 1 of every IoT registry resource.",
        ));
    }
    Ok(())
}

/// The attributes that a payload stores. An empty value removes its attribute.
fn attributes(payload: &Fields) -> std::result::Result<Raw, tenka_sim_aws_catalog::value::Failure> {
    if flag(payload, "merge") {
        return Err(refuse(
            "Attribute merging is not supported by the simulator; send the complete attribute map.",
        ));
    }
    let sent = match payload.get("attributes") {
        Some(Raw::Object(sent)) => sent.clone(),
        _ => Fields::new(),
    };
    Ok(Raw::Object(
        sent.into_iter()
            .filter(|(_, value)| *value != Raw::String(String::new()))
            .collect(),
    ))
}

fn thing(input: &mut Fields) -> Checked {
    version(input)?;
    if input.contains_key("billingGroupName") {
        return Err(refuse(
            "Billing groups are not implemented by the simulator.",
        ));
    }
    if flag(input, "removeThingType") {
        return Err(refuse("removeThingType is not supported by the simulator."));
    }
    input.remove("removeThingType");
    if let Some(Raw::Object(payload)) = input.get("attributePayload") {
        let attributes = attributes(payload)?;
        input.remove("attributePayload");
        input.insert("attributes".into(), attributes);
    }
    Ok(())
}

fn group(input: &mut Fields) -> Checked {
    version(input)?;
    if input.contains_key("parentGroupName") {
        return Err(refuse(
            "Thing group hierarchies are not modeled by the simulator.",
        ));
    }
    if let Some(Raw::Object(properties)) = input.get_mut("thingGroupProperties")
        && let Some(Raw::Object(payload)) = properties.get("attributePayload")
    {
        let attributes = Fields::from([("attributes".into(), attributes(payload)?)]);
        properties.insert("attributePayload".into(), Raw::Object(attributes));
    }
    Ok(())
}

fn policy(input: &mut Fields) -> Checked {
    let text = text(input, "policyDocument");
    // The stored document must be one JSON value without anything after it.
    let complete = serde_json::from_str::<&serde_json::value::RawValue>(text).is_ok();
    let stated = raw::json_object(text.as_bytes())
        .is_ok_and(|document| !matches!(document.get("Statement"), None | Some(Raw::Null)));
    let written = text.split_whitespace().map(str::len).sum::<usize>();
    if !complete || !stated || written > 2048 {
        return Err(fault(
            "validation",
            "MalformedPolicyException",
            "The policy document must be a JSON object with a Statement and at most 2048 characters excluding whitespace.",
        ));
    }
    Ok(())
}

fn profile(input: &mut Fields) -> Checked {
    version(input)?;
    for member in [
        "deleteBehaviors",
        "deleteAlertTargets",
        "deleteAdditionalMetricsToRetain",
        "deleteMetricsExportConfig",
    ] {
        if flag(input, member) {
            return Err(refuse(
                "Security profile delete flags are not supported by the simulator; send the replacement members instead.",
            ));
        }
        input.remove(member);
    }
    let mut names = BTreeSet::new();
    if let Some(Raw::Array(behaviors)) = input.get("behaviors") {
        for behavior in behaviors {
            let name = match behavior {
                Raw::Object(behavior) => text(behavior, "name"),
                _ => "",
            };
            if !names.insert(name) {
                return Err(refuse(
                    "Behavior names must be unique within a security profile.",
                ));
            }
        }
    }
    Ok(())
}

/// Things carry attributes, not tags.
fn taggable(input: &mut Fields) -> Checked {
    let arn = text(input, "resourceArn");
    if arn.contains(":thing/") {
        return Err(refuse("Things cannot be tagged; use thing attributes."));
    }
    if arn.ends_with(":auditconfiguration") {
        return Err(refuse(
            "The audit configuration has no ARN and cannot be tagged.",
        ));
    }
    Ok(())
}

fn attached(tx: &Transaction<'_>, query: &str, arn: &str) -> Result<bool> {
    let count: i64 = tx
        .query_row(query, [arn], |row| row.get(0))
        .map_err(Database)?;
    Ok(count > 0)
}

fn policy_unattached(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    let query = "SELECT count(*) FROM aws_iot_policy_targets WHERE policy=?";
    if attached(tx, query, &row.arn)? {
        return Err(fault(
            "conflict",
            "DeleteConflictException",
            "The policy is attached to a certificate; detach it with DetachPolicy first.",
        )
        .into());
    }
    Ok(())
}

/// The reference does not say what AWS does. Refuse, so that no attachment is
/// lost silently.
fn thing_unattached(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    let query = "SELECT count(*) FROM aws_iot_thing_principals WHERE thing=?";
    if attached(tx, query, &row.arn)? {
        return Err(refuse(
            "The thing has attached principals; detach them with DetachThingPrincipal first.",
        )
        .into());
    }
    Ok(())
}
