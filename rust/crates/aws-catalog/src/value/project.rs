//! Render stored JSON through the output model. Missing or incompatible
//! children are omitted independently. Input requirements, ranges and blob
//! validation do not apply when reading a stored row.
use crate::{
    model::Model,
    raw::{self, MAX_DEPTH, Raw},
};

mod scalar;
pub(super) use scalar::float;
#[cfg(test)]
mod tests;

pub fn project(model: &Model, shape: &str, stored: &Raw, depth: usize) -> Option<Raw> {
    if depth > MAX_DEPTH * 2 || matches!(stored, Raw::Null | Raw::InvalidUtf8) {
        return None;
    }
    // Input JSON is read lazily past MAX_DEPTH. Stored output graphs can
    // legitimately continue for another MAX_DEPTH levels.
    let expanded;
    let stored = if let Raw::Deferred(json) = stored {
        expanded = raw::read(serde_json::from_str(json).ok()?, 0).ok()?;
        if matches!(expanded, Raw::Null) {
            return None;
        }
        &expanded
    } else {
        stored
    };
    let shape = model.shapes.get(shape)?;
    let project_child = |name: &str, value: &Raw| project(model, name, value, depth + 1);
    Some(match (shape.kind.as_str(), stored) {
        ("structure", _) if shape.document => stored.clone(),
        ("structure", Raw::Object(object)) => {
            let mut out = std::collections::BTreeMap::new();
            for (name, m) in &shape.members {
                if let Some(item) = object.get(name)
                    && let Some(value) = project_child(&m.shape, item)
                {
                    // EC2's Query name rewrite is for input only.
                    let wire = m
                        .location_name
                        .as_ref()
                        .filter(|s| {
                            !s.is_empty() && m.location.as_deref().is_none_or(str::is_empty)
                        })
                        .unwrap_or(name);
                    out.insert(wire.clone(), value);
                }
            }
            Raw::Object(out)
        }
        ("list", Raw::Array(items)) => {
            let m = shape.member.as_ref()?;
            Raw::Array(
                items
                    .iter()
                    .filter_map(|item| project_child(&m.shape, item))
                    .collect(),
            )
        }
        ("map", Raw::Object(object)) => {
            let m = shape.value.as_ref()?;
            Raw::Object(
                object
                    .iter()
                    .filter_map(|(k, item)| Some((k.clone(), project_child(&m.shape, item)?)))
                    .collect(),
            )
        }
        ("string" | "blob", Raw::String(_)) | ("boolean", Raw::Bool(_)) => stored.clone(),
        ("integer" | "long", Raw::Number(n)) => Raw::Number(n.parse::<i64>().ok()?.to_string()),
        ("float" | "double", Raw::Number(n)) => scalar::float(n, &model.metadata.protocol)?,
        ("timestamp", Raw::String(s)) => scalar::timestamp(
            s,
            &model.metadata.protocol,
            shape.timestamp_format.as_deref(),
        )?,
        _ => return None,
    })
}
