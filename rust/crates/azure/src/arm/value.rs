//! Request values against the official definitions, and the members of stored
//! documents by their paths.
use super::{
    Failure, Map, Result, fail, malformed,
    model::{Additional, Model, Parameter, Schema},
    query_refused, refuse,
};
use regex::Regex;
use serde_json::{Number, Value};
use std::sync::LazyLock;
use tenka_sim_rules::policy::{equal_fold, lower};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

const DEPTH: usize = 32;
const NODES: usize = 4096;
const TEXT: usize = 32 << 10;
/// A template nests its programs in one body.
const LARGE_DEPTH: usize = 64;
const LARGE_NODES: usize = 64 << 10;
/// Below a path of this length an error no longer names the members.
const PATH_TEXT: usize = 1 << 10;

/// Azure compares names and IDs without regard to case.
pub(super) fn same(a: &str, b: &str) -> bool {
    a.eq_ignore_ascii_case(b) || (!a.is_ascii() || !b.is_ascii()) && equal_fold(a, b)
}

pub(super) fn any_of(value: &str, allowed: &[&str]) -> bool {
    allowed.iter().any(|a| same(a, value))
}

pub(super) fn uuid(text: &str) -> bool {
    text.len() == 36
        && text.bytes().enumerate().all(|(i, b)| match i {
            8 | 13 | 18 | 23 => b == b'-',
            _ => b.is_ascii_hexdigit(),
        })
}

/// A number the way Go writes it: a whole one has no fraction.
pub(super) fn number(n: f64) -> Option<Value> {
    if n.fract() == 0.0 && n.abs() < 9_223_372_036_854_775_808.0 {
        return Some((n as i64).into());
    }
    Number::from_f64(n).map(Value::Number)
}

pub(super) fn join(at: &str, key: &str) -> String {
    if at.is_empty() {
        key.to_owned()
    } else if at.len() > PATH_TEXT {
        at.to_owned()
    } else {
        format!("{at}.{key}")
    }
}

/// Checks a request body. Members that clients cannot set are dropped,
/// unknown members and secrets are refused.
pub(super) struct Decoder<'a> {
    model: &'a Model,
    nodes: usize,
    /// The bounds of a body that carries programs.
    large: bool,
}

impl<'a> Decoder<'a> {
    pub fn new(model: &'a Model, large: bool) -> Self {
        Self {
            model,
            nodes: 0,
            large,
        }
    }

    fn enter(&mut self, at: &str, depth: usize) -> Result<()> {
        self.nodes += 1;
        let (nodes, levels) = if self.large {
            (LARGE_NODES, LARGE_DEPTH)
        } else {
            (NODES, DEPTH)
        };
        if self.nodes > nodes || depth > levels {
            return Err(malformed(format_args!(
                "the payload at '{at}' exceeds the simulator's bounded nesting or size."
            )));
        }
        Ok(())
    }

    pub fn decode(&mut self, p: &Schema, raw: Value, at: &str, depth: usize) -> Result<Value> {
        self.enter(at, depth)?;
        let model = self.model;
        let s = model
            .resolve(p)
            .ok_or_else(|| malformed(format_args!("'{at}' has no official definition.")))?;
        if p.secret || s.secret || s.format == "password" {
            return Err(malformed(format_args!(
                "'{at}' is a secret; the simulator never accepts or stores secret values."
            )));
        }
        if model.is_object(s) {
            let Value::Object(object) = raw else {
                return Err(malformed(format_args!("'{at}' must be a JSON object.")));
            };
            return self.object(s, object, at, depth);
        }
        match s.kind.as_str() {
            "array" => {
                let Value::Array(items) = raw else {
                    return Err(malformed(format_args!("'{at}' must be a JSON array.")));
                };
                if s.min_items.is_some_and(|n| items.len() < n)
                    || s.max_items.is_some_and(|n| items.len() > n)
                {
                    return Err(malformed(format_args!(
                        "'{at}' has {} items outside the official bounds.",
                        items.len()
                    )));
                }
                items
                    .into_iter()
                    .enumerate()
                    .map(|(i, item)| {
                        let at = format!("{at}[{i}]");
                        if item.is_null() {
                            return Err(malformed(format_args!("'{at}' must not be null.")));
                        }
                        let item_schema = s.items.as_deref().ok_or_else(|| {
                            malformed(format_args!("'{at}' has no official definition."))
                        })?;
                        self.decode(item_schema, item, &at, depth + 1)
                    })
                    .collect()
            }
            "string" => string(s, raw, at),
            "integer" => integer(s, &raw, at),
            "number" => real(s, &raw, at),
            "boolean" if raw.is_boolean() => Ok(raw),
            "boolean" => Err(malformed(format_args!("'{at}' must be true or false."))),
            "" => self.document(raw, at, depth),
            _ => Err(malformed(format_args!(
                "'{at}' uses an unsupported definition type."
            ))),
        }
    }

    fn object(&mut self, s: &Schema, object: Map, at: &str, depth: usize) -> Result<Value> {
        let model = self.model;
        let kind = object.get(&s.discriminator).and_then(Value::as_str);
        let view = model.members(s, kind).ok_or_else(|| {
            malformed(format_args!(
                "'{}' has an unknown {}.",
                join(at, &s.discriminator),
                s.discriminator
            ))
        })?;
        if view.properties.is_empty() {
            let free = match s.additional {
                Additional::Open(true) => true,
                Additional::Absent => s.all_of.is_empty(),
                _ => false,
            };
            if free {
                return self.document(object.into(), at, depth);
            }
        }
        let mut out = Map::new();
        for (key, value) in object {
            let path = join(at, &key);
            let Some(member) = view.properties.get(key.as_str()) else {
                let value = match &s.additional {
                    Additional::Open(true) | Additional::Of(_) if value.is_null() => {
                        return Err(malformed(format_args!("'{path}' must not be null.")));
                    }
                    Additional::Open(true) => self.document(value, &path, depth + 1)?,
                    Additional::Of(item) => self.decode(item, value, &path, depth + 1)?,
                    _ => {
                        let owner = if at.is_empty() {
                            "the request body"
                        } else {
                            at
                        };
                        return Err(malformed(format_args!(
                            "could not find member '{path}' on object of type '{owner}'."
                        )));
                    }
                };
                out.insert(key, value);
                continue;
            };
            if model.read_only(member) {
                continue;
            }
            if value.is_null() {
                if member.nullable || model.resolve(member).is_some_and(|s| s.nullable) {
                    continue;
                }
                return Err(malformed(format_args!("'{path}' must not be null.")));
            }
            let value = self.decode(member, value, &path, depth + 1)?;
            out.insert(key, value);
        }
        if !at.is_empty() && out.len() == 1 && out.get("id").is_some_and(Value::is_string) {
            // An object with only an ID refers to a resource, so the members
            // that a new one needs are not needed.
            return Ok(out.into());
        }
        for key in &view.required {
            let needed = view
                .properties
                .get(key)
                .is_some_and(|member| !model.read_only(member));
            if needed && !out.contains_key(*key) {
                return Err(malformed(format_args!(
                    "required member '{}' is missing.",
                    join(at, key)
                )));
            }
        }
        Ok(out.into())
    }

    /// A member without a definition is kept as it was given.
    fn document(&mut self, raw: Value, at: &str, depth: usize) -> Result<Value> {
        self.enter(at, depth)?;
        Ok(match raw {
            Value::Object(object) => object
                .into_iter()
                .map(|(key, value)| {
                    let value = self.document(value, &join(at, &key), depth + 1)?;
                    Ok((key, value))
                })
                .collect::<Result<Map>>()?
                .into(),
            Value::Array(items) => items
                .into_iter()
                .map(|value| self.document(value, at, depth + 1))
                .collect::<Result<_>>()?,
            Value::Number(ref n) if self.large && n.is_i64() => raw,
            Value::Number(_) => real(&Schema::default(), &raw, at)?,
            Value::String(ref text) if text.len() > TEXT => return Err(too_long(at)),
            other => other,
        })
    }
}

fn too_long(at: &str) -> Failure {
    malformed(format_args!("'{at}' must be valid UTF-8 up to 32 KiB."))
}

/// The official spelling of one of the values.
fn official(values: &[Value], text: &str) -> Option<String> {
    values
        .iter()
        .filter_map(Value::as_str)
        .find(|v| same(v, text))
        .map(str::to_owned)
}

fn fits(text: &str, low: Option<usize>, high: Option<usize>) -> bool {
    let length = text.chars().count();
    low.is_none_or(|n| length >= n) && high.is_none_or(|n| length <= n)
}

fn string(s: &Schema, raw: Value, at: &str) -> Result<Value> {
    let Value::String(mut text) = raw else {
        return Err(malformed(format_args!("'{at}' must be a string.")));
    };
    if text.len() > TEXT {
        return Err(too_long(at));
    }
    if !s.values.is_empty() {
        text = official(&s.values, &text)
            .ok_or_else(|| malformed(format_args!("'{at}' is not one of the official values.")))?;
    }
    if !fits(&text, s.min_length, s.max_length) {
        return Err(malformed(format_args!(
            "'{at}' has a length outside the official bounds."
        )));
    }
    if !s.matches(&text) {
        return Err(malformed(format_args!(
            "'{at}' does not match the official pattern {}.",
            s.pattern
        )));
    }
    if let Some(reason) = misformatted(&s.format, &text) {
        return Err(malformed(format_args!("'{at}' {reason}")));
    }
    Ok(text.into())
}

pub(super) fn timestamp(text: &str) -> Option<OffsetDateTime> {
    if text.as_bytes().get(10) != Some(&b'T') || text.ends_with('z') {
        return None;
    }
    OffsetDateTime::parse(text, &Rfc3339).ok()
}

static DURATION: LazyLock<Regex> = LazyLock::new(|| {
    let part = |unit: char| format!(r"(?:[0-9]+(?:\.[0-9]+)?{unit})?");
    let days: String = ['Y', 'M', 'W', 'D'].map(part).concat();
    let time: String = ['H', 'M', 'S'].map(part).concat();
    Regex::new(&format!("^-?P{days}(?:T{time})?$")).expect("fixed pattern")
});

/// Why the text does not have the format, if so.
fn misformatted(format: &str, text: &str) -> Option<&'static str> {
    let (valid, reason) = match format {
        "date-time" => (timestamp(text).is_some(), "must be an RFC 3339 timestamp."),
        "uuid" => (uuid(text), "must be a UUID."),
        "duration" => (
            DURATION.is_match(text) && text != "P" && !text.ends_with('T'),
            "must be an ISO 8601 duration such as PT5M.",
        ),
        "uri" => (absolute(text), "must be an absolute URI."),
        "arm-id" => (text.starts_with('/'), "must be an ARM resource ID."),
        _ => return None,
    };
    (!valid).then_some(reason)
}

/// Whether the text is a URI with a scheme.
fn absolute(text: &str) -> bool {
    let Some((scheme, rest)) = text.split_once(':') else {
        return false;
    };
    let mut letters = scheme.bytes();
    let authority = rest
        .strip_prefix("//")
        .map(|r| r.split(['/', '?', '#']).next().unwrap_or_default());
    letters.next().is_some_and(|b| b.is_ascii_alphabetic())
        && letters.all(|b| b.is_ascii_alphanumeric() || matches!(b, b'+' | b'-' | b'.'))
        && !text.bytes().any(|b| b.is_ascii_control())
        && !authority
            .is_some_and(|a| a.contains([' ', '<', '>', '"', '\\', '^', '`', '{', '|', '}']))
        && percent_escapes(rest.split('?').next().unwrap_or_default())
}

/// Whether every percent sign starts an escape.
pub(super) fn percent_escapes(text: &str) -> bool {
    text.split('%').skip(1).all(|part| {
        part.as_bytes()
            .get(..2)
            .is_some_and(|hex| hex.iter().all(u8::is_ascii_hexdigit))
    })
}

fn outside(s: &Schema, n: f64) -> bool {
    s.minimum
        .is_some_and(|low| n < low || s.exclusive_minimum && n == low)
        || s.maximum
            .is_some_and(|high| n > high || s.exclusive_maximum && n == high)
}

fn integer(s: &Schema, raw: &Value, at: &str) -> Result<Value> {
    let Value::Number(given) = raw else {
        return Err(malformed(format_args!("'{at}' must be an integer.")));
    };
    let bits = if s.format == "int32" { 32 } else { 64 };
    let n = given
        .as_i64()
        .filter(|n| bits == 64 || i32::try_from(*n).is_ok())
        .ok_or_else(|| malformed(format_args!("'{at}' must be a {bits}-bit integer.")))?;
    if outside(s, n as f64) {
        return Err(malformed(format_args!(
            "'{at}' is outside the official range."
        )));
    }
    Ok(n.into())
}

fn real(s: &Schema, raw: &Value, at: &str) -> Result<Value> {
    let Value::Number(given) = raw else {
        return Err(malformed(format_args!("'{at}' must be a number.")));
    };
    let n = given
        .as_f64()
        .filter(|n| n.is_finite())
        .ok_or_else(|| malformed(format_args!("'{at}' must be a finite number.")))?;
    if outside(s, n) {
        return Err(malformed(format_args!(
            "'{at}' is outside the official range."
        )));
    }
    number(n).ok_or_else(|| malformed(format_args!("'{at}' must be a finite number.")))
}

/// One path or query parameter as its JSON value.
pub(super) fn parameter(p: &Parameter, text: &str) -> Result<Value> {
    let bad = |reason: &str| {
        let message = format!(
            "The value '{text}' of parameter '{}' is invalid: {reason}",
            p.name
        );
        if p.place == "path" {
            fail(400, "InvalidResourceName", message)
        } else {
            query_refused(message)
        }
    };
    match p.kind.as_str() {
        "boolean" => {
            return match lower(text).as_str() {
                "true" => Ok(true.into()),
                "false" => Ok(false.into()),
                _ => Err(bad("expected true or false.")),
            };
        }
        "integer" => {
            return text
                .parse::<i32>()
                .ok()
                .filter(|n| {
                    p.minimum.is_none_or(|low| f64::from(*n) >= low)
                        && p.maximum.is_none_or(|high| f64::from(*n) <= high)
                })
                .map(Value::from)
                .ok_or_else(|| bad("expected an integer in the official range."));
        }
        _ => {}
    }
    if text.len() > 4096 {
        return Err(bad("expected valid UTF-8 up to 4 KiB."));
    }
    let mut text = text.to_owned();
    if !p.values.is_empty() {
        text = official(&p.values, &text)
            .ok_or_else(|| bad("expected one of the official values."))?;
    }
    if !fits(&text, p.min_length, p.max_length) {
        return Err(bad("its length is outside the official bounds."));
    }
    if !p.matches(&text) {
        return Err(bad(&format!(
            "it does not match the official pattern {}.",
            p.pattern
        )));
    }
    if p.format == "uuid" && !uuid(&text) {
        return Err(bad("expected a UUID."));
    }
    Ok(text.into())
}

/// The value at a dotted path of a document.
pub(super) fn lookup<'a>(document: &'a Value, path: &str) -> Option<&'a Value> {
    path.split('.').try_fold(document, |at, key| at.get(key))
}

/// Whether a document has a member at a dotted path.
pub(super) fn present(document: &Value, path: &str) -> bool {
    lookup(document, path).is_some()
}

/// The text at a dotted path, empty if there is none.
pub(super) fn text<'a>(document: &'a Value, path: &str) -> &'a str {
    lookup(document, path)
        .and_then(Value::as_str)
        .unwrap_or_default()
}

/// The integer at a dotted path.
pub(super) fn whole(document: &Value, path: &str) -> Option<i64> {
    lookup(document, path)?.as_i64()
}

/// Whether a dotted path holds exactly this boolean.
pub(super) fn flag(document: &Value, path: &str, want: bool) -> bool {
    lookup(document, path) == Some(&Value::Bool(want))
}

/// The entries of the array at a dotted path, none if there is no array.
pub(super) fn items<'a>(document: &'a Value, path: &str) -> &'a [Value] {
    lookup(document, path)
        .and_then(Value::as_array)
        .map_or(&[], Vec::as_slice)
}

/// The texts of the array at a dotted path.
pub(super) fn texts<'a>(document: &'a Value, path: &str) -> Vec<&'a str> {
    items(document, path)
        .iter()
        .filter_map(Value::as_str)
        .collect()
}

/// Set the value at a dotted path. Objects on the way are made as needed.
pub(super) fn assign(document: &mut Value, path: &str, value: impl Into<Value>) {
    let mut at = document;
    for key in path.split('.') {
        if !at.is_object() {
            *at = Value::Object(Map::new());
        }
        at = at
            .as_object_mut()
            .expect("an object")
            .entry(key)
            .or_insert(Value::Null);
    }
    *at = value.into();
}

/// Take the member at a dotted path away.
pub(super) fn remove(document: &mut Value, path: &str) -> Option<Value> {
    let (holder, key) = path.rsplit_once('.').unwrap_or(("", path));
    let holder = if holder.is_empty() {
        document
    } else {
        document.pointer_mut(&format!("/{}", holder.replace('.', "/")))?
    };
    holder.as_object_mut()?.remove(key)
}

/// The steps of a reference path. `a[].b` has the steps `a`, `[]` and `b`.
pub(super) fn steps(path: &str) -> Vec<&str> {
    path.split('.')
        .flat_map(|part| match part.strip_suffix("[]") {
            Some(name) if !name.is_empty() => vec![name, "[]"],
            _ => vec![part],
        })
        .collect()
}

/// Every text that a reference path addresses. The step `{}` stands for the
/// keys of an object.
pub(super) fn collect(value: &Value, steps: &[&str]) -> Vec<String> {
    let Some((step, rest)) = steps.split_first() else {
        return value.as_str().map(str::to_owned).into_iter().collect();
    };
    match (*step, value) {
        ("[]", Value::Array(items)) => items.iter().flat_map(|v| collect(v, rest)).collect(),
        ("{}", Value::Object(object)) => object.keys().cloned().collect(),
        (key, Value::Object(object)) => object.get(key).map_or_else(Vec::new, |v| collect(v, rest)),
        _ => Vec::new(),
    }
}

/// Every object that a reference path addresses.
pub(super) fn objects<'a>(value: &'a Value, steps: &[&str]) -> Vec<&'a Value> {
    let Some((step, rest)) = steps.split_first() else {
        return value.is_object().then_some(value).into_iter().collect();
    };
    match (*step, value) {
        ("[]", Value::Array(items)) => items.iter().flat_map(|v| objects(v, rest)).collect(),
        (key, Value::Object(object)) => object.get(key).map_or_else(Vec::new, |v| objects(v, rest)),
        _ => Vec::new(),
    }
}

/// Visit every object that a reference path addresses, to change it.
pub(super) fn each_object(
    value: &mut Value,
    steps: &[&str],
    visit: &mut dyn FnMut(&mut Map) -> Result<()>,
) -> Result<()> {
    let Some((step, rest)) = steps.split_first() else {
        return value.as_object_mut().map_or(Ok(()), visit);
    };
    match (*step, value) {
        ("[]", Value::Array(items)) => items
            .iter_mut()
            .try_for_each(|item| each_object(item, rest, visit)),
        (key, Value::Object(object)) => object
            .get_mut(key)
            .map_or(Ok(()), |item| each_object(item, rest, visit)),
        _ => Ok(()),
    }
}

/// Whether a body has a member at a path that may cross arrays.
pub(super) fn carries(body: &Value, path: &str) -> bool {
    let steps = steps(path);
    let Some((last, holders)) = steps.split_last() else {
        return false;
    };
    objects(body, holders)
        .iter()
        .any(|holder| holder.get(last).is_some())
}

/// Keep only the members of the official definition, without those that are
/// never returned.
pub(super) fn project(model: &Model, p: &Schema, value: Value, depth: usize) -> Value {
    let Some(s) = model.resolve(p).filter(|_| depth <= DEPTH) else {
        return value;
    };
    match value {
        Value::Object(object) if model.is_object(s) => {
            let kind = object.get(&s.discriminator).and_then(Value::as_str);
            let view = model.members(s, kind).unwrap_or_else(|| model.merged(s));
            let free = view.properties.is_empty() && !matches!(s.additional, Additional::Of(_));
            if free {
                return object.into();
            }
            object
                .into_iter()
                .filter_map(|(key, item)| {
                    let item = match (view.properties.get(key.as_str()), &s.additional) {
                        (Some(member), _) if member.write_only() => return None,
                        (Some(member), _) => project(model, member, item, depth + 1),
                        (None, Additional::Of(of)) => project(model, of, item, depth + 1),
                        (None, Additional::Open(true)) => item,
                        _ => return None,
                    };
                    Some((key, item))
                })
                .collect::<Map>()
                .into()
        }
        Value::Array(items) => match &s.items {
            Some(of) => items
                .into_iter()
                .map(|item| project(model, of, item, depth + 1))
                .collect(),
            None => items.into(),
        },
        other => other,
    }
}

/// Whether two values are the same without regard to case.
pub(super) fn equal(a: &Value, b: &Value) -> bool {
    same(&a.to_string(), &b.to_string())
}

/// Refuse an integer member outside of the range.
pub(super) fn between(document: &Value, path: &str, low: i64, high: i64) -> Result<()> {
    if whole(document, path).is_some_and(|n| n < low || n > high) {
        return Err(refuse(format!(
            "Member '{path}' must be between {low} and {high}."
        )));
    }
    Ok(())
}
