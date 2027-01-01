//! Shared input checks for creating stack metadata and adding tags.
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
