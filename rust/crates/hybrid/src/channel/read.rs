//! Reads the members of a JSON answer. An absent member and `null` have the empty value
//! of their type. A member with another type makes the whole answer unusable.
use serde_json::Value;
use std::collections::BTreeMap;

pub fn text(value: &Value) -> Option<String> {
    match value {
        Value::Null => Some(String::new()),
        Value::String(text) => Some(text.clone()),
        _ => None,
    }
}

pub fn flag(value: &Value) -> Option<bool> {
    match value {
        Value::Null => Some(false),
        Value::Bool(value) => Some(*value),
        _ => None,
    }
}

pub fn list<T>(value: &Value, read: impl Fn(&Value) -> Option<T>) -> Option<Vec<T>> {
    match value {
        Value::Null => Some(Vec::new()),
        Value::Array(items) => items.iter().map(read).collect(),
        _ => None,
    }
}

pub fn members<T>(
    value: &Value,
    read: impl Fn(&Value) -> Option<T>,
) -> Option<BTreeMap<String, T>> {
    match value {
        Value::Null => Some(BTreeMap::new()),
        Value::Object(members) => members
            .iter()
            .map(|(name, value)| Some((name.clone(), read(value)?)))
            .collect(),
        _ => None,
    }
}

/// A list of objects with two texts, as AWS states tags.
pub fn pairs(value: &Value, key: &str, named: &str) -> Option<Vec<(String, String)>> {
    list(value, |one| {
        (one.is_object() || one.is_null()).then_some(())?;
        Some((text(&one[key])?, text(&one[named])?))
    })
}

/// Takes `null` for the empty value of a type, as an absent member.
pub fn given<'de, D, T>(from: D) -> Result<T, D::Error>
where
    D: serde::Deserializer<'de>,
    T: Default + serde::Deserialize<'de>,
{
    let found = <Option<T> as serde::Deserialize>::deserialize(from)?;
    Ok(found.unwrap_or_default())
}
