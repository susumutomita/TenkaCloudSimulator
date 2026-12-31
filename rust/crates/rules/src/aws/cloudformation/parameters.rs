//! Parameter declarations and defaults are checked before any SSM lookups.
//! Failure text identifies the constraint, never the submitted value.
use super::{Object, Result, STRING_BYTES, Value, conditions::valid_name};
use alloc::{collections::BTreeMap, format, string::String, vec::Vec};
use decimal::parse;
mod decimal;
mod pattern;
pub use pattern::{Pattern, compile as compile_pattern};
#[cfg(test)]
mod tests;

type Strings = BTreeMap<String, String>;
pub const LIMIT: usize = 200;
pub const VALUE_BYTES: usize = 4096;

pub fn ssm_value_type(kind: &str) -> bool {
    matches!(
        kind,
        "AWS::SSM::Parameter::Value<String>" | "AWS::SSM::Parameter::Value<AWS::EC2::Image::Id>"
    )
}
pub fn ssm_key(name: &str) -> bool {
    name.len() <= 1011
        && name.matches('/').count() <= 15
        && name
            .strip_prefix('/')
            .unwrap_or(name)
            .split('/')
            .all(|part| {
                !part.is_empty()
                    && part
                        .bytes()
                        .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'.' | b'-'))
            })
}
pub fn ssm_string(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= VALUE_BYTES
        && value.chars().all(|c| {
            matches!(c, '\t' | '\n' | '\r') || c >= ' ' && !matches!(c, '\u{fffe}' | '\u{ffff}')
        })
}
pub fn ssm_requests(definitions: &Object, values: &Strings) -> Strings {
    definitions
        .iter()
        .filter(|(_, definition)| {
            definition
                .object()
                .and_then(|d| d.get("Type"))
                .is_some_and(|v| ssm_value_type(v.text()))
        })
        .map(|(name, _)| (name.clone(), values.get(name).cloned().unwrap_or_default()))
        .collect()
}

pub(super) fn finite(raw: &str) -> Result<()> {
    parse(raw).map(|_| ()).map_err(Into::into)
}

fn length(raw: &Value) -> Option<usize> {
    let s = raw.scalar_text()?;
    if s.len() > 6 {
        return None;
    }
    let n = usize::try_from(s.parse::<i32>().ok()?).ok()?;
    (n <= STRING_BYTES).then_some(n)
}

pub fn check<P: Pattern>(
    definitions: &Object,
    supplied: &Strings,
    require_values: bool,
) -> Result<Strings> {
    if definitions.len() > LIMIT || supplied.len() > LIMIT {
        return Err("parameter count exceeds 200".into());
    }
    for name in supplied.keys() {
        if !definitions.contains_key(name) {
            return Err(format!("parameter {name}: unknown parameter"));
        }
    }
    let mut result = Strings::new();
    for (name, raw) in definitions {
        if !valid_name(name) {
            return Err("parameter definition: invalid logical name".into());
        }
        if let Some(value) = definition::<P>(raw, supplied.get(name), require_values)
            .map_err(|why| format!("parameter {name}: {why}"))?
        {
            result.insert(name.clone(), value);
        }
    }
    Ok(result)
}

type Validation<T> = core::result::Result<T, &'static str>;
fn definition<P: Pattern>(
    raw: &Value,
    supplied: Option<&String>,
    required: bool,
) -> Validation<Option<String>> {
    let d = raw.object().ok_or("definition must be an object")?;
    let kind = d.get("Type").map_or("", Value::text);
    let ssm = ssm_value_type(kind);
    let number = kind == "Number";
    if !ssm && !number && kind != "String" {
        return Err("only String, Number and the documented local SSM value types are supported");
    }
    let (mut min_len, mut max_len) = (0, STRING_BYTES);
    let (mut min, mut max) = (None, None);
    for (field, v) in d {
        match field.as_str() {
            "Type" | "Default" | "AllowedValues" => (),
            "Description" | "ConstraintDescription" => {
                if !matches!(v,Value::String(s) if s.len()<=4000) {
                    return Err("invalid description");
                }
            }
            "NoEcho" => {
                if !matches!(v,Value::Bool(b) if !ssm || !*b) {
                    return Err("NoEcho must be Boolean");
                }
            }
            "AllowedPattern" => {
                if number {
                    return Err("AllowedPattern requires String");
                }
                if !matches!(v,Value::String(s) if s.len()<=1024) {
                    return Err("invalid AllowedPattern");
                }
            }
            "MinLength" | "MaxLength" => {
                if number {
                    return Err("length requires String");
                }
                let n = length(v).ok_or("invalid length constraint")?;
                if field == "MinLength" {
                    min_len = n
                } else {
                    max_len = n
                }
            }
            "MinValue" | "MaxValue" => {
                if !number {
                    return Err("numeric constraint requires Number");
                }
                let n = parse(v.scalar_text().unwrap_or_default())
                    .map_err(|_| "invalid numeric constraint")?;
                if field == "MinValue" {
                    min = Some(n)
                } else {
                    max = Some(n)
                }
            }
            _ => return Err("unsupported definition field"),
        }
    }
    let pattern = d
        .get("AllowedPattern")
        .map(|v| pattern::compile::<P>(v.text()).ok_or("invalid AllowedPattern"))
        .transpose()?;
    if min_len > max_len {
        return Err("inverted length constraints");
    }
    if matches!((&min,&max),(Some(a),Some(b)) if a>b) {
        return Err("inverted numeric constraints");
    }
    let mut allowed = Vec::new();
    let mut numbers = Vec::new();
    if let Some(raw) = d.get("AllowedValues") {
        let entries = raw
            .array()
            .filter(|items| (1..=100).contains(&items.len()))
            .ok_or("AllowedValues requires 1–100 scalar values")?;
        for entry in entries {
            let text = entry
                .scalar_text()
                .filter(|s| s.len() <= STRING_BYTES)
                .ok_or("invalid AllowedValues member")?;
            if number {
                numbers.push(parse(text).map_err(|_| "invalid numeric AllowedValues")?)
            } else {
                allowed.push(text)
            }
        }
    }
    let validate = |text: &str| -> Validation<()> {
        if ssm && !ssm_key(text) {
            return Err("SSM parameter requires an unversioned local name");
        }
        if text.len() > VALUE_BYTES {
            return Err("value exceeds 4096 bytes");
        }
        let member = if number {
            let n = parse(text).map_err(|_| "invalid Number")?;
            if min.as_ref().is_some_and(|x| &n < x) || max.as_ref().is_some_and(|x| &n > x) {
                return Err("Number constraint failed");
            }
            numbers.is_empty() || numbers.contains(&n)
        } else {
            if !(min_len..=max_len).contains(&text.len())
                || pattern.as_ref().is_some_and(|p| !p.is_match(text))
            {
                return Err("String constraint failed");
            }
            allowed.is_empty() || allowed.contains(&text)
        };
        if !member {
            return Err("value not in AllowedValues");
        }
        Ok(())
    };
    let fallback = d
        .get("Default")
        .map(|v| v.scalar_text().ok_or("invalid default type"))
        .transpose()?;
    if let Some(text) = fallback {
        validate(text).map_err(|_| "default violates constraints")?
    }
    if let Some(text) = supplied {
        validate(text)?;
        return Ok(Some(text.clone()));
    }
    if fallback.is_none() && required {
        return Err("missing required value");
    }
    Ok(fallback.map(Into::into))
}
