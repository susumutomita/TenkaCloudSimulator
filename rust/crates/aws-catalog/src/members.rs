//! Map accepted wire fields to stored members and enforce version checks
//! after authorization but before a generation-guarded write.
use crate::{
    Service,
    dispatch::Fields,
    generate::{Entropy, Generator},
    raw::{Fault, Raw},
    response::sprint,
};
use serde_json::Value;
use std::collections::BTreeSet;
#[cfg(test)]
mod tests;

pub fn text<'a>(v: &'a Value, key: &str) -> &'a str {
    v[key].as_str().unwrap_or_default()
}
fn listed(v: &Value, key: &str) -> bool {
    v.as_array().is_some_and(|a| a.iter().any(|i| i == key))
}

pub fn flatten(spec: &Value, input: &Fields) -> Fields {
    let from = text(spec, "From");
    let mut output = input.clone();
    if !from.is_empty()
        && let Some(Raw::Object(inner)) = output.remove(from)
    {
        output.extend(inner);
    }
    output
}
/// Validate account selectors before treating them as consumed fields.
pub(super) fn check_account(service: &Service, input: &Fields, account: &str) -> Result<(), Fault> {
    let Some(selectors) = service.definition().attributes.get("AccountMembers") else {
        return Ok(());
    };
    let malformed = || Fault::invalid("Invalid account selector declaration.");
    for selector in selectors.as_array().ok_or_else(malformed)? {
        let name = selector.as_str().ok_or_else(malformed)?;
        if let Some(value) = input.get(name)
            && !matches!(value,Raw::String(s) if s == account)
        {
            return Err(Fault::invalid(format!(
                "{name} must be the simulator account {account}."
            )));
        }
    }
    Ok(())
}

pub fn passive(service: &Service, spec: &Value, key: &str) -> bool {
    ["Lookup", "Parent", "Ancestor", "Names", "Token"]
        .iter()
        .any(|field| spec[field] == key)
        || text(spec, "Lookup").split('.').next() == Some(key)
        || spec["Children"]["Member"] == key
        || ["LookupAlt", "Accept", "Match"]
            .iter()
            .any(|field| listed(&spec[field], key))
        || service
            .definition()
            .attributes
            .get("AccountMembers")
            .is_some_and(|v| listed(v, key))
}

pub fn unsupported(spec: &Value, key: &str) -> Fault {
    Fault {
        kind: "unsupported".into(),
        message: format!(
            "Member {key} of {} is not supported by the simulator.",
            text(spec, "Name")
        ),
    }
}

pub fn reject_unconsumed(
    service: &Service,
    spec: &Value,
    input: &Fields,
    consumed: &BTreeSet<String>,
) -> Result<(), Fault> {
    for key in input.keys() {
        if !consumed.contains(key) && !passive(service, spec, key) {
            return Err(unsupported(spec, key));
        }
    }
    Ok(())
}

pub fn member<'a>(resource: &'a Value, key: &'a str) -> &'a str {
    resource["Aliases"]
        .as_array()
        .into_iter()
        .flatten()
        .find(|pair| pair["Input"] == key)
        .and_then(|pair| pair["Stored"].as_str())
        .unwrap_or(key)
}

pub fn storable(service: &Service, resource: &Value, key: &str) -> bool {
    service
        .model()
        .shapes
        .get(text(resource, "Shape"))
        .is_some_and(|s| s.members.contains_key(key))
        || listed(&resource["Beside"], key)
}

fn number(value: &Raw) -> Option<f64> {
    if let Raw::Number(n) = value {
        n.parse::<f64>().ok().filter(|n| n.is_finite())
    } else {
        None
    }
}

pub fn check_token(
    spec: &Value,
    resource: &Value,
    input: &Fields,
    document: &Fields,
) -> Result<(), Fault> {
    let name = text(spec, "Token");
    let Some(supplied) = input.get(name).filter(|_| !name.is_empty()) else {
        return Ok(());
    };
    if let Some(current) = document.get(text(resource, "Token"))
        && (matches!(supplied, Raw::String(_)) && current == supplied
            || number(supplied).is_some_and(|n| number(current) == Some(n)))
    {
        return Ok(());
    }
    Err(Fault {
        kind: "stale".into(),
        message: format!(
            "The {name} {} does not match the current version of the {}; read it again before retrying.",
            sprint(supplied),
            text(resource, "Kind")
        ),
    })
}

pub fn rotate_token(
    resource: &Value,
    document: &mut Fields,
    entropy: &mut dyn Entropy,
) -> anyhow::Result<()> {
    let name = text(resource, "Token");
    if name.is_empty() {
        return Ok(());
    }
    let value = match text(resource, "TokenID") {
        "counter" => {
            let n = document.get(name).and_then(number).unwrap_or_default();
            // Go converts an out-of-range float to MinInt64 on the supported hosts.
            let n = if n >= -(i64::MIN as f64) {
                i64::MIN
            } else {
                n as i64
            };
            Raw::Number(n.wrapping_add(1).to_string())
        }
        generator => Raw::String(
            Generator::parse(if generator.is_empty() {
                "uuid"
            } else {
                generator
            })?
            .issue("", entropy)?,
        ),
    };
    document.insert(name.into(), value);
    Ok(())
}
