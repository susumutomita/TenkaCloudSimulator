//! Parse only static names and validate the required action shape.
use super::{allowed, field, unsupported};
use crate::{
    dispatch::Fields,
    raw::{self, Raw},
    store::Result,
};
fn name(input: &Fields, limit: usize) -> Result<String> {
    // Count Unicode scalar values like Go's dlName. Keep the static-name
    // ASCII subset and list the supported Japanese punctuation explicitly.
    static NAME: std::sync::LazyLock<regex::Regex> = std::sync::LazyLock::new(|| {
        regex::Regex::new(r"\A[a-zA-Z0-9 ._ー・、。（）「」『』【】［］[\p{Letter}&&[\p{Han}\p{Hiragana}\p{Katakana}]]-]+\z")
            .unwrap()
    });
    let s = field(input, "name");
    if s.chars().count() > limit || !NAME.is_match(s) {
        return Err(unsupported());
    }
    Ok(s.into())
}
fn object<'a>(input: &'a Fields, key: &str) -> Result<&'a Fields> {
    let Some(Raw::Object(o)) = input.get(key) else {
        return Err(unsupported());
    };
    Ok(o)
}
pub(super) fn parse(input: &Fields) -> Result<(String, String)> {
    allowed(
        input,
        &[
            "farmId",
            "queueId",
            "clientToken",
            "priority",
            "template",
            "templateType",
        ],
    )?;
    let source = field(input, "template");
    if field(input, "templateType") != "JSON"
        || source.len() > 65536
        || !raw::bounded_json(source.as_bytes())
    {
        return Err(unsupported());
    }
    // Require exactly one complete JSON document inside the template string.
    serde_json::from_str::<serde_json::Value>(source).map_err(|_| unsupported())?;
    let root = raw::json_object(source.as_bytes())?;
    allowed(&root, &["specificationVersion", "name", "steps"])?;
    if field(&root, "specificationVersion") != "jobtemplate-2023-09" {
        return Err(unsupported());
    }
    let Some(Raw::Array(steps)) = root.get("steps") else {
        return Err(unsupported());
    };
    let [Raw::Object(step)] = steps.as_slice() else {
        return Err(unsupported());
    };
    allowed(step, &["name", "script"])?;
    let mut node = step;
    for key in ["script", "actions", "onRun"] {
        node = object(node, key)?;
        if node.len() != 1 {
            return Err(unsupported());
        }
    }
    if field(node, "command").trim().is_empty() {
        return Err(unsupported());
    }
    Ok((name(&root, 128)?, name(step, 64)?))
}

#[test]
fn japanese_names_use_character_limits() {
    let job = "月次集計".repeat(32);
    let step = "集計".repeat(32);
    for (text, limit) in [(job, 128), (step, 64)] {
        let input = Fields::from([("name".into(), Raw::String(text.clone()))]);
        assert_eq!(name(&input, limit).unwrap(), text);
    }
}

#[test]
fn japanese_punctuation_in_static_names() {
    let text = "【月次・集計】「東京」『大阪』［確定］（報告、完了。）";
    let input = Fields::from([("name".into(), Raw::String(text.into()))]);
    assert_eq!(name(&input, 64).unwrap(), text);
}
