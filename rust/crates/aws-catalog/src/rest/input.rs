use super::{BTreeMap, Request, Route, query};
use crate::{
    model::{Model, Operation},
    raw::{Fault, Raw, json_object},
};
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, PAD, STANDARD},
};
use std::collections::BTreeSet;

type Object = BTreeMap<String, Raw>;
fn unsupported(message: &str) -> Fault {
    Fault {
        kind: "unsupported".into(),
        message: message.into(),
    }
}
fn blank(bytes: &[u8]) -> bool {
    std::str::from_utf8(bytes).is_ok_and(|s| s.trim().is_empty())
}
pub fn scalar(model: &Model, shape: &str, text: &str, location: &str) -> Raw {
    match model.shapes.get(shape).map(|s| s.kind.as_str()) {
        Some("integer" | "long" | "float" | "double") => return Raw::Number(text.into()),
        Some("boolean") => match text {
            "true" => return Raw::Bool(true),
            "false" => return Raw::Bool(false),
            _ => (),
        },
        Some("timestamp") if location == "header" => {
            if let Some(stamp) = super::date::timestamp(text) {
                return Raw::String(stamp);
            }
        }
        Some("list") => return Raw::Null,
        _ => (),
    }
    Raw::String(text.into())
}

pub fn input(
    model: &Model,
    op: &Operation,
    r: &Request<Vec<u8>>,
    labels: &BTreeMap<String, String>,
    body: &[u8],
) -> Result<Object, Fault> {
    let mut raw = Object::new();
    let Some(name) = op.input.as_deref().filter(|s| !s.is_empty()) else {
        return if blank(body) {
            Ok(raw)
        } else {
            Err(Fault::invalid(
                "This operation does not accept a request body.",
            ))
        };
    };
    let shape = &model.shapes[name];
    // A valid U+FFFD must not be confused with replacement of a malformed
    // byte sequence. Delay validation until after wire-level checks, including
    // unknown query keys, just as the Go shape decoder does.
    let mut bad_queries = BTreeMap::new();
    let query = query(r, |key, i| {
        bad_queries
            .entry(key.to_owned())
            .or_insert_with(BTreeSet::new)
            .insert(i);
    });
    let mut bad_labels = BTreeSet::new();
    if labels
        .values()
        .any(|s| s.contains(char::REPLACEMENT_CHARACTER))
    {
        Route::parse("", &op.http).decode(&super::Bindings::new(r), |key| {
            bad_labels.insert(key.to_owned());
        });
    }
    let mut consumed = BTreeSet::new();
    let mut allowed = BTreeSet::new();
    for (name, member) in &shape.members {
        let wire = member
            .location_name
            .as_deref()
            .filter(|s| !s.is_empty())
            .unwrap_or(name);
        let location = member.location.as_deref().unwrap_or_default();
        let target = &model.shapes[&member.shape];
        let as_value = |text: &str| scalar(model, &member.shape, text, location);
        let item = |text: &str| {
            scalar(
                model,
                target.member.as_ref().map_or("", |m| &m.shape),
                text,
                location,
            )
        };
        let value = match location {
            "uri" => match labels.get(wire) {
                Some(_) if bad_labels.contains(wire) => Raw::InvalidUtf8,
                Some(value) => as_value(value),
                None => continue,
            },
            "querystring" => {
                let Some(values) = query.get(wire) else {
                    continue;
                };
                consumed.insert(wire);
                let malformed = |i| {
                    bad_queries
                        .get(wire)
                        .is_some_and(|indices| indices.contains(&i))
                };
                match target.kind.as_str() {
                    "list" => Raw::Array(
                        values
                            .iter()
                            .enumerate()
                            .map(|(i, v)| {
                                if malformed(i) {
                                    Raw::InvalidUtf8
                                } else {
                                    item(v)
                                }
                            })
                            .collect(),
                    ),
                    "map" => {
                        return Err(unsupported(
                            "Query-string maps are not supported by the simulator.",
                        ));
                    }
                    _ if values.len() != 1 => {
                        return Err(Fault::invalid(format!(
                            "Query parameter {wire} must appear once."
                        )));
                    }
                    _ if malformed(0) => Raw::InvalidUtf8,
                    _ => as_value(&values[0]),
                }
            }
            "header" => {
                let Some(h) = r.headers().get(wire).filter(|v| !v.is_empty()) else {
                    continue;
                };
                if target.kind == "list" {
                    Raw::Array(
                        h.as_bytes()
                            .split(|c| *c == b',')
                            .map(|part| {
                                std::str::from_utf8(part)
                                    .map_or(Raw::InvalidUtf8, |s| item(s.trim()))
                            })
                            .collect(),
                    )
                } else if member.json_value {
                    const DECODER: GeneralPurpose = GeneralPurpose::new(
                        &alphabet::STANDARD,
                        PAD.with_decode_allow_trailing_bits(true),
                    );
                    let bytes = DECODER.decode(h.as_bytes()).map_err(|_| {
                        Fault::invalid(format!("Header {wire} must be base64 JSON."))
                    })?;
                    String::from_utf8(bytes).map_or(Raw::InvalidUtf8, Raw::String)
                } else {
                    std::str::from_utf8(h.as_bytes()).map_or(Raw::InvalidUtf8, as_value)
                }
            }
            "headers" => {
                if !wire.is_empty()
                    && r.headers().keys().any(|k| {
                        k.as_str()
                            .get(..wire.len())
                            .is_some_and(|s| s.eq_ignore_ascii_case(wire))
                    })
                {
                    return Err(unsupported(
                        "Prefixed header maps are not supported by the simulator.",
                    ));
                }
                continue;
            }
            "statusCode" => continue,
            _ => {
                allowed.insert(if location.is_empty() {
                    wire
                } else {
                    name.as_str()
                });
                continue;
            }
        };
        raw.insert(name.clone(), value);
    }
    if !query.is_empty() {
        let literals = Route::parse("", &op.http).query;
        for key in query.keys() {
            if !consumed.contains(key.as_str()) && !literals.contains_key(key) {
                return Err(Fault::invalid(format!("Unknown query parameter {key}.")));
            }
        }
    }
    if let Some(payload) = shape.payload.as_ref().filter(|s| !s.is_empty()) {
        let kind = shape
            .members
            .get(payload)
            .and_then(|m| model.shapes.get(&m.shape))
            .map(|s| s.kind.as_str());
        if body.is_empty() || kind != Some("blob") && blank(body) {
            return Ok(raw);
        }
        let value = match kind {
            Some("structure") => Raw::Object(json_object(body)?),
            Some("string") => {
                std::str::from_utf8(body).map_or(Raw::InvalidUtf8, |s| Raw::String(s.into()))
            }
            Some("blob") => Raw::String(STANDARD.encode(body)),
            _ => {
                return Err(unsupported(
                    "This payload type is not supported by the simulator.",
                ));
            }
        };
        raw.insert(payload.clone(), value);
        return Ok(raw);
    }
    for (key, value) in json_object(body)? {
        if !allowed.contains(key.as_str()) {
            if shape.members.contains_key(&key) {
                return Err(Fault::invalid(format!(
                    "Member {key} must be sent in its official HTTP location."
                )));
            }
            return Err(Fault::invalid(format!(
                "Unknown member {key} is not part of the official input shape."
            )));
        }
        raw.insert(key, value);
    }
    Ok(raw)
}
