//! Immediate operand validation is shared by conditional linking and active
//! value resolution. It does not evaluate a skipped branch.
use super::{NODES, Result, STRING_BYTES, Value};
use alloc::{format, string::String, vec::Vec};

pub(super) fn select_index(value: &Value) -> Result<usize> {
    let bad = "Select index requires a nonnegative decimal integer";
    let s = value.scalar_text().ok_or(bad)?;
    if s.is_empty()
        || s.len() > 10
        || s.len() > 1 && s.starts_with('0')
        || !s.bytes().all(|b| b.is_ascii_digit())
    {
        return Err(bad.into());
    }
    s.parse::<u32>()
        .ok()
        .filter(|n| *n < NODES as u32)
        .map(|n| n as usize)
        .ok_or_else(|| "Select index exceeds local list bound".into())
}

fn call(value: &Value, names: &[&str]) -> bool {
    value
        .object()
        .is_some_and(|obj| obj.len() == 1 && names.iter().any(|&name| obj.contains_key(name)))
}
fn string_input(value: &Value) -> bool {
    matches!(value, Value::String(_))
        || call(
            value,
            &[
                "Ref",
                "Fn::GetAtt",
                "Fn::Sub",
                "Fn::Base64",
                "Fn::Select",
                "Fn::Join",
                "Fn::If",
            ],
        )
}

pub fn value_intrinsic_shape(key: &str, value: &Value) -> Result<()> {
    match key {
        "Fn::GetAZs" if !matches!(value, Value::String(_)) && !call(value, &["Ref"]) => {
            return Err("GetAZs requires a region string or Ref".into());
        }
        "Fn::Base64" if !string_input(value) => {
            return Err("Base64 requires a string or supported string intrinsic".into());
        }
        "Fn::Select" => {
            let Some([index, list]) = value.array() else {
                return Err("Select requires exactly two arguments".into());
            };
            if !call(index, &["Ref"]) {
                select_index(index)?;
            }
            if let Some(items) = list.array() {
                if items.is_empty() || items.len() > NODES {
                    return Err("Select requires a nonempty bounded list".into());
                }
                if items.contains(&Value::Null) {
                    return Err("Select list cannot contain null".into());
                }
            } else if !call(
                list,
                &["Ref", "Fn::GetAtt", "Fn::GetAZs", "Fn::Split", "Fn::If"],
            ) {
                return Err("Select requires a list or supported list intrinsic".into());
            }
        }
        "Fn::Join" | "Fn::Split" => {
            let Some([sep, arg]) = value.array() else {
                return Err(format!("{key} requires a delimiter and one value"));
            };
            if !matches!(sep, Value::String(_)) || key == "Fn::Split" && sep.text().is_empty() {
                return Err(format!("{key} requires a string as its delimiter"));
            }
            if key == "Fn::Split" {
                if !string_input(arg) {
                    return Err("Split requires a string or supported string intrinsic".into());
                }
            } else if arg.array().is_none() && !call(arg, &["Fn::GetAZs", "Fn::Split", "Fn::If"]) {
                return Err("Join requires a list or supported list intrinsic".into());
            }
        }
        _ => {}
    }
    Ok(())
}

pub fn gives_list(value: &Value) -> bool {
    value.array().is_some()
        || value.object().is_some_and(|m| {
            m.len() == 1
                && ["Fn::Split", "Fn::GetAZs"]
                    .iter()
                    .any(|&name| m.get(name).is_some_and(|v| *v != Value::Null))
        })
}

pub(super) fn attribute(raw: &Value) -> String {
    if let Some([resource, attribute]) = raw.array() {
        format!("{}.{}", resource.text(), attribute.text())
    } else {
        raw.text().into()
    }
}

#[derive(Debug, PartialEq, Eq)]
pub struct SubPart<'a> {
    pub text: &'a str,
    pub name: &'a str,
    pub escaped: bool,
}

pub fn sub_parts(mut source: &str) -> Result<Vec<SubPart<'_>>> {
    if source.len() > STRING_BYTES {
        return Err("Sub exceeds local byte bound".into());
    }
    let mut parts = Vec::new();
    while let Some((text, rest)) = source.split_once("${") {
        parts.push(SubPart {
            text,
            name: "",
            escaped: false,
        });
        let (name, tail) = rest.split_once('}').ok_or("unterminated substitution")?;
        let escaped = name.starts_with('!');
        let name = name.strip_prefix('!').unwrap_or(name);
        if name.is_empty() || name.contains(['{', '}', '\r', '\n']) {
            return Err("invalid substitution".into());
        }
        if !escaped
            && !name
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'.' | b':'))
        {
            return Err("invalid substitution name".into());
        }
        parts.push(SubPart {
            text: "",
            name,
            escaped,
        });
        source = tail;
    }
    parts.push(SubPart {
        text: source,
        name: "",
        escaped: false,
    });
    Ok(parts)
}
