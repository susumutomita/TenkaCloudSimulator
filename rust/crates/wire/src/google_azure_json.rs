//! Bounded Google and Azure data-plane objects. Call after the service has
//! enforced its byte limit. Never project into a map before duplicate checks.
use serde::de::{Deserialize, Deserializer, MapAccess, Visitor};
use serde_json::{Value, value::RawValue};
use std::{collections::BTreeSet, fmt};

#[derive(Clone, Copy, PartialEq)]
pub enum Protocol {
    Google,
    Azure,
    Protobuf,
}

#[derive(Clone, Copy)]
pub enum Shape<'a> {
    Object(&'a [(&'a str, Shape<'a>)]),
    /// With Protobuf and Text values, follows Google REST Texts (unique keys, 1000 entries).
    Map(&'a Shape<'a>),
    List(&'a Shape<'a>),
    Text,
    Boolean,
    Integer,
    Decimal,
    /// Any value, whose own members must not repeat either.
    Any,
}

struct Members<'a>(Vec<(String, &'a RawValue)>);

impl<'de> Deserialize<'de> for Members<'de> {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        struct Object;
        impl<'de> Visitor<'de> for Object {
            type Value = Members<'de>;
            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("an object")
            }
            fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<Self::Value, A::Error> {
                let mut pairs = Vec::new();
                while let Some(entry) = map.next_entry()? {
                    pairs.push(entry);
                }
                Ok(Members(pairs))
            }
        }
        d.deserialize_map(Object)
    }
}

// Simple case equivalence for field names, including long s and Kelvin sign.
// Do not expand one character into multiple characters.
pub fn fold(name: &str) -> String {
    name.chars()
        .map(|c| {
            if matches!(c, 'ı' | 'İ') {
                return c;
            }
            let mut lower = c.to_lowercase();
            let low = lower.next().unwrap_or(c);
            let mut upper = low.to_uppercase();
            let first = upper.next().unwrap_or(low);
            if upper.next().is_some() { low } else { first }
        })
        .collect()
}

impl Protocol {
    fn error(self) -> String {
        match self {
            Self::Google => "one JSON object without repeated or unknown members is required",
            Self::Azure => "the body must be one JSON object without unknown or repeated members",
            Self::Protobuf => "The request body must be one JSON object.",
        }
        .into()
    }

    pub fn object(
        self,
        body: &[u8],
        name: &str,
        fields: &[(&str, Shape<'_>)],
    ) -> Result<Value, String> {
        if self == Self::Protobuf
            && (std::str::from_utf8(body).is_err() || !crate::local::valid_unicode_escapes(body))
        {
            return Err(format!("The {name} must be valid UTF-8 JSON."));
        }
        let raw = serde_json::from_slice::<&RawValue>(body).map_err(|_| self.error())?;
        if !raw.get().starts_with('{') {
            return Err(self.error());
        }
        self.read(raw, Shape::Object(fields), name, 1, false)
    }

    fn read(
        self,
        raw: &RawValue,
        shape: Shape<'_>,
        path: &str,
        depth: u8,
        tags: bool,
    ) -> Result<Value, String> {
        let s = raw.get();
        if s == "null" {
            return Ok(Value::Null);
        }
        if depth > 32 && (s.starts_with('{') || s.starts_with('[')) {
            return Err(self.error());
        }
        match shape {
            Shape::Object(_) | Shape::Map(_) => {
                let Members(pairs) = serde_json::from_str(s).map_err(|_| self.error())?;
                let texts = self == Self::Protobuf && matches!(shape, Shape::Map(Shape::Text));
                let mut seen = BTreeSet::new();
                let mut result = serde_json::Map::new();
                for (key, item) in pairs {
                    if texts {
                        if seen.len() == 1000 {
                            return Err("A map must have at most 1000 entries.".into());
                        }
                        if !item.get().starts_with('"') || seen.contains(&key) {
                            return Err(
                                "A map must be an object of texts without repeated keys.".into()
                            );
                        }
                    }
                    let canonical = if tags || self == Self::Protobuf {
                        key.clone()
                    } else {
                        fold(&key)
                    };
                    if !seen.insert(canonical.clone()) {
                        return Err(if self == Self::Protobuf {
                            format!("{path}.{key} appears twice.")
                        } else {
                            self.error()
                        });
                    }
                    let (name, child) = match shape {
                        Shape::Map(child) => (key.as_str(), *child),
                        Shape::Object(fields) => fields
                            .iter()
                            .copied()
                            .find(|(name, _)| {
                                if self == Self::Protobuf {
                                    name == &key
                                } else {
                                    fold(name) == canonical
                                }
                            })
                            .ok_or_else(|| {
                                if self == Self::Protobuf {
                                    format!("{path}.{key:.64} is not supported.")
                                } else {
                                    self.error()
                                }
                            })?,
                        _ => unreachable!(),
                    };
                    let data = self == Self::Azure && canonical == "TAGS";
                    let child_path = if self == Self::Protobuf {
                        format!("{path}.{name}")
                    } else {
                        String::new()
                    };
                    result.insert(
                        name.into(),
                        self.read(item, child, &child_path, depth + 1, data)?,
                    );
                }
                Ok(Value::Object(result))
            }
            Shape::List(child) => {
                let items = serde_json::from_str::<Vec<&RawValue>>(s).map_err(|_| self.error())?;
                if self == Self::Protobuf && items.len() > 10000 {
                    return Err(format!("{path} has more than 10000 elements."));
                }
                let mut list = Vec::with_capacity(items.len());
                for (i, item) in items.into_iter().enumerate() {
                    let at = format!("{path}[{i}]");
                    if self == Self::Protobuf && item.get().starts_with('[') {
                        return Err(format!("{at} must not be a list."));
                    }
                    list.push(self.read(item, *child, &at, depth + 1, false)?);
                }
                Ok(Value::Array(list))
            }
            Shape::Any if s.starts_with('{') => {
                self.read(raw, Shape::Map(&Shape::Any), path, depth, tags)
            }
            Shape::Any if s.starts_with('[') => {
                self.read(raw, Shape::List(&Shape::Any), path, depth, tags)
            }
            Shape::Any => serde_json::from_str(s).map_err(|_| self.error()),
            Shape::Text => serde_json::from_str::<String>(s)
                .map(Value::String)
                .map_err(|_| self.error()),
            Shape::Boolean => serde_json::from_str::<bool>(s)
                .map(Value::Bool)
                .map_err(|_| self.error()),
            Shape::Integer | Shape::Decimal => {
                let integer = matches!(shape, Shape::Integer);
                let text = if self == Self::Protobuf && s.starts_with('"') {
                    &s[1..s.len() - 1]
                } else {
                    s
                };
                if let Some(value) = number(text, integer, self == Self::Protobuf) {
                    return Ok(value);
                }
                if self != Self::Protobuf {
                    return Err(self.error());
                }
                if integer && !s.starts_with('{') {
                    Err(format!("{path} must be a 64-bit integer."))
                } else {
                    Err(format!("{path} must be a number."))
                }
            }
        }
    }
}

fn number(text: &str, integer: bool, protobuf: bool) -> Option<Value> {
    if !matches!(text.as_bytes().first(), Some(b'-' | b'0'..=b'9')) {
        return None;
    }
    // JSON syntax first: Rust numeric parsers also accept leading zeroes.
    serde_json::from_str::<serde_json::Number>(text).ok()?;
    if integer {
        if let Ok(n) = text.parse::<i64>() {
            return Some(n.into());
        }
        if !protobuf {
            return None;
        }
        let n = text.parse::<f64>().ok()?;
        if n.fract() != 0.0 || n.abs() > 9_007_199_254_740_992.0 {
            return None;
        }
        Some((n as i64).into())
    } else {
        serde_json::Number::from_f64(text.parse().ok()?).map(Value::Number)
    }
}
