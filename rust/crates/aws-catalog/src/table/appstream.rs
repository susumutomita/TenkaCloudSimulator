//! Local stack, application and app block metadata checks.
use super::{Failure, Fault, Fields, Value};
use crate::raw::Raw;
use std::sync::LazyLock;

pub(crate) fn tag_spec(model: &str, spec: &Value) -> bool {
    model == "appstream"
        && spec["Name"] == "TagResource"
        && spec["Kind"] == "tag"
        && spec["Lookup"] == "ResourceArn"
        && spec["Check"] == "appstream.TagResource.check"
        && spec.as_object().is_some_and(|m| m.len() == 4)
}

fn clean(text: &str) -> bool {
    !text
        .chars()
        .any(|c| c.is_control() && !matches!(c, '\t' | '\r' | '\n'))
}

fn valid(value: &Raw) -> bool {
    match value {
        Raw::String(text) => clean(text),
        Raw::Array(items) => items.iter().all(valid),
        Raw::Object(fields) => valid_fields(fields),
        _ => true,
    }
}

fn valid_fields(fields: &Fields) -> bool {
    fields.iter().all(|(key, value)| clean(key) && valid(value))
}

pub(super) fn tags(fields: &Fields) -> Result<(), Failure> {
    let invalid = |message: &str| Failure {
        fields: Fields::new(),
        fault: Fault::invalid(message),
        code: Some("InvalidParameterCombinationException".into()),
    };
    if !valid_fields(fields) {
        return Err(invalid("Text members must not contain control characters."));
    }
    // Go's appStreamTags applies the character class after the first rune.
    static SUFFIX: LazyLock<regex::Regex> = LazyLock::new(|| {
        regex::Regex::new(r"\A[\p{L}\p{Z}\p{N}_.:/=+\-@]*\z").expect("AppStream tag suffix")
    });
    if let Some(Raw::Object(tags)) = fields.get("Tags") {
        for key in tags.keys() {
            let mut chars = key.chars();
            if key.starts_with("aws:") || chars.next().is_none() || !SUFFIX.is_match(chars.as_str())
            {
                return Err(invalid(
                    "Tag keys must not start with aws: and may contain only letters, numbers, spaces and _ . : / = + - @.",
                ));
            }
        }
    }
    Ok(())
}

pub(crate) const HOOKS: &[crate::attach::Attachment] = &[
    (
        "appstream.CreateApplication.check",
        crate::attach::Hook::Check(|fields| tags(fields)),
    ),
    (
        "appstream.CreateAppBlock.check",
        crate::attach::Hook::Check(block),
    ),
];

// Validate the metadata only. The catalog never reads the referenced objects.
fn block(fields: &mut Fields) -> crate::attach::Checked {
    tags(fields)?;
    if crate::attach::text(fields, "PackagingType") == "APPSTREAM2" {
        return Ok(());
    }
    if !fields.contains_key("SetupScriptDetails") {
        return Err(crate::attach::fault(
            "validation",
            "InvalidParameterCombinationException",
            "SetupScriptDetails must be provided for the CUSTOM packaging type.",
        ));
    }
    if fields.contains_key("PostSetupScriptDetails") {
        return Err(crate::attach::fault(
            "validation",
            "ValidationException",
            "PostSetupScriptDetails requires the APPSTREAM2 packaging type.",
        ));
    }
    Ok(())
}
