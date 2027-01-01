//! Guardrail drafts, application inference profiles and the operator's own
//! foundation models. Nothing here runs a model.
use crate::{
    attach::{Attachment, Checked, Hook, Input, missing, refuse, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::{Fault, Raw},
    references::Result,
    value::Failure,
};
mod foundation;
#[cfg(test)]
mod tests;

pub(crate) const HOOKS: &[Attachment] = &[
    ("bedrock.CreateGuardrail.check", Hook::Check(policies)),
    ("bedrock.UpdateGuardrail.check", Hook::Check(policies)),
    ("bedrock.GetGuardrail.check", Hook::Check(draft)),
    ("bedrock.DeleteGuardrail.check", Hook::Check(draft)),
    ("bedrock.ListGuardrails.check", Hook::Check(named)),
    ("bedrock.CreateInferenceProfile.check", Hook::Check(copied)),
    ("bedrock.ListInferenceProfiles.check", Hook::Check(own)),
    ("bedrock.GetFoundationModel", Hook::Handle(models)),
    ("bedrock.ListFoundationModels", Hook::Handle(models)),
];

/// Request members and the names under which GetGuardrail returns them.
const READS: [(&str, &str); 6] = [
    ("kmsKeyId", "kmsKeyArn"),
    ("topicPolicyConfig", "topicPolicy"),
    ("contentPolicyConfig", "contentPolicy"),
    ("wordPolicyConfig", "wordPolicy"),
    (
        "sensitiveInformationPolicyConfig",
        "sensitiveInformationPolicy",
    ),
    (
        "contextualGroundingPolicyConfig",
        "contextualGroundingPolicy",
    ),
];

fn invalid(message: &str) -> Failure {
    refuse("ValidationException", message)
}

fn key_arn(value: &str) -> bool {
    let parts: Vec<_> = value.split(':').collect();
    let ["arn", partition, "kms", region, account, resource] = parts.as_slice() else {
        return false;
    };
    (*partition == "aws"
        || partition
            .strip_prefix("aws-")
            .is_some_and(|s| !s.is_empty()))
        && !region.is_empty()
        && region
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
        && account.len() == 12
        && account.bytes().all(|b| b.is_ascii_digit())
        && resource.strip_prefix("key/").is_some_and(|s| {
            s.len() == 36 && s.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
        })
}

fn policies(input: &mut Fields) -> Checked {
    for name in ["automatedReasoningPolicyConfig", "crossRegionConfig"] {
        if input.contains_key(name) {
            return Err(invalid(&format!(
                "{name}: automated reasoning policies and cross-Region guardrail profiles are not supported by the simulator."
            )));
        }
    }
    if input.contains_key("kmsKeyId") && !key_arn(text(input, "kmsKeyId")) {
        return Err(invalid(
            "kmsKeyId must be a KMS key ARN in the simulator; key IDs and aliases are not resolved.",
        ));
    }
    for (member, name) in READS {
        let Some(mut value) = input.remove(member) else {
            continue;
        };
        if let Raw::Object(policy) = &mut value {
            *policy = std::mem::take(policy)
                .into_iter()
                .map(|(key, items)| (key.strip_suffix("Config").unwrap_or(&key).to_owned(), items))
                .collect();
        }
        input.insert(name.into(), value);
    }
    Ok(())
}

/// Only the working draft exists: no operation makes a numbered version.
fn draft(input: &mut Fields) -> Checked {
    match input.get("guardrailVersion") {
        Some(Raw::String(version)) if version != "DRAFT" => Err(refuse(
            "ResourceNotFoundException",
            format!(
                "Guardrail version {version} does not exist; only the DRAFT version is stored."
            ),
        )),
        _ => Ok(()),
    }
}

/// A list names its guardrail by ID or by ARN.
fn named(input: &mut Fields) -> Checked {
    if let Some(Raw::String(id)) = input.get_mut("guardrailIdentifier") {
        *id = id.rsplit('/').next().unwrap_or_default().to_owned();
    }
    Ok(())
}

fn foundation_arn(arn: &str) -> bool {
    let part = |s: &str, max: usize| {
        (1..=max).contains(&s.len())
            && s.bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
    };
    let Some((head, id)) = arn.split_once("::foundation-model/") else {
        return false;
    };
    let head: Vec<_> = head.split(':').collect();
    let ["arn", partition, "bedrock", region] = head.as_slice() else {
        return false;
    };
    let mut versions = id.split(':');
    let names: Vec<_> = versions.next().unwrap_or_default().split('.').collect();
    (*partition == "aws"
        || partition
            .strip_prefix("aws-")
            .is_some_and(|s| !s.is_empty()))
        && part(region, 20)
        && (2..=4).contains(&names.len())
        && names.iter().all(|name| part(name, 63))
        && versions.clone().count() <= 2
        && versions.all(|version| part(version, 63))
}

fn copied(input: &mut Fields) -> Checked {
    let model = match input.get("modelSource") {
        Some(Raw::Object(source)) => text(source, "copyFrom"),
        _ => "",
    };
    if !foundation_arn(model) {
        return Err(invalid(
            "modelSource.copyFrom must be a foundation model ARN; copying a system-defined inference profile is not supported by the simulator.",
        ));
    }
    let model = Fields::from([("modelArn".into(), Raw::String(model.into()))]);
    input.remove("modelSource");
    input.insert("models".into(), Raw::Array(vec![Raw::Object(model)]));
    Ok(())
}

/// The profiles that AWS owns do not exist here.
fn own(input: &mut Fields) -> Checked {
    if text(input, "typeEquals") != "APPLICATION" {
        return Err(invalid(
            "The simulator lists only application inference profiles; set typeEquals to APPLICATION.",
        ));
    }
    Ok(())
}

fn models(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    crate::attach::only(q, &[])?;
    let region = q.call.region.clone();
    let id = text(q.input, "modelIdentifier");
    let id = (q.call.name == "GetFoundationModel").then_some(id);
    let target = foundation::target(&region, id).map_err(|_| {
        Failure::from(Fault::invalid(
            "Use a foundation-model ARN in the request Region.",
        ))
    })?;
    q.auth.authorize(&target)?;
    let row = |model: foundation::Model| {
        Raw::Object(Fields::from([
            ("modelId".into(), Raw::String(model.id)),
            ("modelArn".into(), Raw::String(model.arn)),
        ]))
    };
    let (name, value) = match foundation::inventory(&region, id, &q.operator().bedrock_models) {
        Ok(foundation::Reply::Details(model)) => ("modelDetails", row(model)),
        Ok(foundation::Reply::Summaries(models)) => (
            "modelSummaries",
            Raw::Array(models.into_iter().map(row).collect()),
        ),
        Err(_) => {
            return Err(
                missing("The requested foundation model is not in the local catalog.").into(),
            );
        }
    };
    Ok(Fields::from([(name.into(), value)]))
}
