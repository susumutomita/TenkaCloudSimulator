//! What a value is whatever the stack is.
use super::{
    document::is_exact_number,
    value::{EMPTY, Fields, Pattern, items, pattern, string},
};
use std::{collections::HashMap, sync::LazyLock};
use tenka_sim_rules::cfn::{Object, Value};

/// A name in the text of Fn::Sub.
static SUBSTITUTION: Pattern = LazyLock::new(|| pattern(r"\$\{[^}]*\}"));

/// More than an ARN needs. Without a limit, each level of nested calls could double
/// the text.
const MAX_CONSTANT: usize = 2048;

/// The names that the text of Fn::Sub reads, with what is before each of them, and
/// what is after the last one.
pub(super) fn substitutions(text: &str) -> (Vec<(&str, &str)>, &str) {
    let (mut found, mut end) = (Vec::new(), 0);
    for name in SUBSTITUTION.find_iter(text) {
        found.push((
            &text[end..name.start()],
            &text[name.start() + 2..name.end() - 1],
        ));
        end = name.end();
    }
    (found, &text[end..])
}

/// Puts constant texts together, unless the result is too long.
fn joined(texts: &[String], separator: &str) -> Option<String> {
    let size: usize = texts.iter().map(|text| text.len() + separator.len()).sum();
    (size <= MAX_CONSTANT + separator.len()).then(|| texts.join(separator))
}

/// Evaluates the forms that CDK uses to build an ARN from pseudo parameters. Anything
/// that depends on the stack is not constant.
pub(super) fn constant(value: &Value, region: &str) -> Option<String> {
    let call = match value {
        Value::String(text) => return Some(text.clone()),
        Value::Number(text) => return is_exact_number(text).then(|| text.clone()),
        _ => value.object().filter(|call| call.len() == 1)?,
    };
    if let Some(name) = string(call.at("Ref")) {
        return pseudo(name, region).map(str::to_owned);
    }
    let (pattern, own) = match call.at("Fn::Sub") {
        Value::Array(pair) if pair.len() == 2 => (&pair[0], pair[1].object()),
        pattern => (pattern, Some(&EMPTY)),
    };
    if let (Value::String(text), Some(own)) = (pattern, own) {
        return substituted(text, own, region);
    }
    let [Value::String(separator), Value::Array(parts)] = items(call.at("Fn::Join")) else {
        return None;
    };
    let texts: Option<Vec<_>> = parts.iter().map(|part| constant(part, region)).collect();
    joined(&texts?, separator)
}

fn pseudo<'a>(name: &str, region: &'a str) -> Option<&'a str> {
    match name {
        "AWS::Partition" => Some("aws"),
        "AWS::Region" => Some(region),
        "AWS::URLSuffix" => Some("amazonaws.com"),
        _ => None,
    }
}

fn substituted(text: &str, own: &Object, region: &str) -> Option<String> {
    // A name can be used often, and its value can be another call.
    let mut known = HashMap::new();
    let mut texts = Vec::new();
    let (names, rest) = substitutions(text);
    for (before, name) in names {
        if !known.contains_key(name) {
            let result = match own.get(name) {
                Some(value) => constant(value, region)?,
                None => pseudo(name, region)?.to_owned(),
            };
            known.insert(name, result);
        }
        texts.push(before.to_owned());
        texts.push(known[name].clone());
    }
    texts.push(rest.to_owned());
    joined(&texts, "")
}
