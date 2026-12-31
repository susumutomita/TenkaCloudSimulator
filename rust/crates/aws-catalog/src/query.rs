//! AWS Query form decoder. Action and Version are handled by the dispatcher.
//! Keep numeric lexemes intact for the later typed shape validator.
mod form;
#[cfg(test)]
mod tests;

use crate::{
    model::{Member, Model, Operation, Shape},
    raw::{Fault, MAX_DEPTH, MAX_NODES, Raw},
};
use form::Node;
use std::collections::BTreeMap;

pub fn input(
    model: &Model,
    op: &Operation,
    form: &BTreeMap<String, Vec<String>>,
) -> Result<Raw, Fault> {
    decode(model, op, Node::build(form)?)
}

pub fn input_bytes(model: &Model, op: &Operation, form: &crate::form::Form) -> Result<Raw, Fault> {
    decode(model, op, Node::build(form)?)
}
fn decode(model: &Model, op: &Operation, root: Node<'_>) -> Result<Raw, Fault> {
    let raw = match op.input.as_deref().filter(|s| !s.is_empty()) {
        Some(name) => value(model, name, &root, false, 0)?.ok_or_else(incomplete)?,
        None => Raw::Object(BTreeMap::new()),
    };
    if let Some(path) = root.unused() {
        let mut fault = Fault::invalid(format!(
            "Unknown parameter {path} is not part of the official input shape."
        ));
        if ec2(model) {
            fault.kind = "unsupported".into();
        }
        return Err(fault);
    }
    Ok(raw)
}

fn ec2(model: &Model) -> bool {
    model.metadata.protocol == "ec2"
}

fn location<'a>(model: &'a Model, m: &'a Member) -> Option<&'a str> {
    m.location_name
        .as_deref()
        .filter(|s| !s.is_empty())
        .or_else(|| {
            model
                .shapes
                .get(&m.shape)?
                .location_name
                .as_deref()
                .filter(|s| !s.is_empty())
        })
}

// Go rewrites a copy of EC2's input graph. Compute its names on demand to
// leave shared output shapes and their XML names unchanged.
fn serial(model: &Model, name: &str, m: &Member) -> String {
    if ec2(model) {
        if let Some(q) = m.query_name.as_deref().filter(|s| !s.is_empty()) {
            return q.to_owned();
        }
        if let Some(loc) = location(model, m) {
            let mut key = loc.to_owned();
            if let Some(c) = key.get_mut(..1) {
                c.make_ascii_uppercase()
            }
            return key;
        }
        return name.to_owned();
    }
    location(model, m).unwrap_or(name).to_owned()
}

/// Key consumed by the input validator. Shape-level location names affect
/// Query parameter names but only member-level aliases rename body fields.
pub fn wire_name(model: &Model, name: &str, m: &Member) -> String {
    if m.location.as_deref().is_some_and(|s| !s.is_empty()) {
        return name.to_owned();
    }
    if ec2(model) {
        return serial(model, name, m);
    }
    m.location_name
        .as_deref()
        .filter(|s| !s.is_empty())
        .unwrap_or(name)
        .to_owned()
}

fn flattened(model: &Model, m: &Member) -> bool {
    m.flattened
        || model
            .shapes
            .get(&m.shape)
            .is_some_and(|s| s.flattened || (ec2(model) && s.kind == "list"))
}

fn incomplete() -> Fault {
    Fault::invalid("Incomplete Query input model.")
}

fn value(
    model: &Model,
    name: &str,
    node: &Node<'_>,
    flat: bool,
    depth: usize,
) -> Result<Option<Raw>, Fault> {
    if depth > MAX_DEPTH {
        return Err(Fault::invalid(format!(
            "Request structure exceeds the simulator's bounded nesting at {}.",
            node.path()
        )));
    }
    let shape = model.shapes.get(name).ok_or_else(incomplete)?;
    match shape.kind.as_str() {
        "structure" => structure(model, shape, node, depth).map(Some),
        "list" => list(model, shape, node, flat, depth),
        "map" => map(model, shape, node, flat, depth),
        kind => Ok(node.value.map(|s| {
            node.consume();
            match (kind, s) {
                ("integer" | "long" | "float" | "double", _) => Raw::Number(s.to_owned()),
                ("boolean", "true") => Raw::Bool(true),
                ("boolean", "false") => Raw::Bool(false),
                _ => Raw::String(s.to_owned()),
            }
        })),
    }
}

fn structure(model: &Model, shape: &Shape, node: &Node<'_>, depth: usize) -> Result<Raw, Fault> {
    if node.value.is_some() {
        return Err(Fault::invalid(format!(
            "Parameter {} names a structure and must not carry a value.",
            node.path()
        )));
    }
    let mut out = BTreeMap::new();
    for (name, m) in &shape.members {
        let own = serial(model, name, m);
        let target = model.shapes.get(&m.shape).ok_or_else(incomplete)?;
        let flat = flattened(model, m);
        let key = if target.kind == "list" && flat && !ec2(model) {
            location(model, target.member.as_ref().ok_or_else(incomplete)?).unwrap_or(&own)
        } else {
            &own
        };
        let child = node.children.get(key);
        if own != key {
            // botocore uses the member's own name for an empty flattened
            // list, and the element's name for a non-empty list.
            if let Some(empty) = node.children.get(own.as_str()) {
                if child.is_some() || empty.value != Some("") || !empty.children.is_empty() {
                    return Err(Fault::invalid(format!(
                        "Parameter {} must be an empty value for an empty list.",
                        empty.path()
                    )));
                }
                empty.consume();
                out.insert(wire_name(model, name, m), Raw::Array(Vec::new()));
                continue;
            }
            if let Some(child) = child
                && child.value.is_some()
            {
                return Err(Fault::invalid(format!(
                    "Parameter {} names list elements and must not carry a value.",
                    child.path()
                )));
            }
        }
        if let Some(child) = child
            && let Some(v) = value(model, &m.shape, child, flat, depth + 1)?
        {
            out.insert(wire_name(model, name, m), v);
        }
    }
    Ok(Raw::Object(out))
}

fn list(
    model: &Model,
    shape: &Shape,
    node: &Node<'_>,
    flat: bool,
    depth: usize,
) -> Result<Option<Raw>, Fault> {
    if node.value == Some("") && node.children.is_empty() {
        node.consume();
        return Ok(Some(Raw::Array(Vec::new())));
    }
    let m = shape.member.as_ref().ok_or_else(incomplete)?;
    let container = if flat {
        node
    } else {
        if node.value.is_some() {
            return Err(Fault::invalid(format!(
                "Parameter {} names a list and must not carry a value.",
                node.path()
            )));
        }
        let Some(c) = node.children.get(serial(model, "member", m).as_str()) else {
            return Ok(None);
        };
        c
    };
    let mut out = Vec::new();
    for item in container.indexed()? {
        let v = value(model, &m.shape, item, flattened(model, m), depth + 1)?.ok_or_else(|| {
            Fault::invalid(format!(
                "Parameter {} does not name a list element.",
                item.path()
            ))
        })?;
        out.push(v);
    }
    Ok(Some(Raw::Array(out)))
}

fn map(
    model: &Model,
    shape: &Shape,
    node: &Node<'_>,
    flat: bool,
    depth: usize,
) -> Result<Option<Raw>, Fault> {
    let container = if flat {
        node
    } else {
        if node.value.is_some() {
            return Err(Fault::invalid(format!(
                "Parameter {} names a map and must not carry a value.",
                node.path()
            )));
        }
        let Some(c) = node.children.get("entry") else {
            return Ok(None);
        };
        c
    };
    let key_name = serial(model, "key", shape.key.as_ref().ok_or_else(incomplete)?);
    let m = shape.value.as_ref().ok_or_else(incomplete)?;
    let value_name = serial(model, "value", m);
    let structure = model.shapes.get(&m.shape).ok_or_else(incomplete)?.kind == "structure";
    let mut out = BTreeMap::new();
    for entry in container.indexed()? {
        if entry.value.is_some() {
            return Err(Fault::invalid(format!(
                "Parameter {} names a map entry and must not carry a value.",
                entry.path()
            )));
        }
        let child = entry.children.get(value_name.as_str());
        let (key_node, key) = entry
            .children
            .get(key_name.as_str())
            .filter(|k| k.children.is_empty() && (child.is_some() || structure))
            .and_then(|k| Some((k, k.value?)))
            .ok_or_else(|| {
                Fault::invalid(format!(
                    "Map entry {} needs one {key_name} and one {value_name}.",
                    entry.path()
                ))
            })?;
        key_node.consume();
        if out.contains_key(key) {
            return Err(Fault::invalid(format!(
                "Map entry {} repeats key {}.",
                entry.path(),
                form::quote(key)
            )));
        }
        let v = match child {
            // botocore omits a map value that is an empty structure.
            None => Raw::Object(BTreeMap::new()),
            Some(child) => value(model, &m.shape, child, flattened(model, m), depth + 1)?
                .ok_or_else(|| {
                    Fault::invalid(format!("Map entry {} has no value.", entry.path()))
                })?,
        };
        out.insert(key.to_owned(), v);
    }
    Ok(Some(Raw::Object(out)))
}
