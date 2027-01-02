//! Request values against the official schemas. Output-only fields are
//! dropped, as AIP-203 asks of a server.
use super::{
    Failure, Result, invalid,
    model::{Model, Parameter, Property},
};
use base64::{Engine, engine::general_purpose};
use serde_json::{Map, Number, Value};
use tenka_sim_rules::gcp::catalog as rules;
use time::{OffsetDateTime, UtcOffset, format_description::well_known::Rfc3339};

pub(super) struct Decoder<'a> {
    model: &'a Model,
    nodes: usize,
}

fn join(at: &str, key: &str) -> String {
    if at.is_empty() {
        key.to_owned()
    } else {
        format!("{at}.{key}")
    }
}

fn wrong(at: &str, what: &str) -> Failure {
    invalid(format!("Invalid value at '{at}': {what}"))
}

/// A number the way the answer shows it: whole ones have no fraction.
fn number(n: f64) -> Option<Value> {
    if n.fract() == 0.0 && n.abs() < 9_007_199_254_740_992.0 {
        return Some((n as i64).into());
    }
    Number::from_f64(n).map(Value::Number)
}

pub(super) fn timestamp(text: &str) -> Option<String> {
    let bytes = text.as_bytes();
    if bytes.get(10) != Some(&b'T') || text.ends_with('z') {
        return None;
    }
    OffsetDateTime::parse(text, &Rfc3339)
        .ok()?
        .to_offset(UtcOffset::UTC)
        .format(&Rfc3339)
        .ok()
}

impl<'a> Decoder<'a> {
    pub fn new(model: &'a Model) -> Self {
        Self { model, nodes: 0 }
    }

    fn enter(&mut self, at: &str, depth: usize) -> Result<()> {
        self.nodes += 1;
        if self.nodes > rules::NODES || depth > rules::DEPTH {
            return Err(invalid(format!(
                "Request payload at '{at}' exceeds the simulator's bounded nesting or size."
            )));
        }
        Ok(())
    }

    pub fn decode(&mut self, p: &Property, raw: Value, at: &str, depth: usize) -> Result<Value> {
        self.enter(at, depth)?;
        let model = self.model;
        let p = model.resolve(p).ok_or_else(super::internal)?;
        if raw.is_null() {
            return Err(wrong(at, "null is not accepted."));
        }
        match p.kind.as_str() {
            "object" => {
                let Value::Object(object) = raw else {
                    return Err(wrong(at, "expected an object."));
                };
                let mut out = Map::new();
                if p.properties.is_none() {
                    let Some(additional) = &p.additional else {
                        return self.document(Value::Object(object), at, depth);
                    };
                    for (key, value) in object {
                        let value =
                            self.decode(additional, value, &format!("{at}[{key}]"), depth + 1)?;
                        out.insert(key, value);
                    }
                    return Ok(out.into());
                }
                for (key, value) in object {
                    let field = p.property(&key).ok_or_else(|| {
                        invalid(format!(
                            "Invalid JSON payload received. Unknown name {key:?} at '{at}': Cannot find field."
                        ))
                    })?;
                    let value = self.decode(field, value, &join(at, &key), depth + 1)?;
                    if !field.read_only {
                        out.insert(key, value);
                    }
                }
                Ok(out.into())
            }
            "array" => {
                let Value::Array(items) = raw else {
                    return Err(wrong(at, "expected a list."));
                };
                let item = p.items.as_ref().ok_or_else(super::internal)?;
                items
                    .into_iter()
                    .enumerate()
                    .map(|(i, value)| self.decode(item, value, &format!("{at}[{i}]"), depth + 1))
                    .collect()
            }
            "string" => string(p, raw, at),
            "integer" => integer(p, &raw, at),
            "number" => match &raw {
                Value::Number(n) => n
                    .as_f64()
                    .and_then(number)
                    .ok_or_else(|| wrong(at, "expected a finite number.")),
                Value::String(s) if matches!(s.as_str(), "NaN" | "Infinity" | "-Infinity") => {
                    Ok(raw)
                }
                _ => Err(wrong(at, "expected a number.")),
            },
            "boolean" if raw.is_boolean() => Ok(raw),
            "boolean" => Err(wrong(at, "expected true or false.")),
            "any" | "" => self.document(raw, at, depth),
            _ => Err(invalid(format!(
                "Field '{at}' uses an unsupported schema type."
            ))),
        }
    }

    /// An open Struct or Any is stored as the JSON that was given.
    fn document(&mut self, raw: Value, at: &str, depth: usize) -> Result<Value> {
        self.enter(at, depth)?;
        Ok(match raw {
            Value::Object(object) => object
                .into_iter()
                .map(|(key, value)| Ok((key, self.document(value, at, depth + 1)?)))
                .collect::<Result<Map<_, _>>>()?
                .into(),
            Value::Array(items) => items
                .into_iter()
                .map(|value| self.document(value, at, depth + 1))
                .collect::<Result<_>>()?,
            Value::Number(n) => n
                .as_f64()
                .and_then(number)
                .ok_or_else(|| wrong(at, "expected a finite number."))?,
            other => other,
        })
    }
}

fn wide(p: &Property) -> bool {
    matches!(p.format.as_str(), "int64" | "uint64")
}

fn string(p: &Property, raw: Value, at: &str) -> Result<Value> {
    if raw.is_number() && wide(p) {
        // Proto3 JSON takes a 64-bit integer as a number or as a string.
        return integer(p, &raw, at);
    }
    let Value::String(text) = raw else {
        return Err(wrong(at, "expected a string."));
    };
    if text.len() > rules::DOCUMENT_LIMIT {
        return Err(wrong(at, "text must be valid UTF-8 up to 64 KiB."));
    }
    if !p.values.is_empty() {
        if p.values.contains(&text) {
            return Ok(text.into());
        }
        return Err(wrong(at, &format!("{text:?} is not a valid enum value.")));
    }
    match p.format.as_str() {
        "google-datetime" | "date-time" => {
            return timestamp(&text)
                .map(Value::String)
                .ok_or_else(|| wrong(at, "expected an RFC 3339 timestamp."));
        }
        "google-duration" if !rules::duration(&text) => {
            return Err(wrong(at, "expected a duration such as \"3.5s\"."));
        }
        "byte" => {
            // Go's decoder passes over line breaks.
            let plain: String = text.chars().filter(|c| !matches!(c, '\r' | '\n')).collect();
            if general_purpose::STANDARD.decode(&plain).is_err()
                && general_purpose::URL_SAFE.decode(&plain).is_err()
            {
                return Err(wrong(at, "expected base64 bytes."));
            }
        }
        "int64" | "uint64" => return integer(p, &text.into(), at),
        _ => {}
    }
    Ok(text.into())
}

/// The mapping of proto3 JSON: 64-bit integers are strings, others numbers.
fn integer(p: &Property, raw: &Value, at: &str) -> Result<Value> {
    let text = match raw {
        Value::Number(n) => n.to_string(),
        Value::String(text) => text.clone(),
        _ => return Err(wrong(at, "expected an integer.")),
    };
    let digits = |text: &str| !text.is_empty() && text.bytes().all(|b| b.is_ascii_digit());
    let bits = if wide(p) { 64 } else { 32 };
    if p.format.starts_with("uint") {
        let n = digits(&text)
            .then(|| text.parse::<u64>().ok())
            .flatten()
            .filter(|n| bits == 64 || u32::try_from(*n).is_ok())
            .ok_or_else(|| wrong(at, &format!("expected an unsigned {bits}-bit integer.")))?;
        return Ok(if bits == 64 {
            n.to_string().into()
        } else {
            n.into()
        });
    }
    let n = text
        .parse::<i64>()
        .ok()
        .filter(|n| bits == 64 || i32::try_from(*n).is_ok())
        .ok_or_else(|| wrong(at, &format!("expected a {bits}-bit integer.")))?;
    Ok(if bits == 64 {
        n.to_string().into()
    } else {
        n.into()
    })
}

/// One query parameter as its JSON value.
pub(super) fn parameter(p: &Parameter, text: &str) -> Result<Value> {
    match p.kind.as_str() {
        "boolean" => match text {
            "true" => Ok(true.into()),
            "false" => Ok(false.into()),
            _ => Err(invalid(format!(
                "Invalid boolean parameter value {text:?}."
            ))),
        },
        "integer" => text
            .parse::<i64>()
            .map(Value::from)
            .map_err(|_| invalid(format!("Invalid integer parameter value {text:?}."))),
        _ if !p.values.is_empty() && !p.values.iter().any(|v| v == text) => {
            Err(invalid(format!("Invalid enum parameter value {text:?}.")))
        }
        _ => Ok(text.into()),
    }
}
