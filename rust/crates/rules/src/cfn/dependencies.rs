use super::{Object, Result, Value, intrinsics::attribute, sub_parts};
use alloc::{collections::BTreeSet, format, string::String, vec, vec::Vec};

/// Called after shape validation. Escaped substitutions are literal text.
pub fn walk_references(value: &Value, mut add: impl FnMut(&str)) {
    let mut stack = vec![value];
    while let Some(value) = stack.pop() {
        match value {
            Value::Array(items) => stack.extend(items.iter().rev()),
            Value::Object(fields) => {
                for (field, item) in fields {
                    match field.as_str() {
                        "Ref" => add(item.text()),
                        "Fn::GetAtt" => add(&attribute(item)),
                        "Fn::Sub" => {
                            if let Ok(parts) = sub_parts(item.text()) {
                                for part in parts {
                                    if !part.name.is_empty() && !part.escaped {
                                        add(part.name);
                                    }
                                }
                            }
                        }
                        _ => stack.push(item),
                    }
                }
            }
            _ => {}
        }
    }
}

pub fn dependencies(raw: &Object, resources: &Object) -> Result<BTreeSet<String>> {
    let mut names = BTreeSet::new();
    if let Some(explicit) = raw.get("DependsOn") {
        let list = match explicit {
            Value::String(_) => core::slice::from_ref(explicit),
            Value::Array(items) => items.as_slice(),
            _ => return Err("DependsOn must be a logical ID or array of logical IDs".into()),
        };
        if list.is_empty() {
            return Err("DependsOn must not be empty".into());
        }
        for value in list {
            let Value::String(name) = value else {
                return Err("unknown DependsOn logical ID".into());
            };
            if !resources.contains_key(name) {
                return Err("unknown DependsOn logical ID".into());
            }
            names.insert(name.clone());
        }
    }
    if let Some(props) = raw.get("Properties") {
        walk_references(props, |reference| {
            let name = reference.split_once('.').map_or(reference, |(n, _)| n);
            if resources.contains_key(name) {
                names.insert(name.into());
            }
        });
    }
    Ok(names)
}

/// Sorted depth-first postorder, with explicit frames so a long chain never
/// consumes one native call frame per resource.
pub fn resource_order(resources: &Object) -> Result<Vec<String>> {
    let mut done = BTreeSet::new();
    let mut active = BTreeSet::new();
    let mut order = Vec::new();
    let empty = Object::new();
    for root in resources.keys() {
        let mut stack = vec![(root.clone(), false)];
        while let Some((name, exit)) = stack.pop() {
            if exit {
                active.remove(&name);
                done.insert(name.clone());
                order.push(name);
            } else if !done.contains(&name) {
                if !active.insert(name.clone()) {
                    return Err(format!("cyclic resource dependency: {name}"));
                }
                let needs = dependencies(resources[&name].object().unwrap_or(&empty), resources)?;
                stack.push((name, true));
                stack.extend(needs.into_iter().rev().map(|dep| (dep, false)));
            }
        }
    }
    Ok(order)
}
