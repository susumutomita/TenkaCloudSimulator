//! Guardrail record projection for the authorized catalog create/update hooks.
//! The catalog supplies identity, timestamps, tags, uniqueness and persistence.
use super::Error;
use serde_json::{Map, Value};

fn key_arn(value: &str) -> bool {
    let parts: Vec<_> = value.split(':').collect();
    let ["arn", partition, "kms", region, account, resource] = parts.as_slice() else {
        return false;
    };
    (partition == &"aws"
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
const POLICIES: [&str; 5] = [
    "topicPolicy",
    "contentPolicy",
    "wordPolicy",
    "sensitiveInformationPolicy",
    "contextualGroundingPolicy",
];

pub fn draft(request: &Value) -> Result<(), Error> {
    if request
        .get("guardrailVersion")
        .is_some_and(|v| v != "DRAFT")
    {
        return Err(Error::NotFound);
    }
    Ok(())
}

/// Return a replacement without mutating the previous record on rejection.
/// The seed is the generated create record or the current stored DRAFT.
pub fn replace(seed: &Value, request: &Value, updated_at: &str) -> Result<Value, Error> {
    let input = request.as_object().ok_or(Error::InvalidInput)?;
    let mut out = seed.as_object().ok_or(Error::InvalidInput)?.clone();
    if input.contains_key("automatedReasoningPolicyConfig")
        || input.contains_key("crossRegionConfig")
    {
        return Err(Error::InvalidInput);
    }
    for field in [
        "name",
        "description",
        "blockedInputMessaging",
        "blockedOutputsMessaging",
    ] {
        if let Some(value) = input.get(field) {
            out.insert(field.into(), value.clone());
        } else if field == "description" {
            out.remove(field);
        } else {
            return Err(Error::InvalidInput);
        }
    }
    out.remove("kmsKeyArn");
    if let Some(k) = input.get("kmsKeyId") {
        if !k.as_str().is_some_and(key_arn) {
            return Err(Error::InvalidInput);
        }
        out.insert("kmsKeyArn".into(), k.clone());
    }
    for policy in POLICIES {
        out.remove(policy);
        if let Some(config) = input.get(&format!("{policy}Config")) {
            let mut renamed = Map::new();
            for (key, value) in config.as_object().ok_or(Error::InvalidInput)? {
                let name = match key.as_str() {
                    "topicsConfig" => "topics",
                    "tierConfig" => "tier",
                    "filtersConfig" => "filters",
                    "wordsConfig" => "words",
                    "managedWordListsConfig" => "managedWordLists",
                    "piiEntitiesConfig" => "piiEntities",
                    "regexesConfig" => "regexes",
                    _ => return Err(Error::InvalidInput),
                };
                renamed.insert(name.to_owned(), value.clone());
            }
            out.insert(policy.into(), Value::Object(renamed));
        }
    }
    out.insert("updatedAt".into(), Value::String(updated_at.into()));
    Ok(Value::Object(out))
}
