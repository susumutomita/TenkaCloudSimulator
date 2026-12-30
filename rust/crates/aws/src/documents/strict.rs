//! Match the gateway's token walk before typed decoding. This keeps duplicates,
//! nulls, depth and trailing values visible, including inside ignored fields.
use super::*;
use crate::parameters::wire::{Fields, normalize};
use serde_json::value::RawValue;
use std::collections::BTreeSet;
type Parsed<T> = std::result::Result<T, String>;

struct Scanner<'a> {
    raw: &'a [u8],
}
impl Scanner<'_> {
    fn peek(&mut self) -> Option<u8> {
        while matches!(self.raw.first(), Some(b' ' | b'\t' | b'\n' | b'\r')) {
            self.raw = &self.raw[1..]
        }
        self.raw.first().copied()
    }
    fn take(&mut self, ch: u8) -> bool {
        if self.peek() == Some(ch) {
            self.raw = &self.raw[1..];
            true
        } else {
            false
        }
    }
    fn invalid(&mut self, context: &str) -> String {
        match self.peek() {
            Some(c) => format!("invalid character {:?}{context}", char::from(c)),
            None => "EOF".into(),
        }
    }
    fn walk(&mut self, depth: u8) -> Parsed<()> {
        if depth > 16 {
            return Err("JSON nesting exceeds limit".into());
        }
        let Some(ch) = self.peek() else {
            return Err("EOF".into());
        };
        if self.take(b'{') {
            let mut keys = BTreeSet::new();
            if self.take(b'}') {
                return Ok(());
            }
            loop {
                if self.peek() != Some(b'"') {
                    return Err(self.invalid(if keys.is_empty() {
                        ""
                    } else {
                        " looking for beginning of object key string"
                    }));
                }
                let name: String =
                    serde_json::from_slice(self.scalar()?).map_err(|e| e.to_string())?;
                if !keys.insert(name) {
                    return Err("duplicate object field".into());
                }
                if !self.take(b':') {
                    return Err(self.invalid(" after object key"));
                }
                self.walk(depth + 1)?;
                if self.take(b'}') {
                    return Ok(());
                }
                if !self.take(b',') {
                    return Err(self.invalid(" after object key:value pair"));
                }
            }
        }
        if self.take(b'[') {
            if self.take(b']') {
                return Ok(());
            }
            loop {
                self.walk(depth + 1)?;
                if self.take(b']') {
                    return Ok(());
                }
                if !self.take(b',') {
                    return Err(self.invalid(" after array element"));
                }
            }
        }
        if matches!(ch, b'n' | b'f' | b't') {
            let word = match ch {
                b'n' => "null",
                b'f' => "false",
                _ => "true",
            };
            for expected in word.bytes() {
                let Some((&found, tail)) = self.raw.split_first() else {
                    return Err("unexpected EOF".into());
                };
                if expected != found {
                    return Err(self.invalid(&format!(
                        " in literal {word} (expecting '{}')",
                        char::from(expected)
                    )));
                }
                self.raw = tail;
            }
            if ch == b'n' {
                return Err("null is unsupported".into());
            }
        } else if matches!(ch, b'"' | b'-' | b'0'..=b'9') {
            self.scalar()?;
        } else {
            return Err(self.invalid(" looking for beginning of value"));
        }
        Ok(())
    }
    fn scalar(&mut self) -> Parsed<&[u8]> {
        let mut decoder = serde_json::Deserializer::from_slice(self.raw).into_iter::<&RawValue>();
        let token = decoder.next().ok_or("EOF")?.map_err(|e| {
            if e.is_eof() {
                return "unexpected EOF".into();
            }
            let c = self
                .raw
                .get(e.column().saturating_sub(1))
                .copied()
                .unwrap_or_default();
            let context = if e.to_string().contains("invalid escape") {
                "in string escape code"
            } else {
                "in string literal"
            };
            format!("invalid character {:?} {context}", char::from(c))
        })?;
        self.raw = &self.raw[token.get().len()..];
        Ok(token.get().as_bytes())
    }
}

pub(crate) fn parse(data: &[u8]) -> Parsed<Value> {
    std::str::from_utf8(data).map_err(|_| "invalid UTF-8")?;
    let normalized = normalize(data);
    let mut s = Scanner { raw: &normalized };
    s.walk(0)?;
    if s.peek().is_some() {
        return Err("trailing JSON".into());
    }
    serde_json::from_slice(&normalized).map_err(|e| e.to_string())
}
fn object<'a>(item: &'a Value, fields: &[&str]) -> Parsed<&'a serde_json::Map<String, Value>> {
    let map = item.as_object().ok_or("expected object")?;
    for name in map.keys() {
        if !fields.contains(&name.as_str()) {
            return Err(format!("unsupported field: {name}"));
        }
    }
    Ok(map)
}
// encoding/json checks the complete shape before decoding typed fields.
// Keep the original token and order for the first type error.
fn ordered(raw: &[u8]) -> Parsed<Fields<'_>> {
    serde_json::from_slice(raw).map_err(|e| e.to_string())
}
fn array(raw: &RawValue) -> Parsed<Vec<&RawValue>> {
    serde_json::from_str(raw.get()).map_err(|e| e.to_string())
}
fn field(value: &RawValue, path: &str, int: bool) -> Parsed<()> {
    let token = value.get();
    let from = match token.as_bytes()[0] {
        b'"' if !int => return Ok(()),
        b'"' => "string".into(),
        b'[' => "array".into(),
        b'{' => "object".into(),
        b't' | b'f' => "bool".into(),
        _ if int && token.parse::<i64>().is_ok() => return Ok(()),
        _ if int => format!("number {token}"),
        _ => "number".into(),
    };
    let to = if int { "int" } else { "string" };
    Err(format!(
        "json: cannot unmarshal {from} into Go struct field {path} of type {to}"
    ))
}
pub(super) fn input(raw: &[u8], op: Operation) -> rules_result::Result<Input> {
    if raw.len() > rules::REQUEST_LIMIT {
        return Err(Failure::invalid("Document request exceeds 512 KiB."));
    }
    let mut value = parse(raw).map_err(Failure::invalid)?;
    let map = object(
        &value,
        &[
            "Name",
            "Content",
            "DocumentType",
            "DocumentFormat",
            "DocumentVersion",
            "MaxResults",
            "NextToken",
        ],
    )
    .map_err(Failure::invalid)?;
    let fields = map.keys().cloned().collect::<Vec<_>>();
    for (key, v) in ordered(&normalize(raw)).map_err(Failure::invalid)?.0 {
        field(v, &format!("ssmDocumentRequest.{key}"), key == "MaxResults")
            .map_err(Failure::invalid)?;
        if key == "MaxResults" && v.get() == "-0" {
            value[key] = json!(0);
        }
    }
    let input = serde_json::from_value(value).map_err(|e| Failure::invalid(e.to_string()))?;
    op.validate(&input, &fields)?;
    Ok(input)
}
fn check_content(value: &Value) -> Parsed<()> {
    let doc = object(value, &["schemaVersion", "description", "mainSteps"])?;
    if let Some(steps) = doc.get("mainSteps") {
        for item in steps.as_array().ok_or("expected array")? {
            let step = object(item, &["name", "action", "inputs"])?;
            if let Some(inputs) = step.get("inputs")
                && let Some(lines) = object(inputs, &["runCommand"])?.get("runCommand")
            {
                lines.as_array().ok_or("expected array")?;
            }
        }
    }
    Ok(())
}
fn check_types(raw: &[u8]) -> Parsed<()> {
    for (key, v) in ordered(raw)?.0 {
        if key != "mainSteps" {
            field(v, &format!("ssmDocumentContent.{key}"), false)?;
            continue;
        }
        for item in array(v)? {
            for (k, v) in ordered(item.get().as_bytes())?.0 {
                if k != "inputs" {
                    field(v, &format!(".mainSteps.{k}"), false)?;
                    continue;
                }
                for (_, lines) in ordered(v.get().as_bytes())?.0 {
                    for line in array(lines)? {
                        field(line, ".mainSteps.inputs.runCommand", false)?
                    }
                }
            }
        }
    }
    Ok(())
}
pub(super) fn definition(raw: &[u8]) -> rules_result::Result<rules::Definition> {
    let value = parse(raw).map_err(rules::invalid_content)?;
    check_content(&value).map_err(rules::invalid_content)?;
    check_types(&normalize(raw)).map_err(rules::invalid_content)?;
    serde_json::from_value(value).map_err(|e| rules::invalid_content(e.to_string()))
}

pub(super) fn cursor(raw: &[u8]) -> Option<rules::Cursor> {
    serde_json::from_value(parse(raw).ok()?).ok()
}
