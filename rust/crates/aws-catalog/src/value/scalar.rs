//! Convert the scalar leaves of the wire tree after protocol validation.
use super::{Canonical, pattern};
use crate::{
    model::Shape,
    raw::{Fault, Raw},
    xml::float,
};
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, PAD},
};

pub(crate) mod date;
mod number;
#[cfg(test)]
mod tests;

fn bounds(shape: &Shape, n: f64, at: &str, verb: &str, unit: &str) -> Result<(), Fault> {
    for (direction, bound) in [
        ("least", shape.min.filter(|&min| n < min)),
        ("most", shape.max.filter(|&max| n > max)),
    ] {
        if let Some(bound) = bound {
            return Err(Fault::invalid(format!(
                "{at} must {verb} at {direction} {}{unit}.",
                float(bound)
            )));
        }
    }
    Ok(())
}

pub(super) fn length(shape: &Shape, n: usize, at: &str) -> Result<(), Fault> {
    bounds(shape, n as f64, at, "have", " elements or bytes")
}

pub(super) fn string(shape: &Shape, text: &str, at: &str) -> Result<(), Fault> {
    bounds(shape, text.chars().count() as f64, at, "be", " characters")?;
    if !shape.choices.is_empty() && !shape.choices.iter().any(|v| v == text) {
        return Err(Fault::invalid(format!(
            "{at} must be one of {}.",
            shape.choices.join(", ")
        )));
    }
    if let Some(rule) = shape.pattern.as_deref().filter(|s| !s.is_empty())
        && !pattern::matches(rule, text)
    {
        return Err(Fault::invalid(format!(
            "{at} does not match the official pattern."
        )));
    }
    Ok(())
}

pub(super) fn scalar(shape: &Shape, raw: &Raw, at: &str) -> Result<Canonical, Fault> {
    let expected = |what: &str| Fault::invalid(format!("Expected {what} for {at}."));
    match shape.kind.as_str() {
        "string" => match raw {
            Raw::InvalidUtf8 => Err(Fault::invalid(format!("{at} must be valid UTF-8."))),
            Raw::String(s) => {
                string(shape, s, at)?;
                Ok(Canonical::String(s.clone()))
            }
            _ => Err(expected("a string")),
        },
        "integer" | "long" => {
            let (Raw::Number(s) | Raw::String(s)) = raw else {
                return Err(expected("an integer"));
            };
            let n = s.parse::<i64>().map_err(|_| expected("an integer"))?;
            bounds(shape, n as f64, at, "be", "")?;
            Ok(Canonical::Integer(n))
        }
        "float" | "double" => {
            let finite = || expected("a finite number");
            let n = match raw {
                Raw::Number(s) | Raw::String(s) => number::parse(s)
                    .filter(|n| n.is_finite())
                    .ok_or_else(finite)?,
                Raw::InvalidUtf8 => return Err(finite()),
                _ => return Err(expected("a number")),
            };
            bounds(shape, n, at, "be", "")?;
            Ok(Canonical::Float(n))
        }
        "boolean" => match raw {
            Raw::Bool(v) => Ok(Canonical::Bool(*v)),
            _ => Err(expected("a boolean")),
        },
        "timestamp" => date::timestamp(raw, at).map(Canonical::Timestamp),
        "blob" => {
            let Raw::String(s) = raw else {
                return Err(expected("base64 text"));
            };
            // StdEncoding ignores line breaks and accepts non-zero pad bits.
            const DECODER: GeneralPurpose = GeneralPurpose::new(
                &alphabet::STANDARD,
                PAD.with_decode_allow_trailing_bits(true),
            );
            let clean;
            let encoded = if s.contains(['\n', '\r']) {
                clean = s.replace(['\n', '\r'], "");
                &clean
            } else {
                s
            };
            let data = DECODER
                .decode(encoded)
                .map_err(|_| expected("base64 text"))?;
            length(shape, data.len(), at)?;
            Ok(Canonical::Blob(data))
        }
        kind => Err(Fault {
            kind: "unsupported".into(),
            message: format!("Shape type {kind} at {at} is not supported by the simulator."),
        }),
    }
}
