//! The markers in the files of a source and the texts that take their place.
use super::{Alive, BucketDeployment, MarkersConfig, each, fault, refuse};
use crate::provision::{
    error::Result,
    value::{Pattern, pattern},
};
use memchr::memmem::Finder;
use std::{collections::BTreeMap, sync::LazyLock};
use tenka_sim_rules::cfn::Value;

/// Bounds the text in which markers are replaced at once, and so the time until the work
/// can end.
const MAX_PART: usize = 16 << 20;

pub(super) fn too_large<T>() -> Result<T> {
    refuse("SourceObjectKeys", "the files exceed 512 MiB")
}

/// A marker and its text.
type Markers = BTreeMap<String, String>;

impl BucketDeployment {
    /// The text for each marker of one source.
    pub(super) fn markers(&self, alive: Alive, source: usize) -> Result<Markers> {
        let Some(stated) = self.source_markers.get(source) else {
            return Ok(Markers::new());
        };
        let default = MarkersConfig::default();
        let config = self.source_markers_config.get(source).unwrap_or(&default);
        let mut result = Markers::new();
        each(alive, stated, |(marker, value)| {
            if marker.is_empty() {
                return refuse("SourceMarkers", "a marker is empty");
            }
            result.insert(marker.clone(), config.encode(marker, value)?);
            Ok(())
        })?;
        // See `replace_part`. The function also reads one line at a time.
        each(alive, result.keys(), |marker| {
            if marker.contains('\n') {
                return refuse("SourceMarkers", "a marker has a line break");
            }
            for (other, text) in &result {
                if marker != other && (other.contains(marker) || text.contains(marker)) {
                    return refuse(
                        "SourceMarkers",
                        "a marker is a part of another marker or of its value",
                    );
                }
                if result.len() > 1 && overlap(marker, other) {
                    return refuse("SourceMarkers", "a marker can begin inside a marker");
                }
            }
            Ok(())
        })?;
        Ok(result)
    }
}

/// Whether an end of `first` is a beginning of `second`.
fn overlap(first: &str, second: &str) -> bool {
    let (first, second) = (first.as_bytes(), second.as_bytes());
    (1..first.len()).any(|at| second.starts_with(&first[at..]))
}

static PLAIN_YAML: Pattern = LazyLock::new(|| pattern("^[A-Za-z][A-Za-z0-9._-]*$"));

fn is_reserved_yaml(text: &str) -> bool {
    matches!(
        text.to_ascii_lowercase().as_str(),
        "y" | "n" | "yes" | "no" | "true" | "false" | "on" | "off" | "null"
    )
}

impl MarkersConfig {
    fn encode(&self, marker: &str, value: &Value) -> Result<String> {
        let quoted = python_json(value)?;
        let stated = self.marker_encodings.get(marker).map(String::as_str);
        let default = if self.json_escape {
            "UNQUOTED_JSON_VALUE"
        } else {
            "LITERAL"
        };
        let encoding = stated.unwrap_or(default);
        let Value::String(text) = value else {
            return match encoding {
                "JSON_VALUE" | "UNQUOTED_JSON_VALUE" => Ok(quoted),
                "LITERAL" | "YAML_STRING" => {
                    refuse("SourceMarkers", "the encoding of a marker needs a text")
                }
                _ => refuse("SourceMarkersConfig", "unknown marker encoding"),
            };
        };
        let is_plain = || PLAIN_YAML.is_match(text) && !is_reserved_yaml(text);
        match encoding {
            "JSON_VALUE" => Ok(quoted),
            "UNQUOTED_JSON_VALUE" => Ok(quoted[1..quoted.len() - 1].to_owned()),
            "YAML_STRING" if !is_plain() => Ok(quoted),
            "LITERAL" | "YAML_STRING" => Ok(text.clone()),
            _ => refuse("SourceMarkersConfig", "unknown marker encoding"),
        }
    }
}

/// Writes a value as json.dumps of Python does. That keeps the order of the keys, but a
/// prepared template does not, so one key is the limit.
fn python_json(value: &Value) -> Result<String> {
    Ok(match value {
        Value::Null => "null".into(),
        Value::Bool(value) => value.to_string(),
        Value::Number(text) => python_number(text)?,
        Value::String(text) => python_text(text),
        Value::Array(items) => {
            let items: Result<Vec<_>> = items.iter().map(python_json).collect();
            format!("[{}]", items?.join(", "))
        }
        Value::Object(members) if members.len() > 1 => {
            return refuse(
                "SourceMarkers",
                "the order of the keys in an object is unknown",
            );
        }
        Value::Object(members) => match members.iter().next() {
            Some((name, value)) => {
                format!("{{{}: {}}}", python_text(name), python_json(value)?)
            }
            None => "{}".into(),
        },
    })
}

fn python_text(text: &str) -> String {
    let mut output = String::from("\"");
    for char in text.chars() {
        match char {
            '"' => output.push_str("\\\""),
            '\\' => output.push_str("\\\\"),
            '\n' => output.push_str("\\n"),
            '\r' => output.push_str("\\r"),
            '\t' => output.push_str("\\t"),
            '\u{c}' => output.push_str("\\f"),
            '\u{8}' => output.push_str("\\b"),
            ' '..='~' => output.push(char),
            _ => crate::provision::json::escape(char, &mut output),
        }
    }
    output.push('"');
    output
}

/// Keeps the digits of an integer and writes any other number as Python writes a float.
fn python_number(text: &str) -> Result<String> {
    if text == "-0" {
        return Ok("0".into());
    }
    if !text.contains(['.', 'e', 'E']) {
        return Ok(text.into());
    }
    let value = text.parse::<f64>().ok().filter(|value| value.is_finite());
    let value = value.ok_or_else(|| fault("SourceMarkers", "a number is too large"))?;
    let size = value.abs();
    if size != 0.0 && !(1e-4..1e16).contains(&size) {
        let text = format!("{value:e}");
        let (digits, exponent) = text.split_once('e').unwrap_or((&text, "0"));
        let (sign, exponent) = match exponent.strip_prefix('-') {
            Some(exponent) => ('-', exponent),
            None => ('+', exponent),
        };
        return Ok(format!("{digits}e{sign}{exponent:0>2}"));
    }
    let mut text = value.to_string();
    if !text.contains('.') {
        text.push_str(".0");
    }
    Ok(text)
}

/// Replaces the markers of a file part by part. No marker has a line break, so a part of
/// whole lines does not depend on the others.
pub(super) fn replace_markers(
    alive: Alive,
    content: &[u8],
    markers: &Markers,
    limit: u64,
) -> Result<Vec<u8>> {
    let mut result = Vec::with_capacity(content.len());
    let mut rest = content;
    while !rest.is_empty() {
        let mut part = &rest[..rest.len().min(MAX_PART)];
        if part.len() < rest.len() {
            let lines = part.iter().rposition(|byte| *byte == b'\n');
            part = &part[..lines.map_or(0, |at| at + 1)];
        }
        if part.is_empty() {
            return refuse(
                "SourceObjectKeys",
                "a source with markers has a line that is longer than 16 MiB",
            );
        }
        rest = &rest[part.len()..];
        let left = limit.saturating_sub(result.len() as u64);
        result.extend(replace_part(alive, part, markers, left)?);
    }
    Ok(result)
}

/// Where a marker is in a text, and the text that takes its place.
struct Found<'a> {
    at: usize,
    marker: &'a str,
    value: &'a str,
}

/// Replaces all markers at once. The function replaces one after the other, in an order
/// that CloudFormation does not keep, so a text for which the order matters is refused.
/// Markers do not overlap each other.
fn replace_part(alive: Alive, text: &[u8], markers: &Markers, limit: u64) -> Result<Vec<u8>> {
    let mut size = text.len() as u64;
    let mut found = Vec::new();
    let mut counts = BTreeMap::new();
    each(alive, markers, |(marker, value)| {
        let before = found.len();
        for at in Finder::new(marker).find_iter(text) {
            found.push(Found { at, marker, value });
        }
        let count = (found.len() - before) as u64;
        size -= count * marker.len() as u64;
        size = size.saturating_add(count.saturating_mul(value.len() as u64));
        if count > 0 {
            counts.insert(marker, count);
        }
        Ok(())
    })?;
    if size > limit {
        return too_large();
    }
    if found.is_empty() {
        return Ok(text.into());
    }
    found.sort_unstable_by_key(|found| found.at);
    let replaced = |except: &str| {
        let mut output = Vec::with_capacity(text.len());
        let mut end = 0;
        for found in found.iter().filter(|found| found.marker != except) {
            output.extend_from_slice(&text[end..found.at]);
            output.extend_from_slice(found.value.as_bytes());
            end = found.at + found.marker.len();
        }
        output.extend_from_slice(&text[end..]);
        output
    };
    let whole = replaced("");
    each(alive, markers.keys(), |marker| {
        // The value of another marker can complete this one.
        let count = counts.get(marker).copied().unwrap_or_default();
        let finder = Finder::new(marker);
        let left = match count {
            0 => finder.find_iter(&whole).count(),
            _ if counts.len() > 1 => finder.find_iter(&replaced(marker)).count(),
            _ => return Ok(()),
        };
        if left as u64 != count {
            return refuse(
                "SourceMarkers",
                "the value of a marker completes another marker",
            );
        }
        Ok(())
    })?;
    Ok(whole)
}
