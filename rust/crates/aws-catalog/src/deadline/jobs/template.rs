//! Resolve bounded metadata and validate the required action shape.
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
pub(super) fn parse(input: &Fields) -> Result<Plan> {
    allowed(
        input,
        &[
            "farmId",
            "queueId",
            "clientToken",
            "priority",
            "template",
            "templateType",
            "parameters",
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
    allowed(
        &root,
        &[
            "specificationVersion",
            "name",
            "steps",
            "parameterDefinitions",
        ],
    )?;
    if field(&root, "specificationVersion") != "jobtemplate-2023-09" {
        return Err(unsupported());
    }
    let (title, parameters) = resolve(&root, input)?;
    let mut steps = Vec::new();
    let mut consumers = BTreeMap::new();
    let mut total = 0;
    for step in objects(&root, "steps", 200)? {
        allowed(step, &["name", "script", "dependencies", "parameterSpace"])?;
        let label = name(step, 64)?;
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
        let mut parents = Vec::new();
        if step.contains_key("dependencies") {
            for dep in objects(step, "dependencies", 128)? {
                allowed(dep, &["dependsOn"])?;
                // Supporting earlier steps only gives an acyclic graph in declaration order.
                let count = consumers
                    .get_mut(field(dep, "dependsOn"))
                    .ok_or_else(unsupported)?;
                *count += 1;
                let index = steps
                    .iter()
                    .position(|s: &Step| s.label == field(dep, "dependsOn"))
                    .ok_or_else(unsupported)?;
                if *count > 32 || parents.contains(&index) {
                    return Err(unsupported());
                }
                parents.push(index);
            }
        }
        if consumers.insert(label.clone(), 0usize).is_some() {
            return Err(unsupported());
        }
        let range = if step.contains_key("parameterSpace") {
            Some(frames(object(step, "parameterSpace")?)?)
        } else {
            None
        };
        total += range.as_ref().map_or(1, |(_, r)| r.clone().count());
        if total > 10000 {
            return Err(unsupported());
        }
        steps.push(Step {
            label,
            parents,
            range,
        });
    }
    Ok(Plan {
        title,
        parameters,
        steps,
        total,
    })
}

use serde_json::{Value, json};
use std::{collections::BTreeMap, ops::RangeInclusive};

pub(super) struct Plan {
    pub title: String,
    pub parameters: BTreeMap<String, Value>,
    pub steps: Vec<Step>,
    pub total: usize,
}
pub(super) struct Step {
    pub label: String,
    pub parents: Vec<usize>,
    pub range: Option<(String, RangeInclusive<u32>)>,
}
fn objects<'a>(map: &'a Fields, key: &str, max: usize) -> Result<Vec<&'a Fields>> {
    let Some(Raw::Array(items)) = map.get(key) else {
        return Err(unsupported());
    };
    if items.is_empty() || items.len() > max {
        return Err(unsupported());
    }
    items
        .iter()
        .map(|v| {
            if let Raw::Object(o) = v {
                Ok(o)
            } else {
                Err(unsupported())
            }
        })
        .collect()
}
fn identifier(map: &Fields) -> Result<&str> {
    let id = field(map, "name");
    if id.is_empty()
        || id.len() > 64
        || id.starts_with(|c: char| c.is_ascii_digit())
        || !id.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
    {
        return Err(unsupported());
    }
    Ok(id)
}
fn frames(space: &Fields) -> Result<(String, RangeInclusive<u32>)> {
    allowed(space, &["taskParameterDefinitions"])?;
    let p = objects(space, "taskParameterDefinitions", 1)?[0];
    allowed(p, &["type", "name", "range"])?;
    if field(p, "type") != "INT" {
        return Err(unsupported());
    }
    let (a, b) = field(p, "range").split_once('-').ok_or_else(unsupported)?;
    let parse = |s: &str| s.parse::<u32>().map_err(|_| unsupported());
    let (a, b) = (parse(a)?, parse(b)?);
    if a > b || b - a >= 10000 {
        return Err(unsupported());
    }
    Ok((identifier(p)?.to_string(), a..=b))
}
fn resolve(root: &Fields, input: &Fields) -> Result<(String, BTreeMap<String, Value>)> {
    let mut values = BTreeMap::new();
    let mut title = field(root, "name").to_owned();
    let mut provided = if input.contains_key("parameters") {
        object(input, "parameters")?.clone()
    } else {
        Fields::new()
    };
    if root.contains_key("parameterDefinitions") {
        for p in objects(root, "parameterDefinitions", 50)? {
            allowed(p, &["name", "type", "default"])?;
            let id = identifier(p)?;
            if field(p, "type") != "STRING" || values.contains_key(id) {
                return Err(unsupported());
            }
            let value = match provided.remove(id) {
                Some(Raw::Object(v)) if v.len() == 1 => field(&v, "string").to_owned(),
                None => field(p, "default").to_owned(),
                _ => return Err(unsupported()),
            };
            if value.is_empty() || value.chars().count() > 1024 || value.contains(['{', '}', '\0'])
            {
                return Err(unsupported());
            }
            title = title.replace(&format!("{{{{Param.{id}}}}}"), &value);
            if title.len() > 65536 {
                return Err(unsupported());
            }
            values.insert(id.to_owned(), json!({"string":value}));
        }
    }
    if !provided.is_empty() {
        return Err(unsupported());
    }
    let title = name(&Fields::from([("name".into(), Raw::String(title))]), 128)?;
    Ok((title, values))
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

#[test]
fn string_parameter_limit_counts_unicode_scalars_separately_from_the_title() {
    let root = raw::json_object(
        br#"{"name":"fixed","parameterDefinitions":[{"name":"Label","type":"STRING"}]}"#,
    )
    .unwrap();
    let resolve_label = |text: &str| {
        let fields = raw::json_object(
            json!({"parameters":{"Label":{"string":text}}})
                .to_string()
                .as_bytes(),
        )
        .unwrap();
        resolve(&root, &fields)
    };
    let label = "月".repeat(1024);
    let (name, values) = resolve_label(&label).unwrap();
    assert_eq!(name, "fixed");
    assert_eq!(values["Label"]["string"], label);
    assert!(resolve_label(&"月".repeat(1025)).is_err());
    assert!(resolve_label("a\0b").is_err());
}
